package sidecar

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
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

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	"github.com/cyoda/cyoda-go/internal/cluster/proxy"
)

// running is a sidecar in Run.
type running struct {
	callouts, callbacks string // the addresses
	stop                context.CancelFunc
	ended               chan struct{}
	err                 error // of Run; set before ended is closed
}

// result waits until Run has returned.
func (r *running) result(t *testing.T) error {
	t.Helper()
	select {
	case <-r.ended:
		return r.err
	case <-time.After(2 * drainLimit):
		t.Fatal("Run did not return")
		return nil
	}
}

// testConfig is the configuration of a sidecar without a caller check.
func testConfig(appURL, cyodaURL string) Config {
	return Config{AppURL: appURL, CyodaURL: cyodaURL, TenantID: testTenant, CallerCheck: CallerCheckNone, BindAddress: "127.0.0.1"}
}

// withClient returns cfg with an M2M client, and with the caller check that a
// client needs.
func withClient(cfg Config, secret string) Config {
	cfg.CallerCheck, cfg.Audience = CallerCheckToken, testAudience
	cfg.ClientID, cfg.ClientSecret = "c", secret
	return cfg
}

func newSidecar(t *testing.T, cfg Config) *Sidecar {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// start runs a sidecar until the test ends.
func start(t *testing.T, cfg Config) *running {
	t.Helper()
	s := newSidecar(t, cfg)
	callouts, callbacks, err := s.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &running{callouts: callouts.Addr().String(), callbacks: callbacks.Addr().String(), stop: stop, ended: make(chan struct{})}
	go func() {
		defer close(r.ended)
		r.err = s.Run(ctx, callouts, callbacks)
	}()
	t.Cleanup(func() {
		stop()
		<-r.ended
	})
	return r
}

// calloutClient returns a client of the callout door at addr with the limits of
// a cyoda node.
func calloutClient(t *testing.T, addr string) cyodapb.CalloutServiceClient {
	t.Helper()
	cc, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(calloutstream.MaxMessage)))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	return cyodapb.NewCalloutServiceClient(cc)
}

// slowApplication answers each callout when it receives from proceed, and
// reports each on called. closeDoor makes it accept no more connections.
func slowApplication(t *testing.T) (url string, called, proceed chan struct{}, closeDoor func()) {
	t.Helper()
	called, proceed = make(chan struct{}, 8), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		called <- struct{}{}
		select {
		case <-proceed:
			answerJSON(w, answerBody)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, called, proceed, func() { srv.Listener.Close() }
}

func echoApplication(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.Copy(w, r.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// publicCyoda is a cyoda node's public address, which answers every callback.
func publicCyoda(t *testing.T) string {
	t.Helper()
	return listen(t, http.HandlerFunc(ok), false).URL
}

// untilRefused opens streams until one is refused and returns its error. One that is
// opened just after the reason to refuse it can still be taken.
func untilRefused(t *testing.T, client cyodapb.CalloutServiceClient) error {
	t.Helper()
	first := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		defer cancel()
		s, err := client.Callout(ctx) // it can fail here, if a new connection is needed
		if err == nil {
			_, err = s.Recv()
		}
		return err
	}
	err := first()
	for deadline := time.Now().Add(patience); err == nil && time.Now().Before(deadline); err = first() {
		time.Sleep(time.Millisecond)
	}
	return err
}

func wantRefused(t *testing.T, client cyodapb.CalloutServiceClient) {
	t.Helper()
	if err := untilRefused(t, client); status.Code(err) != codes.Unavailable {
		t.Errorf("a new stream ends with %v, want Unavailable", err)
	}
}

func TestRun_WaitsForTheApplication(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := lis.Addr().String()
	lis.Close()
	r := start(t, testConfig("http://"+addr, publicCyoda(t)))

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	client := calloutClient(t, r.callouts)
	var s cyodapb.CalloutService_CalloutClient
	ready := make(chan error, 1)
	go func() {
		var err error
		if s, err = client.Callout(ctx); err == nil {
			_, err = s.Recv()
		}
		ready <- err
	}()
	// The application may need cyoda to start.
	if resp := do(t, 1, http.MethodGet, "http://"+r.callbacks+"/api/model/", nil, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("a callback before the application listens: status %d", resp.StatusCode)
	}
	select {
	case err := <-ready:
		t.Fatalf("the stream was answered before the application listens (error %v)", err)
	case <-time.After(300 * time.Millisecond):
	}

	if lis, err = net.Listen("tcp", addr); err != nil {
		t.Fatalf("listen: %v", err)
	}
	app := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answerJSON(w, answerBody) })}
	go app.Serve(lis)
	t.Cleanup(func() { app.Close() })
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("first frame: %v", err)
		}
	case <-time.After(patience):
		t.Fatal("the stream is not answered although the application listens")
	}
	send(t, s, workFrame(""))
	wantAnswerAndEnd(t, s)
}

