package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/app"
)

// endpoint_callout_test.go drives callouts to a listed endpoint through a
// sidecar to a plain HTTP application, on PostgreSQL.

// TestEndpointCallout_ProcessorCriterionFunction: an application behind a
// sidecar decides a criterion, changes an entity as its processor and computes
// a schedule. The callouts are the ones a dial-in member gets.
func TestEndpointCallout_ProcessorCriterionFunction(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	fireAt := time.Now().Add(time.Hour).UnixMilli()
	h.RegisterCriteria("is-draft", func(rc *reqCtx) (bool, error) { return rc.entityData["status"] == "draft", nil })
	h.RegisterProc("approve", func(rc *reqCtx) (map[string]any, error) {
		data := cloneData(rc.entityData)
		data["status"] = "approved"
		return data, nil
	})
	h.RegisterFunction("when", func(*reqCtx) (string, map[string]any, error) {
		return "Schedule", map[string]any{"fireAt": fireAt}, nil
	})
	config := map[string]any{"calculationNodesTags": endpointTag, "attachEntity": true}
	model := uniq("ep-kinds")
	h.SetupModelWithWorkflow(t, model, workflowDocJSON("wf-"+model, map[string]any{
		"NONE": map[string]any{"transitions": []any{map[string]any{
			"name": "init", "next": "ARMED", "manual": false,
			"criterion":  map[string]any{"type": "function", "function": map[string]any{"name": "is-draft", "config": config}},
			"processors": []any{map[string]any{"type": "externalized", "name": "approve", "executionMode": "SYNC", "config": config}},
		}}},
		"ARMED": map[string]any{"transitions": []any{map[string]any{
			"name": "close", "next": "CLOSED", "manual": false,
			"schedule": map[string]any{"function": map[string]any{
				"name": "when", "resultKind": "Schedule", "calculationNodesTags": endpointTag}},
		}}},
		"CLOSED": map[string]any{},
	}))

	id := createOpen(t, h.callbackHarness, model, workflowSampleModel)
	requireState(t, h.callbackHarness, id, "ARMED")
	if got := h.GetEntityData(t, id)["status"]; got != "approved" {
		t.Errorf("status = %v; want what the processor answered", got)
	}
	if n := queryDB(t, harnessTenant, "SELECT count(*) FROM scheduled_tasks WHERE entity_id = $1 AND scheduled_time = $2", id, fireAt); n != 1 {
		t.Errorf("%d tasks at the time the function answered; want 1", n)
	}
	var kinds []string
	for _, call := range h.ReceivedCallouts() {
		kinds = append(kinds, call.Kind)
		if call.EntityID != id || call.RequestID == "" || call.Pass() == "" {
			t.Errorf("callout %v; want the entity, a request id and a pass", call)
		}
	}
	if got := strings.Join(kinds, " "); got != "criterion processor function" {
		t.Errorf("callouts: %s; want one criterion, one processor, one function", got)
	}

	id = createOpen(t, h.callbackHarness, model, `{"name":"x","amount":1,"status":"other"}`)
	requireState(t, h.callbackHarness, id, "NONE") // the criterion said no
}

// TestEndpointCallout_NoRequestID: an answer that does not name the callout, or
// names another, is not taken for it. The operation fails and nothing is kept.
func TestEndpointCallout_NoRequestID(t *testing.T) {
	answers := map[string]struct{ body, detail string }{
		"none":    {`{"success":true}`, "requestId was missing"},
		"empty":   {`{"requestId":"","success":true}`, "requestId was missing"},
		"another": {`{"requestId":"11111111-1111-1111-1111-111111111111","success":true}`, "requestId was not the callout's"},
	}
	var asked atomic.Int32
	h := newEndpointHarness(t, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		var callout struct{ ProcessorName string }
		if err := json.NewDecoder(r.Body).Decode(&callout); err != nil {
			t.Errorf("the callout: %v", err)
		}
		writeJSON(w, answers[callout.ProcessorName].body)
	}))
	for name, want := range answers {
		t.Run(name, func(t *testing.T) {
			asked.Store(0)
			model := h.orderModel(t, endpointProc(name, map[string]any{"idempotent": true}))
			_, status, body := h.CreateEntity(t, model, 1, workflowSampleModel)
			pd := assertProblem(t, status, body, http.StatusBadRequest, "WORKFLOW_FAILED", false)
			if !strings.Contains(pd.Detail, want.detail) {
				t.Errorf("detail = %q; want it to say %q", pd.Detail, want.detail)
			}
			if n := asked.Load(); n != 1 {
				t.Errorf("the application was asked %d times; want 1", n)
			}
			h.requireCount(t, "orders", model, 0)
		})
	}
}

