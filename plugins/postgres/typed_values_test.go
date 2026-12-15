package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// stepClock is a business clock a test sets and steps.
type stepClock struct{ now time.Time }

func (c *stepClock) Now() time.Time          { return c.now }
func (c *stepClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

// newStepClock starts at the instant the tests' date operands lie around.
func newStepClock() *stepClock {
	return &stepClock{now: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// typedStore is a store on a settable clock, for tests of what a stored value
// and a stamp compare as.
func typedStore(t *testing.T, clock *stepClock) (spi.EntityStore, context.Context) {
	t.Helper()
	pool := newTestPool(t)
	if err := postgres.DropSchemaForTest(pool); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = postgres.DropSchemaForTest(pool) })
	factory := postgres.NewStoreFactoryWithClockForTest(pool, clock)
	factory.InitTransactionManager(newTestUUIDGenerator())
	ctx := ctxWithTenant("typed-tenant")
	lockModels(t, factory, ctx, gsModel)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	return store, ctx
}

// saveValue stores an entity whose field v is the JSON text value; an empty
// value stores none.
func saveValue(t *testing.T, ctx context.Context, store spi.EntityStore, id, state, value string) {
	t.Helper()
	doc := map[string]any{"kind": "k"}
	if value != "" {
		doc["v"] = json.RawMessage(value)
	}
	gsSave(t, ctx, store, id, state, doc)
}

func searchAll(t *testing.T, ctx context.Context, store spi.EntityStore, f spi.Filter, order ...spi.OrderSpec) []*spi.Entity {
	t.Helper()
	found, err := store.Search(ctx, f, spi.SearchOptions{
		ModelName: gsModel.EntityName, ModelVersion: gsModel.ModelVersion, Limit: 1000, OrderBy: order})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	return found
}

func searchIDs(t *testing.T, ctx context.Context, store spi.EntityStore, f spi.Filter, order ...spi.OrderSpec) []string {
	t.Helper()
	ids := []string{}
	for _, e := range searchAll(t, ctx, store, f, order...) {
		ids = append(ids, e.Meta.ID)
	}
	return ids
}

func iterateIDs(t *testing.T, ctx context.Context, store spi.EntityStore, pit *time.Time, order ...spi.OrderSpec) []string {
	t.Helper()
	it, err := store.Iterate(ctx, gsModel, spi.Filter{}, spi.IterateOptions{OrderBy: order, PointInTime: pit})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer it.Close()
	var ids []string
	for it.Next() {
		ids = append(ids, it.Entity().Meta.ID)
	}
	if err := it.Err(); err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	return ids
}

// An operand finer than the microseconds a stamp has lies between two of them:
// it equals neither, and each is on its own side.
func TestSearch_MetaDateOperandFinerThanAStamp(t *testing.T) {
	clock := newStepClock()
	store, ctx := typedStore(t, clock)
	clock.Advance(time.Microsecond)
	saveValue(t, ctx, store, "at-1us", "S", "")
	clock.Advance(time.Microsecond)
	saveValue(t, ctx, store, "at-2us", "S", "")

	const between, first = "2024-01-01T00:00:00.0000015Z", "2024-01-01T00:00:00.000001Z"
	for _, tc := range []struct {
		op      spi.FilterOp
		operand string
		want    []string
	}{
		{spi.FilterEq, between, []string{}},
		{spi.FilterNe, between, []string{"at-1us", "at-2us"}},
		{spi.FilterLt, between, []string{"at-1us"}},
		{spi.FilterLte, between, []string{"at-1us"}},
		{spi.FilterGt, between, []string{"at-2us"}},
		{spi.FilterGte, between, []string{"at-2us"}},
		{spi.FilterEq, first, []string{"at-1us"}},
		{spi.FilterLt, first, []string{}},
		{spi.FilterGt, first, []string{"at-2us"}},
	} {
		for _, field := range []string{"creationDate", "lastUpdateTime"} {
			got := searchIDs(t, ctx, store, spi.Filter{Op: tc.op, Source: spi.SourceMeta, Path: field, Value: tc.operand, Declared: []spi.DataType{spi.ZonedDateTime}})
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s %s %s = %v, want %v", field, tc.op, tc.operand, got, tc.want)
			}
		}
	}
}

// On a field of dates and text a text operator reads text only, and its
// negative form matches every stored date.
func TestSearch_TextOperatorOnDatesAndText(t *testing.T) {
	store, ctx := typedStore(t, newStepClock())
	for id, v := range map[string]string{
		"date": `"2024-01-01"`, "text-2024": `"in 2024"`, "text": `"other"`, "number": `2024`, "absent": "", "null": "null",
	} {
		saveValue(t, ctx, store, id, "S", v)
	}
	for _, tc := range []struct {
		op   spi.FilterOp
		want []string
	}{
		{spi.FilterContains, []string{"text-2024"}},
		{spi.FilterNotContains, []string{"date", "number", "text"}},
		{spi.FilterGte, []string{"text", "text-2024"}},
	} {
		got := searchIDs(t, ctx, store, spi.Filter{Op: tc.op, Source: spi.SourceData, Path: "v", Value: "2024", Declared: []spi.DataType{spi.LocalDate, spi.String}})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.op, got, tc.want)
		}
	}
}

