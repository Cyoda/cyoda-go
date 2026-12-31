package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
)

// --- scripted endpoints ---

// urlMarker is in every scripted endpoint's URL and in every scripted dial
// error; no text of a result may hold it.
const urlMarker = "secret-host"

// fakeEndpoint scripts one endpoint: open fails or blocks as a dial would, and
// deliver ends the try. A nil open is ready at once.
type fakeEndpoint struct {
	open    func(ctx context.Context) error
	deliver func(ctx context.Context, ce *cepb.CloudEvent, pass string) Delivery
}

type fakeDialer struct {
	mu        sync.Mutex
	scripts   map[*Endpoint]fakeEndpoint
	opened    []string // names, in order
	delivered int
	closed    int
}

func (f *fakeDialer) Open(ctx context.Context, ep *Endpoint) (EndpointStream, error) {
	s := func() fakeEndpoint {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.opened = append(f.opened, ep.Name)
		return f.scripts[ep]
	}()
	if s.open != nil {
		if err := s.open(ctx); err != nil {
			return nil, err
		}
	}
	return &fakeStream{dialer: f, script: s}, nil
}

func (f *fakeDialer) openedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.opened)
}

type fakeStream struct {
	dialer *fakeDialer
	script fakeEndpoint
}

func (s *fakeStream) Deliver(ctx context.Context, ce *cepb.CloudEvent, pass string) Delivery {
	func() {
		s.dialer.mu.Lock()
		defer s.dialer.mu.Unlock()
		s.dialer.delivered++
	}()
	return s.script.deliver(ctx, ce, pass)
}

func (s *fakeStream) Close() {
	s.dialer.mu.Lock()
	defer s.dialer.mu.Unlock()
	s.dialer.closed++
}

// endpointNamed is an endpoint of the test tenant with the tag "x".
func endpointNamed(name string) *Endpoint {
	return &Endpoint{Name: name, TenantID: testTenantID, Tags: []string{"x"}, URL: "https://" + urlMarker + ".example.com", Login: "none"}
}

// endpointDispatcher is a dispatcher over reg with the scripted endpoints eps.
func endpointDispatcher(t *testing.T, reg *MemberRegistry, eps []*Endpoint, scripts ...fakeEndpoint) (*ProcessorDispatcher, *fakeDialer) {
	t.Helper()
	dialer := &fakeDialer{scripts: map[*Endpoint]fakeEndpoint{}}
	for i, ep := range eps {
		dialer.scripts[ep] = scripts[i]
	}
	d := newTestDispatcher(t, reg)
	d.UseEndpoints(eps, dialer)
	return d, dialer
}

func answerEvent(t *testing.T, eventType, payload string) *cepb.CloudEvent {
	t.Helper()
	return &cepb.CloudEvent{Id: "a", Source: "cnode", SpecVersion: "1.0", Type: eventType, Data: &cepb.CloudEvent_TextData{TextData: payload}}
}

// ends is a delivery that ends as del.
func ends(del Delivery) fakeEndpoint {
	return fakeEndpoint{deliver: func(context.Context, *cepb.CloudEvent, string) Delivery { return del }}
}

// replies answers with an event of the given type and payload.
func replies(t *testing.T, eventType, payload string) fakeEndpoint {
	return ends(Delivery{Answer: answerEvent(t, eventType, payload)})
}

func repliesAs(t *testing.T, name string) fakeEndpoint {
	return replies(t, EntityProcessorCalculationResponse, `{"requestId":"req-fixed","payload":{"data":{"by":"`+name+`"}}}`)
}

// unreachable is an endpoint whose dial fails at once.
func unreachable() fakeEndpoint {
	return fakeEndpoint{open: func(context.Context) error { return errors.New("dial https://" + urlMarker + ".example.com: refused") }}
}