// TestEndpointCallout_AnswerBeforeCallbackEnds: the application answers while a
// joined callback of its own is still in the database. The transaction is
// decided only when that callback has ended, and its write is not in it: the
// callout was over. Nothing lands afterwards either.
func TestEndpointCallout_AnswerBeforeCallbackEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		answer cnodeReply
		status int
	}{
		"success": {answerOK(), http.StatusOK},
		"failure": {answerFail("no"), http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			answerNow := make(chan struct{})
			answerNext := closeOnce(answerNow)
			t.Cleanup(answerNext)
			var victim string
			writing := make(chan (<-chan callbackResult), 1)
			h := newEndpointHarness(t, nil, scriptedApp(func(ctx context.Context, call receivedCallout, rc *reqCtx) cnodeReply {
				writing <- goJoined(rc.h, http.MethodPut, "/api/entity/JSON/"+victim, victimUpdate, call.Pass())
				select {
				case <-answerNow:
				case <-ctx.Done():
				}
				return tc.answer
			}))
			victim = h.seedVictim(t, uniq("ep-victim"))
			model := h.orderModel(t, endpointProc("p", nil))
			unlock := holdRowLock(t, victim)
			defer unlock()

			done := h.createOrder(model)
			write := awaitSignal(t, "the callback", writing)
			awaitBlockedStatement(t, "entities", stmtCeilingLockerAppName)
			answerNext()

			// The sidecar breaks the callback off with the answer.
			res := awaitResult(t, "the callback", write)
			assertProblem(t, res.StatusCode, res.Body, http.StatusGone, "CALLOUT_SUPERSEDED", false)
			select {
			case res := <-done:
				t.Fatalf("the operation ended with %d while a callback of its transaction was in the database", res.status)
			case <-time.After(500 * time.Millisecond):
			}

			unlock()
			if res := awaitCreate(t, done, endpointSoon); res.status != tc.status {
				t.Fatalf("create: %d %s; want %d", res.status, res.body, tc.status)
			}
			if got := h.GetEntityData(t, victim)["status"]; got != "draft" {
				t.Errorf("victim.status = %v; the callout was over, so the write is discarded", got)
			}
			want := 0
			if tc.status == http.StatusOK {
				want = 1
			}
			h.requireCount(t, "orders", model, want)
		})
	}
}

// TestEndpointCallout_NestedCallout: a joined callback creates an entity whose
// own processor is called at the same endpoint, on a stream of its own. Both
// callouts write in the one transaction, and a failure of the outer one undoes
// what the inner one did.
func TestEndpointCallout_NestedCallout(t *testing.T) {
	h := newEndpointHarness(t, nil, nil)
	leaf := h.childModel(t)
	inner := h.orderModel(t, endpointProc("inner", nil))
	outerOK := h.orderModel(t, endpointProc("outer-ok", nil))
	outerFails := h.orderModel(t, endpointProc("outer-fails", nil))
	h.RegisterProc("inner", func(rc *reqCtx) (map[string]any, error) {
		_, err := createChild(rc, leaf)
		return nil, err
	})
	outer := func(answer error) callbackProc {
		return func(rc *reqCtx) (map[string]any, error) {
			if _, err := createChild(rc, inner); err != nil {
				return nil, err
			}
			return nil, answer
		}
	}
	h.RegisterProc("outer-ok", outer(nil))
	h.RegisterProc("outer-fails", outer(fmt.Errorf("the outer callout fails")))

	createOpen(t, h.callbackHarness, outerOK, workflowSampleModel)
	h.requireCount(t, "inner entities", inner, 1)
	h.requireCount(t, "leaves", leaf, 1)

	_, status, body := h.CreateEntity(t, outerFails, 1, workflowSampleModel)
	if pd := assertProblem(t, status, body, http.StatusBadRequest, "WORKFLOW_FAILED", false); !strings.Contains(pd.Detail, "the outer callout fails") {
		t.Errorf("detail = %q; want the outer callout's own failure", pd.Detail)
	}
	h.requireCount(t, "orders", outerFails, 0)
	h.requireCount(t, "inner entities", inner, 1)
	h.requireCount(t, "leaves", leaf, 1)
}

// createChild makes a joined callback that creates an entity of model and
// returns its id.
func createChild(rc *reqCtx, model string) (string, error) {
	res, err := rc.CreateEntity(model, 1, childPayload)
	if err != nil {
		return "", fmt.Errorf("the joined create: %w", err)
	}
	if res.StatusCode != http.StatusOK || res.EntityID == "" {
		return "", fmt.Errorf("the joined create answered %d %s", res.StatusCode, res.Body)
	}
	return res.EntityID, nil
}

