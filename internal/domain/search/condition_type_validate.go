package search

import (
	"errors"
	"fmt"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// ValidateConditionValueTypes walks a condition tree and holds each clause to
// the declared types of the field it names. The rule is the evaluation
// kernel's own admission (spi.ExpandLeaf): the operand keeps its JSON kind and
// must have a type the field declares and the operator applies to. The string
// "7" is text and the number 7 is a number, so neither stands in for the
// other; a date is written in full in its own format; a range's two bounds
// have one type; a text operator needs a field that declares STRING. A clause
// this accepts is one spi.Prepare accepts on the same types.
//
// fields is the model's FieldsMap, a lookup from JSONPath (e.g. "$.price") to
// a FieldDescriptor carrying the declared DataType(s). A built-in field has
// one fixed type and needs no map, so a nil map checks the built-in fields
// alone. A path that fields does not know is accepted here: the path check is
// the caller's (see [ValidateConditionsOnModel]).
//
// Errors:
//   - an operand with no type on the field wraps [spi.ErrOperandTypeMismatch]
//     and names the field as the client wrote it, the operator, the operand's
//     JSON kind and the declared types;
//   - an unknown built-in field, or an operand on a path that is only a
//     container, wraps [ErrInvalidFieldPath];
//   - a number that is not a finite decimal wraps [ErrInvalidCondition].
//
// Precondition: cond has already passed ValidateCondition or
// ValidateCriterionCondition. This function relies on that check and does
// not repeat it; on a condition that has not passed it, the result is
// undefined.
func ValidateConditionValueTypes(fields map[string]schema.FieldDescriptor, cond predicate.Condition) error {
	return walkConditionTypes(fields, cond, 0)
}

func walkConditionTypes(fm map[string]schema.FieldDescriptor, cond predicate.Condition, depth int) error {
	if cond == nil {
		return nil
	}
	if depth >= MaxConditionDepth {
		return fmt.Errorf("condition depth exceeded (max %d)", MaxConditionDepth)
	}
	switch c := cond.(type) {
	case *predicate.SimpleCondition:
		return validateSimpleConditionType(fm, c)
	case *predicate.GroupCondition:
		for _, child := range c.Conditions {
			if err := walkConditionTypes(fm, child, depth+1); err != nil {
				return err
			}
		}
		return nil
	case *predicate.LifecycleCondition:
		mf, err := metaFilterField(c.Field)
		if err != nil {
			return err
		}
		return admitOperand(c.Field, c.OperatorType, c.Value, []spi.DataType{mf.Type})
	case *predicate.ArrayCondition:
		// The clause means its desugared leaves (spi.DesugarCondition, the
		// same rewrite spi.ConditionToFilter uses), so the leaves are what is
		// type-checked.
		d, err := spi.DesugarCondition(c)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidCondition, err)
		}
		return walkConditionTypes(fm, d, depth+1)
	default:
		return nil
	}
}

func validateSimpleConditionType(fm map[string]schema.FieldDescriptor, c *predicate.SimpleCondition) error {
	// FieldsMap keys carry the "$." prefix and spell every array hop "[*]"; a
	// condition may omit the prefix, and may address one array element
	// positionally ("$.arr[0]"). Only the LOOKUP is canonicalised: every
	// diagnostic names c.JsonPath, the spelling the request sent.
	key := schema.CanonicalFieldPath(normalisePath(c.JsonPath))
	if fd, ok := fm[key]; ok {
		return admitOperand(c.JsonPath, c.OperatorType, c.Value, fd.Types)
	}
	// Not a leaf. A container has substructure and holds no scalar to compare,
	// so an operand on it is refused; the presence tests carry none and stay
	// valid. A field that holds both objects and scalars is a leaf with its
	// scalar types, so it does not come here.
	if carriesOperand(spi.MapOperator(c.OperatorType)) && isKnownContainerPath(key, fm) {
		return fmt.Errorf("field %q is a container with substructure and cannot be compared to a scalar; navigate to a leaf sub-path: %w",
			c.JsonPath, errInvalidFieldPath)
	}
	return nil
}

