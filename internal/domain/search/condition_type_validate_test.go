package search

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// buildDoubleModel returns a minimal ModelNode with a single DOUBLE leaf at $.price.
func buildDoubleModel() *schema.ModelNode {
	node := schema.NewObjectNode()
	node.SetChild("price", schema.NewLeafNode(schema.Double))
	return node
}

// ---------------------------------------------------------------------------
// BETWEEN — composite array values
// ---------------------------------------------------------------------------

// TestValidateConditionTypes_Between_TypeMismatch verifies that a BETWEEN
// condition with string values against a DOUBLE field is rejected as a type
// mismatch (HTTP 400 CONDITION_TYPE_MISMATCH path).
func TestValidateConditionTypes_Between_TypeMismatch(t *testing.T) {
	model := buildDoubleModel()
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.price",
		OperatorType: "BETWEEN",
		Value:        []any{"abc", "def"},
	}
	err := ValidateConditionValueTypes(model.FieldsMap(), cond)
	if err == nil {
		t.Fatal("expected error for string values against DOUBLE BETWEEN condition, got nil")
	}
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("expected spi.ErrOperandTypeMismatch sentinel, got: %v", err)
	}
}

// TestValidateConditionTypes_Between_ValidIntegers verifies that a BETWEEN
// condition with numeric values against a DOUBLE field is accepted.
func TestValidateConditionTypes_Between_ValidIntegers(t *testing.T) {
	model := buildDoubleModel()
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.price",
		OperatorType: "BETWEEN",
		// float64 is what json.Unmarshal produces for numbers
		Value: []any{float64(10), float64(20)},
	}
	err := ValidateConditionValueTypes(model.FieldsMap(), cond)
	if err != nil {
		t.Fatalf("expected no error for numeric BETWEEN values against DOUBLE field, got: %v", err)
	}
}

// TestValidateConditionTypes_Between_OneBoundMismatch verifies that a BETWEEN
// pair is refused when only one bound has a type on the field: each bound is
// checked, not just the first.
func TestValidateConditionTypes_Between_OneBoundMismatch(t *testing.T) {
	model := buildDoubleModel()
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.price",
		OperatorType: "BETWEEN",
		Value:        []any{float64(1), "abc"},
	}
	err := ValidateConditionValueTypes(model.FieldsMap(), cond)
	if err == nil {
		t.Fatal("expected error for a non-numeric upper bound against a DOUBLE field, got nil")
	}
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("expected spi.ErrOperandTypeMismatch sentinel, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Container (pure-object) paths — a scalar compare must reject INVALID_FIELD_PATH
// ---------------------------------------------------------------------------

// buildPureContainerModel returns a model where $.some-object is a PURE object
// (substructure only, no scalar observation): its only leaf is
// $.some-object.some-key (STRING). $.some-object is therefore a KNOWN CONTAINER
// but NOT a leaf.
func buildPureContainerModel() *schema.ModelNode {
	root := schema.NewObjectNode()
	obj := schema.NewObjectNode()
	obj.SetChild("some-key", schema.NewLeafNode(schema.String))
	root.SetChild("some-object", obj)
	return root
}

// TestValidateConditionTypes_ScalarOnPureContainer_Rejects verifies that a
// scalar comparison whose jsonPath resolves to a KNOWN CONTAINER path (a strict
// prefix of leaf paths, itself not a leaf) in a schema'd model is rejected as
// INVALID_FIELD_PATH — you cannot compare a container to a scalar; navigate to
// a leaf.
func TestValidateConditionTypes_ScalarOnPureContainer_Rejects(t *testing.T) {
	model := buildPureContainerModel()
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.some-object",
		OperatorType: "EQUALS",
		Value:        "abc",
	}
	err := ValidateConditionValueTypes(model.FieldsMap(), cond)
	if err == nil {
		t.Fatal("expected error for scalar EQUALS on a pure-container path, got nil")
	}
	if !errors.Is(err, errInvalidFieldPath) {
		t.Errorf("expected errInvalidFieldPath sentinel, got: %v", err)
	}
}

// TestValidateConditionTypes_LeafUnderContainer_Accepts confirms navigating to
// the leaf under the container is accepted (the escape hatch the rejection
// points at).
func TestValidateConditionTypes_LeafUnderContainer_Accepts(t *testing.T) {
	model := buildPureContainerModel()
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.some-object.some-key",
		OperatorType: "EQUALS",
		Value:        "some-key",
	}
	if err := ValidateConditionValueTypes(model.FieldsMap(), cond); err != nil {
		t.Fatalf("expected no error for scalar EQUALS on the leaf path, got: %v", err)
	}
}

