package e2e_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// criterion_operand_type_test.go — workflow import does not check a criterion
// against the model's field types, so an operand without a type on its field
// is refused where the criterion is evaluated: 400 WORKFLOW_FAILED naming the
// mismatch, and the entity is left as it was.

// mismatchedCriterion compares the number field with text.
const mismatchedCriterion = `{"type":"simple","jsonPath":"$.amount","operatorType":"GREATER_THAN","value":"5"}`

// operandCriterionWorkflow has an initial transition, an automated one out of
// CREATED and a manual one, "approve", each with an optional criterion, and an
// optional criterion that selects the workflow. An empty criterion is none.
// The automated transition defaults to one that never fires.
func operandCriterionWorkflow(selection, initial, automated, manual string) string {
	criterion := func(c string) string {
		if c == "" {
			return ""
		}
		return `, "criterion": ` + c
	}
	if automated == "" {
		automated = `{"type":"simple","jsonPath":"$.amount","operatorType":"LESS_THAN","value":0}`
	}
	return fmt.Sprintf(`{
		"importMode": "REPLACE",
		"workflows": [{
			"version": "1.1", "name": "operand-type-wf", "initialState": "NONE", "active": true%s,
			"states": {
				"NONE": {"transitions": [{"name": "init", "next": "CREATED", "manual": false%s}]},
				"CREATED": {"transitions": [
					{"name": "advance", "next": "ADVANCED", "manual": false%s},
					{"name": "approve", "next": "APPROVED", "manual": true%s}
				]},
				"ADVANCED": {},
				"APPROVED": {}
			}
		}]
	}`, criterion(selection), criterion(initial), criterion(automated), criterion(manual))
}

// assertCriterionMismatch asserts 400 WORKFLOW_FAILED naming the field and the
// mismatch.
func assertCriterionMismatch(t *testing.T, resp *http.Response) {
	t.Helper()
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest || problemErrorCode(body) != "WORKFLOW_FAILED" {
		t.Fatalf("status %d, want 400 WORKFLOW_FAILED; body: %s", resp.StatusCode, body)
	}
	for _, want := range []string{"$.amount", "GREATER_THAN", "operand type mismatch"} {
		if !strings.Contains(body, want) {
			t.Errorf("the answer does not name %q: %s", want, body)
		}
	}
}

// createMismatched creates an entity whose workflow fails and asserts that
// nothing is stored.
func createMismatched(t *testing.T, model, workflow string) {
	t.Helper()
	setupModelWithWorkflow(t, model, workflow)
	assertCriterionMismatch(t, doAuth(t, http.MethodPost, fmt.Sprintf("/api/entity/JSON/%s/1", model), `{"name":"A","amount":10,"status":"new"}`))
	if n := queryDB(t, "test-tenant", "SELECT count(*) FROM entities WHERE model_name = $1", model); n != 0 {
		t.Errorf("%d entities stored after the refused create, want 0", n)
	}
}

// createdThen creates an entity under a workflow without a mismatch and then
// replaces the workflow.
func createdThen(t *testing.T, model, workflow string) string {
	t.Helper()
	setupModelWithWorkflow(t, model, operandCriterionWorkflow("", "", "", ""))
	id := createEntityE2E(t, model, 1, `{"name":"A","amount":10,"status":"new"}`)
	if status, body := importWorkflowE2E(t, model, 1, workflow); status != http.StatusOK {
		t.Fatalf("import workflow: %d: %s", status, body)
	}
	return id
}

// assertUntouched asserts that the entity is in CREATED with its first
// document.
func assertUntouched(t *testing.T, model, id string) {
	t.Helper()
	if s := getEntityState(t, id); s != "CREATED" {
		t.Errorf("state %q, want CREATED", s)
	}
	assertDirectSearch(t, model, boundaryCond("$.amount", "EQUALS", "10"), id)
}

func TestCriterionOperandType_EntityCreate(t *testing.T) {
	createMismatched(t, "e2e-crit-operand-create", operandCriterionWorkflow("", mismatchedCriterion, "", ""))
}

func TestCriterionOperandType_AutomatedCascade(t *testing.T) {
	createMismatched(t, "e2e-crit-operand-cascade", operandCriterionWorkflow("", "", mismatchedCriterion, ""))
}

func TestCriterionOperandType_EntityUpdate(t *testing.T) {
	const model = "e2e-crit-operand-update"
	id := createdThen(t, model, operandCriterionWorkflow("", "", mismatchedCriterion, ""))
	assertCriterionMismatch(t, doAuth(t, http.MethodPut, "/api/entity/JSON/"+id, `{"name":"A","amount":20,"status":"new"}`))
	assertUntouched(t, model, id)
}

func TestCriterionOperandType_ManualTransition(t *testing.T) {
	const model = "e2e-crit-operand-manual"
	id := createdThen(t, model, operandCriterionWorkflow("", "", "", mismatchedCriterion))
	assertCriterionMismatch(t, doAuth(t, http.MethodPut, "/api/entity/JSON/"+id+"/approve", `{"name":"A","amount":20,"status":"new"}`))
	assertUntouched(t, model, id)
}

// The transitions query evaluates the criterion that selects the workflow.
func TestCriterionOperandType_TransitionsQuery(t *testing.T) {
	const model = "e2e-crit-operand-transitions"
	id := createdThen(t, model, operandCriterionWorkflow(mismatchedCriterion, "", "", ""))
	assertCriterionMismatch(t, doAuth(t, http.MethodGet, "/api/entity/"+id+"/transitions", ""))
}
