package entity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// A conditional delete has two selection loops — the single transaction
// (batchSize 0) and the batched one — and each must answer a refusal of the
// store's Iterate as search does, never as a 500.

// refusingEntityStore refuses every Iterate with err, as a backend refuses a
// filter it cannot evaluate.
type refusingEntityStore struct {
	spi.EntityStore
	err error
}

func (s *refusingEntityStore) Iterate(context.Context, spi.ModelRef, spi.Filter, spi.IterateOptions) (spi.Iterator, error) {
	return nil, s.err
}

func TestDeleteEntitiesConditional_StoreRefusesFilter_MapsTo400(t *testing.T) {
	for _, tc := range []struct {
		sentinel error
		wantCode string
	}{
		{spi.ErrOperandTypeMismatch, common.ErrCodeConditionTypeMismatch},
		{spi.ErrUnevaluableLeaf, common.ErrCodeInvalidCondition},
	} {
		for _, batchSize := range []int{0, 2} {
			t.Run(fmt.Sprintf("%v/batchSize=%d", tc.sentinel, batchSize), func(t *testing.T) {
				realFactory, ctx, ref := newDeleteStreamFixture(t)
				realStore, err := realFactory.EntityStore(ctx)
				if err != nil {
					t.Fatalf("EntityStore: %v", err)
				}
				factory := &closeErrFactory{StoreFactory: realFactory, store: &refusingEntityStore{
					EntityStore: realStore, err: fmt.Errorf("plugin detail: %w", tc.sentinel),
				}}
				h := buildDeleteStreamHandler(t, factory, mustTxMgr(t, realFactory))

				cond := []byte(`{"type":"simple","jsonPath":"$.kind","operatorType":"EQUALS","value":"drop"}`)
				_, err = h.DeleteEntitiesConditional(ctx, ref.EntityName, 1, cond, nil, false, batchSize)
				requireDeleteRefusal(t, err, tc.wantCode)
				if !errors.Is(err, tc.sentinel) {
					t.Errorf("errors.Is(err, %v) = false, err = %v", tc.sentinel, err)
				}
			})
		}
	}
}

// TestDeleteEntitiesConditional_FieldWithoutDeclaredType_Refused: no operand
// has a type on a field that declares none (a bare {"kind":"LEAF"} node).
func TestDeleteEntitiesConditional_FieldWithoutDeclaredType_Refused(t *testing.T) {
	for _, batchSize := range []int{0, 2} {
		t.Run(fmt.Sprintf("batchSize=%d", batchSize), func(t *testing.T) {
			factory, ctx, _ := newDeleteStreamFixture(t)
			ref := spi.ModelRef{EntityName: "BareLeafModel", ModelVersion: "1"}
			node, err := schema.Unmarshal([]byte(`{"kind":"OBJECT","children":{"score":{"kind":"LEAF"}}}`))
			if err != nil {
				t.Fatalf("schema.Unmarshal: %v", err)
			}
			raw, err := schema.Marshal(node)
			if err != nil {
				t.Fatalf("schema.Marshal: %v", err)
			}
			ms, err := factory.ModelStore(ctx)
			if err != nil {
				t.Fatalf("ModelStore: %v", err)
			}
			if err := ms.Save(ctx, &spi.ModelDescriptor{Ref: ref, State: spi.ModelLocked, Schema: raw}); err != nil {
				t.Fatalf("Save model: %v", err)
			}
			h := buildDeleteStreamHandler(t, factory, mustTxMgr(t, factory))

			cond := []byte(`{"type":"simple","jsonPath":"$.score","operatorType":"EQUALS","value":5}`)
			_, err = h.DeleteEntitiesConditional(ctx, ref.EntityName, 1, cond, nil, false, batchSize)
			requireDeleteRefusal(t, err, common.ErrCodeConditionTypeMismatch)
		})
	}
}

func requireDeleteRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("got err %v (%T), want *common.AppError", err, err)
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != code {
		t.Fatalf("got %d %s, want 400 %s", appErr.Status, appErr.Code, code)
	}
}
