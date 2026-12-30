package sqlite

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
)

func compareOn(path string, op spi.FilterOp, operand any, declared ...spi.DataType) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceData, Path: path, Value: operand, Declared: declared}
}

func rangeOn(path string, op spi.FilterOp, lo, hi any, declared ...spi.DataType) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceData, Path: path, Values: []any{lo, hi}, Declared: declared}
}

// metaOn is a leaf on a metadata field, declared as [spi.ConditionToFilter]
// declares it.
func metaOn(field string, op spi.FilterOp, operand any) spi.Filter {
	f := spi.Filter{Op: op, Source: spi.SourceMeta, Path: field, Value: operand}
	if pair, ok := operand.([]any); ok {
		f.Value, f.Values = nil, pair
	}
	if mf, ok := spi.ResolveMetaField(field); ok {
		f.Declared = []spi.DataType{mf.Type}
	}
	return f
}

// stepsFrom is the binary64 value n steps above x, or below it for a negative n.
func stepsFrom(x float64, n int) float64 {
	for ; n > 0; n-- {
		x = math.Nextafter(x, math.Inf(1))
	}
	for ; n < 0; n++ {
		x = math.Nextafter(x, math.Inf(-1))
	}
	return x
}

// TestLeafSQL states, per leaf, how it is classified and what is pushed for
// it. Whether that SQL selects the right rows is TestPushdownSoundness's
// question. In want, {T}, {J} and {raw} are the JSON type, the value and the
// JSON text of the addressed field.
func TestLeafSQL(t *testing.T) {
	const (
		atLeast = "{T} IN ('integer','real') AND (CAST({J} AS REAL) >= ? AND deleted = 0 OR length({raw}) > 1000 AND deleted = 0 OR state = NULL AND deleted = 0)"
		atMost  = "{T} IN ('integer','real') AND (CAST({J} AS REAL) <= ? AND deleted = 0 OR length({raw}) > 1000 AND deleted = 0 OR state = NULL AND deleted = 0)"
		within  = "{T} IN ('integer','real') AND (CAST({J} AS REAL) BETWEEN ? AND ? AND deleted = 0 OR length({raw}) > 1000 AND deleted = 0 OR state = NULL AND deleted = 0)"
	)
	num := func(s string) json.Number { return json.Number(s) }
	inf := math.Inf(1)
	// 2024-01-01T00:00:00Z and 2025-01-01T00:00:00Z in microseconds.
	const y2024, y2025 = int64(1704067200000000), int64(1735689600000000)
	const uuidUpper, uuidText = "550E8400-E29B-41D4-A716-446655440000", "550e8400-e29b-41d4-a716-446655440000"
	// 100,001 digits behind an exponent of -100,000, for a value next to 1.
	nextToOne := "1." + strings.Repeat("0", 99_999) + "1"
	// As many digits and a larger exponent, for a value next to 0.00001.
	nextToTiny := "0.00001" + strings.Repeat("0", 99_999) + "1"

	cases := []struct {
		name   string
		filter spi.Filter
		class  spi.LeafClass
		want   string // "" for a leaf that is not pushed
		args   []any
	}{
		{"IS_NULL", compareOn("f", spi.FilterIsNull, nil), spi.LeafExact, "{J} IS NULL", nil},
		{"NOT_NULL", compareOn("f", spi.FilterNotNull, nil), spi.LeafExact, "{J} IS NOT NULL", nil},
		{"IS_NULL on two declared types", compareOn("f", spi.FilterIsNull, nil, spi.Integer, spi.String), spi.LeafExact, "{J} IS NULL", nil},
		{"NOT_NULL on a date", compareOn("f", spi.FilterNotNull, nil, spi.LocalDate), spi.LeafExact, "{J} IS NOT NULL", nil},

		{"number >", compareOn("f", spi.FilterGt, num("25"), spi.Double), spi.LeafSuperset, atLeast, []any{stepsFrom(25, -2)}},
		{"number >=", compareOn("f", spi.FilterGte, num("25"), spi.Double), spi.LeafSuperset, atLeast, []any{stepsFrom(25, -2)}},
		{"number <", compareOn("f", spi.FilterLt, num("25"), spi.Double), spi.LeafSuperset, atMost, []any{stepsFrom(25, 2)}},
		{"number <=", compareOn("f", spi.FilterLte, num("25"), spi.Double), spi.LeafSuperset, atMost, []any{stepsFrom(25, 2)}},
		{"number =", compareOn("f", spi.FilterEq, num("3.14"), spi.Double), spi.LeafSuperset, within, []any{stepsFrom(3.14, -2), stepsFrom(3.14, 2)}},
		{"number = with a Go float operand", compareOn("f", spi.FilterEq, float64(25), spi.Double), spi.LeafSuperset, within, []any{stepsFrom(25, -2), stepsFrom(25, 2)}},
		{"number BETWEEN", rangeOn("f", spi.FilterBetween, num("10"), num("20.5"), spi.Double), spi.LeafSuperset, within, []any{stepsFrom(10, -2), stepsFrom(20.5, 2)}},
		{"number BETWEEN_INCLUSIVE", rangeOn("f", spi.FilterBetweenInclusive, num("10"), num("20.5"), spi.Double), spi.LeafSuperset, within, []any{stepsFrom(10, -2), stepsFrom(20.5, 2)}},
		{"fraction on a whole-number field is folded", compareOn("f", spi.FilterGt, num("12.5"), spi.Integer), spi.LeafSuperset, atLeast, []any{stepsFrom(12, -2)}},
		{"operand above the type's range is a presence test", compareOn("f", spi.FilterLt, num("1e400"), spi.Integer), spi.LeafSuperset, "{T} IN ('integer','real')", nil},
		{"operand no DOUBLE can equal", compareOn("f", spi.FilterEq, num("0.12345678901234567"), spi.Double), spi.LeafExact, "0", nil},
		{"operand above binary64, =", compareOn("f", spi.FilterEq, num("1e400"), spi.UnboundDecimal), spi.LeafSuperset, within, []any{stepsFrom(inf, -2), inf}},
		{"operand above binary64, <", compareOn("f", spi.FilterLt, num("1e2000000000"), spi.UnboundDecimal), spi.LeafSuperset, atMost, []any{inf}},
		{"operand below binary64, >", compareOn("f", spi.FilterGt, num("-1e400"), spi.UnboundDecimal), spi.LeafSuperset, atLeast, []any{-inf}},
		{"operand too small for binary64", compareOn("f", spi.FilterEq, num("1e-400"), spi.UnboundDecimal), spi.LeafSuperset, within, []any{stepsFrom(0, -2), stepsFrom(0, 2)}},
		{"operand of many digits", compareOn("f", spi.FilterGt, num(nextToOne), spi.UnboundDecimal), spi.LeafSuperset, atLeast, []any{stepsFrom(1, -2)}},
		{"negative operand of many digits", compareOn("f", spi.FilterLt, num("-"+nextToOne), spi.UnboundDecimal), spi.LeafSuperset, atMost, []any{stepsFrom(-1, 2)}},
		{"small operand of many digits", compareOn("f", spi.FilterEq, num(nextToTiny), spi.UnboundDecimal), spi.LeafSuperset, within, []any{stepsFrom(0.00001, -2), stepsFrom(0.00001, 2)}},
		{"BETWEEN from an operand of many digits", rangeOn("f", spi.FilterBetween, num(nextToOne), num("10"), spi.Integer), spi.LeafSuperset, within, []any{stepsFrom(1, -2), stepsFrom(10, 2)}},

		{"text =", compareOn("f", spi.FilterEq, "Berlin", spi.String), spi.LeafExact, "{T} = 'text' AND {J} = ?", []any{"Berlin"}},
		{"text >", compareOn("f", spi.FilterGt, "b", spi.String), spi.LeafExact, "{T} = 'text' AND {J} > ?", []any{"b"}},
		{"text >=", compareOn("f", spi.FilterGte, "b", spi.String), spi.LeafExact, "{T} = 'text' AND {J} >= ?", []any{"b"}},
		{"text <", compareOn("f", spi.FilterLt, "b", spi.String), spi.LeafExact, "{T} = 'text' AND {J} < ?", []any{"b"}},
		{"text <=", compareOn("f", spi.FilterLte, "b", spi.String), spi.LeafExact, "{T} = 'text' AND {J} <= ?", []any{"b"}},
		{"text BETWEEN", rangeOn("f", spi.FilterBetween, "a", "c", spi.String), spi.LeafExact, "{T} = 'text' AND {J} > ? AND {J} < ?", []any{"a", "c"}},
		{"text BETWEEN_INCLUSIVE", rangeOn("f", spi.FilterBetweenInclusive, "a", "c", spi.String), spi.LeafExact, "{T} = 'text' AND {J} >= ? AND {J} <= ?", []any{"a", "c"}},
		{"plain text = on a date-or-text field", compareOn("f", spi.FilterEq, "abc", spi.ZonedDateTime, spi.String), spi.LeafExact, "{T} = 'text' AND {J} = ?", []any{"abc"}},
		{"a date of no declared type = on a date-or-text field", compareOn("f", spi.FilterEq, "2024-01", spi.ZonedDateTime, spi.String), spi.LeafExact, "{T} = 'text' AND {J} = ?", []any{"2024-01"}},
		{"plain text < on a date-or-text field", compareOn("f", spi.FilterLt, "abc", spi.ZonedDateTime, spi.String), spi.LeafSuperset, "{T} = 'text' AND {J} < ?", []any{"abc"}},
		{"plain text BETWEEN on a date-or-text field", rangeOn("f", spi.FilterBetween, "a", "c", spi.LocalDate, spi.String), spi.LeafSuperset, "{T} = 'text' AND {J} > ? AND {J} < ?", []any{"a", "c"}},

		{"true", compareOn("f", spi.FilterEq, true, spi.Boolean), spi.LeafExact, "{J} = 1 AND {T} = 'true'", nil},
		{"false", compareOn("f", spi.FilterEq, false, spi.Boolean), spi.LeafExact, "{J} = 0 AND {T} = 'false'", nil},

		{"CONTAINS", compareOn("f", spi.FilterContains, "a%b", spi.String), spi.LeafExact, "{T} = 'text' AND instr({J}, ?) > 0", []any{"a%b"}},
		{"STARTS_WITH", compareOn("f", spi.FilterStartsWith, "Al", spi.String), spi.LeafExact, "{T} = 'text' AND substr({J}, 1, length(?)) = ?", []any{"Al", "Al"}},
		{"ENDS_WITH", compareOn("f", spi.FilterEndsWith, ".com", spi.String), spi.LeafExact, "{T} = 'text' AND substr({J}, -length(?)) = ?", []any{".com", ".com"}},
		{"STARTS_WITH on a date-or-text field", compareOn("f", spi.FilterStartsWith, "2024-", spi.LocalDate, spi.String), spi.LeafSuperset, "{T} = 'text' AND substr({J}, 1, length(?)) = ?", []any{"2024-", "2024-"}},
		{"CONTAINS nothing", compareOn("f", spi.FilterContains, "", spi.String), spi.LeafExact, "{T} = 'text'", nil},
		{"STARTS_WITH nothing", compareOn("f", spi.FilterStartsWith, "", spi.String), spi.LeafExact, "{T} = 'text'", nil},
		{"ENDS_WITH nothing", compareOn("f", spi.FilterEndsWith, "", spi.String), spi.LeafExact, "{T} = 'text'", nil},

		{"number on a number-or-text field", compareOn("f", spi.FilterEq, num("42"), spi.Integer, spi.String), spi.LeafSuperset, within, []any{stepsFrom(42, -2), stepsFrom(42, 2)}},
		{"text on a number-or-text field", compareOn("f", spi.FilterEq, "42", spi.Integer, spi.String), spi.LeafExact, "{T} = 'text' AND {J} = ?", []any{"42"}},
		{"text BETWEEN on a number-or-text field", rangeOn("f", spi.FilterBetween, "10", "30", spi.Integer, spi.String), spi.LeafExact, "{T} = 'text' AND {J} > ? AND {J} < ?", []any{"10", "30"}},

		{"nested path", compareOn("a.b", spi.FilterEq, "x", spi.String), spi.LeafExact, "{T} = 'text' AND {J} = ?", []any{"x"}},
		{"digit key", compareOn("obj.0", spi.FilterNotNull, nil), spi.LeafExact, "{J} IS NOT NULL", nil},
		{"positional path", compareOn("tags[0]", spi.FilterEq, "x", spi.String), spi.LeafExact, "{T} = 'text' AND {J} = ?", []any{"x"}},
		{"positional path, number", compareOn("items[2].n", spi.FilterGt, num("1"), spi.Long), spi.LeafSuperset, atLeast, []any{stepsFrom(1, -2)}},

		{"UUID", compareOn("f", spi.FilterEq, uuidText, spi.UUIDType), spi.LeafResidual, "", nil},
		{"date", compareOn("f", spi.FilterLte, "2021-01-01T00:00:00Z", spi.ZonedDateTime), spi.LeafExact,
			"cyoda_date_key({raw}, 'ZONED_DATE_TIME') <= ?", []any{hexKey(t, "800000005fee660000000000")}},
		{"date on a date-or-text field", compareOn("f", spi.FilterEq, "2024-01-01T00:00:00Z", spi.ZonedDateTime, spi.String), spi.LeafExact,
			"cyoda_date_key({raw}, 'ZONED_DATE_TIME') = ?", []any{hexKey(t, "800000006592008000000000")}},
		{"date BETWEEN", rangeOn("f", spi.FilterBetween, "2021-01-01", "2022-01-01", spi.LocalDate), spi.LeafExact,
			"cyoda_date_key({raw}, 'LOCAL_DATE') > ? AND cyoda_date_key({raw}, 'LOCAL_DATE') < ?",
			[]any{hexKey(t, "800000005fee660000000000"), hexKey(t, "8000000061cf998000000000")}},

		// A UUID column holds the canonical spelling, whatever the operand's.
		{"id", metaOn("id", spi.FilterEq, uuidUpper), spi.LeafExact, "entity_id = ?", []any{uuidText}},
		{"transactionId", metaOn("transactionId", spi.FilterEq, uuidUpper), spi.LeafExact, "transaction_id = ?", []any{uuidText}},
		{"state", metaOn("state", spi.FilterEq, "ACTIVE"), spi.LeafExact, "state = ?", []any{"ACTIVE"}},
		{"state BETWEEN", metaOn("state", spi.FilterBetween, []any{"a", "c"}), spi.LeafExact, "state > ? AND state < ?", []any{"a", "c"}},
		{"state CONTAINS", metaOn("state", spi.FilterContains, "vail"), spi.LeafExact, "instr(state, ?) > 0", []any{"vail"}},
		{"state STARTS_WITH", metaOn("state", spi.FilterStartsWith, "av"), spi.LeafExact, "substr(state, 1, length(?)) = ?", []any{"av", "av"}},
		{"state ENDS_WITH", metaOn("state", spi.FilterEndsWith, "le"), spi.LeafExact, "substr(state, -length(?)) = ?", []any{"le", "le"}},

		// An empty text column is an absent value: a comparison that the empty
		// text satisfies leaves it out.
		{"state IS_NULL", metaOn("state", spi.FilterIsNull, nil), spi.LeafExact, "state = ''", nil},
		{"transactionId NOT_NULL", metaOn("transactionId", spi.FilterNotNull, nil), spi.LeafExact, "transaction_id <> ''", nil},
		{"state = empty", metaOn("state", spi.FilterEq, ""), spi.LeafExact, "state <> '' AND state = ?", []any{""}},
		{"state > empty", metaOn("state", spi.FilterGt, ""), spi.LeafExact, "state > ?", []any{""}},
		{"state >= empty", metaOn("state", spi.FilterGte, ""), spi.LeafExact, "state <> '' AND state >= ?", []any{""}},
		{"state <", metaOn("state", spi.FilterLt, "b"), spi.LeafExact, "state <> '' AND state < ?", []any{"b"}},
		{"transitionForLatestSave <=", metaOn("transitionForLatestSave", spi.FilterLte, "x"), spi.LeafExact, "transition <> '' AND transition <= ?", []any{"x"}},
		{"state BETWEEN_INCLUSIVE", metaOn("state", spi.FilterBetweenInclusive, []any{"a", "c"}), spi.LeafExact, "state >= ? AND state <= ?", []any{"a", "c"}},
		{"state BETWEEN_INCLUSIVE from empty", metaOn("state", spi.FilterBetweenInclusive, []any{"", "c"}), spi.LeafExact, "state <> '' AND state >= ? AND state <= ?", []any{"", "c"}},
		{"state ENDS_WITH nothing", metaOn("state", spi.FilterEndsWith, ""), spi.LeafExact, "state <> ''", nil},

		{"creationDate IS_NULL", metaOn("creationDate", spi.FilterIsNull, nil), spi.LeafExact, "created_at IS NULL", nil},
		{"creationDate NOT_NULL", metaOn("creationDate", spi.FilterNotNull, nil), spi.LeafExact, "created_at IS NOT NULL", nil},
		{"creationDate =", metaOn("creationDate", spi.FilterEq, "2024-01-01T00:00:00.000001Z"), spi.LeafExact, "created_at = ?", []any{y2024 + 1}},
		{"creationDate >", metaOn("creationDate", spi.FilterGt, "2024-01-01T01:00:00+01:00"), spi.LeafExact, "created_at > ?", []any{y2024}},
		{"creationDate >=", metaOn("creationDate", spi.FilterGte, "2024-01-01T00:00:00.0009Z"), spi.LeafExact, "created_at >= ?", []any{y2024 + 900}},
		{"creationDate <", metaOn("creationDate", spi.FilterLt, "2024-01-01T00:00:00Z"), spi.LeafExact, "created_at < ?", []any{y2024}},
		{"lastUpdateTime <=", metaOn("lastUpdateTime", spi.FilterLte, "2024-01-01T00:00:00Z"), spi.LeafExact, "updated_at <= ?", []any{y2024}},
		{"creationDate BETWEEN", metaOn("creationDate", spi.FilterBetween, []any{"2024-01-01T00:00:00Z", "2025-01-01T00:00:00Z"}), spi.LeafExact,
			"created_at > ? AND created_at < ?", []any{y2024, y2025}},
		{"lastUpdateTime BETWEEN_INCLUSIVE", metaOn("lastUpdateTime", spi.FilterBetweenInclusive, []any{"2024-01-01T00:00:00Z", "2025-01-01T00:00:00Z"}), spi.LeafExact,
			"updated_at >= ? AND updated_at <= ?", []any{y2024, y2025}},

		// An operand between two microseconds equals no stamp, and every
		// stamp is on one side of it.
		{"finer than the column, =", metaOn("creationDate", spi.FilterEq, "2024-01-01T00:00:00.0000005Z"), spi.LeafExact, "0", nil},
		{"finer than the column, >", metaOn("creationDate", spi.FilterGt, "2024-01-01T00:00:00.0000005Z"), spi.LeafExact, "created_at > ?", []any{y2024}},
		{"finer than the column, >=", metaOn("creationDate", spi.FilterGte, "2024-01-01T00:00:00.0000005Z"), spi.LeafExact, "created_at > ?", []any{y2024}},
		{"finer than the column, <", metaOn("creationDate", spi.FilterLt, "2024-01-01T00:00:00.0000005Z"), spi.LeafExact, "created_at <= ?", []any{y2024}},
		{"finer than the column, <=", metaOn("creationDate", spi.FilterLte, "2024-01-01T00:00:00.0000005Z"), spi.LeafExact, "created_at <= ?", []any{y2024}},
		{"finer than the column, before 1970", metaOn("creationDate", spi.FilterGte, "1969-12-31T23:59:59.9999995Z"), spi.LeafExact, "created_at > ?", []any{int64(-1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var view spi.LeafView
			class := spi.LeafClass(-1)
			if _, err := spi.PlanPushdown(tc.filter, func(l spi.LeafView) spi.LeafClass {
				view, class = l, classifyLeaf(l)
				return class
			}); err != nil {
				t.Fatalf("PlanPushdown: %v", err)
			}
			if class != tc.class {
				t.Errorf("class = %d, want %d", class, tc.class)
			}
			if tc.want == "" {
				return
			}
			got, args, err := leafSQL(view)
			if err != nil {
				t.Fatalf("leafSQL: %v", err)
			}
			want := strings.NewReplacer(
				"{T}", "json_type(data, '$."+tc.filter.Path+"')",
				"{J}", "json_extract(data, '$."+tc.filter.Path+"')",
				"{raw}", "data -> '$."+tc.filter.Path+"'",
			).Replace(tc.want)
			if got != want {
				t.Errorf("SQL:\n  got  %s\n  want %s", got, want)
			}
			if len(args)+len(tc.args) > 0 && !reflect.DeepEqual(args, tc.args) {
				t.Errorf("args = %#v, want %#v", args, tc.args)
			}
		})
	}
}

// hexKey is a date key written in hex: the seconds since 1970 with the sign
// bit turned, then the nanoseconds, big-endian.
func hexKey(t *testing.T, h string) []byte {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatalf("hex %q: %v", h, err)
	}
	return b
}

