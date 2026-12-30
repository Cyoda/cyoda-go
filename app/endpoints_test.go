package app_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	_ "github.com/cyoda/cyoda-go/plugins/sqlite"
)

const soon = 15 * time.Second // for what must happen

// endpointNode is a compute node that is called at an address. It does with each
// piece of work what work says, and gives the answer that succeeds.
type endpointNode struct {
	cyodapb.UnimplementedCalloutServiceServer
	url      string
	notReady bool
	tokens   chan []string // the callout tokens each stream came with
	work     func(callbacks)
}

func startEndpointNode(t *testing.T, n *endpointNode) *endpointNode {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n.url = "http://" + lis.Addr().String()
	n.tokens = make(chan []string, 100)
	gs := grpc.NewServer(grpc.MaxRecvMsgSize(calloutstream.MaxMessage))
	cyodapb.RegisterCalloutServiceServer(gs, n)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return n
}

func (n *endpointNode) Callout(s cyodapb.CalloutService_CalloutServer) error {
	n.tokens <- metadata.ValueFromIncomingContext(s.Context(), calloutstream.TokenKey)
	if n.notReady {
		<-s.Context().Done()
		return nil
	}
	if err := s.Send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Ready{Ready: &cyodapb.Ready{}}}); err != nil {
		return err
	}
	first, err := s.Recv()
	if err != nil {
		return err
	}
	work := first.GetWork()
	var request struct{ RequestID string }
	if err := json.Unmarshal([]byte(work.GetTextData()), &request); err != nil {
		return err
	}

	var sending sync.Mutex
	send := func(f *cyodapb.CalloutFrame) error {
		sending.Lock()
		defer sending.Unlock()
		return s.Send(f)
	}
	conn := calloutstream.New(func(p []byte) error {
		return send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Tunnel{Tunnel: p}})
	})
	defer conn.Close()
	go func() {
		for {
			f, err := s.Recv()
			if err != nil {
				_ = conn.Close()
				return
			}
			_ = conn.Feed(f.GetTunnel())
		}
	}()
	if n.work != nil {
		var h2c http.Protocols
		h2c.SetUnencryptedHTTP2(true)
		n.work(callbacks{
			ctx: s.Context(),
			client: &http.Client{Timeout: soon, Transport: &http.Transport{
				Protocols:   &h2c,
				DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
			}},
			pass: internalgrpc.TxTokenFromCloudEvent(work),
		})
	}
	answer, err := internalgrpc.NewCloudEvent(internalgrpc.EntityProcessorCalculationResponse,
		map[string]any{"requestId": request.RequestID, "success": true})
	if err != nil {
		return err
	}
	return send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Answer{Answer: answer}})
}

// callbacks makes callbacks on the stream of one callout.
type callbacks struct {
	ctx    context.Context // the stream's
	client *http.Client
	pass   string
}

