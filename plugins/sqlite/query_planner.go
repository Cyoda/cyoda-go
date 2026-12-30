package sqlite

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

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

// liveRowTerm is the term of a current-state statement that selects the live
// rows of entities.
const liveRowTerm = "deleted = 0"

// noRow is a term that matches no row, for an OR of two terms to have a third.
// SQLite plans an OR of exactly two terms by also combining each condition of
// one with each of the other. Its work then doubles with every such OR inside
// another and grows as fast with several side by side, until it finds no plan
// or runs out of memory; the driver answers that with a panic, which loses the
// connection. An index serves the term, as each term of an OR needs one for
// the OR to be read through indexes.
const noRow = "state = NULL AND " + liveRowTerm

// maxPushedLeaves and maxPushedConjuncts bound what a filter may push. A chain
// of conditions is as deep an expression as it is long, and SQLite refuses one
// more than 1,000 operators deep. The time to plan a statement grows with the
// square of the number of conditions, and most with those joined by AND, each
// of which SQLite tries on each index: on a file with a dozen operator indexes
// and statistics, an OR of 800 conditions takes up to 0.6 s and an AND of 800 up
// to 7 s. The re-check decides what is not pushed.
const (
	maxPushedLeaves    = 800
	maxPushedConjuncts = 100
)

// plannable reports whether n is within the two bounds.
func plannable(n spi.PushNode) bool {
	return leaves(n) <= maxPushedLeaves && conjuncts(n) <= maxPushedConjuncts
}

// conjuncts is the most members of AND groups on a path from n to a leaf, the
// members beside the path included.
func conjuncts(n spi.PushNode) int {
	most := 0
	for _, c := range n.Children {
		most = max(most, conjuncts(c))
	}
	if n.Leaf == nil && n.Op == spi.FilterAnd {
		most += len(n.Children)
	}
	return most
}

// leaves is the number of leaves of a pushed tree.
func leaves(n spi.PushNode) int {
	if n.Leaf != nil {
		return 1
	}
	sum := 0
	for _, c := range n.Children {
		sum += leaves(c)
	}
	return sum
}

// plannablePart is a part of n, which is not plannable, that is and selects
// every row n does: of an AND the conditions that fit, in their order, of
// anything else nothing.
func plannablePart(n spi.PushNode) *spi.PushNode {
	if n.Op != spi.FilterAnd {
		return nil
	}
	part := spi.PushNode{Op: n.Op}
	size, deepest := 0, 0 // of the members taken: their leaves, their most conjuncts
	for _, c := range n.Children {
		withC, deepestC := size+leaves(c), max(deepest, conjuncts(c))
		if withC > maxPushedLeaves || len(part.Children)+1+deepestC > maxPushedConjuncts {
			continue
		}
		part.Children = append(part.Children, c)
		size, deepest = withC, deepestC
	}
	if len(part.Children) == 0 {
		return nil
	}
	return &part
}

// planFor splits filter with the split both SQL backends share (spi.PlanPushdown)
// and renders its pushed part. Every read that takes a filter plans through
// it, and the condition applies to entities and to the versions a read at an
// instant selects alike (snapshotRows). The zero Filter matches everything and
// gives the zero plan. Of a filter with too many conditions (plannable) it
// pushes a part, and the residual decides every row that part selects.
//
// A filter the kernel cannot evaluate is refused with the kernel's error
// (spi.ErrUnevaluableLeaf), whatever the rest of it would push.
func planFor(filter spi.Filter) (sqlPlan, error) {
	push, err := spi.PlanPushdown(filter, classifyLeaf)
	if err != nil {
		return sqlPlan{}, err
	}
	if push.Pushed == nil {
		return sqlPlan{residual: push.Residual}, nil
	}
	pushed, residual := push.Pushed, push.Residual
	if !plannable(*pushed) {
		whole, err := spi.Prepare(filter)
		if err != nil {
			return sqlPlan{}, err
		}
		residual = &whole
		if pushed = plannablePart(*pushed); pushed == nil {
			return sqlPlan{residual: residual}, nil
		}
	}
	where, args, err := nodeSQL(*pushed)
	if err != nil {
		return sqlPlan{}, err
	}
	return sqlPlan{where: where, args: args, residual: residual}, nil
}

