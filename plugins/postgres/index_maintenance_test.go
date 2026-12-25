package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// TestIndexMaintenance_RebuildAndAnalyze: every documented index can be
// rebuilt and analysed over a field that holds a value of every kind. Since
// PostgreSQL 17 both run their functions under the search path pg_catalog,
// pg_temp, so an indexed function that calls another by an unqualified name
// fails them; the control shows the database under test does that.
func TestIndexMaintenance_RebuildAndAnalyze(t *testing.T) {
	factory, closeFactory, err := openClockFactory(nil)
	if err != nil {
		t.Fatalf("open factory: %v", err)
	}
	t.Cleanup(func() {
		if err := closeFactory(); err != nil {
			t.Errorf("close factory: %v", err)
		}
	})
	tenant := spi.TenantID("index-maintenance")
	mref := spi.ModelRef{EntityName: "index-maintenance", ModelVersion: "1"}
	ctx := ctxWithTenant(tenant)
	lockModels(t, factory, ctx, mref)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	values := []string{
		`5`, `-0`, `2.5e-400`, `1e400`, `-1e400`, `"text"`, `""`, `true`, `false`, `null`,
		`{"x":5}`, `[5]`, `[]`,
		`"2024"`, `"2024-03"`, `"2024-03-15"`, `"10:15:30.123456789"`,
		`"2024-03-15T10:15:30"`, `"2024-03-15T10:15:30+01:00"`, `"2024-03-15T10:15:30Z[Europe/Paris]"`,
	}
	for i, v := range values {
		e := &spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("im-%d", i), ModelRef: mref}, Data: []byte(`{"v":` + v + `}`)}
		if _, err := store.Save(ctx, e); err != nil {
			t.Fatalf("Save %s: %v", v, err)
		}
	}
	if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: "im-absent", ModelRef: mref}, Data: []byte(`{}`)}); err != nil {
		t.Fatalf("Save without the field: %v", err)
	}

	columns := []string{
		`((doc->>'v') COLLATE "C")`,
		`cyoda_jsonb_numeric(doc->'v')`,
		`(doc->'v')`,
	}
	for _, key := range []string{`(cyoda_string_key(doc->'v') COLLATE "C")`, `cyoda_number_order(doc->'v')`, `cyoda_bool_key(doc->'v')`} {
		columns = append(columns, key, key+" DESC NULLS LAST")
	}
	for _, typ := range indexedDateTypes {
		key := fmt.Sprintf(`cyoda_date_key(doc->'v', '%s')`, typ)
		columns = append(columns, key, key+" DESC NULLS LAST")
	}
	pool := postgres.PoolForTest(factory)
	bg := context.Background()
	exec := func(t *testing.T, q string) {
		t.Helper()
		if _, err := pool.Exec(bg, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i, c := range columns {
		exec(t, fmt.Sprintf(`CREATE INDEX im_%d ON entities (tenant_id, model_name, model_version, %s) WHERE NOT deleted`, i, c))
	}
	exec(t, "REINDEX TABLE entities")
	exec(t, "ANALYZE entities")

	t.Run("control: an unqualified call fails the rebuild", func(t *testing.T) {
		exec(t, `CREATE FUNCTION im_probe(v jsonb) RETURNS numeric LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN NULL; END $$`)
		defer exec(t, `DROP FUNCTION im_probe(jsonb)`)
		exec(t, `CREATE INDEX im_probe_ix ON entities (im_probe(doc->'v'))`)
		defer exec(t, `DROP INDEX im_probe_ix`)
		exec(t, `CREATE OR REPLACE FUNCTION im_probe(v jsonb) RETURNS numeric LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN cyoda_jsonb_numeric(v); END $$`)
		_, err := pool.Exec(bg, "REINDEX INDEX im_probe_ix")
		if err == nil || !strings.Contains(err.Error(), "cyoda_jsonb_numeric") {
			t.Fatalf("REINDEX over a function that calls another by an unqualified name: %v; want it to fail naming cyoda_jsonb_numeric", err)
		}
	})
}