// neverReady is an endpoint whose dial waits until its context ends.
func neverReady() fakeEndpoint {
	return fakeEndpoint{open: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
}

// silent takes the work and never answers.
func silent() fakeEndpoint {
	return fakeEndpoint{deliver: func(ctx context.Context, _ *cepb.CloudEvent, _ string) Delivery {
		<-ctx.Done()
		return Delivery{}
	}}
}

func budget() *ReadyBudget { return NewReadyBudget(5 * time.Second) }

// --- failures ---

func TestRunOwner_FailureTable(t *testing.T) {
	yes := true
	status := func(code int) Delivery {
		return Delivery{AppFailed: true, Reason: cyodapb.AppFailed_STATUS, Status: code}
	}
	reason := func(r cyodapb.AppFailed_Reason) Delivery { return Delivery{AppFailed: true, Reason: r} }
	// A code of "" is a failure that carries no error of its own: the engine
	// answers it 400 WORKFLOW_FAILED.
	const disconnected, timeout = common.ErrCodeComputeMemberDisconnected, common.ErrCodeDispatchTimeout
	for name, tc := range map[string]struct {
		endpoint  fakeEndpoint
		kind      contract.CalloutFailureKind
		code      string
		handedOff bool
		retryable *bool // the member's own verdict
		message   string
		entity    int // bytes of the entity the callout carries; 0: none
	}{
		"callout over the limit":             {entity: calloutstream.MaxMessage, endpoint: repliesAs(t, "orders"), kind: contract.Terminal, message: `compute member "orders": the callout is larger than the limit of 16 MiB`},
		"no connection":                      {endpoint: unreachable(), kind: contract.NoHandOff, code: disconnected, message: "could not be reached"},
		"not ready within the budget":        {endpoint: neverReady(), kind: contract.NoHandOff, code: timeout, message: "not ready"},
		"not delivered":                      {endpoint: ends(Delivery{NotDelivered: true}), kind: contract.NoHandOff, code: disconnected},
		"not delivered, but a callback came": {endpoint: ends(Delivery{NotDelivered: true, SawCallback: true}), kind: contract.NoAnswer, code: disconnected, handedOff: true},
		"not delivered, as the answer limit ends": {endpoint: fakeEndpoint{deliver: func(ctx context.Context, _ *cepb.CloudEvent, _ string) Delivery {
			<-ctx.Done()
			return Delivery{NotDelivered: true}
		}}, kind: contract.NoHandOff, code: disconnected},
		"stream lost":                        {endpoint: ends(Delivery{Lost: true}), kind: contract.NoAnswer, code: disconnected, handedOff: true},
		"stream lost after a callback":       {endpoint: ends(Delivery{Lost: true, SawCallback: true}), kind: contract.NoAnswer, code: disconnected, handedOff: true},
		"no answer in time":                  {endpoint: silent(), kind: contract.NoAnswer, code: timeout, handedOff: true, message: "no response"},
		"application status 500":             {endpoint: ends(status(500)), kind: contract.NoAnswer, code: disconnected, handedOff: true, message: "status 500"},
		"application status 599":             {endpoint: ends(status(599)), kind: contract.NoAnswer, code: disconnected, handedOff: true},
		"application connection lost":        {endpoint: ends(reason(cyodapb.AppFailed_CONNECTION_LOST)), kind: contract.NoAnswer, code: disconnected, handedOff: true},
		"application status 499":             {endpoint: ends(status(499)), kind: contract.Terminal, handedOff: true, message: "status 499"},
		"application status 600":             {endpoint: ends(status(600)), kind: contract.Terminal, handedOff: true},
		"application redirect":               {endpoint: ends(status(302)), kind: contract.Terminal, handedOff: true, message: "status 302"},
		"application answer not JSON":        {endpoint: ends(reason(cyodapb.AppFailed_NOT_JSON)), kind: contract.Terminal, handedOff: true, message: "not JSON"},
		"application answer too large":       {endpoint: ends(reason(cyodapb.AppFailed_TOO_LARGE)), kind: contract.Terminal, handedOff: true, message: "too large"},
		"application failed, reason unknown": {endpoint: ends(reason(cyodapb.AppFailed_REASON_UNSPECIFIED)), kind: contract.Terminal, handedOff: true},
		"answer unreadable":                  {endpoint: replies(t, EntityProcessorCalculationResponse, `{"requestId":"req-fixed","success":null}`), kind: contract.Terminal, handedOff: true, message: "success was null"},
		"answer reports a failure": {endpoint: replies(t, EntityProcessorCalculationResponse, `{"requestId":"req-fixed","success":false,"error":{"code":"E","message":"card declined","retryable":true}}`),
			kind: contract.MemberFailed, handedOff: true, retryable: &yes, message: "card declined"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, tc.endpoint)
				call := processorCall("x", false, 50*time.Millisecond)
				if tc.entity > 0 {
					call = callWithEntity(tc.entity)
				}

				res := d.RunOwner(testContext(), call, 4, NewReadyBudget(100*time.Millisecond))

				f := res.Failure
				if f == nil || res.CtxErr != nil {
					t.Fatalf("res = %+v, want a failure", res)
				}
				if f.Kind != tc.kind || f.Code != tc.code {
					t.Errorf("kind/code = %v/%q, want %v/%q", f.Kind, f.Code, tc.kind, tc.code)
				}
				var appErr *common.AppError
				switch found := errors.As(res.Err(), &appErr); {
				case found != (tc.code != ""):
					t.Errorf("carries an AppError = %v, want %v", found, tc.code != "")
				case found && (appErr.Status != http.StatusServiceUnavailable || !appErr.Retryable || appErr.Code != tc.code):
					t.Errorf("AppError = %d %s retryable %v, want a retryable 503 %s", appErr.Status, appErr.Code, appErr.Retryable, tc.code)
				}
				if (f.Retryable == nil) != (tc.retryable == nil) || (f.Retryable != nil && *f.Retryable != *tc.retryable) {
					t.Errorf("the member's verdict = %v, want %v", f.Retryable, tc.retryable)
				}
				if res.HandedOff != tc.handedOff {
					t.Errorf("HandedOff = %v, want %v", res.HandedOff, tc.handedOff)
				}
				if !strings.Contains(f.Message, tc.message) {
					t.Errorf("message = %q, want it to say %q", f.Message, tc.message)
				}
				if res.TriesUsed != 1 || !res.TriedEndpoint || len(res.Attempts) != 1 || call.Number.(*countingNumberer).major != 1 {
					t.Fatalf("res = %+v, want one numbered try of an endpoint", res)
				}
				a := res.Attempts[0]
				if a.MemberID != "orders" || a.Kind != tc.kind || a.Cause != f.Message {
					t.Errorf("attempt = %+v", a)
				}
				for _, text := range []string{f.Message, a.Cause, res.Err().Error()} {
					if strings.Contains(text, urlMarker) {
						t.Errorf("%q names the URL", text)
					}
				}
				if want := len(dialer.opened); tc.endpoint.open == nil && dialer.closed != want {
					t.Errorf("%d streams closed, want %d", dialer.closed, want)
				}
			})
		})
	}
}

