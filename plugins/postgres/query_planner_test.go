package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

func dataFilter(op spi.FilterOp, path string, value any, declared ...spi.DataType) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceData, Path: path, Value: value, Declared: declared}
}

func dataRange(op spi.FilterOp, path string, lo, hi any, declared ...spi.DataType) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceData, Path: path, Values: []any{lo, hi}, Declared: declared}
}

// metaDeclared is how spi.ConditionToFilter declares a metadata field.
func metaDeclared(path string) []spi.DataType {
	if path == "creationDate" || path == "lastUpdateTime" {
		return []spi.DataType{spi.ZonedDateTime}
	}
	return []spi.DataType{spi.String}
}

func metaFilter(op spi.FilterOp, path string, value any) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceMeta, Path: path, Value: value, Declared: metaDeclared(path)}
}

func metaRange(op spi.FilterOp, path string, lo, hi any) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceMeta, Path: path, Values: []any{lo, hi}, Declared: metaDeclared(path)}
}

// leafViewOf is the view the kernel gives the planner of leaf.
func leafViewOf(t *testing.T, leaf spi.Filter) spi.LeafView {
	t.Helper()
	var view spi.LeafView
	seen := 0
	if _, err := spi.PlanPushdown(leaf, func(l spi.LeafView) spi.LeafClass {
		view = l
		seen++
		return spi.LeafExact
	}); err != nil {
		t.Fatalf("PlanPushdown(%+v): %v", leaf, err)
	}
	if seen != 1 {
		t.Fatalf("PlanPushdown offered %d leaves of %+v, want 1", seen, leaf)
	}
	return view
}

// num is a JSON number operand, as the condition parser gives it.
func num(s string) json.Number { return json.Number(s) }

