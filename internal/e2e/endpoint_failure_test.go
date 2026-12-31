package e2e_test

import (
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	"github.com/cyoda/cyoda-go/internal/sidecar"
)

// endpoint_failure_test.go covers what a client gets when a try on an endpoint
// fails, whether another try is made, and that nothing of the operation stays.

// internalText is in what the applications and compute nodes of these tests send
// beside a refusal. No client may see it.
const internalText = "text-of-the-application"

// TestEndpointFailure_Table: each way in which the only try of a callout can
// fail. Where the work reached somebody, a callback wrote in the transaction
// first, and that write goes too.
func TestEndpointFailure_Table(t *testing.T) {
	const (
		disconnected = "COMPUTE_MEMBER_DISCONNECTED"
		timedOut     = "DISPATCH_TIMEOUT"
		failed       = "WORKFLOW_FAILED"
		retryable    = true
		final        = false
	)

	// What the application of "sidecar" does, by the name of the processor.
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	type httpAnswer = func(w http.ResponseWriter, r *http.Request, requestID string)
	answerWith := func(status int, contentType, body string) httpAnswer {
		return func(w http.ResponseWriter, _ *http.Request, requestID string) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, strings.ReplaceAll(body, "$ID", requestID))
		}
	}
	const asJSON = "application/json"
	answers := map[string]httpAnswer{
		"status 500": answerWith(http.StatusInternalServerError, asJSON, `{"requestId":"$ID","success":true,"text":"`+internalText+`"}`),
		"status 404": answerWith(http.StatusNotFound, asJSON, `{"requestId":"$ID","success":true,"text":"`+internalText+`"}`),
		"redirect": func(w http.ResponseWriter, r *http.Request, _ string) {
			http.Redirect(w, r, other.URL+"/"+internalText, http.StatusTemporaryRedirect)
		},
		"connection lost":     func(http.ResponseWriter, *http.Request, string) { panic(http.ErrAbortHandler) },
		"not said to be JSON": answerWith(http.StatusOK, "text/html", `{"requestId":"$ID","success":true}`),
		"not JSON":            answerWith(http.StatusOK, asJSON, internalText),
		"too large": answerWith(http.StatusOK, asJSON, `{"requestId":"$ID","success":true,"text":"`+
			strings.Repeat("x", calloutstream.MaxMessage)+`"}`),
		"silent":                func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() },
		"unreadable":            answerWith(http.StatusOK, asJSON, `{"requestId":"$ID","success":null}`),
		"no request id":         answerWith(http.StatusOK, asJSON, `{"success":true}`),
		"another request id":    answerWith(http.StatusOK, asJSON, `{"requestId":"`+internalText+`","success":true}`),
		"no success":            answerWith(http.StatusOK, asJSON, `{"requestId":"$ID","success":false,"error":{"message":"declined on purpose"}}`),
		"no success, retryable": answerWith(http.StatusOK, asJSON, `{"requestId":"$ID","success":false,"error":{"message":"declined on purpose","retryable":true}}`),
	}
	// What the compute node "cnode" does.
	var child, bearer string
	write := func(s *cnodeStream) {
		if err := s.createChild(bearer, child); err != nil {
			t.Error(err)
		}
	}
	streams := map[string]func(*cnodeStream) error{
		"not delivered": func(s *cnodeStream) error { return s.notDelivered() },
		"not delivered after a callback": func(s *cnodeStream) error {
			write(s)
			return s.notDelivered()
		},
		"stream lost": func(s *cnodeStream) error {
			write(s)
			return errors.New(internalText)
		},
		"frame out of order": func(s *cnodeStream) error {
			return s.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Ready{Ready: &cyodapb.Ready{}}})
		},
		"answer of another kind": func(s *cnodeStream) error {
			r := answerMatches(true)
			r.asKind = calloutCriterion
			return s.reply(r)
		},
		"answer without data": func(s *cnodeStream) error {
			return s.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Answer{Answer: &cepb.CloudEvent{Id: internalText, Type: internalgrpc.EntityProcessorCalculationResponse}}})
		},
	}

	// One stack with an endpoint of its own tag for each kind of peer.
	served, otherAudience := listenLoopback(t), listenLoopback(t)
	byHand, never := listenLoopback(t), listenLoopback(t)
	closed, untrusted := listenLoopback(t), listenLoopback(t)
	at := func(name, url string) listedEndpoint { return listedEndpoint{name, harnessTenant, name, url, "none"} }
	list := []listedEndpoint{
		at("sidecar", "http://"+served.Addr().String()),
		at("cnode", "http://"+byHand.Addr().String()),
		at("closed", "http://"+closed.Addr().String()),
		// Longer than a label of a name may be, so no name server is asked.
		at("unresolved", "http://"+strings.Repeat("a", 64)+".invalid"),
		at("untrusted", "https://"+untrusted.Addr().String()),
		at("token-refused", "http://"+otherAudience.Addr().String()),
		at("ends-at-once", "http://"+never.Addr().String()),
	}
	h := newCalloutHarness(t, withEndpoints(t, nil, list...))
	application := scriptedApp(nil)
	s := startSidecar(t, h, served, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := application.request(r)
		if err != nil {
			t.Errorf("the callout: %v", err)
			return
		}
		application.record(req)
		if _, err := createChild(req.rc, child); err != nil {
			t.Error(err)
		}
		answers[req.name](w, r, req.replyID)
	}), nil)
	application.attach(h, s.callbacksOf(t))
	startSidecar(t, h, otherAudience, http.NotFoundHandler(), func(cfg *sidecar.Config) { cfg.Audience = "http://another.example" })
	serveHandWritten(t, h, byHand, func(s *cnodeStream) error {
		if err := s.take(); err != nil {
			return err
		}
		return streams[s.req.name](s)
	})
	serveHandWritten(t, h, never, func(*cnodeStream) error { return errors.New(internalText) })
	// It would do the work: only its certificate, which nobody vouches for, is
	// wrong.
	serveHandWritten(t, h, untrusted, func(s *cnodeStream) error {
		if err := s.take(); err != nil {
			return err
		}
		return s.reply(answerOK())
	}, grpc.Creds(credentials.NewServerTLSFromCert(selfSigned(t))))
	child, bearer = h.childModel(t), h.computeBearer(t)

	// A stack of its own keeps the ready budget of the others long.
	mute := listenLoopback(t) // takes connections and says nothing
	list = append(list, at("mute", "http://"+mute.Addr().String()))
	impatient := newCalloutHarness(t, withEndpoints(t, func(cfg *app.Config) {
		cfg.Callout.ReadyTimeout = 300 * time.Millisecond
	}, list...))
	_ = closed.Close() // last, or the system could give the port to another listener

	forbidden := []string{"http://", "https://", "127.0.0.1", ".invalid", "another.example", "eyJ", internalText, "Callout/", "dial", "lookup", "x509"}
	for _, l := range list {
		u, err := url.Parse(l.url)
		if err != nil {
			t.Fatal(err)
		}
		forbidden = append(forbidden, u.Host)
	}

	for _, tc := range []struct {
		endpoint, name string
		status         int
		code           string
		retryable      bool
		detail         string
		received       int // how often somebody got the work
		payload        string
	}{
		// Nobody had the work.
		{"closed", "no connection", 503, disconnected, retryable, "could not be reached", 0, ""},
		{"unresolved", "no address", 503, disconnected, retryable, "could not be reached", 0, ""},
		{"untrusted", "TLS refused", 503, disconnected, retryable, "could not be reached", 0, ""},
		{"token-refused", "callout token refused", 503, disconnected, retryable, "could not be reached", 0, ""},
		{"ends-at-once", "stream lost before the work", 503, disconnected, retryable, "could not be reached", 0, ""},
		{"mute", "not ready", 503, timedOut, retryable, "member not ready", 0, ""},
		{"sidecar", "work too large", 400, failed, final, "larger than the limit of 16 MiB", 0,
			// Within the limit of a request, and past the limit once escaped.
			`{"name":"` + strings.Repeat("<", 3<<20) + `","amount":1,"status":"new"}`},
		{"cnode", "not delivered", 503, disconnected, retryable, "application could not be reached", 1, ""},
		// It may have been worked on.
		{"cnode", "not delivered after a callback", 503, disconnected, retryable, "application could not be reached", 1, ""},
		{"cnode", "stream lost", 503, disconnected, retryable, "disconnected", 1, ""},
		{"cnode", "frame out of order", 503, disconnected, retryable, "disconnected", 1, ""},
		{"sidecar", "silent", 503, timedOut, retryable, "no response", 1, ""},
		{"sidecar", "status 500", 503, disconnected, retryable, "HTTP status 500", 1, ""},
		{"sidecar", "connection lost", 503, disconnected, retryable, "closed the connection", 1, ""},
		// No other compute node would do better.
		{"sidecar", "status 404", 400, failed, final, "HTTP status 404", 1, ""},
		{"sidecar", "redirect", 400, failed, final, "HTTP status 307", 1, ""},
		{"sidecar", "not said to be JSON", 400, failed, final, "gave an answer that was not JSON", 1, ""},
		{"sidecar", "not JSON", 400, failed, final, "gave an answer that was not JSON", 1, ""},
		// The sidecar's check. The server has its own, for a compute node that sends
		// too much: TestDeliver_AnswerOverTheLimit in internal/callout/endpoint.
		{"sidecar", "too large", 400, failed, final, "gave an answer that was too large", 1, ""},
		{"sidecar", "unreadable", 400, failed, final, "success was null", 1, ""},
		{"sidecar", "no request id", 400, failed, final, "requestId was missing", 1, ""},
		{"sidecar", "another request id", 400, failed, final, "requestId was not the callout's", 1, ""},
		{"cnode", "answer of another kind", 400, failed, final, "the answer was of another type", 1, ""},
		{"cnode", "answer without data", 400, failed, final, "the answer did not decode", 1, ""},
		// The application's own verdict.
		{"sidecar", "no success", 400, failed, final, "declined on purpose", 1, ""},
		{"sidecar", "no success, retryable", 400, failed, retryable, "declined on purpose", 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := h
			if tc.endpoint == "mute" {
				h = impatient
			}
			config := map[string]any{"calculationNodesTags": tc.endpoint, "retryPolicy": "NONE", "attachEntity": true}
			if tc.name == "silent" {
				config["responseTimeoutMs"] = 5000 // room for the callback before
			}
			payload := tc.payload
			if payload == "" {
				payload = workflowSampleModel
			}
			before := len(h.ReceivedCallouts())
			model := h.orderModel(t, procSpec{tc.name, "SYNC", config})
			_, status, body := h.CreateEntity(t, model, 1, payload)
			pd := assertProblem(t, status, body, tc.status, tc.code, tc.retryable)
			// The detail can hold the processor's name, which must not satisfy this.
			if tc.detail == "" || strings.Contains(tc.name, tc.detail) || !strings.Contains(pd.Detail, tc.detail) {
				t.Errorf("detail = %q; want it to say %q", pd.Detail, tc.detail)
			}
			assertNoLeak(t, "the answer", body, forbidden)
			if n := len(h.ReceivedCallouts()) - before; n != tc.received {
				t.Errorf("%d callouts received; want %d", n, tc.received)
			}
			h.requireCount(t, "orders", model, 0)
			h.requireCount(t, "children", child, 0)
		})
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("%d requests to where the application redirected; want none", n)
	}
}