// callWithEntity is a repeat-safe callout that carries an entity of size bytes.
func callWithEntity(size int) Callout {
	entity, proc := testEntity(), testProcessor("x", 0)
	entity.Data = []byte(`"` + strings.Repeat("x", size-2) + `"`)
	proc.Config.AttachEntity = true
	return armed(NewProcessorCallout(testTenantID, entity, proc, "wf1", "t1", "tx-1"), true, time.Minute)
}

// A callout that no stream can carry is known before a compute node is started
// for it, the pass included, and would fail on every other.
func TestRunOwner_CalloutOverTheLimit(t *testing.T) {
	const limit = calloutstream.MaxMessage
	run := func(entity int) (LocalResult, *fakeDialer, int) {
		var sent int
		answers := repliesAs(t, "a").deliver
		measure := fakeEndpoint{deliver: func(ctx context.Context, ce *cepb.CloudEvent, pass string) Delivery {
			if pass == "" {
				t.Error("the callout has no pass")
			}
			sent = proto.Size(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Work{Work: ce}})
			return answers(ctx, ce, pass)
		}}
		d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("a"), endpointNamed("b")}, measure, measure)
		return d.RunOwner(testContext(), callWithEntity(entity), 4, budget()), dialer, sent
	}
	const probe = limit - 10_000
	_, _, sent := run(probe)
	largest := probe + limit - sent

	if res, _, sent := run(largest); !res.OK() || sent != limit {
		t.Fatalf("a callout of %d bytes, want %d: failure %v", sent, limit, res.Failure)
	}
	res, dialer, _ := run(largest + 1)
	if res.Failure == nil || res.Failure.Kind != contract.Terminal || res.HandedOff || res.TriesUsed != 1 {
		t.Errorf("res = %+v, want one Terminal try, not handed off", res)
	}
	if got := dialer.openedNames(); len(got) != 0 {
		t.Errorf("opened %v, want none", got)
	}
}

// Whether another candidate is tried follows from the kind, as for members.
func TestRunOwner_AnotherTryFollowsTheKind(t *testing.T) {
	for name, tc := range map[string]struct {
		first      Delivery
		repeatSafe bool
		wantTries  int
	}{
		"not delivered, not repeat-safe": {Delivery{NotDelivered: true}, false, 2},
		"lost, not repeat-safe":          {Delivery{Lost: true}, false, 1},
		"lost, repeat-safe":              {Delivery{Lost: true}, true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("a"), endpointNamed("b")}, ends(tc.first), repliesAs(t, "b"))
			res := d.RunOwner(testContext(), processorCall("x", tc.repeatSafe, time.Second), 4, budget())
			if res.TriesUsed != tc.wantTries || res.OK() != (tc.wantTries == 2) {
				t.Errorf("TriesUsed = %d OK = %v, want %d tries", res.TriesUsed, res.OK(), tc.wantTries)
			}
			if wantHandedOff := tc.first.Lost || tc.wantTries == 2; res.HandedOff != wantHandedOff {
				t.Errorf("HandedOff = %v, want %v", res.HandedOff, wantHandedOff)
			}
		})
	}
}

