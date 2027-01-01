package sqlite_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// TestLargeCondition: a condition selects the entities it matches, now and at
// an instant, joined by OR or by AND, with the most entries SQL is given and
// with the 10,000 a request may have, nested as deep as a request may.
func TestLargeCondition(t *testing.T) {
	factory := newSqliteTxFactory(t)
	ctx := testCtx("large-condition")
	ref := spi.ModelRef{EntityName: "large", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, factory, ctx, ref)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for id, data := range map[string]string{"in": `{"n":9999,"s":"x"}`, "out": `{"n":10000,"s":"x"}`} {
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: ref}, Data: []byte(data)}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	entries := func(n int, op spi.FilterOp, entry func(i int) spi.Filter) spi.Filter {
		group := spi.Filter{Op: op, Children: make([]spi.Filter, n)}
		for i := range group.Children {
			group.Children[i] = entry(i)
		}
		return group
	}
	leaf := func(op spi.FilterOp, value int) spi.Filter {
		return spi.Filter{Op: op, Source: spi.SourceData, Path: "n", Value: json.Number(strconv.Itoa(value)), Declared: []spi.DataType{spi.Integer}}
	}
	at := time.Now().Add(time.Second)
	filters := map[string]spi.Filter{}
	for _, n := range []int{800, 801, 10_000} {
		// The entity in the condition holds 9,999, the other one 10,000.
		filters[fmt.Sprintf("OR of %d", n)] = entries(n, spi.FilterOr, func(i int) spi.Filter { return leaf(spi.FilterEq, 9_999-i) })
		filters[fmt.Sprintf("AND of %d", n)] = entries(n, spi.FilterAnd, func(i int) spi.Filter { return leaf(spi.FilterLt, 10_000+i) })
	}
	// SQL still applies the condition beside an OR that is too large for it.
	beside := spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{filters["OR of 801"], leaf(spi.FilterLte, 9_999)}}
	filters["OR of 801 and another"] = beside
	candidates, _, err := sqlite.SearchCandidateIDsForTest(factory, ctx, "large-condition", ref, beside, nil)
	if err != nil || len(candidates) != 1 {
		t.Errorf("SQL selects %v (%v), want one entity", candidates, err)
	}
	// Nested conditions, each group of two entries.
	in := leaf(spi.FilterEq, 9_999)
	pair := func(op spi.FilterOp, a, b spi.Filter) spi.Filter {
		return spi.Filter{Op: op, Children: []spi.Filter{a, b}}
	}
	ors, alternating, long := in, in, entries(400, spi.FilterOr, func(i int) spi.Filter { return leaf(spi.FilterEq, 9_999-i) })
	for i := range 48 {
		ors, long = pair(spi.FilterOr, ors, in), pair(spi.FilterOr, long, in)
		alternating = pair([]spi.FilterOp{spi.FilterOr, spi.FilterAnd}[i%2], alternating, in)
	}
	filters["48 nested ORs"], filters["48 alternating ORs and ANDs"], filters["48 ORs around 400"] = ors, alternating, long
	var tree func(depth, i int) spi.Filter
	tree = func(depth, i int) spi.Filter {
		if depth == 0 {
			return leaf(spi.FilterEq, 9_999-i)
		}
		return pair(spi.FilterOr, tree(depth-1, 2*i), tree(depth-1, 2*i+1))
	}
	filters["tree of ORs"] = tree(8, 0)
	for name, filter := range filters {
		for when, pit := range map[string]*time.Time{"now": nil, "at an instant": &at} {
			t.Run(name+", "+when, func(t *testing.T) {
				got, err := store.Search(ctx, filter, spi.SearchOptions{ModelName: ref.EntityName, ModelVersion: ref.ModelVersion, PointInTime: pit, Limit: 10})
				if err != nil {
					t.Fatalf("%.300s", err.Error())
				}
				if len(got) != 1 || got[0].Meta.ID != "in" {
					t.Errorf("%d entities, want the one in the condition", len(got))
				}
			})
		}
	}
}
