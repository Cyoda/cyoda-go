package grpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/cluster/proxy"
)

// anyCaller authenticates every request.
var anyCaller = &fixedAuthService{uc: m2mUser()}

// echoCount is how many messages echoServer's server stream answers.
const echoCount = 50

// echoServer answers every request with itself.
type echoServer struct {
	cyodapb.UnimplementedCloudEventsServiceServer
}

func (echoServer) EntityManage(ctx context.Context, ce *cepb.CloudEvent) (*cepb.CloudEvent, error) {
	return &cepb.CloudEvent{Id: ce.Id, Source: proxy.ExtractGRPCToken(ctx)}, nil
}

func (echoServer) EntitySearchCollection(ce *cepb.CloudEvent, s googlegrpc.ServerStreamingServer[cepb.CloudEvent]) error {
	for range echoCount {
		if err := s.Send(ce); err != nil {
			return err
		}
	}
	return nil
}

func (echoServer) StartStreaming(s googlegrpc.BidiStreamingServer[cepb.CloudEvent, cepb.CloudEvent]) error {
	for {
		ce, err := s.Recv()
		if err == io.EOF {
			s.SetTrailer(metadata.Pairs("after", "all"))
			return nil
		}
		if err != nil {
			return err
		}
		if ce.Id == "fail" {
			return status.Error(codes.DataLoss, "50% lost: ü")
		}
		if err := s.Send(ce); err != nil {
			return err
		}
	}
}

// overHTTP serves s through GRPCOverHTTP on an HTTP server with limits and
// returns a client of it.
func overHTTP(t *testing.T, s *googlegrpc.Server, limit time.Duration) (client cyodapb.CloudEventsServiceClient, closeBridge func()) {
	t.Helper()
	h, closeBridge := GRPCOverHTTP(s, anyCaller)
	return cyodapb.NewCloudEventsServiceClient(grpcClientOf(t, h, limit)), closeBridge
}

// grpcClientOf serves h on a cleartext HTTP/2 server and returns a gRPC client
// of it.
func grpcClientOf(t *testing.T, h http.Handler, limit time.Duration) *googlegrpc.ClientConn {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = limit, limit
	srv.Start()
	t.Cleanup(srv.Close)
	return grpcClientOn(t, func(ctx context.Context, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	})
}

func newEchoServer(t *testing.T) *googlegrpc.Server {
	t.Helper()
	s := googlegrpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(s, echoServer{})
	t.Cleanup(s.Stop)
	return s
}

