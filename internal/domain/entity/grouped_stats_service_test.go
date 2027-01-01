package entity_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/entity"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// fakeIterable serves Iterate and nothing else, and genuinely applies the Filter
// it is handed — via spi.Prepare(flt).Match, the same kernel a real backend's
// Iterate uses — rather than recording it and returning every row regardless.
//
// It enforces the filter it is handed, as a real backend's Iterate does: the
// tally trusts the store to have filtered.
type fakeIterable struct {
	// Embedded nil: only Iterate is ever called on this double, and a
	// panic on any other EntityStore method is the assertion that stays
	// true. Iterate below shadows the embedded interface's own.
	spi.EntityStore
	entities []*spi.Entity
	lastFlt  spi.Filter
	// iterErr, when set, is returned from the yielded fakeIter's Err()
	// after Next() runs dry — models a mid-stream driver failure (e.g.
	// a scan-budget sentinel) surfacing after iteration completes.
	iterErr error
}

func (f *fakeIterable) Iterate(_ context.Context, _ spi.ModelRef, flt spi.Filter, _ spi.IterateOptions) (spi.Iterator, error) {
	f.lastFlt = flt
	pf, err := spi.Prepare(flt)
	if err != nil {
		return nil, err
	}
	rows := make([]*spi.Entity, 0, len(f.entities))
	for _, e := range f.entities {
		if pf.Match(e.Data, e.Meta) {
			rows = append(rows, e)
		}
	}
	return &fakeIter{rows: rows, err: f.iterErr}, nil
}

type fakeIter struct {
	rows []*spi.Entity
	idx  int
	err  error
}

func (i *fakeIter) Next() bool {
	if i.err != nil || i.idx >= len(i.rows) {
		return false
	}
	i.idx++
	return true
}
func (i *fakeIter) Entity() *spi.Entity { return i.rows[i.idx-1] }
func (i *fakeIter) Err() error          { return i.err }
func (i *fakeIter) Close() error        { return nil }

// closeStickyIter models the trap tallyStreaming's iterator drain used to
// have (M4, final review): some iterator implementations only surface a
// sticky scan error once Close() has run — Err() returns nil beforehand.
// Reading Err() before Close() (the pre-fix ordering: a bare
// `defer iter.Close()` registered ahead of a same-function `iter.Err()`
// call that ran first) would see the stale nil and miss the failure
// entirely; reading it after Close() (the fix) observes it.
type closeStickyIter struct {
	rows      []*spi.Entity
	idx       int
	stickyErr error
	err       error
	closed    bool
}

func (i *closeStickyIter) Next() bool {
	if i.idx >= len(i.rows) {
		return false
	}
	i.idx++
	return true
}
func (i *closeStickyIter) Entity() *spi.Entity { return i.rows[i.idx-1] }
func (i *closeStickyIter) Err() error          { return i.err }
func (i *closeStickyIter) Close() error {
	if !i.closed {
		i.closed = true
		i.err = i.stickyErr
	}
	return nil
}

// closeStickyIterable serves Iterate and nothing else, always yielding a
// closeStickyIter over rows.
type closeStickyIterable struct {
	// Embedded nil: see fakeIterable.
	spi.EntityStore
	rows      []*spi.Entity
	stickyErr error
}

func (f *closeStickyIterable) Iterate(_ context.Context, _ spi.ModelRef, _ spi.Filter, _ spi.IterateOptions) (spi.Iterator, error) {
	return &closeStickyIter{rows: f.rows, stickyErr: f.stickyErr}, nil
}

// fakeAggregator satisfies only spi.GroupedAggregator (and embeds an Iterable
// when tests want both capabilities).
type fakeAggregator struct {
	called  bool
	buckets []spi.GroupedAggregateBucket
	err     error
}

func (f *fakeAggregator) GroupedAggregate(
	_ context.Context,
	_ spi.ModelRef,
	_ []spi.GroupExpr,
	_ spi.Filter,
	_ spi.GroupedAggregationsOptions,
) ([]spi.GroupedAggregateBucket, error) {
	f.called = true
	if f.err != nil {
		return nil, f.err
	}
	return f.buckets, nil
}

// dualBackend satisfies BOTH Iterable and GroupedAggregator.
type dualBackend struct {
	*fakeIterable
	*fakeAggregator
}

// newStreamingStatsFixture builds a service + streaming-only (Iterable)
// store whose iterator's Err() returns iterErr once Next() runs dry —
// used to exercise sentinel classification for errors surfaced from the
// streaming fallback path.
func newStreamingStatsFixture(t *testing.T, iterErr error) (
	svc *entity.GroupedStatsService,
	ctx context.Context,
	store *fakeIterable,
	model spi.ModelRef,
	req *entity.ValidatedGroupedStatsRequest,
) {
	t.Helper()
	svc = entity.NewGroupedStatsService(10000, newFixedConsistency())
	ctx = context.Background()
	store = &fakeIterable{iterErr: iterErr}
	model = spi.ModelRef{}
	req = &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	return svc, ctx, store, model, req
}