// TestValidateConditionTypes_NullPresenceOnContainer_Accepts confirms IS_NULL /
// NOT_NULL (unary presence tests, no scalar operand) on a container path are
// NOT rejected by the container rule — they test presence, not a scalar value.
func TestValidateConditionTypes_NullPresenceOnContainer_Accepts(t *testing.T) {
	model := buildPureContainerModel()
	for _, op := range []string{"IS_NULL", "NOT_NULL"} {
		cond := &predicate.SimpleCondition{
			JsonPath:     "$.some-object",
			OperatorType: op,
		}
		if err := ValidateConditionValueTypes(model.FieldsMap(), cond); err != nil {
			t.Errorf("%s on container path should be accepted, got: %v", op, err)
		}
	}
}

// TestValidateConditionTypes_MixedObjectOrScalar_Accepts confirms that after
// Fix 1 a MIXED object-or-scalar node IS a leaf (carries scalar types), so a
// scalar compare on it is accepted, NOT caught by the pure-container rule.
func TestValidateConditionTypes_MixedObjectOrScalar_Accepts(t *testing.T) {
	root := schema.NewObjectNode()
	mixed := schema.NewObjectNode()
	mixed.SetChild("some-key", schema.NewLeafNode(schema.String))
	mixed.AddScalarTypes(schema.String) // observed as a bare string too
	root.SetChild("some-object", mixed)

	cond := &predicate.SimpleCondition{
		JsonPath:     "$.some-object",
		OperatorType: "EQUALS",
		Value:        "abc",
	}
	if err := ValidateConditionValueTypes(root.FieldsMap(), cond); err != nil {
		t.Fatalf("mixed object-or-string leaf should accept a string operand, got: %v", err)
	}
}

// TestValidateConditionTypes_ScalarOnUnknownPath_NotContainerRule confirms a
// genuinely-unknown (non-container) path is NOT rejected by
// ValidateConditionValueTypes (it is left for the separate field-path pass);
// only KNOWN CONTAINER paths trip the new rule.
func TestValidateConditionTypes_ScalarOnUnknownPath_NotContainerRule(t *testing.T) {
	model := buildPureContainerModel()
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.does-not-exist",
		OperatorType: "EQUALS",
		Value:        "abc",
	}
	if err := ValidateConditionValueTypes(model.FieldsMap(), cond); err != nil {
		t.Fatalf("unknown non-container path should not be rejected here, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Object values — never valid for any operator
// ---------------------------------------------------------------------------

// An object operand is a shape/arity error (spec §6/§8), not a field-type
// mismatch — it is rejected upstream at the model-independent ValidateCondition
// boundary (validateOperand, operators.go) as INVALID_CONDITION, before
// ValidateConditionValueTypes's parse-based type check ever runs. These tests
// exercise that combined pipeline (ValidateCondition then
// ValidateConditionValueTypes), matching the order every real entry point
// (SearchService.Search/SubmitAsync, grouped-stats) enforces.

// TestValidateConditionTypes_ObjectValue_Rejects verifies that an object value
// (map[string]any) is rejected as INVALID_CONDITION for any operator type
// against any field.
func TestValidateConditionTypes_ObjectValue_Rejects(t *testing.T) {
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.price",
		OperatorType: "EQUALS",
		Value:        map[string]any{"foo": float64(1)},
	}
	err := ValidateCondition(cond)
	if err == nil {
		t.Fatal("expected error for object value against any operator, got nil")
	}
	if !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("expected ErrInvalidCondition sentinel, got: %v", err)
	}
}

// TestValidateConditionTypes_ObjectValue_StringField_Rejects verifies that
// object values are rejected as INVALID_CONDITION even for string fields
// (object is never valid for any search operator).
func TestValidateConditionTypes_ObjectValue_StringField_Rejects(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("name", schema.NewLeafNode(schema.String))
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.name",
		OperatorType: "EQUALS",
		Value:        map[string]any{"nested": "value"},
	}
	err := ValidateCondition(cond)
	if err == nil {
		t.Fatal("expected error for object value against string field, got nil")
	}
	if !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("expected ErrInvalidCondition sentinel, got: %v", err)
	}
}

