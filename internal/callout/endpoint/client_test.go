// The test binary trusts the certificate authority of these tests in place of
// the system's.
//go:debug x509usefallbackroots=1

package endpoint_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

const patience = time.Minute // for what must happen, and soon

// settle gives the last frames of a stream the time to arrive.
func settle() { time.Sleep(500 * time.Millisecond) }

type calloutServer = cyodapb.CalloutService_CalloutServer

// cnode is a compute node that does what serve says with each stream.
type cnode struct {
	cyodapb.UnimplementedCalloutServiceServer
	serve func(calloutServer) error
}

func (n cnode) Callout(s calloutServer) error { return n.serve(s) }

// listener counts the connections it accepts and what comes in on them.
type listener struct {
	net.Listener
	accepted atomic.Int32
	received atomic.Int64
	ended    atomic.Int32 // connections the client has closed
	conns    sync.Map     // by remote address
}

type countedConn struct {
	net.Conn
	lis *listener
}

func (c countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.lis.received.Add(int64(n))
	if err == io.EOF {
		c.lis.ended.Add(1)
	}
	return n, err
}

func (l *listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepted.Add(1)
	l.conns.Store(c.RemoteAddr().String(), c)
	return countedConn{c, l}, nil
}

func (l *listener) url() string { return "http://" + l.Addr().String() }

func listen(t *testing.T, addr string) *listener {
	t.Helper()
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { lis.Close() })
	return &listener{Listener: lis}
}

func serveCnode(t *testing.T, lis net.Listener, serve func(calloutServer) error, opts ...grpc.ServerOption) *grpc.Server {
	t.Helper()
	gs := grpc.NewServer(append([]grpc.ServerOption{grpc.MaxRecvMsgSize(calloutstream.MaxMessage)}, opts...)...)
	cyodapb.RegisterCalloutServiceServer(gs, cnode{serve: serve})
	go gs.Serve(lis)
	t.Cleanup(gs.Stop)
	return gs
}

func startCnode(t *testing.T, serve func(calloutServer) error, opts ...grpc.ServerOption) *listener {
	t.Helper()
	lis := listen(t, "127.0.0.1:0")
	serveCnode(t, lis, serve, opts...)
	return lis
}

func newClient(t *testing.T, o endpoint.Options) *endpoint.Client {
	t.Helper()
	c := endpoint.NewClient(o)
	t.Cleanup(func() { c.Close() })
	return c
}

func at(url string) *internalgrpc.Endpoint {
	return &internalgrpc.Endpoint{Name: "orders", TenantID: "acme", URL: url, Login: endpoint.LoginNone}
}

func within(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// open opens a stream as the dispatcher does: the context ends right after.
func open(t *testing.T, c *endpoint.Client, url string) internalgrpc.EndpointStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	s, err := c.Open(ctx, at(url))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

// await returns what the compute node reports.
func await[T any](t *testing.T, reports <-chan T) T {
	t.Helper()
	select {
	case r := <-reports:
		return r
	case <-time.After(patience):
		t.Fatal("nothing came from the compute node")
		panic("unreachable")
	}
}

func sendReady(s calloutServer) error {
	return s.Send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Ready{Ready: &cyodapb.Ready{}}})
}

// readyThenWait is a compute node that never gets further than ready.
func readyThenWait(s calloutServer) error {
	if err := sendReady(s); err != nil {
		return err
	}
	<-s.Context().Done()
	return nil
}

func sendAnswer(s calloutServer, text string) error {
	return s.Send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Answer{Answer: event(text)}})
}

// echo answers the work with its own text.
func echo(s calloutServer) error {
	if err := sendReady(s); err != nil {
		return err
	}
	f, err := s.Recv()
	if err != nil {
		return err
	}
	return sendAnswer(s, f.GetWork().GetTextData())
}

func event(text string) *cepb.CloudEvent {
	return &cepb.CloudEvent{Id: "1", Source: "test", SpecVersion: "1.0", Type: "T", Data: &cepb.CloudEvent_TextData{TextData: text}}
}

func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// The authorities of the tests' certificates: the binary trusts one of them.
var trustedCA, otherCA = newCA(), newCA()

func init() {
	pool := x509.NewCertPool()
	pool.AddCert(trustedCA.Leaf)
	x509.SetFallbackRoots(pool)
}