// An answer that does not name this callout, or is not of its kind, is not an
// answer to it: the try ends at once, and no other candidate is asked.
func TestRunOwner_AnswerWithWrongOrNoRequestID(t *testing.T) {
	ok := `{"requestId":"req-fixed"}`
	for name, tc := range map[string]struct {
		answer *cepb.CloudEvent
		reason string
	}{
		"missing":              {answerEvent(t, EntityProcessorCalculationResponse, `{"success":true}`), "requestId was missing"},
		"another callout's":    {answerEvent(t, EntityProcessorCalculationResponse, `{"requestId":"other"}`), "requestId was not the callout's"},
		"does not decode":      {answerEvent(t, EntityProcessorCalculationResponse, `not json`), "did not decode"},
		"another kind":         {answerEvent(t, EntityCriteriaCalculationResponse, ok), "another type"},
		"not a callout answer": {answerEvent(t, EventAckResponse, ok), "another type"},
		"event without data":   {&cepb.CloudEvent{Type: EntityProcessorCalculationResponse}, "did not decode"},
	} {
		t.Run(name, func(t *testing.T) {
			d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("a"), endpointNamed("b")},
				ends(Delivery{Answer: tc.answer}), repliesAs(t, "b"))

			res := d.RunOwner(testContext(), processorCall("x", true, time.Minute), 4, budget())

			if res.Failure == nil || res.Failure.Kind != contract.Terminal || res.Failure.Code != "" {
				t.Fatalf("res = %+v, want Terminal without a code of its own", res)
			}
			if !strings.Contains(res.Failure.Message, tc.reason) {
				t.Errorf("message = %q, want %q", res.Failure.Message, tc.reason)
			}
			if got := dialer.openedNames(); !slices.Equal(got, []string{"a"}) {
				t.Errorf("opened %v, want only a", got)
			}
		})
	}
}

// --- which candidates, and how often ---

func TestRunOwner_EndpointOncePerPass(t *testing.T) {
	d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, unreachable())
	ready := budget()
	for pass := 1; pass <= 2; pass++ {
		res := d.RunOwner(testContext(), processorCall("x", true, time.Second), 4, ready)
		if res.TriesUsed != 1 || len(dialer.openedNames()) != pass {
			t.Fatalf("pass %d: TriesUsed = %d, opened %v; want one try per pass", pass, res.TriesUsed, dialer.openedNames())
		}
	}
}

func TestRunOwner_RoundRobinWithMembers(t *testing.T) {
	reg := NewMemberRegistry()
	attach(t, reg, "m-1", testTenantID, "x", answersAs("m-1"))
	d, _ := endpointDispatcher(t, reg, []*Endpoint{endpointNamed("a"), endpointNamed("b")}, repliesAs(t, "a"), repliesAs(t, "b"))
	var got []string
	for range 6 {
		res := d.RunOwner(testContext(), processorCall("x", false, 5*time.Second), 1, budget())
		got = append(got, answeredBy(t, res))
		if !res.HandedOff || res.TriedEndpoint != (got[len(got)-1] != "m-1") {
			t.Errorf("%s: HandedOff = %v TriedEndpoint = %v", got[len(got)-1], res.HandedOff, res.TriedEndpoint)
		}
	}
	if want := []string{"m-1", "a", "b", "m-1", "a", "b"}; !slices.Equal(got, want) {
		t.Errorf("answered by %v, want %v", got, want)
	}
}

func TestRunOwner_OtherTenantNeverCandidate(t *testing.T) {
	other := endpointNamed("orders")
	other.TenantID = "tenant-other"
	for _, tags := range []string{"x", ""} {
		d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{other}, repliesAs(t, "orders"))
		res := d.RunOwner(testContext(), processorCall(tags, true, time.Second), 4, budget())
		if !errors.Is(res.Err(), contract.ErrNoMatchingMember) || res.TriesUsed != 0 || res.TriedEndpoint || len(dialer.openedNames()) != 0 {
			t.Errorf("tags %q: res = %+v opened %v; want no candidate", tags, res, dialer.openedNames())
		}
	}
}

