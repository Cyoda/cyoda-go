package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// assertSearchIsTheKernels saves docs (by entity id) and requires of every
// filter that Search returns exactly the entities the kernel matches, that the
// pushed WHERE selects each of them, and that an exact plan selects no other.
func assertSearchIsTheKernels(t *testing.T, docs map[string]string, filters map[string]spi.Filter) {
	t.Helper()
	e := newEngineFixture(t)
	for id, doc := range docs {
		e.save(t, id, doc)
	}
	e.assertSearchIsTheKernels(t, nil, filters)
}

// engineFixture is a store on a model of its own.
type engineFixture struct {
	factory *postgres.StoreFactory
	store   spi.EntityStore
	ctx     context.Context
	model   spi.ModelRef
}

const engineTenant spi.TenantID = "engine-tenant"

func newEngineFixture(t *testing.T) engineFixture {
	t.Helper()
	factory := setupEntityTest(t)
	ctx := ctxWithTenant(engineTenant)
	model := spi.ModelRef{EntityName: "engine", ModelVersion: "1"}
	lockModels(t, factory, ctx, model)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	return engineFixture{factory: factory, store: store, ctx: ctx, model: model}
}

func (e engineFixture) save(t *testing.T, id, doc string) {
	t.Helper()
	if _, err := e.store.Save(e.ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: e.model, State: "s"}, Data: []byte(doc)}); err != nil {
		t.Fatalf("Save(%s): %v", doc, err)
	}
}

// assertSearchIsTheKernels compares every filter, as of *at when at is set,
// with the kernel's match over each entity as the store holds it then, its
// metadata included.
func (e engineFixture) assertSearchIsTheKernels(t *testing.T, at *time.Time, filters map[string]spi.Filter) {
	t.Helper()
	it, err := e.store.Iterate(e.ctx, e.model, spi.Filter{}, spi.IterateOptions{PointInTime: at})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	var entities []*spi.Entity
	for it.Next() {
		entities = append(entities, it.Entity())
	}
	if err := it.Err(); err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	it.Close()
	for name, f := range filters {
		t.Run(name, func(t *testing.T) {
			kernel, err := spi.Prepare(f)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			want := []string{}
			for _, entity := range entities {
				if kernel.Match(entity.Data, entity.Meta) {
					want = append(want, entity.Meta.ID)
				}
			}
			slices.Sort(want)

			found, err := e.store.Search(e.ctx, f, spi.SearchOptions{ModelName: e.model.EntityName, ModelVersion: e.model.ModelVersion, PointInTime: at, Limit: 1000})
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			got := []string{}
			for _, entity := range found {
				got = append(got, entity.Meta.ID)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("Search returns %q, the kernel matches %q", got, want)
			}

			candidates, exact, err := postgres.SearchCandidateIDsForTest(e.factory, e.ctx, engineTenant, e.model, f, at)
			if err != nil {
				t.Fatalf("SearchCandidateIDsForTest: %v", err)
			}
			for _, id := range want {
				if !slices.Contains(candidates, id) {
					t.Errorf("the pushed WHERE loses %s", id)
				}
			}
			if exact && len(candidates) != len(want) {
				t.Errorf("the exact plan selects %q, the kernel matches %q", candidates, want)
			}
		})
	}
}

