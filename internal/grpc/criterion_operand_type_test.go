package grpc

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	events "github.com/cyoda/cyoda-go/api/grpc/events"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/entity"
	"github.com/cyoda/cyoda-go/internal/domain/workflow"
)

// Workflow import does not check a criterion against the model's field types,
// so an operand without a type on its field is refused where the criterion is
// evaluated. On the gRPC door that is an envelope naming WORKFLOW_FAILED and
// the mismatch, and the entity is left as it was.

// grpcMismatchedCriterion compares the number field amount with text.
const grpcMismatchedCriterion = `{"type":"simple","jsonPath":"$.amount","operatorType":"GREATER_THAN","value":"5"}`

// grpcCriterionWorkflow has an initial transition and a manual one, "approve",
// each with an optional criterion. An empty criterion is none.
func grpcCriterionWorkflow(initial, manual string) string {
	criterion := func(c string) string {
		if c == "" {
			return ""
		}
		return `, "criterion": ` + c
	}
	return fmt.Sprintf(`{
		"importMode": "REPLACE",
		"workflows": [{
			"version": "1.1", "name": "grpc-operand-type-wf", "initialState": "NONE", "active": true,
			"states": {
				"NONE": {"transitions": [{"name": "init", "next": "CREATED", "manual": false%s}]},
				"CREATED": {"transitions": [{"name": "approve", "next": "APPROVED", "manual": true%s}]},
				"APPROVED": {}
			}
		}]
	}`, criterion(initial), criterion(manual))
}

func importCriterionWorkflow(t *testing.T, wf *workflow.Handler, ctx context.Context, model, body string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/model/"+model+"/1/workflow/import",
		bytes.NewReader([]byte(body))).WithContext(ctx)
	rec := httptest.NewRecorder()
	wf.ImportEntityModelWorkflow(rec, req, model, 1)
	if rec.Code != http.StatusOK {
		t.Fatalf("workflow import: %d %s", rec.Code, rec.Body.String())
	}
}

// assertCriterionMismatchEnvelope asserts a CLIENT_ERROR envelope whose
// message is the WORKFLOW_FAILED refusal naming the field, the operator and
// the mismatch.
func assertCriterionMismatchEnvelope(t *testing.T, success bool, code, message string) {
	t.Helper()
	if success {
		t.Fatal("success=true, want the criterion refused")
	}
	if code != "CLIENT_ERROR" {
		t.Errorf("envelope code %s, want CLIENT_ERROR", code)
	}
	if !strings.HasPrefix(message, common.ErrCodeWorkflowFailed+":") {
		t.Errorf("message %q, want the %s refusal", message, common.ErrCodeWorkflowFailed)
	}
	for _, want := range []string{"$.amount", "GREATER_THAN", "operand type mismatch"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not name %q", message, want)
		}
	}
}

func TestRPC_EntityCreate_CriterionOperandTypeMismatch_WorkflowFailed(t *testing.T) {
	const model = "grpc-crit-operand-create"
	svc, wf, ctx := newTestEnvWithWorkflow(t)
	importAndLockModel(t, svc, ctx, model, "1", map[string]any{"name": "A", "amount": 10})
	importCriterionWorkflow(t, wf, ctx, model, grpcCriterionWorkflow(grpcMismatchedCriterion, ""))

	resp, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
		"id": "create-mismatch", "dataFormat": "JSON",
		"payload": map[string]any{
			"model": map[string]any{"name": model, "version": 1},
			"data":  map[string]any{"name": "A", "amount": 10},
		},
	}))
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	var typed events.EntityTransactionResponseJson
	validateResponse(t, resp, &typed)
	if typed.Error == nil {
		t.Fatalf("success=%v with no error, want the criterion refused", typed.Success)
	}
	assertCriterionMismatchEnvelope(t, typed.Success, typed.Error.Code, typed.Error.Message)

	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(makeCE(EntityGetAllRequest, map[string]any{
		"id": "list", "model": map[string]any{"name": model, "version": 1},
	}), stream); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(stream.sent) != 0 {
		t.Errorf("%d entities stored after the refused create, want 0", len(stream.sent))
	}
}

func TestRPC_EntityTransition_CriterionOperandTypeMismatch_WorkflowFailed(t *testing.T) {
	const model = "grpc-crit-operand-transition"
	svc, wf, ctx := newTestEnvWithWorkflow(t)
	importAndLockModel(t, svc, ctx, model, "1", map[string]any{"name": "A", "amount": 10})
	importCriterionWorkflow(t, wf, ctx, model, grpcCriterionWorkflow("", ""))

	createResp, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
		"id": "create", "dataFormat": "JSON",
		"payload": map[string]any{
			"model": map[string]any{"name": model, "version": 1},
			"data":  map[string]any{"name": "A", "amount": 10},
		},
	}))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	entityID := parseResponsePayload(t, createResp)["transactionInfo"].(map[string]any)["entityIds"].([]any)[0].(string)

	importCriterionWorkflow(t, wf, ctx, model, grpcCriterionWorkflow("", grpcMismatchedCriterion))

	resp, err := svc.EntityManage(ctx, makeCE(EntityTransitionRequest, map[string]any{
		"id": "approve", "entityId": entityID, "transition": "approve",
	}))
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	var typed events.EntityTransitionResponseJson
	validateResponse(t, resp, &typed)
	if typed.Error == nil {
		t.Fatalf("success=%v with no error, want the criterion refused", typed.Success)
	}
	assertCriterionMismatchEnvelope(t, typed.Success, typed.Error.Code, typed.Error.Message)

	got, err := svc.entityHandler.GetEntity(ctx, entity.GetOneEntityInput{EntityID: entityID})
	if err != nil {
		t.Fatalf("re-fetch: %v", err)
	}
	if state, _ := got.Meta["state"].(string); state != "CREATED" {
		t.Errorf("state %q after the refused transition, want CREATED", state)
	}
}