func TestRunOwner_NoTagsMatchesEveryEndpointOfTheTenant(t *testing.T) {
	a, b := endpointNamed("a"), endpointNamed("b")
	b.Tags = []string{"y"}
	d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{a, b}, unreachable(), unreachable())
	d.RunOwner(testContext(), processorCall("", true, time.Second), 4, budget())
	if got := dialer.openedNames(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("no tags: opened %v, want both", got)
	}
	d.RunOwner(testContext(), processorCall("z, y", true, time.Second), 4, budget())
	if got := dialer.openedNames(); !slices.Equal(got, []string{"a", "b", "b"}) {
		t.Errorf("tags z, y: opened %v, want b once more", got)
	}
}

func TestHasEndpoint(t *testing.T) {
	d := newTestDispatcher(t, NewMemberRegistry())
	if d.HasEndpoint(testTenantID, "") {
		t.Error("a dispatcher without endpoints has one")
	}
	d.UseEndpoints([]*Endpoint{endpointNamed("a")}, &fakeDialer{})
	for _, tc := range []struct {
		tenant spi.TenantID
		tags   string
		want   bool
	}{{testTenantID, "x", true}, {testTenantID, "z,x", true}, {testTenantID, "", true}, {testTenantID, "z", false}, {"tenant-other", "x", false}, {"tenant-other", "", false}} {
		if got := d.HasEndpoint(tc.tenant, tc.tags); got != tc.want {
			t.Errorf("HasEndpoint(%s, %q) = %v, want %v", tc.tenant, tc.tags, got, tc.want)
		}
	}
}

// A peer runs RunLocal, and calls no endpoint of its own.
func TestRunLocal_NeverUsesEndpoints(t *testing.T) {
	d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, repliesAs(t, "orders"))
	res := d.RunLocal(testContext(), processorCall("x", true, time.Second), 4)
	if !errors.Is(res.Err(), contract.ErrNoMatchingMember) || res.TriesUsed != 0 || len(dialer.openedNames()) != 0 {
		t.Errorf("res = %+v opened %v; want no candidate", res, dialer.openedNames())
	}
}

// --- what an endpoint is sent, and what it may answer ---

func TestRunOwner_EndpointGetsTheEventAMemberGets(t *testing.T) {
	var sent *cepb.CloudEvent
	var pass string
	ep := repliesAs(t, "orders")
	answer := ep.deliver
	ep.deliver = func(ctx context.Context, ce *cepb.CloudEvent, p string) Delivery {
		sent, pass = ce, p
		return answer(ctx, ce, p)
	}
	d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, ep)
	if by := answeredBy(t, d.RunOwner(testContext(), processorCall("x", false, time.Second), 1, budget())); by != "orders" {
		t.Errorf("answered by %s", by)
	}
	if dialer.closed != 1 {
		t.Errorf("%d streams closed, want 1", dialer.closed)
	}

	reg := NewMemberRegistry()
	var toMember *cepb.CloudEvent
	m := reg.Register("m-1", testTenantID, []string{"x"}, func(ce *cepb.CloudEvent) error {
		toMember = ce
		reg.Get("m-1").CompleteRequest("req-fixed", &ProcessingResponse{EventType: EntityProcessorCalculationResponse, Success: true})
		return nil
	}, nil)
	t.Cleanup(func() { reg.Unregister(m) })
	if res := newTestDispatcher(t, reg).RunLocal(testContext(), processorCall("x", false, time.Second), 1); !res.OK() {
		t.Fatalf("member: res = %+v", res)
	}

	if sent.Type != toMember.Type || sent.GetTextData() != toMember.GetTextData() || len(sent.Attributes) != len(toMember.Attributes) {
		t.Errorf("endpoint got %v, a member gets %v", sent, toMember)
	}
	for k, v := range toMember.Attributes {
		if k != TxTokenAttr && sent.Attributes[k].String() != v.String() {
			t.Errorf("attribute %s = %v, a member gets %v", k, sent.Attributes[k], v)
		}
	}
	if pass == "" || TxTokenFromCloudEvent(sent) != pass {
		t.Error("the event does not carry the pass the stream serves")
	}
	if c := verifyPass(t, pass); c.Callout != "req-fixed" || c.TxRef != "tx-1" || c.NodeID != "node-test" || c.Major != 1 {
		t.Errorf("claims = %+v", c)
	}
}