// TestValidateCondition_ObjectValue_NonBetweenOperator_Rejects verifies the
// review finding directly: an object operand on a non-BETWEEN operator
// (EQUALS) against a typed field is rejected as INVALID_CONDITION, not
// CONDITION_TYPE_MISMATCH — the object-shape rejection applies to every
// operator, not just BETWEEN's arity check.
func TestValidateCondition_ObjectValue_NonBetweenOperator_Rejects(t *testing.T) {
	cond := &predicate.SimpleCondition{
		JsonPath:     "$.price",
		OperatorType: "EQUALS",
		Value:        map[string]any{"foo": float64(1)},
	}
	err := ValidateCondition(cond)
	if err == nil {
		t.Fatal("expected error for object operand on EQUALS, got nil")
	}
	if !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("expected ErrInvalidCondition sentinel for object operand on EQUALS, got: %v", err)
	}
	if errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("object operand on EQUALS must not be classified as spi.ErrOperandTypeMismatch, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// ArrayCondition — routed through spi.DesugarCondition rather than a second
// type check, so it gets the SAME declared-type check a simple clause's
// positional leaf gets.
// ---------------------------------------------------------------------------

// TestValidateConditionTypes_ArrayCondition_TypeMismatch verifies that an
// array clause tested against an integer-declared array field rejects a
// string value the same way a positional SimpleCondition would —
// walkConditionTypes' ArrayCondition arm desugars into SimpleCondition
// leaves carrying the clause's operator and recurses, rather than skipping the check entirely.
func TestValidateConditionTypes_ArrayCondition_TypeMismatch(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("nums", schema.NewArrayNode(schema.NewLeafNode(schema.Integer)))
	cond := &predicate.ArrayCondition{
		OperatorType: "EQUALS",
		JsonPath:     "$.nums[*]",
		Values:       []any{"not-a-number"},
	}
	err := ValidateConditionValueTypes(node.FieldsMap(), cond)
	if err == nil {
		t.Fatal("expected error for string value against an INTEGER array element, got nil")
	}
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("expected spi.ErrOperandTypeMismatch sentinel, got: %v", err)
	}
}

// TestValidateConditionTypes_ArrayCondition_Accepted is the positive control:
// a value of the declared element type is accepted.
func TestValidateConditionTypes_ArrayCondition_Accepted(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("nums", schema.NewArrayNode(schema.NewLeafNode(schema.Integer)))
	cond := &predicate.ArrayCondition{
		OperatorType: "EQUALS",
		JsonPath:     "$.nums[*]",
		Values:       []any{float64(3)},
	}
	if err := ValidateConditionValueTypes(node.FieldsMap(), cond); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Lifecycle (meta) conditions — temporal operator/operand validation and
// unknown-meta-field rejection (Task 7).
// ---------------------------------------------------------------------------

// TestValidate_TemporalRejectsStringOp verifies that a string or pattern
// operator (CONTAINS) against a temporal meta field (creationDate) is
// REJECTED as 400 CONDITION_TYPE_MISMATCH: the operator does not apply to the
// field's type. The refusal sits at the one boundary every condition surface
// — search, conditional delete, grouped stats, workflow-criterion import and
// evaluation — funnels through.
func TestValidate_TemporalRejectsStringOp(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "CONTAINS", Value: "2021"}
	err := ValidateLifecycleCondition(c)
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("CONTAINS on creationDate must be rejected as spi.ErrOperandTypeMismatch, got %v", err)
	}
}

// TestValidate_TemporalRejectsPatternOp is the MATCHES_PATTERN sibling of
// the string-operator rejection above — the pattern family is one of the
// sixteen string-and-pattern operators operator-semantics.md §4 excludes
// from the temporal-field allowlist.
func TestValidate_TemporalRejectsPatternOp(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "lastUpdateTime", OperatorType: "MATCHES_PATTERN", Value: "^2021.*"}
	err := ValidateLifecycleCondition(c)
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("MATCHES_PATTERN on lastUpdateTime must be rejected as spi.ErrOperandTypeMismatch, got %v", err)
	}
}

// TestValidate_TemporalRejectsCaseInsensitiveStringOp covers the
// case-insensitive string family (ICONTAINS), the other half of the sixteen
// excluded operators.
func TestValidate_TemporalRejectsCaseInsensitiveStringOp(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "ICONTAINS", Value: "2021"}
	err := ValidateLifecycleCondition(c)
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("ICONTAINS on creationDate must be rejected as spi.ErrOperandTypeMismatch, got %v", err)
	}
}