// TestLeafSQL: the SQL and the arguments of every leaf the planner pushes.
func TestLeafSQL(t *testing.T) {
	const (
		n  = `cyoda_jsonb_numeric(doc->'v')`
		s  = `(doc->>'v') COLLATE "C"`
		gs = `jsonb_typeof(doc->'v') = 'string' AND `
	)
	admits := func(d spi.DataType) string { return admissionSQL(n, d) }
	at := func(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
	// 2024-01-15T10:00:00Z
	const noon = "2024-01-15T10:00:00Z"
	const m int64 = 1705312800000

	for _, tc := range []struct {
		name string
		leaf spi.Filter
		sql  string
		args []any
	}{
		// Presence.
		{"IS_NULL", dataFilter(spi.FilterIsNull, "v", nil), `doc->>'v' IS NULL`, nil},
		{"NOT_NULL", dataFilter(spi.FilterNotNull, "v", nil), `doc->>'v' IS NOT NULL`, nil},

		// Numbers.
		{"integer EQUALS", dataFilter(spi.FilterEq, "v", num("42"), spi.Integer),
			n + ` = $1::numeric AND ((` + n + `) = trunc(` + n + `) AND (` + n + `) BETWEEN '-2147483648'::numeric AND '2147483647'::numeric)`, []any{"42"}},
		{"integer LESS_OR_EQUAL", dataFilter(spi.FilterLte, "v", num("42"), spi.Integer), n + ` <= $1::numeric AND ` + admits(spi.Integer), []any{"42"}},
		{"double LESS_THAN", dataFilter(spi.FilterLt, "v", num("1.25"), spi.Double), n + ` < $1::numeric AND ` + admits(spi.Double), []any{"125e-2"}},
		{"double GREATER_THAN", dataFilter(spi.FilterGt, "v", num("1.25"), spi.Double), n + ` > $1::numeric AND ` + admits(spi.Double), []any{"125e-2"}},
		// The kernel folds the operand to the whole number on its side.
		{"fraction GREATER_THAN on a whole-number field", dataFilter(spi.FilterGt, "v", num("12.5"), spi.Integer), n + ` > $1::numeric AND ` + admits(spi.Integer), []any{"12"}},
		{"fraction LESS_THAN on a whole-number field", dataFilter(spi.FilterLt, "v", num("12.5"), spi.Integer), n + ` < $1::numeric AND ` + admits(spi.Integer), []any{"13"}},
		{"operand above binary64", dataFilter(spi.FilterEq, "v", num("1e400"), spi.UnboundDecimal), n + ` = $1::numeric AND TRUE`, []any{"1e400"}},
		{"operand beyond numeric decides LESS_THAN", dataFilter(spi.FilterLt, "v", num("1e131072"), spi.UnboundDecimal), n + ` IS NOT NULL AND TRUE`, nil},
		{"operand beyond numeric decides GREATER_THAN", dataFilter(spi.FilterGt, "v", num("1e131072"), spi.UnboundDecimal), `FALSE`, nil},
		{"operand finer than numeric's scale", dataFilter(spi.FilterGt, "v", num("-5e-16384"), spi.UnboundDecimal), n + ` > $1::numeric AND TRUE`, []any{"-1e-16383"}},
		{"operand the type does not admit", dataFilter(spi.FilterEq, "v", num("0.12345678901234567"), spi.Double), `FALSE`, nil},
		{"operand above every value of the type", dataFilter(spi.FilterLt, "v", num("3000000000"), spi.Integer), n + ` IS NOT NULL AND ` + admits(spi.Integer), nil},
		{"two numeric types", dataFilter(spi.FilterEq, "v", num("42"), spi.Integer, spi.Double),
			`(` + n + ` = $1::numeric AND ` + admits(spi.Double) + `) OR (` + n + ` = $2::numeric AND ` + admits(spi.Integer) + `)`, []any{"42", "42"}},
		{"integer BETWEEN", dataRange(spi.FilterBetween, "v", num("1"), num("2.5"), spi.Integer),
			n + ` > $1::numeric AND ` + n + ` < $2::numeric AND (` + admits(spi.Integer) + `)`, []any{"1", "25e-1"}},
		{"BETWEEN_INCLUSIVE over two numeric types", dataRange(spi.FilterBetweenInclusive, "v", num("1"), num("2"), spi.Integer, spi.Double),
			n + ` >= $1::numeric AND ` + n + ` <= $2::numeric AND (` + admits(spi.Integer) + ` OR ` + admits(spi.Double) + `)`, []any{"1", "2"}},
		{"BETWEEN, upper bound beyond numeric", dataRange(spi.FilterBetween, "v", num("1"), num("1e131072"), spi.UnboundDecimal), n + ` > $1::numeric AND ` + n + ` IS NOT NULL AND (TRUE)`, []any{"1"}},
		{"BETWEEN, both bounds beyond numeric", dataRange(spi.FilterBetween, "v", num("-1e131072"), num("1e131072"), spi.UnboundDecimal), n + ` IS NOT NULL AND ` + n + ` IS NOT NULL AND (TRUE)`, nil},
		{"BETWEEN, upper bound below numeric", dataRange(spi.FilterBetween, "v", num("1"), num("-1e131072"), spi.UnboundDecimal), `FALSE`, nil},
		{"BETWEEN, lower bound above numeric", dataRange(spi.FilterBetween, "v", num("1e131072"), num("1e131073"), spi.UnboundDecimal), `FALSE`, nil},

		// Text.
		{"string EQUALS", dataFilter(spi.FilterEq, "v", "x", spi.String), gs + s + ` = $1`, []any{"x"}},
		{"string LESS_THAN", dataFilter(spi.FilterLt, "v", "x", spi.String), gs + s + ` < $1`, []any{"x"}},
		{"string GREATER_OR_EQUAL", dataFilter(spi.FilterGte, "v", "x", spi.String), gs + s + ` >= $1`, []any{"x"}},
		{"string BETWEEN", dataRange(spi.FilterBetween, "v", "a", "f", spi.String), gs + s + ` > $1 AND ` + s + ` < $2`, []any{"a", "f"}},
		{"string BETWEEN_INCLUSIVE", dataRange(spi.FilterBetweenInclusive, "v", "a", "f", spi.String), gs + s + ` >= $1 AND ` + s + ` <= $2`, []any{"a", "f"}},
		{"character EQUALS", dataFilter(spi.FilterEq, "v", "x", spi.Character), gs + s + ` = $1 AND char_length(` + s + `) = 1`, []any{"x"}},
		{"CONTAINS", dataFilter(spi.FilterContains, "v", "50%", spi.String), gs + `strpos(` + s + `, $1) > 0`, []any{"50%"}},
		{"ENDS_WITH", dataFilter(spi.FilterEndsWith, "v", "ab", spi.String), gs + `right(` + s + `, char_length($1)) = $1`, []any{"ab"}},
		{"STARTS_WITH", dataFilter(spi.FilterStartsWith, "v", "ab", spi.String), gs + s + ` ^@ $1 AND ` + s + ` >= $1 AND ` + s + ` < $2`, []any{"ab", "ac"}},
		{"STARTS_WITH without a successor", dataFilter(spi.FilterStartsWith, "v", "\U0010FFFF", spi.String), gs + s + ` ^@ $1 AND ` + s + ` >= $1`, []any{"\U0010FFFF"}},
		{"STARTS_WITH the empty text", dataFilter(spi.FilterStartsWith, "v", "", spi.String), `jsonb_typeof(doc->'v') = 'string'`, nil},

		// Booleans.
		{"boolean EQUALS true", dataFilter(spi.FilterEq, "v", true, spi.Boolean), `doc->'v' = 'true'::jsonb`, nil},
		{"boolean EQUALS false", dataFilter(spi.FilterEq, "v", false, spi.Boolean), `doc->'v' = 'false'::jsonb`, nil},
		{"boolean has no order", dataFilter(spi.FilterGt, "v", true, spi.Boolean), `FALSE`, nil},

		// Two families of one leaf.
		{"a number or its text", dataFilter(spi.FilterEq, "v", "42", spi.Integer, spi.String),
			`(` + n + ` = $1::numeric AND ` + admits(spi.Integer) + `) OR (` + gs + s + ` = $2)`, []any{"42", "42"}},

		// Paths.
		{"nested path", dataFilter(spi.FilterEq, "a.b", "x", spi.String),
			`jsonb_typeof(doc->'a'->'b') = 'string' AND (doc->'a'->>'b') COLLATE "C" = $1`, []any{"x"}},
		{"a name of digits is a name", dataFilter(spi.FilterIsNull, "a.0", nil), `doc->'a'->>'0' IS NULL`, nil},
		{"position", dataFilter(spi.FilterEq, "tags[0]", "x", spi.String),
			`jsonb_typeof(doc->'tags') = 'array' AND (jsonb_typeof(doc->'tags'->0) = 'string' AND (doc->'tags'->>0) COLLATE "C" = $1)`, []any{"x"}},
		{"position in a position", dataFilter(spi.FilterNotNull, "m[0][1]", nil),
			`jsonb_typeof(doc->'m'->0) = 'array' AND (doc->'m'->0->>1 IS NOT NULL)`, nil},
		{"IS_NULL of a position", dataFilter(spi.FilterIsNull, "tags[0]", nil),
			`jsonb_typeof(doc->'tags') <> 'array' OR doc->'tags'->>0 IS NULL`, nil},
		{"a name below a position", dataFilter(spi.FilterIsNull, "items[2].sku", nil), `doc->'items'->2->>'sku' IS NULL`, nil},
		{"position with no condition", dataFilter(spi.FilterGt, "tags[0]", true, spi.Boolean), `FALSE`, nil},

		// Metadata text.
		{"id EQUALS", metaFilter(spi.FilterEq, "id", "x"), `entity_id COLLATE "C" = $1`, []any{"x"}},
		{"state EQUALS", metaFilter(spi.FilterEq, "state", "s"), `state = $1`, []any{"s"}},
		{"transitionForLatestSave EQUALS", metaFilter(spi.FilterEq, "transitionForLatestSave", "t"), `transition = $1`, []any{"t"}},
		{"transactionId EQUALS", metaFilter(spi.FilterEq, "transactionId", "t"), `transaction_id = $1`, []any{"t"}},
		{"state GREATER_THAN", metaFilter(spi.FilterGt, "state", "s"), `state COLLATE "C" > $1`, []any{"s"}},
		{"state BETWEEN", metaRange(spi.FilterBetween, "state", "a", "f"), `state COLLATE "C" > $1 AND state COLLATE "C" < $2`, []any{"a", "f"}},
		{"state CONTAINS", metaFilter(spi.FilterContains, "state", "s"), `strpos(state COLLATE "C", $1) > 0`, []any{"s"}},
		{"state STARTS_WITH", metaFilter(spi.FilterStartsWith, "state", "s"), `state COLLATE "C" ^@ $1 AND state COLLATE "C" >= $1 AND state COLLATE "C" < $2`, []any{"s", "t"}},
		{"state STARTS_WITH the empty text", metaFilter(spi.FilterStartsWith, "state", ""), `TRUE`, nil},
		{"state ENDS_WITH", metaFilter(spi.FilterEndsWith, "state", "s"), `right(state COLLATE "C", char_length($1)) = $1`, []any{"s"}},
		{"state IS_NULL", metaFilter(spi.FilterIsNull, "state", nil), `state IS NULL`, nil},
		{"creationDate IS_NULL", metaFilter(spi.FilterIsNull, "creationDate", nil), `creation_date IS NULL`, nil},
		{"lastUpdateTime NOT_NULL", metaFilter(spi.FilterNotNull, "lastUpdateTime", nil), `last_modified IS NOT NULL`, nil},
		{"creationDate NOT_NULL", metaFilter(spi.FilterNotNull, "creationDate", nil), `creation_date IS NOT NULL`, nil},

		// Metadata instants: the millisecond m is [m, m+1) of the column.
		{"creationDate LESS_THAN", metaFilter(spi.FilterLt, "creationDate", noon), `creation_date < $1`, []any{at(m)}},
		{"creationDate LESS_OR_EQUAL", metaFilter(spi.FilterLte, "creationDate", noon), `creation_date < $1`, []any{at(m + 1)}},
		{"creationDate GREATER_OR_EQUAL", metaFilter(spi.FilterGte, "creationDate", noon), `creation_date >= $1`, []any{at(m)}},
		{"creationDate GREATER_THAN", metaFilter(spi.FilterGt, "creationDate", noon), `creation_date >= $1`, []any{at(m + 1)}},
		{"lastUpdateTime EQUALS", metaFilter(spi.FilterEq, "lastUpdateTime", noon), `last_modified >= $1 AND last_modified < $2`, []any{at(m), at(m + 1)}},
		{"creationDate BETWEEN", metaRange(spi.FilterBetween, "creationDate", noon, "2024-01-15T10:00:01Z"), `creation_date >= $1 AND creation_date < $2`, []any{at(m + 1), at(m + 1000)}},
		{"creationDate BETWEEN_INCLUSIVE", metaRange(spi.FilterBetweenInclusive, "creationDate", noon, "2024-01-15T10:00:01Z"), `creation_date >= $1 AND creation_date < $2`, []any{at(m), at(m + 1001)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := leafViewOf(t, tc.leaf)
			if got := classifyLeaf(view); got != spi.LeafExact {
				t.Errorf("classifyLeaf = %v, want LeafExact", got)
			}
			counter := 0
			sql, args, err := leafSQL(view, &counter)
			if err != nil {
				t.Fatalf("leafSQL: %v", err)
			}
			if sql != tc.sql {
				t.Errorf("sql\n  got  %s\n  want %s", sql, tc.sql)
			}
			if len(args)+len(tc.args) > 0 && !reflect.DeepEqual(args, tc.args) {
				t.Errorf("args = %#v, want %#v", args, tc.args)
			}
			if counter != len(args) {
				t.Errorf("the counter is %d after %d arguments", counter, len(args))
			}
		})
	}
}

// TestClassifyLeaf_Residual: the kernel alone decides a leaf that has to parse
// the stored text, and a leaf whose operand PostgreSQL cannot take as text.
func TestClassifyLeaf_Residual(t *testing.T) {
	const nul = "a\x00b"
	for name, leaf := range map[string]spi.Filter{
		"UUID":                        dataFilter(spi.FilterEq, "v", "6ba7b810-9dad-11d1-80b4-00c04fd430c8", spi.UUIDType),
		"temporal EQUALS":             dataFilter(spi.FilterEq, "v", "2024-01-15", spi.LocalDate),
		"temporal BETWEEN":            dataRange(spi.FilterBetween, "v", "2024-01-15", "2024-01-16", spi.LocalDate),
		"U+0000 in EQUALS":            dataFilter(spi.FilterEq, "v", nul, spi.String),
		"U+0000 in BETWEEN, lower":    dataRange(spi.FilterBetween, "v", nul, "b", spi.String),
		"U+0000 in BETWEEN, upper":    dataRange(spi.FilterBetween, "v", "a", nul, spi.String),
		"U+0000 as a character":       dataFilter(spi.FilterEq, "v", "\x00", spi.Character),
		"U+0000 in CONTAINS":          dataFilter(spi.FilterContains, "v", nul, spi.String),
		"U+0000 in STARTS_WITH":       dataFilter(spi.FilterStartsWith, "v", nul, spi.String),
		"U+0000 in a metadata EQUALS": metaFilter(spi.FilterEq, "state", nul),
		"bytes that are no UTF-8":     dataFilter(spi.FilterEq, "v", "a\xff", spi.String),
	} {
		t.Run(name, func(t *testing.T) {
			if got := classifyLeaf(leafViewOf(t, leaf)); got != spi.LeafResidual {
				t.Errorf("classifyLeaf = %v, want LeafResidual", got)
			}
			plan, err := planFor(leaf)
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			if plan.where != "" || len(plan.args) != 0 || plan.residual == nil {
				t.Errorf("plan = %q %v, residual %t; want no SQL and a residual", plan.where, plan.args, plan.residual != nil)
			}
		})
	}
}

// TestLeafSQL_RefusesWhatItCannotRender: a leaf with no SQL fails the plan. It
// is never rendered as some other reading of the field.
func TestLeafSQL_RefusesWhatItCannotRender(t *testing.T) {
	counter := 0
	for name, view := range map[string]spi.LeafView{
		"data temporal":         leafViewOf(t, dataFilter(spi.FilterEq, "v", "2024-01-15", spi.LocalDate)),
		"data temporal BETWEEN": leafViewOf(t, dataRange(spi.FilterBetween, "v", "2024-01-15", "2024-01-16", spi.LocalDate)),
		"data UUID":             leafViewOf(t, dataFilter(spi.FilterEq, "v", "6ba7b810-9dad-11d1-80b4-00c04fd430c8", spi.UUIDType)),
		"wildcard path":         {Kind: spi.LeafUnary, Op: spi.FilterIsNull, Source: spi.SourceData, Path: "tags[*]"},
		"path outside the grammar": {Kind: spi.LeafUnary, Op: spi.FilterIsNull, Source: spi.SourceData,
			Path: "a'b"},
	} {
		if sql, _, err := leafSQL(view, &counter); err == nil {
			t.Errorf("%s: leafSQL = %q, want an error", name, sql)
		}
	}
}

// TestPlanFor: how the pushed tree becomes the plan's WHERE, its two halves
// and its arguments.
func TestPlanFor(t *testing.T) {
	state := metaFilter(spi.FilterEq, "state", "s")
	city := dataFilter(spi.FilterEq, "city", "Berlin", spi.String)
	name := dataFilter(spi.FilterStartsWith, "name", "ab", spi.String)
	regex := dataFilter(spi.FilterMatchesRegex, "name", "a.*", spi.String)
	group := func(op spi.FilterOp, children ...spi.Filter) spi.Filter {
		return spi.Filter{Op: op, Children: children}
	}
	stateSQL := func(i int) string { return fmt.Sprintf(`state = $%d`, i) }
	citySQL := func(i int) string {
		return fmt.Sprintf(`jsonb_typeof(doc->'city') = 'string' AND (doc->>'city') COLLATE "C" = $%d`, i)
	}
	nameSQL := func(i int) string {
		const s = `(doc->>'name') COLLATE "C"`
		return fmt.Sprintf(`jsonb_typeof(doc->'name') = 'string' AND %s ^@ $%d AND %s >= $%d AND %s < $%d`, s, i, s, i, s, i+1)
	}
	for _, tc := range []struct {
		name                       string
		filter                     spi.Filter
		where, metaWhere, docWhere string
		args                       []any
		residual                   bool
	}{
		{name: "the zero filter matches everything"},
		{name: "one data leaf", filter: city, where: citySQL(1), docWhere: citySQL(1), args: []any{"Berlin"}},
		{name: "one metadata leaf", filter: state, where: stateSQL(1), metaWhere: stateSQL(1), args: []any{"s"}},
		{name: "AND numbers its placeholders across the leaves", filter: group(spi.FilterAnd, name, state, city),
			where:     "(" + nameSQL(1) + ") AND (" + stateSQL(3) + ") AND (" + citySQL(4) + ")",
			metaWhere: "(" + stateSQL(3) + ")",
			docWhere:  "(" + nameSQL(1) + ") AND (" + citySQL(4) + ")",
			args:      []any{"ab", "ac", "s", "Berlin"}},
		{name: "OR is one condition", filter: group(spi.FilterOr, state, city),
			where: "(" + stateSQL(1) + ") OR (" + citySQL(2) + ")", docWhere: "(" + stateSQL(1) + ") OR (" + citySQL(2) + ")", args: []any{"s", "Berlin"}},
		{name: "a group in a group", filter: group(spi.FilterAnd, state, group(spi.FilterOr, city, group(spi.FilterAnd, state, city))),
			where:     "(" + stateSQL(1) + ") AND ((" + citySQL(2) + ") OR ((" + stateSQL(3) + ") AND (" + citySQL(4) + ")))",
			metaWhere: "(" + stateSQL(1) + ")",
			docWhere:  "((" + citySQL(2) + ") OR ((" + stateSQL(3) + ") AND (" + citySQL(4) + ")))",
			args:      []any{"s", "Berlin", "s", "Berlin"}},
		{name: "AND pushes the part it can and re-checks", filter: group(spi.FilterAnd, state, regex), where: stateSQL(1), metaWhere: stateSQL(1), args: []any{"s"}, residual: true},
		{name: "OR with a part it cannot push", filter: group(spi.FilterOr, state, regex), residual: true},
		{name: "a wildcard path", filter: dataFilter(spi.FilterEq, "tags[*]", "x", spi.String), residual: true},
		{name: "the empty AND matches everything", filter: group(spi.FilterAnd)},
		{name: "the empty OR matches nothing, in the re-check", filter: group(spi.FilterOr), residual: true},
		{name: "the empty OR in an AND", filter: group(spi.FilterAnd, state, group(spi.FilterOr)), where: stateSQL(1), metaWhere: stateSQL(1), args: []any{"s"}, residual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planFor(tc.filter)
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			for _, part := range []struct{ name, got, want string }{
				{"where", plan.where, tc.where}, {"metaWhere", plan.metaWhere, tc.metaWhere}, {"docWhere", plan.docWhere, tc.docWhere},
			} {
				if part.got != part.want {
					t.Errorf("%s\n  got  %s\n  want %s", part.name, part.got, part.want)
				}
			}
			if len(plan.args)+len(tc.args) > 0 && !reflect.DeepEqual(plan.args, tc.args) {
				t.Errorf("args = %#v, want %#v", plan.args, tc.args)
			}
			if (plan.residual != nil) != tc.residual {
				t.Errorf("residual present = %t, want %t", plan.residual != nil, tc.residual)
			}
		})
	}
}