func TestRunOwner_CriterionAndFunctionAnswers(t *testing.T) {
	criterion, failure := NewCriteriaCallout(testTenantID, testEntity(), json.RawMessage(`{"type":"function","function":{"name":"c","config":{"calculationNodesTags":"x"}}}`), "TRANSITION", "wf1", "t1", "", "tx-1")
	if failure != nil {
		t.Fatal(failure)
	}
	d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("a")},
		replies(t, EntityCriteriaCalculationResponse, `{"requestId":"req-fixed","matches":true,"reason":"r"}`))
	if res := d.RunOwner(testContext(), armed(criterion, true, time.Second), 1, budget()); !res.OK() || !res.Result.Matches || res.Result.Reason != "r" {
		t.Errorf("criterion: res = %+v", res)
	}
	fn := NewFunctionCallout(testTenantID, testEntity(), spi.ScheduleFunction{Name: "f", CalculationNodesTags: "x"}, "wf1", "t1", "tx-1")
	d, _ = endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("a")},
		replies(t, EntityFunctionCalculationResponse, `{"requestId":"req-fixed","resultKind":"Schedule","result":{"fireAfterMs":5}}`))
	if res := d.RunOwner(testContext(), armed(fn, true, time.Second), 1, budget()); !res.OK() || res.Result.Function.Kind != "Schedule" || string(res.Result.Function.Value) != `{"fireAfterMs":5}` {
		t.Errorf("function: res = %+v", res)
	}
}

// --- time ---

// Waiting for ready uses neither the pass's lifetime nor the answer limit. A
// pass's expiry is in whole seconds, so ready also waits for the next one.
func TestRunOwner_PassMintedAfterReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 60 * time.Millisecond
		var readyAt, answerBy time.Time
		var pass string
		ep := repliesAs(t, "orders")
		answer := ep.deliver
		ep.open = func(context.Context) error {
			opened := time.Now()
			for time.Since(opened) < 80*time.Millisecond || time.Now().Unix() == opened.Unix() {
				time.Sleep(5 * time.Millisecond)
			}
			readyAt = time.Now()
			return nil
		}
		ep.deliver = func(ctx context.Context, ce *cepb.CloudEvent, p string) Delivery {
			pass = p
			answerBy, _ = ctx.Deadline()
			return answer(ctx, ce, p)
		}
		d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, ep) // pass allowance 3s

		res := d.RunOwner(testContext(), processorCall("x", false, limit), 1, budget())
		after := time.Now()

		if !res.OK() {
			t.Fatalf("res = %+v", res)
		}
		if answerBy.Before(readyAt.Add(limit)) || answerBy.After(after.Add(limit)) {
			t.Errorf("the answer is due %v after ready, want %v", answerBy.Sub(readyAt), limit)
		}
		expiry, allowance := verifyPass(t, pass).ExpiresAt, limit+3*time.Second
		if expiry < readyAt.Add(allowance).Unix() || expiry > after.Add(allowance).Unix() {
			t.Errorf("the pass expires at %d, want %d: counted from the hand-off", expiry, readyAt.Add(allowance).Unix())
		}
	})
}

func TestRunOwner_ReadyBudgetIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewMemberRegistry()
		eps := []*Endpoint{endpointNamed("a"), endpointNamed("b")}
		d, dialer := endpointDispatcher(t, reg, eps, neverReady(), repliesAs(t, "b"))
		ready := NewReadyBudget(100 * time.Millisecond)

		res := d.RunOwner(testContext(), processorCall("x", true, time.Second), 4, ready)

		if res.Failure == nil || res.Failure.Kind != contract.NoHandOff || res.Failure.Code != common.ErrCodeDispatchTimeout || res.TriesUsed != 1 {
			t.Errorf("res = %+v, want one try, NoHandOff DISPATCH_TIMEOUT", res)
		}
		if got := dialer.openedNames(); !slices.Equal(got, []string{"a"}) || ready.Left() != 0 {
			t.Errorf("opened %v with %v left, want only a and nothing left", got, ready.Left())
		}

		// The next pass has the same, empty budget. It still has the members.
		attach(t, reg, "m-1", testTenantID, "x", answersAs("m-1"))
		res = d.RunOwner(testContext(), processorCall("x", true, time.Second), 4, ready)
		if by := answeredBy(t, res); by != "m-1" || res.TriedEndpoint || len(dialer.openedNames()) != 1 {
			t.Errorf("answered by %s, opened %v; want the member and no endpoint", by, dialer.openedNames())
		}
	})
}