func (c callbacks) rest(bearer, method, path, body string) (int, string, error) {
	req, err := http.NewRequest(method, "http://cyoda"+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tx-Token", c.pass)
	return send(c.client, req, bearer)
}

// entity reads an entity with the entitySearch RPC and returns the answer's
// JSON.
func (c callbacks) entity(bearer, id string) (string, error) {
	ce, err := internalgrpc.NewCloudEvent(internalgrpc.EntityGetRequest, map[string]any{"id": "get", "entityId": id})
	if err != nil {
		return "", err
	}
	message, err := proto.Marshal(ce)
	if err != nil {
		return "", err
	}
	body := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
	req, err := http.NewRequest(http.MethodPost, "http://cyoda"+cyodapb.CloudEventsService_EntitySearch_FullMethodName, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	req.Header.Set("Tx-Token", c.pass)
	_, raw, err := send(c.client, req, bearer)
	if err != nil {
		return "", err
	}
	if len(raw) < 5 {
		return "", fmt.Errorf("the RPC answered no message")
	}
	var answer cepb.CloudEvent
	if err := proto.Unmarshal([]byte(raw[5:]), &answer); err != nil {
		return "", err
	}
	return answer.GetTextData(), nil
}

// both creates a note over REST and reads it over gRPC.
func (c callbacks) both() error {
	status, answer, err := c.rest("", http.MethodPost, "/entity/JSON/note/1", `{"n":2}`)
	if err != nil || status != http.StatusOK {
		return fmt.Errorf("REST callback: %d %s, %v", status, answer, err)
	}
	if answer, err = c.entity("", createdID(answer)); err != nil || !strings.Contains(answer, `"success":true`) {
		return fmt.Errorf("gRPC callback: %s, %v", answer, err)
	}
	return nil
}

func send(client *http.Client, req *http.Request, bearer string) (int, string, error) {
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), err
}

// createdID is the entity id in the answer to a create.
func createdID(answer string) string {
	var created []struct{ EntityIDs []string }
	if json.Unmarshal([]byte(answer), &created) != nil || len(created) != 1 || len(created[0].EntityIDs) != 1 {
		return ""
	}
	return created[0].EntityIDs[0]
}

func endpointsFile(t *testing.T, tenant, url string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "endpoints.yaml")
	list := fmt.Sprintf("endpoints:\n  - {name: orders, tenant: %s, tags: [orders], url: %q, login: none}\n", tenant, url)
	if err := os.WriteFile(path, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// apiClient calls the public HTTP port of an app.
type apiClient struct {
	t      *testing.T
	url    string
	bearer string
}

func (c apiClient) do(method, path, body string) (int, string) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	status, answer, err := send(http.DefaultClient, req, c.bearer)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, answer
}

func (c apiClient) ok(method, path, body string) string {
	c.t.Helper()
	status, answer := c.do(method, path, body)
	if status != http.StatusOK {
		c.t.Fatalf("%s %s: %d %s", method, path, status, answer)
	}
	return answer
}

func (c apiClient) model(name string) {
	c.t.Helper()
	c.ok(http.MethodPost, "/model/import/JSON/SAMPLE_DATA/"+name+"/1", `{"n":1}`)
	c.ok(http.MethodPut, "/model/"+name+"/1/lock", "")
}

const oneTry = `,"retryPolicy":"NONE"`

// orders sets up the model "order". Its entities leave state OPEN for DONE
// through a processor for the tag "orders"; more is added to that transition,
// and config to the processor's settings.
func (c apiClient) orders(more, config string) {
	c.t.Helper()
	c.model("order")
	c.ok(http.MethodPost, "/model/order/1/workflow/import", `{"importMode":"REPLACE","workflows":[{
		"version":"1.1","name":"wf","initialState":"OPEN","active":true,"states":{
			"OPEN":{"transitions":[{"name":"go","next":"DONE","manual":false`+more+`,"processors":[
				{"type":"externalized","name":"p","executionMode":"SYNC","config":{"attachEntity":true,"calculationNodesTags":"orders"`+config+`}}]}]},
			"DONE":{}}}]}`)
}

func serveApp(t *testing.T, a *app.App, bearer string) apiClient {
	t.Helper()
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(func() {
		srv.Close()
		a.Shutdown()
		_ = a.Close()
	})
	return apiClient{t: t, url: srv.URL, bearer: bearer}
}

func mockConfig(t *testing.T, url string) app.Config {
	cfg := app.DefaultConfig()
	cfg.ContextPath = ""
	cfg.Callout.EndpointsFile = endpointsFile(t, cfg.IAM.MockTenantID, url)
	return cfg
}

func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A callout runs through a listed endpoint. Its callbacks, over REST and over
// gRPC, take part in the callout's transaction.
func TestApp_CalloutThroughAnEndpoint(t *testing.T) {
	for name, httpPortServesGRPC := range map[string]bool{"gRPC port only": false, "gRPC on the HTTP port too": true} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			key := generateTestPEM(t)
			var api apiClient
			var noteID string
			n := startEndpointNode(t, &endpointNode{work: func(c callbacks) {
				status, answer, err := c.rest(api.bearer, http.MethodPost, "/api/entity/JSON/note/1", `{"n":2}`)
				if err != nil || status != http.StatusOK {
					t.Errorf("REST callback: %d %s, %v", status, answer, err)
					return
				}
				noteID = createdID(answer)
				if status, _ := api.do(http.MethodGet, "/api/entity/"+noteID, ""); status != http.StatusNotFound {
					t.Errorf("the note outside its transaction: %d, want 404", status)
				}
				if answer, err := c.entity(api.bearer, noteID); err != nil || !strings.Contains(answer, `"success":true`) {
					t.Errorf("gRPC callback: %s, %v, want the note", answer, err)
				}
			}})
			cfg := app.DefaultConfig()
			cfg.IAM.Mode, cfg.IAM.JWTSigningKey, cfg.IAM.JWTIssuer, cfg.IAM.JWTExpiry = "jwt", key, "cyoda", 3600
			cfg.OTelEnabled = true // its middleware is on the way of a callback
			cfg.HTTP.ServeGRPC = httpPortServesGRPC
			cfg.Callout.EndpointsFile = endpointsFile(t, "acme", n.url)
			cfg.Callout.ReadyTimeout, cfg.Callout.PassAllowance = 17*time.Second, 25*time.Second
			a := app.New(cfg)
			signer, err := auth.ParseRSAPrivateKeyFromPEM([]byte(key))
			if err != nil {
				t.Fatal(err)
			}
			api = serveApp(t, a, mintAppToken(t, signer, "ROLE_M2M"))
			root := api.url
			api.url = root + "/api"
			api.model("note")
			api.orders("", oneTry)
			api.url = root

			id := createdID(api.ok(http.MethodPost, "/api/entity/JSON/order/1", `{"n":1}`))
			if entity := api.ok(http.MethodGet, "/api/entity/"+id, ""); !strings.Contains(entity, `"DONE"`) {
				t.Errorf("the order is %s, want state DONE", entity)
			}
			api.ok(http.MethodGet, "/api/entity/"+noteID, "")

			tokens := <-n.tokens
			if len(tokens) != 1 {
				t.Fatalf("%d callout tokens, want 1", len(tokens))
			}
			if err := auth.VerifyCalloutToken(tokens[0], auth.NewLocalKeySource(a.AuthService().KeyStore()), n.url, "acme"); err != nil {
				t.Errorf("callout token: %v", err)
			}
			parsed, err := auth.Parse(tokens[0])
			if err != nil {
				t.Fatal(err)
			}
			if iss := parsed.Claims["iss"]; iss != "cyoda" {
				t.Errorf("iss %v, want cyoda", iss)
			}
			if ttl := parsed.Claims["exp"].(float64) - parsed.Claims["iat"].(float64); ttl != 42 {
				t.Errorf("the token is valid for %v s, want the ready budget and the pass allowance, 42", ttl)
			}
			if out := logs.String(); !strings.Contains(out, "endpoints=1") || strings.Contains(out, tokens[0]) {
				t.Errorf("want the number of endpoints in the log and no token: %s", out)
			}
		})
	}
}