// Each message is answered while the client's half of the stream is open, and
// the trailers arrive.
func TestGRPCOverHTTP_Bidirectional(t *testing.T) {
	client, closeBridge := overHTTP(t, newEchoServer(t), 0)
	t.Cleanup(closeBridge)
	stream, err := client.StartStreaming(callbackContext(t))
	if err != nil {
		t.Fatalf("startStreaming: %v", err)
	}
	for _, id := range []string{"1", "2", "3"} {
		if err := stream.Send(&cepb.CloudEvent{Id: id}); err != nil {
			t.Fatalf("send %s: %v", id, err)
		}
		if ce, err := stream.Recv(); err != nil || ce.Id != id {
			t.Fatalf("receive = %v, %v; want %s", ce, err, id)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("close send: %v", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Errorf("at the end: %v, want EOF", err)
	}
	if got := stream.Trailer().Get("after"); len(got) != 1 || got[0] != "all" {
		t.Errorf("trailer = %q, want all", got)
	}
}

// An error status arrives as the server gave it: from a call that has answered
// nothing, whose status travels in the header, and from one whose client is
// still sending. Repeated, because a status in the header is lost if the header
// leaves before the end of the answer is known.
func TestGRPCOverHTTP_ErrorStatus(t *testing.T) {
	client, closeBridge := overHTTP(t, newEchoServer(t), 0)
	t.Cleanup(closeBridge)
	ctx := callbackContext(t)
	for range 300 {
		if _, err := client.EntityModelManage(ctx, &cepb.CloudEvent{}); status.Code(err) != codes.Unimplemented {
			t.Fatalf("a method the server lacks: %v, want Unimplemented", err)
		}
		stream, err := client.StartStreaming(ctx)
		if err != nil {
			t.Fatalf("startStreaming: %v", err)
		}
		if err := stream.Send(&cepb.CloudEvent{Id: "fail"}); err != nil {
			t.Fatalf("send: %v", err)
		}
		_, err = stream.Recv()
		if s := status.Convert(err); s.Code() != codes.DataLoss || s.Message() != "50% lost: ü" {
			t.Fatalf("a stream that failed: %v, want DataLoss", err)
		}
	}
}

// gate is a server whose call says when it runs and ends when it is let go or
// its context ends.
type gate struct {
	cyodapb.UnimplementedCloudEventsServiceServer
	running chan struct{}
	release chan struct{}
	ended   chan error
}

func newGate() *gate {
	return &gate{running: make(chan struct{}), release: make(chan struct{}), ended: make(chan error, 1)}
}

func (g *gate) EntityManage(ctx context.Context, ce *cepb.CloudEvent) (*cepb.CloudEvent, error) {
	close(g.running)
	select {
	case <-g.release:
	case <-ctx.Done():
	}
	g.ended <- ctx.Err()
	return ce, ctx.Err()
}

func (g *gate) StartStreaming(s googlegrpc.BidiStreamingServer[cepb.CloudEvent, cepb.CloudEvent]) error {
	for {
		if _, err := s.Recv(); err != nil {
			return nil
		}
	}
}

func TestGRPCOverHTTP_Cancellation(t *testing.T) {
	g := newGate()
	s := googlegrpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(s, g)
	t.Cleanup(s.Stop)
	client, closeBridge := overHTTP(t, s, 0)
	t.Cleanup(closeBridge)
	ctx, cancel := context.WithCancel(callbackContext(t))
	go func() {
		<-g.running
		cancel()
	}()
	if _, err := client.EntityManage(ctx, &cepb.CloudEvent{}); status.Code(err) != codes.Canceled {
		t.Errorf("client: %v, want Canceled", err)
	}
	select {
	case err := <-g.ended:
		if err != context.Canceled {
			t.Errorf("server: %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the abandoned call still runs on the server")
	}
}

func TestGRPCOverHTTP_DrainsOnGracefulStop(t *testing.T) {
	g := newGate()
	s := googlegrpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(s, g)
	t.Cleanup(s.Stop)
	client, closeBridge := overHTTP(t, s, 0)
	ctx := callbackContext(t)
	answered := make(chan error, 1)
	go func() {
		ce, err := client.EntityManage(ctx, &cepb.CloudEvent{Id: "last"})
		if err == nil && ce.Id != "last" {
			err = status.Error(codes.Internal, "another answer")
		}
		answered <- err
	}()
	<-g.running
	stopped := make(chan struct{})
	go func() {
		s.GracefulStop()
		close(stopped)
	}()

	// The server takes nothing new while the call is in progress.
	for {
		_, err := client.EntityModelManage(ctx, &cepb.CloudEvent{})
		if status.Code(err) == codes.Unavailable {
			break
		}
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("a call to a stopping server: %v, want Unavailable", err)
		}
	}
	select {
	case <-stopped:
		t.Fatal("the graceful stop did not wait for the call in progress")
	case err := <-answered:
		t.Fatalf("the call in progress ended: %v", err)
	default:
	}
	close(g.release)
	if err := <-answered; err != nil {
		t.Errorf("the call in progress: %v", err)
	}
	<-stopped
	closeBridge()
}

// The HTTP server's own read and write timeouts would cut a long stream.
func TestGRPCOverHTTP_OutlivesTheServersTimeouts(t *testing.T) {
	const limit = time.Second // the request itself has to arrive within it
	client, closeBridge := overHTTP(t, newEchoServer(t), limit)
	t.Cleanup(closeBridge)
	stream, err := client.StartStreaming(callbackContext(t))
	if err != nil {
		t.Fatalf("startStreaming: %v", err)
	}
	for i := range 2 {
		if err := stream.Send(&cepb.CloudEvent{Id: "x"}); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		if _, err := stream.Recv(); err != nil {
			t.Fatalf("receive %d: %v", i, err)
		}
		time.Sleep(limit + limit/2)
	}
}

// No connection or goroutine outlives its request, or the bridge: synctest.Test
// fails on a goroutine that is left, and closing the bridge ends no request.
func TestGRPCOverHTTP_CloseFreesTheBridge(t *testing.T) {
	for name, stop := range map[string]func(*googlegrpc.Server){
		"after a graceful stop":  (*googlegrpc.Server).GracefulStop,
		"of a server that is up": func(*googlegrpc.Server) {},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := googlegrpc.NewServer()
				cyodapb.RegisterCloudEventsServiceServer(s, echoServer{})
				h, closeBridge := GRPCOverHTTP(s, anyCaller)
				client := cyodapb.NewCloudEventsServiceClient(callbackClient(t, NewCallbackDoor(http.NotFoundHandler(), http.HandlerFunc(h.ServeCallback)), thisPass))
				ctx := metadata.AppendToOutgoingContext(t.Context(), "tx-token", thisPass)
				if _, err := client.EntityManage(ctx, &cepb.CloudEvent{}); err != nil {
					t.Errorf("entityManage: %v", err)
				}
				expired := newGRPCRequest(t.Context(), http.MethodPost, nil)
				expired.Body, _ = io.Pipe()
				expired.ContentLength = -1
				expired.Header.Set("Grpc-Timeout", "1S")
				h.ServeHTTP(limitedRecorder{httptest.NewRecorder()}, expired)
				stop(s)
				closeBridge()
			})
		})
	}
}

