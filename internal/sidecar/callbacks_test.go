package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	"github.com/cyoda/cyoda-go/internal/cluster/proxy"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// rpcs is a cyoda's gRPC service. It answers with the id of the request.
type rpcs struct {
	cyodapb.UnimplementedCloudEventsServiceServer
}

func (rpcs) EntityManage(_ context.Context, ce *cepb.CloudEvent) (*cepb.CloudEvent, error) {
	return &cepb.CloudEvent{Id: ce.Id, Data: &cepb.CloudEvent_TextData{TextData: `{"success":true}`}}, nil
}

func (rpcs) EntityModelManage(_ context.Context, ce *cepb.CloudEvent) (*cepb.CloudEvent, error) {
	return &cepb.CloudEvent{Id: ce.Id}, nil
}

// node is the door of a cyoda that serves rpcs, and REST with h.
func node(t *testing.T, h http.HandlerFunc) http.HandlerFunc {
	t.Helper()
	gs := grpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(gs, rpcs{})
	overHTTP, end := internalgrpc.GRPCOverHTTP(gs)
	t.Cleanup(func() {
		gs.Stop()
		end()
	})
	return func(w http.ResponseWriter, r *http.Request) {
		if internalgrpc.IsGRPC(r) {
			overHTTP.ServeHTTP(w, r)
			return
		}
		h(w, r)
	}
}

func ok(w http.ResponseWriter, _ *http.Request) { answerJSON(w, `{}`) }

// listen serves h by HTTP/1.1 and HTTP/2, over TLS or not.
func listen(t *testing.T, h http.Handler, overTLS bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	var p http.Protocols
	p.SetHTTP1(true)
	if overTLS {
		p.SetHTTP2(true)
	} else {
		p.SetUnencryptedHTTP2(true)
	}
	srv.Config.Protocols = &p
	if overTLS {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv
}

// door starts the callback door of a sidecar and returns its address.
func door(t *testing.T, o CallbackOptions) string {
	t.Helper()
	if o.Streams == nil {
		o.Streams = NewStreams()
	}
	return listen(t, NewCallbacks(o), false).Listener.Addr().String()
}

// public returns the options for a cyoda whose public addresses both are srv.
func public(t *testing.T, srv *httptest.Server) CallbackOptions {
	t.Helper()
	return CallbackOptions{CyodaURL: mustURL(t, srv.URL+"/api"), GRPCURL: mustURL(t, srv.URL)}
}

// publicOverTLS is the callback door of a sidecar that trusts srv.
func publicOverTLS(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	h := NewCallbacks(CallbackOptions{Streams: NewStreams(), CyodaURL: mustURL(t, srv.URL+"/api"), GRPCURL: mustURL(t, srv.URL)})
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	for _, c := range []conns{h.(*callbacks).rest, h.(*callbacks).grpc} {
		c.transport.CloseIdleConnections() // settles its protocols
		c.transport.TLSClientConfig.RootCAs = roots
	}
	return listen(t, h, false).Listener.Addr().String()
}

// unreachable is the public address of a cyoda that nobody may contact.
func unreachable(t *testing.T) CallbackOptions {
	t.Helper()
	srv := listen(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s %s reached the public address", r.Method, r.URL)
	}), false)
	return public(t, srv)
}

// openCallout enters a callout with pass in streams. Its cyoda, which is the
// real door of the inner connection, answers callbacks with h.
func openCallout(t *testing.T, streams *Streams, pass string, h http.Handler) {
	t.Helper()
	var pnode, cnode *calloutstream.Conn
	pnode = calloutstream.New(func(p []byte) error { return cnode.Feed(p) })
	cnode = calloutstream.New(func(p []byte) error { return pnode.Feed(p) })
	t.Cleanup(internalgrpc.NewCallbackDoor(h, h).Serve(pnode, pass))
	inner, err := newInnerClient(t.Context(), cnode)
	if err != nil {
		t.Fatalf("inner client: %v", err)
	}
	t.Cleanup(func() { inner.Close() })
	t.Cleanup(streams.add(pass, inner))
}