// selfSigned is a certificate for 127.0.0.1 that no authority has signed.
func selfSigned(t *testing.T) *tls.Certificate {
	t.Helper()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	return &srv.TLS.Certificates[0]
}

// TestEndpointFailure_AnswerOfAnotherKindFromDialInMember: a member that dialled
// in and answers a processor callout as if it were a criterion ends the
// operation, as an endpoint does.
func TestEndpointFailure_AnswerOfAnotherKindFromDialInMember(t *testing.T) {
	h := newCalloutHarness(t, nil)
	reply := answerMatches(true)
	reply.asKind = calloutCriterion
	cn := h.AttachCnode(t, cnodeSpec{name: "confused", tags: []string{endpointTag}, script: scriptAlways(reply)})
	model := h.orderModel(t, endpointProc("p", map[string]any{"idempotent": true}))
	_, status, body := h.CreateEntity(t, model, 1, workflowSampleModel)
	pd := assertProblem(t, status, body, http.StatusBadRequest, "WORKFLOW_FAILED", false)
	if !strings.Contains(pd.Detail, "the answer was of another type") {
		t.Errorf("detail = %q; want it to say that the answer was of another type", pd.Detail)
	}
	if n := len(cn.Received()); n != 1 {
		t.Errorf("%d callouts; want 1: another member would do no better", n)
	}
	h.requireCount(t, "orders", model, 0)
}

