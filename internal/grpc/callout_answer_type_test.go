package grpc

import (
	"encoding/json"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
)

// An answer whose event type belongs to another kind of callout says nothing
// about the callout it names. Read as an answer it would be a success without
// data, and the operation would commit on it.
func TestDispatch_AnswerOfAnotherKindIsUnreadable(t *testing.T) {
	const wantMessage = wantUnreadableMessage + ": the answer was of another type"
	criterion, failure := NewCriteriaCallout(testTenantID, testEntity(), json.RawMessage(answerCriterion), "TRANSITION", "wf1", "t1", "", "tx-1")
	if failure != nil {
		t.Fatal(failure)
	}
	calls := map[string]Callout{
		"processor": NewProcessorCallout(testTenantID, testEntity(), testProcessor("python", 0), "wf1", "t1", "tx-1"),
		"criteria":  criterion,
		"function":  NewFunctionCallout(testTenantID, testEntity(), spi.ScheduleFunction{Name: "f", CalculationNodesTags: "python"}, "wf1", "t1", "tx-1"),
	}
	answers := map[string]struct {
		decode func(*Member, json.RawMessage)
		rest   string
	}{
		"processor": {handleProcessorResponse, `"payload":{"type":"JSON","data":{"by":"m"}}`},
		"criteria":  {handleCriteriaResponse, `"matches":true,"reason":"member text"`},
		"function":  {handleFunctionResponse, `"resultKind":"Schedule","result":{"fireAfterMs":1}`},
	}
	outcomes := map[string]string{
		"success": `"success":true`,
		"failure": `"success":false,"error":{"code":"E","message":"member text","retryable":true}`,
	}
	for callKind, call := range calls {
		for answerKind, answer := range answers {
			if answerKind == callKind {
				continue
			}
			for outcome, verdict := range outcomes {
				t.Run(callKind+" answered as "+answerKind+"/"+outcome, func(t *testing.T) {
					d, registry, memberID, sentCh := setupTestDispatcher(t)
					replyOnWire(t, registry, memberID, sentCh, answer.decode,
						`{"requestId":%q,"warnings":["member text"],`+verdict+`,`+answer.rest+`}`)
					ctx := common.WithDiagnostics(testContext())

					res := d.RunLocal(ctx, armed(call, true, 5*time.Second), 4)

					if res.Failure == nil || res.Failure.Kind != contract.Terminal {
						t.Fatalf("res = %+v, want a Terminal failure", res)
					}
					f := res.Failure
					if f.Message != wantMessage || f.Code != "" || f.Err != nil || f.MemberText != "" || f.Retryable != nil {
						t.Errorf("failure = %+v, want only the message %q", f, wantMessage)
					}
					if r := res.Result; r.Entity != nil || r.Matches || r.Reason != "" || r.Function.Kind != "" || r.Function.Value != nil {
						t.Errorf("result = %+v, want nothing of the answer", r)
					}
					if got := common.GetDiagnostics(ctx).GetWarnings(); len(got) != 0 {
						t.Errorf("warnings = %v, want none", got)
					}
					if res.TriesUsed != 1 || !res.HandedOff {
						t.Errorf("TriesUsed = %d HandedOff = %v, want one try, handed off", res.TriesUsed, res.HandedOff)
					}
				})
			}
		}
	}
}

// An answer that names no pending request ends none, whatever its type.
func TestDispatch_AnswerOfAnotherKindNamingNoPendingRequestIsIgnored(t *testing.T) {
	registry := NewMemberRegistry()
	member := registry.Register("m-1", testTenantID, []string{"python"}, func(*cepb.CloudEvent) error { return nil }, nil)
	t.Cleanup(func() { registry.Unregister(member) })
	if _, err := member.TrackRequest("r-1"); err != nil {
		t.Fatal(err)
	}
	handleCriteriaResponse(member, json.RawMessage(`{"requestId":"other","matches":true}`))
	handleCriteriaResponse(member, json.RawMessage(`{"matches":true}`))
	if got := member.PendingCount(); got != 1 {
		t.Errorf("%d requests pending, want r-1 still waiting", got)
	}
}