// client returns an HTTP client that uses only version 1 or 2.
func client(t *testing.T, version int) *http.Client {
	t.Helper()
	var p http.Protocols
	p.SetHTTP1(version == 1)
	p.SetUnencryptedHTTP2(version == 2)
	tr := &http.Transport{Protocols: &p, DisableCompression: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// outcome is what the application sees of a callback.
type outcome struct {
	status    int        // REST only
	rpc       codes.Code // gRPC only
	code      string     // empty if cyoda's own answer came
	retryable bool
}

// callers makes one callback of each kind, with the given passes.
var callers = map[string]func(t *testing.T, addr string, passes ...string) outcome{
	"REST": func(t *testing.T, addr string, passes ...string) outcome {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/api/entity/JSON/m/1", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header[proxy.TxTokenHeader] = passes
		resp, err := client(t, 1).Do(req)
		if err != nil {
			t.Errorf("REST: %v", err)
			return outcome{}
		}
		defer resp.Body.Close()
		var problem struct {
			Properties struct {
				ErrorCode string
				Retryable bool
			}
		}
		if err := json.NewDecoder(resp.Body).Decode(&problem); err != nil {
			t.Errorf("REST: the answer is not JSON: %v", err)
		}
		return outcome{status: resp.StatusCode, code: problem.Properties.ErrorCode, retryable: problem.Properties.Retryable}
	},
	"entityManage": func(t *testing.T, addr string, passes ...string) outcome {
		t.Helper()
		ce, err := rpcClient(t, addr).EntityManage(withPasses(t, passes), &cepb.CloudEvent{Id: "c-1"})
		if err != nil {
			return outcome{rpc: status.Code(err)}
		}
		var envelope struct {
			Success bool
			Error   struct {
				Message   string
				Retryable bool
			}
		}
		if err := json.Unmarshal([]byte(ce.GetTextData()), &envelope); err != nil {
			t.Errorf("entityManage: the answer is not JSON: %v", err)
		}
		if envelope.Success {
			if ce.Id != "c-1" {
				t.Errorf("entityManage: answer = %v", ce)
			}
			return outcome{}
		}
		code, _, _ := strings.Cut(envelope.Error.Message, ":")
		return outcome{code: code, retryable: envelope.Error.Retryable}
	},
	"entityModelManage": func(t *testing.T, addr string, passes ...string) outcome {
		t.Helper()
		ce, err := rpcClient(t, addr).EntityModelManage(withPasses(t, passes), &cepb.CloudEvent{Id: "c-1"})
		if err != nil {
			code, _, _ := strings.Cut(status.Convert(err).Message(), ":")
			return outcome{rpc: status.Code(err), code: code}
		}
		if ce.Id != "c-1" {
			t.Errorf("entityModelManage: answer = %v", ce)
		}
		return outcome{}
	},
}

func rpcClient(t *testing.T, addr string) cyodapb.CloudEventsServiceClient {
	t.Helper()
	cc, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20)))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	return cyodapb.NewCloudEventsServiceClient(cc)
}

func withPasses(t *testing.T, passes []string) context.Context {
	ctx := t.Context()
	for _, p := range passes {
		ctx = metadata.AppendToOutgoingContext(ctx, proxy.GRPCTxTokenKey, p)
	}
	return ctx
}