func TestQueryGroupedStats_FallsBackToStreaming(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
		{Meta: spi.EntityMeta{State: "allocated"}, Data: []byte(`{}`)},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("got %d buckets, want 2", len(buckets))
	}
	// total count check: 2 + 1 = 3
	var total int64
	for _, b := range buckets {
		total += b.Count
	}
	if total != 3 {
		t.Fatalf("total count %d, want 3", total)
	}
}

func TestQueryGroupedStats_PrefersPushdownWhenAvailable(t *testing.T) {
	agg := &fakeAggregator{
		buckets: []spi.GroupedAggregateBucket{
			{GroupKey: []spi.GroupKeyEntry{{Path: "state", Value: "available"}}, Count: 42},
			{GroupKey: []spi.GroupKeyEntry{{Path: "state", Value: "allocated"}}, Count: 7},
		},
	}
	iter := &fakeIterable{entities: []*spi.Entity{
		{Meta: spi.EntityMeta{State: "should-not-be-seen"}, Data: []byte(`{}`)},
	}}
	dual := dualBackend{fakeIterable: iter, fakeAggregator: agg}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), dual, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !agg.called {
		t.Fatal("GroupedAggregate was not called even though backend supports pushdown")
	}
	if len(buckets) != 2 {
		t.Fatalf("got %d buckets, want 2", len(buckets))
	}
	// Sorted by count desc.
	if buckets[0].Count != 42 || buckets[1].Count != 7 {
		t.Fatalf("buckets not sorted by count desc: %+v", buckets)
	}
}

func TestQueryGroupedStats_PushdownNotPushdownableFallsBackToStreaming(t *testing.T) {
	agg := &fakeAggregator{err: spi.ErrAggregationNotPushdownable}
	iter := &fakeIterable{entities: []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
		{Meta: spi.EntityMeta{State: "allocated"}, Data: []byte(`{}`)},
	}}
	dual := dualBackend{fakeIterable: iter, fakeAggregator: agg}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), dual, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !agg.called {
		t.Fatal("GroupedAggregate should have been attempted")
	}
	if len(buckets) != 2 {
		t.Fatalf("streaming fallback should have produced 2 buckets, got %d", len(buckets))
	}
}

func TestQueryGroupedStats_PushdownArbitraryErrorPropagates(t *testing.T) {
	wantErr := errors.New("boom")
	agg := &fakeAggregator{err: wantErr}
	iter := &fakeIterable{entities: []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
	}}
	dual := dualBackend{fakeIterable: iter, fakeAggregator: agg}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	_, err := svc.QueryGroupedStats(context.Background(), dual, spi.ModelRef{}, nil, req, nil)
	if !errors.Is(err, wantErr) {
		t.Fatalf("want %v, got %v", wantErr, err)
	}
	// Arbitrary storage/driver errors must NOT be classified as an
	// AppError — otherwise the handler's default 500 fallback would be
	// bypassed and an unrecognized failure would surface as a 4xx.
	var appErr *common.AppError
	if errors.As(err, &appErr) {
		t.Errorf("arbitrary storage error must NOT be wrapped as AppError (would become 4xx): %v", err)
	}
}

// TestQueryGroupedStats_CloseOnlySurfacedErrorFailsQuery pins the fix for
// M4 (final review): tallyStreaming used to read iter.Err() before the
// deferred iter.Close() ran, so an error that only becomes visible via
// Err() after Close() (closeStickyIter's shape — see its doc comment) was
// silently missed and the query returned success. Reordering to read Err()
// after Close() runs surfaces it.
func TestQueryGroupedStats_CloseOnlySurfacedErrorFailsQuery(t *testing.T) {
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	stickyErr := errors.New("driver error surfaced only at Close")
	store := &closeStickyIterable{
		rows:      []*spi.Entity{{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)}},
		stickyErr: stickyErr,
	}

	_, err := svc.QueryGroupedStats(context.Background(), store, spi.ModelRef{}, nil, req, nil)
	if err == nil {
		t.Fatal("expected the Close()-only-surfaced error to fail the query, got nil (success) — a silent scan truncation")
	}
	if !errors.Is(err, stickyErr) {
		t.Errorf("got %v, want an error wrapping/matching stickyErr", err)
	}
}

func TestQueryGroupedStats_InTransactionSkipsPushdown(t *testing.T) {
	agg := &fakeAggregator{} // would succeed; we assert it's NOT called
	iter := &fakeIterable{entities: []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
	}}
	dual := dualBackend{fakeIterable: iter, fakeAggregator: agg}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	tx := &spi.TransactionState{ID: "tx-test"}
	ctx := spi.WithTransaction(context.Background(), tx)
	buckets, err := svc.QueryGroupedStats(ctx, dual, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if agg.called {
		t.Fatal("GroupedAggregate must NOT be called inside an active transaction (D11)")
	}
	if len(buckets) != 1 {
		t.Fatalf("streaming path should have yielded 1 bucket, got %d", len(buckets))
	}
}