// net/http keeps a used connection reachable for some seconds. What it keeps of
// a request that has ended must be small. In the bubble those seconds do not
// pass, however long the test takes.
func TestGRPCOverHTTP_EndedRequestsHoldLittleMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requests = 500
		h, closeBridge := GRPCOverHTTP(newEchoServer(t), anyCaller)
		t.Cleanup(closeBridge)
		heap := func() int64 {
			synctest.Wait() // the gRPC server has let go of its ends
			runtime.GC()
			runtime.GC() // what a sync.Pool holds outlives the first
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return int64(m.HeapAlloc)
		}
		before := heap()
		for range requests {
			h.ServeHTTP(limitedRecorder{httptest.NewRecorder()}, newGRPCRequest(t.Context(), http.MethodPost, strings.NewReader("\x00\x00\x00\x00\x00")))
		}
		if each := (heap() - before) / requests; each >= bridgeBuffer {
			t.Errorf("%d bytes held for each ended request", each)
		}
	})
}

// The first token decides, as it does for the interceptors. The body is never
// read, and a client's path is not repeated in full in the log.
func TestGRPCOverHTTP_AuthenticatesFirst(t *testing.T) {
	h, closeBridge := GRPCOverHTTP(newEchoServer(t), healthTestAuth{})
	t.Cleanup(closeBridge)
	for name, tc := range map[string]struct {
		path   string
		tokens []string
		want   string
	}{
		"no token":           {cyodapb.CloudEventsService_EntityManage_FullMethodName, nil, "16"},
		"a bad token first":  {cyodapb.CloudEventsService_EntityManage_FullMethodName, []string{"Bearer bad", "Bearer m2m"}, "16"},
		"a good token first": {cyodapb.CloudEventsService_EntityManage_FullMethodName, []string{"Bearer m2m", "Bearer bad"}, "0"},
		"a long path":        {"/" + strings.Repeat("a", 100_000), nil, "16"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			var body io.Reader = strings.NewReader("\x00\x00\x00\x00\x00")
			if tc.want == "16" {
				body = iotest.ErrReader(errors.New("the body was read"))
			}
			r := newGRPCRequest(t.Context(), http.MethodPost, body)
			r.URL.Path = tc.path
			r.Header["Authorization"] = tc.tokens
			w := httptest.NewRecorder()
			h.ServeHTTP(limitedRecorder{w}, r)
			if got := w.Result().Trailer.Get("Grpc-Status"); got != tc.want {
				t.Errorf("status %q, want %s", got, tc.want)
			}
			refusals := logs.lines("WARN")
			if (len(refusals) == 1) != (tc.want == "16") || len(strings.Join(refusals, "")) > 1000 {
				t.Errorf("logged %.2000q", refusals)
			}
		})
	}
}

