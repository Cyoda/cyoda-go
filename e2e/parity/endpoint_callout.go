package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	spi "github.com/cyoda/cyoda-go-spi"

	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/e2e/parity/client"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	"github.com/cyoda/cyoda-go/internal/sidecar"
)

// endpoint_callout.go — callouts to an address of the operator's list, on every
// backend. The list is read at the server's start, so each scenario has a fresh
// stack of its own (FreshStackFixture). The endpoint is a real sidecar in this
// process, before a small web service that plays the application. The sidecar
// checks the callout token against the keys of the stack, and is an M2M client
// of the tenant.
//
// The failure table, the token's refusals and everything that depends on timing
// are the subject of internal/e2e.

const (
	epTag = "ep"
	// epCallbackLimit bounds one callback of the application.
	epCallbackLimit = 15 * time.Second
)

// epWork is a callout as the application received it.
type epWork struct {
	Type      string // the CloudEvent type
	Name      string // of the processor, criterion or function
	RequestID string
	Data      json.RawMessage // the entity's
	Try       int             // 1 for the first request with this RequestID
	pass      string          // never logged
}

// epReply is what the application answers: status, and on 200 the fields of the
// response beside those that every response has. The zero value reports success.
type epReply struct {
	status int
	fields map[string]any
}

// epStack is a fresh stack whose operator lists one endpoint for the tenant.
type epStack struct {
	c *client.Client
	// callbacks is the address at which the application makes its callbacks.
	callbacks string
	door      *epDoor

	mu       sync.Mutex
	received []epWork
}

// epDoor is the sidecar's listener for callouts. It closes the next refuse
// connections instead of handing them on.
type epDoor struct {
	net.Listener
	refuse atomic.Int32
}

func (d *epDoor) Accept() (net.Conn, error) {
	for {
		conn, err := d.Listener.Accept()
		if err != nil || d.refuse.Load() == 0 {
			return conn, err
		}
		d.refuse.Add(-1)
		_ = conn.Close()
	}
}

// newEpStack starts the application, a stack that lists its endpoint, and the
// sidecar, or skips when the fixture cannot start a stack. The application
// answers each callout as answer says; answer runs beside the test and must not
// end it.
func newEpStack(t *testing.T, fixture BackendFixture, answer func(*epStack, epWork) epReply) *epStack {
	t.Helper()
	fresh := requireFreshStack(t, fixture)
	tenant := fixture.NewTenant(t)
	callouts, callbacks := epListen(t), epListen(t)
	s := &epStack{callbacks: callbacks.Addr().String(), door: &epDoor{Listener: callouts}}
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, answer) }))
	t.Cleanup(app.Close)

	endpointURL := "http://" + callouts.Addr().String()
	list := filepath.Join(t.TempDir(), "endpoints.yaml")
	entry := fmt.Sprintf("endpoints:\n  - name: app\n    tenant: %q\n    tags: [%s]\n    url: %s\n    login: none\n", tenant.ID, epTag, endpointURL)
	if err := os.WriteFile(list, []byte(entry), 0o600); err != nil {
		t.Fatalf("write the list of endpoints: %v", err)
	}
	stack := fresh.NewFreshStack(t, map[string]string{"CYODA_CALLOUT_ENDPOINTS_FILE": list})
	s.c = client.NewClient(stack.BaseURL(), tenant.Token)

	cred := createChosen(t, s.c, "ep-sidecar")
	sc, err := sidecar.New(sidecar.Config{
		AppURL: app.URL, CyodaURL: stack.BaseURL() + "/api", Audience: endpointURL,
		TenantID: spi.TenantID(tenant.ID), ClientID: cred.ID, ClientSecret: cred.Secret,
		CallerCheck: sidecar.CallerCheckToken,
	})
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- sc.Run(ctx, s.door, callbacks) }()
	t.Cleanup(func() {
		stop()
		if err := <-ended; err != nil {
			t.Errorf("the sidecar ended with an error: %v", err)
		}
	})
	return s
}

