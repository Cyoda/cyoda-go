package grpc

import (
	"strings"
	"testing"

	"github.com/cyoda/cyoda-go/internal/domain/entity"
)

// On a create the run starts from no version, so a criterion sees
// transitionForLatestSave absent: IS_NULL matches it and NOT_EQUAL "X" does
// not. The gRPC create runs the same workflow as the HTTP one.
func TestRPC_EntityCreate_CriterionSeesNoTransition(t *testing.T) {
	for _, tc := range []struct{ op, value, want string }{
		{"IS_NULL", `null`, "CREATED"},
		{"NOT_EQUAL", `"X"`, "NONE"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			model := "grpc-crit-empty-" + strings.ToLower(tc.op)
			svc, wf, ctx := newTestEnvWithWorkflow(t)
			importAndLockModel(t, svc, ctx, model, "1", map[string]any{"name": "A", "amount": 10})
			criterion := `{"type":"lifecycle","field":"transitionForLatestSave","operatorType":"` + tc.op + `","value":` + tc.value + `}`
			importCriterionWorkflow(t, wf, ctx, model, grpcCriterionWorkflow(criterion, ""))

			resp, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
				"id": "create", "dataFormat": "JSON",
				"payload": map[string]any{
					"model": map[string]any{"name": model, "version": 1},
					"data":  map[string]any{"name": "A", "amount": 10},
				},
			}))
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			entityID := parseResponsePayload(t, resp)["transactionInfo"].(map[string]any)["entityIds"].([]any)[0].(string)
			got, err := svc.entityHandler.GetEntity(ctx, entity.GetOneEntityInput{EntityID: entityID})
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if state, _ := got.Meta["state"].(string); state != tc.want {
				t.Errorf("state %q after the create, want %s", state, tc.want)
			}
		})
	}
}
