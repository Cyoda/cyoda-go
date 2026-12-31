package grpc

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
)

// callout_answer_shape_test.go pins how a LOCAL compute member's answer is
// read: an answer that cannot be read is Terminal (spec §3's "response payload
// unmarshal" row), and every piece of the member's own free text is bounded
// where it becomes this node's text.

// answerCriterion is the criterion literal the tests here dispatch.
const answerCriterion = `{"type":"function","function":{"name":"my-criteria","config":{"calculationNodesTags":"python","responseTimeoutMs":5000}}}`

// replyOnce answers the one request the member is sent with resp.
func replyOnce(t *testing.T, registry *MemberRegistry, memberID string, sentCh chan *cepb.CloudEvent, resp *ProcessingResponse) {
	t.Helper()
	go func() {
		ce := <-sentCh
		reqID, err := extractRequestID(ce)
		if err != nil {
			t.Errorf("extractRequestID: %v", err)
			return
		}
		registry.Get(memberID).CompleteRequest(reqID, resp)
	}()
}

// The wire's silence about `matches` must reach the callout as silence. If the
// decode reads an absent field as `false`, the callout can no longer tell a
// member that answered "no" from one that answered nothing, and the refusal
// below can never fire.
func TestHandleCriteriaResponse_AbsentMatchesStaysAbsent(t *testing.T) {
	no := false
	for name, tc := range map[string]struct {
		body string
		want *bool
	}{
		"absent":     {`{"requestId":"r-1","success":true}`, nil},
		"false":      {`{"requestId":"r-1","success":true,"matches":false}`, &no},
		"null":       {`{"requestId":"r-1","success":true,"matches":null}`, nil},
		"with-a-no":  {`{"requestId":"r-1","success":true,"matches":false,"reason":"too small"}`, &no},
		"no-verdict": {`{"requestId":"r-1","success":true,"reason":"too small"}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			registry := NewMemberRegistry()
			member := registry.Register("m-1", testTenantID, []string{"python"},
				func(*cepb.CloudEvent) error { return nil }, nil)
			ch, err := member.TrackRequest("r-1")
			if err != nil {
				t.Fatalf("TrackRequest: %v", err)
			}
			handleCriteriaResponse(member, json.RawMessage(tc.body))
			resp := <-ch
			switch {
			case tc.want == nil && resp.Matches != nil:
				t.Errorf("matches = %t; the wire said nothing and the verdict must stay absent", *resp.Matches)
			case tc.want != nil && resp.Matches == nil:
				t.Errorf("matches is absent; the wire said %t", *tc.want)
			case tc.want != nil && *resp.Matches != *tc.want:
				t.Errorf("matches = %t; want %t", *resp.Matches, *tc.want)
			}
		})
	}
}

// An answer's member names are exact. A misspelt "sucess":false is not the
// success flag, and read leniently the flag would be absent and default to
// true, turning a failure into a success; a case variant, a duplicate and an
// unknown member are refused the same way. Each makes the answer unreadable.
func TestHandleResponses_MemberNamesAreExact(t *testing.T) {
	// Each body is otherwise a valid answer of its kind, so the one wrong
	// member is what makes it unreadable.
	handlers := map[string]struct {
		handle func(*Member, json.RawMessage)
		rest   string
	}{
		"processor": {handleProcessorResponse, `"payload":{"type":"TREE","data":{}}`},
		"criteria":  {handleCriteriaResponse, `"matches":true`},
		"function":  {handleFunctionResponse, `"resultKind":"Boolean","result":true`},
	}
	for kind, h := range handlers {
		handle := h.handle
		for name, body := range map[string]string{
			"misspelt":     `{"requestId":"r-1","sucess":false,"error":{"code":"E","message":"failed"},` + h.rest + `}`,
			"case variant": `{"requestId":"r-1","Success":false,` + h.rest + `}`,
			"duplicate":    `{"requestId":"r-1","success":false,"success":true,` + h.rest + `}`,
			"control":      `{"requestId":"r-1","success":false,"error":{"code":"E","message":"failed"},` + h.rest + `}`,
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				registry := NewMemberRegistry()
				member := registry.Register("m-1", testTenantID, []string{"python"},
					func(*cepb.CloudEvent) error { return nil }, nil)
				ch, err := member.TrackRequest("r-1")
				if err != nil {
					t.Fatalf("TrackRequest: %v", err)
				}
				handle(member, json.RawMessage(body))
				resp := <-ch
				if name == "control" {
					if resp.Unreadable != "" || resp.Success {
						t.Errorf("a valid failure answer read as success=%t unreadable=%q", resp.Success, resp.Unreadable)
					}
					return
				}
				if resp.Unreadable != unreadableUndecodable {
					t.Errorf("answer read as success=%t unreadable=%q; want it unreadable as undecodable", resp.Success, resp.Unreadable)
				}
			})
		}
	}
}

// A criterion answer with no `matches` is not a verdict: reading it as "does
// not match" would invent an answer that decides a transition. It is an
// unreadable answer — Terminal, with the fixed client-safe message, and none of
// the member's own text.
func TestDispatchCriteria_MissingMatchesIsUnreadable(t *testing.T) {
	dispatcher, registry, memberID, sentCh := setupTestDispatcher(t)
	replyOnce(t, registry, memberID, sentCh, &ProcessingResponse{EventType: EntityCriteriaCalculationResponse, Success: true, Reason: "no verdict here"})

	matches, reason, err := dispatchCriteria(dispatcher, testContext(), testEntity(),
		json.RawMessage(answerCriterion), "transition", "wf1", "t1", "", "tx-1")
	if err == nil {
		t.Fatalf("a criterion answer with no matches was accepted as matches=%t reason=%q", matches, reason)
	}
	var failure *contract.CalloutFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error is not a *contract.CalloutFailure: %v", err)
	}
	if failure.Kind != contract.Terminal {
		t.Errorf("kind = %s; want %s: another compute member would answer no better", failure.Kind, contract.Terminal)
	}
	const want = "the compute member's response could not be read: matches was missing"
	if failure.Message != want {
		t.Errorf("message = %q; want %q", failure.Message, want)
	}
	if strings.Contains(failure.Message, "no verdict here") {
		t.Errorf("message = %q; the member's own text must not reach the client here", failure.Message)
	}
}

// One rule for every unreadable answer: a warning is surfaced only from an
// answer that could be read. A warning is the member's own text reaching the
// client, and an answer the platform could not read is not trusted in part —
// the client still hears that something was wrong, from the unreadable-answer
// message. This is the `mapResponse` path: the answer reports success and owes
// a verdict it did not give.
func TestDispatchCriteria_UnreadableAnswerSurfacesNoWarning(t *testing.T) {
	dispatcher, registry, memberID, sentCh := setupTestDispatcher(t)
	ctx := common.WithDiagnostics(testContext())
	replyOnce(t, registry, memberID, sentCh, &ProcessingResponse{
		EventType: EntityCriteriaCalculationResponse,
		Success:   true, Reason: "no verdict here", Warnings: []string{"the member warns"}})

	matches, _, err := dispatchCriteria(dispatcher, ctx, testEntity(),
		json.RawMessage(answerCriterion), "transition", "wf1", "t1", "", "tx-1")
	if err == nil {
		t.Fatalf("a criterion answer with no matches was accepted as matches=%t", matches)
	}
	if got := common.GetDiagnostics(ctx).GetWarnings(); len(got) != 0 {
		t.Errorf("warnings = %v; want none: nothing is read out of an answer that could not be read", got)
	}
}

// The other half of that rule, and the boundary the ordering must not cross: a
// member that reports a failure has been read perfectly well. Its warnings say
// what went wrong alongside its message, and they still reach the client.
func TestDispatchCriteria_ReportedFailureStillSurfacesItsWarnings(t *testing.T) {
	dispatcher, registry, memberID, sentCh := setupTestDispatcher(t)
	ctx := common.WithDiagnostics(testContext())
	replyOnce(t, registry, memberID, sentCh, &ProcessingResponse{
		EventType: EntityCriteriaCalculationResponse,
		Success:   false, Error: "the member says no", Warnings: []string{"the member warns"}})

	if _, _, err := dispatchCriteria(dispatcher, ctx, testEntity(),
		json.RawMessage(answerCriterion), "transition", "wf1", "t1", "", "tx-1"); err == nil {
		t.Fatal("a criterion answering success=false was accepted")
	}
	got := common.GetDiagnostics(ctx).GetWarnings()
	if len(got) != 1 || !strings.Contains(got[0], "the member warns") {
		t.Errorf("warnings = %v; want the one the member sent with its failure", got)
	}
}

// A criterion's reason is the member's own free text and reaches a 400 body
// and the audit trail, so it is bounded where the member speaks it — but the
// reason is not a diagnostic, it is the business explanation a criterion gives
// for refusing a transition, so it keeps its own wider allowance
// (MaxCriterionReasonRunes) instead of the general member-text bound a
// MemberFailed message and a warning get.
func TestDispatchCriteria_ReasonIsBounded(t *testing.T) {
	dispatcher, registry, memberID, sentCh := setupTestDispatcher(t)
	matchesFalse := false
	long := strings.Repeat("é", MaxCriterionReasonRunes+50)
	replyOnce(t, registry, memberID, sentCh, &ProcessingResponse{EventType: EntityCriteriaCalculationResponse, Success: true, Matches: &matchesFalse, Reason: long})

	_, reason, err := dispatchCriteria(dispatcher, testContext(), testEntity(),
		json.RawMessage(answerCriterion), "transition", "wf1", "t1", "", "tx-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := utf8.RuneCountInString(reason); n != MaxCriterionReasonRunes+1 {
		t.Errorf("reason is %d runes; want %d (%d kept plus the ellipsis)", n, MaxCriterionReasonRunes+1, MaxCriterionReasonRunes)
	}
	if !strings.HasSuffix(reason, "…") {
		t.Error("reason does not end in an ellipsis, so a reader cannot tell a shortened reason from a short one")
	}
}

// A function's resultKind is the member's own text too: the engine refuses one
// it does not know and names it in the refusal, so the member must not decide
// how long that text is.
func TestDispatchFunction_ResultKindIsBounded(t *testing.T) {
	dispatcher, registry, memberID, sentCh := setupTestDispatcher(t)
	long := strings.Repeat("ß", maxMemberMessageRunes+50)
	replyOnce(t, registry, memberID, sentCh, &ProcessingResponse{
		EventType: EntityFunctionCalculationResponse,
		Success:   true, ResultKind: long, Result: json.RawMessage(`{"fireAfterMs":1}`)})

	res, err := dispatchFunction(dispatcher, testContext(), testEntity(), spi.ScheduleFunction{
		Name:                 "my-schedule-fn",
		ResultKind:           "Schedule",
		CalculationNodesTags: "python",
		ResponseTimeoutMs:    5000,
	}, "wf1", "t1", "tx-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := utf8.RuneCountInString(res.Kind); n != maxMemberMessageRunes+1 {
		t.Errorf("resultKind is %d runes; want %d (%d kept plus the ellipsis)", n, maxMemberMessageRunes+1, maxMemberMessageRunes)
	}
}