func epListen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() }) // for a test that ends before the sidecar runs
	return l
}

// serve is the application: it records the callout and answers it.
func (s *epStack) serve(w http.ResponseWriter, r *http.Request, answer func(*epStack, epWork) epReply) {
	var body struct {
		RequestID     string `json:"requestId"`
		EntityID      string `json:"entityId"`
		ProcessorName string `json:"processorName"`
		CriteriaName  string `json:"criteriaName"`
		FunctionName  string `json:"functionName"`
		Payload       struct {
			Data json.RawMessage `json:"data"`
		} `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "not a callout: "+err.Error(), http.StatusBadRequest)
		return
	}
	work := epWork{
		Type: r.Header.Get("ce-type"), Name: body.ProcessorName + body.CriteriaName + body.FunctionName,
		RequestID: body.RequestID, Data: body.Payload.Data, Try: 1, pass: r.Header.Get("ce-cyodatxtoken"),
	}
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, earlier := range s.received {
			if earlier.RequestID == work.RequestID {
				work.Try++
			}
		}
		s.received = append(s.received, work)
	}()

	reply := answer(s, work)
	if reply.status != 0 && reply.status != http.StatusOK {
		w.WriteHeader(reply.status)
		return
	}
	resp := map[string]any{"id": uuid.NewString(), "requestId": body.RequestID, "entityId": body.EntityID, "success": true}
	for k, v := range reply.fields {
		resp[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// takeReceived returns the callouts the application received since the last
// call, in order. The scenarios call it when an operation has ended, so that no
// more can arrive.
func (s *epStack) takeReceived() []epWork {
	s.mu.Lock()
	defer s.mu.Unlock()
	got := s.received
	s.received = nil
	return got
}

// create creates an entity of model in state wantState and returns it.
func (s *epStack) create(t *testing.T, model, doc, wantState string) client.EntityResult {
	t.Helper()
	id, err := s.c.CreateEntity(t, model, 1, doc)
	if err != nil {
		t.Fatalf("create %s: %v", model, err)
	}
	ent, err := s.c.GetEntity(t, id)
	if err != nil {
		t.Fatalf("GetEntity %s: %v", id, err)
	}
	if ent.Meta.State != wantState {
		t.Fatalf("%s is in state %q; want %q", model, ent.Meta.State, wantState)
	}
	return ent
}

// epFireAt is the time the schedule function of RunEndpointCalloutKinds names.
var epFireAt = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// RunEndpointCalloutKinds: a function criterion, a processor and a schedule
// function are served at an endpoint, and what each answers takes effect: the
// criterion decides the transition, the processor's data is stored, and the
// function's time is that of the scheduled task.
func RunEndpointCalloutKinds(t *testing.T, fixture BackendFixture) {
	s := newEpStack(t, fixture, func(_ *epStack, w epWork) epReply {
		switch w.Name {
		case "accept":
			return epReply{fields: map[string]any{"matches": strings.Contains(string(w.Data), `"new"`)}}
		case "stamp":
			return epReply{fields: map[string]any{"payload": map[string]any{
				"type": "JSON", "data": map[string]any{"name": "Test", "amount": 11, "status": "stamped"},
			}}}
		case "when":
			return epReply{fields: map[string]any{"resultKind": "Schedule", "result": map[string]any{"fireAt": epFireAt.UnixMilli()}}}
		default:
			return epReply{status: http.StatusNotFound}
		}
	})
	const model = "ep-kinds"
	cfg := map[string]any{"calculationNodesTags": epTag, "attachEntity": true}
	cbSetupModel(t, s.c, model, calloutSample, calloutDoc("ep-kinds-wf", "NONE", map[string]any{
		"NONE": map[string]any{"transitions": []any{map[string]any{
			"name": "init", "next": "Open", "manual": false,
			"criterion":  map[string]any{"type": "function", "function": map[string]any{"name": "accept", "config": cfg}},
			"processors": []any{cbProc("stamp", "SYNC", "", cfg)},
		}}},
		"Open": map[string]any{"transitions": []any{map[string]any{
			"name": "AutoClose", "next": "Closed", "manual": false,
			"schedule": map[string]any{"function": map[string]any{
				"name": "when", "resultKind": "Schedule", "calculationNodesTags": epTag, "attachEntity": true,
			}},
		}}},
		"Closed": map[string]any{},
	}))

	requireReceived := func(want ...string) {
		t.Helper()
		var got []string
		for _, w := range s.takeReceived() {
			got = append(got, w.Type+" "+w.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("the application received %q; want %q", got, want)
		}
	}

	ent := s.create(t, model, calloutSample, "Open")
	requireReceived("EntityCriteriaCalculationRequest accept", "EntityProcessorCalculationRequest stamp", "EntityFunctionCalculationRequest when")
	if ent.Data["status"] != "stamped" || ent.Data["amount"] != float64(11) {
		t.Errorf("data = %v; want what the processor answered", ent.Data)
	}
	tasks, err := s.c.ListScheduledTasks(t, url.Values{"entityId": {ent.Meta.ID}})
	if err != nil {
		t.Fatalf("ListScheduledTasks: %v", err)
	}
	if len(tasks.Items) != 1 || !tasks.Items[0].ScheduledTime.Equal(epFireAt) {
		t.Errorf("scheduled tasks = %+v; want one at %s", tasks.Items, epFireAt)
	}

	// The criterion's "no" is a verdict too: nothing else is called.
	s.create(t, model, `{"name":"Test","amount":10,"status":"old"}`, "NONE")
	requireReceived("EntityCriteriaCalculationRequest accept")
}

// epWritten is what a callback that creates an entity was answered: the
// entity's id, or the refusal.
type epWritten struct {
	entityID string
	refusal  string
}

// epWrite creates an entity of model, whose status is the given one, by a
// callback under pass, without a token: the sidecar adds its own.
type epWrite func(ctx context.Context, callbacks, pass, model, status string) (epWritten, error)

func epEntity(status string) map[string]any {
	return map[string]any{"name": "child", "amount": 1, "status": status}
}

func epWriteREST(ctx context.Context, callbacks, pass, model, status string) (epWritten, error) {
	doc, err := json.Marshal(epEntity(status))
	if err != nil {
		return epWritten{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+callbacks+"/api/entity/JSON/"+model+"/1", bytes.NewReader(doc))
	if err != nil {
		return epWritten{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tx-Token", pass)
	req.Close = true
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return epWritten{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return epWritten{}, err
	}
	if resp.StatusCode != http.StatusOK {
		var problem struct {
			Properties struct {
				ErrorCode string `json:"errorCode"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &problem); err != nil {
			return epWritten{}, fmt.Errorf("answered %d without a problem document: %w", resp.StatusCode, err)
		}
		return epWritten{refusal: fmt.Sprintf("%d %s", resp.StatusCode, problem.Properties.ErrorCode)}, nil
	}
	var created []struct {
		EntityIDs []string `json:"entityIds"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || len(created) != 1 || len(created[0].EntityIDs) != 1 {
		return epWritten{}, fmt.Errorf("the answer names no single entity (%v): %s", err, raw)
	}
	return epWritten{entityID: created[0].EntityIDs[0]}, nil
}

func epWriteGRPC(ctx context.Context, callbacks, pass, model, status string) (epWritten, error) {
	conn, err := grpc.NewClient(callbacks, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return epWritten{}, err
	}
	defer conn.Close()
	ce, err := internalgrpc.NewCloudEvent(internalgrpc.EntityCreateRequest, map[string]any{
		"id": uuid.NewString(), "dataFormat": "JSON",
		"payload": map[string]any{"model": map[string]any{"name": model, "version": 1}, "data": epEntity(status)},
	})
	if err != nil {
		return epWritten{}, err
	}
	resp, err := cyodapb.NewCloudEventsServiceClient(conn).EntityManage(metadata.AppendToOutgoingContext(ctx, "tx-token", pass), ce)
	if err != nil {
		return epWritten{}, err
	}
	var env struct {
		Success         bool `json:"success"`
		TransactionInfo struct {
			EntityIDs []string `json:"entityIds"`
		} `json:"transactionInfo"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	raw := resp.GetTextData()
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return epWritten{}, fmt.Errorf("the answer is not an envelope: %w", err)
	}
	if !env.Success {
		// The message begins with the error code that REST names.
		code, _, _ := strings.Cut(env.Error.Message, ":")
		return epWritten{refusal: env.Error.Code + " " + code}, nil
	}
	if len(env.TransactionInfo.EntityIDs) != 1 {
		return epWritten{}, fmt.Errorf("the answer names no single entity: %s", raw)
	}
	return epWritten{entityID: env.TransactionInfo.EntityIDs[0]}, nil
}