// classifyLeaf says how well SQL answers a leaf.
//
//   - A UUID leaf on a data field is left to the kernel: several spellings
//     denote one UUID, and a comparison over the text misses some of them.
//   - A leaf that tests numbers selects too many rows: the operand has a
//     margin (numericMarginSteps), and which numbers the declared type admits
//     is the re-check's to decide.
//   - A text leaf whose test of the stored text also selects stored dates
//     (spi.LeafView.StoredTextSelectsDates) selects too many rows.
//   - Every other leaf is exact. Text compares in byte order on both sides;
//     dates and times compare by the date key, which is a key exactly for the
//     strings the kernel types as the condition's type, and is the value's
//     instant to the nanosecond.
func classifyLeaf(l spi.LeafView) spi.LeafClass {
	switch {
	case l.ParsesStoredText():
		return spi.LeafResidual
	case len(l.Numeric) > 0 || l.NumericRange != nil:
		return spi.LeafSuperset
	case l.StoredTextSelectsDates():
		return spi.LeafSuperset
	}
	return spi.LeafExact
}

// nodeSQL renders a pushed tree: a group's children in parentheses,
// joined with its operator, and the arguments in the order of their
// placeholders.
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
		return joinOr(parts), args, nil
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

// joinOr joins conditions with OR, each in parentheses when there are several,
// and each followed by the live-row term. SQLite matches a partial index to
// each term of an OR by that term alone, so an operator index whose predicate
// is the live-row term serves an OR term only when the OR term holds it. A
// version selected at an instant has deleted = 0 too (snapshotRows).
func joinOr(parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	or := "(" + strings.Join(parts, ") AND "+liveRowTerm+" OR (") + ") AND " + liveRowTerm
	if len(parts) == 2 {
		or += " OR " + noRow
	}
	return or
}

// leafSQL renders a leaf classifyLeaf does not leave to the kernel, from the
// kernel's own reading of the operand and never from the operand as it was
// sent. A stored value is tested only against the conditions of its own JSON
// kind, so each condition carries a test of the kind (a date key is its own)
// and they are joined with OR; a leaf with no condition matches no row.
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
			add(field.absent, nil)
		} else {
			add(field.present, nil)
		}

	case spi.LeafStringOp:
		add(field.contains(l.Op, l.Operand))

	case spi.LeafCompare:
		for _, c := range l.Numeric {
			add(field.number(c))
		}
		for _, c := range l.Temporal {
			add(field.date(c.Type, c.Op, c.At))
		}
		for _, c := range l.Others {
			switch v := c.Value.(type) {
			case string:
				add(field.compare(l.Op, v))
			case uuid.UUID: // an id column, which holds the canonical spelling
				add(field.compare(l.Op, v.String()))
			case bool: // equality only
				add(field.boolean(v), nil)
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
			from, start := field.date(r.Type, lower, r.Lo)
			to, end := field.date(r.Type, upper, r.Hi)
			add(from+" AND "+to, append(start, end...))
		}
		if r := l.StringRange; r != nil {
			add(field.text(field.value+compareSQL[lower]+" AND "+field.value+compareSQL[upper]), []any{r.Lo, r.Hi})
		}
	}
	if len(parts) == 0 {
		return "0", nil, nil
	}
	return joinOr(parts), args, nil
}

// compareSQL is the comparison with a placeholder, per operator.
var compareSQL = map[spi.FilterOp]string{
	spi.FilterEq: " = ?", spi.FilterGt: " > ?", spi.FilterGte: " >= ?", spi.FilterLt: " < ?", spi.FilterLte: " <= ?",
}

// storedField is the SQL of the value a leaf addresses.
type storedField struct {
	value string // the value
	kind  string // its JSON type, NULL when absent; "" for a metadata column, whose type is fixed
	raw   string // a data field's JSON text, a number as it was written; "" for a metadata column
	// absent and present are the presence tests.
	absent, present string
	// gate is the test of the stored value that a text condition needs beside
	// it: that it is text, or in a metadata column, where the condition selects
	// the empty text, that it is not the empty text of an absent value. "" for
	// none.
	gate string
}

