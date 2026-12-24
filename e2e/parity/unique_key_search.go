package parity

// Searches whose EQUALS conditions cover a unique key. A backend may find the
// candidate rows of such a search through the key's claims instead of
// scanning the model; either way the search returns exactly the entities the
// conditions match. These scenarios pin that result on every backend: the
// holder is found by its value, by another spelling of the same date, and by
// a fully covered composite key, and a search covering only part of a
// composite key returns the same rows a scan would.

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// uksSetupModel imports a model from sample, declares keysJSON as its unique
// keys, locks it and imports a workflow so entities can be created.
func uksSetupModel(t *testing.T, c *client.Client, model, sample, keysJSON string) {
	t.Helper()
	if err := c.ImportModel(t, model, 1, sample); err != nil {
		t.Fatalf("ImportModel: %v", err)
	}
	status, raw := ukCapabilityGateOrSkip(t, c, model, 1, keysJSON)
	if status != http.StatusOK {
		t.Fatalf("SetUniqueKeys on unlocked model: expected 200, got %d: %s", status, string(raw))
	}
	if err := c.LockModel(t, model, 1); err != nil {
		t.Fatalf("LockModel: %v", err)
	}
	if err := c.ImportWorkflow(t, model, 1, ukSimpleWorkflow); err != nil {
		t.Fatalf("ImportWorkflow: %v", err)
	}
}

// uksEq is an EQUALS condition on the data path; value is a JSON literal.
func uksEq(path, value string) string {
	return fmt.Sprintf(`{"type":"simple","jsonPath":%q,"operatorType":"EQUALS","value":%s}`, path, value)
}

// uksAnd is an AND group of conds.
func uksAnd(conds ...string) string {
	out := `{"type":"group","operator":"AND","conditions":[`
	for i, c := range conds {
		if i > 0 {
			out += ","
		}
		out += c
	}
	return out + "]}"
}

// uksRequireSearch fails the test unless a direct search for cond finds
// exactly want.
func uksRequireSearch(t *testing.T, c *client.Client, model, label, cond string, want ...string) {
	t.Helper()
	results, err := c.SyncSearch(t, model, 1, cond)
	if err != nil {
		t.Fatalf("[%s] SyncSearch: %v", label, err)
	}
	assertResultIDSet(t, label, results, want)
}

// RunUniqueKeySearch_ByValue: a search for a key's value finds its holder;
// after the value moves to another entity, the new holder only; after the
// holder is deleted, nothing.
func RunUniqueKeySearch_ByValue(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const model = "uks-by-value"
	uksSetupModel(t, c, model, ukSampleJSON, `{"uniqueKeys":[{"id":"name-key","fields":["$.name"]}]}`)

	a, err := c.CreateEntity(t, model, 1, `{"name":"Ann","amount":1,"status":"draft"}`)
	if err != nil {
		t.Fatalf("create a: %v", err)
	}
	b, err := c.CreateEntity(t, model, 1, `{"name":"Bob","amount":2,"status":"draft"}`)
	if err != nil {
		t.Fatalf("create b: %v", err)
	}
	cond := uksEq("$.name", `"Ann"`)
	uksRequireSearch(t, c, model, "holder", cond, a.String())
	uksRequireSearch(t, c, model, "other value", uksEq("$.name", `"Bob"`), b.String())
	uksRequireSearch(t, c, model, "no holder", uksEq("$.name", `"Cid"`))

	if err := c.UpdateEntityData(t, a, `{"name":"Ada","amount":1,"status":"draft"}`); err != nil {
		t.Fatalf("move a off the value: %v", err)
	}
	if err := c.UpdateEntityData(t, b, `{"name":"Ann","amount":2,"status":"draft"}`); err != nil {
		t.Fatalf("move the value to b: %v", err)
	}
	uksRequireSearch(t, c, model, "after the move", cond, b.String())

	if err := c.DeleteEntity(t, b); err != nil {
		t.Fatalf("delete b: %v", err)
	}
	uksRequireSearch(t, c, model, "after the delete", cond)
}

// RunUniqueKeySearch_DateSpelling: a key over a ZONED_DATE_TIME field
// compares instants, so its holder is found by another spelling of the same
// instant, and not by a different instant.
func RunUniqueKeySearch_DateSpelling(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const model = "uks-date-spelling"
	uksSetupModel(t, c, model, `{"name":"x","d":"2024-01-01T00:00:00Z"}`,
		`{"uniqueKeys":[{"id":"d-key","fields":["$.d"]}]}`)

	a, err := c.CreateEntity(t, model, 1, `{"name":"a","d":"2024-01-01T00:00:00Z"}`)
	if err != nil {
		t.Fatalf("create a: %v", err)
	}
	if _, err := c.CreateEntity(t, model, 1, `{"name":"b","d":"2024-01-02T00:00:00Z"}`); err != nil {
		t.Fatalf("create b: %v", err)
	}
	uksRequireSearch(t, c, model, "stored spelling", uksEq("$.d", `"2024-01-01T00:00:00Z"`), a.String())
	uksRequireSearch(t, c, model, "other spelling", uksEq("$.d", `"2024-01-01T01:00:00+01:00"`), a.String())
	uksRequireSearch(t, c, model, "other instant", uksEq("$.d", `"2024-01-01T00:00:00+01:00"`))
}

// RunUniqueKeySearch_Composite: a search covering every field of a composite
// key finds its holder only; one covering part of the key finds every entity
// matching that part.
func RunUniqueKeySearch_Composite(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const model = "uks-composite"
	uksSetupModel(t, c, model, ukSampleJSON,
		`{"uniqueKeys":[{"id":"name-amount","fields":["$.name","$.amount"]}]}`)

	ids := map[string]string{}
	for label, payload := range map[string]string{
		"alice-100": `{"name":"Alice","amount":100,"status":"draft"}`,
		"alice-200": `{"name":"Alice","amount":200,"status":"draft"}`,
		"bob-100":   `{"name":"Bob","amount":100,"status":"draft"}`,
	} {
		id, err := c.CreateEntity(t, model, 1, payload)
		if err != nil {
			t.Fatalf("create %s: %v", label, err)
		}
		ids[label] = id.String()
	}

	uksRequireSearch(t, c, model, "covered",
		uksAnd(uksEq("$.name", `"Alice"`), uksEq("$.amount", `100`)), ids["alice-100"])
	uksRequireSearch(t, c, model, "covered, with another condition",
		uksAnd(uksEq("$.name", `"Alice"`), uksEq("$.amount", `100`), uksEq("$.status", `"done"`)))
	uksRequireSearch(t, c, model, "partial",
		uksAnd(uksEq("$.name", `"Alice"`)), ids["alice-100"], ids["alice-200"])
	uksRequireSearch(t, c, model, "partial, one leaf",
		uksEq("$.amount", `100`), ids["alice-100"], ids["bob-100"])
}
