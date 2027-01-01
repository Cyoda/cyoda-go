package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	"github.com/cyoda/cyoda-go/internal/sidecar"
)

// endpoint_harness_test.go builds the stacks of the endpoint tests: the full
// server of newCalloutHarness with an operator's list, and at the listed
// address either a real sidecar in front of a small HTTP application or a
// compute node written by hand, for what a sidecar never does.

const (
	// endpointTag is the tag of the listed endpoint. Each stack has a list and a
	// member registry of its own, so stacks do not meet.
	endpointTag  = "endpoint-tag"
	endpointName = "orders"
	// endpointSoon bounds a wait for what must happen.
	endpointSoon = 20 * time.Second
	childPayload = `{"name":"child","amount":1,"status":"new"}`
)

// listedEndpoint is one entry of the operator's list.
type listedEndpoint struct{ name, tenant, tag, url, login string }

// endpointAt is the entry of the endpoint most tests use.
func endpointAt(url string) listedEndpoint {
	return listedEndpoint{endpointName, harnessTenant, endpointTag, url, "none"}
}

// writeEndpointsFile writes the operator's list and returns its path.
func writeEndpointsFile(t *testing.T, list ...listedEndpoint) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("endpoints:\n")
	for _, e := range list {
		fmt.Fprintf(&b, "  - {name: %q, tenant: %q, tags: [%q], url: %q, login: %q}\n", e.name, e.tenant, e.tag, e.url, e.login)
	}
	path := filepath.Join(t.TempDir(), "endpoints.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write the endpoints file: %v", err)
	}
	return path
}

// withEndpoints is a configuration with the operator's list, then configure.
func withEndpoints(t *testing.T, configure func(*app.Config), list ...listedEndpoint) func(*app.Config) {
	t.Helper()
	file := writeEndpointsFile(t, list...)
	return func(cfg *app.Config) {
		cfg.Callout.EndpointsFile = file
		if configure != nil {
			configure(cfg)
		}
	}
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	return lis
}

// flakyListener closes the connections it accepts for as long as down is set, or
// while failures are left. accepted counts them all.
type flakyListener struct {
	net.Listener
	down     atomic.Bool
	failures atomic.Int32
	accepted atomic.Int32
}

func (l *flakyListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.accepted.Add(1)
		if !l.down.Load() && l.failures.Add(-1) < 0 {
			return conn, nil
		}
		_ = conn.Close()
	}
}

// runningSidecar is a sidecar of this process and the application behind it.
type runningSidecar struct {
	application *httptest.Server
	// callbackBase and callbackGRPC are where the application sends its
	// callbacks. cyoda's REST answers pass the OpenAPI validator on their way back.
	// callbackPort is the sidecar's own address, for a test that must have nothing
	// between it and the sidecar.
	callbackBase string
	callbackPort string
	callbackGRPC *grpc.ClientConn
	// stop asks the sidecar to end, as SIGTERM does; ended is closed when it
	// has, with its error in runErr.
	stop   context.CancelFunc
	ended  chan struct{}
	runErr error
}

// awaitEnd returns what ended the sidecar.
func (s *runningSidecar) awaitEnd(t *testing.T) error {
	t.Helper()
	select {
	case <-s.ended:
		return s.runErr
	case <-time.After(endpointSoon):
		t.Fatal("the sidecar did not end")
		return nil
	}
}

// startSidecar runs a sidecar on callouts for the cyoda of h, with the compute
// client of h's tenant, and serves app as its application. configure may be nil.
func startSidecar(t *testing.T, h *callbackHarness, callouts net.Listener, app http.Handler, configure func(*sidecar.Config)) *runningSidecar {
	t.Helper()
	s := &runningSidecar{application: httptest.NewServer(app), ended: make(chan struct{})}
	t.Cleanup(func() {
		s.application.CloseClientConnections() // Close waits for open requests
		s.application.Close()
	})
	h.computeBearer(t) // creates the client on first use
	cfg := sidecar.Config{
		AppURL:       s.application.URL + "/callout",
		CyodaURL:     h.baseURL + "/api",
		CyodaGRPCURL: "http://" + h.grpcAddr,
		Audience:     "http://" + callouts.Addr().String(),
		TenantID:     harnessTenant,
		ClientID:     h.computeCred.id,
		ClientSecret: h.computeCred.secret,
		CallerCheck:  sidecar.CallerCheckToken,
	}
	if configure != nil {
		configure(&cfg)
	}
	sc, err := sidecar.New(cfg)
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	callbacks := listenLoopback(t)
	s.callbackGRPC, err = grpc.NewClient(callbacks.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial the callback port: %v", err)
	}
	t.Cleanup(func() { _ = s.callbackGRPC.Close() })
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	go func() {
		defer close(s.ended)
		s.runErr = sc.Run(ctx, callouts, callbacks)
	}()
	t.Cleanup(func() {
		stop()
		_ = s.awaitEnd(t)
	})
	s.callbackPort = "http://" + callbacks.Addr().String()
	s.callbackBase = validatedCallbacks(t, s.callbackPort)
	return s
}

