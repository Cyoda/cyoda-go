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

// TestGRPC_CreateEntity_DateSpellingDuplicate: an entity holding the same
// instant as a stored one, in another spelling, is a duplicate on the gRPC
// door as on HTTP. Error.Code is the class; the domain code is in the message.
func TestGRPC_CreateEntity_DateSpellingDuplicate(t *testing.T) {
	svc, ctx := newTestEnv(t)
	const model = "date-spelling-duplicate"
	importSetKeysAndLockModel(t, svc, ctx, model, "1",
		map[string]any{"d": "2024-01-01T00:00:00Z"},
		[]spi.UniqueKey{{ID: "d-key", Fields: []string{"$.d"}}},
	)

	create := func(id, d string) rpcEnvelope {
		return manageEnvelope(t, svc, ctx, makeCE(EntityCreateRequest, map[string]any{
			"id": id, "dataFormat": "JSON", "payload": map[string]any{
				"model": map[string]any{"name": model, "version": 1},
				"data":  map[string]any{"d": d},
			},
		}))
	}
	if first := create("req-1", "2024-01-01T00:00:00Z"); !first.success {
		t.Fatalf("first create: expected success, got %+v", first)
	}
	dup := create("req-2", "2024-01-01T01:00:00+01:00")
	if dup.success {
		t.Fatal("expected success=false: the same instant in another spelling is a duplicate")
	}
	if dup.class != "CLIENT_ERROR" {
		t.Errorf("Error.Code = %q; want CLIENT_ERROR", dup.class)
	}
	if !strings.Contains(dup.message, "UNIQUE_VIOLATION") {
		t.Errorf("Error.Message does not carry UNIQUE_VIOLATION: %s", dup.message)
	}
}
