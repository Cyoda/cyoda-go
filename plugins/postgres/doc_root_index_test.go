package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
	"github.com/jackc/pgx/v5"
)

// TestDocRoot_StoredOnlyWithIndex: over the current state an index-matchable
// expression reads the stored column only when a valid, ready btree index on
// entities has it as a key column, with its collation, no predicate but NOT
// deleted, and for a sort key an order a scan of the index gives. Without one
// it reads the document decompressed once per row, as every other expression
// does. At an instant that holds for the unchanged part, and the changed part
// reads no stored column.
func TestDocRoot_StoredOnlyWithIndex(t *testing.T) {
	factory := setupEntityTest(t)
	tenant := spi.TenantID("doc-root-index")
	mref := spi.ModelRef{EntityName: "doc-root-index", ModelVersion: "1"}
	ctx := ctxWithTenant(tenant)
	lockModels(t, factory, ctx, mref)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	// Two entities with one region, so a unique index on it cannot be built.
	for i := 0; i < 2; i++ {
		data := fmt.Sprintf(`{"region":"r-1","amount":%d}`, i)
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("dri-%d", i), ModelRef: mref}, Data: []byte(data)}); err != nil {
			t.Fatalf("Save(%d): %v", i, err)
		}
	}
	pool := postgres.PoolForTest(factory)
	bg := context.Background()
	exec := func(t *testing.T, q string) {
		t.Helper()
		if _, err := pool.Exec(bg, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Copies of the first with other regions, so an index on the region is the
	// selective one the planner prefers.
	copyEntityRows(t, pool, tenant, "dri-0", 500, `'dri-copy-' || i`, `jsonb_build_object('region', 'x-' || i, 'amount', i)`)
	exec(t, "ANALYZE entities")
	// withIndex runs body while the index def exists on entities.
	withIndex := func(t *testing.T, def string, body func()) {
		t.Helper()
		exec(t, "CREATE INDEX doc_root_ix ON entities "+def)
		defer exec(t, "DROP INDEX doc_root_ix")
		exec(t, "ANALYZE entities")
		body()
	}
	// fresh is a factory created now, whose answer of which indexes exist is
	// read now: a factory reads it when it is created, and each case changes
	// them.
	fresh := func(t *testing.T) *postgres.StoreFactory { return postgres.NewStoreFactoryForTest(t, pool) }
	statement := func(t *testing.T, at *time.Time, filter spi.Filter, order []spi.OrderSpec) string {
		t.Helper()
		sql, _, err := postgres.EntityScanQueryOnFactoryForTest(fresh(t), tenant, mref, at, filter, order)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		return sql
	}

	region := dataLeaf(spi.FilterEq, "region", "r-1", spi.String)
	amount := dataLeaf(spi.FilterGte, "amount", json.Number("1"), spi.Integer)
	const (
		storedText   = `(e.stored_doc->>'region') COLLATE "C" = $`
		wholeText    = `(doc->>'region') COLLATE "C" = $`
		storedNumber = `cyoda_jsonb_numeric(e.stored_doc->'amount') >= $`
		storedKey    = `ORDER BY cyoda_number_order(e.stored_doc->'amount')`
		wholeKey     = `ORDER BY cyoda_number_order(doc->'amount')`
		prefix       = `(tenant_id, model_name, model_version, `
	)
	byAmount := func(desc bool) []spi.OrderSpec {
		return []spi.OrderSpec{{Path: "amount", Source: spi.SourceData, Desc: desc, Kind: spi.OrderNumeric}}
	}
	want := func(t *testing.T, sql string, contains ...string) {
		t.Helper()
		for _, c := range contains {
			if !strings.Contains(sql, c) {
				t.Errorf("missing %s:\n%s", c, sql)
			}
		}
	}
	noStored := func(t *testing.T, sql string) {
		t.Helper()
		if strings.Contains(sql, "e.stored_doc->") {
			t.Errorf("an expression no index serves reads the stored column:\n%s", sql)
		}
	}

	t.Run("no index", func(t *testing.T) {
		sql := statement(t, nil, region, byAmount(false))
		want(t, sql, wholeText, wholeKey)
		noStored(t, sql)
	})
	t.Run("matching index", func(t *testing.T) {
		withIndex(t, prefix+`((doc->>'region') COLLATE "C")) WHERE NOT deleted`, func() {
			sql := statement(t, nil, region, nil)
			want(t, sql, storedText, `jsonb_typeof(doc->'region') = 'string'`)
			// The statement as rendered is one the planner serves from it.
			conn, err := pool.Acquire(bg)
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			defer conn.Release()
			if _, err := conn.Exec(bg, "SET enable_seqscan = off"); err != nil {
				t.Fatalf("SET: %v", err)
			}
			defer func() { _, _ = conn.Exec(bg, "RESET enable_seqscan") }()
			_, args, err := postgres.EntityScanQueryOnFactoryForTest(fresh(t), tenant, mref, nil, region, nil)
			if err != nil {
				t.Fatal(err)
			}
			var plan string
			if err := conn.QueryRow(bg, "EXPLAIN (FORMAT JSON) "+sql, args...).Scan(&plan); err != nil {
				t.Fatalf("EXPLAIN: %v", err)
			}
			if !strings.Contains(plan, `"Index Name": "doc_root_ix"`) {
				t.Errorf("the planner does not use the index:\n%s", plan)
			}
		})
	})
	t.Run("matching index, at an instant", func(t *testing.T) {
		withIndex(t, prefix+`((doc->>'region') COLLATE "C")) WHERE NOT deleted`, func() {
			at := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
			unchanged, changed := postgres.PITPartsForTest(t, statement(t, &at, region, nil))
			want(t, unchanged, storedText)
			want(t, changed, wholeText)
			noStored(t, changed)
		})
	})
	t.Run("an index without the prefix or predicate", func(t *testing.T) {
		withIndex(t, `(((doc->>'region') COLLATE "C"))`, func() {
			want(t, statement(t, nil, region, nil), storedText)
		})
	})
	t.Run("matching numeric index; the admission stays decompressed", func(t *testing.T) {
		withIndex(t, prefix+`cyoda_jsonb_numeric(doc->'amount')) WHERE NOT deleted`, func() {
			sql := statement(t, nil, amount, nil)
			want(t, sql, storedNumber, `(cyoda_jsonb_numeric(doc->'amount')) = trunc(cyoda_jsonb_numeric(doc->'amount'))`)
		})
	})
	// Every other form an index serves, each with an index of its own: the
	// matcher recognises the index column as PostgreSQL prints it.
	flag := dataLeaf(spi.FilterEq, "flag", true, spi.Boolean)
	when := spi.Filter{Op: spi.FilterBetween, Source: spi.SourceData, Path: "when",
		Values: []any{"2024-01-01", "2024-12-31"}, Declared: []spi.DataType{spi.LocalDate}}
	by := func(path string, kind spi.OrderKind, typ spi.DataType) []spi.OrderSpec {
		return []spi.OrderSpec{{Path: path, Source: spi.SourceData, Kind: kind, Type: typ}}
	}
	for _, c := range []struct {
		name, def string
		filter    spi.Filter
		order     []spi.OrderSpec
		stored    string
	}{
		{"boolean EQUALS", `(doc->'flag')`, flag, nil,
			`e.stored_doc->'flag' = 'true'::jsonb`},
		{"boolean sort key", `cyoda_bool_key(doc->'flag')`, spi.Filter{}, by("flag", spi.OrderBool, 0),
			`ORDER BY cyoda_bool_key(e.stored_doc->'flag')`},
		{"text sort key", `cyoda_string_key(doc->'region') COLLATE "C"`, spi.Filter{}, by("region", spi.OrderText, 0),
			`ORDER BY cyoda_string_key(e.stored_doc->'region') COLLATE "C"`},
		{"date key condition", `cyoda_date_key(doc->'when', 'LOCAL_DATE')`, when, nil,
			`cyoda_date_key(e.stored_doc->'when', 'LOCAL_DATE') > $`},
		{"date sort key", `cyoda_date_key(doc->'when', 'LOCAL_DATE')`, spi.Filter{}, by("when", spi.OrderTemporal, spi.LocalDate),
			`ORDER BY cyoda_date_key(e.stored_doc->'when', 'LOCAL_DATE')`},
		{"nested path", `((doc->'a'->>'b') COLLATE "C")`, dataLeaf(spi.FilterEq, "a.b", "x", spi.String), nil,
			`(e.stored_doc->'a'->>'b') COLLATE "C" = $`},
		{"array position", `((doc->'tags'->>0) COLLATE "C")`, dataLeaf(spi.FilterEq, "tags[0]", "x", spi.String), nil,
			`(e.stored_doc->'tags'->>0) COLLATE "C" = $`},
		{"nested numeric path", `cyoda_jsonb_numeric(doc->'a'->'n')`, dataLeaf(spi.FilterGte, "a.n", json.Number("1"), spi.Integer), nil,
			`cyoda_jsonb_numeric(e.stored_doc->'a'->'n') >= $`},
	} {
		t.Run("matching index: "+c.name, func(t *testing.T) {
			withIndex(t, prefix+c.def+`) WHERE NOT deleted`, func() {
				want(t, statement(t, nil, c.filter, c.order), c.stored)
			})
		})
	}
	for name, def := range map[string]string{
		"another path":      prefix + `((doc->>'city') COLLATE "C")) WHERE NOT deleted`,
		"another collation": prefix + `(doc->>'region')) WHERE NOT deleted`,
		"another predicate": prefix + `((doc->>'region') COLLATE "C")) WHERE NOT deleted AND tenant_id = 'x'`,
		"another method":    `USING hash (((doc->>'region') COLLATE "C"))`,
		"another opclass":   prefix + `((doc->>'region') COLLATE "C") text_pattern_ops) WHERE NOT deleted`,
	} {
		t.Run(name, func(t *testing.T) {
			withIndex(t, def, func() {
				sql := statement(t, nil, region, nil)
				want(t, sql, wholeText)
				noStored(t, sql)
			})
		})
	}
	t.Run("an invalid index", func(t *testing.T) {
		// A unique index over two equal values fails, and CONCURRENTLY leaves
		// it behind, not valid.
		if _, err := pool.Exec(bg, `CREATE UNIQUE INDEX CONCURRENTLY doc_root_ix ON entities `+prefix+`((doc->>'region') COLLATE "C")) WHERE NOT deleted`); err == nil {
			t.Fatal("the unique index was built over two equal values")
		}
		defer exec(t, "DROP INDEX doc_root_ix")
		var valid bool
		if err := pool.QueryRow(bg, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'doc_root_ix'::regclass`).Scan(&valid); err != nil || valid {
			t.Fatalf("indisvalid = %v, %v; want an invalid index", valid, err)
		}
		sql := statement(t, nil, region, nil)
		want(t, sql, wholeText)
		noStored(t, sql)
	})
	t.Run("a ready index that is not valid", func(t *testing.T) {
		// The state a CREATE INDEX CONCURRENTLY that fails in its validation
		// phase leaves, set directly.
		withIndex(t, prefix+`((doc->>'region') COLLATE "C")) WHERE NOT deleted`, func() {
			exec(t, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'doc_root_ix'::regclass`)
			var ready, valid bool
			if err := pool.QueryRow(bg, `SELECT indisready, indisvalid FROM pg_index WHERE indexrelid = 'doc_root_ix'::regclass`).Scan(&ready, &valid); err != nil || !ready || valid {
				t.Fatalf("indisready = %v, indisvalid = %v, %v; want a ready index that is not valid", ready, valid, err)
			}
			sql := statement(t, nil, region, nil)
			want(t, sql, wholeText)
			noStored(t, sql)
		})
	})
	for name, c := range map[string]struct {
		def    string
		desc   bool
		stored bool
	}{
		"ascending sort, ascending index":                     {`cyoda_number_order(doc->'amount'))`, false, true},
		"descending sort, ascending index":                    {`cyoda_number_order(doc->'amount'))`, true, false},
		"descending sort, descending index with NULLS LAST":   {`cyoda_number_order(doc->'amount') DESC NULLS LAST)`, true, true},
		"descending sort, descending index with NULLS FIRST":  {`cyoda_number_order(doc->'amount') DESC)`, true, false},
		"descending sort, ascending index with NULLS FIRST":   {`cyoda_number_order(doc->'amount') NULLS FIRST)`, true, true},
		"ascending sort, descending index with NULLS FIRST":   {`cyoda_number_order(doc->'amount') DESC)`, false, true},
		"ascending sort, a key of another class on the field": {`cyoda_bool_key(doc->'amount'))`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			withIndex(t, prefix+c.def+` WHERE NOT deleted`, func() {
				sql := statement(t, nil, spi.Filter{}, byAmount(c.desc))
				if c.stored {
					want(t, sql, storedKey)
				} else {
					want(t, sql, wholeKey)
					noStored(t, sql)
				}
			})
		})
	}
}