// validatedCallbacks passes the REST callbacks on to the sidecar at address and
// cyoda's answers through the OpenAPI validator, and returns where. cyoda answers a
// callback with a pass on the callout's stream, so that answer passes no other
// validated server. What the sidecar itself answers is not of cyoda's API, and
// goes round the validator.
func validatedCallbacks(t *testing.T, address string) string {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil {
		t.Fatalf("the callback port's address: %v", err)
	}
	// A connection for each callback: one kept for later could be closed by the
	// sidecar just when it is used again.
	transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := r.Clone(r.Context())
		out.URL.Scheme, out.URL.Host, out.Host = target.Scheme, target.Host, ""
		resp, err := transport.RoundTrip(out)
		if err != nil {
			panic(http.ErrAbortHandler) // the application sees a lost connection as one
		}
		defer resp.Body.Close()
		var pass http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			resp.Header.Del("Connection") // is about the one to the sidecar
			maps.Copy(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			if _, err := io.Copy(w, resp.Body); err != nil {
				panic(http.ErrAbortHandler)
			}
		})
		if !refusedBySidecar(resp) {
			pass = validated(pass)
		}
		pass.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections() // Close waits for open requests
		srv.Close()
	})
	return srv.URL
}

// sidecarRefusals are the error codes of the sidecar's own refusals, by status.
var sidecarRefusals = map[int]string{
	http.StatusBadRequest: "BAD_REQUEST",
	http.StatusForbidden:  "FORBIDDEN",
	http.StatusGone:       "CALLOUT_SUPERSEDED",
	http.StatusBadGateway: "CALLBACK_FORWARD_FAILED",
}

// refusedBySidecar reports whether resp is a refusal of the sidecar and not an
// answer of cyoda. cyoda can answer the same codes, but its CORS layer puts
// "Vary: Origin" on every answer of the API, which the sidecar never does. An
// answer without it counts as the sidecar's only if it is one the sidecar gives.
func refusedBySidecar(resp *http.Response) bool {
	code, known := sidecarRefusals[resp.StatusCode]
	if !known || slices.Contains(resp.Header.Values("Vary"), "Origin") {
		return false
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var problem problemDoc
	return json.Unmarshal(body, &problem) == nil && problem.Properties["errorCode"] == code
}

// callbacksOf is a harness whose callbacks go through s, without an
// Authorization: the sidecar adds its client's. It serves reqCtx and the
// helpers that call back through a harness; it has no stack.
func (s *runningSidecar) callbacksOf(owner *testing.T) *callbackHarness {
	return &callbackHarness{baseURL: s.callbackBase, apiConn: s.callbackGRPC, owner: owner}
}

// endpointHarness is a stack with one endpoint: a sidecar and its application.
type endpointHarness struct {
	*callbackHarness
	*runningSidecar
	url string // the endpoint's, as in the operator's list
	// through makes callbacks as the application does.
	through *callbackHarness
}

// newEndpointHarness starts the server, the sidecar and the application. A nil
// app runs the closures registered on the harness; a scripted app gets the
// harness's callbacks.
func newEndpointHarness(t *testing.T, configure func(*app.Config), app http.Handler) *endpointHarness {
	t.Helper()
	callouts := listenLoopback(t)
	h := &endpointHarness{url: "http://" + callouts.Addr().String()}
	h.callbackHarness = newCalloutHarness(t, withEndpoints(t, configure, endpointAt(h.url)))
	if app == nil {
		app = scriptedApp(h.registeredScript)
	}
	h.runningSidecar = startSidecar(t, h.callbackHarness, callouts, app, nil)
	h.through = h.callbacksOf(t)
	if a, ok := app.(*scriptedApplication); ok {
		a.attach(h.callbackHarness, h.through)
	}
	return h
}

// scriptedApplication is an HTTP application that does with each callout what a
// cnodeScript says, and records it with the harness.
type scriptedApplication struct {
	script   cnodeScript
	attached chan struct{} // closed when the next two are set
	h        *callbackHarness
	through  *callbackHarness
}

func scriptedApp(script cnodeScript) *scriptedApplication {
	return &scriptedApplication{script: script, attached: make(chan struct{})}
}

func (a *scriptedApplication) attach(h, through *callbackHarness) {
	a.h, a.through = h, through
	close(a.attached)
}

// request reads a callout as the sidecar posts it.
func (a *scriptedApplication) request(r *http.Request) (calcRequest, error) {
	<-a.attached
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return calcRequest{}, err
	}
	return readPostedCallout(a.through, r.Header, body)
}