// A stream whose time limits cannot be lifted would be cut later, so it is
// refused at once. A ResponseRecorder has no limits to lift. The client gets the
// ticket under which the reason is logged.
func TestGRPCOverHTTP_RefusesWhenTheLimitsStay(t *testing.T) {
	logs := captureLogs(t)
	h, closeBridge := GRPCOverHTTP(newEchoServer(t), anyCaller)
	t.Cleanup(closeBridge)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, cyodapb.CloudEventsService_EntityManage_FullMethodName, nil))
	if got := w.Result().Trailer.Get("Grpc-Status"); got != "13" {
		t.Errorf("status %q, want 13, Internal", got)
	}
	message, err := url.PathUnescape(w.Result().Trailer.Get("Grpc-Message"))
	if err != nil {
		t.Fatal(err)
	}
	_, ticket, _ := strings.Cut(message, "[ticket: ")
	ticket = strings.TrimSuffix(ticket, "]")
	lines := logs.lines("ERROR")
	if len(ticket) != 36 || len(lines) != 1 || !strings.Contains(lines[0], ticket) {
		t.Errorf("message %q, logged %q; want one line with the client's ticket", message, lines)
	}
}

// limitedRecorder is a ResponseRecorder with time limits to lift.
type limitedRecorder struct{ *httptest.ResponseRecorder }

func (limitedRecorder) SetReadDeadline(time.Time) error  { return nil }
func (limitedRecorder) SetWriteDeadline(time.Time) error { return nil }

func newGRPCRequest(ctx context.Context, method string, body io.Reader) *http.Request {
	r := httptest.NewRequestWithContext(ctx, method, cyodapb.CloudEventsService_EntityManage_FullMethodName, body)
	r.ProtoMajor = 2
	r.Header.Set("Content-Type", "application/grpc")
	return r
}

// Only the loss of the gRPC server is logged at ERROR. Nothing a client sends
// or leaves out is, whatever comes of its request.
func TestGRPCOverHTTP_RequestNotForwarded(t *testing.T) {
	const empty = "\x00\x00\x00\x00\x00" // an empty gRPC message
	up := func(*googlegrpc.Server) {}
	down := (*googlegrpc.Server).Stop
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	unfinished, _ := io.Pipe() // a body the client leaves open
	post := func(ctx context.Context, change func(*http.Request)) *http.Request {
		r := newGRPCRequest(ctx, http.MethodPost, strings.NewReader(empty))
		change(r)
		return r
	}
	for name, tc := range map[string]struct {
		prepare func(*googlegrpc.Server)
		request *http.Request
		want    codes.Code
		errors  int
	}{
		"the server has stopped": {down, post(t.Context(), func(*http.Request) {}), codes.Unavailable, 1},
		"the server has stopped, a long name": {down, post(t.Context(), func(r *http.Request) {
			r.URL.Path = "/" + strings.Repeat("x", 700<<10)
		}), codes.Unavailable, 1},
		"the client has cancelled": {up, post(gone, func(*http.Request) {}), codes.Canceled, 0},
		"the client's body breaks off": {up,
			newGRPCRequest(t.Context(), http.MethodPost, iotest.ErrReader(errors.New("stream reset"))), codes.Unavailable, 0},
		"the client's deadline expires": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("Grpc-Timeout", "50m")
			r.Body, r.ContentLength = unfinished, -1
		}), codes.DeadlineExceeded, 0},
		"a deadline of zero": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("Grpc-Timeout", "0n")
		}), codes.DeadlineExceeded, 0},
		"a deadline beyond all time": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("Grpc-Timeout", "99999999H")
		}), codes.OK, 0},
		"a malformed deadline": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("Grpc-Timeout", "soon")
		}), codes.Internal, 0},
		"an invalid host": {up, post(t.Context(), func(r *http.Request) { r.Host = "no host/ at all" }), codes.OK, 0},
		"a header HTTP/2 does not know": {up, post(t.Context(), func(r *http.Request) {
			r.Header["Upgrade"] = []string{"a", "b"}
		}), codes.OK, 0},
		"a header value with a line break": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("X-Any", "a\r\nb")
		}), codes.Unavailable, 0},
		"a TE other than trailers": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("Te", "gzip")
		}), codes.OK, 0},
		"binary metadata that is not": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("Any-Bin", "%%%")
		}), codes.Internal, 0},
		"the largest header net/http lets in": {up, post(t.Context(), func(r *http.Request) {
			r.Header.Set("X-Any", strings.Repeat("x", http.DefaultMaxHeaderBytes))
		}), codes.OK, 0},
		"not a POST": {down, newGRPCRequest(t.Context(), http.MethodGet, nil), codes.InvalidArgument, 0},
		"a CONNECT":  {down, newGRPCRequest(t.Context(), http.MethodConnect, nil), codes.InvalidArgument, 0},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			s := newEchoServer(t)
			h, closeBridge := GRPCOverHTTP(s, anyCaller)
			t.Cleanup(closeBridge)
			tc.prepare(s)
			w := limitedRecorder{httptest.NewRecorder()}
			h.ServeHTTP(w, tc.request)
			resp := w.Result()
			got := resp.Trailer.Get("Grpc-Status")
			if got == "" { // an answer without a message has its status in the header
				got = resp.Header.Get("Grpc-Status")
			}
			if got != strconv.Itoa(int(tc.want)) {
				t.Errorf("status %q, want %d, %v", got, tc.want, tc.want)
			}
			lines := logs.lines("ERROR")
			if len(lines) != tc.errors {
				t.Errorf("%d lines at ERROR, want %d: %.300q", len(lines), tc.errors, lines)
			}
			for _, line := range append(lines, logs.lines("WARN")...) {
				if len(line) > 1<<10 {
					t.Errorf("a line of %d bytes: %.300q", len(line), line)
				}
			}
			if warned := logs.lines("WARN"); len(warned) != 0 {
				t.Errorf("logged at WARN: %.300q, want nothing", warned)
			}
		})
	}
}