// A save outside a transaction has no transaction id. The absent id is not
// equal to anything, and not different from anything either.
func TestSearch_EmptyTransactionID(t *testing.T) {
	store, ctx := typedStore(t, newStepClock())
	saveValue(t, ctx, store, "e", "", "")
	const other = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		field, operand string
		op             spi.FilterOp
		want           []string
	}{
		{"transactionId", other, spi.FilterNe, []string{}},
		{"transactionId", other, spi.FilterEq, []string{}},
		{"transactionId", "", spi.FilterIsNull, []string{"e"}},
		{"transactionId", "", spi.FilterNotNull, []string{}},
		{"state", "z", spi.FilterLte, []string{}},
		{"state", "", spi.FilterEq, []string{}},
		{"transitionForLatestSave", "z", spi.FilterLt, []string{}},
		{"transitionForLatestSave", "", spi.FilterIsNull, []string{"e"}},
	} {
		mf, _ := spi.ResolveMetaField(tc.field)
		f := spi.Filter{Op: tc.op, Source: spi.SourceMeta, Path: tc.field, Declared: []spi.DataType{mf.Type}}
		if tc.op != spi.FilterIsNull && tc.op != spi.FilterNotNull {
			f.Value = tc.operand
		}
		if got := searchIDs(t, ctx, store, f); !slices.Equal(got, tc.want) {
			t.Errorf("%s %s %q = %v, want %v", tc.field, tc.op, tc.operand, got, tc.want)
		}
	}
}

// mixedValues are stored values of every kind a field of dates can hold:
// dates of each type in several spellings and precisions, near misses, text
// that has to be escaped, and the other JSON kinds.
var mixedValues = []string{
	`"2024-01-01T00:00:00Z"`, `"2024-01-01T01:00:00+01:00"`, `"2024-01-01T00:00:00.5Z"`, `"2024-01-01T00:00:00,25Z"`,
	`"2024-01-01T00:00:00.500000001Z"`, `"2024-01-01T00:00:00.5000000019Z"`, `"2024-01-01T00:00Z"`, `"2024-01-01T5:00:00Z"`,
	`"0000-01-01T00:00:00+24:60"`, `"9999-12-31T23:59:59.999999999-24:60"`, `"1969-12-31T23:59:59.9Z"`, `"1969-12-31T23:59:59.1Z"`,
	`"2024-01-01T00:00:00"`, `"2024-01-01T00:00"`, `"2024-01-01T00:00:00.123456789"`, `"0000-02-29T12:00"`,
	`"2024-01-01"`, `"2024-02-29"`, `"2023-02-29"`, `"1900-02-29"`, `"2000-02-29"`, `"2024-13-01"`, `"9999-12-31"`,
	`"10:00"`, `"9:00"`, `"10:00:00.1"`, `"10:00:00,1"`, `"24:00"`, `"23:59:59.9999999999"`, `"10:00:60"`,
	`"2024"`, `"0000"`, `"9999"`, `"+2024"`, `"-2024"`, `"02024"`, `"2024-01"`, `"2024-00"`, `"2024-1"`,
	`"2024-01-01T00:00:00z"`, `"2024-01-01t00:00:00Z"`, `"2024-01-01 00:00:00Z"`, `"2024-01-01T00:00:00+0100"`, `"2024-01-01T00:00:00+25:00"`,
	`"2024-01-01T00:00:00.Z"`, `" 2024-01-01"`, `"2024-01-01 "`, `"2024-01-01\n"`, `"\u0032024-01-01"`,
	`""`, `"abc"`, `"ABC"`, `"é"`, `"\"quoted\""`, `"a\nb"`, `"z"`, `"𝒜"`, `"～"`, `"٢٠٢٤"`,
	`5`, `5.0`, `10`, `-1.50`, `1e3`, `true`, `false`, `{"a":1}`, `[1]`, `[1, 2]`, `null`, ``,
}

