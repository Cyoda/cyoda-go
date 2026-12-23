package entity_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/entity"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// TestQueryGroupedStats_BareLeafField_UnevaluableLeaf_MapsTo400: the streaming
// tally hands the store a translated filter, and a store that refuses it (here
// for an operand on a field with no declared type) answers as it does on
// search. fakeIterable prepares the filter with spi.Prepare, so the refusal is
// the kernel's own. In production the request boundary refuses the leaf first.
func TestQueryGroupedStats_BareLeafField_UnevaluableLeaf_MapsTo400(t *testing.T) {
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	iter := &fakeIterable{entities: []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"score":5}`)},
	}}
	fields := map[string]schema.FieldDescriptor{"$.score": {}}
	cond, err := json.Marshal(map[string]any{
		"type":         "simple",
		"jsonPath":     "$.score",
		"operatorType": "EQUALS",
		"value":        5,
	})
	if err != nil {
		t.Fatalf("marshal condition: %v", err)
	}
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, cond),
	}

	_, gsErr := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, fields, req, nil)

	var appErr *common.AppError
	if !errors.As(gsErr, &appErr) {
		t.Fatalf("want *common.AppError, got %T: %v", gsErr, gsErr)
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != common.ErrCodeConditionTypeMismatch {
		t.Errorf("got %d/%q, want 400/%s", appErr.Status, appErr.Code, common.ErrCodeConditionTypeMismatch)
	}
	if !errors.Is(gsErr, spi.ErrUnevaluableLeaf) {
		t.Errorf("errors.Is(err, spi.ErrUnevaluableLeaf) = false, err = %v", gsErr)
	}
}
