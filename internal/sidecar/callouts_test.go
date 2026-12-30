package sidecar

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	spi "github.com/cyoda/cyoda-go-spi"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
)

const (
	testAudience = "https://node.example"
	testTenant   = "tenant-a"
	patience     = 10 * time.Second
)

// serve starts the callout door over loopback and returns a client of it.
func serve(t *testing.T, c *Callouts) cyodapb.CalloutServiceClient {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	cyodapb.RegisterCalloutServiceServer(gs, c)
	go gs.Serve(lis)
	t.Cleanup(gs.Stop)
	cc, err := grpc.NewClient("passthrough:///"+lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	return cyodapb.NewCalloutServiceClient(cc)
}

// open opens a stream that ends with the test at the latest.
func open(t *testing.T, client cyodapb.CalloutServiceClient) (cyodapb.CalloutService_CalloutClient, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	t.Cleanup(cancel)
	s, err := client.Callout(ctx)
	if err != nil {
		t.Fatalf("open the stream: %v", err)
	}
	return s, cancel
}

// openReady opens a stream and takes its first frame, which must be ready.
func openReady(t *testing.T, client cyodapb.CalloutServiceClient) (cyodapb.CalloutService_CalloutClient, context.CancelFunc) {
	t.Helper()
	s, cancel := open(t, client)
	f, err := s.Recv()
	if err != nil {
		t.Fatalf("first frame: %v", err)
	}
	if f.GetReady() == nil {
		t.Fatalf("first frame = %v, want ready", f)
	}
	return s, cancel
}

func send(t *testing.T, s cyodapb.CalloutService_CalloutClient, f *cyodapb.CalloutFrame) {
	t.Helper()
	if err := s.Send(f); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func workFrame(pass string) *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Work{Work: callout(pass)}}
}

func tunnelFrame(p []byte) *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Tunnel{Tunnel: p}}
}

// wait may be called from any goroutine.
func wait(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(patience):
		t.Errorf("timed out waiting: %s", what)
	}
}

func wantAnswerAndEnd(t *testing.T, s cyodapb.CalloutService_CalloutClient) {
	t.Helper()
	f, err := s.Recv()
	if err != nil || f.GetAnswer().GetTextData() != answerBody {
		t.Fatalf("frame = %v, %v; want the answer", f, err)
	}
	if f, err := s.Recv(); err != io.EOF {
		t.Errorf("after the answer: %v, %v; want the end of the stream", f, err)
	}
}

// hangingApplication does not answer. Its channels are closed when it has a
// callout and when that callout is given up.
func hangingApplication(t *testing.T) (app *Application, called, givenUp chan struct{}) {
	called, givenUp = make(chan struct{}), make(chan struct{})
	app = application(t, func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(called)
		<-r.Context().Done()
		close(givenUp)
	})
	return app, called, givenUp
}