func TestQueryGroupedStats_CardinalityExceeded(t *testing.T) {
	rows := make([]*spi.Entity, 0, 5)
	for i := 0; i < 5; i++ {
		rows = append(rows, &spi.Entity{
			Meta: spi.EntityMeta{State: fmt.Sprintf("state-%d", i)},
			Data: []byte(`{}`),
		})
	}
	svc := entity.NewGroupedStatsService(3, newFixedConsistency()) // ceiling = 3
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	_, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil)
	if !errors.Is(err, spi.ErrGroupCardinalityExceeded) {
		t.Fatalf("want ErrGroupCardinalityExceeded, got %v", err)
	}
}

func TestQueryGroupedStats_StreamingWithFilterPushdown(t *testing.T) {
	// Valid condition that translates to a Filter cleanly.
	cond := json.RawMessage(`{
		"type": "simple",
		"jsonPath": "$.color",
		"operatorType": "EQUALS",
		"value": "red"
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"red"}`)},
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"red"}`)},
	}
	iter := &fakeIterable{entities: rows}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	// fakeIterable genuinely applies the pushed Filter (spi.Prepare(flt).Match),
	// and the pushdown Filter's Declared type comes from fields: an EQUALS leaf
	// with no declared type degrades to non-match in the shared kernel. Declare
	// $.color so the two matching rows below are actually evaluated as matches,
	// not merely returned unfiltered by the store.
	fields := map[string]schema.FieldDescriptor{
		"$.color": {Path: "$.color", Types: []spi.DataType{spi.String}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, fields, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Filter was pushable: should have been passed to the iterator.
	if iter.lastFlt.Op == "" {
		t.Fatal("expected pushable filter passed to Iterate, got zero-value")
	}
	if len(buckets) != 1 || buckets[0].Count != 2 {
		t.Fatalf("buckets = %+v, want one bucket count=2", buckets)
	}
}

// TestQueryGroupedStats_WildcardArrayPathConditionPushesDown: a condition on a
// wildcard array path translates like any other, and the store receives it as
// its filter. fakeIterable enforces the filter it is handed, so the pushed
// filter is what excludes the second row.
func TestQueryGroupedStats_WildcardArrayPathConditionPushesDown(t *testing.T) {
	cond := json.RawMessage(`{
		"type": "simple",
		"jsonPath": "$.items[*].name",
		"operatorType": "EQUALS",
		"value": "keep"
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"items":[{"name":"keep"}]}`)},
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"items":[{"name":"drop"}]}`)},
	}
	iter := &fakeIterable{entities: rows}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	// The filter's declared types come from fields; without one the kernel
	// refuses the leaf.
	fields := map[string]schema.FieldDescriptor{
		"$.items[*].name": {Path: "$.items[*].name", Types: []spi.DataType{spi.String}, IsArray: true},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, fields, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Critically, Iterate must have been called with the pushed-down Filter,
	// not a zero-value one — the condition is pushable now.
	if iter.lastFlt.Op == "" {
		t.Fatal("expected the pushable filter passed to Iterate, got zero-value")
	}
	if len(buckets) != 1 || buckets[0].Count != 1 {
		t.Fatalf("buckets = %+v, want one bucket count=1 (the pushed filter excluded the second row)", buckets)
	}
}

// TestQueryGroupedStats_TallyTrustsTheTranslatedFilter pins that the tally
// hands the store the filter the condition translated to and then counts what
// comes back, without re-deciding per row. fakeIterable enforces the filter,
// so a tally that dropped it would count every row.
func TestQueryGroupedStats_TallyTrustsTheTranslatedFilter(t *testing.T) {
	cond := json.RawMessage(`{
		"type": "simple",
		"jsonPath": "$.color",
		"operatorType": "EQUALS",
		"value": "red"
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"red"}`)},
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"red"}`)},
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"blue"}`)},
	}
	iter := &fakeIterable{entities: rows}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	// The filter's declared types come from fields; without one the kernel
	// refuses the leaf.
	fields := map[string]schema.FieldDescriptor{
		"$.color": {Path: "$.color", Types: []spi.DataType{spi.String}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, fields, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 1 || buckets[0].Count != 2 {
		t.Fatalf("buckets = %+v, want one bucket count=2 (the two red rows)", buckets)
	}
}

// A function clause reaching the grouped-stats service would be a boundary
// bug — search.ValidateCondition rejects it first. Defence in depth: if one
// ever does, it must fail closed rather than silently produce buckets over an
// unevaluated predicate.
func TestQueryGroupedStats_FunctionConditionFailsClosed(t *testing.T) {
	cond := json.RawMessage(`{"type":"function","function":{"name":"any-fn"}}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	if _, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil); err == nil {
		t.Fatal("expected a function condition to fail closed, got nil")
	}
}

func TestQueryGroupedStats_AggregationsViaStreaming(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"v":10}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"v":20}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"v":30}`)},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
		Aggregations: []entity.AggregationExprValidated{
			{Op: entity.AggSum, Field: "$.v", Alias: "sum_v"},
			{Op: entity.AggAvg, Field: "$.v", Alias: "avg_v"},
		},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 1 {
		t.Fatalf("want 1 bucket, got %d", len(buckets))
	}
	if got := buckets[0].Aggregations["sum_v"]; got != 60.0 {
		t.Fatalf("sum_v = %v, want 60", got)
	}
	if got := buckets[0].Aggregations["avg_v"]; got != 20.0 {
		t.Fatalf("avg_v = %v, want 20", got)
	}
}

