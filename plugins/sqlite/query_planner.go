package sqlite

import (
	"fmt"
	"math"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
)

// sqlPlan is a spi.Filter split into SQL and a Go re-check.
//
// where selects every row the filter matches, and may select more; it is ""
// when there is nothing to narrow by. residual is the whole filter, to be
// matched on every row where selects. It is nil exactly when where alone
// decides the filter, and only then may a caller skip the re-check, push a row
// limit, or aggregate in SQL. A nil residual is not a zero spi.PreparedFilter,
// which matches everything: giving one to a plan that needs none would leave
// every answer right and lose the limit and the native GROUP BY.
type sqlPlan struct {
	where    string
	args     []any
	residual *spi.PreparedFilter
}

// planFor splits filter with the split both SQL backends share (spi.PlanPushdown)
// and renders its pushed part. Every read that takes a filter plans through
// it. The zero Filter matches everything and gives the zero plan.
//
// A filter the kernel cannot evaluate is refused with the kernel's error
// (spi.ErrUnevaluableLeaf), whatever the rest of it would push.
func planFor(filter spi.Filter) (sqlPlan, error) {
	push, err := spi.PlanPushdown(filter, classifyLeaf)
	if err != nil {
		return sqlPlan{}, err
	}
	plan := sqlPlan{residual: push.Residual}
	if push.Pushed != nil {
		if plan.where, plan.args, err = nodeSQL(*push.Pushed); err != nil {
			return sqlPlan{}, err
		}
	}
	return plan, nil
}

// classifyLeaf says how well SQL answers a leaf.
//
//   - A leaf that has to parse the stored text (a date, a UUID) is left to the
//     kernel: several spellings denote one value, and a comparison over the
//     text misses some of them.
//   - A leaf that tests numbers selects too many rows: the operand has a
//     margin (numericMarginSteps), and which numbers the declared type admits
//     is the re-check's to decide.
//   - Every other leaf is exact. Text compares in byte order on both sides.
func classifyLeaf(l spi.LeafView) spi.LeafClass {
	switch {
	case l.ParsesStoredText():
		return spi.LeafResidual
	case len(l.Numeric) > 0 || l.NumericRange != nil:
		return spi.LeafSuperset
	}
	return spi.LeafExact
}

// nodeSQL renders a pushed tree: a group's children in parentheses, joined
// with its operator, and the arguments in the order of their placeholders.
func nodeSQL(n spi.PushNode) (string, []any, error) {
	if n.Leaf != nil {
		return leafSQL(*n.Leaf)
	}
	parts := make([]string, len(n.Children))
	var args []any
	for i, c := range n.Children {
		sql, childArgs, err := nodeSQL(c)
		if err != nil {
			return "", nil, err
		}
		parts[i] = sql
		args = append(args, childArgs...)
	}
	if n.Op == spi.FilterOr {
		return joinConditions(parts, " OR "), args, nil
	}
	return joinConditions(parts, " AND "), args, nil
}

// joinConditions joins conditions with sep, each in parentheses when there are
// several.
func joinConditions(parts []string, sep string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, ")"+sep+"(") + ")"
}