func newCA() tls.Certificate {
	return newCert(&x509.Certificate{IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil)
}

func serverCert(ca tls.Certificate) tls.Certificate {
	return newCert(&x509.Certificate{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, &ca)
}

func newCert(tmpl *x509.Certificate, ca *tls.Certificate) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	tmpl.Subject = pkix.Name{CommonName: "test"}
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	parent, signer := tmpl, any(key)
	if ca != nil {
		parent, signer = ca.Leaf, ca.PrivateKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		panic(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

func TestOpen_SendsTheCalloutToken(t *testing.T) {
	seen := make(chan metadata.MD, 1)
	lis := startCnode(t, func(s calloutServer) error {
		md, _ := metadata.FromIncomingContext(s.Context())
		seen <- md
		return readyThenWait(s)
	})
	c := newClient(t, endpoint.Options{Token: func(_ context.Context, aud string, tenant spi.TenantID) (string, error) {
		if aud != lis.url() || tenant != "acme" {
			t.Errorf("token asked for %q of %q, want %q of acme", aud, tenant, lis.url())
		}
		return "the-token", nil
	}})
	open(t, c, lis.url()).Close()
	md := await(t, seen)
	if got := md.Get(calloutstream.TokenKey); len(got) != 1 || got[0] != "the-token" {
		t.Errorf("%s = %q, want the token once", calloutstream.TokenKey, got)
	}
	if got := md.Get("x-serverless-authorization"); len(got) != 0 {
		t.Errorf("a platform login was sent without one being configured: %q", got)
	}
}

func TestOpen_SendsNoTokenWithoutASource(t *testing.T) {
	seen := make(chan metadata.MD, 1)
	lis := startCnode(t, func(s calloutServer) error {
		md, _ := metadata.FromIncomingContext(s.Context())
		seen <- md
		return readyThenWait(s)
	})
	open(t, newClient(t, endpoint.Options{}), lis.url()).Close()
	if got := await(t, seen).Get(calloutstream.TokenKey); len(got) != 0 {
		t.Errorf("%s = %q, want none", calloutstream.TokenKey, got)
	}
}

func TestOpen_OverTLS(t *testing.T) {
	lis := listen(t, "127.0.0.1:0")
	cert := serverCert(trustedCA)
	serveCnode(t, lis, echo, grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	open(t, newClient(t, endpoint.Options{}), "https://"+lis.Addr().String()).Close()
}

// A failure that is known must not wait for the ready budget to end, or the
// callout has no time left for another endpoint.
func TestOpen_FailsWellBeforeTheBudgetEnds(t *testing.T) {
	refuse := func(code codes.Code) func(*testing.T) string {
		return func(t *testing.T) string {
			return startCnode(t, func(calloutServer) error { return status.Error(code, "no") }).url()
		}
	}
	overTLS := func(cert tls.Certificate, protocols ...string) func(*testing.T) string {
		return func(t *testing.T) string {
			lis := tls.NewListener(listen(t, "127.0.0.1:0"), &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: protocols})
			srv := &http.Server{ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}
			go srv.Serve(lis)
			t.Cleanup(func() { srv.Close() })
			return "https://" + lis.Addr().String()
		}
	}
	for name, tc := range map[string]struct {
		start func(*testing.T) string
		want  string // in the error
	}{
		"unauthenticated": {refuse(codes.Unauthenticated), "Unauthenticated"},
		"unavailable":     {refuse(codes.Unavailable), "Unavailable"},
		"no such service": {func(t *testing.T) string {
			lis := listen(t, "127.0.0.1:0")
			gs := grpc.NewServer()
			go gs.Serve(lis)
			t.Cleanup(gs.Stop)
			return lis.url()
		}, "Unimplemented"},
		"connection refused": {func(t *testing.T) string {
			lis := listen(t, "127.0.0.1:0")
			lis.Close()
			return lis.url()
		}, "refused"},
		"certificate of an unknown authority": {overTLS(serverCert(otherCA), "h2"), "certificate"},
		"no HTTP/2 over TLS":                  {overTLS(serverCert(trustedCA)), "HTTP/2"},
		"an HTTP answer": {func(t *testing.T) string {
			lis := listen(t, "127.0.0.1:0")
			var h2c http.Protocols
			h2c.SetUnencryptedHTTP2(true)
			srv := &http.Server{Protocols: &h2c, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
			})}
			go srv.Serve(lis)
			t.Cleanup(func() { srv.Close() })
			return lis.url()
		}, "403"},
		"ended before ready": {func(t *testing.T) string {
			return startCnode(t, func(calloutServer) error { return nil }).url()
		}, "OK"},
		"another frame than ready": {func(t *testing.T) string {
			return startCnode(t, func(s calloutServer) error {
				if err := sendAnswer(s, "early"); err != nil {
					return err
				}
				<-s.Context().Done()
				return nil
			}).url()
		}, "not ready"},
	} {
		t.Run(name, func(t *testing.T) {
			url := tc.start(t)
			ctx := within(t, 2*patience)
			begin := time.Now()
			s, err := newClient(t, endpoint.Options{}).Open(ctx, at(url))
			if err == nil {
				s.Close()
				t.Fatal("Open succeeded")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to name %q", err, tc.want)
			}
			if took := time.Since(begin); took > patience/2 {
				t.Errorf("Open took %v: %v", took, err)
			}
		})
	}
}

func TestOpen_WaitsForReadyUntilTheContextEnds(t *testing.T) {
	silent := func(t *testing.T) string { // takes the connection and says nothing
		lis := listen(t, "127.0.0.1:0")
		go func() {
			for {
				if _, err := lis.Accept(); err != nil {
					return
				}
			}
		}()
		return lis.Addr().String()
	}
	for name, start := range map[string]func(*testing.T) string{
		"cnode not ready": func(t *testing.T) string {
			return startCnode(t, func(s calloutServer) error { <-s.Context().Done(); return nil }).url()
		},
		"silent server":     func(t *testing.T) string { return "http://" + silent(t) },
		"silent TLS server": func(t *testing.T) string { return "https://" + silent(t) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := within(t, 200*time.Millisecond)
			begin := time.Now()
			s, err := newClient(t, endpoint.Options{}).Open(ctx, at(start(t)))
			if err == nil {
				s.Close()
				t.Fatal("Open succeeded")
			}
			// The caller tells "not ready" from "not reached" by the context.
			if ctx.Err() == nil {
				t.Errorf("Open returned before its context ended: %v", err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err = %v, want the context's end as its cause", err)
			}
			if took := time.Since(begin); took > patience/2 {
				t.Errorf("Open took %v", took)
			}
		})
	}
}

func TestOpen_RetryDialsAfresh(t *testing.T) {
	down := listen(t, "127.0.0.1:0")
	addr := down.Addr().String()
	down.Close()
	c := newClient(t, endpoint.Options{})
	if s, err := c.Open(within(t, patience), at("http://"+addr)); err == nil {
		s.Close()
		t.Fatal("Open succeeded without a server")
	}
	time.Sleep(250 * time.Millisecond)
	serveCnode(t, listen(t, addr), readyThenWait)
	open(t, c, "http://"+addr).Close()
}

func TestOpen_AfterTheServerWasReplaced(t *testing.T) {
	first := listen(t, "127.0.0.1:0")
	gs := serveCnode(t, first, readyThenWait)
	c := newClient(t, endpoint.Options{})
	open(t, c, first.url()).Close()
	gs.Stop()
	serveCnode(t, listen(t, first.Addr().String()), readyThenWait)
	open(t, c, first.url()).Close()
}

// A kept connection can turn out broken only when it is used. That is not the
// endpoint's failure: the try makes a connection of its own.
func TestOpen_KeptConnectionBreaksWhenUsed(t *testing.T) {
	lis := listen(t, "127.0.0.1:0")
	var streams atomic.Int32
	serveCnode(t, lis, func(s calloutServer) error {
		if streams.Add(1) == 2 {
			p, _ := peer.FromContext(s.Context())
			conn, _ := lis.conns.Load(p.Addr.String())
			conn.(net.Conn).Close()
			return nil
		}
		return readyThenWait(s)
	})
	c := newClient(t, endpoint.Options{})
	open(t, c, lis.url()).Close()
	open(t, c, lis.url()).Close()
	if got := streams.Load(); got != 3 {
		t.Errorf("%d streams, want 3: the second broke its connection", got)
	}
}

func TestOpen_SharesAConnection(t *testing.T) {
	lis := startCnode(t, readyThenWait)
	c := newClient(t, endpoint.Options{})
	for range 5 {
		defer open(t, c, lis.url()).Close()
	}
	open(t, c, lis.url()).Close()
	defer open(t, c, lis.url()).Close()
	if got := lis.accepted.Load(); got != 1 {
		t.Errorf("%d connections, want 1", got)
	}
}

func TestOpen_MoreStreamsThanOneConnectionTakes(t *testing.T) {
	lis := startCnode(t, readyThenWait, grpc.MaxConcurrentStreams(2))
	c := newClient(t, endpoint.Options{})
	for _, state := range []string{"cold", "warm"} {
		streams := make(chan internalgrpc.EndpointStream, 5)
		for range 5 {
			go func() {
				s, err := c.Open(within(t, patience), at(lis.url()))
				if err != nil {
					t.Errorf("%s: Open: %v", state, err)
				}
				streams <- s
			}()
		}
		var opened []internalgrpc.EndpointStream
		for range 5 {
			if s := <-streams; s != nil {
				opened = append(opened, s)
			}
		}
		for _, s := range opened {
			s.Close()
		}
	}
}

// A connection that goes silent may be dead without either end knowing.
func TestOpen_SilentConnectionIsNotUsedAgain(t *testing.T) {
	var silent atomic.Bool
	lis := startCnode(t, func(s calloutServer) error {
		if silent.Load() {
			<-s.Context().Done()
			return nil
		}
		return readyThenWait(s)
	})
	c := newClient(t, endpoint.Options{})
	open(t, c, lis.url()).Close()
	silent.Store(true)
	if s, err := c.Open(within(t, time.Second), at(lis.url())); err == nil {
		s.Close()
		t.Fatal("Open succeeded")
	}
	silent.Store(false)
	open(t, c, lis.url()).Close()
	if got := lis.accepted.Load(); got != 2 {
		t.Errorf("%d connections, want 2: a new one after the silence", got)
	}
}

// Routers forget a connection on which nothing happens, and a node that was
// frozen meanwhile does not know. So a connection the other end was not heard on
// lately gets no new stream.
func TestOpen_UnheardConnectionGetsNoNewStream(t *testing.T) {
	const limit = 10 * time.Second
	for name, tc := range map[string]struct {
		silence time.Duration
		conns   int32
	}{
		"heard lately":     {limit / 2, 1},
		"not heard lately": {limit + time.Second, 2},
	} {
		t.Run("unused, "+name, func(t *testing.T) {
			lis := startCnode(t, readyThenWait)
			c := newClient(t, endpoint.Options{})
			open(t, c, lis.url()).Close()
			settle()
			c.LastHeard(tc.silence)
			defer open(t, c, lis.url()).Close()
			if got := lis.accepted.Load(); got != tc.conns {
				t.Errorf("%d connections, want %d", got, tc.conns)
			}
			// The stale one is closed, and not only when its idle time is over.
			for end := time.Now().Add(patience / 2); lis.ended.Load() != tc.conns-1; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%d connections closed, want %d", lis.ended.Load(), tc.conns-1)
				}
			}
		})
		t.Run("in use, "+name, func(t *testing.T) {
			lis := startCnode(t, echo)
			c := newClient(t, endpoint.Options{})
			first := open(t, c, lis.url())
			settle()
			c.LastHeard(tc.silence)
			defer open(t, c, lis.url()).Close()
			if got := lis.accepted.Load(); got != tc.conns {
				t.Errorf("%d connections, want %d", got, tc.conns)
			}
			if del := first.Deliver(within(t, patience), event("hi"), ""); del.Answer.GetTextData() != "hi" {
				t.Errorf("Delivery on the first stream = %+v, want the answer", del)
			}
			first.Close()
		})
	}
}