func TestCallouts_Order(t *testing.T) {
	t.Run("ready, work, answer", func(t *testing.T) {
		app := application(t, func(w http.ResponseWriter, _ *http.Request) { answerJSON(w, answerBody) })
		s, _ := openReady(t, serve(t, NewCallouts(app, NewStreams(), AnyCaller)))
		send(t, s, workFrame(""))
		wantAnswerAndEnd(t, s)
	})

	t.Run("work twice", func(t *testing.T) {
		app, called, givenUp := hangingApplication(t)
		s, _ := openReady(t, serve(t, NewCallouts(app, NewStreams(), AnyCaller)))
		send(t, s, workFrame(""))
		wait(t, called, "the application is called")
		send(t, s, workFrame(""))
		if f, err := s.Recv(); status.Code(err) != codes.InvalidArgument {
			t.Errorf("after the second work: %v, %v; want InvalidArgument", f, err)
		}
		wait(t, givenUp, "the callout is given up")
	})

	unknown := workFrame("")
	unknown.GetWork().Type = "EntityOtherCalculationRequest"
	badName, noName := workFrame(""), workFrame("")
	badName.GetWork().Attributes["a b"] = stringAttr("x")
	noName.GetWork().Attributes[""] = stringAttr("x")
	for _, tc := range []struct {
		name   string
		frames []*cyodapb.CalloutFrame
	}{
		{"tunnel before work", []*cyodapb.CalloutFrame{tunnelFrame([]byte("x"))}},
		{"an empty frame", []*cyodapb.CalloutFrame{{}}},
		{"work of an unknown type", []*cyodapb.CalloutFrame{unknown}},
		{"work with an invalid attribute name", []*cyodapb.CalloutFrame{badName}},
		{"work with an empty attribute name", []*cyodapb.CalloutFrame{noName}},
		{"tunnel without a pass", []*cyodapb.CalloutFrame{workFrame(""), tunnelFrame([]byte("x"))}},
		{"ready from the caller", []*cyodapb.CalloutFrame{workFrame("p"), {Frame: &cyodapb.CalloutFrame_Ready{Ready: &cyodapb.Ready{}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := application(t, func(_ http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if len(tc.frames) == 1 {
					t.Error("the application was called")
				}
				<-r.Context().Done()
			})
			s, _ := openReady(t, serve(t, NewCallouts(app, NewStreams(), AnyCaller)))
			for _, f := range tc.frames {
				send(t, s, f)
			}
			var err error
			for err == nil { // the start of the callback connection may come first
				_, err = s.Recv()
			}
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("the stream ended with %v, want InvalidArgument", err)
			}
		})
	}
}

func TestCallouts_CancelReachesTheApplication(t *testing.T) {
	for name, end := range map[string]func(s cyodapb.CalloutService_CalloutClient, cancel func()){
		"cancelled": func(_ cyodapb.CalloutService_CalloutClient, cancel func()) { cancel() },
		"closed":    func(s cyodapb.CalloutService_CalloutClient, _ func()) { s.CloseSend() },
	} {
		t.Run(name, func(t *testing.T) {
			app, called, givenUp := hangingApplication(t)
			s, cancel := openReady(t, serve(t, NewCallouts(app, NewStreams(), AnyCaller)))
			send(t, s, workFrame("the-pass"))
			wait(t, called, "the application is called")
			end(s, cancel)
			wait(t, givenUp, "the callout is given up")
		})
	}
}

// serveCallbacks serves h on the caller's end of the connection inside s and
// returns the frames that are not a part of it.
func serveCallbacks(t *testing.T, s cyodapb.CalloutService_CalloutClient, h http.HandlerFunc) <-chan *cyodapb.CalloutFrame {
	t.Helper()
	conn := calloutstream.New(func(p []byte) error { return s.Send(tunnelFrame(p)) })
	var h2 http.Protocols
	h2.SetUnencryptedHTTP2(true)
	conns := make(chan net.Conn, 1)
	conns <- conn
	srv := &http.Server{Handler: h, Protocols: &h2}
	go srv.Serve(&connListener{conns: conns, closed: t.Context().Done()})
	t.Cleanup(func() { srv.Close(); conn.Close() })

	others := make(chan *cyodapb.CalloutFrame, 8)
	go func() {
		defer close(others)
		for {
			f, err := s.Recv()
			if err != nil {
				return
			}
			if p := f.GetTunnel(); p != nil {
				conn.Feed(p)
				continue
			}
			others <- f
		}
	}()
	return others
}

type connListener struct {
	conns  chan net.Conn
	closed <-chan struct{}
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *connListener) Close() error   { return nil }
func (l *connListener) Addr() net.Addr { return &net.TCPAddr{} }

func callback(ctx context.Context, inner *http.ClientConn, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://cyoda"+path, nil)
	if err != nil {
		return "", err
	}
	resp, err := inner.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func TestCallouts_CallbackOnTheStream(t *testing.T) {
	streams := NewStreams()
	app := application(t, func(w http.ResponseWriter, r *http.Request) {
		inner, ok := streams.find(r.Header.Get("ce-cyodatxtoken"))
		if !ok {
			t.Error("the callout's stream is not found by its pass")
			return
		}
		if _, ok := streams.find("another"); ok {
			t.Error("a stream is found by another pass")
		}
		got, err := callback(r.Context(), inner, "/api/entity/1")
		if err != nil || got != "GET /api/entity/1" {
			t.Errorf("callback = %q, %v", got, err)
		}
		answerJSON(w, answerBody)
	})
	s, _ := openReady(t, serve(t, NewCallouts(app, streams, AnyCaller)))
	send(t, s, workFrame("the-pass"))
	frames := serveCallbacks(t, s, func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("Accept-Encoding"); v != "" {
			t.Errorf("Accept-Encoding = %q, want none", v)
		}
		fmt.Fprintf(w, "%s %s", r.Method, r.URL.Path)
	})
	if f := <-frames; f.GetAnswer() == nil {
		t.Fatalf("frame = %v, want the answer", f)
	}
}

func TestCallouts_AnswerEndsOpenCallbacks(t *testing.T) {
	streams := NewStreams()
	arrived, broken := make(chan struct{}), make(chan struct{})
	app := application(t, func(w http.ResponseWriter, _ *http.Request) {
		inner, ok := streams.find("the-pass")
		if !ok {
			t.Error("the callout's stream is not found by its pass")
			return
		}
		go func() {
			defer close(broken)
			if got, err := callback(context.Background(), inner, "/"); err == nil {
				t.Errorf("the open callback was answered: %q", got)
			}
		}()
		wait(t, arrived, "the callback reaches cyoda")
		answerJSON(w, answerBody)
	})
	s, _ := openReady(t, serve(t, NewCallouts(app, streams, AnyCaller)))
	send(t, s, workFrame("the-pass"))
	frames := serveCallbacks(t, s, func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-r.Context().Done()
	})
	if f := <-frames; f.GetAnswer() == nil {
		t.Fatalf("frame = %v, want the answer", f)
	}
	if _, ok := streams.find("the-pass"); ok {
		t.Error("the stream takes callbacks after its answer")
	}
	wait(t, broken, "the open callback ends")
}