// TestEndpointCallout_ClientGoesAway: the client gives its request up. The
// application's request is cancelled, and neither the entity nor what a
// callback wrote is kept.
func TestEndpointCallout_ClientGoesAway(t *testing.T) {
	var child string
	wrote, cancelled := make(chan string, 1), make(chan struct{})
	h := newEndpointHarness(t, nil, scriptedApp(func(ctx context.Context, call receivedCallout, rc *reqCtx) cnodeReply {
		if _, err := createChild(rc, child); err != nil {
			t.Error(err)
		}
		wrote <- call.Pass()
		<-ctx.Done()
		close(cancelled)
		return neverAnswer()
	}))
	child = h.childModel(t)
	model := h.orderModel(t, endpointProc("p", nil))

	ctx, cancel := context.WithCancel(e2eCtx(t))
	defer cancel()
	gone := make(chan error, 1)
	go func() {
		_, err := h.joinedRequest(ctx, http.MethodPost, "/api/entity/JSON/"+model+"/1", workflowSampleModel, "")
		gone <- err
	}()
	pass := awaitSignal(t, "the callback", wrote)
	cancel()
	if err := awaitSignal(t, "the end of the client's request", gone); err == nil {
		t.Fatal("the request finished; it was meant to be given up")
	}
	awaitSignal(t, "the end of the application's request", cancelled)
	h.awaitTransactionEnd(t, pass)
	h.requireCount(t, "orders", model, 0)
	h.requireCount(t, "children", child, 0)
	if n := len(h.ReceivedCallouts()); n != 1 {
		t.Errorf("%d callouts; want 1", n)
	}
}

// awaitTransactionEnd returns once the server no longer knows the transaction
// that pass belongs to.
func (h *callbackHarness) awaitTransactionEnd(t *testing.T, pass string) {
	t.Helper()
	awaitDBCondition(t, endpointSoon, "the end of the transaction", func() bool {
		res, err := h.ReplayGetHTTP(pass, "00000000-0000-0000-0000-000000000000")
		return err == nil && problemErrorCode(res.Body) == "TRANSACTION_NOT_FOUND"
	})
}

// TestEndpointCallout_ReadyTimeIsNotTheAnswerLimit: an endpoint that starts
// more slowly than the application may answer serves the callout. The sidecar
// begins to run when the callout is under way.
func TestEndpointCallout_ReadyTimeIsNotTheAnswerLimit(t *testing.T) {
	const answerLimit = 500 * time.Millisecond
	callouts := listenLoopback(t)
	h := newCalloutHarness(t, withEndpoints(t, nil, endpointAt("http://"+callouts.Addr().String())))
	h.RegisterProc("p", func(*reqCtx) (map[string]any, error) { return nil, nil })
	model := h.orderModel(t, endpointProc("p", map[string]any{
		"responseTimeoutMs": answerLimit.Milliseconds(), "retryPolicy": "NONE"}))

	start := time.Now()
	done := h.createOrder(model)
	// The connection waits at the port until the sidecar accepts it.
	select {
	case res := <-done:
		t.Fatalf("answered %d %s before the endpoint was ready", res.status, res.body)
	case <-time.After(2 * answerLimit):
	}
	application := scriptedApp(h.registeredScript)
	s := startSidecar(t, h, callouts, application, nil)
	application.attach(h, s.callbacksOf(t))
	if res := awaitCreate(t, done, endpointSoon); res.status != http.StatusOK {
		t.Fatalf("create: %d %s; want 200", res.status, res.body)
	}
	if took := time.Since(start); took < 2*answerLimit {
		t.Errorf("answered after %v; the endpoint was not ready before %v", took, 2*answerLimit)
	}
	if n := len(h.ReceivedCallouts()); n != 1 {
		t.Errorf("%d callouts; want 1", n)
	}
}

// TestEndpointCallout_SidecarStopsWithWorkOpen: a sidecar that is told to stop
// finishes the callout in progress, its callbacks included, and ends without an
// error. The next callout finds no endpoint.
func TestEndpointCallout_SidecarStopsWithWorkOpen(t *testing.T) {
	var child string
	working, goOn := make(chan struct{}, 1), make(chan struct{})
	release := closeOnce(goOn)
	t.Cleanup(release)
	h := newEndpointHarness(t, func(cfg *app.Config) { cfg.Callout.FixedNumRetries = 0 },
		scriptedApp(func(ctx context.Context, _ receivedCallout, rc *reqCtx) cnodeReply {
			working <- struct{}{}
			select {
			case <-goOn:
			case <-ctx.Done():
				return neverAnswer()
			}
			if _, err := createChild(rc, child); err != nil {
				return answerFail(err.Error())
			}
			return answerOK()
		}))
	child = h.childModel(t)
	model := h.orderModel(t, endpointProc("p", nil))
	done := h.createOrder(model)
	awaitSignal(t, "the callout", working)
	h.stop()
	// A stopping sidecar closes its callout port.
	awaitDBCondition(t, endpointSoon, "the callout port closed", func() bool {
		conn, err := net.Dial("tcp", strings.TrimPrefix(h.url, "http://"))
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	})
	release()
	if res := awaitCreate(t, done, endpointSoon); res.status != http.StatusOK {
		t.Fatalf("create: %d %s; want 200", res.status, res.body)
	}
	if err := h.awaitEnd(t); err != nil {
		t.Errorf("the sidecar ended with %v; want no error", err)
	}
	h.requireCount(t, "children", child, 1)

	_, status, body := h.CreateEntity(t, model, 1, workflowSampleModel)
	assertProblem(t, status, body, http.StatusServiceUnavailable, "COMPUTE_MEMBER_DISCONNECTED", true)
	h.requireCount(t, "orders", model, 1)
}