func TestRun_StoppedWhileWaiting(t *testing.T) {
	r := start(t, testConfig(refusedApplication(t).url.String(), publicCyoda(t)))
	time.Sleep(50 * time.Millisecond)
	began := time.Now()
	r.stop()
	if err := r.result(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if took := time.Since(began); took >= drainLimit {
		t.Errorf("Run took %v to return", took)
	}
}

func TestRun_ApplicationGone(t *testing.T) {
	app, called, proceed, closeDoor := slowApplication(t)
	r := start(t, testConfig(app, publicCyoda(t)))
	client := calloutClient(t, r.callouts)
	first, _ := openReady(t, client)
	send(t, first, workFrame(""))
	wait(t, called, "the application is called")

	closeDoor()
	second, _ := openReady(t, client)
	send(t, second, workFrame(""))
	if f, err := second.Recv(); err != nil || f.GetNotDelivered() == nil {
		t.Fatalf("frame = %v, %v; want not_delivered", f, err)
	}
	wantRefused(t, client)

	select {
	case <-r.ended:
		t.Fatalf("Run returned %v while a callout was open", r.err)
	default:
	}
	close(proceed)
	wantAnswerAndEnd(t, first)
	if err := r.result(t); err == nil {
		t.Error("Run = nil, want an error")
	}
}

func TestRun_Stopped(t *testing.T) {
	app, called, proceed, _ := slowApplication(t)
	r := start(t, testConfig(app, publicCyoda(t)))
	client := calloutClient(t, r.callouts)
	s, _ := openReady(t, client)
	frames := serveCallbacks(t, s, ok)
	send(t, s, workFrame("the-pass"))
	wait(t, called, "the application is called")

	r.stop()
	wantRefused(t, client)
	h := http.Header{proxy.TxTokenHeader: {"the-pass"}}
	if resp := do(t, 1, http.MethodGet, "http://"+r.callbacks+"/api/entity/1", nil, h); resp.StatusCode != http.StatusOK {
		t.Errorf("a callback of the open callout: status %d", resp.StatusCode)
	}
	close(proceed)
	if f := <-frames; f.GetAnswer() == nil {
		t.Errorf("frame = %v, want the answer", f)
	}
	if err := r.result(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	for _, addr := range []string{r.callouts, r.callbacks} {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			t.Errorf("%s is still open", addr)
		}
	}
}

// The gRPC server tells its connections of a stop only when no new one is still
// in its handshake. Until then they take streams, which the sidecar refuses.
func TestRun_StoppedDuringAHandshake(t *testing.T) {
	r := start(t, testConfig(echoApplication(t), publicCyoda(t)))
	client := calloutClient(t, r.callouts)
	_, cancel := openReady(t, client)
	defer cancel()
	silent, err := net.Dial("tcp", r.callouts)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer silent.Close()
	// The server speaks too in the handshake, which shows that it has begun.
	_ = silent.SetReadDeadline(time.Now().Add(patience))
	if _, err := silent.Read(make([]byte, 1)); err != nil {
		t.Fatalf("the handshake did not begin: %v", err)
	}

	r.stop()
	if err := untilRefused(t, client); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "takes no new callouts") {
		t.Errorf("a new stream ends with %v, want the sidecar's own refusal", err)
	}
}

// Neither an application that does not answer nor a connection on which nothing
// was ever sent holds the sidecar up.
func TestRun_DrainLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("takes as long as the limit")
	}
	app, called, _, _ := slowApplication(t)
	r := start(t, testConfig(app, publicCyoda(t)))
	s, cancel := open(t, calloutClient(t, r.callouts))
	defer cancel()
	if f, err := s.Recv(); err != nil || f.GetReady() == nil {
		t.Fatalf("first frame = %v, %v; want ready", f, err)
	}
	send(t, s, workFrame(""))
	wait(t, called, "the application is called")
	silent, err := net.Dial("tcp", r.callouts)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer silent.Close()

	began := time.Now()
	r.stop()
	if err := r.result(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if took := time.Since(began); took < drainLimit-time.Second { // result has the upper limit
		t.Errorf("Run took %v to return, want about %v", took, drainLimit)
	}
	if f, err := s.Recv(); err == nil {
		t.Errorf("the open stream got %v, want its end", f)
	}
}

