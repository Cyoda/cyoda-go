package postgres_test

import (
	"errors"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// What a stored value compares, sorts and groups as is the conformance suite's
// to hold (TestConformance, with the kernel as the measure). Here is what it
// leaves open: which groupings by dates this backend declines.

// PostgreSQL has a group per spelling of a date. Counts of one date's spellings
// are added up; their aggregates are not, so such a request is declined, and a
// request whose dates have one spelling each is answered.
func TestPostgresGroupedAggregate_SpellingsOfADate(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	groupBy := []spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "v", Declared: []spi.DataType{spi.ZonedDateTime}}}
	group := func(bound int, aggs ...spi.AggregateExpr) ([]spi.GroupedAggregateBucket, error) {
		return store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel, groupBy, spi.Filter{},
			spi.GroupedAggregationsOptions{MaxBuckets: bound, Aggregations: aggs})
	}
	sum := spi.AggregateExpr{Op: spi.AggSum, Field: "n", Alias: "sum"}
	const first, second = "2024-01-01T00:00:00Z", "2025-01-01T00:00:00Z"
	check := func(got []spi.GroupedAggregateBucket, err error, counts map[any]int64, sums map[any]any) {
		t.Helper()
		if err != nil || len(got) != len(counts) {
			t.Fatalf("groups = %v, %v; want the counts %v", got, err, counts)
		}
		for _, b := range got {
			key := b.GroupKey[0].Value
			if b.Count != counts[key] || b.Aggregations["sum"] != sums[key] {
				t.Errorf("group %v = %d, sum %v; want %d, %v", key, b.Count, b.Aggregations["sum"], counts[key], sums[key])
			}
		}
	}

	gsSave(t, ctx, store, "a", "S", map[string]any{"v": first, "n": 1})
	gsSave(t, ctx, store, "b", "S", map[string]any{"v": first, "n": 2.5})
	gsSave(t, ctx, store, "c", "S", map[string]any{"v": second, "n": 4})
	got, err := group(2, sum)
	check(got, err, map[any]int64{first: 2, second: 1}, map[any]any{first: 3.5, second: 4.0})

	gsSave(t, ctx, store, "d", "S", map[string]any{"v": "2024-01-01T01:00:00+01:00", "n": 8})
	gsSave(t, ctx, store, "e", "S", map[string]any{"v": "2024-01-01T00:00Z", "n": 16})
	got, err = group(4)
	check(got, err, map[any]int64{first: 4, second: 1}, map[any]any{})
	if got, err := group(4, sum); !errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Errorf("a sum over three spellings = %v, %v; want ErrAggregationNotPushdownable", got, err)
	}

	// The statement stops at three of the four spellings, so the groups and
	// their counts are not known: the bound is not exceeded for certain.
	if got, err := group(2); !errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Errorf("four spellings of two dates over a bound of 2 = %v, %v; want ErrAggregationNotPushdownable", got, err)
	}
	if got, err := group(1); err == nil {
		t.Errorf("two groups over a bound of 1 = %v, want an error", got)
	}
}