// A sort on a field of dates answers as the kernel: dates of the field's type
// chronologically at full precision, then every other value, then the absent.
func TestOrderBy_DataDates(t *testing.T) {
	store, ctx := typedStore(t, newStepClock())
	for i, v := range mixedValues {
		saveValue(t, ctx, store, fmt.Sprintf("e%03d", (i*37)%len(mixedValues)), "S", v)
	}
	all := searchAll(t, ctx, store, spi.Filter{})
	at := newStepClock().Now().Add(time.Hour) // after every seeded save
	for _, typ := range []spi.DataType{spi.Year, spi.YearMonth, spi.LocalDate, spi.LocalTime, spi.LocalDateTime, spi.ZonedDateTime, spi.String} {
		for _, desc := range []bool{false, true} {
			order := []spi.OrderSpec{{Source: spi.SourceData, Path: "v", Kind: spi.OrderTemporal, Type: typ, Desc: desc}}
			want := make([]string, 0, len(all))
			slices.SortFunc(all, func(a, b *spi.Entity) int {
				if spi.LessByOrder(a, b, order) {
					return -1
				}
				return 1
			})
			for _, e := range all {
				want = append(want, e.Meta.ID)
			}
			for read, got := range map[string][]string{
				"Search":                searchIDs(t, ctx, store, spi.Filter{}, order...),
				"Iterate":               iterateIDs(t, ctx, store, nil, order...),
				"Iterate at an instant": iterateIDs(t, ctx, store, &at, order...),
			} {
				if !slices.Equal(got, want) {
					t.Errorf("%s by %s, descending %v:\n  got  %v\n  want %v", read, typ, desc, got, want)
				}
			}
		}
	}
}

// Stamps sort at the precision they have, and an empty text as absent, last in
// both directions.
func TestOrderBy_Metadata(t *testing.T) {
	clock := newStepClock()
	store, ctx := typedStore(t, clock)
	for _, e := range [][2]string{{"c", "b"}, {"b", ""}, {"a", "a"}} {
		saveValue(t, ctx, store, e[0], e[1], "")
		clock.Advance(time.Microsecond)
	}
	for _, tc := range []struct {
		field     string
		asc, desc []string
	}{
		{"creationDate", []string{"c", "b", "a"}, []string{"a", "b", "c"}},
		{"lastUpdateTime", []string{"c", "b", "a"}, []string{"a", "b", "c"}},
		{"state", []string{"a", "c", "b"}, []string{"c", "a", "b"}},
		{"transactionId", []string{"a", "b", "c"}, []string{"a", "b", "c"}},
	} {
		mf, _ := spi.ResolveMetaField(tc.field)
		spec := spi.OrderSpec{Source: spi.SourceMeta, Path: tc.field, Kind: mf.Kind, Type: mf.Type}
		if got := searchIDs(t, ctx, store, spi.Filter{}, spec); !slices.Equal(got, tc.asc) {
			t.Errorf("by %s = %v, want %v", tc.field, got, tc.asc)
		}
		spec.Desc = true
		if got := searchIDs(t, ctx, store, spi.Filter{}, spec); !slices.Equal(got, tc.desc) {
			t.Errorf("by %s, descending = %v, want %v", tc.field, got, tc.desc)
		}
	}
}

// kernelGroups groups the stored entities in process, by the kernel's keys: what a
// native GROUP BY has to answer. The key is spelled with its Go type.
func kernelGroups(t *testing.T, ctx context.Context, store spi.EntityStore, groupBy []spi.GroupExpr) map[string]int64 {
	t.Helper()
	all := searchAll(t, ctx, store, spi.Filter{})
	want := map[string]int64{}
	for _, e := range all {
		key := ""
		for _, g := range groupBy {
			v, err := spi.GroupKeyValue(g, e)
			if err != nil {
				t.Fatalf("GroupKeyValue: %v", err)
			}
			key += fmt.Sprintf("%T %v|", v, v)
		}
		want[key]++
	}
	return want
}