// TestPlanFor_RefusesAnUnevaluableFilter: a filter the kernel refuses has no
// plan, whatever the rest of it would push, and the error is the kernel's. A
// presence test on a path that addresses nothing would otherwise select every
// row.
func TestPlanFor_RefusesAnUnevaluableFilter(t *testing.T) {
	state := metaFilter(spi.FilterEq, "state", "s")
	bad := map[string]spi.Filter{
		"range with one bound":          {Op: spi.FilterBetween, Source: spi.SourceData, Path: "v", Values: []any{"a"}, Declared: []spi.DataType{spi.String}},
		"range without bounds":          {Op: spi.FilterBetween, Source: spi.SourceData, Path: "v", Declared: []spi.DataType{spi.String}},
		"temporal range with one bound": {Op: spi.FilterBetween, Source: spi.SourceMeta, Path: "creationDate", Values: []any{"2024-01-15T10:00:00Z"}, Declared: []spi.DataType{spi.ZonedDateTime}, Coercion: spi.CoerceTemporal},
		"temporal range, no bounds":     {Op: spi.FilterBetween, Source: spi.SourceMeta, Path: "creationDate", Declared: []spi.DataType{spi.ZonedDateTime}, Coercion: spi.CoerceTemporal},
		"no declared type":              dataFilter(spi.FilterEq, "v", "x"),
		"path outside the grammar":      dataFilter(spi.FilterIsNull, "a..b", nil),
	}
	for name, f := range bad {
		for shape, filter := range map[string]spi.Filter{
			"alone":  f,
			"in AND": {Op: spi.FilterAnd, Children: []spi.Filter{state, f}},
			"in OR":  {Op: spi.FilterOr, Children: []spi.Filter{state, f}},
		} {
			if plan, err := planFor(filter); !errors.Is(err, spi.ErrUnevaluableLeaf) {
				t.Errorf("%s, %s: planFor = %q, %v; want spi.ErrUnevaluableLeaf", name, shape, plan.where, err)
			}
		}
	}
}