func TestQueryGroupedStats_GroupByNumberProducesMultipleBuckets(t *testing.T) {
	// Each distinct number is a group, and its key is a JSON number.
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"tier":1}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"tier":1}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"tier":2}`)},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{Path: "$.tier"}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("got %d buckets, want 2 (one per distinct numeric value)", len(buckets))
	}
	// Sorted count desc — first bucket should be tier=1 with count 2.
	if buckets[0].Count != 2 || buckets[1].Count != 1 {
		t.Fatalf("bucket counts = [%d, %d], want [2, 1]", buckets[0].Count, buckets[1].Count)
	}
	if got := buckets[0].GroupKey[0].Value; got != json.Number("1") {
		t.Fatalf("buckets[0] groupKey value = %v (%T), want the number 1", got, got)
	}
	if got := buckets[1].GroupKey[0].Value; got != json.Number("2") {
		t.Fatalf("buckets[1] groupKey value = %v (%T), want the number 2", got, got)
	}
}

func TestQueryGroupedStats_GroupByBoolProducesMultipleBuckets(t *testing.T) {
	// true and false are two groups, and their keys are JSON booleans.
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"premium":true}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"premium":false}`)},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{Path: "$.premium"}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("got %d buckets, want 2 (one per distinct bool value)", len(buckets))
	}
	// With equal counts the key decides: false before true.
	if got := buckets[0].GroupKey[0].Value; got != false {
		t.Fatalf("buckets[0] groupKey value = %v (%T), want false", got, got)
	}
	if got := buckets[1].GroupKey[0].Value; got != true {
		t.Fatalf("buckets[1] groupKey value = %v (%T), want true", got, got)
	}
}

func TestQueryGroupedStats_NonScalarRuntimeValueCoercesToNull(t *testing.T) {
	// D4: object/array runtime values DO coerce to null (this protects
	// D4's actual intent — only non-scalar values collapse).
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"variantId":{"x":1}}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"variantId":[1,2,3]}`)},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{Path: "$.variantId"}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 1 {
		t.Fatalf("got %d buckets, want 1 (object + array both coerce to null)", len(buckets))
	}
	if buckets[0].Count != 2 {
		t.Fatalf("bucket count = %d, want 2", buckets[0].Count)
	}
	if got := buckets[0].GroupKey[0].Value; got != nil {
		t.Fatalf("groupKey value = %v (%T), want nil (D4 null coercion)", got, got)
	}
}

func TestQueryGroupedStats_PushdownPropagatesCardinalityError(t *testing.T) {
	// If the pushdown plugin itself reports cardinality exceeded, surface
	// that — do NOT silently fall back to streaming (streaming would re-do
	// the same work and likely fail too, but more importantly the plugin's
	// signal is authoritative).
	agg := &fakeAggregator{err: spi.ErrGroupCardinalityExceeded}
	iter := &fakeIterable{}
	dual := dualBackend{fakeIterable: iter, fakeAggregator: agg}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	_, err := svc.QueryGroupedStats(context.Background(), dual, spi.ModelRef{}, nil, req, nil)
	if !errors.Is(err, spi.ErrGroupCardinalityExceeded) {
		t.Fatalf("want ErrGroupCardinalityExceeded, got %v", err)
	}
}

// TestQueryGroupedStats_InvalidFilterPathMapsTo400 pins the missing arm of
// classifyGroupedStatsError. spi.ErrInvalidFilterPath is the cross-backend
// sentinel a plugin returns when a path it was handed is not the model's path
// syntax — malformed CLIENT input, reaching the plugin's backstop. Returned
// unclassified it became a 500 plus a support ticket, on the same input
// /search answers 400 INVALID_FIELD_PATH for.
func TestQueryGroupedStats_InvalidFilterPathMapsTo400(t *testing.T) {
	agg := &fakeAggregator{err: fmt.Errorf("plugin detail: %w", spi.ErrInvalidFilterPath)}
	iter := &fakeIterable{}
	dual := dualBackend{fakeIterable: iter, fakeAggregator: agg}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
	}
	_, err := svc.QueryGroupedStats(context.Background(), dual, spi.ModelRef{}, nil, req, nil)

	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("want *common.AppError, got %T: %v", err, err)
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != common.ErrCodeInvalidFieldPath {
		t.Errorf("got %d/%q, want 400/%s", appErr.Status, appErr.Code, common.ErrCodeInvalidFieldPath)
	}
	if !errors.Is(err, spi.ErrInvalidFilterPath) {
		t.Errorf("errors.Is(err, ErrInvalidFilterPath) = false; WithCause must preserve the sentinel")
	}
}

// TestQueryGroupedStats_ValidTemporalConditionStillSucceeds guards against
// an over-broad fix: a well-formed temporal lifecycle condition (valid
// comparison operator + offset-bearing RFC3339 operand) must still succeed.
func TestQueryGroupedStats_ValidTemporalConditionStillSucceeds(t *testing.T) {
	cond := json.RawMessage(`{
		"type": "lifecycle",
		"field": "creationDate",
		"operatorType": "GREATER_THAN",
		"value": "2021-01-01T00:00:00Z"
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
	}
	iter := &fakeIterable{entities: rows}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	_, err := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, nil, req, nil)
	if err != nil {
		t.Fatalf("unexpected error for valid temporal condition: %v", err)
	}
}

