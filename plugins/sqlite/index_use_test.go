package sqlite_test

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// TestIndexUse_DocumentedExpressions: an index an operator creates on an
// expression the help documents, after the shipped prefix, serves the
// condition or sort it is documented for,
// and a database file with an index over one of the plugin's functions is
// written and read through the plugin's connections, every one of which
// registers the function. A connection without it cannot write the table.
func TestIndexUse_DocumentedExpressions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index-use.db")
	open := func(t *testing.T) *sqlite.StoreFactory {
		t.Helper()
		f, err := sqlite.NewStoreFactoryForTest(context.Background(), path)
		if err != nil {
			t.Fatalf("open the database: %v", err)
		}
		return f
	}
	factory := open(t)
	tenant := "index-use"
	ctx := testCtx(tenant)
	ref := spi.ModelRef{EntityName: "index-use", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, factory, ctx, ref)

	// The indexes exist before the entities are written, so every write
	// computes their keys on a plugin connection.
	db := sqlite.DBForTest(factory)
	// The documented forms, each after the shipped prefix.
	for _, def := range []string{
		`CREATE INDEX iu_text ON entities (tenant_id, model_name, model_version, json_extract(data, '$.s'))`,
		`CREATE INDEX iu_number ON entities (tenant_id, model_name, model_version, CAST(json_extract(data, '$.n') AS REAL))`,
		`CREATE INDEX iu_number_len ON entities (tenant_id, model_name, model_version, length(data -> '$.n'))`,
		`CREATE INDEX iu_number_key ON entities (tenant_id, model_name, model_version, cyoda_number_order(data -> '$.n'))`,
		`CREATE INDEX iu_date ON entities (tenant_id, model_name, model_version, cyoda_date_key(data -> '$.d', 'LOCAL_DATE'))`,
	} {
		if _, err := db.Exec(def); err != nil {
			t.Fatalf("%s: %v", def, err)
		}
	}
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	// The model searched, and another as large, so the prefix selects. With
	// one model holding every row and statistics that say so, SQLite may read
	// the whole table and sort it rather than read the key's index in order.
	other := spi.ModelRef{EntityName: "index-use-other", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, factory, ctx, other)
	const n = 2000
	start := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	entities := func(model spi.ModelRef, prefix string) iter.Seq[*spi.Entity] {
		return func(yield func(*spi.Entity) bool) {
			for i := range n {
				data := fmt.Sprintf(`{"s":"s-%05d","n":%d,"d":%q}`, i, i, start.AddDate(0, 0, i).Format(time.DateOnly))
				if !yield(&spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("%s%d", prefix, i), ModelRef: model}, Data: []byte(data)}) {
					return
				}
			}
		}
	}
	for model, prefix := range map[spi.ModelRef]string{ref: "iu-", other: "other-"} {
		if _, err := store.SaveAll(ctx, entities(model, prefix)); err != nil {
			t.Fatalf("SaveAll with the indexes present: %v", err)
		}
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	if err := factory.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The file opened again: every connection loads a schema with the
	// indexes. A connection that loaded the schema before they were created
	// explains a statement over its old schema, though it executes the
	// statement over the new one.
	factory = open(t)
	t.Cleanup(func() { factory.Close() })
	store, err = factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	// A write replaces an indexed row on a connection of the opened file.
	if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: "iu-0", ModelRef: ref}, Data: []byte(`{"s":"s-x","n":-1,"d":"1999-12-31"}`)}); err != nil {
		t.Fatalf("Save over an indexed row: %v", err)
	}

	by := func(path string, kind spi.OrderKind, typ spi.DataType, desc bool) []spi.OrderSpec {
		return []spi.OrderSpec{{Path: path, Source: spi.SourceData, Kind: kind, Type: typ, Desc: desc}}
	}
	eq := func(path string, v any, typ spi.DataType) spi.Filter {
		return spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: path, Value: v, Declared: []spi.DataType{typ}}
	}
	for _, c := range []struct {
		name    string
		filter  spi.Filter
		order   []spi.OrderSpec
		indexes []string
	}{
		{"String EQUALS", eq("s", "s-01234", spi.String), nil, []string{"iu_text"}},
		{"numeric EQUALS", eq("n", json.Number("1234"), spi.Integer), nil, []string{"iu_number", "iu_number_len"}},
		{"numeric range", spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "n",
			Values: []any{json.Number("100"), json.Number("120")}, Declared: []spi.DataType{spi.Integer}}, nil, []string{"iu_number", "iu_number_len"}},
		{"date range", spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "d",
			Values: []any{"2002-01-01", "2002-01-10"}, Declared: []spi.DataType{spi.LocalDate}}, nil, []string{"iu_date"}},
		{"numeric sort ascending", spi.Filter{}, by("n", spi.OrderNumeric, 0, false), []string{"iu_number_key"}},
		{"numeric sort descending", spi.Filter{}, by("n", spi.OrderNumeric, 0, true), []string{"iu_number_key"}},
		{"date sort ascending", spi.Filter{}, by("d", spi.OrderTemporal, spi.LocalDate, false), []string{"iu_date"}},
		{"date sort descending", spi.Filter{}, by("d", spi.OrderTemporal, spi.LocalDate, true), []string{"iu_date"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts := spi.SearchOptions{ModelName: ref.EntityName, ModelVersion: ref.ModelVersion, OrderBy: c.order, Limit: 10}
			query, args, err := sqlite.CommittedSearchQueryForTest(factory, spi.TenantID(tenant), c.filter, opts)
			if err != nil {
				t.Fatalf("statement: %v", err)
			}
			// The plan on the connection a search runs on.
			plan := explainQueryPlan(t, sqlite.ReadDBForTest(factory), query, args...)
			for _, ix := range c.indexes {
				if !strings.Contains(plan, "INDEX "+ix+" ") {
					t.Errorf("the plan does not use %s:\n%s\n%s", ix, query, plan)
				}
			}
			// A sort the index serves sorts only within equal keys.
			if c.order != nil && strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
				t.Errorf("the plan sorts every row:\n%s\n%s", query, plan)
			}
			// The search runs on a reader connection with the indexes.
			opts.Limit = n + 1
			got, err := store.Search(ctx, c.filter, opts)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if len(got) == 0 {
				t.Errorf("Search found nothing")
			}
		})
	}

	t.Run("control: a connection without the function cannot write", func(t *testing.T) {
		plain, err := driver.Open("file:" + path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer plain.Close()
		// The driver panics when the error's offset, here into the index
		// definition, lies beyond the statement's text: the statement is
		// longer than that offset.
		_, err = plain.Exec(`UPDATE entities SET data = jsonb_set(data, '$.n', 7) WHERE tenant_id = 'index-use' AND entity_id = 'iu-1'`)
		if err == nil || !strings.Contains(err.Error(), "unknown function: cyoda_number_order") {
			t.Fatalf("write without the function: %v; want unknown function cyoda_number_order", err)
		}
	})
}
