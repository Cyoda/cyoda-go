package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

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
	mf, _ := spi.ResolveMetaField(path)
	return []spi.DataType{mf.Type}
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

// atInstant reads the document as a point-in-time statement does: every
// expression over doc.
func atInstant() *docReader { return &docReader{root: statementRoot(true)} }

// num is a JSON number operand, as the condition parser gives it.
func num(s string) json.Number { return json.Number(s) }

// TestLeafSQL: the SQL and the arguments of every leaf the planner pushes.
func TestLeafSQL(t *testing.T) {
	const (
		n  = `cyoda_jsonb_numeric(doc->'v')`
		s  = `(doc->>'v') COLLATE "C"`
		gs = `jsonb_typeof(doc->'v') = 'string' AND `
	)
	admits := func(d spi.DataType) string { return admissionSQL(func() string { return n }, d) }
	const ten, later = "2024-01-15T10:00:00Z", "2024-01-15T10:00:01.000002Z"
	// Half a microsecond after ten.
	const between = "2024-01-15T10:00:00.0000005Z"
	atTen := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	atLater := atTen.Add(time.Second + 2*time.Microsecond)
	const uuidUpper, uuidText = "6BA7B810-9DAD-11D1-80B4-00C04FD430C8", "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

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
		{"text EQUALS on a date-or-text field", dataFilter(spi.FilterEq, "v", "x", spi.LocalDate, spi.String), gs + s + ` = $1`, []any{"x"}},
		{"CONTAINS", dataFilter(spi.FilterContains, "v", "50%", spi.String), gs + `strpos(` + s + `, $1) > 0`, []any{"50%"}},
		{"ENDS_WITH", dataFilter(spi.FilterEndsWith, "v", "ab", spi.String), gs + `right(` + s + `, char_length($1)) = $1`, []any{"ab"}},
		{"STARTS_WITH", dataFilter(spi.FilterStartsWith, "v", "ab", spi.String), gs + s + ` ^@ $1 AND ` + s + ` >= $1 AND ` + s + ` < $2`, []any{"ab", "ac"}},
		{"STARTS_WITH without a successor", dataFilter(spi.FilterStartsWith, "v", "\U0010FFFF", spi.String), gs + s + ` ^@ $1 AND ` + s + ` >= $1`, []any{"\U0010FFFF"}},
		{"STARTS_WITH the empty text", dataFilter(spi.FilterStartsWith, "v", "", spi.String), `jsonb_typeof(doc->'v') = 'string'`, nil},

		// Booleans.
		{"boolean EQUALS true", dataFilter(spi.FilterEq, "v", true, spi.Boolean), `doc->'v' = 'true'::jsonb`, nil},
		{"boolean EQUALS false", dataFilter(spi.FilterEq, "v", false, spi.Boolean), `doc->'v' = 'false'::jsonb`, nil},

		// The operand's JSON kind decides which values it is compared with.
		{"a number on a number-or-text field", dataFilter(spi.FilterEq, "v", num("42"), spi.Integer, spi.String), n + ` = $1::numeric AND ` + admits(spi.Integer), []any{"42"}},
		{"a text on a number-or-text field", dataFilter(spi.FilterEq, "v", "42", spi.Integer, spi.String), gs + s + ` = $1`, []any{"42"}},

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
		{"position with no condition", dataFilter(spi.FilterGt, "tags[0]", num("1e131072"), spi.UnboundDecimal), `FALSE`, nil},

		// Metadata text. A UUID column holds the canonical spelling.
		{"id EQUALS", metaFilter(spi.FilterEq, "id", uuidUpper), `entity_id COLLATE "C" = $1`, []any{uuidText}},
		{"transactionId EQUALS", metaFilter(spi.FilterEq, "transactionId", uuidUpper), `transaction_id = $1`, []any{uuidText}},
		{"state EQUALS", metaFilter(spi.FilterEq, "state", "s"), `state = $1`, []any{"s"}},
		{"transitionForLatestSave EQUALS", metaFilter(spi.FilterEq, "transitionForLatestSave", "t"), `transition = $1`, []any{"t"}},
		{"state GREATER_THAN", metaFilter(spi.FilterGt, "state", "s"), `state COLLATE "C" > $1`, []any{"s"}},
		{"state BETWEEN", metaRange(spi.FilterBetween, "state", "a", "f"), `state COLLATE "C" > $1 AND state COLLATE "C" < $2`, []any{"a", "f"}},
		{"state BETWEEN_INCLUSIVE", metaRange(spi.FilterBetweenInclusive, "state", "a", "f"), `state COLLATE "C" >= $1 AND state COLLATE "C" <= $2`, []any{"a", "f"}},
		{"state CONTAINS", metaFilter(spi.FilterContains, "state", "s"), `strpos(state COLLATE "C", $1) > 0`, []any{"s"}},
		{"state STARTS_WITH", metaFilter(spi.FilterStartsWith, "state", "s"), `state COLLATE "C" ^@ $1 AND state COLLATE "C" >= $1 AND state COLLATE "C" < $2`, []any{"s", "t"}},
		{"state ENDS_WITH", metaFilter(spi.FilterEndsWith, "state", "s"), `right(state COLLATE "C", char_length($1)) = $1`, []any{"s"}},

		// An empty text column is an absent value: a comparison that the empty
		// text satisfies leaves it out.
		{"state IS_NULL", metaFilter(spi.FilterIsNull, "state", nil), `state = ''`, nil},
		{"transactionId NOT_NULL", metaFilter(spi.FilterNotNull, "transactionId", nil), `transaction_id <> ''`, nil},
		{"state EQUALS the empty text", metaFilter(spi.FilterEq, "state", ""), `state <> '' AND state = $1`, []any{""}},
		{"state GREATER_THAN the empty text", metaFilter(spi.FilterGt, "state", ""), `state COLLATE "C" > $1`, []any{""}},
		{"state GREATER_OR_EQUAL the empty text", metaFilter(spi.FilterGte, "state", ""), `state <> '' AND state COLLATE "C" >= $1`, []any{""}},
		{"state LESS_THAN", metaFilter(spi.FilterLt, "state", "s"), `state <> '' AND state COLLATE "C" < $1`, []any{"s"}},
		{"transitionForLatestSave LESS_OR_EQUAL", metaFilter(spi.FilterLte, "transitionForLatestSave", "s"), `transition <> '' AND transition COLLATE "C" <= $1`, []any{"s"}},
		{"state BETWEEN_INCLUSIVE from the empty text", metaRange(spi.FilterBetweenInclusive, "state", "", "f"), `state <> '' AND state COLLATE "C" >= $1 AND state COLLATE "C" <= $2`, []any{"", "f"}},
		{"state CONTAINS the empty text", metaFilter(spi.FilterContains, "state", ""), `state <> ''`, nil},
		{"state STARTS_WITH the empty text", metaFilter(spi.FilterStartsWith, "state", ""), `state <> ''`, nil},
		{"state ENDS_WITH the empty text", metaFilter(spi.FilterEndsWith, "state", ""), `state <> ''`, nil},

		// Metadata instants, at the column's microseconds.
		{"creationDate IS_NULL", metaFilter(spi.FilterIsNull, "creationDate", nil), `creation_date IS NULL`, nil},
		{"lastUpdateTime NOT_NULL", metaFilter(spi.FilterNotNull, "lastUpdateTime", nil), `last_modified IS NOT NULL`, nil},
		{"creationDate LESS_THAN", metaFilter(spi.FilterLt, "creationDate", ten), `creation_date < $1`, []any{atTen}},
		{"creationDate LESS_OR_EQUAL", metaFilter(spi.FilterLte, "creationDate", ten), `creation_date <= $1`, []any{atTen}},
		{"creationDate GREATER_OR_EQUAL", metaFilter(spi.FilterGte, "creationDate", ten), `creation_date >= $1`, []any{atTen}},
		{"creationDate GREATER_THAN", metaFilter(spi.FilterGt, "creationDate", later), `creation_date > $1`, []any{atLater}},
		{"lastUpdateTime EQUALS", metaFilter(spi.FilterEq, "lastUpdateTime", later), `last_modified = $1`, []any{atLater}},
		{"creationDate BETWEEN", metaRange(spi.FilterBetween, "creationDate", ten, later), `creation_date > $1 AND creation_date < $2`, []any{atTen, atLater}},
		{"creationDate BETWEEN_INCLUSIVE", metaRange(spi.FilterBetweenInclusive, "creationDate", ten, later), `creation_date >= $1 AND creation_date <= $2`, []any{atTen, atLater}},

		// An operand between two microseconds equals no stamp, and every stamp
		// is on one side of it.
		{"finer than the column, EQUALS", metaFilter(spi.FilterEq, "creationDate", between), `FALSE`, nil},
		{"finer than the column, LESS_THAN", metaFilter(spi.FilterLt, "creationDate", between), `creation_date <= $1`, []any{atTen}},
		{"finer than the column, LESS_OR_EQUAL", metaFilter(spi.FilterLte, "creationDate", between), `creation_date <= $1`, []any{atTen}},
		{"finer than the column, GREATER_THAN", metaFilter(spi.FilterGt, "creationDate", between), `creation_date > $1`, []any{atTen}},
		{"finer than the column, GREATER_OR_EQUAL", metaFilter(spi.FilterGte, "creationDate", between), `creation_date > $1`, []any{atTen}},
		{"finer than the column, before 1970", metaFilter(spi.FilterGte, "creationDate", "1969-12-31T23:59:59.9999995Z"), `creation_date > $1`, []any{time.Unix(0, -1000).UTC()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := leafViewOf(t, tc.leaf)
			if got := classifyLeaf(view); got != spi.LeafExact {
				t.Errorf("classifyLeaf = %v, want LeafExact", got)
			}
			counter := 0
			sql, args, err := leafSQL(view, atInstant(), &counter)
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

// TestDateLeafSQL: a date or time condition on a data field compares the date
// key of the stored value as the condition's type with the key of the
// operand, bound as a numeric. The key is NULL for every other value, so the
// condition needs no other test of the kind, and the leaf is exact.
func TestDateLeafSQL(t *testing.T) {
	const (
		zoned = `cyoda_date_key(doc->'v', 'ZONED_DATE_TIME')`
		date  = `cyoda_date_key(doc->'v', 'LOCAL_DATE')`
		clock = `cyoda_date_key(doc->'v', 'LOCAL_TIME')`
	)
	for _, tc := range []struct {
		name string
		leaf spi.Filter
		sql  string
		keys []string
	}{
		{"EQUALS", dataFilter(spi.FilterEq, "v", "2024-01-01T01:00:00+01:00", spi.ZonedDateTime),
			zoned + ` = $1`, []string{"1704067200000000000"}},
		{"GREATER_THAN", dataFilter(spi.FilterGt, "v", "2024-01-01T00:00Z", spi.ZonedDateTime),
			zoned + ` > $1`, []string{"1704067200000000000"}},
		{"LESS_OR_EQUAL before 1970", dataFilter(spi.FilterLte, "v", "1969-12-31T23:59:59.9Z", spi.ZonedDateTime),
			zoned + ` <= $1`, []string{"-100000000"}},
		{"BETWEEN_INCLUSIVE", dataRange(spi.FilterBetweenInclusive, "v", "2024-01-01T00:00:00Z", "2024-01-15T00:00:00Z", spi.ZonedDateTime),
			zoned + ` >= $1 AND ` + zoned + ` <= $2`, []string{"1704067200000000000", "1705276800000000000"}},
		{"BETWEEN", dataRange(spi.FilterBetween, "v", "10:00", "12:30:00.5", spi.LocalTime),
			clock + ` > $1 AND ` + clock + ` < $2`, []string{"36000000000000", "45000500000000"}},
		{"a date on a date-or-text field", dataFilter(spi.FilterGte, "v", "2024-01-15", spi.LocalDate, spi.String),
			date + ` >= $1`, []string{"1705276800000000000"}},
		{"nested path", dataFilter(spi.FilterEq, "a.b", "2024-01-15", spi.LocalDate),
			`cyoda_date_key(doc->'a'->'b', 'LOCAL_DATE') = $1`, []string{"1705276800000000000"}},
		{"position", dataFilter(spi.FilterLt, "tags[0]", "2024-01-15", spi.LocalDate),
			`jsonb_typeof(doc->'tags') = 'array' AND (cyoda_date_key(doc->'tags'->0, 'LOCAL_DATE') < $1)`, []string{"1705276800000000000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := leafViewOf(t, tc.leaf)
			if got := classifyLeaf(view); got != spi.LeafExact {
				t.Errorf("classifyLeaf = %v, want LeafExact", got)
			}
			counter := 0
			sql, args, err := leafSQL(view, atInstant(), &counter)
			if err != nil {
				t.Fatalf("leafSQL: %v", err)
			}
			if sql != tc.sql {
				t.Errorf("sql\n  got  %s\n  want %s", sql, tc.sql)
			}
			var keys []string
			for _, a := range args {
				n, ok := a.(pgtype.Numeric)
				if !ok || !n.Valid || n.Exp != 0 || n.NaN || n.InfinityModifier != pgtype.Finite {
					t.Fatalf("argument %#v is no whole numeric", a)
				}
				keys = append(keys, n.Int.String())
			}
			if !reflect.DeepEqual(keys, tc.keys) {
				t.Errorf("keys = %v, want %v", keys, tc.keys)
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
		"U+0000 in EQUALS":            dataFilter(spi.FilterEq, "v", nul, spi.String),
		"U+0000 in BETWEEN, lower":    dataRange(spi.FilterBetween, "v", nul, "b", spi.String),
		"U+0000 in BETWEEN, upper":    dataRange(spi.FilterBetween, "v", "a", nul, spi.String),
		"U+0000 among dates":          dataFilter(spi.FilterContains, "v", nul, spi.LocalDate, spi.String),
		"U+0000 in CONTAINS":          dataFilter(spi.FilterContains, "v", nul, spi.String),
		"U+0000 in STARTS_WITH":       dataFilter(spi.FilterStartsWith, "v", nul, spi.String),
		"U+0000 in a metadata EQUALS": metaFilter(spi.FilterEq, "state", nul),
		"bytes that are no UTF-8":     dataFilter(spi.FilterEq, "v", "a\xff", spi.String),
	} {
		t.Run(name, func(t *testing.T) {
			if got := classifyLeaf(leafViewOf(t, leaf)); got != spi.LeafResidual {
				t.Errorf("classifyLeaf = %v, want LeafResidual", got)
			}
			plan, err := planFor(leaf, statementRoot(true))
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			if plan.where != "" || len(plan.args) != 0 || plan.residual == nil {
				t.Errorf("plan = %q %v, residual %t; want no SQL and a residual", plan.where, plan.args, plan.residual != nil)
			}
		})
	}
}

// TestClassifyLeaf_Superset: a text test on a field that also declares a date
// type selects the stored dates too, which the kernel reads as no text. The
// plan keeps the re-check that drops them.
func TestClassifyLeaf_Superset(t *testing.T) {
	for name, leaf := range map[string]spi.Filter{
		"LESS_THAN":   dataFilter(spi.FilterLt, "v", "x", spi.LocalDate, spi.String),
		"BETWEEN":     dataRange(spi.FilterBetween, "v", "a", "x", spi.ZonedDateTime, spi.String),
		"CONTAINS":    dataFilter(spi.FilterContains, "v", "2024", spi.Year, spi.String),
		"STARTS_WITH": dataFilter(spi.FilterStartsWith, "v", "", spi.LocalTime, spi.String),
	} {
		if got := classifyLeaf(leafViewOf(t, leaf)); got != spi.LeafSuperset {
			t.Errorf("%s: classifyLeaf = %v, want LeafSuperset", name, got)
		}
		plan, err := planFor(leaf, statementRoot(true))
		if err != nil || plan.where == "" || plan.residual == nil {
			t.Errorf("%s: plan = %q, residual %t, %v; want SQL and a residual", name, plan.where, plan.residual != nil, err)
		}
	}
}

// TestLeafSQL_RefusesWhatItCannotRender: a leaf with no SQL fails the plan. It
// is never rendered as some other reading of the field.
func TestLeafSQL_RefusesWhatItCannotRender(t *testing.T) {
	counter := 0
	for name, view := range map[string]spi.LeafView{
		"data UUID":     leafViewOf(t, dataFilter(spi.FilterEq, "v", "6ba7b810-9dad-11d1-80b4-00c04fd430c8", spi.UUIDType)),
		"wildcard path": {Kind: spi.LeafUnary, Op: spi.FilterIsNull, Source: spi.SourceData, Path: "tags[*]"},
		"path outside the grammar": {Kind: spi.LeafUnary, Op: spi.FilterIsNull, Source: spi.SourceData,
			Path: "a'b"},
	} {
		if sql, _, err := leafSQL(view, atInstant(), &counter); err == nil {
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
			plan, err := planFor(tc.filter, statementRoot(true))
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
		"temporal range with one bound": {Op: spi.FilterBetween, Source: spi.SourceMeta, Path: "creationDate", Values: []any{"2024-01-15T10:00:00Z"}, Declared: []spi.DataType{spi.ZonedDateTime}},
		"temporal range, no bounds":     {Op: spi.FilterBetween, Source: spi.SourceMeta, Path: "creationDate", Declared: []spi.DataType{spi.ZonedDateTime}},
		"no declared type":              dataFilter(spi.FilterEq, "v", "x"),
		"path outside the grammar":      dataFilter(spi.FilterIsNull, "a..b", nil),
	}
	for name, f := range bad {
		for shape, filter := range map[string]spi.Filter{
			"alone":  f,
			"in AND": {Op: spi.FilterAnd, Children: []spi.Filter{state, f}},
			"in OR":  {Op: spi.FilterOr, Children: []spi.Filter{state, f}},
		} {
			if plan, err := planFor(filter, statementRoot(true)); !errors.Is(err, spi.ErrUnevaluableLeaf) {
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
		leaf := spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: path, Value: "abc-123", Declared: []spi.DataType{spi.String}}
		for shape, f := range map[string]spi.Filter{
			"alone":  leaf,
			"in AND": {Op: spi.FilterAnd, Children: []spi.Filter{{Op: spi.FilterIsNull, Path: "state", Source: spi.SourceMeta}, leaf}},
		} {
			if plan, err := planFor(f, statementRoot(true)); !errors.Is(err, spi.ErrUnevaluableLeaf) {
				t.Errorf("planFor(meta %q, %s) = %q, %v; want spi.ErrUnevaluableLeaf", path, shape, plan.where, err)
			}
		}
		counter := 0
		view := spi.LeafView{Kind: spi.LeafUnary, Op: spi.FilterIsNull, Source: spi.SourceMeta, Path: path}
		if sql, _, err := leafSQL(view, atInstant(), &counter); !errors.Is(err, spi.ErrInvalidFilterPath) {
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

// TestPlanFor_ListOfStates: a filter that compares the state with more than one
// value in an OR, wherever the OR stands, makes the statement write its tenant
// with tenantParam. No other condition does.
func TestPlanFor_ListOfStates(t *testing.T) {
	state := func(s string) spi.Filter { return metaFilter(spi.FilterEq, "state", s) }
	field := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "code", Value: "A", Declared: []spi.DataType{spi.String}}
	group := func(op spi.FilterOp, children ...spi.Filter) spi.Filter {
		return spi.Filter{Op: op, Children: children}
	}
	or := func(children ...spi.Filter) spi.Filter { return group(spi.FilterOr, children...) }
	for name, c := range map[string]struct {
		filter spi.Filter
		want   bool
	}{
		"no filter":                 {spi.Filter{}, false},
		"one state":                 {state("A"), false},
		"two states":                {or(state("A"), state("B")), true},
		"a list and a field":        {group(spi.FilterAnd, or(state("A"), state("B")), field), true},
		"a list in nested ORs":      {or(state("A"), or(field, state("B"))), true},
		"one state or a field":      {or(state("A"), field), false},
		"a state other than one":    {metaFilter(spi.FilterNe, "state", "A"), false},
		"the state and two changes": {group(spi.FilterAnd, state("A"), or(metaFilter(spi.FilterEq, "transitionForLatestSave", "x"), metaFilter(spi.FilterEq, "transitionForLatestSave", "y"))), false},
	} {
		plan, err := planFor(c.filter, statementRoot(true))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if plan.averageTenant != c.want {
			t.Errorf("%s: averageTenant = %t, want %t", name, plan.averageTenant, c.want)
		}
	}
}