// TestQueryGroupedStats_ValidDataConditionStillSucceeds guards against an
// over-broad fix: a well-formed data-field condition must still succeed
// even though grouped-stats' service layer runs
// search.ValidateConditionValueTypes with a nil fields map (data-field checks
// are skipped without one).
func TestQueryGroupedStats_ValidDataConditionStillSucceeds(t *testing.T) {
	cond := json.RawMessage(`{
		"type": "simple",
		"jsonPath": "$.color",
		"operatorType": "EQUALS",
		"value": "red"
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"red"}`)},
	}
	iter := &fakeIterable{entities: rows}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	// fakeIterable genuinely applies the pushed Filter, whose Declared type
	// comes from fields: an EQUALS leaf with no declared type degrades to
	// non-match in the shared kernel. Declare $.color so the bucket-count
	// assertion below exercises a real match, not an unfiltered pass-through.
	fields := map[string]schema.FieldDescriptor{
		"$.color": {Path: "$.color", Types: []spi.DataType{spi.String}},
	}
	buckets, err := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, fields, req, nil)
	if err != nil {
		t.Fatalf("unexpected error for valid data condition: %v", err)
	}
	if len(buckets) != 1 || buckets[0].Count != 1 {
		t.Fatalf("buckets = %+v, want one bucket count=1", buckets)
	}
}

// TestQueryGroupedStats_ValidRegexStillSucceeds guards against an
// over-broad fix: a well-formed MATCHES_PATTERN must still succeed.
func TestQueryGroupedStats_ValidRegexStillSucceeds(t *testing.T) {
	cond := json.RawMessage(`{
		"type": "simple",
		"jsonPath": "$.color",
		"operatorType": "MATCHES_PATTERN",
		"value": "^r.*$"
	}`)
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"red"}`)},
	}
	iter := &fakeIterable{entities: rows}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy:   []entity.GroupExprValidated{{IsState: true}},
		Condition: mustParseCond(t, []byte(cond)),
	}
	fields := map[string]schema.FieldDescriptor{"$.color": {Path: "$.color", Types: []spi.DataType{spi.String}}}
	buckets, err := svc.QueryGroupedStats(context.Background(), iter, spi.ModelRef{}, fields, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 1 || buckets[0].Count != 1 {
		t.Fatalf("buckets = %+v, want one bucket count=1", buckets)
	}
}

// mustParseCond parses a request condition the way request validation does.
func mustParseCond(t *testing.T, raw []byte) predicate.Condition {
	t.Helper()
	c, err := predicate.ParseCondition(raw)
	if err != nil {
		t.Fatalf("parse condition: %v", err)
	}
	return c
}

// assertFailsAsInternal asserts that a grouped-statistics query failed with an
// error the transport answers through its internal-error path: a 5xx problem
// document with a ticket, never a 4xx and never a 200 with a broken body.
func assertFailsAsInternal(t *testing.T, buckets []entity.GroupedStatsBucket, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("got buckets %+v and no error, want an error for a result that is not a finite number", buckets)
	}
	var appErr *common.AppError
	if errors.As(err, &appErr) && appErr.Status < http.StatusInternalServerError {
		t.Fatalf("got %d %s, want an internal error", appErr.Status, appErr.Code)
	}
}

// An aggregate whose result is not a finite number has no JSON form. A native
// result that is not a finite number may come from a running sum or square
// that left float64 on the way to a finite result, so the request falls back
// to the tally, which answers a finite result; a tally result that is not a
// finite number is the result itself, and the request fails.
func TestQueryGroupedStats_NonFiniteAggregateFails(t *testing.T) {
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
		Aggregations: []entity.AggregationExprValidated{
			{Op: entity.AggSum, Field: "$.v", Alias: "sum_v"},
			{Op: entity.AggStdev, Field: "$.v", Alias: "stdev_v"},
		},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	row := func(v string) *spi.Entity {
		return &spi.Entity{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"v":` + v + `}`)}
	}
	native := func(aggs map[string]any) *fakeAggregator {
		return &fakeAggregator{buckets: []spi.GroupedAggregateBucket{{
			GroupKey:     []spi.GroupKeyEntry{{Path: "state", Value: "x"}},
			Count:        2,
			Aggregations: aggs,
		}}}
	}

	for _, tc := range []struct {
		name string
		aggs map[string]any
	}{
		{"NativeInfinityFallsBackToTally", map[string]any{"sum_v": math.Inf(1), "stdev_v": 1.0}},
		{"NativeNaNFallsBackToTally", map[string]any{"sum_v": 1.0, "stdev_v": math.NaN()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agg := native(tc.aggs)
			store := &fakeIterable{entities: []*spi.Entity{row("1e300"), row("3e300")}}
			buckets, err := svc.QueryGroupedStats(context.Background(), dualBackend{fakeIterable: store, fakeAggregator: agg}, spi.ModelRef{}, nil, req, nil)
			if err != nil {
				t.Fatalf("native %v: %v, want the tally's answer", tc.aggs, err)
			}
			if !agg.called {
				t.Fatal("the native path was not tried")
			}
			if len(buckets) != 1 || buckets[0].Aggregations["sum_v"] != 4e300 {
				t.Errorf("got %+v, want the tally's sum_v 4e300", buckets)
			}
		})
	}
	t.Run("NativeAndTallyBeyondFloat64", func(t *testing.T) {
		agg := native(map[string]any{"sum_v": math.Inf(1), "stdev_v": 0.0})
		store := &fakeIterable{entities: []*spi.Entity{row("1e308"), row("1e308")}}
		buckets, err := svc.QueryGroupedStats(context.Background(), dualBackend{fakeIterable: store, fakeAggregator: agg}, spi.ModelRef{}, nil, req, nil)
		assertFailsAsInternal(t, buckets, err)
	})
	t.Run("TallySumBeyondFloat64", func(t *testing.T) {
		store := &fakeIterable{entities: []*spi.Entity{row("1e308"), row("1e308")}}
		buckets, err := svc.QueryGroupedStats(context.Background(), store, spi.ModelRef{}, nil, req, nil)
		assertFailsAsInternal(t, buckets, err)
	})
	t.Run("TallyStdevBeyondFloat64", func(t *testing.T) {
		store := &fakeIterable{entities: []*spi.Entity{row("-1.7e308"), row("1.7e308")}}
		buckets, err := svc.QueryGroupedStats(context.Background(), store, spi.ModelRef{}, nil, req, nil)
		assertFailsAsInternal(t, buckets, err)
	})
	// The standard deviation of 1e300 and 3e300 is finite, though its squares
	// are not: it is answered.
	t.Run("FiniteResultsAnswer", func(t *testing.T) {
		store := &fakeIterable{entities: []*spi.Entity{row("1e300"), row("3e300")}}
		buckets, err := svc.QueryGroupedStats(context.Background(), store, spi.ModelRef{}, nil, req, nil)
		if err != nil {
			t.Fatalf("finite sum and stdev: %v", err)
		}
		if got := buckets[0].Aggregations["sum_v"]; got != 4e300 {
			t.Errorf("sum_v = %v, want 4e300", got)
		}
		if got, _ := buckets[0].Aggregations["stdev_v"].(float64); math.Abs(got-math.Sqrt2*1e300) > 1e-12*math.Sqrt2*1e300 {
			t.Errorf("stdev_v = %v, want %v", buckets[0].Aggregations["stdev_v"], math.Sqrt2*1e300)
		}
	})
}

