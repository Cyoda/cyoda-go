package parity

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// RunSearchLargeCondition: a condition with 10,000 entries, the most a request
// may have, and one nested 48 deep, of the 50 a request may be, are answered on
// every backend, whatever its database can take in one statement.
func RunSearchLargeCondition(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-large-condition"
	const modelVersion = 1
	setupModelWithWorkflow(t, c, modelName, modelVersion, `{"n":1}`, searchWorkflowJSON)
	for _, doc := range []string{`{"n":9999}`, `{"n":10000}`} {
		if _, err := c.CreateEntity(t, modelName, modelVersion, doc); err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
	}
	group := func(op, entry string, from int) string {
		entries := make([]string, 10_000)
		for i := range entries {
			entries[i] = fmt.Sprintf(entry, from+i)
		}
		return `{"type":"group","operator":"` + op + `","conditions":[` + strings.Join(entries, ",") + `]}`
	}
	const isFirst = `{"type":"simple","jsonPath":"$.n","operatorType":"EQUALS","value":9999}`
	nested := func(operators ...string) string {
		condition := isFirst
		for i := range 48 {
			condition = `{"type":"group","operator":"` + operators[i%len(operators)] + `","conditions":[` + condition + `,` + isFirst + `]}`
		}
		return condition
	}
	// The first entity matches each, the second none.
	for op, condition := range map[string]string{
		"nested OR":         nested("OR"),
		"nested OR and AND": nested("OR", "AND"),
		"OR":                group("OR", `{"type":"simple","jsonPath":"$.n","operatorType":"EQUALS","value":%d}`, 0),
		"AND":               group("AND", `{"type":"simple","jsonPath":"$.n","operatorType":"LESS_THAN","value":%d}`, 10_000),
	} {
		results, err := c.SyncSearch(t, modelName, modelVersion, condition)
		if err != nil {
			t.Errorf("%s: %.300s", op, err.Error())
			continue
		}
		if len(results) != 1 {
			t.Errorf("%s: %d results, want 1", op, len(results))
		}
	}
}