// TestEndpointFailure_RetriedOnlyBeforeHandOff: with tries to spare, a processor
// that is not repeat-safe is tried again when the application never got the
// work, and never when it may have.
func TestEndpointFailure_RetriedOnlyBeforeHandOff(t *testing.T) {
	var child, bearer string
	write := func(s *cnodeStream) {
		if err := s.createChild(bearer, child); err != nil {
			t.Error(err)
		}
	}
	first := map[string]func(*cnodeStream) error{
		"not-delivered": func(s *cnodeStream) error { return s.notDelivered() },
		"not-delivered-after-a-callback": func(s *cnodeStream) error {
			write(s)
			return s.notDelivered()
		},
		"lost-after-the-work": func(s *cnodeStream) error {
			write(s)
			return errors.New(internalText)
		},
	}
	var before atomic.Int32
	h, node := newHandWrittenHarness(t, calloutTuning(2, 0), func(s *cnodeStream) error {
		if err := s.take(); err != nil {
			return err
		}
		if s.number == int(before.Load())+1 {
			return first[s.req.name](s)
		}
		return s.reply(answerOK())
	})
	child, bearer = h.childModel(t), h.computeBearer(t)
	for name, wantTries := range map[string]int32{
		"not-delivered":                  2,
		"not-delivered-after-a-callback": 1,
		"lost-after-the-work":            1,
	} {
		t.Run(name, func(t *testing.T) {
			before.Store(node.opened.Load())
			model := h.orderModel(t, endpointProc(name, nil))
			_, status, body := h.CreateEntity(t, model, 1, workflowSampleModel)
			stored := 1
			if wantTries == 1 {
				assertProblem(t, status, body, http.StatusServiceUnavailable, "COMPUTE_MEMBER_DISCONNECTED", true)
				stored = 0
			} else if status != http.StatusOK {
				t.Errorf("create: %d %s; want 200 from the second try", status, body)
			}
			if n := node.opened.Load() - before.Load(); n != wantTries {
				t.Errorf("%d tries; want %d", n, wantTries)
			}
			h.requireCount(t, "orders", model, stored)
			h.requireCount(t, "children", child, 0)
		})
	}
}

