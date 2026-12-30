package grpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/cluster/proxy"
)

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
	h, closeBridge := GRPCOverHTTP(s)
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
	const limit = 100 * time.Millisecond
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
		time.Sleep(3 * limit)
	}
}

// synctest.Test fails on a goroutine that is left.
func TestGRPCOverHTTP_CloseFreesTheBridge(t *testing.T) {
	for name, stop := range map[string]func(*googlegrpc.Server){
		"after a graceful stop":  (*googlegrpc.Server).GracefulStop,
		"of a server that is up": func(*googlegrpc.Server) {},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := googlegrpc.NewServer()
				cyodapb.RegisterCloudEventsServiceServer(s, echoServer{})
				h, closeBridge := GRPCOverHTTP(s)
				client := cyodapb.NewCloudEventsServiceClient(callbackClient(t, NewCallbackDoor(http.NotFoundHandler(), h), thisPass))
				ctx := metadata.AppendToOutgoingContext(t.Context(), "tx-token", thisPass)
				if _, err := client.EntityManage(ctx, &cepb.CloudEvent{}); err != nil {
					t.Errorf("entityManage: %v", err)
				}
				stop(s)
				closeBridge()
			})
		})
	}
}

// A stream whose time limits cannot be lifted would be cut later, so it is
// refused at once. A ResponseRecorder has no limits to lift.
func TestGRPCOverHTTP_RefusesWhenTheLimitsStay(t *testing.T) {
	h, closeBridge := GRPCOverHTTP(newEchoServer(t))
	t.Cleanup(closeBridge)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, cyodapb.CloudEventsService_EntityManage_FullMethodName, nil))
	if got := w.Result().Trailer.Get("Grpc-Status"); got != "13" {
		t.Errorf("status %q, want 13, Internal", got)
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

// Only a failure on the server's side is logged as one.
func TestGRPCOverHTTP_RequestNotForwarded(t *testing.T) {
	up := func(*googlegrpc.Server) {}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		prepare func(*googlegrpc.Server)
		request *http.Request
		want    codes.Code
		errors  int
	}{
		"the server has stopped": {(*googlegrpc.Server).Stop,
			newGRPCRequest(t.Context(), http.MethodPost, strings.NewReader("\x00\x00\x00\x00\x00")), codes.Unavailable, 1},
		"the client has cancelled": {up,
			newGRPCRequest(gone, http.MethodPost, strings.NewReader("\x00\x00\x00\x00\x00")), codes.Unavailable, 0},
		"the client's body breaks off": {up,
			newGRPCRequest(t.Context(), http.MethodPost, iotest.ErrReader(errors.New("stream reset"))), codes.Unavailable, 0},
		"not a POST": {(*googlegrpc.Server).Stop,
			newGRPCRequest(t.Context(), http.MethodGet, nil), codes.InvalidArgument, 0},
		"a CONNECT": {(*googlegrpc.Server).Stop,
			newGRPCRequest(t.Context(), http.MethodConnect, nil), codes.InvalidArgument, 0},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			s := newEchoServer(t)
			h, closeBridge := GRPCOverHTTP(s)
			t.Cleanup(closeBridge)
			tc.prepare(s)
			w := limitedRecorder{httptest.NewRecorder()}
			h.ServeHTTP(w, tc.request)
			if got := w.Result().Trailer.Get("Grpc-Status"); got != strconv.Itoa(int(tc.want)) {
				t.Errorf("status %q, want %d, %v", got, tc.want, tc.want)
			}
			if got := logs.lines("ERROR"); len(got) != tc.errors {
				t.Errorf("logged at ERROR: %q, want %d lines", got, tc.errors)
			}
			if got := logs.lines("WARN"); len(got) != 0 {
				t.Errorf("logged at WARN: %q, want nothing", got)
			}
		})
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
	h, closeBridge := GRPCOverHTTP(s)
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