// A zero aggregate is answered as 0. Which of -0 and 0 a minimum or a maximum
// keeps depends on the order the numbers are read in, which differs between
// backends and the tally, so the sign of a zero is not part of the answer.
func TestQueryGroupedStats_ZeroIsAnsweredWithoutSign(t *testing.T) {
	req := &entity.ValidatedGroupedStatsRequest{
		GroupBy: []entity.GroupExprValidated{{IsState: true}},
		Aggregations: []entity.AggregationExprValidated{
			{Op: entity.AggMin, Field: "$.v", Alias: "min_v"},
			{Op: entity.AggMax, Field: "$.v", Alias: "max_v"},
		},
	}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	row := func(v string) *spi.Entity {
		return &spi.Entity{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"v":` + v + `}`)}
	}
	negZero := math.Copysign(0, -1)
	assertUnsignedZero := func(t *testing.T, buckets []entity.GroupedStatsBucket, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("QueryGroupedStats: %v", err)
		}
		if len(buckets) != 1 {
			t.Fatalf("got %+v, want one bucket", buckets)
		}
		for _, alias := range []string{"min_v", "max_v"} {
			f, ok := buckets[0].Aggregations[alias].(float64)
			if !ok || f != 0 || math.Signbit(f) {
				t.Errorf("%s = %v, want 0 without a sign", alias, buckets[0].Aggregations[alias])
			}
		}
	}
	t.Run("Native", func(t *testing.T) {
		agg := &fakeAggregator{buckets: []spi.GroupedAggregateBucket{{
			GroupKey:     []spi.GroupKeyEntry{{Path: "state", Value: "x"}},
			Count:        2,
			Aggregations: map[string]any{"min_v": negZero, "max_v": negZero},
		}}}
		buckets, err := svc.QueryGroupedStats(context.Background(), dualBackend{fakeIterable: &fakeIterable{}, fakeAggregator: agg}, spi.ModelRef{}, nil, req, nil)
		if !agg.called {
			t.Fatal("the native path was not tried")
		}
		assertUnsignedZero(t, buckets, err)
	})
	t.Run("Tally", func(t *testing.T) {
		store := &fakeIterable{entities: []*spi.Entity{row("-0"), row("-1e-400")}}
		buckets, err := svc.QueryGroupedStats(context.Background(), store, spi.ModelRef{}, nil, req, nil)
		assertUnsignedZero(t, buckets, err)
	})
}

// TestQueryGroupedStats_TypedKeys: the tally keys a stored value by its type
// and value. The number 5, 5.0 and 5e0 are one group keyed by the number 5,
// the text "5" is another, and keys of one count are ordered numbers by value
// before text, so 9 comes before 10. On the wire the number key is a JSON
// number and the text key a JSON string.
func TestQueryGroupedStats_TypedKeys(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"n":5}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"n":5.0}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"n":5e0}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"n":"5"}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"n":10}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"n":9}`)},
	}
	fields := map[string]schema.FieldDescriptor{
		"$.n": {Path: "$.n", Types: []spi.DataType{spi.Integer, spi.Double, spi.String}},
	}
	req := &entity.ValidatedGroupedStatsRequest{GroupBy: []entity.GroupExprValidated{{Path: "$.n"}}}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: rows}, spi.ModelRef{}, fields, req, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []struct {
		value any
		count int64
	}{{json.Number("5"), 3}, {json.Number("9"), 1}, {json.Number("10"), 1}, {"5", 1}}
	if len(buckets) != len(want) {
		t.Fatalf("got %d buckets %+v, want %d", len(buckets), buckets, len(want))
	}
	for i, w := range want {
		if got := buckets[i].GroupKey[0].Value; got != w.value || buckets[i].Count != w.count {
			t.Errorf("bucket %d = %#v count %d, want %#v count %d", i, got, buckets[i].Count, w.value, w.count)
		}
	}
	raw, err := json.Marshal(buckets)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, s := range []string{`"value":5}`, `"value":"5"}`, `"value":10}`} {
		if !strings.Contains(string(raw), s) {
			t.Errorf("response %s does not hold %s", raw, s)
		}
	}
}

