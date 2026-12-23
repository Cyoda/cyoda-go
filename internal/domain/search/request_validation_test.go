package search

import (
	"context"
	"net/http"
	"slices"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// numericCheck refuses $.f unless it declares a numeric type, as a request
// check of grouped statistics does for an aggregation field.
func numericCheck(fields map[string]schema.FieldDescriptor) error {
	if slices.ContainsFunc(fields["$.f"].Types, spi.IsNumeric) {
		return nil
	}
	return common.Operational(http.StatusBadRequest, common.ErrCodeInvalidAggregationField, "$.f declares no numeric type")
}

// validateRequestStale runs ValidateRequestForModel on a node that has read
// cached, with the request path $.f and numericCheck.
func validateRequestStale(store *widenedModelStore, cached *schema.ModelNode, cond predicate.Condition) (map[string]schema.FieldDescriptor, FieldsLoader, error) {
	return ValidateRequestForModel(context.Background(), store, spi.ModelRef{EntityName: "m", ModelVersion: "1"}, cond,
		[]string{"$.f"}, numericCheck,
		func() (map[string]schema.FieldDescriptor, error) { return cached.FieldsMap(), nil })
}

// TestValidateRequestForModel_CheckDecidesOnTheRefreshedSchema: a request
// check that refuses on the cached schema is decided on the schema as stored.
// The cached schema has $.f NULL only; another node has widened it to
// [NULL, INTEGER]. The one refresh is spent, so no refresh is left.
func TestValidateRequestForModel_CheckDecidesOnTheRefreshedSchema(t *testing.T) {
	store := &widenedModelStore{fresh: leafModel(schema.Null, schema.Integer)}
	fields, refresh, err := validateRequestStale(store, leafModel(schema.Null), nil)
	if err != nil {
		t.Fatalf("got %v, want the widened schema to pass the check", err)
	}
	if store.refreshes != 1 {
		t.Errorf("refreshed %d times, want 1", store.refreshes)
	}
	if got := fields["$.f"].Types; !slices.ContainsFunc(got, spi.IsNumeric) {
		t.Errorf("returned types %v, want those of the refreshed schema", got)
	}
	if refresh != nil {
		t.Error("a refresh is left after the request refreshed: a request refreshes at most once")
	}
}

// TestValidateRequestForModel_CheckRefusalStands: a refusal the refreshed
// schema confirms is the check's own error, after one refresh.
func TestValidateRequestForModel_CheckRefusalStands(t *testing.T) {
	store := &widenedModelStore{fresh: leafModel(schema.String)}
	_, _, err := validateRequestStale(store, leafModel(schema.String), nil)
	requireRefusal(t, err, common.ErrCodeInvalidAggregationField)
	if store.refreshes != 1 {
		t.Errorf("refreshed %d times, want 1", store.refreshes)
	}
}

// TestValidateRequestForModel_LeavesTheRefreshUnspent: a request accepted on
// the cached schema has its one refresh left, and the refresh reads the
// schema as stored.
func TestValidateRequestForModel_LeavesTheRefreshUnspent(t *testing.T) {
	store := &widenedModelStore{fresh: leafModel(schema.Integer, schema.String)}
	_, refresh, err := validateRequestStale(store, leafModel(schema.Integer), nil)
	if err != nil {
		t.Fatalf("got %v, want accepted", err)
	}
	if store.refreshes != 0 {
		t.Fatalf("refreshed %d times before any refusal, want 0", store.refreshes)
	}
	if refresh == nil {
		t.Fatal("no refresh left, want the request's one refresh")
	}
	fresh, err := refresh()
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if store.refreshes != 1 || len(fresh["$.f"].Types) != 2 {
		t.Errorf("refresh read %v in %d refreshes, want the stored schema in 1", fresh["$.f"].Types, store.refreshes)
	}
}

// TestValidateRequestForModel_ConditionSpendsTheRefresh: when the condition
// names a field only the stored schema has, its refresh is the request's one,
// and none is left for a later step.
func TestValidateRequestForModel_ConditionSpendsTheRefresh(t *testing.T) {
	fresh := leafModel(schema.Integer)
	fresh.SetChild("z", schema.NewLeafNode(schema.String))
	store := &widenedModelStore{fresh: fresh}
	_, refresh, err := validateRequestStale(store, leafModel(schema.Integer),
		&predicate.SimpleCondition{JsonPath: "$.z", OperatorType: "EQUALS", Value: "x"})
	if err != nil {
		t.Fatalf("got %v, want accepted on the stored schema", err)
	}
	if store.refreshes != 1 {
		t.Errorf("refreshed %d times, want 1", store.refreshes)
	}
	if refresh != nil {
		t.Error("a refresh is left after the condition refreshed")
	}
}