// What one wait uses is missing from the next; the answer's time is not.
func TestRunOwner_ReadyBudgetCountsOnlyTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const whole, wait, answer = 10 * time.Second, time.Second, 3 * time.Second
		slowAnswer := fakeEndpoint{
			open: func(context.Context) error { time.Sleep(wait); return nil },
			deliver: func(context.Context, *cepb.CloudEvent, string) Delivery {
				time.Sleep(answer)
				return Delivery{NotDelivered: true}
			},
		}
		var due time.Duration
		second := repliesAs(t, "b")
		second.open = func(ctx context.Context) error {
			by, _ := ctx.Deadline()
			due = time.Until(by)
			return nil
		}
		d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("a"), endpointNamed("b")}, slowAnswer, second)
		ready := NewReadyBudget(whole)
		if res := d.RunOwner(testContext(), processorCall("x", false, 5*time.Second), 4, ready); !res.OK() {
			t.Fatalf("res = %+v", res)
		}
		if due != whole-wait || ready.Left() != whole-wait {
			t.Errorf("the second wait may last %v and %v is left, want %v for both", due, ready.Left(), whole-wait)
		}
	})
}

// Open's context has ended by the time the work is handed over, so a dialer
// that ties its stream to it fails on every try, not only on the long ones.
func TestRunOwner_OpenContextEndsWithOpen(t *testing.T) {
	var openCtx context.Context
	ep := repliesAs(t, "orders")
	answer := ep.deliver
	ep.open = func(ctx context.Context) error { openCtx = ctx; return nil }
	ep.deliver = func(ctx context.Context, ce *cepb.CloudEvent, pass string) Delivery {
		if openCtx.Err() == nil {
			t.Error("Open's context still runs during Deliver")
		}
		if ctx.Err() != nil {
			t.Errorf("Deliver's own context has ended: %v", ctx.Err())
		}
		return answer(ctx, ce, pass)
	}
	d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, ep)
	if res := d.RunOwner(testContext(), processorCall("x", false, time.Second), 1, budget()); !res.OK() {
		t.Errorf("res = %+v", res)
	}
}

// The event type is the cnode's own text, and so is what a log line holds of it.
func TestRunOwner_AnswerWithoutDataLogsABoundedType(t *testing.T) {
	records := captureSlog(t)
	d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")},
		ends(Delivery{Answer: &cepb.CloudEvent{Type: strings.Repeat("x", 1<<20)}}))
	d.RunOwner(testContext(), processorCall("x", true, time.Second), 1, budget())
	rec := findRecord(t, records, "a compute member's answer did not decode")
	if got := len(fmt.Sprint(rec.attrs["type"])); got == 0 || got > 4*maxMemberMessageRunes {
		t.Errorf("the line holds %d bytes of the type", got)
	}
}

// An endpoint's name is unique only within its tenant.
func TestRunOwner_ErrorLinesNameTheTenant(t *testing.T) {
	deadline := func() (context.Context, context.CancelFunc) {
		return context.WithDeadlineCause(testContext(), time.Now().Add(50*time.Millisecond), contract.ErrCalloutDeadline)
	}
	none := func() (context.Context, context.CancelFunc) { return testContext(), func() {} }
	for name, tc := range map[string]struct {
		endpoint fakeEndpoint
		ctx      func() (context.Context, context.CancelFunc)
		message  string
	}{
		"deadline before ready":  {neverReady(), deadline, "dispatch cut off by the callout deadline"},
		"deadline before answer": {silent(), deadline, "dispatch cut off by the callout deadline"},
		"no answer in time":      {silent(), none, "dispatch timeout"},
		"answer unreadable":      {replies(t, EntityProcessorCalculationResponse, `{"requestId":"req-fixed","success":null}`), none, "compute member response could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				records := captureSlog(t)
				d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, tc.endpoint)
				limit := 5 * time.Second
				if tc.message == "dispatch timeout" {
					limit = 50 * time.Millisecond
				}
				ctx, cancel := tc.ctx()
				defer cancel()
				d.RunOwner(ctx, processorCall("x", true, limit), 1, budget())
				if rec := findRecord(t, records, tc.message); fmt.Sprint(rec.attrs["tenantId"]) != string(testTenantID) {
					t.Errorf("tenantId = %v, want %s", rec.attrs["tenantId"], testTenantID)
				}
			})
		})
	}
}