// RunEndpointCallbacks: a callback on the callout's own stream, over REST and
// over gRPC, joins the operation's transaction: its write has the operation's
// transaction id, and is undone when the callout fails. Once the callout has
// ended, its pass is refused as superseded and nothing is written.
func RunEndpointCallbacks(t *testing.T, fixture BackendFixture) {
	doors := []struct {
		name     string // also of the processor that writes by this door
		write    epWrite
		wantLate string
		answers  chan epWritten // to the callback of each callout
	}{
		{"rest", epWriteREST, "410 CALLOUT_SUPERSEDED", make(chan epWritten, 2)},
		{"grpc", epWriteGRPC, "CLIENT_ERROR CALLOUT_SUPERSEDED", make(chan epWritten, 2)},
	}
	const failed = "the application gives up"
	s := newEpStack(t, fixture, func(s *epStack, w epWork) epReply {
		report := func(message string) epReply {
			return epReply{fields: map[string]any{"success": false, "error": map[string]any{"code": "APP", "message": message}}}
		}
		for _, door := range doors {
			if door.name != w.Name {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), epCallbackLimit)
			defer cancel()
			got, err := door.write(ctx, s.callbacks, w.pass, "ep-cb-child-"+door.name, "joined")
			if err != nil {
				return report("callback: " + err.Error())
			}
			select {
			case door.answers <- got:
			default:
				return report("the application received more than two callouts")
			}
			if strings.Contains(string(w.Data), `"fail"`) {
				return report(failed)
			}
			return epReply{}
		}
		return epReply{status: http.StatusNotFound}
	})

	for _, door := range doors {
		t.Run(door.name, func(t *testing.T) {
			s.takeReceived() // what an earlier subtest that failed has left
			parent, child := "ep-cb-"+door.name, "ep-cb-child-"+door.name
			cbSetupModel(t, s.c, child, cbSampleSecondary, cbSecondaryWorkflow)
			cbSetupModel(t, s.c, parent, calloutSample, calloutProcessorWF("ep-cb-wf", door.name, epTag, nil))
			requireOne := func(model string) {
				t.Helper()
				if all, err := s.c.ListEntitiesByModel(t, model, 1); err != nil || len(all) != 1 {
					t.Errorf("%d entities of %s, err=%v; want only the one of the callout that succeeded", len(all), model, err)
				}
			}

			// Joined.
			ent := s.create(t, parent, calloutSample, "ACTIVE")
			joined := <-door.answers
			if joined.refusal != "" {
				t.Fatalf("the callback was refused: %s", joined.refusal)
			}
			parentID, childID := uuid.MustParse(ent.Meta.ID), uuid.MustParse(joined.entityID)
			if got, err := s.c.GetEntity(t, childID); err != nil || got.Meta.State != "STORED" {
				t.Fatalf("the callback's entity: state %q, err=%v; want STORED", got.Meta.State, err)
			}
			cbAssertSameTxID(t, s.c, parentID, childID)

			// Undone.
			status, body, err := s.c.CreateEntityRaw(t, parent, 1, `{"name":"Test","amount":10,"status":"fail"}`)
			if err != nil {
				t.Fatalf("CreateEntityRaw: %v", err)
			}
			detail := calloutProblem(t, status, body, http.StatusBadRequest, "WORKFLOW_FAILED", false)
			if !strings.Contains(detail, failed) {
				t.Fatalf("detail = %q; want the failure that follows the callback: %q", detail, failed)
			}
			undone := <-door.answers
			if undone.refusal != "" {
				t.Fatalf("the callback was refused: %s", undone.refusal)
			}
			assertEntityTraceless(t, s.c, undone.entityID)
			requireOne(parent)
			requireOne(child)

			// Late.
			received := s.takeReceived()
			if len(received) != 2 {
				t.Fatalf("the application received %d callouts; want 2", len(received))
			}
			for i, callout := range []string{"succeeded", "failed"} {
				ctx, cancel := context.WithTimeout(t.Context(), epCallbackLimit)
				late, err := door.write(ctx, s.callbacks, received[i].pass, child, "late")
				cancel()
				if err != nil || late.refusal != door.wantLate {
					t.Errorf("a callback after the callout that %s: %+v, err=%v; want the refusal %q", callout, late, err, door.wantLate)
				}
			}
			requireOne(child)
		})
	}
}