// A "[N]" subscript addresses an element of an array, and nothing of any other
// value. PostgreSQL's -> with an integer returns a scalar itself instead, at
// every position.
func TestPushdown_PositionOfANonArray(t *testing.T) {
	docs := map[string]string{}
	for i, v := range []string{
		`5`, `"x"`, `""`, `true`, `null`, `{"0":5}`, `{"0":"x"}`, `[]`, `[null]`, `[5]`, `["x"]`, `[true]`,
		`[[5]]`, `[["x"]]`, `[[]]`, `[{"b":"x"}]`, `{"b":"x"}`, `[{"b":["x"]}]`, `[{"b":"x"},"x"]`,
	} {
		docs[fmt.Sprintf("e-%02d", i)] = `{"v":` + v + `}`
	}
	docs["e-absent"] = `{}`

	filters := map[string]spi.Filter{}
	for _, path := range []string{"v", "v[0]", "v[1]", "v[0][0]", "v[0][0][0]", "v[0].b", "v[0].b[0]", "v.0", "v.b[0]"} {
		leaf := func(op spi.FilterOp, value any, declared ...spi.DataType) spi.Filter {
			return spi.Filter{Op: op, Source: spi.SourceData, Path: path, Value: value, Declared: declared}
		}
		filters[path+" IS_NULL"] = leaf(spi.FilterIsNull, nil)
		filters[path+" NOT_NULL"] = leaf(spi.FilterNotNull, nil)
		filters[path+" = 5"] = leaf(spi.FilterEq, json.Number("5"), spi.Integer)
		filters[path+" = x"] = leaf(spi.FilterEq, "x", spi.String)
		filters[path+" = true"] = leaf(spi.FilterEq, true, spi.Boolean)
		filters[path+" contains x"] = leaf(spi.FilterContains, "x", spi.String)
		filters[path+" starts with nothing"] = leaf(spi.FilterStartsWith, "", spi.String)
	}
	assertSearchIsTheKernels(t, docs, filters)
}

// PostgreSQL's text holds no U+0000 and refuses it as a parameter. An operand
// with one is still a valid operand with an answer.
func TestPushdown_OperandWithNUL(t *testing.T) {
	const nul = "a\x00b"
	docs := map[string]string{"e-a": `{"v":"a"}`, "e-b": `{"v":"b"}`, "e-ab": `{"v":"ab"}`, "e-5": `{"v":5}`}
	filters := map[string]spi.Filter{}
	for _, op := range []spi.FilterOp{
		spi.FilterEq, spi.FilterLt, spi.FilterLte, spi.FilterGt, spi.FilterGte,
		spi.FilterContains, spi.FilterStartsWith, spi.FilterEndsWith,
	} {
		filters[string(op)] = spi.Filter{Op: op, Source: spi.SourceData, Path: "v", Value: nul, Declared: []spi.DataType{spi.String}}
		filters["state "+string(op)] = spi.Filter{Op: op, Source: spi.SourceMeta, Path: "state", Value: nul, Declared: []spi.DataType{spi.String}}
	}
	for name, values := range map[string][]any{"lower": {nul, "b"}, "upper": {"a", nul}} {
		filters["between, "+name] = spi.Filter{Op: spi.FilterBetweenInclusive, Source: spi.SourceData, Path: "v", Values: values, Declared: []spi.DataType{spi.String}}
	}
	assertSearchIsTheKernels(t, docs, filters)
}

// An operand keeps its value however long its literal is, up to and beyond the
// digits PostgreSQL's numeric holds.
func TestPushdown_LongOperandLiteral(t *testing.T) {
	zeros := func(n int) string { return strings.Repeat("0", n) }
	docs := map[string]string{}
	for i, v := range []string{
		"5", "1", "0.5", "1.5", "2", "-1", `"5"`,
		"1." + zeros(16382) + "1", // the finest number above 1
		"1" + zeros(131071),       // the largest power of ten
	} {
		docs[fmt.Sprintf("e-%d", i)] = `{"v":` + v + `}`
	}
	operands := map[string]string{
		"above 1 by 1e-100000":     "1." + zeros(99999) + "1",
		"below 2 by 1e-100000":     "1." + strings.Repeat("9", 100000),
		"above 1 by numeric's ulp": "1." + zeros(16382) + "1",
		"131073 digits":            strings.Repeat("9", 131073),
		"both limits":              strings.Repeat("9", 131072) + "." + strings.Repeat("9", 16383),
	}
	filters := map[string]spi.Filter{}
	for tname, declared := range map[string][]spi.DataType{
		"double": {spi.Double}, "unbound decimal or text": {spi.UnboundDecimal, spi.String},
	} {
		for oname, v := range operands {
			for _, op := range []spi.FilterOp{spi.FilterEq, spi.FilterGt, spi.FilterGte, spi.FilterLt, spi.FilterLte} {
				filters[fmt.Sprintf("%s %s %s", tname, op, oname)] = spi.Filter{Op: op, Source: spi.SourceData, Path: "v", Value: json.Number(v), Declared: declared}
			}
			for _, op := range []spi.FilterOp{spi.FilterBetween, spi.FilterBetweenInclusive} {
				for side, bounds := range map[string][]any{
					"from": {json.Number(v), json.Number("1e131073")},
					"to":   {json.Number("0"), json.Number(v)},
				} {
					filters[fmt.Sprintf("%s %s %s %s", tname, op, side, oname)] = spi.Filter{Op: op, Source: spi.SourceData, Path: "v", Values: bounds, Declared: declared}
				}
			}
		}
	}
	// A filter the kernel refuses has no answer to compare.
	for name, f := range filters {
		if _, err := spi.Prepare(f); err != nil {
			delete(filters, name)
		}
	}
	if _, ok := filters["double gt above 1 by 1e-100000"]; !ok {
		t.Fatal("the kernel refuses the long operand: this test compares nothing")
	}
	assertSearchIsTheKernels(t, docs, filters)
}