func TestCallbacks_Table(t *testing.T) {
	refused := func(t *testing.T) CallbackOptions {
		u := refusedApplication(t).url
		return CallbackOptions{CyodaURL: u, GRPCURL: u}
	}
	losing := func(t *testing.T) CallbackOptions {
		var requests atomic.Int32
		t.Cleanup(func() {
			if n := requests.Load(); n != 1 {
				t.Errorf("cyoda got the callback %d times, want once", n)
			}
		})
		return public(t, listen(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			panic(http.ErrAbortHandler)
		}), false))
	}
	const forward, superseded = "CALLBACK_FORWARD_FAILED", "CALLOUT_SUPERSEDED"
	for _, tc := range []struct {
		name    string
		options func(*testing.T) CallbackOptions
		callout http.HandlerFunc // of the open callout "the-pass"
		passes  []string
		want    map[string]outcome
		level   string // of the one log line
	}{
		{
			name: "pass of an open stream", options: unreachable, callout: node(t, ok), passes: []string{"the-pass"},
			want: map[string]outcome{"REST": {status: 200}, "entityManage": {}, "entityModelManage": {}},
		},
		{
			name: "pass of an open stream, dropped by cyoda", options: unreachable, passes: []string{"the-pass"},
			callout: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			want: map[string]outcome{
				"REST":              {status: 502, code: forward},
				"entityManage":      {code: forward},
				"entityModelManage": {rpc: codes.Unknown, code: forward},
			},
			level: "ERROR",
		},
		{
			name: "pass of no open stream", options: unreachable, callout: node(t, ok), passes: []string{"an-old-pass"},
			want: map[string]outcome{
				"REST":              {status: 410, code: superseded},
				"entityManage":      {code: superseded},
				"entityModelManage": {rpc: codes.FailedPrecondition, code: superseded},
			},
			level: "INFO",
		},
		{
			name:    "no pass",
			options: func(t *testing.T) CallbackOptions { return public(t, listen(t, node(t, ok), false)) },
			callout: func(http.ResponseWriter, *http.Request) { panic("a callback without a pass came on a stream") },
			want:    map[string]outcome{"REST": {status: 200}, "entityManage": {}, "entityModelManage": {}},
		},
		{
			name: "no pass, no connection", options: refused, callout: node(t, ok),
			want: map[string]outcome{
				"REST":              {status: 502, code: forward, retryable: true},
				"entityManage":      {code: forward, retryable: true},
				"entityModelManage": {rpc: codes.Unavailable, code: forward},
			},
			level: "ERROR",
		},
		{
			name: "no pass, lost", options: losing, callout: node(t, ok),
			want: map[string]outcome{
				"REST":              {status: 502, code: forward},
				"entityManage":      {code: forward},
				"entityModelManage": {rpc: codes.Unknown, code: forward},
			},
			level: "ERROR",
		},
		{
			name: "two passes", options: unreachable, callout: node(t, ok), passes: []string{"the-pass", "the-pass"},
			want: map[string]outcome{
				"REST":              {status: 400, code: "BAD_REQUEST"},
				"entityManage":      {code: "BAD_REQUEST"},
				"entityModelManage": {rpc: codes.InvalidArgument, code: "BAD_REQUEST"},
			},
			level: "INFO",
		},
		{
			name: "an empty pass", options: unreachable, callout: node(t, ok), passes: []string{""},
			want: map[string]outcome{
				"REST":              {status: 400, code: "BAD_REQUEST"},
				"entityManage":      {code: "BAD_REQUEST"},
				"entityModelManage": {rpc: codes.InvalidArgument, code: "BAD_REQUEST"},
			},
			level: "INFO",
		},
	} {
		for kind, call := range callers {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				log := captureLog(t)
				o := tc.options(t)
				o.Streams = NewStreams()
				openCallout(t, o.Streams, "the-pass", tc.callout)
				if got := call(t, door(t, o), tc.passes...); got != tc.want[kind] {
					t.Errorf("got %+v, want %+v", got, tc.want[kind])
				}
				lines := log.String()
				if tc.level == "" && lines != "" || tc.level != "" && (strings.Count(lines, "\n") != 1 || !strings.Contains(lines, "level="+tc.level)) {
					t.Errorf("log = %q, want one line at %q", lines, tc.level)
				}
				if strings.Contains(lines, "-pass") {
					t.Errorf("the log repeats a pass: %q", lines)
				}
			})
		}
	}
}

func TestPassOf(t *testing.T) {
	rest, rpc := proxy.TxTokenHeader, http.CanonicalHeaderKey(proxy.GRPCTxTokenKey)
	for _, tc := range []struct {
		name  string
		h     http.Header
		want  string
		valid bool
	}{
		{"none", http.Header{}, "", true},
		{"REST", http.Header{rest: {"a"}}, "a", true},
		{"gRPC", http.Header{rpc: {"a"}}, "a", true},
		{"the same under both", http.Header{rest: {"a"}, rpc: {"a"}}, "a", true},
		{"different ones", http.Header{rest: {"a"}, rpc: {"b"}}, "", false},
		{"one of them empty", http.Header{rest: {"a"}, rpc: {""}}, "", false},
		{"empty", http.Header{rest: {""}}, "", false},
		{"twice", http.Header{rest: {"a", "a"}}, "", false},
		{"twice in gRPC", http.Header{rpc: {"a", "b"}}, "", false},
	} {
		if got, valid := passOf(tc.h); got != tc.want || valid != tc.valid {
			t.Errorf("%s: %q, %v; want %q, %v", tc.name, got, valid, tc.want, tc.valid)
		}
	}
}

