package search

import (
	"errors"
	"testing"

	"github.com/cyoda/cyoda-go-spi/predicate"
)

// A group's operator is one of the closed, uppercase set AND, OR, NOT. Any
// other name is refused at the one boundary every condition passes, so it can
// neither be read as AND nor surface as a 500.

func TestValidateCondition_GroupOperatorAND_Accepted(t *testing.T) {
	cond := &predicate.GroupCondition{
		Operator: "AND",
		Conditions: []predicate.Condition{
			&predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"},
		},
	}
	if err := ValidateCondition(cond); err != nil {
		t.Errorf("expected AND group to be accepted, got: %v", err)
	}
}

func TestValidateCondition_GroupOperatorOR_Accepted(t *testing.T) {
	cond := &predicate.GroupCondition{
		Operator: "OR",
		Conditions: []predicate.Condition{
			&predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"},
		},
	}
	if err := ValidateCondition(cond); err != nil {
		t.Errorf("expected OR group to be accepted, got: %v", err)
	}
}

func TestValidateCondition_GroupOperatorLowercaseOr_Rejected(t *testing.T) {
	// Operator names are uppercase; the parser and the kernel require it too.
	cond := &predicate.GroupCondition{
		Operator: "or",
		Conditions: []predicate.Condition{
			&predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"},
		},
	}
	err := ValidateCondition(cond)
	if err == nil {
		t.Fatal("expected lowercase \"or\" group operator to be rejected")
	}
	if !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("error does not wrap ErrInvalidCondition, so it maps to BAD_REQUEST instead of INVALID_CONDITION: %v", err)
	}
}

func TestValidateCondition_GroupOperatorXOR_Rejected(t *testing.T) {
	cond := &predicate.GroupCondition{
		Operator: "XOR",
		Conditions: []predicate.Condition{
			&predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"},
		},
	}
	err := ValidateCondition(cond)
	if err == nil {
		t.Fatal("expected XOR group operator to be rejected")
	}
	if !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("error does not wrap ErrInvalidCondition: %v", err)
	}
}

// NOT's own arity contract (exactly one condition) is pinned in
// group_operator_not_arity_test.go, not here — this file only pins the
// operator-name gate (AND/OR/NOT vs. everything else).

func TestValidateCondition_GroupOperatorEmpty_Rejected(t *testing.T) {
	cond := &predicate.GroupCondition{
		Operator: "",
		Conditions: []predicate.Condition{
			&predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"},
		},
	}
	err := ValidateCondition(cond)
	if err == nil {
		t.Fatal("expected empty group operator to be rejected")
	}
	if !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("error does not wrap ErrInvalidCondition: %v", err)
	}
}

// The walker must find a bad operator at any depth — recursing into a
// nested group must not bypass the check on the outer or inner group.
func TestValidateCondition_NestedGroupBadOperator_Rejected(t *testing.T) {
	cond := &predicate.GroupCondition{
		Operator: "AND",
		Conditions: []predicate.Condition{
			&predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"},
			&predicate.GroupCondition{
				Operator: "XOR",
				Conditions: []predicate.Condition{
					&predicate.SimpleCondition{JsonPath: "$.amount", OperatorType: "GREATER_THAN", Value: 10},
				},
			},
		},
	}
	err := ValidateCondition(cond)
	if err == nil {
		t.Fatal("expected a nested bad group operator to be rejected")
	}
	if !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("error does not wrap ErrInvalidCondition: %v", err)
	}
}