// admitOperand asks the kernel whether the operand has a type among declared
// that the operator applies to. field and operator are the names the client
// sent. The kernel's text of the operand is bounded, so an oversized operand
// cannot inflate the response or the log line that repeats it.
func admitOperand(field, operator string, value any, declared []spi.DataType) error {
	// A range operator's operand is its pair of bounds (the precondition).
	bounds, _ := value.([]any)
	_, err := spi.ExpandLeaf(spi.MapOperator(operator), value, bounds, declared)
	var mismatch *spi.OperandTypeMismatchError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &mismatch):
		return fmt.Errorf("field %q, operator %q: the %s operand %s has no type among the field's declared types %v that the operator applies to: %w",
			field, operator, mismatch.OperandKind, mismatch.Operand, mismatch.Declared, spi.ErrOperandTypeMismatch)
	default:
		return fmt.Errorf("%w: field %q, operator %q: %w", ErrInvalidCondition, field, operator, err)
	}
}

// carriesOperand reports whether op compares the field with an operand. Every
// operator does except the null-presence tests.
func carriesOperand(op spi.FilterOp) bool {
	return op != spi.FilterIsNull && op != spi.FilterNotNull
}

// isKnownContainerPath reports whether p names a KNOWN CONTAINER in fm — a
// strict prefix of one or more leaf paths, without being a leaf itself. Both
// dot- and wildcard-delimited descents count as substructure: FieldsMap
// records an array's element under the "[*]" key and never the container, so
// omitting the "[" form would miss every array container. p is assumed absent
// from fm as a direct leaf (both callers check that first).
//
// It is the single container predicate for the two questions that need it, and
// they read the answer oppositely: path_validate.go's pathOrContainerKnown
// ACCEPTS the path (the structural field exists), while
// validateSimpleConditionType REJECTS a scalar comparison ON the interior
// node. One predicate, so the two cannot disagree about what a container is.
func isKnownContainerPath(p string, fm map[string]schema.FieldDescriptor) bool {
	dotPrefix := p + "."
	arrPrefix := p + "["
	for known := range fm {
		if strings.HasPrefix(known, dotPrefix) || strings.HasPrefix(known, arrPrefix) {
			return true
		}
	}
	return false
}

// errInvalidFieldPath is the sentinel error for a condition that names a field
// it cannot address: a path the model does not declare, a path outside the
// grammar, an operand on a container, or an unknown built-in field. It maps to
// 400 INVALID_FIELD_PATH.
var errInvalidFieldPath = errors.New("invalid field path")

// ErrInvalidFieldPath is the exported alias of the sentinel above, for tests
// in other domain packages.
var ErrInvalidFieldPath = errInvalidFieldPath

// metaFilterField resolves the name of a built-in field as a condition spells
// it: one of the SPI's vocabulary, or previousTransition, the alias of
// transitionForLatestSave.
func metaFilterField(name string) (spi.MetaField, error) {
	canonical := name
	if name == "previousTransition" {
		canonical = "transitionForLatestSave"
	}
	mf, ok := spi.ResolveMetaField(canonical)
	if !ok {
		return spi.MetaField{}, fmt.Errorf("unknown meta filter field %q: %w", name, errInvalidFieldPath)
	}
	return mf, nil
}

// ValidateLifecycleCondition checks one condition on a built-in field: the
// field is known, the operator and the operand's shape are valid, and the
// operand has the field's type. Workflow import runs it on each lifecycle
// clause of a criterion. Returns a descriptive error; callers map it to their
// own 4xx code.
func ValidateLifecycleCondition(c *predicate.LifecycleCondition) error {
	if _, err := metaFilterField(c.Field); err != nil {
		return err
	}
	if err := ValidateCriterionCondition(c); err != nil {
		return err
	}
	return ValidateConditionValueTypes(nil, c)
}

// conditionErrCode is the error code of a refused condition: an unaddressable
// field is INVALID_FIELD_PATH, an operand without a type on its field is
// CONDITION_TYPE_MISMATCH, and a malformed condition (operator, operand shape,
// group, array clause) is INVALID_CONDITION. It is "" for any other error.
func conditionErrCode(err error) string {
	switch {
	case errors.Is(err, errInvalidFieldPath):
		return common.ErrCodeInvalidFieldPath
	case errors.Is(err, spi.ErrOperandTypeMismatch):
		return common.ErrCodeConditionTypeMismatch
	case errors.Is(err, ErrInvalidCondition):
		return common.ErrCodeInvalidCondition
	}
	return ""
}
