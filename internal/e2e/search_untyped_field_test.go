package e2e_test

// search_untyped_field_test.go — a condition on a field that declares no
// type, on a running PostgreSQL backend: no operand has a type on it, so the
// search answers 400 CONDITION_TYPE_MISMATCH.
//
// A bare {"kind":"LEAF"} node is a known path without a type. The sample
// import never produces one, so the model is saved through
// testApp.StoreFactory(); the search goes through the full HTTP stack.

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common/commontest"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// saveBareLeafModelE2E registers a model, under the shared e2e Postgres
// container/app, whose single field is a bare {"kind":"LEAF"} node: a known
// path with NO declared scalar type.
func saveBareLeafModelE2E(t *testing.T, ctx context.Context, ref spi.ModelRef, field string) {
	t.Helper()
	raw := []byte(fmt.Sprintf(`{"kind":"OBJECT","children":{%q:{"kind":"LEAF"}}}`, field))
	node, err := schema.Unmarshal(raw)
	if err != nil {
		t.Fatalf("schema.Unmarshal: %v", err)
	}
	marshalled, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	ms, err := testApp.StoreFactory().ModelStore(ctx)
	if err != nil {
		t.Fatalf("ModelStore: %v", err)
	}
	if err := ms.Save(ctx, &spi.ModelDescriptor{Ref: ref, Schema: marshalled}); err != nil {
		t.Fatalf("Save model: %v", err)
	}
}

func TestSearch_FieldWithoutDeclaredType_400(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}

	const model = "e2e-search-unevaluable-leaf-direct"
	ctx := intxTenantCtx()
	ref := spi.ModelRef{EntityName: model, ModelVersion: "1"}
	saveBareLeafModelE2E(t, ctx, ref, "score")

	cond := `{"type":"simple","jsonPath":"$.score","operatorType":"EQUALS","value":5}`
	path := fmt.Sprintf("/api/search/direct/%s/1", model)
	resp := doAuth(t, http.MethodPost, path, cond)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", resp.StatusCode, readBody(t, resp))
	}
	commontest.ExpectErrorCode(t, resp, "CONDITION_TYPE_MISMATCH")
}
