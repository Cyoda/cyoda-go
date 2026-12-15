package e2e_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// search_operand_type_test.go — an operand must have a type the field
// declares, and the operator must apply to that type. Anything else is
// 400 CONDITION_TYPE_MISMATCH on every surface that takes a condition; it is
// never converted and never answered with an empty result.

// operandTypeDoc declares one field of each kind the tests below name.
const operandTypeDoc = `{"i":7,"b":true,"s":"x","day":"2024-01-02","ts":"2024-01-01T00:00:00Z","n":null,"o":{"k":1}}`

// conditionSurfaces are the requests that take a condition.
var conditionSurfaces = []struct{ name, method, path, body string }{
	{"direct search", http.MethodPost, "/api/search/direct/%s/1", `%s`},
	{"async search submit", http.MethodPost, "/api/search/async/%s/1", `%s`},
	{"conditional delete", http.MethodDelete, "/api/entity/%s/1", `%s`},
	{"grouped statistics", http.MethodPost, "/api/entity/stats/%s/1/query", `{"groupBy":["state"],"condition":%s}`},
}

// assertRefusedEverywhere sends the condition to every surface and asserts
// 400 with code and a detail that contains each of the given texts.
func assertRefusedEverywhere(t *testing.T, model, condition, code string, detail ...string) {
	t.Helper()
	for _, s := range conditionSurfaces {
		resp := doAuth(t, s.method, fmt.Sprintf(s.path, model), fmt.Sprintf(s.body, condition))
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusBadRequest || problemErrorCode(body) != code {
			t.Errorf("%s %s: status %d, want 400 %s; body: %s", s.name, condition, resp.StatusCode, code, body)
			continue
		}
		for _, d := range detail {
			if !strings.Contains(body, d) {
				t.Errorf("%s %s: the answer does not name %q: %s", s.name, condition, d, body)
			}
		}
	}
}

// TestOperandType_QuotedNumberRefused: "7" is text and the field holds numbers.
// The delete removes nothing.
func TestOperandType_QuotedNumberRefused(t *testing.T) {
	const model = "e2e-operand-quoted-number"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, operandTypeDoc)
	assertRefusedEverywhere(t, model, boundaryCond("$.i", "EQUALS", `"7"`), "CONDITION_TYPE_MISMATCH", "$.i", "EQUALS", "INTEGER")
	assertDirectSearch(t, model, boundaryCond("$.i", "EQUALS", `7`), ids[0])
}

// TestOperandType_DataFields: one refused condition per operand kind and per
// operator family that does not apply, next to the accepted spelling.
func TestOperandType_DataFields(t *testing.T) {
	const model = "e2e-operand-data-fields"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, operandTypeDoc)

	for _, tc := range []struct{ name, path, op, value string }{
		{"number on text", "$.s", "EQUALS", `7`},
		{"boolean on text", "$.s", "EQUALS", `true`},
		{"quoted boolean", "$.b", "EQUALS", `"true"`},
		{"ordering on a boolean", "$.b", "GREATER_THAN", `false`},
		{"text operator on a number", "$.i", "CONTAINS", `"7"`},
		{"text operator on a date", "$.day", "STARTS_WITH", `"2024"`},
		{"year on a date", "$.day", "GREATER_THAN", `"2023"`},
		{"date-time on a date", "$.day", "EQUALS", `"2024-01-02T00:00:00Z"`},
		{"date on a date-time", "$.ts", "GREATER_THAN", `"2023-01-01"`},
		{"date-time without offset on one with offset", "$.ts", "EQUALS", `"2024-01-01T00:00:00"`},
		{"range bounds of two kinds", "$.i", "BETWEEN", `[1,"9"]`},
		{"field that holds only null", "$.n", "EQUALS", `7`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertRefusedEverywhere(t, model, boundaryCond(tc.path, tc.op, tc.value), "CONDITION_TYPE_MISMATCH", tc.path, tc.op)
		})
	}

	for _, tc := range []struct{ name, path, op, value string }{
		{"number", "$.i", "BETWEEN_INCLUSIVE", `[7.0, 9]`},
		{"boolean", "$.b", "EQUALS", `true`},
		{"text", "$.s", "STARTS_WITH", `"x"`},
		{"date", "$.day", "GREATER_THAN", `"2024-01-01"`},
		{"date-time, another offset", "$.ts", "EQUALS", `"2024-01-01T02:00:00+02:00"`},
		{"presence of a field that holds only null", "$.n", "IS_NULL", `null`},
	} {
		t.Run("accepted/"+tc.name, func(t *testing.T) {
			assertDirectSearch(t, model, boundaryCond(tc.path, tc.op, tc.value), ids[0])
		})
	}
}

// TestOperandType_PathsWithoutValues: a path that is not in the model, or that
// names a container, is a fault of the path, not of the operand.
func TestOperandType_PathsWithoutValues(t *testing.T) {
	const model = "e2e-operand-paths"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, operandTypeDoc)
	assertRefusedEverywhere(t, model, boundaryCond("$.absent", "EQUALS", `7`), "INVALID_FIELD_PATH", "$.absent")
	assertRefusedEverywhere(t, model, boundaryCond("$.absent", "IS_NULL", `null`), "INVALID_FIELD_PATH", "$.absent")
	assertRefusedEverywhere(t, model, boundaryCond("$.o", "EQUALS", `7`), "INVALID_FIELD_PATH", "$.o")
	assertDirectSearch(t, model, boundaryCond("$.o", "NOT_NULL", `null`), ids[0])
}

// TestOperandType_BuiltInFields: each built-in field has one type. The refusal
// names the field as the client sent it, an alias included.
func TestOperandType_BuiltInFields(t *testing.T) {
	const model = "e2e-operand-meta"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, operandTypeDoc)
	meta := func(field, op, value string) string {
		return fmt.Sprintf(`{"type":"lifecycle","field":%q,"operatorType":%q,"value":%s}`, field, op, value)
	}
	for _, tc := range []struct{ field, op, value string }{
		{"state", "EQUALS", `5`},
		{"previousTransition", "EQUALS", `5`},
		{"id", "STARTS_WITH", `"ab"`},
		{"id", "GREATER_THAN", `"` + ids[0] + `"`},
		{"transactionId", "EQUALS", `"not-a-uuid"`},
		{"creationDate", "LESS_THAN", `"2024"`},
		{"creationDate", "LESS_THAN", `"2024-01-01"`},
		{"creationDate", "LESS_THAN", `"2024-01-01T00:00:00"`},
		{"lastUpdateTime", "CONTAINS", `"2024"`},
	} {
		t.Run(tc.field+" "+tc.op+" "+tc.value, func(t *testing.T) {
			assertRefusedEverywhere(t, model, meta(tc.field, tc.op, tc.value), "CONDITION_TYPE_MISMATCH", tc.field, tc.op)
		})
	}

	assertDirectSearch(t, model, meta("state", "EQUALS", `"CREATED"`), ids[0])
	assertDirectSearch(t, model, meta("id", "EQUALS", `"`+strings.ToUpper(ids[0])+`"`), ids[0])
	assertDirectSearch(t, model, meta("creationDate", "GREATER_THAN", `"2024-01-01T00:00:00Z"`), ids[0])
	assertDirectSearch(t, model, meta("transactionId", "IS_NULL", `null`))
	assertDirectSearch(t, model, meta("transactionId", "NOT_NULL", `null`), ids[0])
}