// TestEndpointFailure_RepeatSafeWritesOnce: the first try of a repeat-safe
// callout writes through a callback and loses its compute node. The second try
// writes only what it does not find in the transaction, and finds the first
// one's write. The pass of the first is refused by then. One set of writes is
// left.
func TestEndpointFailure_RepeatSafeWritesOnce(t *testing.T) {
	var child, bearer string
	passes := make(chan string, 1)
	var found atomic.Int32
	h, node := newHandWrittenHarness(t, calloutTuning(2, 0), func(s *cnodeStream) error {
		if err := s.take(); err != nil {
			return err
		}
		if s.number == 1 {
			passes <- s.req.rc.token
			if err := s.createChild(bearer, child); err != nil {
				t.Error(err)
			}
			return errors.New("gone")
		}
		if res, err := s.h.ReplayCreateHTTP(<-passes, child, 1, childPayload); err != nil || res.StatusCode != http.StatusGone {
			t.Errorf("a callback with the first try's pass: %d %s, %v; want 410", res.StatusCode, res.Body, err)
		}
		rc := *s.req.rc
		rc.h = s.overREST(bearer)
		res, err := rc.h.callback(http.MethodGet, "/api/entity/"+child+"/1", "", rc.token)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Errorf("the second try's read: %d %s, %v", res.StatusCode, res.Body, err)
		}
		n := strings.Count(res.Body, `"child"`)
		found.Store(int32(n))
		if n == 0 {
			if _, err := createChild(&rc, child); err != nil {
				t.Error(err)
			}
		}
		return s.reply(answerOK())
	})
	child, bearer = h.childModel(t), h.computeBearer(t)
	model := h.orderModel(t, endpointProc("p", map[string]any{"idempotent": true}))
	createOpen(t, h, model, workflowSampleModel)
	if n := node.opened.Load(); n != 2 {
		t.Errorf("%d tries; want 2", n)
	}
	if n := found.Load(); n != 1 {
		t.Errorf("the second try found %d children; want the first try's", n)
	}
	h.requireCount(t, "children", child, 1)
	h.requireCount(t, "orders", model, 1)
}

// newFlakyEndpoint is newEndpointHarness with the callout port behind a
// flakyListener, on the stack that build makes.
func newFlakyEndpoint(t *testing.T, build func(configure func(*app.Config)) *callbackHarness, configure func(*app.Config)) (*callbackHarness, *flakyListener) {
	t.Helper()
	lis := &flakyListener{Listener: listenLoopback(t)}
	h := build(withEndpoints(t, configure, endpointAt("http://"+lis.Addr().String())))
	h.RegisterProc("p", func(*reqCtx) (map[string]any, error) { return nil, nil })
	application := scriptedApp(h.registeredScript)
	application.attach(h, startSidecar(t, h, lis, application, nil).callbacksOf(t))
	return h, lis
}