// TestDateLeafSQL: a date or time condition on a data field compares the date
// key of the stored value as the condition's type with the key of the
// operand, bound as a BLOB. The key is NULL for every other value, so the
// condition needs no other test of the kind, and the leaf is exact.
func TestDateLeafSQL(t *testing.T) {
	const (
		zoned = `cyoda_date_key(data -> '$.v', 'ZONED_DATE_TIME')`
		date  = `cyoda_date_key(data -> '$.v', 'LOCAL_DATE')`
		clock = `cyoda_date_key(data -> '$.v', 'LOCAL_TIME')`
	)
	for _, tc := range []struct {
		name string
		leaf spi.Filter
		sql  string
		keys []string
	}{
		{"EQUALS", compareOn("v", spi.FilterEq, "2024-01-01T01:00:00+01:00", spi.ZonedDateTime),
			zoned + ` = ?`, []string{"800000006592008000000000"}},
		{"GREATER_THAN", compareOn("v", spi.FilterGt, "2024-01-01T00:00Z", spi.ZonedDateTime),
			zoned + ` > ?`, []string{"800000006592008000000000"}},
		{"LESS_OR_EQUAL before 1970", compareOn("v", spi.FilterLte, "1969-12-31T23:59:59.9Z", spi.ZonedDateTime),
			zoned + ` <= ?`, []string{"7fffffffffffffff35a4e900"}},
		{"BETWEEN_INCLUSIVE", rangeOn("v", spi.FilterBetweenInclusive, "2024-01-01T00:00:00Z", "2024-01-15T00:00:00Z", spi.ZonedDateTime),
			zoned + ` >= ? AND ` + zoned + ` <= ?`, []string{"800000006592008000000000", "8000000065a4758000000000"}},
		{"BETWEEN", rangeOn("v", spi.FilterBetween, "10:00", "12:30:00.5", spi.LocalTime),
			clock + ` > ? AND ` + clock + ` < ?`, []string{"8000000000008ca000000000", "800000000000afc81dcd6500"}},
		{"a date on a date-or-text field", compareOn("v", spi.FilterGte, "2024-01-15", spi.LocalDate, spi.String),
			date + ` >= ?`, []string{"8000000065a4758000000000"}},
		{"nested path", compareOn("a.b", spi.FilterEq, "2024-01-15", spi.LocalDate),
			`cyoda_date_key(data -> '$.a.b', 'LOCAL_DATE') = ?`, []string{"8000000065a4758000000000"}},
		{"position", compareOn("tags[0]", spi.FilterLt, "2024-01-15", spi.LocalDate),
			`cyoda_date_key(data -> '$.tags[0]', 'LOCAL_DATE') < ?`, []string{"8000000065a4758000000000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var view spi.LeafView
			class := spi.LeafClass(-1)
			if _, err := spi.PlanPushdown(tc.leaf, func(l spi.LeafView) spi.LeafClass {
				view, class = l, classifyLeaf(l)
				return class
			}); err != nil {
				t.Fatalf("PlanPushdown: %v", err)
			}
			if class != spi.LeafExact {
				t.Errorf("classifyLeaf = %v, want LeafExact", class)
			}
			sql, args, err := leafSQL(view)
			if err != nil {
				t.Fatalf("leafSQL: %v", err)
			}
			if sql != tc.sql {
				t.Errorf("sql\n  got  %s\n  want %s", sql, tc.sql)
			}
			var keys []string
			for _, a := range args {
				b, ok := a.([]byte)
				if !ok {
					t.Fatalf("argument %#v is no BLOB", a)
				}
				keys = append(keys, hex.EncodeToString(b))
			}
			if !reflect.DeepEqual(keys, tc.keys) {
				t.Errorf("keys = %v, want %v", keys, tc.keys)
			}
		})
	}
}

