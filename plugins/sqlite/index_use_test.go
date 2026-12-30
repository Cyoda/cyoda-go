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
// expression the help documents, after the shipped prefix and with the
// statement's live-row term as its predicate, serves the condition or sort it
// is documented for, and a database file with an index over one of the
// plugin's functions is written and read through the plugin's connections,
// every one of which registers the function. A connection without it cannot
// write the table.
//
// The file is the one where the planner is hardest to win: one model holds
// every row, so the prefix selects them all, several operator indexes exist,
// and ANALYZE has run. With every operator index here but without the
// predicate, SQLite reads the whole table and sorts it for the numeric sort,
// in both directions, instead of reading iu_number_key in order (the date
// sorts and the conditions are still served). With the predicate the index
// matches the statement's deleted = 0 term, and a selective
// condition on another index still wins over it. SQLite matches a partial
// index to each term of an OR by that term alone, so the statement repeats
// deleted = 0 in every OR term it renders: in the numeric condition, whose
// two terms are served by two indexes, and in an OR of conditions.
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
	// The documented forms: the shipped prefix, the expression, and the
	// statement's live-row term.
	for _, ix := range []struct{ name, expr string }{
		{"iu_text", `json_extract(data, '$.s')`},
		{"iu_bool", `json_extract(data, '$.b')`},
		{"iu_number", `CAST(json_extract(data, '$.n') AS REAL)`},
		{"iu_number_len", `length(data -> '$.n')`},
		{"iu_number_key", `cyoda_number_order(data -> '$.n')`},
		{"iu_text_key", `cyoda_string_key(data -> '$.s') COLLATE BINARY`},
		{"iu_bool_key", `cyoda_bool_key(data -> '$.b')`},
		{"iu_date", `cyoda_date_key(data -> '$.d', 'LOCAL_DATE')`},
	} {
		def := fmt.Sprintf(`CREATE INDEX %s ON entities (tenant_id, model_name, model_version, %s) WHERE deleted = 0`, ix.name, ix.expr)
		if _, err := db.Exec(def); err != nil {
			t.Fatalf("%s: %v", def, err)
		}
	}
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	// One model holds every row; one entity in a hundred is in state rare.
	const n = 2000
	start := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	entities := func(yield func(*spi.Entity) bool) {
		for i := range n {
			data := fmt.Sprintf(`{"s":"s-%05d","n":%d,"d":%q,"b":%t}`, i, i, start.AddDate(0, 0, i).Format(time.DateOnly), i%1000 == 0)
			state := "common"
			if i%100 == 0 {
				state = "rare"
			}
			if !yield(&spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("iu-%d", i), ModelRef: ref, State: state}, Data: []byte(data)}) {
				return
			}
		}
	}
	if _, err := store.SaveAll(ctx, iter.Seq[*spi.Entity](entities)); err != nil {
		t.Fatalf("SaveAll with the indexes present: %v", err)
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
	rare := spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "state", Value: "rare"}
	for _, c := range []struct {
		name    string
		filter  spi.Filter
		order   []spi.OrderSpec
		indexes []string
	}{
		{"String EQUALS", eq("s", "s-01234", spi.String), nil, []string{"iu_text"}},
		{"Boolean EQUALS", eq("b", true, spi.Boolean), nil, []string{"iu_bool"}},
		{"date EQUALS", eq("d", "2002-01-05", spi.LocalDate), nil, []string{"iu_date"}},
		{"numeric EQUALS", eq("n", json.Number("1234"), spi.Integer), nil, []string{"iu_number", "iu_number_len"}},
		{"numeric range", spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "n",
			Values: []any{json.Number("100"), json.Number("120")}, Declared: []spi.DataType{spi.Integer}}, nil, []string{"iu_number", "iu_number_len"}},
		{"String EQUALS or date EQUALS", spi.Filter{Op: spi.FilterOr, Children: []spi.Filter{
			eq("s", "s-01234", spi.String), eq("d", "2002-01-05", spi.LocalDate)}}, nil, []string{"iu_text", "iu_date"}},
		{"date range", spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "d",
			Values: []any{"2002-01-01", "2002-01-10"}, Declared: []spi.DataType{spi.LocalDate}}, nil, []string{"iu_date"}},
		{"numeric sort ascending", spi.Filter{}, by("n", spi.OrderNumeric, 0, false), []string{"iu_number_key"}},
		{"numeric sort descending", spi.Filter{}, by("n", spi.OrderNumeric, 0, true), []string{"iu_number_key"}},
		{"text sort ascending", spi.Filter{}, by("s", spi.OrderText, 0, false), []string{"iu_text_key"}},
		{"text sort descending", spi.Filter{}, by("s", spi.OrderText, 0, true), []string{"iu_text_key"}},
		{"boolean sort ascending", spi.Filter{}, by("b", spi.OrderBool, 0, false), []string{"iu_bool_key"}},
		{"boolean sort descending", spi.Filter{}, by("b", spi.OrderBool, 0, true), []string{"iu_bool_key"}},
		{"date sort ascending", spi.Filter{}, by("d", spi.OrderTemporal, spi.LocalDate, false), []string{"iu_date"}},
		{"date sort descending", spi.Filter{}, by("d", spi.OrderTemporal, spi.LocalDate, true), []string{"iu_date"}},
		// A selective condition on the state index still wins over the sort
		// key's index: the predicate makes that index usable, not forced.
		{"rare state, numeric sort", rare, by("n", spi.OrderNumeric, 0, false), []string{"idx_entities_state"}},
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
				// A condition searches the index on more than the prefix:
				// the indexed expression (or, for the state index, the state).
				used := "INDEX " + ix + " ("
				if c.filter.Op != "" {
					used += "tenant_id=? AND model_name=? AND model_version=? AND "
				}
				if !strings.Contains(plan, used) {
					t.Errorf("the plan does not search %s as %q:\n%s\n%s", ix, used, query, plan)
				}
			}
			// A sort the index serves sorts only within equal keys.
			if c.order != nil && c.filter.Op == "" && strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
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

	// At an instant, and so inside a transaction, the same indexes serve a
	// condition on the entities unchanged since.
	at := time.Now().Add(time.Hour)
	for _, c := range []struct {
		name    string
		filter  spi.Filter
		indexes []string
	}{
		{"String EQUALS", eq("s", "s-01234", spi.String), []string{"iu_text"}},
		{"numeric EQUALS", eq("n", json.Number("1234"), spi.Integer), []string{"iu_number", "iu_number_len"}},
		{"String EQUALS or date EQUALS", spi.Filter{Op: spi.FilterOr, Children: []spi.Filter{
			eq("s", "s-01234", spi.String), eq("d", "2002-01-05", spi.LocalDate)}}, []string{"iu_text", "iu_date"}},
		{"rare state", rare, []string{"idx_entities_state"}},
	} {
		t.Run("at an instant: "+c.name, func(t *testing.T) {
			opts := spi.SearchOptions{ModelName: ref.EntityName, ModelVersion: ref.ModelVersion, Limit: 100, PointInTime: &at}
			query, args, err := sqlite.CommittedSearchQueryForTest(factory, spi.TenantID(tenant), c.filter, opts)
			if err != nil {
				t.Fatalf("statement: %v", err)
			}
			plan := explainQueryPlan(t, sqlite.ReadDBForTest(factory), query, args...)
			for _, ix := range c.indexes {
				used := "SEARCH entities USING INDEX " + ix + " (tenant_id=? AND model_name=? AND model_version=? AND "
				if !strings.Contains(plan, used) {
					t.Errorf("the plan lacks %q:\n%s\n%s", used, query, plan)
				}
			}
		})
	}

	t.Run("control: a connection without the function cannot write but reads", func(t *testing.T) {
		plain, err := driver.Open("file:" + path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer plain.Close()
		// It still reads the table: a statement that names no such function
		// does not need one, whatever the table's indexes use.
		if _, err := plain.Exec(`SELECT count(*) FROM entities`); err != nil {
			t.Errorf("read without the function: %v", err)
		}
		_, err = plain.Exec(`UPDATE entities SET data = NULL`)
		if err == nil || !strings.Contains(err.Error(), "unknown function: cyoda_number_order") {
			t.Fatalf("write without the function: %v; want unknown function cyoda_number_order", err)
		}
	})
}