// TestEndpointFailure_EndpointRecovers: an endpoint that comes back between two
// tries serves the callout. One that stays away for all of them fails it, with
// a list of the tries that names the endpoint and not its address, and serves
// the next.
func TestEndpointFailure_EndpointRecovers(t *testing.T) {
	const tries = 3
	h, lis := newFlakyEndpoint(t, func(configure func(*app.Config)) *callbackHarness {
		return newCalloutHarness(t, configure)
	}, calloutTuning(tries-1, 0))
	model := h.orderModel(t, endpointProc("p", nil))

	lis.failures.Store(tries)
	_, status, body := h.CreateEntity(t, model, 1, workflowSampleModel)
	pd := assertProblem(t, status, body, http.StatusServiceUnavailable, "CALLOUT_FAILED", true)
	if !strings.Contains(pd.Detail, "got 3 failures: [member<"+endpointName+">: ") {
		t.Errorf("detail = %q; want the tries, with the endpoint's name", pd.Detail)
	}
	assertNoLeak(t, "the answer", body, []string{lis.Addr().String(), "http://", "127.0.0.1"})
	if n := lis.accepted.Load(); n != tries {
		t.Errorf("%d attempts to connect; want one for each try, %d", n, tries)
	}
	h.requireCount(t, "orders", model, 0)

	lis.failures.Store(tries - 1)
	createOpen(t, h, model, workflowSampleModel)
	h.requireCount(t, "orders", model, 1)
	if n := len(h.ReceivedCallouts()); n != 1 {
		t.Errorf("the application got %d callouts; want 1", n)
	}
}

// TestEndpointFailure_ReadyBudgetIsForAllTries: when the time an endpoint may
// take to be ready is used up, there is no further try, although tries are left.
func TestEndpointFailure_ReadyBudgetIsForAllTries(t *testing.T) {
	mute := &flakyListener{Listener: listenLoopback(t)}
	held := make(chan struct{})
	go func() { // takes connections and says nothing
		defer close(held)
		var open []io.Closer
		for {
			conn, err := mute.Accept()
			if err != nil {
				for _, c := range open {
					_ = c.Close()
				}
				return
			}
			open = append(open, conn)
		}
	}()
	t.Cleanup(func() { _ = mute.Close(); <-held })
	h := newCalloutHarness(t, withEndpoints(t, func(cfg *app.Config) {
		calloutTuning(3, 0)(cfg)
		cfg.Callout.ReadyTimeout = 5 * time.Second // the one attempt has to connect within it
	}, endpointAt("http://"+mute.Addr().String())))
	model := h.orderModel(t, endpointProc("p", map[string]any{"idempotent": true}))
	_, status, body := h.CreateEntity(t, model, 1, workflowSampleModel)
	assertProblem(t, status, body, http.StatusServiceUnavailable, "DISPATCH_TIMEOUT", true)
	if n := mute.accepted.Load(); n != 1 {
		t.Errorf("%d attempts to connect; want 1", n)
	}
	h.requireCount(t, "orders", model, 0)
}

// TestEndpointFailure_WorkTooLargeIsNotOffered: work that is too large is refused
// before any endpoint is asked, with tries and another endpoint to spare.
func TestEndpointFailure_WorkTooLargeIsNotOffered(t *testing.T) {
	one, two := &flakyListener{Listener: listenLoopback(t)}, &flakyListener{Listener: listenLoopback(t)}
	h := newCalloutHarness(t, withEndpoints(t, calloutTuning(3, 0),
		listedEndpoint{"one", harnessTenant, endpointTag, "http://" + one.Addr().String(), "none"},
		listedEndpoint{"two", harnessTenant, endpointTag, "http://" + two.Addr().String(), "none"}))
	for _, lis := range []*flakyListener{one, two} {
		serveHandWritten(t, h, lis, func(s *cnodeStream) error { return errors.Join(s.take(), s.reply(answerOK())) })
	}
	model := h.orderModel(t, endpointProc("p", map[string]any{"idempotent": true, "attachEntity": true}))
	_, status, body := h.CreateEntity(t, model, 1, `{"name":"`+strings.Repeat("<", 3<<20)+`","amount":1,"status":"new"}`)
	assertProblem(t, status, body, http.StatusBadRequest, "WORKFLOW_FAILED", false)
	if a, b := one.accepted.Load(), two.accepted.Load(); a+b != 0 {
		t.Errorf("%d and %d connections; want none", a, b)
	}
	h.requireCount(t, "orders", model, 0)
	createOpen(t, h, model, workflowSampleModel) // the endpoints do serve
}

