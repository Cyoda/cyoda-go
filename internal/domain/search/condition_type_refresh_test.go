package search

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// widenedModelStore answers every refresh with fresh, as the store of a node
// whose cached schema predates a widening does, and counts the refreshes.
type widenedModelStore struct {
	spi.ModelStore
	fresh     *schema.ModelNode
	err       error
	refreshes int
}

func (s *widenedModelStore) RefreshSchemaNode(context.Context, spi.ModelRef) (*schema.ModelNode, error) {
	s.refreshes++
	return s.fresh, s.err
}

// validateStale runs the shared validation sequence of cond on a node that
// has read cached.
func validateStale(store *widenedModelStore, cached *schema.ModelNode, cond predicate.Condition) (map[string]schema.FieldDescriptor, error) {
	return ValidateConditionForModel(context.Background(), store, spi.ModelRef{EntityName: "m", ModelVersion: "1"}, cond, nil,
		func() (map[string]schema.FieldDescriptor, error) { return cached.FieldsMap(), nil })
}

// requireRefusal fails unless err is a 400 with code, and returns its message.
func requireRefusal(t *testing.T, err error, code string) string {
	t.Helper()
	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("got %v, want a 400 %s", err, code)
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != code {
		t.Fatalf("got %d %s (%s), want 400 %s", appErr.Status, appErr.Code, appErr.Message, code)
	}
	return appErr.Message
}

// objectLeaf returns a model whose $.f is an object with one STRING child.
func objectLeaf(scalars ...schema.DataType) *schema.ModelNode {
	obj := schema.NewObjectNode()
	obj.SetChild("k", schema.NewLeafNode(schema.String))
	obj.AddScalarTypes(scalars...)
	root := schema.NewObjectNode()
	root.SetChild("f", obj)
	return root
}

// TestValidateConditionForModel_PathTable is the table of paths that hold no
// comparable value: not in the schema, a container only, and NULL only.
func TestValidateConditionForModel_PathTable(t *testing.T) {
	root := schema.NewObjectNode()
	root.SetChild("obj", func() *schema.ModelNode {
		o := schema.NewObjectNode()
		o.SetChild("k", schema.NewLeafNode(schema.String))
		return o
	}())
	root.SetChild("arr", schema.NewArrayNode(schema.NewLeafNode(schema.Integer)))
	root.SetChild("nul", schema.NewLeafNode(schema.Null))

	for _, tc := range []struct {
		name, path, op string
		value          any
		wantCode       string // "" means accepted
	}{
		{"absent, with an operand", "$.nosuch", "EQUALS", "x", common.ErrCodeInvalidFieldPath},
		{"absent, IS_NULL", "$.nosuch", "IS_NULL", nil, common.ErrCodeInvalidFieldPath},
		{"object, with an operand", "$.obj", "EQUALS", "x", common.ErrCodeInvalidFieldPath},
		{"array, with an operand", "$.arr", "EQUALS", json.Number("1"), common.ErrCodeInvalidFieldPath},
		{"object, IS_NULL", "$.obj", "IS_NULL", nil, ""},
		{"array, NOT_NULL", "$.arr", "NOT_NULL", nil, ""},
		{"NULL only, EQUALS", "$.nul", "EQUALS", "x", common.ErrCodeConditionTypeMismatch},
		{"NULL only, NOT_EQUAL", "$.nul", "NOT_EQUAL", json.Number("1"), common.ErrCodeConditionTypeMismatch},
		{"NULL only, CONTAINS", "$.nul", "CONTAINS", "x", common.ErrCodeConditionTypeMismatch},
		{"NULL only, IS_NULL", "$.nul", "IS_NULL", nil, ""},
		{"NULL only, NOT_NULL", "$.nul", "NOT_NULL", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateStale(&widenedModelStore{fresh: root}, root,
				&predicate.SimpleCondition{JsonPath: tc.path, OperatorType: tc.op, Value: tc.value})
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("got %v, want accepted", err)
				}
				return
			}
			requireRefusal(t, err, tc.wantCode)
		})
	}
}

// TestValidateConditionForModel_TypeMismatchRefreshesOnce: a leaf the cached
// schema refuses is decided on the schema as stored. The cached one types the
// field YEAR; another node has widened it to [YEAR, STRING], on which a text
// operator applies.
func TestValidateConditionForModel_TypeMismatchRefreshesOnce(t *testing.T) {
	store := &widenedModelStore{fresh: leafModel(schema.Year, schema.String)}
	fields, err := validateStale(store, leafModel(schema.Year),
		&predicate.SimpleCondition{JsonPath: "$.f", OperatorType: "CONTAINS", Value: "x"})
	if err != nil {
		t.Fatalf("got %v, want the widened schema to admit the leaf", err)
	}
	if store.refreshes != 1 {
		t.Errorf("refreshed %d times, want 1", store.refreshes)
	}
	// The caller translates with the map returned here.
	if got := fields["$.f"].Types; len(got) != 2 {
		t.Errorf("returned types %v, want those of the refreshed schema", got)
	}
}

