package postgres_test

import (
	"context"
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

// sortsAll reports whether a node of the plan sorts rows of the index that no
// Limit below the sort has cut.
func sortsAll(n map[string]any, index string) bool {
	_, found := sortOver(n, index)
	return found
}

// sortOver reports whether the subtree reads the index with no Limit above it
// (open), and whether a Sort stands over such a read (sorted).
func sortOver(n map[string]any, index string) (open, sorted bool) {
	open = n["Index Name"] == index
	kids, _ := n["Plans"].([]any)
	for _, k := range kids {
		o, s := sortOver(k.(map[string]any), index)
		open, sorted = open || o, sorted || s
	}
	switch n["Node Type"] {
	case "Sort":
		sorted = sorted || open
	case "Limit":
		open = false
	}
	return open, sorted
}

// TestPITSearch_UsesOperatorIndex: a search at an instant finds the entities
// unchanged since through the index an operator created, for a condition and
// for a sort, which it serves without sorting every row.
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
		`CREATE INDEX pit_code_key ON entities (tenant_id, model_name, model_version, (cyoda_string_key(doc->'code') COLLATE "C"))`,
		`ANALYZE entities, entity_versions`,
	} {
		if _, err := pool.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	indexed := postgres.NewStoreFactoryForTest(t, pool) // reads which indexes exist

	at := time.Now().Add(time.Hour)
	for _, c := range []struct {
		name, index string
		filter      spi.Filter
		order       []spi.OrderSpec
	}{
		{"condition", "pit_code", dataLeaf(spi.FilterEq, "code", "c-01234", spi.String), nil},
		{"sort", "pit_code_key", spi.Filter{}, []spi.OrderSpec{{Path: "code", Source: spi.SourceData, Kind: spi.OrderText}}},
	} {
		sql, args, err := postgres.SearchQueryOnFactoryForTest(indexed, tenant, c.filter, spi.SearchOptions{
			ModelName: model.EntityName, ModelVersion: model.ModelVersion, PointInTime: &at, OrderBy: c.order, Limit: 10})
		if err != nil {
			t.Fatalf("%s: statement: %v", c.name, err)
		}
		root := pitExplain(t, pool, sql, args...)
		if planIndexLoops(root, c.index) == 0 {
			t.Errorf("%s: the plan does not read %s:\n%s", c.name, c.index, planText(root))
		}
		if c.order != nil && sortsAll(root, c.index) {
			t.Errorf("%s: the plan sorts every row of the index:\n%s", c.name, planText(root))
		}
	}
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