// The deadline of an ordinary client ends the call on both sides at about the
// same time.
func TestGRPCOverHTTP_ExpiredCallsAreNotLogged(t *testing.T) {
	logs := captureLogs(t)
	client, closeBridge := overHTTP(t, newEchoServer(t), 0)
	t.Cleanup(closeBridge)
	var calls sync.WaitGroup
	for range 40 {
		calls.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			stream, err := client.StartStreaming(ctx)
			if err == nil {
				_, err = stream.Recv()
			}
			if status.Code(err) != codes.DeadlineExceeded {
				t.Errorf("an expired call: %v, want DeadlineExceeded", err)
			}
		})
	}
	calls.Wait()
	// A call after them all: the server still answers.
	if _, err := client.EntityManage(callbackContext(t), &cepb.CloudEvent{}); err != nil {
		t.Errorf("a call after the expired ones: %v", err)
	}
	if lines := logs.lines("ERROR"); len(lines) != 0 {
		t.Errorf("%d lines at ERROR, want none: %.300q", len(lines), lines)
	}
}

// Nothing a client does to the connection its call has to the gRPC server
// reaches another client's call. The gRPC server ends a connection on a request
// with trailers, and on pings that come too often: the bridge's transport sends
// one when a call is abandoned unanswered, and the server's early refusal of
// the next call does not count as an answer to it.
func TestGRPCOverHTTP_ClientCannotBreakAnothersCall(t *testing.T) {
	abandon := func(t *testing.T, h http.Handler) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		defer cancel()
		unfinished, _ := io.Pipe()
		r := newGRPCRequest(ctx, http.MethodPost, unfinished)
		r.URL.Path = cyodapb.CloudEventsService_StartStreaming_FullMethodName
		h.ServeHTTP(limitedRecorder{httptest.NewRecorder()}, r)
	}
	send := func(change func(*http.Request)) func(*testing.T, http.Handler) {
		return func(t *testing.T, h http.Handler) {
			r := newGRPCRequest(t.Context(), http.MethodPost, strings.NewReader("\x00\x00\x00\x00\x00"))
			r.URL.Path = cyodapb.CloudEventsService_StartStreaming_FullMethodName
			change(r)
			h.ServeHTTP(limitedRecorder{httptest.NewRecorder()}, r)
		}
	}
	for name, attack := range map[string]func(*testing.T, http.Handler){
		"trailers":            send(func(r *http.Request) { r.Trailer = http.Header{"X-Any": {"x"}} }),
		"a malformed timeout": send(func(r *http.Request) { r.Header.Set("Grpc-Timeout", "soon") }),
		"a timeout of zero":   send(func(r *http.Request) { r.Header.Set("Grpc-Timeout", "0n") }),
		"invalid metadata":    send(func(r *http.Request) { r.Header.Set("Any-Bin", "%%%") }),
		"an unknown method":   send(func(r *http.Request) { r.URL.Path = "/none/none" }),
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			g := newGate()
			s := googlegrpc.NewServer(googlegrpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}))
			cyodapb.RegisterCloudEventsServiceServer(s, g)
			t.Cleanup(s.Stop)
			h, closeBridge := GRPCOverHTTP(s, anyCaller)
			t.Cleanup(closeBridge)
			client := cyodapb.NewCloudEventsServiceClient(grpcClientOf(t, h, 0))
			ctx := callbackContext(t)
			answered := make(chan error, 1)
			go func() {
				_, err := client.EntityManage(ctx, &cepb.CloudEvent{})
				answered <- err
			}()
			<-g.running
			for range 20 {
				abandon(t, h)
				attack(t, h)
			}
			close(g.release)
			if err := <-answered; err != nil {
				t.Errorf("the other client's call: %v", err)
			}
			if lines := logs.lines("ERROR"); len(lines) != 0 {
				t.Errorf("%d lines at ERROR, want none: %.300q", len(lines), lines)
			}
		})
	}
}

