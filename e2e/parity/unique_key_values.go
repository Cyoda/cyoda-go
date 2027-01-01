package parity

// Values of a unique key that hold a date or time. A key compares such a value
// as the date or time it is, under the types the key's field records: two
// spellings of one instant are one value. A write that would add a date or
// time type to a key field is refused, so the values already claimed never
// change their meaning.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// RunUniqueKey_DateSpellingsCollide: on a key over a ZONED_DATE_TIME field,
// a second entity holding the same instant in another spelling is a
// duplicate, 409 UNIQUE_VIOLATION; a different instant is created.
func RunUniqueKey_DateSpellingsCollide(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const model = "ukv-date-spellings"
	uksSetupModel(t, c, model, `{"d":"2024-01-01T00:00:00Z"}`,
		`{"uniqueKeys":[{"id":"d-key","fields":["$.d"]}]}`)

	if _, err := c.CreateEntity(t, model, 1, `{"d":"2024-01-01T00:00:00Z"}`); err != nil {
		t.Fatalf("first create: %v", err)
	}
	status, raw, err := c.CreateEntityRaw(t, model, 1, `{"d":"2024-01-01T01:00:00+01:00"}`)
	if err != nil {
		t.Fatalf("CreateEntityRaw transport error: %v", err)
	}
	if status != http.StatusConflict {
		t.Fatalf("same instant, other spelling: expected 409, got %d: %s", status, string(raw))
	}
	ukAssertErrCode(t, raw, "UNIQUE_VIOLATION")

	if _, err := c.CreateEntity(t, model, 1, `{"d":"2024-01-01T00:00:00+01:00"}`); err != nil {
		t.Fatalf("another instant: %v", err)
	}
}

// RunUniqueKey_DateTypeAddedRefused: a write whose value would add a date or
// time type to a key field (ZONED_DATE_TIME to a LOCAL_DATE field, under
// change level TYPE) is refused, 422 INVALID_UNIQUE_KEY_DEFINITION, and the
// model's schema stays as it was.
func RunUniqueKey_DateTypeAddedRefused(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const model = "ukv-date-type-added"
	uksSetupModel(t, c, model, `{"d":"2024-01-01"}`,
		`{"uniqueKeys":[{"id":"d-key","fields":["$.d"]}]}`)
	if err := c.SetChangeLevel(t, model, 1, "TYPE"); err != nil {
		t.Fatalf("SetChangeLevel: %v", err)
	}
	before := ukvExportedSchema(t, c, model)

	status, raw, err := c.CreateEntityRaw(t, model, 1, `{"d":"2024-01-01T00:00:00Z"}`)
	if err != nil {
		t.Fatalf("CreateEntityRaw transport error: %v", err)
	}
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("date type added to a key field: expected 422, got %d: %s", status, string(raw))
	}
	ukAssertErrCode(t, raw, "INVALID_UNIQUE_KEY_DEFINITION")

	if after := ukvExportedSchema(t, c, model); !bytes.Equal(before, after) {
		t.Errorf("the schema changed\n before: %s\n after:  %s", before, after)
	}
}

// ukvExportedSchema is the "model" member of the SIMPLE_VIEW export of model
// version 1.
func ukvExportedSchema(t *testing.T, c *client.Client, model string) json.RawMessage {
	t.Helper()
	raw, err := c.ExportModel(t, "SIMPLE_VIEW", model, 1)
	if err != nil {
		t.Fatalf("ExportModel: %v", err)
	}
	var export map[string]json.RawMessage
	if err := json.Unmarshal(raw, &export); err != nil {
		t.Fatalf("decode export: %v; body: %s", err, raw)
	}
	schema, ok := export["model"]
	if !ok {
		t.Fatalf("export has no model member: %s", raw)
	}
	return schema
}
