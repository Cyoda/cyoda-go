package postgres_test

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

var tallyAggregates = []spi.AggregateExpr{
	{Op: spi.AggSum, Field: "x", Alias: "sum"},
	{Op: spi.AggAvg, Field: "x", Alias: "avg"},
	{Op: spi.AggMin, Field: "x", Alias: "min"},
	{Op: spi.AggMax, Field: "x", Alias: "max"},
	{Op: spi.AggStdev, Field: "x", Alias: "stdev"},
}

// tallyBucket is a group's count and its aggregates, nil where there is none.
type tallyBucket struct {
	count int64
	aggs  map[string]any
}

// typedKey spells a group key with the type of each value, which %#v leaves out
// of a json.Number.
func typedKey(key []any) string {
	k := ""
	for _, v := range key {
		k += fmt.Sprintf("%T(%q) ", v, fmt.Sprint(v))
	}
	return k
}

// tallyOf is what the engine's streaming tally answers for the entities
// Iterate yields (spi.GroupKeyValue, spi.AggregateSample and
// spi.AggregateAccumulator), written out here independently of them. A group
// key is a scalar with its type, a number by its value, and null for anything
// else and for the empty state. An aggregate takes JSON numbers only, as
// binary64, and skips the ones beyond its range.
func tallyOf(t *testing.T, it spi.Iterator, groupBy []spi.GroupExpr) map[string]tallyBucket {
	t.Helper()
	defer it.Close()
	samples, counts := map[string][]float64{}, map[string]int64{}
	value := func(data []byte, path string) (kind, text string, number float64) {
		hops, err := spi.ParseFilterPath(path)
		if err != nil {
			t.Fatalf("path %q: %v", path, err)
		}
		r := spi.ResolvePath(data, hops)[0]
		if !r.Exists() {
			return "Null", "", 0
		}
		if r.Type.String() == "String" {
			return "String", r.String(), 0
		}
		return r.Type.String(), r.Raw, r.Float() // a number is its JSON text
	}
	for it.Next() {
		e := it.Entity()
		key := make([]any, len(groupBy))
		for i, g := range groupBy {
			if g.Kind == spi.GroupExprState {
				if e.Meta.State != "" {
					key[i] = e.Meta.State
				}
				continue
			}
			switch kind, text, _ := value(e.Data, g.Path); kind {
			case "String":
				key[i] = text
			case "True", "False":
				key[i] = kind == "True"
			case "Number":
				n, err := spi.CanonicalNumberKey(text)
				if err != nil {
					t.Fatalf("number %q: %v", text, err)
				}
				key[i] = n
			}
		}
		k := typedKey(key)
		counts[k]++
		if kind, _, x := value(e.Data, "x"); kind == "Number" && !math.IsInf(x, 0) {
			samples[k] = append(samples[k], x)
		}
	}
	if err := it.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	out := map[string]tallyBucket{}
	for k, count := range counts {
		b := tallyBucket{count: count, aggs: map[string]any{"sum": nil, "avg": nil, "min": nil, "max": nil, "stdev": nil}}
		if xs := samples[k]; len(xs) > 0 {
			sum, lo, hi := 0.0, xs[0], xs[0]
			for _, x := range xs {
				sum, lo, hi = sum+x, min(lo, x), max(hi, x)
			}
			mean := sum / float64(len(xs))
			b.aggs["sum"], b.aggs["avg"], b.aggs["min"], b.aggs["max"] = sum, mean, lo, hi
			if len(xs) > 1 {
				squares := 0.0
				for _, x := range xs {
					squares += (x - mean) * (x - mean)
				}
				b.aggs["stdev"] = math.Sqrt(squares / float64(len(xs)-1))
			}
		}
		out[k] = b
	}
	return out
}