// leafSQL renders a leaf classifyLeaf does not leave to the kernel, from the
// kernel's own reading of the operand and never from the operand as it was
// sent. A stored value is tested only against the conditions of its own JSON
// kind, so each condition carries a test of the kind and they are joined with
// OR; a leaf with no condition matches no row.
//
// A metadata leaf is declared as spi.ConditionToFilter declares it: String on
// a text column, ZonedDateTime on an instant column.
//
// The error is a metadata field with no column: it fails the plan rather than
// falling back to some other reading of the field.
//
// Safety invariant: l.Path is interpolated into a JSON-path literal, so it has
// to satisfy the filter-path grammar, which admits no character that could end
// the literal. spi.PlanPushdown refuses any other path, and
// validateFilterPaths does at the Search() boundary (path_validation.go).
func leafSQL(l spi.LeafView) (string, []any, error) {
	field, err := storedFieldOf(l)
	if err != nil {
		return "", nil, err
	}
	var parts []string
	var args []any
	add := func(sql string, a []any) {
		parts = append(parts, sql)
		args = append(args, a...)
	}
	switch l.Kind {
	case spi.LeafUnary:
		if l.Op == spi.FilterIsNull {
			add(field.value+" IS NULL", nil)
		} else {
			add(field.value+" IS NOT NULL", nil)
		}

	case spi.LeafStringOp:
		add(field.contains(l.Op, l.Operand))

	case spi.LeafCompare:
		for _, c := range l.Numeric {
			add(field.number(c))
		}
		for _, c := range l.Temporal {
			add(field.instant(c.Op, c.Millis))
		}
		for _, c := range l.Others {
			switch v := c.Value.(type) {
			case string:
				add(field.text(field.value+compareSQL[l.Op]), []any{v})
			case rune:
				add(field.text(field.value+compareSQL[l.Op]+" AND length("+field.value+") = 1"), []any{string(v)})
			case bool:
				if l.Op == spi.FilterEq { // booleans have no order
					add(fmt.Sprintf("%s = '%t'", field.kind, v), nil)
				}
			}
		}

	case spi.LeafBetween:
		lower, upper := spi.FilterGt, spi.FilterLt
		if l.Op == spi.FilterBetweenInclusive {
			lower, upper = spi.FilterGte, spi.FilterLte
		}
		if r := l.NumericRange; r != nil {
			lo, _ := numericBounds(r.Lo)
			_, hi := numericBounds(r.Hi)
			add(field.numberWithin(" BETWEEN ? AND ?"), []any{lo, hi})
		}
		for _, r := range l.TemporalRanges {
			from, start := field.instant(lower, r.LoMillis)
			to, end := field.instant(upper, r.HiMillis)
			add(from+" AND "+to, append(start, end...))
		}
		if r := l.StringRange; r != nil {
			add(field.text(field.value+compareSQL[lower]+" AND "+field.value+compareSQL[upper]), []any{r.Lo, r.Hi})
		}
	}
	if len(parts) == 0 {
		return "0", nil, nil
	}
	return joinConditions(parts, " OR "), args, nil
}

// compareSQL is the comparison with a placeholder, per operator.
var compareSQL = map[spi.FilterOp]string{
	spi.FilterEq: " = ?", spi.FilterGt: " > ?", spi.FilterGte: " >= ?", spi.FilterLt: " < ?", spi.FilterLte: " <= ?",
}

// storedField is the SQL of the value a leaf addresses.
type storedField struct {
	value string // the value
	kind  string // its JSON type, NULL when absent; "" for a metadata column, whose type is fixed
	raw   string // a data field's JSON text, a number as it was written
}

func storedFieldOf(l spi.LeafView) (storedField, error) {
	if l.Source == spi.SourceMeta {
		col, err := metaColumnFor(l.Path)
		return storedField{value: col}, err
	}
	return storedField{
		value: fmt.Sprintf("json_extract(data, '$.%s')", l.Path),
		kind:  fmt.Sprintf("json_type(data, '$.%s')", l.Path),
		raw:   fmt.Sprintf("data -> '$.%s'", l.Path),
	}, nil
}

// text restricts cond to stored text. The columns of the text metadata fields
// hold nothing else and are never NULL, so there cond stands alone.
func (f storedField) text(cond string) string {
	if f.kind == "" {
		return cond
	}
	return f.kind + " = 'text' AND " + cond
}

// contains renders CONTAINS, STARTS_WITH and ENDS_WITH, which test stored text
// only. Every text contains, starts with and ends with the empty operand.
func (f storedField) contains(op spi.FilterOp, operand string) (string, []any) {
	switch {
	case operand == "" && f.kind == "":
		return "1", nil
	case operand == "":
		return f.kind + " = 'text'", nil
	case op == spi.FilterContains:
		return f.text("instr(" + f.value + ", ?) > 0"), []any{operand}
	case op == spi.FilterStartsWith:
		return f.text("substr(" + f.value + ", 1, length(?)) = ?"), []any{operand, operand}
	}
	return f.text("substr(" + f.value + ", -length(?)) = ?"), []any{operand, operand}
}

