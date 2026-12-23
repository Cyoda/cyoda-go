package grpc

import (
	"context"
	"strings"
	"testing"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	"github.com/cyoda/cyoda-go/internal/domain/entity"
)

// On a create the run starts from no version, so a criterion sees
// transitionForLatestSave absent: IS_NULL matches it and NOT_EQUAL "X" does
// not. The gRPC creates, single and collection, run the same workflow as the
// HTTP ones.
func TestRPC_EntityCreate_CriterionSeesNoTransition(t *testing.T) {
	data := map[string]any{"name": "A", "amount": 10}
	doors := []struct {
		name   string
		create func(t *testing.T, svc *CloudEventsServiceImpl, ctx context.Context, model string) string
	}{
		{"create", func(t *testing.T, svc *CloudEventsServiceImpl, ctx context.Context, model string) string {
			resp, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
				"id": "create", "dataFormat": "JSON",
				"payload": map[string]any{"model": map[string]any{"name": model, "version": 1}, "data": data},
			}))
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			return createdEntityID(t, resp)
		}},
		{"collection create", func(t *testing.T, svc *CloudEventsServiceImpl, ctx context.Context, model string) string {
			stream := &mockManageStream{ctx: ctx}
			if err := svc.EntityManageCollection(makeCE(EntityCreateCollectionRequest, map[string]any{
				"id": "create", "dataFormat": "JSON",
				"payloads": []any{map[string]any{"model": map[string]any{"name": model, "version": 1}, "data": data}},
			}), stream); err != nil {
				t.Fatalf("collection create: %v", err)
			}
			if len(stream.sent) != 1 {
				t.Fatalf("the stream sent %d frames, want 1", len(stream.sent))
			}
			return createdEntityID(t, stream.sent[0])
		}},
	}
	for _, door := range doors {
		for _, tc := range []struct{ op, value, want string }{
			{"IS_NULL", `null`, "CREATED"},
			{"NOT_EQUAL", `"X"`, "NONE"},
		} {
			t.Run(door.name+"/"+tc.op, func(t *testing.T) {
				model := "grpc-crit-empty-" + strings.ReplaceAll(door.name, " ", "-") + "-" + strings.ToLower(tc.op)
				svc, wf, ctx := newTestEnvWithWorkflow(t)
				importAndLockModel(t, svc, ctx, model, "1", data)
				criterion := `{"type":"lifecycle","field":"transitionForLatestSave","operatorType":"` + tc.op + `","value":` + tc.value + `}`
				importCriterionWorkflow(t, wf, ctx, model, grpcCriterionWorkflow(criterion, ""))

				entityID := door.create(t, svc, ctx, model)
				got, err := svc.entityHandler.GetEntity(ctx, entity.GetOneEntityInput{EntityID: entityID})
				if err != nil {
					t.Fatalf("get: %v", err)
				}
				if state, _ := got.Meta["state"].(string); state != tc.want {
					t.Errorf("state %q after the %s, want %s", state, door.name, tc.want)
				}
			})
		}
	}
}

// createdEntityID reads the one entity id of a create's response.
func createdEntityID(t *testing.T, resp *cepb.CloudEvent) string {
	t.Helper()
	info, ok := parseResponsePayload(t, resp)["transactionInfo"].(map[string]any)
	if !ok {
		t.Fatalf("no transactionInfo in the response")
	}
	ids, ok := info["entityIds"].([]any)
	if !ok || len(ids) != 1 {
		t.Fatalf("entityIds %v, want one id", info["entityIds"])
	}
	return ids[0].(string)
}
