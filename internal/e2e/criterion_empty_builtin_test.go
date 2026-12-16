package e2e_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// criterion_empty_builtin_test.go — a built-in field with no value is absent,
// in a workflow criterion as in a search. On a create the run starts from no
// version, so transitionForLatestSave is absent: IS_NULL matches it, NOT_EQUAL
// "X" does not (no operator with an operand does), and NOT(EQUALS "X") does.
// And workflow import refuses a lifecycle clause whose operand has no type on
// its built-in field.

// transitionCriterion is a lifecycle criterion on transitionForLatestSave.
func transitionCriterion(op, value string) string {
	return fmt.Sprintf(`{"type":"lifecycle","field":"transitionForLatestSave","operatorType":%q,"value":%s}`, op, value)
}

// emptyBuiltinCases are the criteria on the create's initial transition and
// the state each create ends in: CREATED when the criterion matches the absent
// field, NONE when it does not.
var emptyBuiltinCases = []struct {
	name, criterion, want string
}{
	{"IS_NULL", transitionCriterion("IS_NULL", `null`), "CREATED"},
	{"NOT_EQUAL", transitionCriterion("NOT_EQUAL", `"X"`), "NONE"},
	// Pins the documented migration rule (NOT(EQUALS "X") matches on a create), not the change: it also passes on "".
	{"NOT_EQUALS", `{"type":"group","operator":"NOT","conditions":[` + transitionCriterion("EQUALS", `"X"`) + `]}`, "CREATED"},
}

func TestCriterionEmptyBuiltin_EntityCreate(t *testing.T) {
	for _, tc := range emptyBuiltinCases {
		t.Run(tc.name, func(t *testing.T) {
			model := "e2e-crit-empty-create-" + strings.ToLower(tc.name)
			setupModelWithWorkflow(t, model, operandCriterionWorkflow("", tc.criterion, "", ""))
			id := createEntityE2E(t, model, 1, `{"name":"A","amount":10,"status":"new"}`)
			if s := getEntityState(t, id); s != tc.want {
				t.Errorf("state %q after the create, want %s", s, tc.want)
			}
		})
	}
}

func TestCriterionEmptyBuiltin_CollectionCreate(t *testing.T) {
	for _, tc := range emptyBuiltinCases {
		t.Run(tc.name, func(t *testing.T) {
			model := "e2e-crit-empty-coll-" + strings.ToLower(tc.name)
			setupModelWithWorkflow(t, model, operandCriterionWorkflow("", tc.criterion, "", ""))
			id := firstEntityID(t, doAuth(t, http.MethodPost, "/api/entity/JSON",
				collectionCreateItems(model, `{"name":"A","amount":10,"status":"new"}`)))
			if s := getEntityState(t, id); s != tc.want {
				t.Errorf("state %q after the collection create, want %s", s, tc.want)
			}
		})
	}
}

// Workflow import checks the operand of a lifecycle clause against its
// built-in field's type: 400 VALIDATION_FAILED naming the field and the
// operator. Workflow import is HTTP only.
func TestCriterionLifecycleOperandType_RefusedAtImport(t *testing.T) {
	const model = "e2e-crit-lifecycle-import"
	importModelSampleE2E(t, model, 1, `{"name":"Sample","amount":0}`)
	lockModelE2E(t, model, 1)
	for _, tc := range []struct{ field, op, value string }{
		{"state", "EQUALS", `5`},
		{"id", "STARTS_WITH", `"ab"`},
		{"creationDate", "GREATER_THAN", `"2024"`},
	} {
		t.Run(tc.field+" "+tc.op, func(t *testing.T) {
			criterion := fmt.Sprintf(`{"type":"lifecycle","field":%q,"operatorType":%q,"value":%s}`, tc.field, tc.op, tc.value)
			status, body := importWorkflowE2E(t, model, 1, operandCriterionWorkflow("", "", criterion, ""))
			if status != http.StatusBadRequest || problemErrorCode(body) != "VALIDATION_FAILED" {
				t.Fatalf("status %d, want 400 VALIDATION_FAILED; body: %s", status, body)
			}
			for _, want := range []string{tc.field, tc.op} {
				if !strings.Contains(body, want) {
					t.Errorf("the answer does not name %q: %s", want, body)
				}
			}
		})
	}
}
