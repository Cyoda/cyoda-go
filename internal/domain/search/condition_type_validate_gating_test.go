package search

import (
	"context"
	"errors"
	"net/http"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// condition_type_validate_gating_test.go pins that the validation sequence
// always runs its type check. A lifecycle-only condition names no data path, so
// no model is consulted for it, and an operand or operator that does not fit the
// built-in field must still be refused. A NOT wrapping such a leaf selects
// every entity the leaf does not match.

// validateWithoutModel runs the sequence for a condition that names no data
// path: neither the store nor the loader may be used.
func validateWithoutModel(t *testing.T, cond predicate.Condition) error {
	t.Helper()
	_, err := ValidateConditionForModel(context.Background(), nil, spi.ModelRef{}, cond, nil,
		func() (map[string]schema.FieldDescriptor, error) {
			t.Error("the model was loaded for a condition with no data path")
			return nil, nil
		})
	return err
}

func notCreationDateContains2024() *predicate.GroupCondition {
	return &predicate.GroupCondition{Operator: "NOT", Conditions: []predicate.Condition{
		&predicate.LifecycleCondition{Field: "creationDate", OperatorType: "CONTAINS", Value: "2024"},
	}}
}

func TestValidateConditionSequence_NotWrappedTemporalTextOperator_NoFields_Refused(t *testing.T) {
	err := validateWithoutModel(t, notCreationDateContains2024())
	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		t.Fatal("the sequence accepted NOT(creationDate CONTAINS \"2024\") with no fields map; want a refusal")
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != common.ErrCodeConditionTypeMismatch {
		t.Errorf("got %d %s, want 400 %s", appErr.Status, appErr.Code, common.ErrCodeConditionTypeMismatch)
	}
}

func TestValidateConditionSequence_LifecycleOnly_Accepted(t *testing.T) {
	cond := &predicate.LifecycleCondition{Field: "state", OperatorType: "EQUALS", Value: "active"}
	if err := validateWithoutModel(t, cond); err != nil {
		t.Fatalf("the sequence rejected a valid lifecycle-only condition: %v", err)
	}
}