// In mock mode the server has no signing key, and calls without a token.
func TestApp_EndpointInMockModeGetsNoToken(t *testing.T) {
	n := startEndpointNode(t, &endpointNode{})
	api := serveApp(t, app.New(mockConfig(t, n.url)), "")
	api.orders("", oneTry)
	api.ok(http.MethodPost, "/entity/JSON/order/1", `{"n":1}`)
	if tokens := <-n.tokens; len(tokens) != 0 {
		t.Errorf("%d callout tokens, want none", len(tokens))
	}
}

// The configured ready budget is the one the callout waits for.
func TestApp_EndpointNotReadyWithinTheBudget(t *testing.T) {
	n := startEndpointNode(t, &endpointNode{notReady: true})
	cfg := mockConfig(t, n.url)
	cfg.Callout.ReadyTimeout = 2 * time.Second
	api := serveApp(t, app.New(cfg), "")
	api.orders("", oneTry)
	start := time.Now()
	status, answer := api.do(http.MethodPost, "/entity/JSON/order/1", `{"n":1}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(answer, "DISPATCH_TIMEOUT") {
		t.Errorf("answered %d %s, want 503 DISPATCH_TIMEOUT", status, answer)
	}
	if took := time.Since(start); took < cfg.Callout.ReadyTimeout || took > soon {
		t.Errorf("answered after %v, want the ready budget of 2s", took)
	}
	select {
	case <-n.tokens:
	default:
		t.Error("the endpoint was not tried")
	}
}

// A scheduled run that is due when the server starts is one whose callout and
// callbacks work at its first try.
func TestApp_SchedulerStartsAfterTheDoors(t *testing.T) {
	t.Setenv("CYODA_SQLITE_PATH", filepath.Join(t.TempDir(), "cyoda.db"))
	done := make(chan error, 10)
	n := startEndpointNode(t, &endpointNode{work: func(c callbacks) { done <- c.both() }})
	cfg := mockConfig(t, n.url)
	cfg.StorageBackend = "sqlite"
	cfg.Scheduler.RetryDelay = time.Minute        // a second try comes too late for the test
	cfg.Scheduler.ScanInterval = time.Millisecond // the first claim comes at once
	cfg.Scheduler.Enabled = false

	before := app.New(cfg)
	srv := httptest.NewServer(before.Handler())
	api := apiClient{t: t, url: srv.URL}
	api.model("note")
	api.orders(`,"schedule":{"delayMs":1}`, oneTry)
	id := createdID(api.ok(http.MethodPost, "/entity/JSON/order/1", `{"n":1}`))
	srv.Close()
	before.Shutdown()
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}

	cfg.Scheduler.Enabled = true
	api = serveApp(t, app.New(cfg), "")
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(soon):
		t.Fatal("the scheduled run did not call its endpoint")
	}
	for deadline := time.Now().Add(soon); ; time.Sleep(20 * time.Millisecond) {
		entity := api.ok(http.MethodGet, "/entity/"+id, "")
		if strings.Contains(entity, `"DONE"`) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the order is %s, want state DONE", entity)
		}
	}
}

// Stopping the gRPC server leaves a callout and its REST callbacks alone, so a
// request in progress can end well. Close breaks off what is still open.
func TestApp_CloseBreaksOffCalloutStreams(t *testing.T) {
	started, stopped, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	n := startEndpointNode(t, &endpointNode{work: func(c callbacks) {
		close(started)
		<-stopped
		if status, answer, err := c.rest("", http.MethodPost, "/entity/JSON/note/1", `{"n":2}`); err != nil || status != http.StatusOK {
			t.Errorf("REST callback after the gRPC server's stop: %d %s, %v", status, answer, err)
		}
		stopped <- struct{}{}
		<-c.ctx.Done()
		close(ended)
	}})
	a := app.New(mockConfig(t, n.url))
	api := serveApp(t, a, "")
	api.model("note")
	api.orders("", oneTry)
	created := make(chan struct{})
	go func() {
		defer close(created)
		if resp, err := http.Post(api.url+"/entity/JSON/order/1", "application/json", strings.NewReader(`{"n":1}`)); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-created:
		t.Fatal("the create ended without a callout")
	}
	a.StopGRPC()
	stopped <- struct{}{}
	<-stopped
	if err := a.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	select {
	case <-ended:
	case <-time.After(soon):
		t.Error("the callout's stream is open after Close")
	}
	<-created
}

// Close ends a callout, however many tries it has left: it holds a transaction.
func TestApp_CloseEndsACalloutWithTriesLeft(t *testing.T) {
	working := make(chan struct{}, 10)
	for name, tc := range map[string]struct {
		node    *endpointNode
		config  string
		started func(*endpointNode)
	}{
		"endpoint not ready": {&endpointNode{notReady: true}, "", func(n *endpointNode) { <-n.tokens; n.tokens <- nil }},
		"after the work, repeat-safe": {&endpointNode{work: func(c callbacks) { working <- struct{}{}; <-c.ctx.Done() }},
			`,"idempotent":true`, func(*endpointNode) { <-working }},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			n := startEndpointNode(t, tc.node)
			cfg := mockConfig(t, n.url)
			cfg.Callout.FixedNumRetries = 20
			a := app.New(cfg)
			api := serveApp(t, a, "")
			api.orders("", tc.config)
			type answer struct {
				status int
				body   string
				err    error
			}
			created := make(chan answer, 1)
			go func() {
				req, err := http.NewRequest(http.MethodPost, api.url+"/entity/JSON/order/1", strings.NewReader(`{"n":1}`))
				if err != nil {
					created <- answer{err: err}
					return
				}
				req.Header.Set("Content-Type", "application/json")
				status, body, err := send(http.DefaultClient, req, "")
				created <- answer{status, body, err}
			}()
			tc.started(n)
			begin := time.Now()
			if err := a.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			got := <-created
			// The pauses before the other tries take more than half a minute.
			if took := time.Since(begin); took > soon {
				t.Errorf("the callout ended %v after Close began", took)
			}
			if got.err != nil || got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, `"retryable":true`) {
				t.Errorf("answered %d %s, %v, want a retryable 503", got.status, got.body, got.err)
			}
			if len(n.tokens) != 1 {
				t.Errorf("%d tries, want 1", len(n.tokens))
			}
			if out := logs.String(); strings.Contains(out, "level=ERROR") {
				t.Errorf("logged as a failure: %s", out)
			}
		})
	}
}

// Peers have the same list, so a node does not tell them of its endpoints. It
// serves their callbacks itself, though others can reach it at another address.
func TestApp_EndpointTagsAreNotAdvertised(t *testing.T) {
	n := startEndpointNode(t, &endpointNode{work: func(c callbacks) {
		if err := c.both(); err != nil {
			t.Error(err)
		}
	}})
	cfg := mockConfig(t, n.url)
	cfg.Cluster.Enabled = true
	cfg.Cluster.NodeID = "endpoint-node"
	cfg.Cluster.NodeAddr = "http://127.0.0.1:1"
	cfg.Cluster.GossipAddr = "127.0.0.1:0"
	cfg.Cluster.StabilityWindow = 0
	cfg.Cluster.HMACSecret = clusterSecret
	a := app.New(cfg)
	api := serveApp(t, a, "")
	api.model("note")
	api.orders("", oneTry)
	api.ok(http.MethodPost, "/entity/JSON/order/1", `{"n":1}`) // the endpoint serves this node

	nodes, err := a.NodeRegistry().List(t.Context())
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes %+v, %v, want this one", nodes, err)
	}
	if len(nodes[0].Tags) != 0 {
		t.Errorf("the node advertises %v, want nothing", nodes[0].Tags)
	}
}

func TestApp_WarnsForPlainHTTPEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		warns     bool
	}{
		{"another host", "http://orders.example.com", true},
		{"loopback", "http://127.0.0.1:9999", false},
		{"TLS", "https://orders.example.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			cfg := mockConfig(t, tc.url)
			serveApp(t, app.New(cfg), "")
			var warnings []string
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, "endpoint=orders") {
					warnings = append(warnings, line)
				}
			}
			switch {
			case !tc.warns && len(warnings) != 0:
				t.Errorf("warned: %v", warnings)
			case tc.warns && (len(warnings) != 1 || !strings.Contains(warnings[0], "tenantId="+cfg.IAM.MockTenantID)):
				t.Errorf("warnings %v, want one with the tenant and the name", warnings)
			}
		})
	}
}

func TestApp_NoEndpointsNoLogLine(t *testing.T) {
	logs := captureLogs(t)
	serveApp(t, app.New(app.DefaultConfig()), "")
	if out := logs.String(); strings.Contains(out, "endpoint") {
		t.Errorf("endpoints are in the log: %s", out)
	}
}

func TestApp_EndpointsFileRefusedStopsStartup(t *testing.T) {
	if os.Getenv("BE_CRASHER") == "1" {
		cfg := app.DefaultConfig()
		cfg.Callout.EndpointsFile = os.Getenv("TEST_ENDPOINTS_FILE")
		_ = app.New(cfg)
		os.Exit(0)
	}
	broken := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(broken, []byte("endpoints: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{"missing": filepath.Join(t.TempDir(), "none.yaml"), "refused": broken} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestApp_EndpointsFileRefusedStopsStartup$")
			cmd.Env = append(os.Environ(), "BE_CRASHER=1", "TEST_ENDPOINTS_FILE="+file)
			out, err := cmd.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != 1 {
				t.Fatalf("ended with %v, want exit code 1; output: %s", err, out)
			}
			if s := string(out); !strings.Contains(s, "ERROR") || !strings.Contains(s, "callout-endpoints") ||
				!strings.Contains(s, file) || strings.Contains(s, "panic:") {
				t.Errorf("output %s, want an ERROR of the phase callout-endpoints that names the file", s)
			}
			if strings.Contains(string(out), "storage backend selected") {
				t.Error("the storage was opened before the list was read")
			}
		})
	}
}
