package sqlite_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// gsModel is the canonical (entity, version) pair for grouped-stats tests.
var gsModel = spi.ModelRef{EntityName: "Item", ModelVersion: "1"}

// gsNewStore creates a fresh SQLite store factory + EntityStore for grouped-stats tests.
func gsNewStore(t *testing.T) (*sqlite.StoreFactory, spi.EntityStore, context.Context) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "grouped_stats_test.db")

	factory, err := sqlite.NewStoreFactoryForTest(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("create factory: %v", err)
	}
	t.Cleanup(func() { factory.Close() })

	ctx := testCtx("tenant-1")
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	spitest.EnsureLockedModel(t, factory, ctx, gsModel)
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

func TestSqliteIterate_StreamsAllEntitiesForModel(t *testing.T) {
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

func TestSqliteIterate_FilterPushdown(t *testing.T) {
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

// TestSqliteIterate_RejectsUnevaluableFilter pins the propagation of
// spi.Prepare's error through the non-tx Iterate path (planFor): a leaf
// spi.Prepare genuinely cannot evaluate must fail Iterate outright, not
// silently stream zero rows.
func TestSqliteIterate_RejectsUnevaluableFilter(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"name": "x"})

	it := store
	iter, err := it.Iterate(ctx, gsModel, spi.Filter{
		Op: spi.FilterLike, Source: spi.SourceData, Path: "name",
		Value: `a\`, Declared: []spi.DataType{spi.String},
	}, spi.IterateOptions{})
	// Drain and close defensively: if the guard under test regressed and
	// Iterate wrongly succeeded, an undrained cursor would leak resources
	// instead of failing cleanly right here.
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

func TestSqliteIterate_ResidualApplied(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"city": "Berlin", "tag": "x"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"city": "Berlin", "tag": "y"})

	it := store
	// MatchesRegex is non-pushable in sqlite planner — forces residual evaluation.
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

func TestSqliteIterate_CtxCancellation(t *testing.T) {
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

// TestSqliteIterate_InTxOverlay pins the D11 RYW contract: under an
// active transaction, the iterator MUST reflect buffered writes
// (tx.Buffer) and MUST hide buffered deletes (tx.Deletes). Pre-fix the
// sqlite Iterate queried the `entities` table directly and missed both,
// silently violating the cross-backend RYW promise (memory has always
// handled this correctly; sqlite was the regression).
func TestSqliteIterate_InTxOverlay(t *testing.T) {
	factory, store, ctx := gsNewStore(t)

	// Seed two committed entities, one of which we'll delete inside tx.
	gsSave(t, ctx, store, "e-keep", "available", map[string]any{"x": 1})
	gsSave(t, ctx, store, "e-delete", "available", map[string]any{"x": 2})

	tm, err := factory.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	_, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	// In-tx: add a new entity (visible) and delete e-delete (hidden).
	gsSave(t, txCtx, store, "e-new", "available", map[string]any{"x": 99})
	if err := store.Delete(txCtx, "e-delete"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	it := store
	iter, err := it.Iterate(txCtx, gsModel, spi.Filter{}, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()

	seen := map[string]bool{}
	for iter.Next() {
		seen[iter.Entity().Meta.ID] = true
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter err: %v", err)
	}
	if !seen["e-keep"] {
		t.Errorf("e-keep should be visible (committed, not deleted)")
	}
	if !seen["e-new"] {
		t.Errorf("e-new should be visible (tx.Buffer overlay)")
	}
	if seen["e-delete"] {
		t.Errorf("e-delete should be hidden (tx.Deletes)")
	}
}

// TestSqliteIterate_InTx_RejectsUnevaluableFilter pins the propagation of
// spi.Prepare's error through the in-transaction Iterate overlay branch,
// which prepares the filter directly (no SQL plan at all — see Iterate's
// tx-overlay branch): a leaf spi.Prepare genuinely cannot evaluate must
// fail Iterate outright, not silently materialize an iterator that matches
// nothing.
func TestSqliteIterate_InTx_RejectsUnevaluableFilter(t *testing.T) {
	factory, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "e-keep", "available", map[string]any{"name": "x"})

	tm, err := factory.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	_, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	it := store
	iter, iterErr := it.Iterate(txCtx, gsModel, spi.Filter{
		Op: spi.FilterLike, Source: spi.SourceData, Path: "name",
		Value: `a\`, Declared: []spi.DataType{spi.String},
	}, spi.IterateOptions{})
	// Drain and close defensively — see TestSqliteIterate_RejectsUnevaluableFilter.
	if iter != nil {
		for iter.Next() {
		}
		if iterErr == nil {
			iterErr = iter.Err()
		}
		_ = iter.Close()
	}
	if iterErr == nil {
		t.Fatal("in-tx Iterate must fail on an unevaluable filter, not silently materialize an empty match set")
	}
	if !errors.Is(iterErr, spi.ErrUnevaluableLeaf) {
		t.Errorf("err = %v, want errors.Is(err, spi.ErrUnevaluableLeaf)", iterErr)
	}
}

// TestSqliteIterate_InTxPlusPointInTime_CommittedOnly pins the
// contract from plugins/sqlite/grouped_stats.go: when a tx is active AND
// PointInTime is requested, the iterator reads committed history at that
// instant and ignores the ambient transaction — the tx buffer is not
// overlaid. The in-tx, non-PIT branch in Iterate is gated on
// `opts.PointInTime == nil`, so the PIT path falls through to the plain
// historical-read query.
//
// A read at an instant is committed-only by definition (the instant is a
// consistency time, which a transaction's uncommitted writes are not part
// of), and counts and grouped stats at an instant behave the same way. If
// this test starts failing because buffered writes become visible at an
// instant inside a tx, update the godoc and the help topic together.
func TestSqliteIterate_InTxPlusPointInTime_CommittedOnly(t *testing.T) {
	factory, store, ctx := gsNewStore(t)

	// Seed a committed entity well in the past so a PIT capture after the
	// commit reliably observes it.
	gsSave(t, ctx, store, "e-committed", "available", map[string]any{"x": 1})

	// Sleep briefly so the PIT capture is strictly after the commit's
	// micro-timestamp; the entity_versions search uses strict <= PIT.
	time.Sleep(10 * time.Millisecond)
	pit := time.Now() // realtime: an instant after the commit

	tm, err := factory.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	_, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	// In-tx: save a buffered entity that would be visible under the
	// non-PIT branch (TestSqliteIterate_InTxOverlay pins that path).
	gsSave(t, txCtx, store, "e-buffered", "available", map[string]any{"x": 99})

	it := store
	iter, err := it.Iterate(txCtx, gsModel, spi.Filter{}, spi.IterateOptions{PointInTime: &pit})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()

	ids := map[string]bool{}
	for iter.Next() {
		ids[iter.Entity().Meta.ID] = true
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter err: %v", err)
	}

	// Contract: e-buffered must NOT surface on the in-tx + PIT path, even
	// though it would on the non-PIT in-tx path. If this fires, the behaviour
	// changed — keep code + docs in sync.
	if ids["e-buffered"] {
		t.Fatalf("buffered entity surfaced on in-tx + PIT path — a read at an instant is committed-only; update both code and docs together")
	}
	// Sanity: the committed entity is visible from the historical snapshot.
	if !ids["e-committed"] {
		t.Errorf("e-committed should be visible from the historical entity_versions snapshot at pit=%v", pit)
	}
}

// TestSqliteGroupedAggregate_InTxBufferedWritesVisible asserts the
// observable RYW contract from the GroupedAggregate entry-point (the
// streaming-tally fallback the service layer takes when a tx is active).
// Pre-fix, sqlite's Iterate ignored tx.Buffer / tx.Deletes, so the
// streaming tally over Iterate misreported counts inside a tx.
func TestSqliteGroupedAggregate_InTxBufferedWritesVisible(t *testing.T) {
	factory, store, ctx := gsNewStore(t)

	// Seed 3 committed entities in state "committed".
	for i := 0; i < 3; i++ {
		gsSave(t, ctx, store, fmt.Sprintf("c-%d", i), "committed", map[string]any{"x": i})
	}

	tm, err := factory.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	_, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	// In-tx: add 2 entities in state "buffered".
	for i := 0; i < 2; i++ {
		gsSave(t, txCtx, store, fmt.Sprintf("b-%d", i), "buffered", map[string]any{"x": i})
	}

	// Iterate-driven tally: walk the iterator and tally by state — that's
	// what the service-layer streaming fallback does inside a tx.
	it := store
	iter, err := it.Iterate(txCtx, gsModel, spi.Filter{}, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()
	counts := map[string]int{}
	for iter.Next() {
		counts[iter.Entity().Meta.State]++
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter err: %v", err)
	}
	if counts["committed"] != 3 {
		t.Errorf("committed count = %d, want 3 (visible from snapshot)", counts["committed"])
	}
	if counts["buffered"] != 2 {
		t.Errorf("buffered count = %d, want 2 (visible from tx.Buffer overlay)", counts["buffered"])
	}
}

func TestSqliteIterate_CloseIdempotent(t *testing.T) {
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

// TestSqliteGroupedAggregate_RejectsUnevaluableFilter pins the propagation
// of spi.Prepare's error through GroupedAggregate's planFor call: a leaf
// spi.Prepare genuinely cannot evaluate must fail the aggregation outright,
// not silently bucket zero entities.
func TestSqliteGroupedAggregate_RejectsUnevaluableFilter(t *testing.T) {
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

func TestSqliteGroupedAggregate_PushesCountByState(t *testing.T) {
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

func TestSqliteGroupedAggregate_DeclinesStdev(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 1.0})

	ga := store.(spi.GroupedAggregator)
	_, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{
			MaxBuckets: 10,
			Aggregations: []spi.AggregateExpr{
				{Op: spi.AggStdev, Field: "price", Alias: "stdev_price"},
			},
		},
	)
	if !errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Fatalf("got %v, want ErrAggregationNotPushdownable", err)
	}
}

// TestSqliteGroupedAggregate_StdevClassification pins the ORDER in which
// GroupedAggregate's two pre-checks fire when a stdev aggregation and a
// malformed filter path arrive together.
//
// A malformed path is a client error and must be classified identically on
// every backend. postgres validates the filter paths before it looks at the
// aggregations (it has native STDDEV and declines nothing on that axis), so
// sqlite must validate first too — otherwise the same request answers
// "not pushdownable" here and "invalid filter path" there, and the service
// layer's ErrAggregationNotPushdownable fallthrough would go on to stream a
// filter it should have rejected outright.
//
// The valid-path half is the control: with a well-formed path, AggStdev must
// still decline, because sqlite has no numerically-safe native STDDEV.
func TestSqliteGroupedAggregate_StdevClassification(t *testing.T) {
	stdev := []spi.AggregateExpr{{Op: spi.AggStdev, Field: "price", Alias: "stdev_price"}}

	t.Run("MalformedPathBeatsStdevDecline", func(t *testing.T) {
		_, store, ctx := gsNewStore(t)
		gsSave(t, ctx, store, "a", "available", map[string]any{"price": 1.0})

		ga := store.(spi.GroupedAggregator)
		_, err := ga.GroupedAggregate(ctx, gsModel,
			[]spi.GroupExpr{{Kind: spi.GroupExprState}},
			spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "foo';x", Value: "y"},
			spi.GroupedAggregationsOptions{MaxBuckets: 10, Aggregations: stdev},
		)
		if !errors.Is(err, spi.ErrInvalidFilterPath) {
			t.Fatalf("got %v, want ErrInvalidFilterPath", err)
		}
		if errors.Is(err, spi.ErrAggregationNotPushdownable) {
			t.Errorf("a malformed path must not be reported as a pushdown decline: %v", err)
		}
	})

	// An unknown meta filter path is refused by spi.Prepare, the same class
	// postgres and memory answer, and that refusal also comes before the
	// stdev decline.
	t.Run("UnknownMetaPathBeatsStdevDecline", func(t *testing.T) {
		_, store, ctx := gsNewStore(t)
		gsSave(t, ctx, store, "a", "available", map[string]any{"price": 1.0})

		ga := store.(spi.GroupedAggregator)
		_, err := ga.GroupedAggregate(ctx, gsModel,
			[]spi.GroupExpr{{Kind: spi.GroupExprState}},
			spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "version", Value: "1", Declared: []spi.DataType{spi.String}},
			spi.GroupedAggregationsOptions{MaxBuckets: 10, Aggregations: stdev},
		)
		if !errors.Is(err, spi.ErrUnevaluableLeaf) {
			t.Fatalf("got %v, want ErrUnevaluableLeaf", err)
		}
		if errors.Is(err, spi.ErrAggregationNotPushdownable) {
			t.Errorf("an unknown meta path must not be reported as a pushdown decline: %v", err)
		}
	})

	t.Run("ValidPathStillDeclinesStdev", func(t *testing.T) {
		_, store, ctx := gsNewStore(t)
		gsSave(t, ctx, store, "a", "available", map[string]any{"price": 1.0, "tag": "x"})

		ga := store.(spi.GroupedAggregator)
		_, err := ga.GroupedAggregate(ctx, gsModel,
			[]spi.GroupExpr{{Kind: spi.GroupExprState}},
			spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "tag", Value: "x", Declared: []spi.DataType{spi.String}},
			spi.GroupedAggregationsOptions{MaxBuckets: 10, Aggregations: stdev},
		)
		if !errors.Is(err, spi.ErrAggregationNotPushdownable) {
			t.Fatalf("got %v, want ErrAggregationNotPushdownable", err)
		}
	})

	// A malformed path is a client error at an instant too: validation runs
	// before any pushdown decision, point in time or not.
	t.Run("MalformedPathAtAnInstantIsAPathError", func(t *testing.T) {
		_, store, ctx := gsNewStore(t)
		gsSave(t, ctx, store, "a", "available", map[string]any{"price": 1.0})

		at := time.Now() // realtime: an instant after the seeded commit
		ga := store.(spi.GroupedAggregator)
		_, err := ga.GroupedAggregate(ctx, gsModel,
			[]spi.GroupExpr{{Kind: spi.GroupExprState}},
			spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "foo';x", Value: "y"},
			spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: &at},
		)
		if err == nil || errors.Is(err, spi.ErrAggregationNotPushdownable) {
			t.Fatalf("got %v, want the malformed-path error, not a pushdown decline", err)
		}
	})
}

func TestSqliteGroupedAggregate_DeclinesOnResidualFilter(t *testing.T) {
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

// A comparison of numbers is pushed, but its SQL selects too many rows and the
// plan keeps a residual. A native GROUP BY cannot apply the residual after it
// has aggregated, so GroupedAggregate declines as it does for a filter that is
// not pushed at all. TestSqliteGroupedAggregate_PushesExactFilters is the
// other side of the rule.
func TestSqliteGroupedAggregate_DeclinesOnSoundSupersetComparisonFilter(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 100.0})
	gsSave(t, ctx, store, "b", "available", map[string]any{"price": 150.0})
	gsSave(t, ctx, store, "c", "allocated", map[string]any{"price": 50.0})

	ga := store.(spi.GroupedAggregator)
	_, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{Op: spi.FilterGt, Source: spi.SourceData, Path: "price", Value: 100.0, Declared: []spi.DataType{spi.Double}},
		spi.GroupedAggregationsOptions{MaxBuckets: 10},
	)
	if !errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Fatalf("got %v, want ErrAggregationNotPushdownable (the plan of a numeric comparison has a residual)", err)
	}
}

// An exact plan with comparisons aggregates natively, over current state and at
// an instant: text in the data, a boolean, and metadata. The number 5 and the
// text "5" are different values to it.
func TestSqliteGroupedAggregate_PushesExactFilters(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"tag": "5", "on": true})
	gsSave(t, ctx, store, "b", "available", map[string]any{"tag": "5", "on": false})
	gsSave(t, ctx, store, "c", "allocated", map[string]any{"tag": "5", "on": true})
	gsSave(t, ctx, store, "d", "available", map[string]any{"tag": 5, "on": true})
	gsSave(t, ctx, store, "e", "available", map[string]any{"tag": "50", "on": "true"})

	text := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "tag", Value: "5", Declared: []spi.DataType{spi.String}}
	on := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "on", Value: true, Declared: []spi.DataType{spi.Boolean}}
	state := spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "state", Value: "available", Declared: []spi.DataType{spi.String}}
	before := spi.Filter{Op: spi.FilterLt, Source: spi.SourceMeta, Path: "creationDate", Value: "2999-01-01T00:00:00Z", Declared: []spi.DataType{spi.ZonedDateTime}}
	at := time.Now().Add(time.Minute) // realtime: an instant after every seeded commit
	for _, tc := range []struct {
		name   string
		filter spi.Filter
		want   map[string]int64
	}{
		{"text", text, map[string]int64{"available": 2, "allocated": 1}},
		{"boolean", on, map[string]int64{"available": 2, "allocated": 1}},
		{"text, boolean, state and date", spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{text, on, state, before}}, map[string]int64{"available": 1}},
	} {
		for _, pit := range []*time.Time{nil, &at} {
			res, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel,
				[]spi.GroupExpr{{Kind: spi.GroupExprState}}, tc.filter,
				spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: pit})
			if err != nil {
				t.Fatalf("%s, at an instant: %v: %v", tc.name, pit != nil, err)
			}
			got := map[string]int64{}
			for _, b := range res {
				k, _ := b.GroupKey[0].Value.(string)
				got[k] = b.Count
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s, at an instant: %v: counts = %v, want %v", tc.name, pit != nil, got, tc.want)
			}
		}
	}
}

// The native GROUP BY answers as the Go tally the service falls back to, which
// defines the result. A value's key has its type, so the numbers 5 and 5.0
// share a bucket and the text "5" has its own; null, an object, an array, a
// missing field and the empty state have the key null. Only a JSON number within
// binary64 counts towards an aggregate, and a bucket without one has null.
//
// GroupedAggregate has no other path: where it does not aggregate in SQL it
// returns ErrAggregationNotPushdownable, which fails the test.
func TestSqliteGroupedAggregate_AnswersAsTheTally(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for i, e := range []struct{ state, v string }{
		{"open", `true`}, {"open", `false`}, {"open", `5`}, {"open", `"5"`}, {"open", `5.0`}, {"open", `2`},
		{"open", `null`}, {"open", `{"x":1}`}, {"open", `[1]`}, {"open", ""}, {"open", `"abc"`}, {"open", `"7"`},
		{"open", `1e400`}, {"open", `-1e400`},
		{"", `true`}, {"", `"7"`},
		{"low", `-9223372036854775808`},
	} {
		doc := map[string]any{"kind": "k"}
		if e.v != "" {
			doc["v"] = json.RawMessage(e.v)
		}
		gsSave(t, ctx, store, fmt.Sprintf("e%02d", i), e.state, doc)
	}

	type bucket struct {
		count              int64
		sum, avg, min, max any
	}
	none := func(count int64) bucket { return bucket{count: count} }
	one := func(count int64, x float64) bucket { return bucket{count, x, x, x, x} }
	const minLong = float64(-9223372036854775808)
	groupings := []struct {
		name string
		by   spi.GroupExpr
		want map[any]bucket
	}{
		{"by value", spi.GroupExpr{Kind: spi.GroupExprDataPath, Path: "v"}, map[any]bucket{
			nil: none(4), true: none(2), false: none(1), json.Number("5"): {2, 10.0, 5.0, 5.0, 5.0}, "5": none(1), json.Number("2"): one(1, 2),
			"abc": none(1), "7": none(2), json.Number("1e400"): none(1), json.Number("-1e400"): none(1), json.Number("-9223372036854775808"): one(1, minLong),
		}},
		{"by state", spi.GroupExpr{Kind: spi.GroupExprState}, map[any]bucket{
			"open": {14, 12.0, 4.0, 2.0, 5.0}, nil: none(2), "low": one(1, minLong),
		}},
	}
	at := time.Now().Add(time.Minute) // realtime: an instant after every seeded commit
	exact := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "kind", Value: "k", Declared: []spi.DataType{spi.String}}
	for _, g := range groupings {
		for _, read := range []struct {
			name   string
			filter spi.Filter
			pit    *time.Time
		}{
			{"no condition", spi.Filter{}, nil},
			{"exact condition", exact, nil},
			{"no condition, at an instant", spi.Filter{}, &at},
			{"exact condition, at an instant", exact, &at},
		} {
			t.Run(g.name+"/"+read.name, func(t *testing.T) {
				res, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel, []spi.GroupExpr{g.by}, read.filter,
					spi.GroupedAggregationsOptions{MaxBuckets: 100, PointInTime: read.pit, Aggregations: []spi.AggregateExpr{
						{Op: spi.AggSum, Field: "v", Alias: "sum"}, {Op: spi.AggAvg, Field: "v", Alias: "avg"},
						{Op: spi.AggMin, Field: "v", Alias: "min"}, {Op: spi.AggMax, Field: "v", Alias: "max"},
					}})
				if err != nil {
					t.Fatalf("GroupedAggregate: %v", err)
				}
				got := map[any]bucket{}
				for _, b := range res {
					key := b.GroupKey[0].Value
					if _, twice := got[key]; twice {
						t.Errorf("two buckets have the key %v", key)
					}
					got[key] = bucket{b.Count, b.Aggregations["sum"], b.Aggregations["avg"], b.Aggregations["min"], b.Aggregations["max"]}
				}
				for key, want := range g.want {
					if got[key] != want {
						t.Errorf("bucket %#v = %v, want %v", key, got[key], want)
					}
					delete(got, key)
				}
				for key, b := range got {
					t.Errorf("unexpected bucket %#v = %v", key, b)
				}
			})
		}
	}
}

// A presence test alone is an exact plan, so the aggregate runs as a native
// GROUP BY.
func TestSqliteGroupedAggregate_UsesNativeGroupByOnIsNullOnlyFilter(t *testing.T) {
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
		t.Fatalf("GroupedAggregate: %v (want native pushdown to succeed — IsNull is EXACT)", err)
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

// The decline above is needed for a correct count. price = 100 is on the
// operand of >: the kernel refuses it, while the pushed range, which has a
// margin around the operand, selects it. Iterate, which the caller tallies
// from after a decline, re-checks every candidate and leaves those rows out.
func TestSqliteGroupedAggregate_StreamingFallbackCorrectAtSoundSupersetBoundary(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "boundary-1", "available", map[string]any{"price": 100.0})
	gsSave(t, ctx, store, "boundary-2", "available", map[string]any{"price": 100.0})
	gsSave(t, ctx, store, "above", "available", map[string]any{"price": 150.0})
	gsSave(t, ctx, store, "below", "allocated", map[string]any{"price": 50.0})

	filter := spi.Filter{Op: spi.FilterGt, Source: spi.SourceData, Path: "price", Value: 100.0, Declared: []spi.DataType{spi.Double}}

	it := store
	iter, err := it.Iterate(ctx, gsModel, filter, spi.IterateOptions{})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer iter.Close()
	counts := map[string]int{}
	for iter.Next() {
		counts[iter.Entity().Meta.State]++
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter err: %v", err)
	}
	// Only price = 150 is above the operand; the pushed range also selects the
	// two rows with price = 100, which the re-check leaves out.
	if counts["available"] != 1 {
		t.Errorf("available count = %d, want 1 (only price=150; the two price=100 boundary rows must be excluded by the kernel re-check)", counts["available"])
	}
	if counts["allocated"] != 0 {
		t.Errorf("allocated count = %d, want 0", counts["allocated"])
	}
}

// At an instant the aggregate is pushed down over the version snapshot: the
// buckets carry the counts and sums of what was live then, and a data-field
// filter and group key resolve over the snapshot's data.
func TestSqliteGroupedAggregate_PointInTimePushesDown(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 10.0, "tag": "x"})
	gsSave(t, ctx, store, "b", "available", map[string]any{"price": 20.0, "tag": "y"})
	gsSave(t, ctx, store, "c", "allocated", map[string]any{"price": 5.0})

	pit := time.Now().Add(time.Minute) // realtime: an instant after every seeded commit
	ga := store.(spi.GroupedAggregator)
	aggs := []spi.AggregateExpr{{Op: spi.AggSum, Field: "price", Alias: "sum_price"}}

	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: &pit, Aggregations: aggs},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate at an instant: %v", err)
	}
	counts, sums := map[string]int64{}, map[string]float64{}
	for _, b := range res {
		k, _ := b.GroupKey[0].Value.(string)
		counts[k] = b.Count
		sums[k], _ = b.Aggregations["sum_price"].(float64)
	}
	if counts["available"] != 2 || sums["available"] != 30.0 || counts["allocated"] != 1 || sums["allocated"] != 5.0 {
		t.Errorf("counts=%v sums=%v, want available 2/30 and allocated 1/5", counts, sums)
	}

	// A pushed (exact) data filter resolves over the snapshot's data.
	res, err = ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{Op: spi.FilterIsNull, Source: spi.SourceData, Path: "tag"},
		spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: &pit, Aggregations: aggs},
	)
	if err != nil {
		t.Fatalf("filtered GroupedAggregate at an instant: %v", err)
	}
	if len(res) != 1 || res[0].Count != 1 || res[0].Aggregations["sum_price"] != 5.0 {
		t.Errorf("filtered buckets = %+v, want one bucket of 1 entity summing 5", res)
	}

	// A data-path group key resolves over the snapshot's data.
	res, err = ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "tag"}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: &pit, Aggregations: aggs},
	)
	if err != nil {
		t.Fatalf("data-path GroupedAggregate at an instant: %v", err)
	}
	if len(res) != 3 {
		t.Errorf("data-path buckets = %+v, want 3 (x, y, and the tag-less entity)", res)
	}
}

// An instant before an entity existed does not see it, and a deleted entity is
// not counted at an instant after the delete.
func TestSqliteGroupedAggregate_PointInTimeExcludesLaterAndDeleted(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "available", map[string]any{"price": 1.0})
	before := time.Now().Add(-time.Hour) // realtime: an instant before the seeded commit
	ga := store.(spi.GroupedAggregator)
	res, err := ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: &before},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 0 {
		t.Errorf("buckets before the entity existed = %+v, want none", res)
	}
	if err := store.Delete(ctx, "a"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	after := time.Now().Add(time.Minute) // realtime: an instant after the delete
	res, err = ga.GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprState}},
		spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10, PointInTime: &after},
	)
	if err != nil {
		t.Fatalf("GroupedAggregate: %v", err)
	}
	if len(res) != 0 {
		t.Errorf("buckets after the delete = %+v, want none", res)
	}
}

func TestSqliteGroupedAggregate_Sum(t *testing.T) {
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

func TestSqliteGroupedAggregate_CardinalityExceeded(t *testing.T) {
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

func TestSqliteGroupedAggregate_DataPathGroupBy(t *testing.T) {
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

// TestSqliteGroupedAggregate_NonScalarCoercesToNull pins the D4 fix on the
// native SQL pushdown path: when the runtime value at a scalar JSONPath is
// actually an object or array, the group-key MUST coerce to nil so it
// merges with explicit-null/missing buckets — matching the streaming-tally
// path's gjson.JSON → nil behaviour.
//
// Pre-fix, json_extract(data, '$.tag') on an object returns the JSON text
// '{"x":"gamma"}' as a string, producing distinct buckets per object content.
// Post-fix, the SELECT/GROUP BY wraps the extraction with a json_type check
// that returns NULL for object/array values.
func TestSqliteGroupedAggregate_NonScalarCoercesToNull(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	// Two scalar values + two object values at the same path. The two
	// objects differ in content; if the fix is missing they'd produce two
	// distinct non-null buckets instead of folding into a single null bucket.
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

// TestSqliteGroupedAggregate_NonScalarArrayCoercesToNull mirrors the
// object case for arrays — both gjson.JSON shapes must coerce to nil
// per D4.
func TestSqliteGroupedAggregate_NonScalarArrayCoercesToNull(t *testing.T) {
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

// TestSqliteGroupedAggregate_NonScalarNestedPathCoercesToNull verifies the
// fix wraps the leaf extraction in nested-path group expressions too.
func TestSqliteGroupedAggregate_NonScalarNestedPathCoercesToNull(t *testing.T) {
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

// TestSqliteGroupedAggregate_GroupAndAggregatePathsValidatedBeforeDeclines:
// GroupExpr.Path and AggregateExpr.Field were validated inside
// groupExprToSQL / aggregateExprToSQL, which the stdev and residual-filter
// declines return before ever reaching. So a malformed group path plus a stdev
// aggregation (or a residual filter) answered ErrAggregationNotPushdownable,
// while the memory backend — which validates both unconditionally — answered
// ErrInvalidFilterPath for the same request. The service layer then streams a
// request it should have refused, and gjson resolves the malformed path to
// nothing, bucketing every entity as null: a wrong-but-available answer to a
// question the caller never asked.
//
// Validation now sits with validateFilterPaths, before every decline, point in
// time or not (MalformedPathAtAnInstantIsAPathError above pins the instant).
func TestSqliteGroupedAggregate_GroupAndAggregatePathsValidatedBeforeDeclines(t *testing.T) {
	badGroup := []spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "foo';x"}}
	goodGroup := []spi.GroupExpr{{Kind: spi.GroupExprState}}
	stdev := []spi.AggregateExpr{{Op: spi.AggStdev, Field: "price", Alias: "s"}}
	badAgg := []spi.AggregateExpr{{Op: spi.AggSum, Field: "pri ce", Alias: "s"}}
	// The plan of a numeric comparison has a residual, which is the other
	// reason to decline.
	residual := spi.Filter{Op: spi.FilterGt, Source: spi.SourceData, Path: "price", Value: 100.0, Declared: []spi.DataType{spi.Double}}

	cases := []struct {
		name   string
		group  []spi.GroupExpr
		filter spi.Filter
		aggs   []spi.AggregateExpr
	}{
		{"malformed group path behind the stdev decline", badGroup, spi.Filter{}, stdev},
		{"malformed group path behind the residual-filter decline", badGroup, residual, nil},
		{"malformed aggregate field behind the stdev decline", goodGroup, spi.Filter{}, append(append([]spi.AggregateExpr{}, badAgg...), stdev...)},
		{"malformed aggregate field behind the residual-filter decline", goodGroup, residual, badAgg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, store, ctx := gsNewStore(t)
			gsSave(t, ctx, store, "a", "available", map[string]any{"price": 150.0})

			ga := store.(spi.GroupedAggregator)
			_, err := ga.GroupedAggregate(ctx, gsModel, tc.group, tc.filter,
				spi.GroupedAggregationsOptions{MaxBuckets: 10, Aggregations: tc.aggs})
			if !errors.Is(err, spi.ErrInvalidFilterPath) {
				t.Fatalf("got %v, want ErrInvalidFilterPath", err)
			}
			if errors.Is(err, spi.ErrAggregationNotPushdownable) {
				t.Errorf("a malformed path must not be reported as a pushdown decline: %v", err)
			}
		})
	}
}

// SQLite's SUM and AVG over REAL keep a running sum, which can leave the range
// of binary64 on the way to a result within it: AVG of 1e308 and 1e308 is
// +Inf, and so is SUM of 1e308, 1e308 and -1e308 when -1e308 comes last. The
// native answer is then a number that is not finite, which the service
// answers through its tally, never a finite wrong value; now and at an
// instant. A finite result is answered in SQL.
func TestSqliteGroupedAggregate_ExtremeValuesTrueOrNonFinite(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for _, d := range []struct{ id, doc string }{
		{"a", `{"x":1e308}`}, {"b", `{"x":1e308}`},
		{"c", `{"y":1e308}`}, {"d", `{"y":1e308}`}, {"e", `{"y":-1e308}`},
		{"f", `{"z":1e300}`}, {"g", `{"z":2e300}`},
	} {
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: d.id, ModelRef: gsModel, State: "s"}, Data: []byte(d.doc)}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	at := time.Now().Add(time.Minute) // realtime: an instant after every seeded commit
	aggregate := func(op spi.AggregateOp, field string, pit *time.Time) float64 {
		t.Helper()
		res, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel, []spi.GroupExpr{{Kind: spi.GroupExprState}}, spi.Filter{},
			spi.GroupedAggregationsOptions{PointInTime: pit, MaxBuckets: 10, Aggregations: []spi.AggregateExpr{{Op: op, Field: field, Alias: "a"}}})
		if err != nil || len(res) != 1 {
			t.Fatalf("%s of %s (at %v): %+v, %v", op, field, pit, res, err)
		}
		got, _ := res[0].Aggregations["a"].(float64)
		return got
	}
	for _, pit := range []*time.Time{nil, &at} {
		for _, tc := range []struct {
			op    spi.AggregateOp
			field string
			want  float64
		}{
			{spi.AggAvg, "x", 1e308},
			{spi.AggSum, "y", 1e308},
			{spi.AggAvg, "y", 1e308 / 3},
			{spi.AggSum, "x", math.Inf(1)},
		} {
			got := aggregate(tc.op, tc.field, pit)
			switch {
			case math.IsInf(tc.want, 0):
				// A result beyond float64 is infinite, with its sign.
				if !math.IsInf(got, int(math.Copysign(1, tc.want))) {
					t.Errorf("%s of %s (at %v) = %v, want %v", tc.op, tc.field, pit, got, tc.want)
				}
			case math.IsInf(got, 0) || math.IsNaN(got):
				// The service answers this through its tally.
			case math.Abs(got-tc.want) > 1e-12*math.Abs(tc.want):
				t.Errorf("%s of %s (at %v) = %v, want %v or a number that is not finite", tc.op, tc.field, pit, got, tc.want)
			}
		}
		if got := aggregate(spi.AggAvg, "z", pit); got != 1.5e300 {
			t.Errorf("avg of 1e300 and 2e300 (at %v) = %v, want 1.5e300", pit, got)
		}
	}
}

// A number SQLite may read differently from the Go tally (20 or more digits:
// a long coefficient, or a value next to the float64 limit) gives
// the tally's aggregate or one that is not finite, which the service answers
// through its tally. The tally reads a JSON number correctly rounded, and
// leaves out one beyond float64.
func TestSqliteGroupedAggregate_LongNumberIsTheTallysOrNotFinite(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	far := "0." + strings.Repeat("0", 10000) + "1e100000" // 1e89999
	cases := []struct {
		name, literal string
		want          any // the tally's sum, min and max: nil when left out
	}{
		{"above the limit", "1.79769313486231580794e308", nil},
		{"below the limit", "1.79769313486231580793e308", math.MaxFloat64},
		{"beyond float64, long", far, nil},
		{"long coefficient", "0.1234567890123456789012345", 0.1234567890123456789012345},
	}
	for i, c := range cases {
		doc := fmt.Sprintf(`{"case":%q,"x":%s}`, c.name, c.literal)
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("e%d", i), ModelRef: gsModel, State: "s"}, Data: []byte(doc)}); err != nil {
			t.Fatalf("Save %s: %v", c.name, err)
		}
	}
	at := time.Now().Add(time.Minute) // realtime: an instant after every seeded commit
	for _, pit := range []*time.Time{nil, &at} {
		res, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel,
			[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "case"}}, spi.Filter{},
			spi.GroupedAggregationsOptions{PointInTime: pit, MaxBuckets: 10, Aggregations: []spi.AggregateExpr{
				{Op: spi.AggSum, Field: "x", Alias: "sum"}, {Op: spi.AggMin, Field: "x", Alias: "min"}, {Op: spi.AggMax, Field: "x", Alias: "max"},
			}})
		if err != nil {
			t.Fatalf("GroupedAggregate (at %v): %v", pit, err)
		}
		if len(res) != len(cases) {
			t.Fatalf("GroupedAggregate (at %v): %d buckets, want %d", pit, len(res), len(cases))
		}
		for _, b := range res {
			name := b.GroupKey[0].Value
			var want any
			for _, c := range cases {
				if c.name == name {
					want = c.want
				}
			}
			for _, alias := range []string{"sum", "min", "max"} {
				got := b.Aggregations[alias]
				if f, ok := got.(float64); ok && (math.IsInf(f, 0) || math.IsNaN(f)) {
					continue // The service answers this through its tally.
				}
				if got != want {
					t.Errorf("%s of %v (at %v) = %v, want %v or a number that is not finite", alias, name, pit, got, want)
				}
			}
		}
	}
}