func TestCallbacks_StreamBreaksUnderACallback(t *testing.T) {
	for kind, want := range map[string]outcome{
		"REST":              {status: 410, code: "CALLOUT_SUPERSEDED"},
		"entityManage":      {code: "CALLOUT_SUPERSEDED"},
		"entityModelManage": {rpc: codes.FailedPrecondition, code: "CALLOUT_SUPERSEDED"},
	} {
		t.Run(kind, func(t *testing.T) {
			streams := NewStreams()
			app, called, _ := hangingApplication(t)
			s, cancel := openReady(t, serve(t, NewCallouts(app, streams, AnyCaller)))
			send(t, s, workFrame("the-pass"))
			serveCallbacks(t, s, func(_ http.ResponseWriter, r *http.Request) {
				cancel()
				<-r.Context().Done()
			})
			wait(t, called, "the application is called")
			o := unreachable(t)
			o.Streams = streams
			if got := callers[kind](t, door(t, o), "the-pass"); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}

	t.Run("within the answer", func(t *testing.T) {
		streams := NewStreams()
		app, called, _ := hangingApplication(t)
		s, cancel := openReady(t, serve(t, NewCallouts(app, streams, AnyCaller)))
		send(t, s, workFrame("the-pass"))
		serveCallbacks(t, s, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "part")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		wait(t, called, "the application is called")
		o := unreachable(t)
		o.Streams = streams
		resp := do(t, 1, http.MethodGet, "http://"+door(t, o)+"/", nil, http.Header{proxy.TxTokenHeader: {"the-pass"}})
		defer resp.Body.Close()
		part := make([]byte, 4)
		if _, err := io.ReadFull(resp.Body, part); err != nil || resp.StatusCode != 200 || string(part) != "part" {
			t.Fatalf("answer = %d %q, %v", resp.StatusCode, part, err)
		}
		cancel()
		if rest, err := io.ReadAll(resp.Body); err == nil {
			t.Errorf("the answer ended well after %q", rest)
		}
	})
}

// do sends one request by HTTP version.
func do(t *testing.T, version int, method, address string, body io.Reader, h http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, address, body)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if h != nil {
		req.Header = h
	}
	resp, err := client(t, version).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, address, err)
	}
	return resp
}

// arrived returns what a handler saw of a callback that has been answered.
func arrived[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	default:
		t.Fatal("the callback did not reach cyoda")
		panic("unreachable")
	}
}

func TestCallbacks_Bearer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sent   string
		bearer func(context.Context) (string, error)
		want   string
	}{
		{"added when absent", "", func(context.Context) (string, error) { return "tok", nil }, "Bearer tok"},
		{"kept", "Bearer user", func(context.Context) (string, error) { t.Error("a token was fetched"); return "tok", nil }, "Bearer user"},
		{"another scheme kept", "Basic eDp5", func(context.Context) (string, error) { t.Error("a token was fetched"); return "tok", nil }, "Basic eDp5"},
		{"no client", "", nil, ""},
	} {
		for _, pass := range []string{"", "the-pass"} {
			t.Run(fmt.Sprintf("%s/pass %q", tc.name, pass), func(t *testing.T) {
				got := make(chan []string, 1)
				h := node(t, ok)
				seen := func(w http.ResponseWriter, r *http.Request) {
					got <- r.Header["Authorization"]
					h(w, r)
				}
				o := public(t, listen(t, http.HandlerFunc(seen), false))
				o.Streams, o.Bearer = NewStreams(), tc.bearer
				openCallout(t, o.Streams, "the-pass", http.HandlerFunc(seen))
				addr := door(t, o)

				header := http.Header{}
				ctx := t.Context()
				if pass != "" {
					header.Set(proxy.TxTokenHeader, pass)
					ctx = metadata.AppendToOutgoingContext(ctx, proxy.GRPCTxTokenKey, pass)
				}
				if tc.sent != "" {
					header.Set("Authorization", tc.sent)
					ctx = metadata.AppendToOutgoingContext(ctx, "authorization", tc.sent)
				}
				do(t, 1, http.MethodGet, "http://"+addr+"/api/entity/1", nil, header).Body.Close()
				if a := strings.Join(arrived(t, got), "|"); a != tc.want {
					t.Errorf("REST: Authorization = %q, want %q", a, tc.want)
				}
				if _, err := rpcClient(t, addr).EntityManage(ctx, &cepb.CloudEvent{}); err != nil {
					t.Fatalf("entityManage: %v", err)
				}
				if a := strings.Join(arrived(t, got), "|"); a != tc.want {
					t.Errorf("gRPC: Authorization = %q, want %q", a, tc.want)
				}
			})
		}
	}
}