// TestDocRoot_IndexDroppedDuringLookup: an index dropped after a statement's
// snapshot was taken is still listed in pg_index for it, while PostgreSQL no
// longer prints its columns. The lookup leaves it out, and does not fail.
func TestDocRoot_IndexDroppedDuringLookup(t *testing.T) {
	factory := setupEntityTest(t)
	pool := postgres.PoolForTest(factory)
	bg := context.Background()
	if _, err := pool.Exec(bg, `CREATE INDEX doc_root_dropped ON entities (((doc->>'city') COLLATE "C"))`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	// A REPEATABLE READ transaction keeps the snapshot of its first statement,
	// which takes no lock on entities that the drop waits for.
	tx, err := pool.BeginTx(bg, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(bg) }()
	if _, err := tx.Exec(bg, "SELECT 1"); err != nil {
		t.Fatalf("take the snapshot: %v", err)
	}
	if _, err := pool.Exec(bg, `DROP INDEX doc_root_dropped`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	var listed bool
	if err := tx.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM pg_class WHERE relname = 'doc_root_dropped')`).Scan(&listed); err != nil || !listed {
		t.Fatalf("the snapshot lists the dropped index = %v, %v; want it listed", listed, err)
	}
	printed, err := postgres.IndexKeyExpressionsForTest(bg, tx)
	if err != nil {
		t.Fatalf("lookup after an index was dropped: %v", err)
	}
	for _, p := range printed {
		if strings.Contains(p, "city") {
			t.Errorf("the lookup lists the dropped index's column %s", p)
		}
	}
}

// TestDocRoot_FactoryReadsIndexesWhenCreated: Plugin.NewFactory reads which
// indexes on entities exist when it creates the factory, so the first search
// over an expression an index serves reads it from the stored column.
func TestDocRoot_FactoryReadsIndexesWhenCreated(t *testing.T) {
	dsn := freshPluginDatabase(t)
	bg := context.Background()
	pool := newCTPool(t, dsn, 2, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(bg, `CREATE INDEX doc_root_startup ON entities (tenant_id, model_name, model_version, ((doc->>'city') COLLATE "C"))`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	f := mustOpenPluginFactoryOn(t, dsn)
	opts := spi.SearchOptions{ModelName: "startup", ModelVersion: "1", Limit: 10}
	query, _, err := postgres.SearchQueryOnFactoryForTest(f.(*postgres.StoreFactory), "startup-tenant", dataLeaf(spi.FilterEq, "city", "Berlin", spi.String), opts)
	if err != nil {
		t.Fatalf("statement: %v", err)
	}
	if !strings.Contains(query, `(e.stored_doc->>'city') COLLATE "C" = $`) {
		t.Errorf("the first search does not read the indexed expression from the stored column:\n%s", query)
	}
}
