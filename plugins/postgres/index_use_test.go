package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// copyEntityRows inserts n copies of the entities row of tenant with id src,
// row i (from 1) with the id idExpr and the document docExpr, both SQL over i.
// One statement writes them all; the plugin wrote the row they copy.
func copyEntityRows(t *testing.T, pool *pgxpool.Pool, tenant spi.TenantID, src string, n int, idExpr, docExpr string) {
	t.Helper()
	bg := context.Background()
	var cols []string
	rows, err := pool.Query(bg, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'entities' AND is_generated = 'NEVER'
		ORDER BY ordinal_position`)
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("columns: %v", err)
	}
	selects := make([]string, len(cols))
	for i, c := range cols {
		switch c {
		case "entity_id":
			selects[i] = idExpr
		case "doc":
			selects[i] = docExpr
		default:
			selects[i] = c
		}
	}
	q := fmt.Sprintf(`INSERT INTO entities (%s) SELECT %s FROM entities, generate_series(1, %d) i WHERE tenant_id = $1 AND entity_id = $2`,
		strings.Join(cols, ", "), strings.Join(selects, ", "), n)
	if _, err := pool.Exec(bg, q, string(tenant), src); err != nil {
		t.Fatalf("copy entities: %v", err)
	}
}

// explainCached is the plan of the statement query as the plugin runs it:
// through pgx's statement cache, which prepares it on the connection. It runs
// the statement runs times, finds the statement pgx prepared, and explains
// the next execution of it with args: after five, PostgreSQL may have
// switched the statement to its generic plan, and under plan_cache_mode =
// force_generic_plan it has.
func explainCached(t *testing.T, conn *pgx.Conn, query string, args []any, runs int) string {
	t.Helper()
	bg := context.Background()
	for range runs {
		rows, err := conn.Query(bg, query, args...)
		if err != nil {
			t.Fatalf("run the statement: %v", err)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("run the statement: %v", err)
		}
	}
	var name string
	var types []uint32
	if err := conn.QueryRow(bg, `SELECT name, parameter_types::oid[] FROM pg_prepared_statements WHERE statement = $1`, query).Scan(&name, &types); err != nil {
		t.Fatalf("the statement pgx prepared: %v", err)
	}
	if len(types) != len(args) {
		t.Fatalf("the statement takes %d parameters, given %d", len(types), len(args))
	}
	literals := make([]string, len(args))
	for i, a := range args {
		text, err := conn.TypeMap().Encode(types[i], pgtype.TextFormatCode, a, nil)
		if err != nil {
			t.Fatalf("encode parameter %d: %v", i+1, err)
		}
		var typ string
		if err := conn.QueryRow(bg, `SELECT format_type($1, NULL)`, types[i]).Scan(&typ); err != nil {
			t.Fatalf("type of parameter %d: %v", i+1, err)
		}
		literals[i] = "'" + strings.ReplaceAll(string(text), "'", "''") + "'::" + typ
	}
	var plan string
	if err := conn.QueryRow(bg, fmt.Sprintf(`EXPLAIN (FORMAT JSON) EXECUTE %s(%s)`, pgx.Identifier{name}.Sanitize(), strings.Join(literals, ", "))).Scan(&plan); err != nil {
		t.Fatalf("EXPLAIN EXECUTE: %v", err)
	}
	return plan
}

// TestIndexUse_DocumentedExpressions: an index an operator creates on a
// documented expression, after the shipped prefix, is recognised by the
// plugin and chosen by the planner for every use it serves: EQUALS, a range
// with one bound or two, STARTS_WITH, and a sort in either direction, which
// it serves without sorting every row. The statement runs through pgx's
// statement cache more often than PostgreSQL plans it afresh before it may
// switch to the generic plan, and the plan of the next execution reads the
// index. The generic plan, forced, reads it too for every use but a range
// with one bound, whose selectivity a plan without the bound cannot know.
func TestIndexUse_DocumentedExpressions(t *testing.T) {
	factory, closeFactory, err := openClockFactory(nil)
	if err != nil {
		t.Fatalf("open factory: %v", err)
	}
	t.Cleanup(func() {
		if err := closeFactory(); err != nil {
			t.Errorf("close factory: %v", err)
		}
	})
	const n = 20000
	tenant := spi.TenantID("index-use")
	mref := spi.ModelRef{EntityName: "index-use", ModelVersion: "1"}
	ctx := ctxWithTenant(tenant)
	lockModels(t, factory, ctx, mref)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: "iu-0", ModelRef: mref},
		Data: []byte(`{"s":"s-00000","n":0,"b":false,"d":"2000-01-01"}`)}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	pool := postgres.PoolForTest(factory)
	// A text, a number, a boolean true on one row in a thousand, and a date
	// per row.
	copyEntityRows(t, pool, tenant, "iu-0", n-1, `'iu-' || i`, `jsonb_build_object(
		's', 's-' || lpad(i::text, 5, '0'),
		'n', i,
		'b', i % 1000 = 0,
		'd', to_char(date '2000-01-01' + i, 'YYYY-MM-DD'))`)

	// Every documented index, after the shipped prefix.
	indexes := []struct{ name, column string }{
		{"iu_text", `((doc->>'s') COLLATE "C")`},
		{"iu_text_key", `(cyoda_string_key(doc->'s') COLLATE "C")`},
		{"iu_text_desc", `(cyoda_string_key(doc->'s') COLLATE "C") DESC NULLS LAST`},
		{"iu_number", `cyoda_jsonb_numeric(doc->'n')`},
		{"iu_number_key", `cyoda_number_order(doc->'n')`},
		{"iu_number_desc", `cyoda_number_order(doc->'n') DESC NULLS LAST`},
		{"iu_bool", `(doc->'b')`},
		{"iu_bool_key", `cyoda_bool_key(doc->'b')`},
		{"iu_bool_desc", `cyoda_bool_key(doc->'b') DESC NULLS LAST`},
		{"iu_date", `cyoda_date_key(doc->'d', 'LOCAL_DATE')`},
		{"iu_date_desc", `cyoda_date_key(doc->'d', 'LOCAL_DATE') DESC NULLS LAST`},
	}
	bg := context.Background()
	for _, ix := range indexes {
		def := fmt.Sprintf(`CREATE INDEX %s ON entities (tenant_id, model_name, model_version, %s)`, ix.name, ix.column)
		if _, err := pool.Exec(bg, def); err != nil {
			t.Fatalf("%s: %v", def, err)
		}
	}
	if _, err := pool.Exec(bg, "ANALYZE entities"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	// A factory reads which indexes exist when it is created: this one sees
	// the indexes above.
	indexed := postgres.NewStoreFactoryForTest(t, pool)

	date := func(op spi.FilterOp, values ...any) spi.Filter {
		return spi.Filter{Op: op, Source: spi.SourceData, Path: "d", Values: values, Declared: []spi.DataType{spi.LocalDate}}
	}
	by := func(path string, kind spi.OrderKind, typ spi.DataType, desc bool) []spi.OrderSpec {
		return []spi.OrderSpec{{Path: path, Source: spi.SourceData, Kind: kind, Type: typ, Desc: desc}}
	}
	str := func(op spi.FilterOp, v string) spi.Filter { return dataLeaf(op, "s", v, spi.String) }
	num := func(op spi.FilterOp, v string) spi.Filter { return dataLeaf(op, "n", json.Number(v), spi.Integer) }
	day := func(op spi.FilterOp, v string) spi.Filter { return dataLeaf(op, "d", v, spi.LocalDate) }
	textIx, numberIx, dateIx := []string{"iu_text"}, []string{"iu_number"}, []string{"iu_date", "iu_date_desc"}
	cases := []struct {
		name   string
		filter spi.Filter
		order  []spi.OrderSpec
		// index is the index the plan reads; a condition may be served by
		// either direction of the date key.
		index []string
		// openBound is a range with one bound, which the generic plan does
		// not serve.
		openBound bool
	}{
		{"String greater than", str(spi.FilterGt, "s-19990"), nil, textIx, true},
		{"String at least", str(spi.FilterGte, "s-19990"), nil, textIx, true},
		{"String less than", str(spi.FilterLt, "s-00010"), nil, textIx, true},
		{"String at most", str(spi.FilterLte, "s-00010"), nil, textIx, true},
		{"numeric greater than", num(spi.FilterGt, "19990"), nil, numberIx, true},
		{"numeric at least", num(spi.FilterGte, "19990"), nil, numberIx, true},
		{"numeric less than", num(spi.FilterLt, "10"), nil, numberIx, true},
		{"numeric at most", num(spi.FilterLte, "10"), nil, numberIx, true},
		{"date after", day(spi.FilterGt, "2054-09-01"), nil, dateIx, true},
		{"date at or after", day(spi.FilterGte, "2054-09-01"), nil, dateIx, true},
		{"date before", day(spi.FilterLt, "2000-01-10"), nil, dateIx, true},
		{"date at or before", day(spi.FilterLte, "2000-01-10"), nil, dateIx, true},
		{"String EQUALS", dataLeaf(spi.FilterEq, "s", "s-01234", spi.String), nil, textIx, false},
		{"numeric EQUALS", num(spi.FilterEq, "1234"), nil, numberIx, false},
		{"date EQUALS", day(spi.FilterEq, "2010-01-05"), nil, dateIx, false},
		{"String range", spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "s",
			Values: []any{"s-01000", "s-01010"}, Declared: []spi.DataType{spi.String}}, nil, textIx, false},
		{"String STARTS_WITH", dataLeaf(spi.FilterStartsWith, "s", "s-0123", spi.String), nil, textIx, false},
		{"numeric range", spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "n",
			Values: []any{json.Number("100"), json.Number("120")}, Declared: []spi.DataType{spi.Integer}}, nil, numberIx, false},
		{"Boolean EQUALS", dataLeaf(spi.FilterEq, "b", true, spi.Boolean), nil, []string{"iu_bool"}, false},
		{"date range", date(spi.FilterBetweenInclusive, "2010-01-01", "2010-01-10"), nil, dateIx, false},
		{"numeric sort ascending", spi.Filter{}, by("n", spi.OrderNumeric, 0, false), []string{"iu_number_key"}, false},
		{"numeric sort descending", spi.Filter{}, by("n", spi.OrderNumeric, 0, true), []string{"iu_number_desc"}, false},
		{"text sort ascending", spi.Filter{}, by("s", spi.OrderText, 0, false), []string{"iu_text_key"}, false},
		{"text sort descending", spi.Filter{}, by("s", spi.OrderText, 0, true), []string{"iu_text_desc"}, false},
		{"Boolean sort ascending", spi.Filter{}, by("b", spi.OrderBool, 0, false), []string{"iu_bool_key"}, false},
		{"Boolean sort descending", spi.Filter{}, by("b", spi.OrderBool, 0, true), []string{"iu_bool_desc"}, false},
		{"date sort ascending", spi.Filter{}, by("d", spi.OrderTemporal, spi.LocalDate, false), []string{"iu_date"}, false},
		{"date sort descending", spi.Filter{}, by("d", spi.OrderTemporal, spi.LocalDate, true), []string{"iu_date_desc"}, false},
	}

	conn, err := pool.Acquire(bg)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	defer func() {
		if _, err := conn.Exec(bg, "RESET plan_cache_mode"); err != nil {
			t.Errorf("RESET plan_cache_mode: %v", err)
		}
	}()
	for _, mode := range []string{"auto", "force_generic_plan"} {
		if _, err := conn.Exec(bg, "SET plan_cache_mode = "+mode); err != nil {
			t.Fatalf("SET plan_cache_mode: %v", err)
		}
		for _, c := range cases {
			if mode == "force_generic_plan" && c.openBound {
				continue
			}
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				opts := spi.SearchOptions{ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, OrderBy: c.order, Limit: 10}
				query, args, err := postgres.SearchQueryOnFactoryForTest(indexed, tenant, c.filter, opts)
				if err != nil {
					t.Fatalf("statement: %v", err)
				}
				if !strings.Contains(query, "e.stored_doc->") {
					t.Errorf("the plugin does not recognise %s: no expression reads the stored column:\n%s", c.index, query)
				}
				plan := explainCached(t, conn.Conn(), query, args, 6)
				if !slices.ContainsFunc(c.index, func(name string) bool {
					return strings.Contains(plan, fmt.Sprintf(`"Index Name": "%s"`, name))
				}) {
					t.Errorf("the planner does not use %s:\n%s\n%s", c.index, query, plan)
				}
				// A sort reads the key's index in order: no Sort node sorts
				// every row. An Incremental Sort orders only the rows equal on
				// the key, by the tail and the id, so it is the served shape.
				if c.order != nil && strings.Contains(plan, `"Node Type": "Sort"`) {
					t.Errorf("the plan sorts every row:\n%s\n%s", query, plan)
				}
			})
		}
	}
}