// Clients that keep calling a server that has stopped do not fill the log.
func TestGRPCOverHTTP_StoppedServerIsLoggedOnce(t *testing.T) {
	logs := captureLogs(t)
	s := newEchoServer(t)
	h, closeBridge := GRPCOverHTTP(s, anyCaller)
	t.Cleanup(closeBridge)
	s.Stop()
	for range 3 {
		h.ServeHTTP(limitedRecorder{httptest.NewRecorder()}, newGRPCRequest(t.Context(), http.MethodPost, nil))
	}
	if lines := logs.lines("ERROR"); len(lines) != 1 {
		t.Errorf("logged at ERROR: %q, want one line", lines)
	}
}

// A shutdown closes the bridge and then stops the server. What clients still
// send is refused, and is no failure of this node.
func TestGRPCOverHTTP_ShutdownIsNotLogged(t *testing.T) {
	logs := captureLogs(t)
	g := newGate()
	s := googlegrpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(s, g)
	t.Cleanup(s.Stop)
	client, closeBridge := overHTTP(t, s, 0)
	ctx := callbackContext(t)
	broken := make(chan error, 1)
	go func() {
		_, err := client.EntityManage(ctx, &cepb.CloudEvent{})
		broken <- err
	}()
	<-g.running
	closeBridge()
	if _, err := client.EntityModelManage(ctx, &cepb.CloudEvent{}); status.Code(err) != codes.Unavailable {
		t.Errorf("a call after the close: %v, want Unavailable", err)
	}
	s.Stop()
	if err := <-broken; status.Code(err) != codes.Unavailable {
		t.Errorf("a call the stop broke off: %v, want Unavailable", err)
	}
	if lines := logs.lines("ERROR"); len(lines) != 0 {
		t.Errorf("logged at ERROR: %q, want nothing", lines)
	}
}

func TestGRPCOverHTTP_ServerStopsDuringACall(t *testing.T) {
	logs := captureLogs(t)
	g := newGate()
	s := googlegrpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(s, g)
	client, closeBridge := overHTTP(t, s, 0)
	t.Cleanup(closeBridge)
	go func() {
		<-g.running
		s.Stop()
	}()
	if _, err := client.EntityManage(callbackContext(t), &cepb.CloudEvent{}); status.Code(err) != codes.Unavailable {
		t.Errorf("a call the server broke off: %v, want Unavailable", err)
	}
	if lines := logs.lines("ERROR"); len(lines) != 1 {
		t.Errorf("logged at ERROR: %q, want one line", lines)
	}
}