func TestOpen_ConnectionHeardAgainIsUsedAgain(t *testing.T) {
	lis := startCnode(t, echo)
	c := newClient(t, endpoint.Options{})
	first, second := open(t, c, lis.url()), open(t, c, lis.url())
	defer second.Close()
	c.LastHeard(time.Minute)
	first.Deliver(within(t, patience), event("hi"), "")
	first.Close()
	defer open(t, c, lis.url()).Close()
	if got := lis.accepted.Load(); got != 1 {
		t.Errorf("%d connections, want 1", got)
	}
}

func TestOpen_TokenNotAvailable(t *testing.T) {
	lis := startCnode(t, readyThenWait)
	c := newClient(t, endpoint.Options{Token: func(context.Context, string, spi.TenantID) (string, error) {
		return "", errors.New("no signing key")
	}})
	if s, err := c.Open(within(t, patience), at(lis.url())); err == nil {
		s.Close()
		t.Fatal("Open succeeded without a token")
	}
	if got := lis.accepted.Load(); got != 0 {
		t.Errorf("%d connections, want none", got)
	}
}

func TestClient_LogsNameAndCauseOnly(t *testing.T) {
	const token = "eyJhbGciOiJSUzI1NiJ9.eyJhdWQiOiJ4In0.c2ln"
	lis := startCnode(t, func(s calloutServer) error {
		return status.Error(codes.Unauthenticated, "refused "+token)
	})
	logs := captureLogs(t)
	c := newClient(t, endpoint.Options{Token: func(context.Context, string, spi.TenantID) (string, error) { return token, nil }})
	_, err := c.Open(within(t, patience), at(lis.url()))
	if err == nil {
		t.Fatal("Open succeeded")
	}
	got := logs.String()
	if n := strings.Count(got, "level=ERROR"); n != 1 {
		t.Errorf("%d ERROR lines, want 1: %s", n, got)
	}
	for _, want := range []string{"tenantId=acme", "memberId=orders", "Unauthenticated"} {
		if !strings.Contains(got, want) {
			t.Errorf("log does not hold %q: %s", want, got)
		}
	}
	if strings.Contains(got, token) || strings.Contains(err.Error(), token) {
		t.Errorf("the token is shown: log %s, error %v", got, err)
	}
}

