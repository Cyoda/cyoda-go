package postgres

import (
	"encoding/json"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// The residual evaluator sees the entity's domain data and its metadata
// apart, as every other backend's evaluator does. A data-source condition on
// "_meta.state" reads the entity's own "_meta" field; it never reads the
// entity's workflow state, which only a SourceMeta condition reaches.
func TestEvalPostFilter_DataPathUnderMetaReadsTheData(t *testing.T) {
	ent := &spi.Entity{
		Data: json.RawMessage(`{"_meta":{"state":"mine"},"status":"OPEN"}`),
		Meta: spi.EntityMeta{
			ID:       "e1",
			TenantID: "t1",
			ModelRef: spi.ModelRef{EntityName: "Order", ModelVersion: "1"},
			State:    "active",
		},
	}

	match := func(f spi.Filter) bool {
		t.Helper()
		pf, err := spi.Prepare(f)
		if err != nil {
			t.Fatalf("spi.Prepare: %v", err)
		}
		return evalPostFilter(pf, ent)
	}
	eq := func(source spi.FieldSource, path, value string) spi.Filter {
		return spi.Filter{Op: spi.FilterEq, Path: path, Source: source, Value: value,
			Declared: []spi.DataType{spi.String}}
	}

	if !match(eq(spi.SourceData, "_meta.state", "mine")) {
		t.Error("a data-source condition on _meta.state did not match the entity's own _meta field")
	}
	if match(eq(spi.SourceData, "_meta.state", "active")) {
		t.Error("a data-source condition on _meta.state matched the entity's workflow state")
	}
	if !match(eq(spi.SourceData, "status", "OPEN")) {
		t.Error("domain data condition failed to match")
	}
	// Declared mirrors what lifecycleToFilter stamps on a non-temporal meta
	// leaf; without it the comparison expands into no declared type.
	if !match(eq(spi.SourceMeta, "state", "active")) {
		t.Error("SourceMeta condition on state failed to match")
	}
}