// LIKE is the kernel's alone: no part of a pattern reaches SQL, where a
// wildcard taken as a plain character would lose rows.
func TestPushdown_LikePattern(t *testing.T) {
	docs := map[string]string{}
	for i, v := range []string{`"foobarbaz"`, `"foo%baz"`, `"foobaz"`, `"FOObaz"`, `"foo_baz"`, `"Widget"`, `""`, `5`, `null`} {
		docs[fmt.Sprintf("e-%d", i)] = `{"v":` + v + `}`
	}
	filters := map[string]spi.Filter{}
	for _, pattern := range []string{"foo%baz", "foo_baz", `foo\%baz`, "%", "Widget", "Wid", "5"} {
		filters[pattern] = spi.Filter{Op: spi.FilterLike, Source: spi.SourceData, Path: "v", Value: pattern, Declared: []spi.DataType{spi.String}}
	}
	assertSearchIsTheKernels(t, docs, filters)
}

// The instants at the ends of the operand range: years 0000 and 9999 with the
// largest offsets, which put the instant outside both years. Each compares as
// the kernel compares it, current and at an instant.
func TestPushdown_InstantAtTheEndsOfTheRange(t *testing.T) {
	e := newEngineFixture(t)
	for i := range 3 {
		e.save(t, fmt.Sprintf("e-%d", i), `{"v":1}`)
	}
	at := dbNow(t, e.ctx, postgres.PoolForTest(e.factory))
	e.save(t, "e-0", `{"v":2}`) // a later lastUpdateTime than at the instant
	e.save(t, "e-later", `{"v":1}`)

	instants := []string{
		"0000-01-01T00:00:00+23:59", "0000-01-01T00:00:00-23:59",
		"9999-12-31T23:59:59.999+23:59", "9999-12-31T23:59:59.999-23:59",
		"0000-01-01T00:00:00+24:60", "9999-12-31T23:59:59.999999999-24:60",
	}
	filters := map[string]spi.Filter{}
	for _, field := range []string{"creationDate", "lastUpdateTime"} {
		leaf := func(op spi.FilterOp, value any, values []any) spi.Filter {
			return spi.Filter{Op: op, Source: spi.SourceMeta, Path: field, Value: value, Values: values,
				Declared: []spi.DataType{spi.ZonedDateTime}}
		}
		for _, v := range instants {
			for _, op := range []spi.FilterOp{spi.FilterEq, spi.FilterGt, spi.FilterGte, spi.FilterLt, spi.FilterLte} {
				filters[fmt.Sprintf("%s %s %s", field, op, v)] = leaf(op, v, nil)
			}
			for _, w := range instants {
				for _, op := range []spi.FilterOp{spi.FilterBetween, spi.FilterBetweenInclusive} {
					filters[fmt.Sprintf("%s %s %s %s", field, op, v, w)] = leaf(op, nil, []any{v, w})
				}
			}
		}
	}
	t.Run("current", func(t *testing.T) { e.assertSearchIsTheKernels(t, nil, filters) })
	t.Run("at an instant", func(t *testing.T) { e.assertSearchIsTheKernels(t, &at, filters) })
}