// An HTTP/2 server can end a connection with a text of its choice, which
// net/http puts in its error.
func TestClient_LogsNoTokenTheServerRepeats(t *testing.T) {
	const token = "eyJhbGciOiJSUzI1NiJ9.eyJhdWQiOiJ4In0.c2ln"
	lis := listen(t, "127.0.0.1:0")
	go func() {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		payload := string([]byte{0, 0, 0, 1, 0, 0, 0, 2}) + "refused " + token // the last stream taken, the code
		conn.Write([]byte{0, 0, 0, 4, 0, 0, 0, 0, 0})                          // SETTINGS
		if err := readRequest(conn); err != nil {
			t.Errorf("no request: %v", err)
		}
		io.WriteString(conn, string([]byte{0, 0, byte(len(payload)), 7, 0, 0, 0, 0, 0})+payload) // GOAWAY
		conn.(countedConn).Conn.(*net.TCPConn).CloseWrite()
		io.Copy(io.Discard, conn)
	}()
	logs := captureLogs(t)
	c := newClient(t, endpoint.Options{Token: func(context.Context, string, spi.TenantID) (string, error) { return token, nil }})
	s, err := c.Open(within(t, patience), at(lis.url()))
	if err == nil {
		s.Close()
		t.Fatal("Open succeeded")
	}
	if got := logs.String(); !strings.Contains(got, "refused [redacted]") || strings.Contains(got+err.Error(), token) {
		t.Errorf("want the cause without the token: log %s, error %v", got, err)
	}
}

