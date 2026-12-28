package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// TestPITSearch_UsesOperatorIndex: a search at an instant finds the entities
// unchanged since through the index an operator created for its condition.
func TestPITSearch_UsesOperatorIndex(t *testing.T) {
	factory := setupEntityTest(t)
	const tenant spi.TenantID = "pit-index"
	model := spi.ModelRef{EntityName: "pit-index", ModelVersion: "1"}
	ctx := ctxWithTenant(tenant)
	lockModels(t, factory, ctx, model)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	pitSave(t, ctx, store, spi.EntityMeta{ID: "c-0", ModelRef: model}, `{"code":"c-00000"}`)
	pool := postgres.PoolForTest(factory)
	copyEntityRows(t, pool, tenant, "c-0", 4999, `'c-' || i`, `jsonb_build_object('code', 'c-' || lpad(i::text, 5, '0'))`)
	for _, stmt := range []string{
		`CREATE INDEX pit_code ON entities (tenant_id, model_name, model_version, ((doc->>'code') COLLATE "C"))`,
		`ANALYZE entities, entity_versions`,
	} {
		if _, err := pool.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	indexed := postgres.NewStoreFactoryForTest(t, pool) // reads which indexes exist

	at := time.Now().Add(time.Hour)
	sql, args, err := postgres.SearchQueryOnFactoryForTest(indexed, tenant, dataLeaf(spi.FilterEq, "code", "c-01234", spi.String),
		spi.SearchOptions{ModelName: model.EntityName, ModelVersion: model.ModelVersion, PointInTime: &at, Limit: 10})
	if err != nil {
		t.Fatalf("statement: %v", err)
	}
	if root := pitExplain(t, pool, sql, args...); planIndexLoops(root, "pit_code") == 0 {
		t.Errorf("the plan does not read pit_code:\n%s", planText(root))
	}
}

// TestSort_ReadsNoIndex: Search and Iterate, now or at an instant, sorted by a
// data field with an index do not read the index for the order. An index still
// serves a condition, on the field the search is sorted by too.
func TestSort_ReadsNoIndex(t *testing.T) {
	factory := setupEntityTest(t)
	const tenant spi.TenantID = "sort-index"
	model := spi.ModelRef{EntityName: "sort-index", ModelVersion: "1"}
	ctx := ctxWithTenant(tenant)
	lockModels(t, factory, ctx, model)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	// Entity i has the code i in descending order, the day i after 2000-01-01
	// and the group i mod 1000.
	pitSave(t, ctx, store, spi.EntityMeta{ID: "s-00000", ModelRef: model}, `{"code":"c-09999","g":0,"d":"2000-01-01"}`)
	pool := postgres.PoolForTest(factory)
	copyEntityRows(t, pool, tenant, "s-00000", 4999, `'s-' || lpad(i::text, 5, '0')`, `jsonb_build_object(
		'code', 'c-' || lpad((9999 - i)::text, 5, '0'), 'g', i % 1000, 'd', to_char(date '2000-01-01' + i, 'YYYY-MM-DD'))`)
	for _, stmt := range []string{
		`CREATE INDEX by_code ON entities (tenant_id, model_name, model_version, (cyoda_string_key(doc->'code') COLLATE "C"))`,
		`CREATE INDEX by_day ON entities (tenant_id, model_name, model_version, cyoda_date_key(doc->'d', 'LOCAL_DATE'))`,
		`ANALYZE entities, entity_versions`,
	} {
		if _, err := pool.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	indexed := postgres.NewStoreFactoryForTest(t, pool) // reads which indexes exist
	indexedStore, err := indexed.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}

	group := dataLeaf(spi.FilterEq, "g", json.Number("7"), spi.Integer)
	days := spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "d",
		Values: []any{"2000-01-02", "2000-01-04"}, Declared: []spi.DataType{spi.LocalDate}}
	byCode := []spi.OrderSpec{{Path: "code", Source: spi.SourceData, Kind: spi.OrderText}}
	byDay := []spi.OrderSpec{{Path: "d", Source: spi.SourceData, Kind: spi.OrderTemporal, Type: spi.LocalDate}}
	at := time.Now().Add(time.Hour)
	for _, c := range []struct {
		name   string
		filter spi.Filter
		order  []spi.OrderSpec
		index  string // the index the plan reads, "" for none of the two
		ids    []string
	}{
		{"a condition no index serves", group, byCode, "", []string{"s-04007", "s-03007", "s-02007", "s-01007", "s-00007"}},
		{"a condition decided in Go", spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{group,
			dataLeaf(spi.FilterMatchesRegex, "code", "c-0[78].*", spi.String)}}, byCode, "", []string{"s-02007", "s-01007"}},
		{"a condition on the field of the sort", days, byDay, "by_day", []string{"s-00001", "s-00002", "s-00003"}},
	} {
		for read, r := range map[string]struct {
			pit     *time.Time
			iterate bool
		}{
			"Search now": {nil, false}, "Search at an instant": {&at, false},
			"Iterate now": {nil, true}, "Iterate at an instant": {&at, true},
		} {
			t.Run(c.name+"/"+read, func(t *testing.T) {
				opts := spi.SearchOptions{ModelName: model.EntityName, ModelVersion: model.ModelVersion, PointInTime: r.pit, OrderBy: c.order, Limit: 10}
				sql, args, err := postgres.SearchQueryOnFactoryForTest(indexed, tenant, c.filter, opts)
				if r.iterate {
					sql, args, err = postgres.EntityScanQueryOnFactoryForTest(indexed, tenant, model, r.pit, c.filter, c.order)
				}
				if err != nil {
					t.Fatalf("statement: %v", err)
				}
				// Without a sort, PostgreSQL walks an index in order where one
				// can give it.
				conn, err := pool.Acquire(context.Background())
				if err != nil {
					t.Fatalf("acquire: %v", err)
				}
				defer conn.Release()
				if _, err := conn.Exec(context.Background(), "SET enable_sort = off"); err != nil {
					t.Fatalf("SET: %v", err)
				}
				defer func() { _, _ = conn.Exec(context.Background(), "RESET enable_sort") }()
				root := pitExplain(t, conn, sql, args...)
				plan := planText(root)
				for _, index := range []string{"by_code", "by_day"} {
					if read := strings.Contains(plan, index); read != (index == c.index) {
						t.Errorf("the plan reads %s: %t:\n%s", index, read, plan)
					}
				}
				if !strings.Contains(plan, "Sort") || strings.Contains(plan, "Incremental Sort") {
					t.Errorf("the plan does not sort the matches:\n%s", plan)
				}
				// Of the two keys only the condition's reads the stored column:
				// the sort's would decompress the document again.
				stored := 0
				if c.index != "" {
					stored = 2 // the bounds of the range
				}
				if n := strings.Count(sql, "_key(e.stored_doc->"); n != stored {
					t.Errorf("%d keys are read from the stored column, want %d:\n%s", n, stored, sql)
				}
				found, err := indexedStore.Search(ctx, c.filter, opts)
				if r.iterate {
					found, err = iterateAll(ctx, indexedStore, model, c.filter, spi.IterateOptions{PointInTime: r.pit, OrderBy: c.order})
				}
				if err != nil {
					t.Fatalf("%s: %v", read, err)
				}
				var ids []string
				for _, e := range found {
					ids = append(ids, e.Meta.ID)
				}
				if !slices.Equal(ids, c.ids) {
					t.Errorf("found %v, want %v", ids, c.ids)
				}
			})
		}
	}
}