// TestPlanFor_MetaFieldWithoutAColumn: a storage column name ("entity_id",
// "version", "change_type", ...) is not a metadata field name. The kernel
// refuses it, and the renderer refuses it on its own too, never reading it as
// a column or from the document, which holds the entity's data and not its
// metadata.
func TestPlanFor_MetaFieldWithoutAColumn(t *testing.T) {
	for _, path := range []string{"entity_id", "version", "change_type", "created_at"} {
		leaf := metaFilter(spi.FilterEq, path, "abc-123")
		for shape, f := range map[string]spi.Filter{
			"alone":  leaf,
			"in AND": {Op: spi.FilterAnd, Children: []spi.Filter{{Op: spi.FilterIsNull, Path: "state", Source: spi.SourceMeta}, leaf}},
		} {
			if plan, err := planFor(f); !errors.Is(err, spi.ErrUnevaluableLeaf) {
				t.Errorf("planFor(meta %q, %s) = %q, %v; want spi.ErrUnevaluableLeaf", path, shape, plan.where, err)
			}
		}
		counter := 0
		view := spi.LeafView{Kind: spi.LeafUnary, Op: spi.FilterIsNull, Source: spi.SourceMeta, Path: path}
		if sql, _, err := leafSQL(view, &counter); !errors.Is(err, spi.ErrInvalidFilterPath) {
			t.Errorf("leafSQL(meta %q) = %q, %v; want spi.ErrInvalidFilterPath", path, sql, err)
		}
	}
}