// The native GROUP BY answers as the streaming tally does, which also answers
// for the other backends and inside a transaction.
func TestPostgresGroupedAggregate_AnswersAsTheTally(t *testing.T) {
	factory, store, ctx := gsNewStore(t)
	save := func(id, state, doc string) {
		t.Helper()
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: gsModel, State: state}, Data: []byte(doc)}); err != nil {
			t.Fatalf("Save(%s): %v", doc, err)
		}
	}
	values := []string{
		`5`, `"5"`, `5.0`, `2.5`, `-3`, `0`, `"7"`, `"1e3"`, `"abc"`, `""`, `true`, `false`, `"true"`, `null`,
		`{"y":1}`, `{}`, `[1]`, `1e400`, `-1e400`, `1e-400`, `123.456`, `0.1`,
	}
	for i, v := range values {
		for j, state := range []string{"open", "closed", ""} {
			if j == 0 || i%(j+1) == 0 {
				save(fmt.Sprintf("e-%02d-%d", i, j), state, fmt.Sprintf(`{"x":%s,"n":%d}`, v, i))
			}
		}
	}
	save("e-missing", "open", `{"n":1}`)
	pit := dbNow(t, ctx, postgres.PoolForTest(factory))
	save("e-00-0", "closed", `{"x":1000,"n":100}`)
	save("e-later", "open", `{"x":"7","n":100}`)

	ga := store.(spi.GroupedAggregator)
	for fname, filter := range map[string]spi.Filter{
		"no condition":    {},
		"exact condition": {Op: spi.FilterGte, Source: spi.SourceData, Path: "n", Value: 3.0, Declared: []spi.DataType{spi.Integer}},
		"numbers only":    {Op: spi.FilterGte, Source: spi.SourceData, Path: "x", Value: -10.0, Declared: []spi.DataType{spi.Double}},
	} {
		for gname, groupBy := range map[string][]spi.GroupExpr{
			"state":       {{Kind: spi.GroupExprState}},
			"x":           {{Kind: spi.GroupExprDataPath, Path: "x"}},
			"state and x": {{Kind: spi.GroupExprState}, {Kind: spi.GroupExprDataPath, Path: "x"}},
		} {
			for tname, at := range map[string]*time.Time{"current": nil, "at an instant": &pit} {
				t.Run(fname+"/"+gname+"/"+tname, func(t *testing.T) {
					// No decline: the answer is the native statement's.
					res, err := ga.GroupedAggregate(ctx, gsModel, groupBy, filter,
						spi.GroupedAggregationsOptions{PointInTime: at, MaxBuckets: 1000, Aggregations: tallyAggregates})
					if err != nil {
						t.Fatalf("GroupedAggregate: %v", err)
					}
					it, err := store.Iterate(ctx, gsModel, filter, spi.IterateOptions{PointInTime: at})
					if err != nil {
						t.Fatalf("Iterate: %v", err)
					}
					want := tallyOf(t, it, groupBy)
					if len(want) == 0 {
						t.Fatal("the tally is empty: this case compares nothing")
					}
					if len(res) != len(want) {
						t.Errorf("%d buckets, the tally has %d", len(res), len(want))
					}
					for _, b := range res {
						key := make([]any, len(b.GroupKey))
						for i, k := range b.GroupKey {
							key[i] = k.Value
						}
						k := typedKey(key)
						w, ok := want[k]
						if !ok {
							t.Errorf("bucket %s (%d entities) is not in the tally", k, b.Count)
							continue
						}
						if b.Count != w.count {
							t.Errorf("bucket %s counts %d, the tally %d", k, b.Count, w.count)
						}
						for alias, wv := range w.aggs {
							if gv := b.Aggregations[alias]; !sameAggregate(gv, wv) {
								t.Errorf("bucket %s: %s = %v, the tally %v", k, alias, gv, wv)
							}
						}
					}
				})
			}
		}
	}
}

// sameAggregate compares two aggregates up to the rounding of a sum's order.
func sameAggregate(a, b any) bool {
	x, aok := a.(float64)
	y, bok := b.(float64)
	if !aok || !bok {
		return a == nil && b == nil
	}
	return x == y || math.Abs(x-y) <= 1e-9*max(math.Abs(x), math.Abs(y))
}