// TestValidate_TemporalRejectsInexactOperand: creationDate is a date-time with
// an offset, and an operand is written in that format. A year, a date and a
// date-time without an offset have another type, and none is converted.
func TestValidate_TemporalRejectsInexactOperand(t *testing.T) {
	for _, v := range []any{"2024", "2024-01-01", "2024-01-01T00:00:00", 2024} {
		c := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "GREATER_OR_EQUAL", Value: v}
		if err := ValidateLifecycleCondition(c); !errors.Is(err, spi.ErrOperandTypeMismatch) {
			t.Errorf("creationDate >= %v: got %v, want spi.ErrOperandTypeMismatch", v, err)
		}
	}
}

// TestValidate_TemporalRejectsBadOperand verifies that a comparison operand
// that is no date-time on a date-time meta field is rejected.
func TestValidate_TemporalRejectsBadOperand(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "GREATER_THAN", Value: "not-a-date"}
	if err := ValidateLifecycleCondition(c); !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("non-temporal operand on creationDate should be CONDITION_TYPE_MISMATCH, got %v", err)
	}
}

// TestValidate_TemporalAcceptsValidComparison verifies that a well-formed
// comparison operator with an offset-bearing RFC3339 operand against a
// temporal meta field is accepted.
func TestValidate_TemporalAcceptsValidComparison(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "GREATER_THAN", Value: "2021-01-01T00:00:00Z"}
	if err := ValidateLifecycleCondition(c); err != nil {
		t.Errorf("valid comparison on creationDate should be accepted, got %v", err)
	}
}

// TestValidate_TemporalBetweenValidOperands verifies that BETWEEN with two
// offset-bearing RFC3339 operands against a temporal meta field is accepted.
func TestValidate_TemporalBetweenValidOperands(t *testing.T) {
	c := &predicate.LifecycleCondition{
		Field: "lastUpdateTime", OperatorType: "BETWEEN",
		Value: []any{"2021-01-01T00:00:00Z", "2021-12-31T00:00:00Z"},
	}
	if err := ValidateLifecycleCondition(c); err != nil {
		t.Errorf("valid BETWEEN on lastUpdateTime should be accepted, got %v", err)
	}
}

// TestValidate_TemporalBetweenRejectsBadOperand verifies that BETWEEN with
// one bad operand against a temporal meta field is rejected.
func TestValidate_TemporalBetweenRejectsBadOperand(t *testing.T) {
	c := &predicate.LifecycleCondition{
		Field: "lastUpdateTime", OperatorType: "BETWEEN",
		Value: []any{"2021-01-01T00:00:00Z", "not-a-date"},
	}
	if err := ValidateLifecycleCondition(c); !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("BETWEEN with a bad operand on lastUpdateTime should be CONDITION_TYPE_MISMATCH, got %v", err)
	}
}

// TestValidate_TemporalIsNullSkipsOperandCheck verifies that IS_NULL/NOT_NULL
// on a temporal meta field skip operand validation (the value is unused).
func TestValidate_TemporalIsNullSkipsOperandCheck(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "IS_NULL", Value: nil}
	if err := ValidateLifecycleCondition(c); err != nil {
		t.Errorf("IS_NULL on creationDate should be accepted regardless of operand, got %v", err)
	}
}

// TestValidate_BuiltInFieldTypes: state and the latest transition are text, id
// and transactionId are UUIDs, and an operand has to fit that one type.
func TestValidate_BuiltInFieldTypes(t *testing.T) {
	const id = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		field, op string
		value     any
		accept    bool
	}{
		{"state", "EQUALS", "ACTIVE", true},
		{"state", "CONTAINS", "ACT", true},
		{"state", "GREATER_THAN", "A", true},
		{"state", "EQUALS", 5, false},
		{"state", "NOT_EQUAL", true, false},
		{"state", "CONTAINS", 5, false},
		{"state", "BETWEEN", []any{"A", 5}, false},
		{"transitionForLatestSave", "EQUALS", 5, false},
		{"previousTransition", "EQUALS", 5, false},
		{"id", "EQUALS", id, true},
		{"id", "NOT_EQUAL", strings.ToUpper(id), true},
		{"id", "EQUALS", "ab", false},
		{"id", "STARTS_WITH", "ab", false},
		{"id", "GREATER_THAN", id, false},
		{"transactionId", "EQUALS", id, true},
		{"transactionId", "CONTAINS", "55", false},
		{"transactionId", "IS_NULL", nil, true},
	} {
		c := &predicate.LifecycleCondition{Field: tc.field, OperatorType: tc.op, Value: tc.value}
		err := ValidateLifecycleCondition(c)
		if tc.accept && err != nil {
			t.Errorf("%s %s %v: got %v, want accepted", tc.field, tc.op, tc.value, err)
		}
		if !tc.accept && !errors.Is(err, spi.ErrOperandTypeMismatch) {
			t.Errorf("%s %s %v: got %v, want spi.ErrOperandTypeMismatch", tc.field, tc.op, tc.value, err)
		}
	}
}