// Grouping answers as the kernel's tally over values of every kind, with the
// dates of the field's types under one key per value and all other text as it
// is. SQL has a group per spelling of a date: their counts are added up, and a
// request for aggregates is declined when a group has more than one.
func TestGroupedAggregate_TypedKeys(t *testing.T) {
	store, ctx := typedStore(t, newStepClock())
	values := append([]string{
		`123456789012345678901234567890`, `123456789012345678901234567891`, `123456789012345678901234567890.0`,
		`0`, `-0`, `0.0`, `"5"`, `5e0`, `0.1`, `1E-1`, `1e400`, `10e399`, `"true"`,
	}, mixedValues...)
	for i, v := range values {
		saveValue(t, ctx, store, fmt.Sprintf("e%03d", i), []string{"", "open"}[i%2], v)
	}
	at := newStepClock().Now().Add(time.Hour) // after every seeded save
	for i, declared := range [][]spi.DataType{
		{spi.String},
		{spi.ZonedDateTime, spi.String, spi.Integer},
		{spi.Year, spi.YearMonth, spi.LocalDate, spi.LocalTime, spi.LocalDateTime, spi.ZonedDateTime, spi.String},
		{spi.Year, spi.YearMonth, spi.LocalDate, spi.LocalTime, spi.LocalDateTime, spi.ZonedDateTime},
	} {
		spellings := i > 0 // the values hold several spellings of one declared date
		path := spi.GroupExpr{Kind: spi.GroupExprDataPath, Path: "v", Declared: declared}
		for _, groupBy := range [][]spi.GroupExpr{{path}, {{Kind: spi.GroupExprState}, path}} {
			want := kernelGroups(t, ctx, store, groupBy)
			for _, pit := range []*time.Time{nil, &at} {
				group := func(aggs ...spi.AggregateExpr) ([]spi.GroupedAggregateBucket, error) {
					return store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel, groupBy, spi.Filter{},
						spi.GroupedAggregationsOptions{MaxBuckets: 1000, PointInTime: pit, Aggregations: aggs})
				}
				if _, err := group(spi.AggregateExpr{Op: spi.AggMax, Field: "kind", Alias: "m"}); spellings != errors.Is(err, spi.ErrAggregationNotPushdownable) || !spellings && err != nil {
					t.Errorf("declared %v, with an aggregate: err = %v, want a decline: %v", declared, err, spellings)
				}
				buckets, err := group()
				if err != nil {
					t.Fatalf("GroupedAggregate, declared %v: %v", declared, err)
				}
				got := map[string]int64{}
				for _, b := range buckets {
					key := ""
					for _, k := range b.GroupKey {
						key += fmt.Sprintf("%T %v|", k.Value, k.Value)
					}
					if _, twice := got[key]; twice {
						t.Errorf("declared %v: two buckets have the key %s", declared, key)
					}
					got[key] = b.Count
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("declared %v, at an instant %v:\n  got  %v\n  want %v", declared, pit != nil, got, want)
				}
			}
		}
	}
}

// The bound counts groups, not the spellings of their values: beyond it in
// spellings alone the request is declined, never refused as too large.
func TestGroupedAggregate_BoundCountsGroups(t *testing.T) {
	store, ctx := typedStore(t, newStepClock())
	for i, v := range []string{`"2024-01-01T00:00:00Z"`, `"2024-01-01T01:00:00+01:00"`, `"2024-01-01T00:00Z"`, `"2025-01-01T00:00:00Z"`} {
		saveValue(t, ctx, store, fmt.Sprintf("e%d", i), "S", v)
	}
	groupBy := []spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "v", Declared: []spi.DataType{spi.ZonedDateTime}}}
	group := func(max int) ([]spi.GroupedAggregateBucket, error) {
		return store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel, groupBy, spi.Filter{}, spi.GroupedAggregationsOptions{MaxBuckets: max})
	}
	if got, err := group(4); err != nil || len(got) != 2 {
		t.Errorf("two groups of four spellings within a bound of 4 = %v, %v", got, err)
	}
	// The statement stops at three of the four spellings, so the groups and
	// their counts are not known.
	if got, err := group(2); !errors.Is(err, spi.ErrAggregationNotPushdownable) {
		t.Errorf("four spellings over a bound of 2 = %v, %v; want ErrAggregationNotPushdownable", got, err)
	}
	saveValue(t, ctx, store, "e4", "S", `"2026-01-01T00:00:00Z"`)
	saveValue(t, ctx, store, "e5", "S", `"2027-01-01T00:00:00Z"`)
	saveValue(t, ctx, store, "e6", "S", `"2028-01-01T00:00:00Z"`)
	if got, err := group(3); err == nil {
		t.Errorf("five groups over a bound of 3 = %v, want an error", got)
	}
}

// A stored date whose type the request does not declare has no key under its
// schema: the request fails rather than answer with the text.
func TestGroupedAggregate_StaleSchema(t *testing.T) {
	store, ctx := typedStore(t, newStepClock())
	saveValue(t, ctx, store, "a", "S", `5`)
	saveValue(t, ctx, store, "b", "S", `"2024-01-01"`)
	got, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "v", Declared: []spi.DataType{spi.Integer}}}, spi.Filter{},
		spi.GroupedAggregationsOptions{MaxBuckets: 10})
	if !errors.Is(err, spi.ErrStaleSchema) {
		t.Errorf("GroupedAggregate = %v, %v; want ErrStaleSchema", got, err)
	}
}

// The error of a stale schema names the path of the request.
func TestGroupedAggregate_StaleSchemaNamesThePath(t *testing.T) {
	store, ctx := typedStore(t, newStepClock())
	gsSave(t, ctx, store, "a", "S", map[string]any{"due": map[string]any{"at": "2024-01-01"}})
	_, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, gsModel,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "due.at"}}, spi.Filter{}, spi.GroupedAggregationsOptions{MaxBuckets: 10})
	if !errors.Is(err, spi.ErrStaleSchema) || !strings.Contains(err.Error(), `"due.at"`) {
		t.Errorf("err = %v, want ErrStaleSchema on \"due.at\"", err)
	}
}