// readRequest reads the client's opening and all up to the header of its first
// request.
func readRequest(conn io.Reader) error {
	skip := int64(len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))
	const headers = 1
	for kind := byte(0); kind != headers; {
		if _, err := io.CopyN(io.Discard, conn, skip); err != nil {
			return err
		}
		var frame [9]byte
		if _, err := io.ReadFull(conn, frame[:]); err != nil {
			return err
		}
		skip, kind = int64(frame[0])<<16|int64(frame[1])<<8|int64(frame[2]), frame[3]
	}
	_, err := io.CopyN(io.Discard, conn, skip)
	return err
}

func TestClient_CallerWhoLeftIsNoError(t *testing.T) {
	entered := make(chan struct{})
	lis := startCnode(t, func(s calloutServer) error { close(entered); <-s.Context().Done(); return nil })
	logs := captureLogs(t)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-entered; cancel() }()
	if s, err := newClient(t, endpoint.Options{}).Open(ctx, at(lis.url())); err == nil {
		s.Close()
		t.Fatal("Open succeeded")
	}
	if got := logs.String(); strings.Contains(got, "level=ERROR") {
		t.Errorf("logged as a failure: %s", got)
	}
}

func TestClient_IdleSendsNothing(t *testing.T) {
	lis := startCnode(t, echo)
	c := newClient(t, endpoint.Options{})
	s := open(t, c, lis.url())
	s.Deliver(within(t, patience), event("hi"), "")
	s.Close()
	settle()
	before := lis.received.Load()
	time.Sleep(2 * time.Second)
	if got := lis.received.Load() - before; got != 0 {
		t.Errorf("an idle client sent %d bytes", got)
	}
	open(t, c, lis.url()).Close()
	if got := lis.accepted.Load(); got != 1 {
		t.Errorf("%d connections, want 1: the idle one was kept", got)
	}
}