// readPostedCallout decodes a callout in the CloudEvents HTTP binding. Its
// callbacks go through h.
func readPostedCallout(h *callbackHarness, header http.Header, body []byte) (calcRequest, error) {
	ce := &cepb.CloudEvent{Attributes: map[string]*cepb.CloudEvent_CloudEventAttributeValue{}}
	for name := range header {
		attribute, ok := strings.CutPrefix(strings.ToLower(name), "ce-")
		if !ok {
			continue
		}
		value, err := url.PathUnescape(header.Get(name))
		if err != nil {
			return calcRequest{}, fmt.Errorf("header %s: %w", name, err)
		}
		switch attribute {
		case "id":
			ce.Id = value
		case "type":
			ce.Type = value
		default:
			ce.Attributes[attribute] = &cepb.CloudEvent_CloudEventAttributeValue{
				Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeString{CeString: value}}
		}
	}
	return h.parseCalcRequest(ce.Type, ce, body), nil
}

func (a *scriptedApplication) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req, err := a.request(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reply := a.script(r.Context(), a.record(req), req.rc)
	switch reply.kind {
	case replySilent:
		<-r.Context().Done()
		return
	case replyCloseStream:
		panic(http.ErrAbortHandler) // closes the connection
	}
	ce, err := reply.cloudEvent(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, ce.GetTextData())
}

func (a *scriptedApplication) record(req calcRequest) receivedCallout {
	return a.h.callouts.add(receivedOf("application", req))
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

// handWrittenCnode is a CalloutService that does with each stream what script
// says; the stream ends when script returns.
type handWrittenCnode struct {
	cyodapb.UnimplementedCalloutServiceServer
	url    string // the node's, as in the operator's list
	script func(*cnodeStream) error
	opened atomic.Int32
	h      *callbackHarness
}

// newHandWrittenHarness is a stack whose one endpoint is a hand-written compute
// node.
func newHandWrittenHarness(t *testing.T, configure func(*app.Config), script func(*cnodeStream) error) (*callbackHarness, *handWrittenCnode) {
	t.Helper()
	lis := listenLoopback(t)
	h := newCalloutHarness(t, withEndpoints(t, configure, endpointAt("http://"+lis.Addr().String())))
	return h, serveHandWritten(t, h, lis, script)
}

// serveHandWritten runs a hand-written compute node of h on lis.
func serveHandWritten(t *testing.T, h *callbackHarness, lis net.Listener, script func(*cnodeStream) error, options ...grpc.ServerOption) *handWrittenCnode {
	t.Helper()
	n := &handWrittenCnode{url: "http://" + lis.Addr().String(), script: script, h: h}
	gs := grpc.NewServer(append(options, grpc.MaxRecvMsgSize(calloutstream.MaxMessage))...)
	cyodapb.RegisterCalloutServiceServer(gs, n)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return n
}

func (n *handWrittenCnode) Callout(s cyodapb.CalloutService_CalloutServer) error {
	stream := &cnodeStream{h: n.h, stream: s, number: int(n.opened.Add(1))}
	defer stream.end()
	return n.script(stream)
}

// cnodeStream is one try of a callout on a handWrittenCnode.
type cnodeStream struct {
	h      *callbackHarness
	stream cyodapb.CalloutService_CalloutServer
	number int // 1 for the first stream the node was opened
	req    calcRequest

	sending sync.Mutex
	conn    *calloutstream.Conn
}

func (s *cnodeStream) ctx() context.Context { return s.stream.Context() }

// tokens are the callout tokens the stream came with.
func (s *cnodeStream) tokens() []string {
	return metadata.ValueFromIncomingContext(s.ctx(), calloutstream.TokenKey)
}

func (s *cnodeStream) send(f *cyodapb.CalloutFrame) error {
	s.sending.Lock()
	defer s.sending.Unlock()
	return s.stream.Send(f)
}

func (s *cnodeStream) end() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

// take says that the node is ready, waits for the work and records it. From
// then on the callback connection is open.
func (s *cnodeStream) take() error {
	if err := s.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Ready{Ready: &cyodapb.Ready{}}}); err != nil {
		return err
	}
	first, err := s.stream.Recv()
	if err != nil {
		return err
	}
	work := first.GetWork()
	if work == nil {
		return errors.New("the first frame is not the work")
	}
	eventType, payload, err := internalgrpc.ParseCloudEvent(work)
	if err != nil {
		return err
	}
	s.req = s.h.parseCalcRequest(eventType, work, payload)
	s.h.callouts.add(receivedOf("hand-written", s.req))
	s.conn = calloutstream.New(func(p []byte) error {
		return s.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Tunnel{Tunnel: p}})
	})
	go func() {
		for {
			f, err := s.stream.Recv()
			if err != nil {
				_ = s.conn.Close()
				return
			}
			_ = s.conn.Feed(f.GetTunnel())
		}
	}()
	return nil
}