// TestPlanFor_Groups: the pushed tree renders with every child in parentheses
// and the arguments in the order of their placeholders, and the plan has a
// residual exactly when the split leaves one. The split itself is tested in
// the SPI.
func TestPlanFor_Groups(t *testing.T) {
	group := func(op spi.FilterOp, children ...spi.Filter) spi.Filter {
		return spi.Filter{Op: op, Children: children}
	}
	state := metaOn("state", spi.FilterEq, "S")
	const uuidText = "550e8400-e29b-41d4-a716-446655440000"
	id := metaOn("id", spi.FilterEq, uuidText)
	creation := metaOn("creationDate", spi.FilterBetweenInclusive, []any{"1970-01-01T00:00:00Z", "1970-01-01T00:00:00.001Z"})
	number := compareOn("n", spi.FilterLt, json.Number("1e400"), spi.Integer)
	regex := compareOn("name", spi.FilterMatchesRegex, ".*", spi.String)

	cases := []struct {
		name     string
		filter   spi.Filter
		where    string
		args     []any
		residual bool
	}{
		{"match-all", spi.Filter{}, "", nil, false},
		{"empty AND", group(spi.FilterAnd), "", nil, false},
		{"empty OR", group(spi.FilterOr), "", nil, true},
		{"one leaf", state, "state = ?", []any{"S"}, false},
		{"AND", group(spi.FilterAnd, state, id), "(state = ?) AND (entity_id = ?)", []any{"S", uuidText}, false},
		{"OR", group(spi.FilterOr, id, state), "(entity_id = ?) AND deleted = 0 OR (state = ?) AND deleted = 0 OR state = NULL AND deleted = 0", []any{uuidText, "S"}, false},
		{"OR inside AND", group(spi.FilterAnd, group(spi.FilterOr, id, creation), state),
			"((entity_id = ?) AND deleted = 0 OR (created_at >= ? AND created_at <= ?) AND deleted = 0 OR state = NULL AND deleted = 0) AND (state = ?)", []any{uuidText, int64(0), int64(1000), "S"}, false},
		{"superset leaf", group(spi.FilterAnd, number, state), "(json_type(data, '$.n') IN ('integer','real')) AND (state = ?)", []any{"S"}, true},
		{"unpushable leaf beside a pushed one", group(spi.FilterAnd, regex, state), "state = ?", []any{"S"}, true},
		{"unpushable leaf", regex, "", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planFor(tc.filter)
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			if plan.where != tc.where {
				t.Errorf("where:\n  got  %s\n  want %s", plan.where, tc.where)
			}
			if len(plan.args)+len(tc.args) > 0 && !reflect.DeepEqual(plan.args, tc.args) {
				t.Errorf("args = %#v, want %#v", plan.args, tc.args)
			}
			if (plan.residual != nil) != tc.residual {
				t.Errorf("residual != nil is %v, want %v", plan.residual != nil, tc.residual)
			}
		})
	}
}