// The client of a stream that a stop breaks off learns what the client of the
// gRPC port does: another try, elsewhere, may succeed.
func TestGRPCOverHTTP_ServerStopsDuringAStream(t *testing.T) {
	s := newEchoServer(t)
	client, closeBridge := overHTTP(t, s, 0)
	stream, err := client.StartStreaming(callbackContext(t))
	if err != nil {
		t.Fatalf("startStreaming: %v", err)
	}
	if err := stream.Send(&cepb.CloudEvent{Id: "1"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("receive: %v", err)
	}
	closeBridge()
	s.Stop()
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("a stream the server broke off: %v, want Unavailable", err)
	}
}

// A request whose client is slow to read the end of its answer is in progress
// after the gRPC server has drained. Finish waits for it, and ends it when the
// time is up: on the HTTP port and on a callout's stream.
func TestGRPCOverHTTP_Finish(t *testing.T) {
	const size = 20 << 10
	h, closeBridge := GRPCOverHTTP(newEchoServer(t), anyCaller)
	closeBridge()
	h.Finish(t.Context()) // returns when there is nothing to wait for

	for door, serve := range map[string]func(t *testing.T, h http.Handler) *http.Transport{
		"HTTP port": func(t *testing.T, h http.Handler) *http.Transport {
			srv := httptest.NewUnstartedServer(h)
			srv.Config.Protocols = new(http.Protocols)
			srv.Config.Protocols.SetUnencryptedHTTP2(true)
			srv.Start()
			t.Cleanup(srv.Close)
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			return h2cTransport(conn)
		},
		"callout's stream": func(t *testing.T, h http.Handler) *http.Transport {
			pnode, cnode := callbackConn(t)
			t.Cleanup(NewCallbackDoor(http.NotFoundHandler(), h).Serve(pnode, thisPass))
			return h2cTransport(cnode)
		},
	} {
		for name, reads := range map[string]bool{"a client that reads on": true, "a client that does not": false} {
			t.Run(door+", "+name, func(t *testing.T) {
				s := newEchoServer(t)
				h, closeBridge := GRPCOverHTTP(s, anyCaller)
				tr := serve(t, h)
				tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 1 << 10}
				t.Cleanup(tr.CloseIdleConnections)
				message, err := proto.Marshal(&cepb.CloudEvent{Id: strings.Repeat("x", size)})
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequestWithContext(callbackContext(t), http.MethodPost, "http://pnode"+cyodapb.CloudEventsService_EntityManage_FullMethodName,
					bytes.NewReader(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/grpc")
				req.Header.Set(proxy.GRPCTxTokenKey, thisPass)
				resp, err := (&http.Client{Transport: tr}).Do(req)
				if err != nil {
					t.Fatalf("entityManage: %v", err)
				}
				defer resp.Body.Close()

				closeBridge()
				s.GracefulStop() // the server has handed over the whole answer
				ctx, timeUp := context.WithCancel(t.Context())
				defer timeUp()
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					h.Finish(ctx)
				}()
				select {
				case <-finished:
					t.Fatal("Finish did not wait for the answer to be read")
				case <-time.After(100 * time.Millisecond):
				}
				if !reads {
					timeUp()
				}
				if reads {
					n, err := io.Copy(io.Discard, resp.Body)
					if err != nil || n < size || resp.Trailer.Get("Grpc-Status") != "0" {
						t.Errorf("%d bytes, status %q, %v; want the whole answer", n, resp.Trailer.Get("Grpc-Status"), err)
					}
				}
				select {
				case <-finished:
				case <-time.After(10 * time.Second):
					t.Fatal("Finish still waits")
				}
				if !reads {
					time.Sleep(2 * lastWrite)
				}
				if n, err := io.Copy(io.Discard, resp.Body); !reads && (err == nil || n >= size) {
					t.Errorf("%d bytes, %v; want an answer that breaks off", n, err)
				}
			})
		}
	}
}

// floodServer answers with 16 MiB in messages of 16 KiB and counts what it has
// handed over.
type floodServer struct {
	cyodapb.UnimplementedCloudEventsServiceServer
	sent *atomic.Int64
}

