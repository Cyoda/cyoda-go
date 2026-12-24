package grpc

import (
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestGRPC_CreateEntity_KeyFieldGainsDateType: a create whose data would add a
// date or time type to a unique-key field is refused on the gRPC door as on
// HTTP, with INVALID_UNIQUE_KEY_DEFINITION.
func TestGRPC_CreateEntity_KeyFieldGainsDateType(t *testing.T) {
	svc, ctx := newTestEnv(t)
	const model = "key-field-gains-date-type"
	importSetKeysAndLockModel(t, svc, ctx, model, "1",
		map[string]any{"d": "2024-01-01"},
		[]spi.UniqueKey{{ID: "d-key", Fields: []string{"$.d"}}},
	)
	if err := svc.modelHandler.SetChangeLevel(ctx, model, "1", "TYPE"); err != nil {
		t.Fatalf("SetChangeLevel(TYPE): %v", err)
	}

	env := manageEnvelope(t, svc, ctx, makeCE(EntityCreateRequest, map[string]any{
		"id": "test", "dataFormat": "JSON", "payload": map[string]any{
			"model": map[string]any{"name": model, "version": 1},
			"data":  map[string]any{"d": "2024-01-01T00:00:00Z"},
		},
	}))
	if env.success {
		t.Fatal("expected success=false: the write adds a date type to a key field")
	}
	if env.class != "CLIENT_ERROR" {
		t.Errorf("Error.Code = %q; want CLIENT_ERROR", env.class)
	}
	for _, want := range []string{"INVALID_UNIQUE_KEY_DEFINITION", "$.d", "ZONED_DATE_TIME"} {
		if !strings.Contains(env.message, want) {
			t.Errorf("Error.Message does not name %s: %s", want, env.message)
		}
	}
}