func TestCallbacks_NoToken(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want map[string]outcome
	}{
		"for now": {errors.New("the token endpoint answered 503"), map[string]outcome{
			"REST":              {status: 502, code: "CALLBACK_FORWARD_FAILED", retryable: true},
			"entityManage":      {code: "CALLBACK_FORWARD_FAILED", retryable: true},
			"entityModelManage": {rpc: codes.Unavailable, code: "CALLBACK_FORWARD_FAILED"},
		}},
		"refused": {fmt.Errorf("%w: 401", errTokenRefused), map[string]outcome{
			"REST":              {status: 502, code: "CALLBACK_FORWARD_FAILED"},
			"entityManage":      {code: "CALLBACK_FORWARD_FAILED"},
			"entityModelManage": {rpc: codes.Unknown, code: "CALLBACK_FORWARD_FAILED"},
		}},
	} {
		for kind, call := range callers {
			t.Run(name+"/"+kind, func(t *testing.T) {
				log := captureLog(t)
				o := unreachable(t)
				o.Bearer = func(context.Context) (string, error) { return "", tc.err }
				if got := call(t, door(t, o)); got != tc.want[kind] {
					t.Errorf("got %+v, want %+v", got, tc.want[kind])
				}
				if !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), tc.err.Error()) {
					t.Errorf("log = %q, want the cause at ERROR", log)
				}
			})
		}
	}
}

func TestCallbacks_PathsUnchanged(t *testing.T) {
	type seen struct{ uri, host string }
	got := make(chan seen, 1)
	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- seen{r.RequestURI, r.Host} })
	srv := listen(t, h, false)
	o := public(t, srv)
	o.Streams = NewStreams()
	openCallout(t, o.Streams, "the-pass", h)
	addr := door(t, o)
	for _, uri := range []string{
		"/api/entity/JSON/m/1?x=1",
		"/api/entity/a%2Fb%20c?x=1&x=2;y&z=%zz",
		"/api//entity/",
		"/help?",
		"/",
	} {
		for _, pass := range []string{"", "the-pass"} {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			head := "GET " + uri + " HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n"
			if pass != "" {
				head += "X-Tx-Token: " + pass + "\r\n"
			}
			fmt.Fprint(c, head+"\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("%s: %v, %v", uri, resp, err)
			}
			c.Close()
			if g := arrived(t, got); g.uri != uri || g.host != srv.Listener.Addr().String() {
				t.Errorf("pass %q: cyoda got %s for host %s, want %s for %s", pass, g.uri, g.host, uri, srv.Listener.Addr())
			}
		}
	}
}

// routes gives the ways of a callback to a cyoda that answers with h: the
// address of the sidecar and the header that chooses the way.
func routes(t *testing.T, h http.Handler) map[string]struct {
	addr   string
	header http.Header
} {
	t.Helper()
	onStream := unreachable(t)
	onStream.Streams = NewStreams()
	openCallout(t, onStream.Streams, "the-pass", h)
	return map[string]struct {
		addr   string
		header http.Header
	}{
		"stream": {door(t, onStream), http.Header{proxy.TxTokenHeader: {"the-pass"}}},
		"http":   {door(t, public(t, listen(t, h, false))), http.Header{}},
		"https":  {publicOverTLS(t, listen(t, h, true)), http.Header{}},
	}
}