func TestRun_LargeMessages(t *testing.T) {
	r := start(t, testConfig(echoApplication(t), publicCyoda(t)))
	s, _ := openReady(t, calloutClient(t, r.callouts))
	work := workFrame("")
	body := `"` + strings.Repeat("x", calloutstream.MaxMessage-64<<10) + `"`
	work.GetWork().Data = &cepb.CloudEvent_TextData{TextData: body}
	send(t, s, work)
	f, err := s.Recv()
	if err != nil || f.GetAnswer().GetTextData() != body {
		t.Errorf("an echoed body of %d bytes came back with %d bytes and the error %v", len(body), len(f.GetAnswer().GetTextData()), err)
	}
}

// Metadata is read before the caller is checked.
func TestRun_LargeMetadataRefused(t *testing.T) {
	r := start(t, testConfig(echoApplication(t), publicCyoda(t)))
	client := calloutClient(t, r.callouts)
	_, cancel := openReady(t, client) // the client knows the limit from here on
	defer cancel()
	ctx := metadata.AppendToOutgoingContext(t.Context(), "x", strings.Repeat("x", maxCalloutHeader))
	s, err := client.Callout(ctx)
	if err == nil {
		_, err = s.Recv()
	}
	if err == nil {
		t.Error("the stream was accepted")
	}
}

// at is a listener that says it is bound to addr.
type at struct {
	net.Listener
	addr net.Addr
}

func (l at) Addr() net.Addr { return l.addr }

var everywhere = &net.TCPAddr{IP: net.IPv4zero, Port: 8090}

// runBriefly runs a sidecar on listeners that it changes first, and stops it.
func runBriefly(t *testing.T, cfg Config, change func(callouts, callbacks *net.Listener)) error {
	t.Helper()
	s := newSidecar(t, cfg)
	callouts, callbacks, err := s.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	change(&callouts, &callbacks)
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	return s.Run(ctx, callouts, callbacks)
}

func TestRun_WarnsWithoutCallerCheck(t *testing.T) {
	none := testConfig(echoApplication(t), publicCyoda(t))
	token := none
	token.CallerCheck, token.Audience = CallerCheckToken, testAudience
	for _, tc := range []struct {
		name string
		cfg  Config
		addr net.Addr // nil for loopback
		want bool
	}{
		{"none, everywhere", none, everywhere, true},
		{"none, loopback", none, nil, false},
		{"token, everywhere", token, everywhere, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := captureLog(t)
			err := runBriefly(t, tc.cfg, func(callouts, _ *net.Listener) {
				if tc.addr != nil {
					*callouts = at{*callouts, tc.addr}
				}
			})
			if err != nil {
				t.Fatalf("Run = %v", err)
			}
			if got := strings.Contains(log.String(), "level=WARN"); got != tc.want {
				t.Errorf("a WARN = %v, want %v; log:\n%s", got, tc.want, log)
			}
			if tc.want && !strings.Contains(log.String(), "gets everything the application sends in its callbacks, access tokens included") {
				t.Errorf("the WARN does not say what is exposed; log:\n%s", log)
			}
		})
	}
}

// The audience is the URL that cyoda calls, so it says whether TLS protects the
// way from there, also where a platform in front ends it.
func TestRun_WarnsOfAStreamInClear(t *testing.T) {
	for _, tc := range []struct {
		name, audience string
		client, want   bool
	}{
		{"http", "http://orders.example", false, true},
		{"http, client", "http://orders.example", true, true},
		{"https", "https://orders.example", true, false},
		{"loopback", "http://127.0.0.1:8090", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := captureLog(t)
			cfg := testConfig(echoApplication(t), "https://cyoda.example/api")
			if tc.client {
				cfg = withClient(cfg, "hidden")
			}
			cfg.CallerCheck, cfg.Audience = CallerCheckToken, tc.audience
			if err := runBriefly(t, cfg, func(_, _ *net.Listener) {}); err != nil {
				t.Fatalf("Run = %v", err)
			}
			warned := strings.Contains(log.String(), "level=WARN")
			if warned != tc.want {
				t.Errorf("a WARN = %v, want %v; log:\n%s", warned, tc.want, log)
			}
			if tc.want && !(strings.Contains(log.String(), "everything on the stream travels in clear, access tokens included") &&
				strings.Contains(log.String(), envAudience)) {
				t.Errorf("the WARN does not say what is exposed and by which setting; log:\n%s", log)
			}
		})
	}
}