// TestEndpointFailure_ScheduledRunThatNeverRan: a scheduled run whose processor
// is not repeat-safe finds the endpoint down. The work was handed to nobody, so
// the run is not taken for one that may have happened: it stays runnable, and
// fires once the endpoint is back.
func TestEndpointFailure_ScheduledRunThatNeverRan(t *testing.T) {
	var s *schedDB
	h, lis := newFlakyEndpoint(t, func(configure func(*app.Config)) (h *callbackHarness) {
		h, s = newSchedulerHarness(t, configure)
		return h
	}, nil)
	lis.down.Store(true)
	model := uniq("ep-sched")
	h.SetupModelWithWorkflow(t, model, fireOpenToDone("wf-"+model, 100, 0, sProc("p", "SYNC", endpointTag, false)))
	id := createOpen(t, h, model, workflowSampleModel)

	r := firstAttempt(t, s, id, "Fire")
	if r.Status != "WAITING" || r.FailureReason != "" || r.Marked {
		t.Fatalf("after the first attempt: %+v; want WAITING and no mark", r)
	}
	if !strings.HasPrefix(r.LastError, "COMPUTE_MEMBER_DISCONNECTED: ") {
		t.Errorf("lastError = %q; want COMPUTE_MEMBER_DISCONNECTED", r.LastError)
	}
	assertNoLeak(t, "lastError", r.LastError, []string{lis.Addr().String(), "http://"})
	requireState(t, h, id, "Open")

	lis.down.Store(false)
	awaitCallbackEntityState(t, h, id, "Done", scheduledFireTimeout)
	if n := len(h.ReceivedCallouts()); n != 1 {
		t.Errorf("the application got %d callouts; want 1", n)
	}
}

// TestEndpointFailure_ApplicationGone: the application behind the sidecar has
// closed its port. The sidecar reports that it did not deliver the callout, and
// ends with an error so that the platform replaces the instance.
func TestEndpointFailure_ApplicationGone(t *testing.T) {
	h := newEndpointHarness(t, calloutTuning(0, 0), nil)
	h.RegisterProc("p", func(*reqCtx) (map[string]any, error) { return nil, nil })
	model := h.orderModel(t, endpointProc("p", nil))
	createOpen(t, h.callbackHarness, model, workflowSampleModel)
	h.application.Close()
	_, status, body := h.CreateEntity(t, model, 1, workflowSampleModel)
	pd := assertProblem(t, status, body, http.StatusServiceUnavailable, "COMPUTE_MEMBER_DISCONNECTED", true)
	if !strings.Contains(pd.Detail, "application could not be reached") {
		t.Errorf("detail = %q; want it to say that the application could not be reached", pd.Detail)
	}
	if err := h.awaitEnd(t); err == nil {
		t.Error("the sidecar ended without an error")
	}
	h.requireCount(t, "orders", model, 1)
}

// TestEndpointFailure_ServerStops: a server that stops breaks off the callout,
// however many tries are left. The client is told to retry, and nothing of the
// operation is stored. Two guards give this answer, the broken stream and, on a
// further try, the closed dialer: the test shows that one of them holds.
func TestEndpointFailure_ServerStops(t *testing.T) {
	var child, bearer string
	working := make(chan struct{}, 1)
	h, node := newHandWrittenHarness(t, calloutTuning(3, 0), func(s *cnodeStream) error {
		if err := s.take(); err != nil {
			return err
		}
		if err := s.createChild(bearer, child); err != nil {
			t.Error(err)
		}
		working <- struct{}{}
		<-s.ctx().Done()
		return s.ctx().Err()
	})
	// Not a client's: it could not be deleted once the server has stopped.
	child, bearer = h.childModel(t), h.token(t)
	model := h.orderModel(t, endpointProc("p", map[string]any{"idempotent": true}))
	done := h.createOrder(model)
	awaitSignal(t, "the callout", working)
	if err := h.app.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	res := awaitCreate(t, done, endpointSoon)
	assertProblem(t, res.status, res.body, http.StatusServiceUnavailable, "COMPUTE_MEMBER_DISCONNECTED", true)
	if n := node.opened.Load(); n != 1 {
		t.Errorf("%d tries; want 1", n)
	}
	after := newCalloutHarness(t, nil) // another server on the same database
	after.requireCount(t, "orders", model, 0)
	after.requireCount(t, "children", child, 0)
}