// TestMetaFieldColumn: the metadata fields with a column are exactly the
// kernel's metadata vocabulary, and each resolves to its column. The sort keys
// use the same table.
func TestMetaFieldColumn(t *testing.T) {
	want := map[string]string{
		"id":                      "entity_id",
		"state":                   "state",
		"creationDate":            "creation_date",
		"lastUpdateTime":          "last_modified",
		"transitionForLatestSave": "transition",
		"transactionId":           "transaction_id",
	}
	if !reflect.DeepEqual(metaFieldColumn, want) {
		t.Errorf("metaFieldColumn = %v, want %v", metaFieldColumn, want)
	}
	names := spi.MetaFieldNames()
	if len(names) != len(want) {
		t.Errorf("spi.MetaFieldNames has %d names, metaFieldColumn %d: %v", len(names), len(want), names)
	}
	for _, name := range names {
		if got, err := metaColumnFor(name); err != nil || got != want[name] {
			t.Errorf("metaColumnFor(%q) = %q, %v; want %q", name, got, err, want[name])
		}
	}
}

// TestJsonbExtractText: a "[N]" subscript is an integer accessor. A text key
// against a jsonb array gives null.
func TestJsonbExtractText(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"amount", "doc->>'amount'"},
		{"obj.0", "doc->'obj'->>'0'"},
		{"tags[0]", "doc->'tags'->>0"},
		{"items[2].sku", "doc->'items'->2->>'sku'"},
		{"m[0][1]", "doc->'m'->0->>1"},
		// A wildcard has no accessor. It reads nothing, not the array itself.
		{"tags[*]", "doc->>''"},
		{"items[*].sku", "doc->>''"},
		{"m[0][*]", "doc->>''"},
	} {
		if got := jsonbExtractText("doc", tc.path); got != tc.want {
			t.Errorf("jsonbExtractText(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
	if strings.Contains(jsonbExtractJSONB("doc", "tags[*]"), "tags") {
		t.Error("jsonbExtractJSONB reads the array itself for a wildcard path")
	}
}