// The application's own access tokens go to cyoda too, so a client makes no
// difference but for its secret, which goes to CYODA_SIDECAR_CYODA_URL.
func TestRun_WarnsOfRequestsInClear(t *testing.T) {
	const (
		cyoda = "CYODA_SIDECAR_CYODA_URL"
		rpc   = "CYODA_SIDECAR_CYODA_GRPC_URL"
	)
	app := echoApplication(t)
	for _, tc := range []struct {
		name            string
		cyodaURL, grpc  string
		withoutClient   bool
		secret          bool // the warning names the client's secret
		warned, notSaid []string
	}{
		{"http", "http://cyoda.example/api", "", false, true, []string{cyoda}, []string{rpc}},
		{"http for gRPC", "https://cyoda.example/api", "http://cyoda.example:9090", false, false, []string{rpc}, []string{cyoda}},
		{"http for both", "http://cyoda.example/api", "http://cyoda.example:9090", false, true, []string{cyoda, rpc}, nil},
		{"https", "https://cyoda.example/api", "https://grpc.example", false, false, nil, nil},
		{"loopback", "http://localhost:8080/api", "http://[::1]:9090", false, false, nil, nil},
		{"no client, http for both", "http://cyoda.example/api", "http://cyoda.example:9090", true, false, []string{cyoda, rpc}, nil},
		{"no client, http for gRPC", "https://cyoda.example/api", "http://cyoda.example:9090", true, false, []string{rpc}, []string{cyoda}},
		{"no client, loopback", "http://localhost:8080/api", "http://[::1]:9090", true, false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := captureLog(t)
			cfg := testConfig(app, tc.cyodaURL)
			cfg.CyodaGRPCURL = tc.grpc
			if !tc.withoutClient {
				cfg = withClient(cfg, "hidden")
			}
			if err := runBriefly(t, cfg, func(_, _ *net.Listener) {}); err != nil {
				t.Fatalf("Run = %v", err)
			}
			var warnings []string
			for line := range strings.Lines(log.String()) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, "everything sent to cyoda there travels in clear, access tokens ") {
					warnings = append(warnings, line)
				}
			}
			want := 0
			if tc.warned != nil {
				want = 1
			}
			if len(warnings) != want {
				t.Fatalf("warnings = %q, want %d", warnings, want)
			}
			if want == 1 && strings.Contains(warnings[0], "the client's secret") != tc.secret {
				t.Errorf("warning = %q; names the client's secret: %v, want %v", warnings[0], !tc.secret, tc.secret)
			}
			for _, setting := range tc.warned {
				if !strings.Contains(warnings[0], setting) {
					t.Errorf("warning = %q, want it to name %s", warnings[0], setting)
				}
			}
			for _, setting := range tc.notSaid {
				if strings.Contains(warnings[0], setting) {
					t.Errorf("warning = %q names %s", warnings[0], setting)
				}
			}
			if strings.Contains(log.String(), "hidden") {
				t.Errorf("the log has the secret:\n%s", log)
			}
		})
	}
}

// Whoever can change what the sidecar reads as cyoda's keys can sign callouts.
func TestRun_WarnsOfCallerKeysInClear(t *testing.T) {
	check := func(cfg Config) Config {
		cfg.CallerCheck, cfg.Audience = CallerCheckToken, testAudience
		return cfg
	}
	client := func(cfg Config) Config { return withClient(cfg, "hidden") }
	for _, tc := range []struct {
		name, cyodaURL string
		configure      func(Config) Config
		keys, requests bool
	}{
		{"no client", "http://cyoda.example/api", check, true, true},
		{"client", "http://cyoda.example/api", client, true, true},
		{"no check", "http://cyoda.example/api", func(cfg Config) Config { return cfg }, false, true},
		{"https", "https://cyoda.example/api", client, false, false},
		{"loopback", "http://127.0.0.1:8080/api", check, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := captureLog(t)
			cfg := tc.configure(testConfig(echoApplication(t), tc.cyodaURL))
			if err := runBriefly(t, cfg, func(_, _ *net.Listener) {}); err != nil {
				t.Fatalf("Run = %v", err)
			}
			var keys, requests bool
			for line := range strings.Lines(log.String()) {
				if !strings.Contains(line, "level=WARN") {
					continue
				}
				if !strings.Contains(line, envCyodaURL) {
					t.Errorf("warning = %q, want it to name %s", line, envCyodaURL)
				}
				keys = keys || strings.Contains(line, "the keys that verify callers")
				requests = requests || strings.Contains(line, "everything sent to cyoda")
			}
			if keys != tc.keys || requests != tc.requests {
				t.Errorf("warned of keys: %v, of requests: %v; want %v, %v; log:\n%s", keys, requests, tc.keys, tc.requests, log)
			}
		})
	}
}