// createChild creates an entity of model through the stream and in the callout's
// transaction.
func (s *cnodeStream) createChild(bearer, model string) error {
	rc := *s.req.rc
	rc.h = s.overREST(bearer)
	_, err := createChild(&rc, model)
	return err
}

// overREST is a harness whose HTTP callbacks go through the stream. The callback
// connection has one client, so a stream uses this or overGRPC, once.
func (s *cnodeStream) overREST(bearer string) *callbackHarness {
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	h := &callbackHarness{owner: s.h.owner, baseURL: "http://cyoda", client: &http.Client{Transport: &http.Transport{
		Protocols:   &h2c,
		DialContext: func(context.Context, string, string) (net.Conn, error) { return s.conn, nil },
	}}}
	h.bearerVal.Store(bearer)
	return h
}

// overGRPC is a harness whose gRPC callbacks go through the stream.
func (s *cnodeStream) overGRPC(bearer string) (*callbackHarness, error) {
	conn, err := grpc.NewClient("passthrough:///cyoda", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return s.conn, nil }))
	if err != nil {
		return nil, err
	}
	context.AfterFunc(s.ctx(), func() { _ = conn.Close() })
	h := &callbackHarness{owner: s.h.owner, apiConn: conn}
	h.bearerVal.Store(bearer)
	return h, nil
}

// reply sends the answer r.
func (s *cnodeStream) reply(r cnodeReply) error {
	ce, err := r.cloudEvent(s.req)
	if err != nil {
		return err
	}
	return s.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Answer{Answer: ce}})
}

func (s *cnodeStream) notDelivered() error {
	return s.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_NotDelivered{NotDelivered: &cyodapb.NotDelivered{}}})
}

// endpointProc is the processor of most endpoint tests, on the endpoint's tag.
// config is merged over its settings.
func endpointProc(name string, config map[string]any) procSpec {
	cfg := map[string]any{"calculationNodesTags": endpointTag}
	for k, v := range config {
		cfg[k] = v
	}
	return procSpec{name, "SYNC", cfg}
}

// orderModel sets up a model whose entities run procs when they are created.
func (h *callbackHarness) orderModel(t *testing.T, procs ...procSpec) string {
	t.Helper()
	model := uniq("ep-order")
	h.SetupModelWithWorkflow(t, model, chainWorkflowJSON("wf-"+model, procs...))
	return model
}

// childModel sets up the model of the entities that callbacks create.
func (h *callbackHarness) childModel(t *testing.T) string {
	t.Helper()
	model := uniq("ep-child")
	h.SetupModelWithWorkflow(t, model, secondaryWorkflow)
	return model
}

// requireCount checks how many entities of model a new request finds.
func (h *callbackHarness) requireCount(t *testing.T, what, model string, want int) {
	t.Helper()
	if n := h.countEntities(t, model); n != want {
		t.Errorf("%d %s stored; want %d", n, what, want)
	}
}

// createOrder starts the create of an entity and returns its outcome on the
// channel.
func (h *callbackHarness) createOrder(model string) <-chan createEntityResult {
	done := make(chan createEntityResult, 1)
	go func() { done <- h.CreateEntityRaw(model, 1, workflowSampleModel) }()
	return done
}

// awaitSignal waits for what must happen.
func awaitSignal[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(endpointSoon):
		t.Fatalf("%s: not seen within %s", what, endpointSoon)
		panic("unreachable")
	}
}