func TestValidateConditionForModel_Refresh(t *testing.T) {
	simple := func(path, op string, v any) *predicate.SimpleCondition {
		return &predicate.SimpleCondition{JsonPath: path, OperatorType: op, Value: v}
	}

	t.Run("a mismatch that stands is refused after one refresh", func(t *testing.T) {
		store := &widenedModelStore{fresh: leafModel(schema.Integer, schema.Boolean)}
		_, err := validateStale(store, leafModel(schema.Integer), simple("$.f", "EQUALS", "7"))
		// The detail is the refreshed schema's.
		if msg := requireRefusal(t, err, common.ErrCodeConditionTypeMismatch); !strings.Contains(msg, "BOOLEAN") {
			t.Errorf("message %q does not name the refreshed schema's types", msg)
		}
		if store.refreshes != 1 {
			t.Errorf("refreshed %d times, want 1", store.refreshes)
		}
	})

	t.Run("a container that has become a value too", func(t *testing.T) {
		store := &widenedModelStore{fresh: objectLeaf(schema.String)}
		if _, err := validateStale(store, objectLeaf(), simple("$.f", "EQUALS", "x")); err != nil {
			t.Fatalf("got %v, want the refreshed schema to admit the leaf", err)
		}
	})

	t.Run("a missing path and a mismatch share one refresh", func(t *testing.T) {
		store := &widenedModelStore{fresh: leafModel(schema.Integer)}
		_, err := validateStale(store, schema.NewObjectNode(), simple("$.f", "EQUALS", "7"))
		requireRefusal(t, err, common.ErrCodeConditionTypeMismatch)
		if store.refreshes != 1 {
			t.Errorf("refreshed %d times, want 1", store.refreshes)
		}
	})

	t.Run("a built-in field's type is fixed, so nothing is refreshed", func(t *testing.T) {
		store := &widenedModelStore{fresh: leafModel(schema.Integer)}
		_, err := validateStale(store, leafModel(schema.Integer), &predicate.GroupCondition{Operator: "AND", Conditions: []predicate.Condition{
			simple("$.f", "EQUALS", json.Number("7")),
			&predicate.LifecycleCondition{Field: "state", OperatorType: "EQUALS", Value: json.Number("5")},
		}})
		requireRefusal(t, err, common.ErrCodeConditionTypeMismatch)
		if store.refreshes != 0 {
			t.Errorf("refreshed %d times, want 0", store.refreshes)
		}
	})

	t.Run("a failed refresh is not the client's fault", func(t *testing.T) {
		cause := errors.New("connection refused")
		_, err := validateStale(&widenedModelStore{err: cause}, leafModel(schema.Integer), simple("$.f", "EQUALS", "7"))
		if !errors.Is(err, ErrPathRefreshInfra) || !errors.Is(err, cause) {
			t.Fatalf("got %v, want ErrPathRefreshInfra with its cause", err)
		}
	})

	t.Run("a model deleted in between keeps the refusal", func(t *testing.T) {
		_, err := validateStale(&widenedModelStore{err: spi.ErrNotFound}, leafModel(schema.Integer), simple("$.f", "EQUALS", "7"))
		requireRefusal(t, err, common.ErrCodeConditionTypeMismatch)
	})
}

// TestValidateConditionForModel_MismatchDetail: the 400 names the field and the
// operator as the client sent them, the operand's JSON kind and the declared
// types.
func TestValidateConditionForModel_MismatchDetail(t *testing.T) {
	for _, tc := range []struct {
		name string
		cond predicate.Condition
		want []string
	}{
		{
			"data field",
			&predicate.SimpleCondition{JsonPath: "$.f", OperatorType: "EQUALS", Value: "7"},
			[]string{`"$.f"`, `"EQUALS"`, "string operand", "[INTEGER]"},
		},
		{
			"alias of a built-in field",
			&predicate.LifecycleCondition{Field: "previousTransition", OperatorType: "STARTS_WITH", Value: json.Number("5")},
			[]string{`"previousTransition"`, `"STARTS_WITH"`, "number operand", "[STRING]"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := leafModel(schema.Integer)
			_, err := validateStale(&widenedModelStore{fresh: model}, model, tc.cond)
			msg := requireRefusal(t, err, common.ErrCodeConditionTypeMismatch)
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("message %q does not contain %q", msg, w)
				}
			}
		})
	}
}

// TestValidateConditionForModel_UnreadableNumber: a JSON number beyond the
// decimal range is no value of any type, so the operand itself is at fault. No
// schema can read it, so the model is not refreshed, and a refresh that would
// fail cannot turn the refusal into a server error.
func TestValidateConditionForModel_UnreadableNumber(t *testing.T) {
	for _, declared := range []schema.DataType{schema.Integer, schema.Double} {
		model := leafModel(declared)
		store := &widenedModelStore{fresh: model, err: errors.New("model store unavailable")}
		_, err := validateStale(store, model,
			&predicate.SimpleCondition{JsonPath: "$.f", OperatorType: "GREATER_THAN", Value: json.Number("1e99999999999")})
		requireRefusal(t, err, common.ErrCodeInvalidCondition)
		if store.refreshes != 0 {
			t.Errorf("%s: %d refreshes, want none", declared, store.refreshes)
		}
	}
}