func storedFieldOf(l spi.LeafView) (storedField, error) {
	if l.Source == spi.SourceMeta {
		col, err := metaColumnFor(l.Path)
		if err != nil {
			return storedField{}, err
		}
		// spi.Prepare gives a built-in field its one type, the column's.
		if mf, _ := spi.ResolveMetaField(l.Path); mf.Type == spi.ZonedDateTime {
			return storedField{value: col, absent: col + " IS NULL", present: col + " IS NOT NULL"}, nil
		}
		field := storedField{value: col, absent: col + " = ''", present: col + " <> ''"}
		if l.SelectsEmptyText() {
			field.gate = field.present
		}
		return field, nil
	}
	value := fmt.Sprintf("json_extract(data, '$.%s')", l.Path)
	kind := fmt.Sprintf("json_type(data, '$.%s')", l.Path)
	return storedField{
		value: value, kind: kind, raw: fmt.Sprintf("data -> '$.%s'", l.Path),
		absent: value + " IS NULL", present: value + " IS NOT NULL", gate: kind + " = 'text'",
	}, nil
}

// text adds the gate to cond, a condition on a text.
func (f storedField) text(cond string) string {
	if f.gate == "" {
		return cond
	}
	return f.gate + " AND " + cond
}

// compare renders a comparison with a text.
func (f storedField) compare(op spi.FilterOp, operand string) (string, []any) {
	return f.text(f.value + compareSQL[op]), []any{operand}
}

// contains renders CONTAINS, STARTS_WITH and ENDS_WITH, which test stored text
// only. Every text contains, starts with and ends with the empty operand.
func (f storedField) contains(op spi.FilterOp, operand string) (string, []any) {
	switch {
	case operand == "":
		return f.gate, nil
	case op == spi.FilterContains:
		return f.text("instr(" + f.value + ", ?) > 0"), []any{operand}
	case op == spi.FilterStartsWith:
		return f.text("substr(" + f.value + ", 1, length(?)) = ?"), []any{operand, operand}
	}
	return f.text("substr(" + f.value + ", -length(?)) = ?"), []any{operand, operand}
}

// boolean renders equality with v. SQLite reads a JSON boolean as 1 or 0,
// which is the term an index on the value serves; the test of the kind keeps
// the number of the same value out.
func (f storedField) boolean(v bool) string {
	n := 0
	if v {
		n = 1
	}
	return fmt.Sprintf("%s = %d AND %s = '%t'", f.value, n, f.kind, v)
}

// date renders a comparison with at, a value of the date or time type t. A
// data field compares its date key as t (dateKeySQL) with at's: the key is
// NULL for every stored value that is no value of t, so the comparison needs
// no test of the kind. A metadata field is an instant column (instant).
func (f storedField) date(t spi.DataType, op spi.FilterOp, at time.Time) (string, []any) {
	if f.raw == "" {
		return f.instant(op, at)
	}
	return dateKeySQL(f.raw, t) + compareSQL[op], []any{dateKeyBlob(at)}
}

// instant renders a comparison of an instant column, which holds whole
// microseconds, with at. Every operand the kernel reads is in the column's
// range.
func (f storedField) instant(op spi.FilterOp, at time.Time) (string, []any) {
	op, lower, ok := spi.StoredInstantCondition(op, at, time.Microsecond)
	if !ok {
		return "0", nil
	}
	return f.value + compareSQL[op], []any{timeToMicro(lower)}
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
// rounded once, which is what numericMarginSteps is derived for. The two
// terms are an OR, so each repeats the live-row term, and noRow is a third
// (joinOr).
func (f storedField) numberWithin(bounds string) string {
	return fmt.Sprintf("%s IN ('integer','real') AND (CAST(%s AS REAL)%s AND %s OR length(%s) > %d AND %s OR %s)",
		f.kind, f.value, bounds, liveRowTerm, f.raw, longLiteralLength, liveRowTerm, noRow)
}

// numericMarginSteps is how many binary64 steps a numeric bound lies outside
// the operand.
//
// The operand is converted by Go, correctly rounded, and the stored number by
// SQLite, whose conversion is not shown to be. sqlite3AtoF (SQLite 3.55.0,
// translated in github.com/ncruces/go-sqlite3-wasm/v6@v6.8.35500/sqlite3.go:47903)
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
// conversion is relied on. sqlite3AtoF reads a written exponent exactly
// up to 2^32 only (earlier versions up to 100,000), so a literal with as many
// zeros that such an exponent cancels reads as another number. A literal of
// this length cannot cancel one: its value is beyond binary64.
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