func (f floodServer) EntitySearchCollection(_ *cepb.CloudEvent, s googlegrpc.ServerStreamingServer[cepb.CloudEvent]) error {
	const size = 16 << 10
	ce := &cepb.CloudEvent{Data: &cepb.CloudEvent_BinaryData{BinaryData: make([]byte, size)}}
	for range 1024 {
		if err := s.Send(ce); err != nil {
			return err
		}
		f.sent.Add(size)
	}
	return nil
}

// stalledRecorder is the writer of an answer whose client reads nothing.
type stalledRecorder struct {
	limitedRecorder
	release chan struct{}
}

func (s stalledRecorder) Write(p []byte) (int, error) {
	<-s.release
	return s.ResponseRecorder.Write(p)
}

// An answer the client leaves unread stops the server; it is not collected in
// memory.
func TestGRPCOverHTTP_UnreadAnswerIsNotCollected(t *testing.T) {
	var sent atomic.Int64
	s := googlegrpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(s, floodServer{sent: &sent})
	t.Cleanup(s.Stop)
	h, closeBridge := GRPCOverHTTP(s, anyCaller)
	t.Cleanup(closeBridge)
	r := newGRPCRequest(t.Context(), http.MethodPost, strings.NewReader("\x00\x00\x00\x00\x00"))
	r.URL.Path = cyodapb.CloudEventsService_EntitySearchCollection_FullMethodName
	w := stalledRecorder{limitedRecorder{httptest.NewRecorder()}, make(chan struct{})}
	served := make(chan struct{})
	go func() {
		defer close(served)
		h.ServeHTTP(w, r)
	}()

	// Wait until the server gets nothing more off its hands. Not in a synctest
	// bubble: the proxy holds a mutex during the stalled write.
	for before := int64(-1); before <= 0 || before != sent.Load(); {
		before = sent.Load()
		time.Sleep(100 * time.Millisecond)
	}
	if got := sent.Load(); got > 512<<10 {
		t.Errorf("%d bytes taken of an answer nobody reads, want at most 512 KiB", got)
	}
	close(w.release)
	<-served
	if got := sent.Load(); got != 16<<20 {
		t.Errorf("%d bytes sent in the end, want 16 MiB", got)
	}
}

// A message is far larger than what may be under way unread.
func TestGRPCOverHTTP_LargeMessage(t *testing.T) {
	const size, limit = 16 << 20, 17 << 20
	s := googlegrpc.NewServer(googlegrpc.MaxRecvMsgSize(limit))
	cyodapb.RegisterCloudEventsServiceServer(s, echoServer{})
	t.Cleanup(s.Stop)
	client, closeBridge := overHTTP(t, s, 0)
	t.Cleanup(closeBridge)
	stream, err := client.StartStreaming(callbackContext(t), googlegrpc.MaxCallRecvMsgSize(limit))
	if err != nil {
		t.Fatalf("startStreaming: %v", err)
	}
	body := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	if err := stream.Send(&cepb.CloudEvent{Data: &cepb.CloudEvent_BinaryData{BinaryData: body}}); err != nil {
		t.Fatalf("send: %v", err)
	}
	ce, err := stream.Recv()
	if err != nil || !bytes.Equal(ce.GetBinaryData(), body) {
		t.Errorf("answered %d bytes, %v; want the %d sent", len(ce.GetBinaryData()), err, size)
	}
}

func TestIsGRPC(t *testing.T) {
	for _, tc := range []struct {
		major       int
		contentType string
		want        bool
	}{
		{2, "application/grpc", true},
		{2, "application/grpc+proto", true},
		{2, "application/grpc;charset=utf-8", true},
		{1, "application/grpc", false},
		{2, "application/grpc-web", false},
		{2, "application/json", false},
		{2, "", false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.ProtoMajor = tc.major
		r.Header.Set("Content-Type", tc.contentType)
		if got := IsGRPC(r); got != tc.want {
			t.Errorf("IsGRPC(HTTP/%d, %q) = %v, want %v", tc.major, tc.contentType, got, tc.want)
		}
	}
}
