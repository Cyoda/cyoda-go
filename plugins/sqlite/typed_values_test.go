package sqlite_test

import (
	"errors"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// What a stored value compares, sorts and groups as is the conformance suite's
// to hold (TestConformance, with the kernel as the measure). Here is what it
// leaves open: this backend answers a grouping by dates itself.

// SQLite groups by the kernel's key, so the spellings of one date are one group
// from the start: a request over them is answered whatever it asks for and
// however close its bound is, where a backend may decline it.
func TestGroupedAggregate_DatesAreAnsweredNatively(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for id, doc := range map[string]map[string]any{
		"a": {"v": "2024-01-01T00:00:00Z", "n": 1},
		"b": {"v": "2024-01-01T01:00:00+01:00", "n": 2.5},
		"c": {"v": "2024-01-01T00:00Z", "n": 4},
		"d": {"v": "2025-01-01T00:00:00Z", "n": 8},
		"e": {"v": "2025-01-01T00:00:00.000Z"},
	} {
		gsSave(t, ctx, store, id, "S", doc)
	}
	group := func(bound int) ([]spi.GroupedAggregateBucket, error) {
		return store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel,
			[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "v", Declared: []spi.DataType{spi.ZonedDateTime}}}, spi.Filter{},
			spi.GroupedAggregationsOptions{MaxBuckets: bound, Aggregations: []spi.AggregateExpr{{Op: spi.AggSum, Field: "n", Alias: "sum"}}})
	}
	got, err := group(2)
	if err != nil {
		t.Fatalf("two groups within a bound of 2: %v", err)
	}
	want := map[any]struct {
		count int64
		sum   float64
	}{"2024-01-01T00:00:00Z": {3, 7.5}, "2025-01-01T00:00:00Z": {2, 8}}
	for _, b := range got {
		key := b.GroupKey[0].Value
		if w, ok := want[key]; !ok || b.Count != w.count || b.Aggregations["sum"] != w.sum {
			t.Errorf("group %v = %d, sum %v; want %+v", key, b.Count, b.Aggregations["sum"], w)
		}
		delete(want, key)
	}
	if len(want) > 0 {
		t.Errorf("groups missing: %v", want)
	}
	if got, err := group(1); !errors.Is(err, spi.ErrGroupCardinalityExceeded) {
		t.Errorf("two groups over a bound of 1 = %v, %v; want ErrGroupCardinalityExceeded", got, err)
	}
}

// The function that keys a value inside the statement does not know the path.
// The error of a stale schema names it all the same.
func TestGroupedAggregate_StaleSchemaNamesThePath(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	gsSave(t, ctx, store, "a", "S", map[string]any{"due": map[string]any{"at": "2024-01-01"}})
	_, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "due.at"}}, spi.Filter{}, spi.GroupedAggregationsOptions{MaxBuckets: 10})
	if !errors.Is(err, spi.ErrStaleSchema) || !strings.Contains(err.Error(), `"due.at"`) {
		t.Errorf("err = %v, want ErrStaleSchema on \"due.at\"", err)
	}
}