// How a callout's own context ends an endpoint's try: the caller going away is
// its error, unchanged; the callout's deadline is a failure of the try.
func TestRunOwner_ContextEndsDuringATry(t *testing.T) {
	for name, tc := range map[string]struct {
		endpoint  fakeEndpoint
		handedOff bool
		kind      contract.CalloutFailureKind
	}{
		"while waiting for ready":   {neverReady(), false, contract.NoHandOff},
		"while waiting for answers": {silent(), true, contract.NoAnswer},
	} {
		t.Run(name+"/caller gone", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, tc.endpoint)
				ctx, cancel := context.WithCancel(testContext())
				defer cancel()
				time.AfterFunc(50*time.Millisecond, cancel)
				res := d.RunOwner(ctx, processorCall("x", true, 5*time.Second), 4, budget())
				if res.CtxErr != context.Canceled || res.Failure != nil || res.HandedOff != tc.handedOff || res.TriesUsed != 1 || len(res.Attempts) != 0 {
					t.Errorf("res = %+v, want context.Canceled, HandedOff %v, one try, no attempt", res, tc.handedOff)
				}
			})
		})
		t.Run(name+"/callout deadline", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _ := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, tc.endpoint)
				ctx, cancel := context.WithDeadlineCause(testContext(), time.Now().Add(50*time.Millisecond), contract.ErrCalloutDeadline)
				defer cancel()
				res := d.RunOwner(ctx, processorCall("x", true, 5*time.Second), 4, budget())
				if res.CtxErr != nil || res.Failure == nil || res.Failure.Kind != tc.kind || res.Failure.Code != common.ErrCodeDispatchTimeout || res.HandedOff != tc.handedOff {
					t.Fatalf("res = %+v, want %v DISPATCH_TIMEOUT", res, tc.kind)
				}
				if !strings.Contains(res.Failure.Message, "callout deadline") {
					t.Errorf("message = %q, should say what cut the try off", res.Failure.Message)
				}
			})
		})
	}
}

// ready can arrive as the caller goes away: nothing is handed over then.
func TestRunOwner_ReadyAfterTheCallerLeft_HandsNothingOver(t *testing.T) {
	ctx, cancel := context.WithCancel(testContext())
	defer cancel()
	ep := repliesAs(t, "orders")
	ep.open = func(context.Context) error { cancel(); return nil }
	d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, ep)
	res := d.RunOwner(ctx, processorCall("x", true, time.Second), 4, budget())
	if res.CtxErr != context.Canceled || res.HandedOff || dialer.delivered != 0 || dialer.closed != 1 {
		t.Errorf("res = %+v delivered %d closed %d; want context.Canceled, nothing handed over, the stream closed", res, dialer.delivered, dialer.closed)
	}
}

// A request that cannot be built is not worth waking an endpoint for.
func TestRunOwner_UnbuildableRequestOpensNothing(t *testing.T) {
	d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("orders")}, repliesAs(t, "orders"))
	call := processorCall("x", true, time.Second)
	call.Identity = CalloutIdentity{}
	res := d.RunOwner(testContext(), call, 4, budget())
	if res.Failure == nil || res.Failure.Kind != contract.Terminal || !errors.Is(res.Err(), contract.ErrAuthContextUnavailable) || res.HandedOff || len(dialer.openedNames()) != 0 {
		t.Errorf("res = %+v opened %v; want Terminal (auth context) and nothing opened", res, dialer.openedNames())
	}
}

// A closed dialer means that this pnode is stopping: nobody else is given the
// work, whatever the callout allows, and the endpoint is not blamed.
func TestRunOwner_DialerClosed(t *testing.T) {
	notOpened := fakeEndpoint{open: func(context.Context) error { return fmt.Errorf("not opened: %w", ErrDialerClosed) }}
	for name, tc := range map[string]struct {
		endpoint  fakeEndpoint
		handedOff bool
	}{
		"before the stream was open":        {notOpened, false},
		"before the work":                   {ends(Delivery{NotDelivered: true, Closed: true}), false},
		"after the work":                    {ends(Delivery{Lost: true, Closed: true}), true},
		"not delivered, but it called back": {ends(Delivery{NotDelivered: true, SawCallback: true, Closed: true}), true},
	} {
		t.Run(name, func(t *testing.T) {
			records := captureSlog(t)
			d, dialer := endpointDispatcher(t, NewMemberRegistry(), []*Endpoint{endpointNamed("a"), endpointNamed("b")}, tc.endpoint, tc.endpoint)
			res := d.RunOwner(testContext(), processorCall("x", true, 5*time.Second), 4, budget())
			if res.Failure == nil || res.Failure.Kind.MayTryAnother(true) || res.TriesUsed != 1 || len(dialer.openedNames()) != 1 || res.HandedOff != tc.handedOff {
				t.Fatalf("res = %+v, want one try, HandedOff %v and a failure that forbids another", res, tc.handedOff)
			}
			var appErr *common.AppError
			if !errors.As(res.Err(), &appErr) || appErr.Status != http.StatusServiceUnavailable || !appErr.Retryable {
				t.Errorf("err = %v, want a retryable 503", res.Err())
			}
			for _, r := range *records {
				if r.level >= slog.LevelError {
					t.Errorf("logged as a failure: %+v", r)
				}
			}
		})
	}
}
