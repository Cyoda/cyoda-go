package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// gsModel is the canonical (entity, version) pair for grouped-stats tests.
var gsModel = spi.ModelRef{EntityName: "Item", ModelVersion: "1"}

// gsNewStore creates a fresh postgres-backed EntityStore for grouped-stats tests.
func gsNewStore(t *testing.T) (*postgres.StoreFactory, spi.EntityStore, context.Context) {
	t.Helper()
	factory := setupEntityTest(t)
	ctx := ctxWithTenant("gs-tenant")
	lockModels(t, factory, ctx, gsModel)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	return factory, store, ctx
}

// gsSave seeds an entity with explicit ID, state, and JSON data.
func gsSave(t *testing.T, ctx context.Context, store spi.EntityStore, id, state string, data map[string]any) {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	e := &spi.Entity{
		Meta: spi.EntityMeta{
			ID:       id,
			ModelRef: gsModel,
			State:    state,
		},
		Data: raw,
	}
	if _, err := store.Save(ctx, e); err != nil {
		t.Fatalf("save %s: %v", id, err)
	}
}

// ---------- Iterate ----------

func TestPostgresIterate_StreamsAllEntitiesForModel(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for i := 0; i < 5; i++ {
		gsSave(t, ctx, store, fmt.Sprintf("e-%d", i), "available", map[string]any{"x": i})
	}

	it := store
	iter, err := it.Iterate(ctx, gsModel, spi.Filter{}, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()

	var seen int
	for iter.Next() {
		if iter.Entity() == nil {
			t.Fatal("Entity() returned nil after Next()==true")
		}
		seen++
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter Err: %v", err)
	}
	if seen != 5 {
		t.Fatalf("got %d entities, want 5", seen)
	}
}

func TestPostgresIterate_FilterPushdown(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"city": "Berlin"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"city": "Munich"})
	gsSave(t, ctx, store, "c", "available", map[string]any{"city": "Berlin"})

	it := store
	filter := spi.Filter{
		Op:       spi.FilterEq,
		Source:   spi.SourceData,
		Path:     "city",
		Value:    "Berlin",
		Declared: []spi.DataType{spi.String},
	}
	iter, err := it.Iterate(ctx, gsModel, filter, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()

	var seen int
	for iter.Next() {
		seen++
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	if seen != 2 {
		t.Fatalf("got %d, want 2", seen)
	}
}

// TestPostgresIterate_RejectsUnevaluableFilter pins the propagation of
// spi.Prepare's error through Iterate's planFor call: a leaf spi.Prepare
// genuinely cannot evaluate must fail Iterate outright, not silently stream
// zero rows.
func TestPostgresIterate_RejectsUnevaluableFilter(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"name": "x"})

	it := store
	iter, err := it.Iterate(ctx, gsModel, spi.Filter{
		Op: spi.FilterLike, Source: spi.SourceData, Path: "name",
		Value: `a\`, Declared: []spi.DataType{spi.String},
	}, spi.IterateOptions{})
	// Drain and close defensively: if the guard under test regressed and
	// Iterate wrongly succeeded, an undrained cursor would leak the pool
	// connection and hang later tests' cleanup instead of failing cleanly
	// right here.
	if iter != nil {
		for iter.Next() {
		}
		if err == nil {
			err = iter.Err()
		}
		_ = iter.Close()
	}
	if err == nil {
		t.Fatal("Iterate must fail on an unevaluable filter, not silently stream zero rows")
	}
	if !errors.Is(err, spi.ErrUnevaluableLeaf) {
		t.Errorf("err = %v, want errors.Is(err, spi.ErrUnevaluableLeaf)", err)
	}
}

func TestPostgresIterate_ResidualApplied(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"city": "Berlin", "tag": "x"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"city": "Berlin", "tag": "y"})

	it := store
	// MatchesRegex is non-pushable in postgres planner — forces residual evaluation.
	filter := spi.Filter{
		Op: spi.FilterAnd,
		Children: []spi.Filter{
			{Op: spi.FilterEq, Source: spi.SourceData, Path: "city", Value: "Berlin", Declared: []spi.DataType{spi.String}},
			{Op: spi.FilterMatchesRegex, Source: spi.SourceData, Path: "tag", Value: "^x$", Declared: []spi.DataType{spi.String}},
		},
	}
	iter, err := it.Iterate(ctx, gsModel, filter, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()

	var seen int
	for iter.Next() {
		seen++
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	if seen != 1 {
		t.Fatalf("got %d, want 1 (only tag=x matches regex residual)", seen)
	}
}

func TestPostgresIterate_PointInTime(t *testing.T) {
	factory, store, ctx := gsNewStore(t)

	// Seed two entities. We'll delete one after a snapshot instant; PIT
	// before the delete must show both, PIT after must show one.
	gsSave(t, ctx, store, "a", "available", map[string]any{"x": 1})
	gsSave(t, ctx, store, "b", "available", map[string]any{"x": 2})

	// Both bounds come from the database clock, never time.Now() — see
	// pit_time_test.go.
	beforeDelete := dbNow(t, ctx, factory.Pool())

	// Separate the deletion marker into a distinct instant.
	time.Sleep(10 * time.Millisecond)

	if err := store.Delete(ctx, "b"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	afterDelete := dbNow(t, ctx, factory.Pool())

	it := store

	// PIT before delete → 2 entities (deletion-marker version not yet present).
	iterBefore, err := it.Iterate(ctx, gsModel, spi.Filter{}, spi.IterateOptions{PointInTime: &beforeDelete})
	if err != nil {
		t.Fatalf("Iterate before: %v", err)
	}
	var seenBefore int
	for iterBefore.Next() {
		seenBefore++
	}
	if err := iterBefore.Err(); err != nil {
		t.Fatalf("iterBefore Err: %v", err)
	}
	iterBefore.Close()
	if seenBefore != 2 {
		t.Errorf("PIT before delete: got %d, want 2", seenBefore)
	}

	// PIT after delete → 1 entity (deletion-marker version excluded by predicate).
	iterAfter, err := it.Iterate(ctx, gsModel, spi.Filter{}, spi.IterateOptions{PointInTime: &afterDelete})
	if err != nil {
		t.Fatalf("Iterate after: %v", err)
	}
	var seenAfter int
	for iterAfter.Next() {
		seenAfter++
	}
	if err := iterAfter.Err(); err != nil {
		t.Fatalf("iterAfter Err: %v", err)
	}
	iterAfter.Close()
	if seenAfter != 1 {
		t.Errorf("PIT after delete: got %d, want 1 (deletion-marker excluded)", seenAfter)
	}
}

func TestPostgresIterate_CtxCancellation(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for i := 0; i < 10; i++ {
		gsSave(t, ctx, store, fmt.Sprintf("e-%d", i), "available", map[string]any{"x": i})
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	it := store
	iter, err := it.Iterate(cancelCtx, gsModel, spi.Filter{}, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()

	// Read one then cancel.
	if !iter.Next() {
		t.Fatal("expected first Next() to succeed")
	}
	cancel()

	// Drain — subsequent Next() should stop and Err() expose ctx err.
	for iter.Next() {
	}
	if err := iter.Err(); err == nil {
		t.Fatal("expected sticky Err() after cancel, got nil")
	}
}

func TestPostgresIterate_CloseIdempotent(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{})

	it := store
	iter, err := it.Iterate(ctx, gsModel, spi.Filter{}, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	if err := iter.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := iter.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// ---------- GroupedAggregate ----------

// TestPostgresGroupedAggregate_RejectsUnevaluableFilter pins the
// propagation of spi.Prepare's error through GroupedAggregate's planFor
// call: a leaf spi.Prepare genuinely cannot evaluate must fail the
// aggregation outright, not silently bucket zero entities.
func TestPostgresGroupedAggregate_RejectsUnevaluableFilter(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"name": "x"})

	ga, ok := store.(spi.GroupedAggregator)
	if !ok {
		t.Fatal("entityStore does not implement spi.GroupedAggregator")
	}
	_, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{
			Op: spi.FilterLike, Source: spi.SourceData, Path: "name",
			Value: `a\`, Declared: []spi.DataType{spi.String},
		},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err == nil {
		t.Fatal("GroupedAggregate must fail on an unevaluable filter, not silently bucket zero entities")
	}
	if !errors.Is(err, spi.ErrUnevaluableLeaf) {
		t.Errorf("err = %v, want errors.Is(err, spi.ErrUnevaluableLeaf)", err)
	}
}

func TestPostgresGroupedAggregate_PushesCountByState(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for i := 0; i < 5; i++ {
		gsSave(t, ctx, store, fmt.Sprintf("avail-%d", i), "available", map[string]any{"x": i})
	}
	for i := 0; i < 2; i++ {
		gsSave(t, ctx, store, fmt.Sprintf("alloc-%d", i), "allocated", map[string]any{"x": i})
	}

	ga, ok := store.(spi.GroupedAggregator)
	if !ok {
		t.Fatal("entityStore does not implement spi.GroupedAggregator")
	}
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("got %d buckets, want 2", len(res))
	}
	counts := map[string]int64{}
	for _, b := range res {
		if len(b.GroupKey) != 1 {
			t.Fatalf("bucket has %d group-key entries, want 1", len(b.GroupKey))
		}
		k, _ := b.GroupKey[0].Value.(string)
		counts[k] = b.Count
	}
	if counts["available"] != 5 {
		t.Errorf("available count = %d, want 5", counts["available"])
	}
	if counts["allocated"] != 2 {
		t.Errorf("allocated count = %d, want 2", counts["allocated"])
	}
}

func TestPostgresGroupedAggregate_Sum(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 10.0})
	gsSave(t, ctx, store, "b", "available", map[string]any{"price": 20.0})
	gsSave(t, ctx, store, "c", "allocated", map[string]any{"price": 5.0})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{
			MaxBuckets: 10,
			Aggregations: []spi.AggregateExpr{
				{Op: spi.AggSum, Field: "price", Alias: "sum_price"},
			},
		},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	sums := map[string]float64{}
	for _, b := range res {
		k, _ := b.GroupKey[0].Value.(string)
		v, _ := b.Aggregations["sum_price"].(float64)
		sums[k] = v
	}
	if sums["available"] != 30.0 {
		t.Errorf("sum available = %v, want 30", sums["available"])
	}
	if sums["allocated"] != 5.0 {
		t.Errorf("sum allocated = %v, want 5", sums["allocated"])
	}
}

func TestPostgresGroupedAggregate_StdevPushed(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	// Three samples in one state — STDDEV_SAMP defined; one sample in another — STDDEV_SAMP undefined (NULL).
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 2.0})
	gsSave(t, ctx, store, "b", "available", map[string]any{"price": 4.0})
	gsSave(t, ctx, store, "c", "available", map[string]any{"price": 4.0})
	gsSave(t, ctx, store, "d", "allocated", map[string]any{"price": 7.0})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{
			MaxBuckets: 10,
			Aggregations: []spi.AggregateExpr{
				{Op: spi.AggStdev, Field: "price", Alias: "stdev_price"},
			},
		},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	stdevs := map[string]any{}
	for _, b := range res {
		k, _ := b.GroupKey[0].Value.(string)
		stdevs[k] = b.Aggregations["stdev_price"]
	}
	// Sample stdev of {2, 4, 4} = sqrt(((2-10/3)^2 + (4-10/3)^2 + (4-10/3)^2)/2) ≈ 1.1547
	got, ok := stdevs["available"].(float64)
	if !ok {
		t.Fatalf("available stdev not a float64: %T = %v", stdevs["available"], stdevs["available"])
	}
	want := 1.1547005383792515
	if got < want-1e-9 || got > want+1e-9 {
		t.Errorf("available stdev = %v, want ~%v", got, want)
	}
	// n=1 → STDDEV_SAMP NULL → mapped to nil.
	if v := stdevs["allocated"]; v != nil {
		t.Errorf("allocated stdev = %v, want nil (n=1)", v)
	}
}

func TestPostgresGroupedAggregate_DeclinesOnResidualFilter(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"tag": "x"})

	ga := store.(spi.GroupedAggregator)
	// MatchesRegex is not pushable → residual exists.
	_, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{Op: spi.FilterMatchesRegex, Source: spi.SourceData, Path: "tag", Value: "^x$", Declared: []spi.DataType{spi.String}},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if !errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Fatalf("got %v, want ErrAggregationNotPushdownable", err)
	}
}

// A comparison decides its rows in SQL alone, so it takes the native GROUP BY,
// which has no re-check to correct it: a value on the bound of a strict ">" is
// in no bucket. Iterate, which the streaming tally is built on, yields the same
// entities.
func TestPostgresGroupedAggregate_UsesNativeGroupByOnComparison(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "bound-1", "available", map[string]any{"price": 100.0})
	gsSave(t, ctx, store, "bound-2", "available", map[string]any{"price": 100.0})
	gsSave(t, ctx, store, "above", "available", map[string]any{"price": 150.0})
	gsSave(t, ctx, store, "below", "allocated", map[string]any{"price": 50.0})
	gsSave(t, ctx, store, "text", "allocated", map[string]any{"price": "150"})
	filter := spi.Filter{Op: spi.FilterGt, Source: spi.SourceData, Path: "price", Value: 100.0, Declared: []spi.DataType{spi.Double}}

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}}, filter,
		spi.GroupedAggregationsOptions{MaxBuckets: 10})
	if err != nil {
		t.Fatalf("GroupedAggregate: %v, want the native GROUP BY", err)
	}
	if len(res) != 1 || res[0].GroupKey[0].Value != "available" || res[0].Count != 1 {
		t.Errorf("buckets = %+v, want available with 1 entity and no other", res)
	}

	iter, err := store.Iterate(ctx, gsModel, filter, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()
	var ids []string
	for iter.Next() {
		ids = append(ids, iter.Entity().Meta.ID)
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter err: %v", err)
	}
	if len(ids) != 1 || ids[0] != "above" {
		t.Errorf("Iterate yields %v, want only above", ids)
	}
}

// A presence test takes the native GROUP BY too.
func TestPostgresGroupedAggregate_UsesNativeGroupByOnIsNullOnlyFilter(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 100.0})
	gsSave(t, ctx, store, "b", "available", map[string]any{})
	gsSave(t, ctx, store, "c", "allocated", map[string]any{})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{Op: spi.FilterIsNull, Source: spi.SourceData, Path: "price"},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v (want the native GROUP BY)", err)
	}
	counts := map[string]int64{}
	for _, b := range res {
		k, _ := b.GroupKey[0].Value.(string)
		counts[k] = b.Count
	}
	if counts["available"] != 1 || counts["allocated"] != 1 {
		t.Errorf("counts = %+v, want available=1 allocated=1 (only the price-missing rows)", counts)
	}
}

func TestGroupedAggregate_PointInTimeIsPushedDown(t *testing.T) {
	factory, store, ctx := gsNewStore(t)
	pool := postgres.PoolForTest(factory)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 10.0, "tag": "x"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"price": 20.0, "tag": "y"})
	gsSave(t, ctx, store, "c", "allocated", map[string]any{"price": 5.0})
	pit := dbNow(t, ctx, pool)
	// After the instant: a moves state and price, d appears, b is deleted.
	gsSave(t, ctx, store, "a", "allocated", map[string]any{"price": 1000.0, "tag": "x"})
	gsSave(t, ctx, store, "d", "available", map[string]any{"price": 7.0, "tag": "y"})
	if err := store.Delete(ctx, "b"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	ga := store.(spi.GroupedAggregator)
	run := func(filter spi.Filter) map[string][2]float64 {
		res, err := ga.GroupedAggregate(ctx, gsModel,
			[]spi.GroupExpr{{Kind: spi.GroupExprState}},
			filter,
			spi.GroupedAggregationsOptions{
				MaxBuckets:   10,
				PointInTime:  &pit,
				Aggregations: []spi.AggregateExpr{{Op: spi.AggSum, Field: "price", Alias: "s"}},
			})
		if err != nil {
			t.Fatalf("GroupedAggregate at an instant: %v", err)
		}
		out := map[string][2]float64{}
		for _, b := range res {
			k, _ := b.GroupKey[0].Value.(string)
			s, _ := b.Aggregations["s"].(float64)
			out[k] = [2]float64{float64(b.Count), s}
		}
		return out
	}

	got := run(spi.Filter{})
	if len(got) != 2 || got["available"] != [2]float64{2, 30} || got["allocated"] != [2]float64{1, 5} {
		t.Fatalf("buckets at the instant = %v, want available {2 30}, allocated {1 5}", got)
	}

	// The same instant, tallied by streaming Iterate.
	iter, err := store.Iterate(ctx, gsModel, spi.Filter{}, spi.IterateOptions{PointInTime: &pit})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()
	streamed := map[string]float64{}
	for iter.Next() {
		streamed[iter.Entity().Meta.State]++
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter: %v", err)
	}
	if len(streamed) != len(got) {
		t.Fatalf("streamed buckets %v differ from pushed-down %v", streamed, got)
	}
	for st, n := range streamed {
		if got[st][0] != n {
			t.Errorf("state %q: pushed-down count %v, streamed %v", st, got[st][0], n)
		}
	}

	// A filter without a residual attaches to the instant's base as an AND; it
	// sees the version as of the instant, not today's.
	notNull := run(spi.Filter{Op: spi.FilterNotNull, Source: spi.SourceData, Path: "tag"})
	if len(notNull) != 1 || notNull["available"] != [2]float64{2, 30} {
		t.Fatalf("not-null buckets at the instant = %v, want only available {2 30}", notNull)
	}
	isNull := run(spi.Filter{Op: spi.FilterIsNull, Source: spi.SourceData, Path: "tag"})
	if len(isNull) != 1 || isNull["allocated"] != [2]float64{1, 5} {
		t.Fatalf("is-null buckets at the instant = %v, want only allocated {1 5}", isNull)
	}
	above := run(spi.Filter{Op: spi.FilterGt, Source: spi.SourceData, Path: "price", Value: 10.0, Declared: []spi.DataType{spi.Double}})
	if len(above) != 1 || above["available"] != [2]float64{1, 20} {
		t.Fatalf("price > 10 buckets at the instant = %v, want only available {1 20}", above)
	}
}

// A meta filter on the entity id resolves to the entity_id column; at an
// instant the grouped query applies it inside each part, so that column has to
// be visible there.
func TestGroupedAggregate_PointInTimeMetaIDFilter(t *testing.T) {
	factory, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 10.0})
	gsSave(t, ctx, store, "b", "allocated", map[string]any{"price": 5.0})
	pit := dbNow(t, ctx, postgres.PoolForTest(factory))
	gsSave(t, ctx, store, "c", "available", map[string]any{"price": 7.0})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{Op: spi.FilterNotNull, Source: spi.SourceMeta, Path: "id"},
		spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: &pit})
	if err != nil {
		t.Fatalf("GroupedAggregate at an instant with a meta id filter: %v", err)
	}
	counts := map[string]int64{}
	for _, b := range res {
		k, _ := b.GroupKey[0].Value.(string)
		counts[k] = b.Count
	}
	if len(counts) != 2 || counts["available"] != 1 || counts["allocated"] != 1 {
		t.Fatalf("buckets = %v, want available 1, allocated 1", counts)
	}
}

func TestPostgresGroupedAggregate_CardinalityExceeded(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for i := 0; i < 5; i++ {
		gsSave(t, ctx, store, fmt.Sprintf("e-%d", i), fmt.Sprintf("state-%d", i), map[string]any{})
	}

	ga := store.(spi.GroupedAggregator)
	_, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 3},
	)
	if !errors.Is(err, spi.ErrGroupCardinalityExceeded) {
		t.Fatalf("got %v, want ErrGroupCardinalityExceeded", err)
	}
}

func TestPostgresGroupedAggregate_NonNumericValuesSilentlySkipped(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 10.0})
	gsSave(t, ctx, store, "b", "available", map[string]any{"price": "abc"})
	gsSave(t, ctx, store, "c", "available", map[string]any{"price": 20.0})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{
			MaxBuckets: 10,
			Aggregations: []spi.AggregateExpr{
				{Op: spi.AggSum, Field: "price", Alias: "sum_price"},
			},
		},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("got %d buckets, want 1", len(res))
	}
	v, _ := res[0].Aggregations["sum_price"].(float64)
	if v != 30.0 {
		t.Errorf("sum = %v, want 30 (non-numeric silently skipped)", v)
	}
	// Count must reflect all rows including the non-numeric one.
	if res[0].Count != 3 {
		t.Errorf("count = %d, want 3 (non-numeric still counted)", res[0].Count)
	}
}

func TestPostgresGroupedAggregate_DataPathGroupBy(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"variantId": "v1"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"variantId": "v1"})
	gsSave(t, ctx, store, "c", "available", map[string]any{"variantId": "v2"})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "variantId"}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("got %d buckets, want 2", len(res))
	}
	counts := map[string]int64{}
	for _, b := range res {
		k, _ := b.GroupKey[0].Value.(string)
		counts[k] = b.Count
	}
	if counts["v1"] != 2 || counts["v2"] != 1 {
		t.Errorf("counts = %v, want v1=2 v2=1", counts)
	}
}

// TestPostgresGroupedAggregate_NonScalarCoercesToNull pins the D4 fix on
// the native SQL pushdown path: when the runtime value at a scalar
// JSONPath is actually an object or array, the group-key MUST coerce to
// nil so it merges with explicit-null/missing buckets — matching the
// streaming-tally path's gjson.JSON → nil behaviour.
//
// Pre-fix, doc->>'tag' on an object returns the JSON text '{"x":"gamma"}'
// as a string, producing distinct buckets per object content. Post-fix,
// the SELECT/GROUP BY wraps the extraction with a jsonb_typeof check that
// returns NULL for object/array values.
func TestPostgresGroupedAggregate_NonScalarCoercesToNull(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"tag": "alpha"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"tag": "beta"})
	gsSave(t, ctx, store, "c", "available", map[string]any{"tag": map[string]any{"x": "gamma"}})
	gsSave(t, ctx, store, "d", "available", map[string]any{"tag": map[string]any{"x": "delta"}})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "tag"}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("got %d buckets, want 3 (alpha / beta / null): %+v", len(res), res)
	}
	counts := map[string]int64{}
	var nullCount int64
	for _, b := range res {
		v := b.GroupKey[0].Value
		if v == nil {
			nullCount = b.Count
			continue
		}
		s, ok := v.(string)
		if !ok {
			t.Errorf("non-null bucket value is %T (%v), want string", v, v)
			continue
		}
		counts[s] = b.Count
	}
	if counts["alpha"] != 1 {
		t.Errorf("alpha count = %d, want 1", counts["alpha"])
	}
	if counts["beta"] != 1 {
		t.Errorf("beta count = %d, want 1", counts["beta"])
	}
	if nullCount != 2 {
		t.Errorf("null bucket count = %d, want 2 (both objects coerce to nil)", nullCount)
	}
}

// TestPostgresGroupedAggregate_NonScalarArrayCoercesToNull mirrors the
// object case for arrays — both jsonb_typeof shapes ('object', 'array')
// must coerce to nil per D4.
func TestPostgresGroupedAggregate_NonScalarArrayCoercesToNull(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"tag": "alpha"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"tag": []any{1, 2, 3}})
	gsSave(t, ctx, store, "c", "available", map[string]any{"tag": []any{"x", "y"}})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "tag"}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("got %d buckets, want 2 (alpha / null): %+v", len(res), res)
	}
	var nullCount, alphaCount int64
	for _, b := range res {
		if b.GroupKey[0].Value == nil {
			nullCount = b.Count
		} else if s, _ := b.GroupKey[0].Value.(string); s == "alpha" {
			alphaCount = b.Count
		}
	}
	if alphaCount != 1 {
		t.Errorf("alpha count = %d, want 1", alphaCount)
	}
	if nullCount != 2 {
		t.Errorf("null count = %d, want 2 (both arrays coerce to nil)", nullCount)
	}
}

// TestPostgresGroupedAggregate_NonScalarNestedPathCoercesToNull verifies
// the fix wraps the leaf extraction in nested-path group expressions too.
func TestPostgresGroupedAggregate_NonScalarNestedPathCoercesToNull(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"parent": map[string]any{"child": "alpha"}})
	gsSave(t, ctx, store, "b", "available", map[string]any{"parent": map[string]any{"child": map[string]any{"deeper": "x"}}})

	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "parent.child"}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("got %d buckets, want 2 (alpha / null): %+v", len(res), res)
	}
	var nullCount, alphaCount int64
	for _, b := range res {
		if b.GroupKey[0].Value == nil {
			nullCount = b.Count
		} else if s, _ := b.GroupKey[0].Value.(string); s == "alpha" {
			alphaCount = b.Count
		}
	}
	if alphaCount != 1 {
		t.Errorf("alpha count = %d, want 1", alphaCount)
	}
	if nullCount != 1 {
		t.Errorf("null count = %d, want 1 (object at nested path coerces to nil)", nullCount)
	}
}

func TestPostgresGroupedAggregate_StateIdxUsed(t *testing.T) {
	factory, store, ctx := gsNewStore(t)
	for i := 0; i < 50; i++ {
		state := "available"
		if i%5 == 0 {
			state = "allocated"
		}
		gsSave(t, ctx, store, fmt.Sprintf("e-%d", i), state, map[string]any{"x": i})
	}

	// Use ANALYZE + EXPLAIN to verify the planner picks entities_state_idx
	// for CountByState's filtered current-state statement. We hit the raw
	// pool directly (not via the store) since EXPLAIN is a diagnostic, not a
	// typed store method.
	pool := postgres.PoolForTest(factory)
	if pool == nil {
		t.Skip("PoolForTest not available")
	}
	if _, err := pool.Exec(ctx, "ANALYZE entities"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	// Force the planner to prefer the index over a seq scan so we can verify
	// the index is selectable for the state predicate. (On a 50-row table
	// the planner would otherwise pick Seq Scan because the cost crossover
	// hasn't been reached yet.) enable_seqscan=off is a session GUC; we
	// acquire a dedicated connection to scope it cleanly.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET enable_seqscan = off"); err != nil {
		t.Fatalf("SET enable_seqscan: %v", err)
	}
	// The statement EXPLAINed is CountByState's own (exported from the
	// production constant), so a change to it that stops using the index
	// fails here.
	plan := explainPlan(t, ctx, conn, postgres.CountByStateCurrentFilteredQueryForTest,
		"gs-tenant", gsModel.EntityName, gsModel.ModelVersion, []string{"allocated"})
	// With seqscan disabled, the planner must pick an index; entities_state_idx
	// is the only one matching all of (tenant_id, model_name, model_version,
	// state) with the partial NOT deleted predicate, so it must appear in the
	// plan. This confirms the index is usable for the state predicate.
	if !strings.Contains(plan, "entities_state_idx") {
		t.Errorf("EXPLAIN plan did not select entities_state_idx with seqscan disabled. Plan: %s", plan)
	}
}

// ---------- Unit tests (no DB) ----------

func TestPostgresGroupedStats_PathValidation(t *testing.T) {
	// Inputs that MUST be rejected by the SQL-boundary validator. These are
	// the characters that could break out of the single-quoted JSONB key
	// literal, plus leading-trailing-dot / double-dot grammar violations.
	//
	// "" and "a[0]" are deliberately NOT here (they used to be): the
	// validator now delegates to spi.ValidateFilterPath, the one filter-path
	// grammar (docs/cloud-parity/path-grammar.md section 9), which accepts
	// both — "" is the legal empty path the AND/OR tree operators carry, and
	// "a[0]" is a legal positional array subscript, exactly the form this
	// change teaches jsonbExtractText/jsonbExtractJSONB to render as an
	// integer accessor. See TestJsonbExtract_RendersSubscript in
	// query_planner_test.go for the rendering, and
	// TestValidateJSONPath_AcceptsEmpty in path_validation_test.go for why
	// "" is not an injection surface despite being grammar-legal.
	bad := []string{
		".",
		"foo.",
		".bar",
		"a..b",
		"a b",        // whitespace
		"a'b",        // single quote (literal terminator)
		"a\"b",       // double quote
		"a;b",        // semicolon
		"a[-1]",      // negative index — outside the grammar
		"a[",         // unclosed bracket
		"foo\x00bar", // NUL byte
	}
	for _, p := range bad {
		if err := postgres.ValidateJSONPathForTest(p); err == nil {
			t.Errorf("ValidateJSONPathForTest(%q) = nil, want error", p)
		}
	}

	// Inputs that should be accepted. Hyphens are deliberately permitted —
	// '--' is harmless INSIDE a single-quoted literal (SQL comments only
	// have meaning outside string context). "" and "a[0]"/"a[*]" are
	// accepted per the one filter-path grammar (see the "bad" comment above).
	good := []string{
		"",
		"variantId",
		"a.b.c",
		"foo_bar",
		"foo-bar",
		"a--b", // hyphens allowed; safe inside the quoted literal
		"a123.b456",
		"a[0]",
		"a[*]",
	}
	for _, p := range good {
		if err := postgres.ValidateJSONPathForTest(p); err != nil {
			t.Errorf("ValidateJSONPathForTest(%q) = %v, want nil", p, err)
		}
	}
}

func TestPostgresGroupedStats_DeclinesInvalidGroupPath(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"x": 1})

	ga := store.(spi.GroupedAggregator)
	// Inject a malformed path that the SQL boundary must reject (belt-and-braces).
	_, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "bad'path"}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if err == nil {
		t.Fatalf("expected error for malformed group path, got nil")
	}
}

// A malformed group path or aggregate field is refused with
// ErrInvalidFilterPath also when the filter has a residual, for which
// GroupedAggregate declines. Reported as a decline, the request would be
// streamed, and the streaming tally resolves the malformed path to nothing and
// puts every entity in the null bucket.
func TestPostgresGroupedAggregate_GroupAndAggregatePathsValidatedBeforeDeclines(t *testing.T) {
	residual := spi.Filter{Op: spi.FilterMatchesRegex, Source: spi.SourceData, Path: "tag", Value: "^x$", Declared: []spi.DataType{spi.String}}

	cases := []struct {
		name  string
		group []spi.GroupExpr
		aggs  []spi.AggregateExpr
	}{
		{
			"malformed group path behind the residual-filter decline",
			[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "foo';x"}},
			nil,
		},
		{
			"malformed aggregate field behind the residual-filter decline",
			[]spi.GroupExpr{{Kind: spi.GroupExprState}},
			[]spi.AggregateExpr{{Op: spi.AggSum, Field: "pri ce", Alias: "s"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, store, ctx := gsNewStore(t)
			gsSave(t, ctx, store, "a", "available", map[string]any{"price": 150.0})

			ga := store.(spi.GroupedAggregator)
			_, err := ga.GroupedAggregate(ctx, gsModel, tc.group, residual,
				spi.GroupedAggregationsOptions{MaxBuckets: 10, Aggregations: tc.aggs})
			if !errors.Is(err, postgres.ErrInvalidFilterPath) {
				t.Fatalf("got %v, want ErrInvalidFilterPath", err)
			}
			if errors.Is(err, spi.ErrAggregationNotPushdownable) {
				t.Errorf("a malformed path must not be reported as a pushdown decline: %v", err)
			}
		})
	}
}