// A filter the kernel cannot evaluate has no plan, whatever the rest of it
// would push: a malformed path never reaches SQL text, and a metadata name
// outside the vocabulary (a storage column's name among them) reads nothing.
func TestPlanFor_RefusesWhatTheKernelRefuses(t *testing.T) {
	refused := map[string]spi.Filter{
		"one bound of BETWEEN":   {Op: spi.FilterBetween, Source: spi.SourceData, Path: "val", Values: []any{float64(10)}, Declared: []spi.DataType{spi.Double}},
		"beside a presence test": {Op: spi.FilterAnd, Children: []spi.Filter{compareOn("name", spi.FilterIsNull, nil), metaOn("bogus", spi.FilterIsNull, nil)}},
		"text on a number field": compareOn("n", spi.FilterEq, "42", spi.Integer),
		"number on a text field": compareOn("n", spi.FilterEq, json.Number("42"), spi.String),
		"no UUID as an id":       metaOn("id", spi.FilterEq, "x"),
	}
	for _, path := range []string{"", "a[", "a]", "a[-1]", "a[?(@.x)]", "a'b"} {
		refused["data path "+strconv.Quote(path)] = compareOn(path, spi.FilterIsNull, nil)
	}
	for _, name := range []string{"entity_id", "version", "created_at", "updated_at",
		"model_name", "model_version", "change_type", "transaction_id", "deleted"} {
		refused["metadata name "+name] = metaOn(name, spi.FilterIsNull, nil)
		if err := validateOrderSpecs([]spi.OrderSpec{{Source: spi.SourceMeta, Path: name}}); !errors.Is(err, ErrInvalidFilterPath) {
			t.Errorf("validateOrderSpecs(metadata name %q) = %v, want ErrInvalidFilterPath", name, err)
		}
	}
	for name, f := range refused {
		t.Run(name, func(t *testing.T) {
			if plan, err := planFor(f); !errors.Is(err, spi.ErrUnevaluableLeaf) {
				t.Errorf("planFor = %+v, %v; want ErrUnevaluableLeaf", plan, err)
			}
		})
	}
}