// recordingStream is a caller that sends work and passes every frame it gets
// to sent, at the moment it is sent.
type recordingStream struct {
	grpc.ServerStream
	ctx  context.Context
	work chan *cyodapb.CalloutFrame
	sent func(*cyodapb.CalloutFrame)
}

func (s *recordingStream) Context() context.Context { return s.ctx }

func (s *recordingStream) Send(f *cyodapb.CalloutFrame) error {
	s.sent(f)
	return nil
}

func (s *recordingStream) Recv() (*cyodapb.CalloutFrame, error) {
	select {
	case f := <-s.work:
		return f, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func TestCallouts_NoCallbackOnceTheAnswerIsSent(t *testing.T) {
	streams := NewStreams()
	app := application(t, func(w http.ResponseWriter, _ *http.Request) {
		if _, ok := streams.find("the-pass"); !ok {
			t.Error("the callout's stream is not found by its pass")
		}
		answerJSON(w, answerBody)
	})
	answered := false
	s := &recordingStream{ctx: t.Context(), work: make(chan *cyodapb.CalloutFrame, 1)}
	s.sent = func(f *cyodapb.CalloutFrame) {
		if answered {
			t.Errorf("%v follows the answer", f)
		}
		if f.GetAnswer() == nil {
			return
		}
		answered = true
		if _, ok := streams.find("the-pass"); ok {
			t.Error("the stream takes callbacks while its answer is sent")
		}
	}
	s.work <- workFrame("the-pass")
	if err := NewCallouts(app, streams, AnyCaller).Callout(s); err != nil {
		t.Fatalf("callout: %v", err)
	}
	if !answered {
		t.Error("no answer was sent")
	}
}

func TestCallouts_CancelEndsOpenCallbacks(t *testing.T) {
	streams := NewStreams()
	arrived, broken := make(chan struct{}), make(chan struct{})
	app := application(t, func(_ http.ResponseWriter, _ *http.Request) {
		inner, _ := streams.find("the-pass")
		if _, err := callback(context.Background(), inner, "/"); err == nil {
			t.Error("the open callback was answered")
		}
		if _, ok := streams.find("the-pass"); ok {
			t.Error("the stream takes callbacks after its end")
		}
		close(broken)
	})
	s, cancel := openReady(t, serve(t, NewCallouts(app, streams, AnyCaller)))
	send(t, s, workFrame("the-pass"))
	serveCallbacks(t, s, func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-r.Context().Done()
	})
	wait(t, arrived, "the callback reaches cyoda")
	cancel()
	wait(t, broken, "the open callback ends")
}

func TestStreams(t *testing.T) {
	s := NewStreams()
	first, second := new(http.ClientConn), new(http.ClientConn)
	removeFirst := s.add("p", first)
	removeSecond := s.add("p", second)
	removeFirst()
	if got, ok := s.find("p"); !ok || got != second {
		t.Error("removing a replaced stream removed the one that replaced it")
	}
	removeSecond()
	if _, ok := s.find("p"); ok {
		t.Error("a removed stream is found")
	}
}

func TestCallouts_Drain(t *testing.T) {
	proceed, called := make(chan struct{}), make(chan struct{})
	app := application(t, func(w http.ResponseWriter, _ *http.Request) {
		close(called)
		<-proceed
		answerJSON(w, answerBody)
	})
	c := NewCallouts(app, NewStreams(), AnyCaller)
	client := serve(t, c)
	s, _ := openReady(t, client)
	send(t, s, workFrame(""))
	wait(t, called, "the application is called")

	c.Drain()
	c.Drain()

	late, _ := open(t, client)
	if f, err := late.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("a new stream gets %v, %v; want Unavailable", f, err)
	}
	close(proceed)
	wantAnswerAndEnd(t, s)
}

func TestCallouts_ApplicationGone(t *testing.T) {
	client := serve(t, NewCallouts(refusedApplication(t), NewStreams(), AnyCaller))
	s, _ := openReady(t, client)
	send(t, s, workFrame(""))
	if f, err := s.Recv(); err != nil || f.GetNotDelivered() == nil {
		t.Fatalf("frame = %v, %v; want not_delivered", f, err)
	}
	late, _ := open(t, client)
	if f, err := late.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("a new stream gets %v, %v; want Unavailable", f, err)
	}
}