// staleDateRows are entities holding a date at $.d, and staleFields a schema
// older than them: it declares $.d INTEGER, so the date has no type on it.
var staleDateRows = []*spi.Entity{
	{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"d":"2024-06-01"}`)},
	{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"d":"2024-06-01"}`)},
}

var staleFields = map[string]schema.FieldDescriptor{
	"$.d": {Path: "$.d", Types: []spi.DataType{spi.Integer}},
}

var freshFields = map[string]schema.FieldDescriptor{
	"$.d": {Path: "$.d", Types: []spi.DataType{spi.Integer, spi.LocalDate}},
}

// countingRefresh returns a refresh that answers fields and counts its calls.
func countingRefresh(fields map[string]schema.FieldDescriptor, calls *int) func() (map[string]schema.FieldDescriptor, error) {
	return func() (map[string]schema.FieldDescriptor, error) {
		*calls++
		return fields, nil
	}
}

// TestQueryGroupedStats_StaleSchemaRefreshesOnce: a stored value the request's
// schema cannot key (spi.ErrStaleSchema) is keyed on the schema as stored,
// read once.
func TestQueryGroupedStats_StaleSchemaRefreshesOnce(t *testing.T) {
	for name, store := range map[string]spi.EntityStore{
		"tally":  &fakeIterable{entities: staleDateRows},
		"native": staleNativeBackend{fakeIterable: &fakeIterable{entities: staleDateRows}},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			req := &entity.ValidatedGroupedStatsRequest{GroupBy: []entity.GroupExprValidated{{Path: "$.d"}}}
			svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
			buckets, err := svc.QueryGroupedStats(context.Background(), store, spi.ModelRef{}, staleFields, req,
				countingRefresh(freshFields, &calls))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls != 1 {
				t.Errorf("refreshed %d times, want 1", calls)
			}
			if len(buckets) != 1 || buckets[0].Count != 2 || buckets[0].GroupKey[0].Value != "2024-06-01" {
				t.Errorf("buckets %+v, want one group 2024-06-01 of 2", buckets)
			}
		})
	}
}

// staleNativeBackend groups natively: it answers spi.ErrStaleSchema while the
// date at $.d has no declared type, and declines otherwise, so the tally
// answers.
type staleNativeBackend struct{ *fakeIterable }

func (staleNativeBackend) GroupedAggregate(_ context.Context, _ spi.ModelRef, groupBy []spi.GroupExpr, _ spi.Filter, _ spi.GroupedAggregationsOptions) ([]spi.GroupedAggregateBucket, error) {
	if !slices.Contains(groupBy[0].Declared, spi.LocalDate) {
		return nil, fmt.Errorf("%w: group-by path \"d\"", spi.ErrStaleSchema)
	}
	return nil, spi.ErrAggregationNotPushdownable
}

// TestQueryGroupedStats_StaleSchemaPersists_500: a value the stored schema
// cannot key either fails the request as an internal error. It is never keyed
// null, and the detail is not answered.
func TestQueryGroupedStats_StaleSchemaPersists_500(t *testing.T) {
	calls := 0
	req := &entity.ValidatedGroupedStatsRequest{GroupBy: []entity.GroupExprValidated{{Path: "$.d"}}}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: staleDateRows}, spi.ModelRef{}, staleFields, req,
		countingRefresh(staleFields, &calls))
	assertStale500(t, buckets, err)
	if calls != 1 {
		t.Errorf("refreshed %d times, want 1", calls)
	}
}