// wantOneError checks that log has one line at ERROR and that it holds err.
func wantOneError(t *testing.T, log *logBuffer, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("Run = nil, want an error")
	}
	if n := strings.Count(log.String(), "level=ERROR"); n != 1 || !strings.Contains(log.String(), err.Error()) {
		t.Errorf("%d lines at ERROR, want one with %q; log:\n%s", n, err, log)
	}
}

func TestRun_CallbacksOnLoopbackOnly(t *testing.T) {
	log := captureLog(t)
	err := runBriefly(t, testConfig(echoApplication(t), publicCyoda(t)), func(_, callbacks *net.Listener) {
		*callbacks = at{*callbacks, everywhere}
	})
	wantOneError(t, log, err)
}

func TestListen(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1", "http://127.0.0.1:1")
	cfg.BindAddress = "0.0.0.0"
	callouts, callbacks, err := newSidecar(t, cfg).Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer callouts.Close()
	defer callbacks.Close()
	if ip := callouts.Addr().(*net.TCPAddr).IP; !ip.IsUnspecified() {
		t.Errorf("callouts are taken on %v, want every address", ip)
	}
	if ip := callbacks.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		t.Errorf("callbacks are taken on %v, want loopback", ip)
	}
}

// An empty host would mean every address.
func TestListen_NoBindAddress(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1", "http://127.0.0.1:1")
	cfg.BindAddress = ""
	callouts, callbacks, err := newSidecar(t, cfg).Listen()
	if err == nil {
		callouts.Close()
		callbacks.Close()
		t.Fatal("Listen opened a port without a bind address")
	}
	if !strings.Contains(err.Error(), "CYODA_SIDECAR_BIND_ADDRESS") {
		t.Errorf("error = %q, want it to name the setting", err)
	}
}

func TestListen_PortTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer taken.Close()
	port := taken.Addr().(*net.TCPAddr).Port
	for setting, set := range map[string]func(*Config){
		"CYODA_SIDECAR_PORT":          func(c *Config) { c.Port = port },
		"CYODA_SIDECAR_CALLBACK_PORT": func(c *Config) { c.CallbackPort = port },
	} {
		cfg := testConfig("http://127.0.0.1:1", "http://127.0.0.1:1")
		set(&cfg)
		if _, _, err := newSidecar(t, cfg).Listen(); err == nil || !strings.Contains(err.Error(), setting) {
			t.Errorf("Listen = %v, want an error that names %s", err, setting)
		}
	}
}

func TestRun_ServerFails(t *testing.T) {
	for name, choose := range map[string]func(callouts, callbacks net.Listener) net.Listener{
		"callouts":  func(l, _ net.Listener) net.Listener { return l },
		"callbacks": func(_, l net.Listener) net.Listener { return l },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSidecar(t, testConfig(echoApplication(t), publicCyoda(t)))
			callouts, callbacks, err := s.Listen()
			if err != nil {
				t.Fatalf("Listen: %v", err)
			}
			choose(callouts, callbacks).Close()
			log := captureLog(t)
			ctx, cancel := context.WithTimeout(t.Context(), patience)
			defer cancel()
			wantOneError(t, log, s.Run(ctx, callouts, callbacks))
		})
	}
}