type keySource struct {
	key *rsa.PublicKey
	err error
}

func (k keySource) GetKey(string) (*rsa.PublicKey, error) { return k.key, k.err }

// signingKeys is the part of a KeyStore that minting a token needs.
type signingKeys struct {
	auth.KeyStore
	key *rsa.PrivateKey
	kid string // "" is "k", the one publishedKeys gives a key
}

func (k signingKeys) Signer() (*auth.KeyPair, auth.Signer, error) {
	return &auth.KeyPair{KID: cmp.Or(k.kid, "k")}, auth.NewRSASigner(k.key), nil
}

func TestCallouts_CallerCheck(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	mint := func(kid, audience string, tenant spi.TenantID) string {
		tok, err := auth.MintCalloutToken(t.Context(), signingKeys{key: key, kid: kid}, auth.CalloutTokenRequest{
			Issuer: "https://cyoda.example", Audience: audience, Tenant: tenant, TTL: time.Minute,
		})
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return tok
	}
	good := mint("k", testAudience, testTenant)
	otherAudience := mint("k", "https://other.example", testTenant)
	otherTenant := mint("k", testAudience, "tenant-b")
	otherKey := mint("another", testAudience, testTenant)
	published := keySource{key: &key.PublicKey}
	document := httptest.NewServer(publishedKeys(&key.PublicKey))
	t.Cleanup(document.Close)
	fetched := func() auth.KeySource { return auth.NewRemoteKeySource(document.URL, document.Client()) }
	unavailable := keySource{err: fmt.Errorf("%w: https://secret.example/jwks", auth.ErrKeysUnavailable)}
	token := func(keys auth.KeySource) CallerCheck { return TokenCheck(keys, testAudience, testTenant) }

	for _, tc := range []struct {
		name     string
		check    CallerCheck
		tokens   []string
		want     codes.Code
		logLevel string
	}{
		{"good token", token(published), []string{good}, codes.OK, ""},
		{"no token", token(published), nil, codes.Unauthenticated, "WARN"},
		{"two tokens", token(published), []string{good, good}, codes.Unauthenticated, "WARN"},
		{"not a token", token(published), []string{"garbage"}, codes.Unauthenticated, "WARN"},
		{"another audience", token(published), []string{otherAudience}, codes.Unauthenticated, "WARN"},
		{"another tenant", token(published), []string{otherTenant}, codes.Unauthenticated, "WARN"},
		{"good token, keys fetched", token(fetched()), []string{good}, codes.OK, ""},
		// The right key signed it, under an id that cyoda does not publish.
		{"unknown key id", token(fetched()), []string{otherKey}, codes.Unauthenticated, "WARN"},
		{"keys unavailable", token(unavailable), []string{good}, codes.Unavailable, "ERROR"},
		{"none, no token", AnyCaller, nil, codes.OK, ""},
		{"none, any token", AnyCaller, []string{"garbage"}, codes.OK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := captureLog(t)
			client := serve(t, NewCallouts(refusedApplication(t), NewStreams(), tc.check))
			ctx, cancel := context.WithTimeout(t.Context(), patience)
			defer cancel()
			for _, tok := range tc.tokens {
				ctx = metadata.AppendToOutgoingContext(ctx, calloutstream.TokenKey, tok)
			}
			s, err := client.Callout(ctx)
			if err != nil {
				t.Fatalf("open the stream: %v", err)
			}
			f, err := s.Recv()
			if status.Code(err) != tc.want {
				t.Fatalf("first frame = %v, %v; want %v", f, err, tc.want)
			}
			if tc.want == codes.OK {
				if f.GetReady() == nil {
					t.Errorf("first frame = %v, want ready", f)
				}
				return
			}
			if strings.Contains(err.Error(), "secret.example") {
				t.Errorf("the caller is told the cause: %v", err)
			}
			if !strings.Contains(log.String(), "level="+tc.logLevel) {
				t.Errorf("log = %q, want a line at %s", log, tc.logLevel)
			}
			for _, tok := range tc.tokens {
				if strings.Contains(log.String(), tok) || strings.Contains(err.Error(), tok) {
					t.Errorf("the token appears in %q or %q", log, err)
				}
			}
		})
	}
}

// The caller check comes first: who does not pass it learns nothing else.
func TestCallouts_CallerCheckBeforeDrain(t *testing.T) {
	c := NewCallouts(refusedApplication(t), NewStreams(), TokenCheck(keySource{}, testAudience, testTenant))
	c.Drain()
	s, _ := open(t, serve(t, c))
	if f, err := s.Recv(); status.Code(err) != codes.Unauthenticated {
		t.Errorf("first frame = %v, %v; want Unauthenticated", f, err)
	}
}