func TestCallbacks_PassedUnchanged(t *testing.T) {
	large := bytes.Repeat([]byte("0123456789abcdef"), 10<<20/16)
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the body: %v", err)
		}
		w.Header().Set("Trailer", "X-Sum")
		w.Header().Set("X-Request-Trailer", r.Trailer.Get("X-Check"))
		w.Header().Set("X-Accept-Encoding", r.Header.Get("Accept-Encoding"))
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write(body)
		w.Header().Set("X-Sum", "sum")
	})
	// Answers each piece of the request before the next one comes.
	mux.HandleFunc("/pieces", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		_ = rc.Flush()
		piece := make([]byte, 3)
		for {
			if _, err := io.ReadFull(r.Body, piece); err != nil {
				return
			}
			_, _ = w.Write(piece)
			_ = rc.Flush()
		}
	})
	mux.HandleFunc("/known-length", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "6")
		_, _ = io.WriteString(w, "one")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	for name, route := range routes(t, mux) {
		for _, version := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/HTTP %d", name, version), func(t *testing.T) {
				base := "http://" + route.addr
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/echo", io.NopCloser(bytes.NewReader(large)))
				if err != nil {
					t.Fatalf("request: %v", err)
				}
				req.Header = route.header.Clone()
				req.Header.Set("Expect", "100-continue") // curl sends it with a large body
				req.Trailer = http.Header{"X-Check": {"checked"}}
				resp, err := client(t, version).Do(req)
				if err != nil {
					t.Fatalf("echo: %v", err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusAccepted || !bytes.Equal(body, large) {
					t.Errorf("echo = %d, %d bytes, %v", resp.StatusCode, len(body), err)
				}
				if a, b := resp.Header.Get("X-Request-Trailer"), resp.Trailer.Get("X-Sum"); a != "checked" || b != "sum" {
					t.Errorf("trailers = %q and %q, want checked and sum", a, b)
				}
				if e := resp.Header.Get("X-Accept-Encoding"); e != "" {
					t.Errorf("Accept-Encoding = %q was added", e)
				}

				pr, pw := io.Pipe()
				defer pw.Close()
				// HTTP/1.1 clients of Go read an answer while they send.
				resp = do(t, version, http.MethodPost, base+"/pieces", pr, route.header.Clone())
				defer resp.Body.Close()
				piece := make([]byte, 3)
				for _, want := range []string{"one", "two"} {
					_, _ = io.WriteString(pw, want)
					if _, err := io.ReadFull(resp.Body, piece); err != nil || string(piece) != want {
						t.Fatalf("piece = %q, %v; want %q", piece, err, want)
					}
				}
				pw.Close()

				resp = do(t, version, http.MethodGet, base+"/known-length", nil, route.header.Clone())
				if _, err := io.ReadFull(resp.Body, piece); err != nil || string(piece) != "one" {
					t.Errorf("first part = %q, %v", piece, err)
				}
				resp.Body.Close()

				resp = do(t, version, http.MethodGet, base+"/redirect", nil, route.header.Clone())
				resp.Body.Close()
				if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != "/elsewhere" {
					t.Errorf("redirect = %d to %q", resp.StatusCode, resp.Header.Get("Location"))
				}
			})
		}
	}
}

func TestCallbacks_RPCsPassedUnchanged(t *testing.T) {
	for name, route := range routes(t, node(t, ok)) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if route.header.Get(proxy.TxTokenHeader) != "" {
				ctx = metadata.AppendToOutgoingContext(ctx, proxy.GRPCTxTokenKey, "the-pass")
			}
			c := rpcClient(t, route.addr)
			id := strings.Repeat("x", 3<<20)
			if ce, err := c.EntityModelManage(ctx, &cepb.CloudEvent{Id: id}); err != nil || ce.Id != id {
				t.Errorf("entityModelManage: %v", err)
			}
			// cyoda's own status, sent without a message, with its text. Many
			// times: to flush such an answer too early loses it only sometimes.
			for range 50 {
				_, err := c.EntitySearch(ctx, &cepb.CloudEvent{})
				if s := status.Convert(err); s.Code() != codes.Unimplemented || !strings.Contains(s.Message(), "not implemented") {
					t.Fatalf("entitySearch: %v, want cyoda's Unimplemented", err)
				}
			}
		})
	}
}