// publishedKeys is the key document of a cyoda that signs with key.
func publishedKeys(key *rsa.PublicKey) http.HandlerFunc {
	text := base64.RawURLEncoding.EncodeToString
	return func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{
			"kty": "RSA", "kid": "k", "use": "sig", "alg": "RS256",
			"n": text(key.N.Bytes()), "e": text(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}
}

func TestRun_CallerCheck(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	token, err := auth.MintCalloutToken(t.Context(), signingKeys{key: key}, auth.CalloutTokenRequest{
		Issuer: "cyoda", Audience: testAudience, Tenant: testTenant, TTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	for _, tc := range []struct {
		name, context string // context is the context path of cyoda
		token         string
		want          codes.Code
	}{
		{"good token", "/api", token, codes.OK},
		{"no token", "/api", "", codes.Unauthenticated},
		{"keys behind a redirect", "/moved", token, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.Handle("/api/.well-known/jwks.json", publishedKeys(&key.PublicKey))
			mux.Handle("/moved/", http.RedirectHandler("/api/.well-known/jwks.json", http.StatusFound))
			cyoda := httptest.NewServer(mux)
			t.Cleanup(cyoda.Close)
			cfg := testConfig(echoApplication(t), cyoda.URL+tc.context)
			cfg.CallerCheck, cfg.Audience = CallerCheckToken, testAudience
			r := start(t, cfg)

			ctx, cancel := context.WithTimeout(t.Context(), patience)
			defer cancel()
			if tc.token != "" {
				ctx = metadata.AppendToOutgoingContext(ctx, calloutstream.TokenKey, tc.token)
			}
			s, err := calloutClient(t, r.callouts).Callout(ctx)
			if err != nil {
				t.Fatalf("open the stream: %v", err)
			}
			if f, err := s.Recv(); status.Code(err) != tc.want {
				t.Errorf("first frame = %v, %v; want %v", f, err, tc.want)
			}
		})
	}
}

func TestRun_Callbacks(t *testing.T) {
	seen := make(chan string, 1)
	cyoda := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tenants/"+testTenant+"/oauth/token" {
			issue(w, "tok", 3600)
			return
		}
		seen <- fmt.Sprintf("%s %s %s", r.Method, r.RequestURI, r.Header.Get("Authorization"))
	}))
	cyoda.Config.DisableGeneralOptionsHandler = true
	cyoda.Start()
	t.Cleanup(cyoda.Close)
	cfg := testConfig(echoApplication(t), cyoda.URL+"/api")

	t.Run("with a client", func(t *testing.T) {
		r := start(t, withClient(cfg, testSecret))
		for _, version := range []int{1, 2} {
			do(t, version, http.MethodGet, "http://"+r.callbacks+"/api/model/", nil, nil)
			if got := arrived(t, seen); got != "GET /api/model/ Bearer tok" {
				t.Errorf("over HTTP/%d cyoda got %q", version, got)
			}
		}
	})
	t.Run("without a client", func(t *testing.T) {
		r := start(t, cfg)
		do(t, 1, http.MethodGet, "http://"+r.callbacks+"/api/model/", nil, nil)
		if got := arrived(t, seen); got != "GET /api/model/ " {
			t.Errorf("cyoda got %q, want no Authorization", got)
		}
		// net/http would answer this one by itself.
		raw(t, r.callbacks, "OPTIONS * HTTP/1.1\r\nHost: localhost\r\n\r\n")
		if got := arrived(t, seen); !strings.HasPrefix(got, "OPTIONS ") {
			t.Errorf("cyoda got %q", got)
		}
	})
}

func TestRun_LogsHowItRuns(t *testing.T) {
	log := captureLog(t)
	cfg := testConfig(echoApplication(t)+"/in?key=hidden", publicCyoda(t))
	r := start(t, cfg)
	_, cancel := openReady(t, calloutClient(t, r.callouts))
	cancel()
	r.stop()
	if err := r.result(t); err != nil {
		t.Fatalf("Run = %v", err)
	}
	for _, want := range []string{r.callouts, r.callbacks, "callerCheck=none", strings.TrimSuffix(cfg.AppURL, "/in?key=hidden")} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log does not name %q:\n%s", want, log)
		}
	}
	if strings.Contains(log.String(), "hidden") {
		t.Errorf("the log has a secret:\n%s", log)
	}
}

func TestNew_Refuses(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1", "http://127.0.0.1:1")
	cfg.CallerCheck = CallerCheckToken
	if _, err := New(cfg); err == nil {
		t.Error("New took a caller check without an audience")
	}
	cfg = testConfig("http://127.0.0.1:1", "http://127.0.0.1:1")
	cfg.TenantID = ""
	if _, err := New(cfg); err == nil {
		t.Error("New took a configuration without a tenant")
	}
}