// instant renders a comparison of an instant column with a millisecond. The
// column holds microseconds and the kernel compares whole milliseconds, so the
// millisecond m is the half-open range [1000*m, 1000*(m+1)) of the column,
// which is compared as it is stored.
func (f storedField) instant(op spi.FilterOp, m int64) (string, []any) {
	start, next := 1000*m, 1000*(m+1)
	switch op {
	case spi.FilterLt:
		return f.value + " < ?", []any{start}
	case spi.FilterLte:
		return f.value + " < ?", []any{next}
	case spi.FilterGt:
		return f.value + " >= ?", []any{next}
	case spi.FilterGte:
		return f.value + " >= ?", []any{start}
	}
	return f.value + " >= ? AND " + f.value + " < ?", []any{start, next}
}

// number renders one numeric condition as a range that no number the kernel
// matches falls out of.
func (f storedField) number(c spi.NumericSubCondition) (string, []any) {
	if c.NotNull {
		return f.kind + " IN ('integer','real')", nil
	}
	lo, hi := numericBounds(c.Value)
	switch c.Op {
	case spi.FilterGt, spi.FilterGte:
		return f.numberWithin(" >= ?"), []any{lo}
	case spi.FilterLt, spi.FilterLte:
		return f.numberWithin(" <= ?"), []any{hi}
	}
	return f.numberWithin(" BETWEEN ? AND ?"), []any{lo, hi}
}

// numberWithin restricts the field to numbers that satisfy bounds as binary64,
// or that are too long for SQLite's conversion to be relied on
// (longLiteralLength). The stored number is cast because SQLite compares an
// INTEGER with a REAL exactly: as REAL on both sides, every stored number is
// rounded once, which is what numericMarginSteps is derived for.
func (f storedField) numberWithin(bounds string) string {
	return fmt.Sprintf("%s IN ('integer','real') AND (CAST(%s AS REAL)%s OR length(%s) > %d)",
		f.kind, f.value, bounds, f.raw, longLiteralLength)
}

// numericMarginSteps is how many binary64 steps a numeric bound lies outside
// the operand.
//
// The operand is converted by Go, correctly rounded, and the stored number by
// SQLite, whose conversion is not shown to be. sqlite3AtoF (SQLite 3.54.1,
// translated in github.com/ncruces/go-sqlite3-wasm/v6@v6.5.35401/sqlite3.go:44032)
// keeps the first 19 or 20 significant digits and drops the rest toward zero,
// a relative error below 5.5e-19. That is far below half a step, so dropping
// them moves the result at most one step from the correctly rounded one. The
// conversion of the kept digits has no exact fallback for a value next to the
// halfway point between two binary64 values (tallyReadDigits), so it may land
// one step further. Two steps is the bound itself, with no reserve. Rounding
// is monotonic: a stored number at or above the operand converts to at least
// the operand's binary64 value minus two steps, and the same holds below, so
// a bound two steps out, compared inclusively, keeps it. TestNumericMargin
// checks the distance on the embedded SQLite.
const numericMarginSteps = 2

// longLiteralLength is the length in characters up to which a stored number's
// conversion is relied on. sqlite3AtoF reads a written exponent of 100,000 or
// more as 10,000, so a literal with 100,000 zeros behind the point and an
// exponent that cancels them reads as 0. A shorter literal cannot cancel such
// an exponent: its value is beyond binary64 either way.
const longLiteralLength = 1000

// numericBounds are the binary64 values numericMarginSteps below and above v.
// For a v beyond binary64 range they are infinite, or the outermost finite
// values next to it, and never NaN, which would bind as NULL.
func numericBounds(v spi.Decimal) (lo, hi float64) {
	lo = spi.JSONNumberFloat64(v.ExponentString())
	hi = lo
	for range numericMarginSteps {
		lo, hi = math.Nextafter(lo, math.Inf(-1)), math.Nextafter(hi, math.Inf(1))
	}
	return lo, hi
}