// TestValidate_PreviousTransitionAliasKnown verifies that the
// previousTransition alias is recognized as a known meta filter field (it
// canonicalizes to transitionForLatestSave, a non-temporal field).
func TestValidate_PreviousTransitionAliasKnown(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "previousTransition", OperatorType: "EQUALS", Value: "SUBMIT"}
	if err := ValidateLifecycleCondition(c); err != nil {
		t.Errorf("previousTransition alias should be a known field, got %v", err)
	}
}

// TestValidate_UnknownMetaField verifies that an unrecognized meta field
// name is rejected via errInvalidFieldPath (mapped by the handler to 400
// INVALID_FIELD_PATH).
func TestValidate_UnknownMetaField(t *testing.T) {
	c := &predicate.LifecycleCondition{Field: "bogus", OperatorType: "EQUALS", Value: "x"}
	err := ValidateLifecycleCondition(c)
	if err == nil {
		t.Fatal("unknown meta field must be rejected")
	}
	if !errors.Is(err, errInvalidFieldPath) {
		t.Errorf("expected errInvalidFieldPath sentinel, got: %v", err)
	}
}

// TestValidate_WalkConditionTypes_LifecycleNoLongerExempt verifies that
// walkConditionTypes (invoked via ValidateConditionValueTypes) still checks a
// LifecycleCondition: an operand that is no date-time on creationDate is
// rejected.
func TestValidate_WalkConditionTypes_LifecycleNoLongerExempt(t *testing.T) {
	model := buildDoubleModel()
	cond := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "GREATER_THAN", Value: "not-a-date"}
	err := ValidateConditionValueTypes(model.FieldsMap(), cond)
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("expected spi.ErrOperandTypeMismatch through ValidateConditionValueTypes, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Nil fields map — lifecycle/temporal (model-independent) validation must
// still run when no fields map is passed; only the data-field-vs-schema check
// is schema-dependent and skipped. A lifecycle-only condition has no fields
// map, and grouped stats' service layer passes none.
// ---------------------------------------------------------------------------

// TestValidateConditionValueTypes_NilModel_LifecycleTypeUnsound verifies that
// a nil fields map does not cause ValidateConditionValueTypes to no-op: a
// type-unsound lifecycle/temporal condition (a comparison operand that parses
// into no temporal type) is still rejected even without a model schema.
func TestValidateConditionValueTypes_NilModel_LifecycleTypeUnsound(t *testing.T) {
	cond := &predicate.LifecycleCondition{Field: "creationDate", OperatorType: "GREATER_THAN", Value: "not-a-date"}
	err := ValidateConditionValueTypes(nil, cond)
	if !errors.Is(err, spi.ErrOperandTypeMismatch) {
		t.Errorf("expected spi.ErrOperandTypeMismatch even with a nil fields map, got: %v", err)
	}
}

// TestValidateConditionValueTypes_NilModel_UnknownMetaField verifies that an
// unknown meta filter field is still rejected as INVALID_FIELD_PATH even
// without a model schema (model-independent check).
func TestValidateConditionValueTypes_NilModel_UnknownMetaField(t *testing.T) {
	cond := &predicate.LifecycleCondition{Field: "bogus", OperatorType: "EQUALS", Value: "x"}
	err := ValidateConditionValueTypes(nil, cond)
	if !errors.Is(err, errInvalidFieldPath) {
		t.Errorf("expected errInvalidFieldPath even with a nil fields map, got: %v", err)
	}
}

// TestValidateConditionValueTypes_NilModel_ValidDataCondition_Accepted
// verifies that a nil fields map skips the schema-dependent data-field
// type check (no schema to check against) rather than rejecting a
// perfectly valid condition.
func TestValidateConditionValueTypes_NilModel_ValidDataCondition_Accepted(t *testing.T) {
	cond := &predicate.SimpleCondition{JsonPath: "$.price", OperatorType: "EQUALS", Value: float64(10)}
	err := ValidateConditionValueTypes(nil, cond)
	if err != nil {
		t.Fatalf("expected no error for data condition with a nil fields map (schema check skipped), got: %v", err)
	}
}

// TestValidateConditionValueTypes_NilModel_NilCondition_Accepted verifies the
// remaining nil-tolerant branch: a nil condition is always accepted
// regardless of model.
func TestValidateConditionValueTypes_NilModel_NilCondition_Accepted(t *testing.T) {
	if err := ValidateConditionValueTypes(nil, nil); err != nil {
		t.Fatalf("expected no error for nil condition, got: %v", err)
	}
}

// TestValidateConditionTypes_OperandKinds: an operand keeps its JSON kind. It
// is accepted only on a field that declares a type of that kind, and a string
// only where the field declares the type the string is written in.
func TestValidateConditionTypes_OperandKinds(t *testing.T) {
	n := func(s string) any { return json.Number(s) }
	for _, tc := range []struct {
		types  []schema.DataType
		op     string
		value  any
		accept bool
	}{
		// Number.
		{[]schema.DataType{schema.Integer}, "EQUALS", n("7"), true},
		{[]schema.DataType{schema.Integer}, "EQUALS", n("7.5"), true},
		{[]schema.DataType{schema.String}, "EQUALS", n("7"), false},
		{[]schema.DataType{schema.String}, "CONTAINS", n("7"), false},
		{[]schema.DataType{schema.Boolean}, "EQUALS", n("1"), false},
		{[]schema.DataType{schema.Year}, "EQUALS", n("2024"), false},
		// Boolean.
		{[]schema.DataType{schema.Boolean}, "EQUALS", true, true},
		{[]schema.DataType{schema.String}, "EQUALS", true, false},
		{[]schema.DataType{schema.Integer}, "EQUALS", true, false},
		{[]schema.DataType{schema.Boolean}, "LESS_THAN", true, false},
		// String.
		{[]schema.DataType{schema.String}, "EQUALS", "7", true},
		{[]schema.DataType{schema.Integer}, "EQUALS", "7", false},
		{[]schema.DataType{schema.Boolean}, "EQUALS", "true", false},
		{[]schema.DataType{schema.Integer, schema.String}, "EQUALS", "7", true},
		{[]schema.DataType{schema.Integer}, "BETWEEN", []any{"1", "9"}, false},
		// Date and time.
		{[]schema.DataType{schema.LocalDate}, "EQUALS", "2024-06-01", true},
		{[]schema.DataType{schema.LocalDate}, "GREATER_THAN", "2024", false},
		{[]schema.DataType{schema.LocalDate}, "EQUALS", "2024-06-01T00:00:00", false},
		{[]schema.DataType{schema.LocalDateTime}, "EQUALS", "2024-06-01T00:00:00Z", false},
		{[]schema.DataType{schema.ZonedDateTime}, "EQUALS", "2024-06-01T00:00:00", false},
		{[]schema.DataType{schema.LocalDate}, "CONTAINS", "2024", false},
		{[]schema.DataType{schema.LocalDate, schema.String}, "BETWEEN", []any{"2024-01-01", "zzz"}, false},
		{[]schema.DataType{schema.LocalDate, schema.String}, "BETWEEN", []any{"2024-01-01", "2024-12-31"}, true},
	} {
		cond := &predicate.SimpleCondition{JsonPath: "$.f", OperatorType: tc.op, Value: tc.value}
		err := ValidateConditionValueTypes(leafModel(tc.types...).FieldsMap(), cond)
		if tc.accept && err != nil {
			t.Errorf("%s %v on %v: got %v, want accepted", tc.op, tc.value, tc.types, err)
		}
		if !tc.accept && !errors.Is(err, spi.ErrOperandTypeMismatch) {
			t.Errorf("%s %#v on %v: got %v, want spi.ErrOperandTypeMismatch", tc.op, tc.value, tc.types, err)
		}
	}
}