// Search asks SQL for one row over its limit when nothing is re-checked, and
// for every candidate when something is: a limit on candidates cuts off
// matches.
func TestCommittedSearchQuery_LimitOnlyWithoutResidual(t *testing.T) {
	s := &entityStore{tenantID: "t"}
	at := time.UnixMicro(1_000_000)
	for _, tc := range []struct {
		name   string
		filter spi.Filter
		bound  bool
	}{
		{"exact plan", compareOn("k", spi.FilterEq, "v", spi.String), true},
		{"match-all", spi.Filter{}, true},
		{"superset plan", compareOn("k", spi.FilterEq, json.Number("5"), spi.Integer), false},
		{"residual plan", compareOn("k", spi.FilterNe, "v", spi.String), false},
	} {
		for _, pit := range []*time.Time{nil, &at} {
			plan, err := planFor(tc.filter)
			if err != nil {
				t.Fatalf("%s: planFor: %v", tc.name, err)
			}
			_, args, err := s.committedSearchQuery(plan, spi.SearchOptions{ModelName: "M", ModelVersion: "1", Limit: 776, PointInTime: pit})
			if err != nil {
				t.Fatalf("%s: committedSearchQuery: %v", tc.name, err)
			}
			bound := false
			for _, a := range args {
				bound = bound || a == 777
			}
			if bound != tc.bound {
				t.Errorf("%s, at an instant: %v: limit 777 is in the SQL: %v, want %v (args %v)", tc.name, pit != nil, bound, tc.bound, args)
			}
		}
	}
}