// iterateAll is every entity Iterate yields.
func iterateAll(ctx context.Context, store spi.EntityStore, model spi.ModelRef, filter spi.Filter, opts spi.IterateOptions) ([]*spi.Entity, error) {
	it, err := store.Iterate(ctx, model, filter, opts)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var out []*spi.Entity
	for it.Next() {
		out = append(out, it.Entity())
	}
	return out, it.Err()
}

// pitHalfChanged saves the documents in turn under the ids, in the states of
// pitStates in turn, updates every second entity to a document and state that
// no read at the returned instant may see, and returns the instant between the
// two.
func pitHalfChanged(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool, tenant spi.TenantID, model spi.ModelRef, ids, docs []string) (spi.EntityStore, time.Time) {
	t.Helper()
	ctx := ctxWithTenant(tenant)
	lockModels(t, f, ctx, model)
	store, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for i, id := range ids {
		pitSave(t, ctx, store, spi.EntityMeta{ID: id, ModelRef: model, State: pitStates[i%len(pitStates)]}, docs[i])
	}
	var at time.Time
	if err := pool.QueryRow(context.Background(), `SELECT max(last_modified) FROM entities WHERE tenant_id = $1`,
		string(tenant)).Scan(&at); err != nil {
		t.Fatalf("read the instant: %v", err)
	}
	for i, id := range ids {
		if i%2 == 1 {
			pitSave(t, ctx, store, spi.EntityMeta{ID: id, ModelRef: model, State: "DONE"}, `{"n":1000,"s":"later","g":"later"}`)
		}
	}
	return store, at
}