// TestQueryGroupedStats_StaleSchemaWithNoRefreshLeft_500: a request that has
// refreshed the model already does not refresh again; the stale value fails
// it at once.
func TestQueryGroupedStats_StaleSchemaWithNoRefreshLeft_500(t *testing.T) {
	req := &entity.ValidatedGroupedStatsRequest{GroupBy: []entity.GroupExprValidated{{Path: "$.d"}}}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: staleDateRows}, spi.ModelRef{}, staleFields, req, nil)
	assertStale500(t, buckets, err)
}

// TestQueryGroupedStats_StaleSchemaModelGone_500: a refresh that finds no
// model leaves the value untyped; the request fails as an internal error.
func TestQueryGroupedStats_StaleSchemaModelGone_500(t *testing.T) {
	calls := 0
	req := &entity.ValidatedGroupedStatsRequest{GroupBy: []entity.GroupExprValidated{{Path: "$.d"}}}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: staleDateRows}, spi.ModelRef{}, staleFields, req,
		countingRefresh(nil, &calls))
	assertStale500(t, buckets, err)
}

// TestQueryGroupedStats_StaleSchemaRefreshFails: a refresh that fails fails
// the request with its error, which the transport answers as a 5xx. No
// buckets are answered, and none keyed on the stale schema.
func TestQueryGroupedStats_StaleSchemaRefreshFails(t *testing.T) {
	outage := errors.New("connection refused")
	req := &entity.ValidatedGroupedStatsRequest{GroupBy: []entity.GroupExprValidated{{Path: "$.d"}}}
	svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
	buckets, err := svc.QueryGroupedStats(context.Background(), &fakeIterable{entities: staleDateRows}, spi.ModelRef{}, staleFields, req,
		func() (map[string]schema.FieldDescriptor, error) { return nil, outage })
	if err == nil || buckets != nil {
		t.Fatalf("got buckets %+v and error %v, want the refresh's error", buckets, err)
	}
	if !errors.Is(err, outage) {
		t.Errorf("error %v does not carry the refresh's error", err)
	}
	var appErr *common.AppError
	if errors.As(err, &appErr) && appErr.Status < http.StatusInternalServerError {
		t.Errorf("error %v is a %d; a failed refresh is no client fault", err, appErr.Status)
	}
}

// assertStale500 asserts a 500 whose answer is generic and whose cause is
// spi.ErrStaleSchema.
func assertStale500(t *testing.T, buckets []entity.GroupedStatsBucket, err error) {
	t.Helper()
	var appErr *common.AppError
	if !errors.As(err, &appErr) || appErr.Status != http.StatusInternalServerError {
		t.Fatalf("got buckets %+v and error %v, want a 500", buckets, err)
	}
	if !errors.Is(err, spi.ErrStaleSchema) {
		t.Errorf("error %v does not carry spi.ErrStaleSchema for the log", err)
	}
	if strings.Contains(appErr.Message, "$.d") || strings.Contains(appErr.Message, `"d"`) {
		t.Errorf("answer %q names the path; the detail goes to the log only", appErr.Message)
	}
}

// TestQueryGroupedStats_DateKeysInTimeOrder: groups of one count are ordered
// by key, and date keys by time: a whole second before the same second with a
// fraction, though "08:00:00.5Z" comes first by its bytes. The order is the
// same whether the tally or a native grouping answers.
func TestQueryGroupedStats_DateKeysInTimeOrder(t *testing.T) {
	wantOrder := []any{"2024-06-01T08:00:00Z", "2024-06-01T08:00:00.5Z", "2024-06-01T08:00:01Z"}
	fields := map[string]schema.FieldDescriptor{
		"$.at": {Path: "$.at", Types: []spi.DataType{spi.ZonedDateTime}},
	}
	req := &entity.ValidatedGroupedStatsRequest{GroupBy: []entity.GroupExprValidated{{Path: "$.at"}}}
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"at":"2024-06-01T08:00:01Z"}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"at":"2024-06-01T08:00:00.5Z"}`)},
		{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"at":"2024-06-01T10:00:00+02:00"}`)},
	}
	native := &fakeAggregator{}
	for _, k := range []any{"2024-06-01T08:00:01Z", "2024-06-01T08:00:00.5Z", "2024-06-01T08:00:00Z"} {
		native.buckets = append(native.buckets, spi.GroupedAggregateBucket{GroupKey: []spi.GroupKeyEntry{{Path: "at", Value: k}}, Count: 1})
	}
	for name, store := range map[string]spi.EntityStore{
		"tally":  &fakeIterable{entities: rows},
		"native": dualBackend{fakeIterable: &fakeIterable{}, fakeAggregator: native},
	} {
		t.Run(name, func(t *testing.T) {
			svc := entity.NewGroupedStatsService(10000, newFixedConsistency())
			buckets, err := svc.QueryGroupedStats(context.Background(), store, spi.ModelRef{}, fields, req, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got []any
			for _, b := range buckets {
				got = append(got, b.GroupKey[0].Value)
			}
			if !slices.Equal(got, wantOrder) {
				t.Errorf("keys in the order %v, want %v", got, wantOrder)
			}
		})
	}
}