// PostgreSQL raises an error when an intermediate value of an aggregate leaves
// the range of binary64, also when the result is within it, as the average of
// 1e200 and 2e200 is. The native path declines and the tally answers.
func TestPostgresGroupedAggregate_DeclinesOnAggregateOverflow(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for id, x := range map[string]string{"a": "1e200", "b": "2e200"} {
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: gsModel, State: "open"}, Data: []byte(`{"x":` + x + `}`)}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	aggregate := func(aggs ...spi.AggregateExpr) ([]spi.GroupedAggregateBucket, error) {
		return store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel, []spi.GroupExpr{{Kind: spi.GroupExprState}}, spi.Filter{},
			spi.GroupedAggregationsOptions{MaxBuckets: 10, Aggregations: aggs})
	}
	for _, a := range tallyAggregates {
		res, err := aggregate(a)
		switch a.Op {
		case spi.AggAvg, spi.AggStdev:
			if !errors.Is(err, spi.ErrAggregationNotPushdownable) {
				t.Errorf("%s: %v, %v; want ErrAggregationNotPushdownable", a.Op, res, err)
			}
		default:
			if err != nil || len(res) != 1 || res[0].Aggregations[a.Alias] == nil {
				t.Errorf("%s: %v, %v; want the native answer", a.Op, res, err)
			}
		}
	}
}

// In the caller's transaction a failed statement aborts the transaction, and
// the tally could read nothing more in it: the statement's error is returned,
// not a decline. At an instant the statement runs outside the transaction and
// declines as without one.
func TestPostgresGroupedAggregate_OverflowInTransactionIsAnError(t *testing.T) {
	factory, tm, _ := setupSearchTx(t, map[string]string{"a": `{"x":1e200}`, "b": `{"x":2e200}`})
	_, txCtx := beginGuarded(t, tm, ctxWithTenant("searchtx-tenant"))
	store, err := factory.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	aggregate := func(at *time.Time) error {
		_, err := store.(spi.GroupedAggregator).GroupedAggregate(txCtx, searchTxModel, []spi.GroupExpr{{Kind: spi.GroupExprState}}, spi.Filter{},
			spi.GroupedAggregationsOptions{PointInTime: at, MaxBuckets: 10, Aggregations: []spi.AggregateExpr{{Op: spi.AggAvg, Field: "x", Alias: "avg"}}})
		return err
	}
	now := time.Now().Add(time.Hour) // realtime: an instant after every seeded commit
	if err := aggregate(&now); !errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Errorf("at an instant: %v, want ErrAggregationNotPushdownable", err)
	}
	if err := aggregate(nil); err == nil || errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Errorf("in the transaction: %v, want the statement's error", err)
	}
}

// STDDEV_SAMP over float8 squares the differences between the values, and for
// values this small the squares fall below float8's normal numbers: it answers
// 0 for 1e-300 and 2e-300, a finite wrong value. The native deviation of such a
// group is NaN instead, now and at an instant, which the grouped statistics
// service answers through its tally. Values of ordinary size, and values that
// are all zero, are answered in SQL.
func TestPostgresGroupedAggregate_StdevOfVerySmallValuesIsNaN(t *testing.T) {
	_, store, ctx := gsNewStore(t)
	for id, d := range map[string]string{"a": `{"x":1e-300}`, "b": `{"x":2e-300}`, "c": `{"y":0}`, "d": `{"y":0}`, "e": `{"z":1}`, "f": `{"z":3}`} {
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: gsModel, State: "open"}, Data: []byte(d)}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	at := time.Now().Add(time.Hour) // realtime: an instant after every seeded commit
	stdev := func(field string, pit *time.Time) any {
		t.Helper()
		res, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel, []spi.GroupExpr{{Kind: spi.GroupExprState}}, spi.Filter{},
			spi.GroupedAggregationsOptions{PointInTime: pit, MaxBuckets: 10, Aggregations: []spi.AggregateExpr{{Op: spi.AggStdev, Field: field, Alias: "s"}}})
		if err != nil || len(res) != 1 {
			t.Fatalf("stdev of %s (at %v): %+v, %v", field, pit, res, err)
		}
		return res[0].Aggregations["s"]
	}
	for _, pit := range []*time.Time{nil, &at} {
		if got, ok := stdev("x", pit).(float64); !ok || !math.IsNaN(got) {
			t.Errorf("stdev of 1e-300 and 2e-300 (at %v) = %v, want NaN", pit, got)
		}
		if got := stdev("y", pit); got != 0.0 {
			t.Errorf("stdev of zeros (at %v) = %v, want 0", pit, got)
		}
		if got := stdev("z", pit); got != math.Sqrt2 {
			t.Errorf("stdev of 1 and 3 (at %v) = %v, want √2", pit, got)
		}
	}
}