// RunEndpointRetryRule: a processor that is not declared idempotent gets
// another try while no endpoint has taken the work, and none once one has. A
// processor that is declared idempotent gets one then too.
func RunEndpointRetryRule(t *testing.T, fixture BackendFixture) {
	// "steady" does the work; "second-time" fails at the first try of a callout,
	// so that another try would succeed.
	s := newEpStack(t, fixture, func(_ *epStack, w epWork) epReply {
		if w.Name == "second-time" && w.Try == 1 {
			return epReply{status: http.StatusInternalServerError}
		}
		return epReply{}
	})

	t.Run("before-hand-off", func(t *testing.T) {
		s.takeReceived() // what an earlier subtest that failed has left
		const model = "ep-retry-before"
		cbSetupModel(t, s.c, model, calloutSample, calloutProcessorWF("ep-retry-wf", "steady", epTag, nil))
		// The stack's first callout, so it opens the first connection.
		s.door.refuse.Store(1)
		s.create(t, model, calloutSample, "ACTIVE")
		if left := s.door.refuse.Load(); left != 0 {
			t.Fatal("no try was refused before its hand-off")
		}
		if got := len(s.takeReceived()); got != 1 {
			t.Errorf("the application received the work %d times; want 1", got)
		}
	})

	t.Run("after-hand-off", func(t *testing.T) {
		s.takeReceived() // what an earlier subtest that failed has left
		cc := calloutCase{c: s.c, model: "ep-retry-after"}
		cbSetupModel(t, cc.c, cc.model, calloutSample, calloutProcessorWF("ep-retry-wf", "second-time", epTag, nil))
		status, body, err := cc.c.CreateEntityRaw(t, cc.model, 1, calloutSample)
		if err != nil {
			t.Fatalf("CreateEntityRaw: %v", err)
		}
		calloutProblem(t, status, body, http.StatusServiceUnavailable, "COMPUTE_MEMBER_DISCONNECTED", true)
		if got := len(s.takeReceived()); got != 1 {
			t.Errorf("the application received the work %d times; want 1", got)
		}
		cc.requireNoEntity(t)
	})

	t.Run("after-hand-off-idempotent", func(t *testing.T) {
		s.takeReceived() // what an earlier subtest that failed has left
		const model = "ep-retry-idempotent"
		cbSetupModel(t, s.c, model, calloutSample, calloutProcessorWF("ep-retry-wf", "second-time", epTag, map[string]any{"idempotent": true}))
		s.create(t, model, calloutSample, "ACTIVE")
		if got := s.takeReceived(); len(got) != 2 || got[1].Try != 2 {
			t.Errorf("the application received %d requests; want 2 of one callout", len(got))
		}
	})
}
