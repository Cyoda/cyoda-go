package entity_test

import (
	"context"
	"encoding/json"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/domain/entity"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// TestQueryGroupedStats_PushdownTypeDirectedWithFields: the model's fields map
// types every leaf of the filter the store receives, in a group too. With it,
// the tally counts the entity whose age exceeds the operand. Without it no
// operand has a type, and the request fails: an OR that dropped a leaf it
// could not evaluate would count too few entities.
func TestQueryGroupedStats_PushdownTypeDirectedWithFields(t *testing.T) {
	cond := json.RawMessage(`{
		"type": "group",
		"operator": "OR",
		"conditions": [
			{"type": "simple", "jsonPath": "$.age", "operatorType": "GREATER_THAN", "value": 5},
			{"type": "simple", "jsonPath": "$.tags[*]", "operatorType": "CONTAINS", "value": "zzz"}
		]
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"age":30,"tags":["a"]}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"age":3,"tags":["b"]}`)},
	}
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	fields := map[string]schema.FieldDescriptor{
		"$.age":     {Path: "$.age", Types: []spi.DataType{spi.Integer}},
		"$.tags[*]": {Path: "$.tags[*]", Types: []spi.DataType{spi.String}, IsArray: true},
	}

	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())

	// Typed: age 30 > 5 matches (e1), age 3 > 5 does not and no tag contains
	// "zzz" (e2) → one bucket, count 1.
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, fields, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 1 || buckets[0].Count != 1 {
		t.Fatalf("typed pushdown: buckets = %+v, want one bucket count=1", buckets)
	}

	// Untyped control: the identical request with nil fields fails.
	_, err = svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil)
	if err == nil {
		t.Fatal("the untyped request must fail, got nil error")
	}
}

// TestQueryGroupedStats_FieldsFeedConditionToFilter proves the other half of the
// plumbing: on the pushable branch the fields map is threaded into
// ConditionToFilter, which stamps the leaf's declared model types onto the
// pushed spi.Filter. The streaming fixture records the filter it received, so a
// stamped Declared == [Integer] is the evidence the fields reached
// ConditionToFilter (rather than a hardcoded nil).
func TestQueryGroupedStats_FieldsFeedConditionToFilter(t *testing.T) {
	cond := json.RawMessage(`{
		"type": "simple",
		"jsonPath": "$.age",
		"operatorType": "EQUALS",
		"value": 30
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"age":30}`)},
	}
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	fields := map[string]schema.FieldDescriptor{
		"$.age": {Path: "$.age", Types: []spi.DataType{spi.Integer}},
	}

	iter := &fakeIterable{entities: rows}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	if _, err := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, fields, req, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The condition is pushable, so the stamped Filter must have been passed to
	// Iterate; its Declared field carries the model type from `fields`.
	if iter.lastFlt.Op == "" {
		t.Fatal("expected a pushable filter passed to Iterate, got zero-value")
	}
	if len(iter.lastFlt.Declared) != 1 || iter.lastFlt.Declared[0] != spi.Integer {
		t.Fatalf("pushed filter Declared = %v, want [Integer] (fields threaded into ConditionToFilter)", iter.lastFlt.Declared)
	}
}