// --- How SQLite reads a number ---------------------------------------------

func openPlannerDB(t *testing.T) *StoreFactory {
	t.Helper()
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "numbers.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// stepsBetween is how many binary64 steps lie between a and b.
func stepsBetween(a, b float64) uint64 {
	position := func(x float64) int64 {
		p := int64(math.Float64bits(math.Abs(x)))
		if x < 0 {
			return -p
		}
		return p // 0 and -0 are one value
	}
	d := position(a) - position(b)
	if d < 0 {
		d = -d
	}
	return uint64(d)
}

// spellings are ways to write the value of the JSON number lit: as it is, as a
// whole number with an exponent, in scientific notation, with a leading zero,
// and with zeros behind the last digit.
func spellings(t *testing.T, lit string) []string {
	t.Helper()
	d, err := spi.ParseDecimal(lit)
	if err != nil {
		t.Fatalf("ParseDecimal(%q): %v", lit, err)
	}
	sign, digits, exp := "", d.Unscaled().String(), -int64(d.Scale())
	if digits[0] == '-' {
		sign, digits = "-", digits[1:]
	}
	e := func(n int64) string { return "e" + strconv.FormatInt(n, 10) }
	if digits == "0" { // a JSON number has no second leading zero
		return []string{lit, "0.000", "0e5", "-0.0E-5"}
	}
	n := int64(len(digits))
	return []string{
		lit,
		sign + digits + e(exp),
		sign + digits + "0000" + e(exp-4),
		sign + digits + ".0" + strings.ToUpper(e(exp)),
		sign + digits[:1] + "." + digits[1:] + "0" + e(exp+n-1),
		sign + "0." + digits + e(exp+n),
		sign + "0.000" + digits + e(exp+n+3),
	}
}

// halfwayLiteral is a decimal of 15 to 40 significant digits at or beside the
// midpoint of two neighbouring binary64 values, where a conversion that drops
// digits rounds to the wrong one.
func halfwayLiteral(rng *rand.Rand) string {
	var x float64
	if rng.IntN(2) == 0 {
		x = math.Float64frombits(rng.Uint64N(math.Float64bits(math.MaxFloat64)))
	} else { // the magnitudes of ordinary data
		x = math.Ldexp(1+rng.Float64(), rng.IntN(160)-60)
	}
	mid := new(big.Float).SetPrec(2200).SetFloat64(x)
	mid.Add(mid, new(big.Float).SetFloat64(math.Nextafter(x, math.Inf(1))))
	mid.Mul(mid, big.NewFloat(0.5))
	digits, exp, _ := strings.Cut(mid.Text('e', 14+rng.IntN(26)), "e")
	last := digits[len(digits)-1]
	switch rng.IntN(3) {
	case 0:
		last = max(last, '1') - 1
	case 1:
		last = min(last, '8') + 1
	}
	digits = digits[:len(digits)-1] + string(last)
	power, _ := strconv.Atoi(exp)
	sign := []string{"", "-"}[rng.IntN(2)]
	if rng.IntN(2) == 0 { // a whole number with an exponent
		return sign + digits[:1] + digits[2:] + "e" + strconv.Itoa(power-len(digits)+2)
	}
	return sign + digits + "e" + strconv.Itoa(power)
}

// TestNumericMargin holds SQLite to what the margin around a numeric operand
// relies on: a stored literal of up to 1000 characters converts to a value at
// most numericMarginSteps away from Go's correctly rounded one. A driver whose
// conversion is worse loses rows and fails here.
func TestNumericMargin(t *testing.T) {
	f := openPlannerDB(t)
	stmt, err := f.db.Prepare(`SELECT CAST(json_extract(jsonb(?), '$') AS REAL)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()

	checked, off, furthest := 0, 0, uint64(0)
	check := func(lit string) {
		if len(lit) > longLiteralLength {
			return
		}
		var got float64
		if err := stmt.QueryRow(lit).Scan(&got); err != nil {
			t.Fatalf("SQLite does not read %q: %v", lit, err)
		}
		want, _ := strconv.ParseFloat(lit, 64)
		d := stepsBetween(got, want)
		checked++
		if d > 0 {
			off++
		}
		furthest = max(furthest, d)
		if d > numericMarginSteps {
			t.Errorf("SQLite reads %s as %v, %d steps from %v", lit, got, d, want)
		}
	}
	for _, lit := range spitest.PushdownStoredNumbers() {
		if len(lit) > longLiteralLength {
			continue
		}
		for _, s := range spellings(t, lit) {
			check(s)
		}
	}
	// As long as the margin has to cover: digits, zeros before them, and an
	// exponent that cancels either.
	digits := strings.Repeat("167296634425856245799", 47)
	zeros := strings.Repeat("0", 900)
	for _, lit := range []string{
		digits, "0." + digits, digits + "e-980", digits[:300], digits[:309], "0." + digits + "e300",
		"0." + zeros + digits[:40] + "e900", "0." + zeros + digits[:40] + "e1200", "0." + zeros + "1e99999", "0." + zeros + "1e100000",
		digits[:40] + zeros + "e-900", digits[:40] + zeros + "e-1230", "1" + zeros + "e-99999", "1" + zeros + "e-100000",
	} {
		check(lit)
	}
	// An exponent longer than any integer type holds.
	for n := 5; n < 900; n += 7 {
		for _, digit := range []string{"0", "2", "9"} {
			check("1e4" + strings.Repeat(digit, n))
			check("1e-4" + strings.Repeat(digit, n))
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 100_000 {
		check(halfwayLiteral(rng))
	}
	t.Logf("%d literals, %d converted to another value than Go's, at most %d steps away", checked, off, furthest)
}

// An operand beyond binary64 has an infinite bound. The driver binds it as a
// REAL that compares with the stored numbers, and never as NULL, which
// compares with nothing.
func TestNumericBounds_InfinityBindsAsANumber(t *testing.T) {
	f := openPlannerDB(t)
	above, err := spi.ParseDecimal("1e2000000000")
	if err != nil {
		t.Fatal(err)
	}
	below, err := spi.ParseDecimal("-1e400")
	if err != nil {
		t.Fatal(err)
	}
	_, hi := numericBounds(above)
	lo, _ := numericBounds(below)
	if !math.IsInf(hi, 1) || !math.IsInf(lo, -1) {
		t.Fatalf("bounds = %v and %v, want +Inf and -Inf", lo, hi)
	}
	for _, stored := range []string{"5", "-5", "9223372036854775807", "1e308", "-1e308", "1e400", "-1e400"} {
		var loType, hiType string
		var within bool
		if err := f.db.QueryRow(
			`SELECT typeof(?1), typeof(?2), CAST(json_extract(jsonb(?3), '$') AS REAL) BETWEEN ?1 AND ?2`, lo, hi, stored,
		).Scan(&loType, &hiType, &within); err != nil {
			t.Fatal(err)
		}
		if loType != "real" || hiType != "real" || !within {
			t.Errorf("%s between -Inf (%s) and +Inf (%s) is %v, want true between two reals", stored, loType, hiType, within)
		}
	}
}

// TestPlanFor_LiveRowTermInEveryOrTerm: a condition repeats the statement's
// live-row term in every OR term, so that SQLite, which matches a partial
// index to each OR term by that term alone, can serve the term from an
// operator index that carries the term as its predicate.
func TestPlanFor_LiveRowTermInEveryOrTerm(t *testing.T) {
	number := compareOn("n", spi.FilterEq, json.Number("5"), spi.Integer)
	text := compareOn("s", spi.FilterEq, "v", spi.String)
	for _, tc := range []struct {
		name   string
		filter spi.Filter
		want   string
	}{
		{"numeric condition", number,
			"json_type(data, '$.n') IN ('integer','real') AND (CAST(json_extract(data, '$.n') AS REAL) BETWEEN ? AND ? AND deleted = 0 OR length(data -> '$.n') > 1000 AND deleted = 0 OR state = NULL AND deleted = 0)"},
		{"OR of conditions", spi.Filter{Op: spi.FilterOr, Children: []spi.Filter{text, compareOn("t", spi.FilterEq, "w", spi.String)}},
			"(json_type(data, '$.s') = 'text' AND json_extract(data, '$.s') = ?) AND deleted = 0 OR (json_type(data, '$.t') = 'text' AND json_extract(data, '$.t') = ?) AND deleted = 0 OR state = NULL AND deleted = 0"},
		{"no OR", text,
			"json_type(data, '$.s') = 'text' AND json_extract(data, '$.s') = ?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planFor(tc.filter)
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			if plan.where != tc.want {
				t.Errorf("where:\n  got  %s\n  want %s", plan.where, tc.want)
			}
		})
	}
}

// TestPlanFor_BoundsWhatItPushes: SQL gets all of an OR of 800 conditions, the
// first 100 members of a longer AND, and nothing of an OR that is over either
// bound. What it does not get in full is decided by the re-check.
func TestPlanFor_BoundsWhatItPushes(t *testing.T) {
	// SQL alone decides a condition on the state.
	group := func(op spi.FilterOp, n int, member spi.Filter) spi.Filter {
		g := spi.Filter{Op: op}
		for range n {
			g.Children = append(g.Children, member)
		}
		return g
	}
	state := spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "state", Value: "s"}
	or := func(members ...spi.Filter) spi.Filter { return spi.Filter{Op: spi.FilterOr, Children: members} }
	and := func(members ...spi.Filter) spi.Filter { return spi.Filter{Op: spi.FilterAnd, Children: members} }
	for _, tc := range []struct {
		name   string
		filter spi.Filter
		pushed int // conditions in the SQL
		exact  bool
	}{
		{"OR of 800", group(spi.FilterOr, 800, state), 800, true},
		{"OR of 801", group(spi.FilterOr, 801, state), 0, false},
		{"AND of 100", group(spi.FilterAnd, 100, state), 100, true},
		{"AND of 101", group(spi.FilterAnd, 101, state), 100, false},
		{"condition beside an OR of 801", and(group(spi.FilterOr, 801, state), state), 1, false},
		{"condition beside an OR of 700", and(group(spi.FilterOr, 700, state), state), 701, true},
		{"OR of ANDs of 100", or(group(spi.FilterAnd, 100, state), group(spi.FilterAnd, 100, state)), 200, true},
		{"OR that holds an AND of 101", or(group(spi.FilterAnd, 101, state), state), 0, false},
		{"AND of 60 in an OR in an AND of 60", and(append(group(spi.FilterAnd, 59, state).Children,
			or(group(spi.FilterAnd, 60, state), state))...), 59, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planFor(tc.filter)
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			if got := len(plan.args); got != tc.pushed {
				t.Errorf("%d conditions pushed, want %d", got, tc.pushed)
			}
			if exact := plan.residual == nil; exact != tc.exact {
				t.Errorf("SQL alone decides = %t, want %t", exact, tc.exact)
			}
		})
	}
}