func TestClient_CloseEndsEverything(t *testing.T) {
	before := runtime.NumGoroutine()
	lis := listen(t, "127.0.0.1:0")
	gs := serveCnode(t, lis, readyThenWait, grpc.MaxConcurrentStreams(2))
	c := newClient(t, endpoint.Options{})
	var streams []internalgrpc.EndpointStream
	for range 5 {
		streams = append(streams, open(t, c, lis.url()))
	}
	streams[0].Close()
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if s, err := c.Open(within(t, patience), at(lis.url())); err == nil {
		s.Close()
		t.Error("a closed client opened a stream")
	} else if !errors.Is(err, internalgrpc.ErrDialerClosed) {
		t.Errorf("err = %v, want ErrDialerClosed", err)
	}
	for _, s := range streams[1:] {
		if del := s.Deliver(within(t, patience), event("hi"), ""); !del.NotDelivered && !del.Lost || !del.Closed {
			t.Errorf("Delivery on a closed client = %+v", del)
		}
		s.Close()
	}
	gs.Stop()
	for end := time.Now().Add(patience); runtime.NumGoroutine() > before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines, %d before:\n%s", runtime.NumGoroutine(), before, buf[:runtime.Stack(buf, true)])
		}
	}
}

// Close ends an Open wherever it is, and that is no failure of the endpoint.
func TestClient_CloseEndsOpen(t *testing.T) {
	for name, start := range map[string]func(t *testing.T, reached func()) (url string, o endpoint.Options){
		"waiting for ready": func(t *testing.T, reached func()) (string, endpoint.Options) {
			return startCnode(t, func(s calloutServer) error { reached(); <-s.Context().Done(); return nil }).url(), endpoint.Options{}
		},
		"in the TLS handshake": func(t *testing.T, reached func()) (string, endpoint.Options) {
			lis := listen(t, "127.0.0.1:0")
			go func() {
				if conn, err := lis.Accept(); err == nil {
					reached()
					_, _ = io.Copy(io.Discard, conn)
				}
			}()
			return "https://" + lis.Addr().String(), endpoint.Options{}
		},
		"waiting for a token": func(t *testing.T, reached func()) (string, endpoint.Options) {
			return "http://127.0.0.1:1", endpoint.Options{Token: func(ctx context.Context, _ string, _ spi.TenantID) (string, error) {
				reached()
				<-ctx.Done()
				return "", ctx.Err()
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			reached := make(chan struct{}, 1)
			url, options := start(t, func() { reached <- struct{}{} })
			c := newClient(t, options)
			failed := make(chan error, 1)
			go func() {
				s, err := c.Open(within(t, patience), at(url))
				if err == nil {
					s.Close()
				}
				failed <- err
			}()
			await(t, reached)
			begin := time.Now()
			_ = c.Close()
			if err := <-failed; !errors.Is(err, internalgrpc.ErrDialerClosed) {
				t.Errorf("err = %v, want ErrDialerClosed", err)
			}
			if took := time.Since(begin); took > patience/5 {
				t.Errorf("Open ended %v after Close", took)
			}
			if got := logs.String(); strings.Contains(got, "level=ERROR") {
				t.Errorf("logged as a failure: %s", got)
			}
		})
	}
}