// TestPITSearch_MergedOrder: the entities changed since the instant and the
// unchanged ones come in one order. The database's own collation is a
// language's, so a text key or an id that lost its byte order in the merge
// gives another result.
func TestPITSearch_MergedOrder(t *testing.T) {
	pitModes(t, func(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool) {
		const tenant spi.TenantID = "pit-merged"
		model := spi.ModelRef{EntityName: "pit-merged", ModelVersion: "1"}
		// The even ones stay unchanged. Equal keys leave the order to the id.
		store, at := pitHalfChanged(t, f, pool, tenant, model,
			[]string{"a", "A", "b", "B", "c", "C"},
			[]string{`{"n":5,"s":"b"}`, `{"n":5,"s":"B"}`, `{"n":"x","s":"A"}`, `{"n":"x","s":"a"}`, `{"s":7}`, `{}`})
		rows := referenceAt(t, pool, tenant, model, at)
		if len(rows) != 6 {
			t.Fatalf("%d entities at the instant, want 6", len(rows))
		}
		for _, order := range [][]spi.OrderSpec{
			nil,
			{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}},
			{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric, Desc: true}},
			{{Path: "s", Source: spi.SourceData, Kind: spi.OrderText}},
			{{Path: "s", Source: spi.SourceData, Kind: spi.OrderText, Desc: true}},
			// The entities changed since have another time and state now.
			{{Path: "lastUpdateTime", Source: spi.SourceMeta, Kind: spi.OrderTemporal}},
			{{Path: "lastUpdateTime", Source: spi.SourceMeta, Kind: spi.OrderTemporal, Desc: true}},
			{{Path: "state", Source: spi.SourceMeta, Kind: spi.OrderText}},
			{{Path: "state", Source: spi.SourceMeta, Kind: spi.OrderText, Desc: true}},
		} {
			got, err := pitRunSearch(ctxWithTenant(tenant), store, model, at, pitAll, order, len(rows))
			if err != nil {
				t.Fatalf("order %+v: %v", order, err)
			}
			if d := firstDifference(got, pitSelect(rows, pitAll, order)); d != "" {
				t.Errorf("order %+v: %s", order, d)
			}
		}
	})
}

// TestPITStats_GroupInBothParts: a group with members among the changed and
// the unchanged entities is one bucket, in the aggregates and in the count of
// buckets.
func TestPITStats_GroupInBothParts(t *testing.T) {
	pitModes(t, func(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool) {
		const tenant spi.TenantID = "pit-groups"
		model := spi.ModelRef{EntityName: "pit-groups", ModelVersion: "1"}
		store, at := pitHalfChanged(t, f, pool, tenant, model, []string{"a", "b", "c", "d"},
			[]string{`{"g":"x","n":1}`, `{"g":"x","n":6}`, `{"g":"y","n":3}`, `{"g":"y","n":4}`})
		stats := func(maxBuckets int) ([]string, error) {
			opts := spi.GroupedAggregationsOptions{PointInTime: &at, MaxBuckets: maxBuckets}
			for _, op := range []spi.AggregateOp{spi.AggSum, spi.AggAvg, spi.AggMin, spi.AggMax, spi.AggStdev} {
				opts.Aggregations = append(opts.Aggregations, spi.AggregateExpr{Op: op, Field: "n", Alias: string(op)})
			}
			buckets, err := store.(spi.GroupedAggregator).GroupedAggregate(ctxWithTenant(tenant), model,
				[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "g", Declared: []spi.DataType{spi.String}}}, spi.Filter{}, opts)
			var out []string
			for _, b := range buckets {
				line := fmt.Sprintf("%v: %d", b.GroupKey[0].Value, b.Count)
				for _, a := range opts.Aggregations {
					line += fmt.Sprintf(" %v", b.Aggregations[a.Alias])
				}
				out = append(out, line)
			}
			slices.Sort(out)
			return out, err
		}
		got, err := stats(2)
		if want := fmt.Sprintf("x: 2 7 3.5 1 6 %v\ny: 2 7 3.5 3 4 %v", math.Sqrt(12.5), math.Sqrt(0.5)); err != nil || strings.Join(got, "\n") != want {
			t.Errorf("groups:\n%s\nwant:\n%s\n%v", strings.Join(got, "\n"), want, err)
		}
		if _, err := stats(1); !errors.Is(err, spi.ErrGroupCardinalityExceeded) {
			t.Errorf("two groups at a bound of one: %v, want spi.ErrGroupCardinalityExceeded", err)
		}
	})
}