func TestCallbacks_CancelReachesCyoda(t *testing.T) {
	type visit struct{ arrived, ended chan struct{} }
	visits := make(chan visit, 1)
	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		v := <-visits
		close(v.arrived)
		<-r.Context().Done()
		close(v.ended)
	})
	for name, route := range routes(t, h) {
		for _, version := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/HTTP %d", name, version), func(t *testing.T) {
				log := captureLog(t)
				v := visit{make(chan struct{}), make(chan struct{})}
				visits <- v
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+route.addr+"/", nil)
				if err != nil {
					t.Fatalf("request: %v", err)
				}
				req.Header = route.header.Clone()
				done := make(chan struct{})
				go func() {
					defer close(done)
					if resp, err := client(t, version).Do(req); err == nil {
						resp.Body.Close()
						t.Error("the callback was answered")
					}
				}()
				wait(t, v.arrived, "the callback reaches cyoda")
				cancel()
				wait(t, v.ended, "cyoda sees the callback given up")
				<-done
				if s := log.String(); s != "" {
					t.Errorf("log = %q, want nothing", s)
				}
			})
		}
	}
}

// Some HTTP/1.1 clients, the one of the JDK among them, offer to go on in
// HTTP/2. The offer is for the sidecar, which ignores it.
func TestCallbacks_UpgradeOfferIgnored(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u := r.Header.Get("Upgrade"); u != "" {
			t.Errorf("cyoda got the offer %q", u)
		}
		ok(w, r)
	})
	for name, route := range routes(t, h) {
		header := route.header.Clone()
		header.Set("Connection", "Upgrade, HTTP2-Settings")
		header.Set("Upgrade", "h2c")
		header.Set("HTTP2-Settings", "AAEAAEAAAAIAAAAA")
		resp := do(t, 1, http.MethodGet, "http://"+route.addr+"/", nil, header)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", name, resp.StatusCode)
		}
	}
}

// A server may close a connection after an answer without saying so.
func TestCallbacks_NoReuseOfClosedConnection(t *testing.T) {
	addr := rawServer(t, answerAndClose)
	o := CallbackOptions{CyodaURL: addr, GRPCURL: addr}
	d := door(t, o)
	for i := range 50 {
		if got := callers["REST"](t, d); got.status != http.StatusOK {
			t.Fatalf("callback %d: %+v", i, got)
		}
	}
}

// The connection of a callback does not stay open after it.
func TestCallbacks_ConnectionClosed(t *testing.T) {
	closed := make(chan struct{})
	addr := rawServer(t, func(c net.Conn) {
		defer close(closed)
		defer c.Close()
		in := bufio.NewReader(c)
		if r, err := http.ReadRequest(in); err == nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
		_, _ = in.ReadByte()
	})
	callers["REST"](t, door(t, CallbackOptions{CyodaURL: addr, GRPCURL: addr}))
	wait(t, closed, "the connection to cyoda is closed")
}

// rawServer hands each connection it accepts to h and returns its address.
func rawServer(t *testing.T, h func(net.Conn)) *url.URL {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { lis.Close() })
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go h(c)
		}
	}()
	return mustURL(t, "http://"+lis.Addr().String())
}

func TestCallbacks_BrokenAnswers(t *testing.T) {
	respond := func(answer string) func(net.Conn) {
		return func(c net.Conn) {
			defer c.Close()
			if r, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			_, _ = io.WriteString(c, answer)
		}
	}
	t.Run("not HTTP", func(t *testing.T) {
		log := captureLog(t)
		addr := rawServer(t, respond("HTTP/1.1 leaked\r\n\r\n"))
		got := callers["REST"](t, door(t, CallbackOptions{CyodaURL: addr, GRPCURL: addr}))
		if want := (outcome{status: 502, code: "CALLBACK_FORWARD_FAILED"}); got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
		if s := log.String(); !strings.Contains(s, "level=ERROR") || strings.Contains(s, "leaked") {
			t.Errorf("log = %q, want an ERROR line without cyoda's text", s)
		}
	})
	t.Run("cut short", func(t *testing.T) {
		log := captureLog(t)
		addr := rawServer(t, respond("HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\npart"))
		resp := do(t, 1, http.MethodGet, "http://"+door(t, CallbackOptions{CyodaURL: addr, GRPCURL: addr})+"/", nil, nil)
		defer resp.Body.Close()
		if body, err := io.ReadAll(resp.Body); err == nil {
			t.Errorf("the answer ended well after %q", body)
		}
		if s := log.String(); strings.Count(s, "level=ERROR") != 1 {
			t.Errorf("log = %q, want one ERROR line", s)
		}
	})
}
