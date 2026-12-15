package postgres

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	where string
	// metaWhere and docWhere are where split at its top-level AND: the
	// conjuncts that read no document, and the rest. They use where's
	// placeholders and args. A statement that decompresses each row's
	// document applies metaWhere before it and docWhere after it
	// (docOnceScanQuery), so a row a metadata conjunct rejects is never
	// decompressed.
	metaWhere, docWhere string
	args                []any
	residual            *spi.PreparedFilter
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
		if err := plan.setWhere(*push.Pushed); err != nil {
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
//   - A leaf with a text operand PostgreSQL's text cannot hold is left to the
//     kernel: bound as a parameter it fails the statement, and it is an
//     operand like any other, with an answer.
//   - A text leaf on a field that also declares a date or time type selects
//     stored dates too, which are no text to the kernel. An equality does not:
//     text equal to the operand has the operand's type.
//   - Every other leaf is exact. Numbers compare as numeric, which holds every
//     stored number and, through spi.LimitNumericCondition, every operand;
//     text compares in byte order.
func classifyLeaf(l spi.LeafView) spi.LeafClass {
	switch {
	case l.ParsesStoredText() || !textOperandsBindable(l):
		return spi.LeafResidual
	case l.TextAmongDates() && l.Op != spi.FilterEq:
		return spi.LeafSuperset
	}
	return spi.LeafExact
}

// textOperandsBindable reports whether PostgreSQL takes every text operand of
// l as a parameter: its text holds neither U+0000 nor bytes that are no UTF-8.
func textOperandsBindable(l spi.LeafView) bool {
	operands := []string{l.Operand}
	for _, c := range l.Others {
		if v, ok := c.Value.(string); ok {
			operands = append(operands, v)
		}
	}
	if r := l.StringRange; r != nil {
		operands = append(operands, r.Lo, r.Hi)
	}
	return !slices.ContainsFunc(operands, func(s string) bool {
		return !utf8.ValidString(s) || strings.ContainsRune(s, 0)
	})
}

// setWhere renders the pushed tree into where, metaWhere and docWhere. The
// top-level conjuncts are rendered in order with one placeholder counter, so
// the three strings share args' numbering.
func (p *sqlPlan) setWhere(pushed spi.PushNode) error {
	argCounter := 0
	if pushed.Leaf != nil || pushed.Op != spi.FilterAnd {
		sql, args, err := nodeSQL(pushed, &argCounter)
		if err != nil {
			return err
		}
		p.where, p.args = sql, args
		if readsDocument(sql) {
			p.docWhere = sql
		} else {
			p.metaWhere = sql
		}
		return nil
	}
	var all, meta, doc []string
	for _, c := range pushed.Children {
		sql, args, err := nodeSQL(c, &argCounter)
		if err != nil {
			return err
		}
		p.args = append(p.args, args...)
		part := "(" + sql + ")"
		all = append(all, part)
		if readsDocument(sql) {
			doc = append(doc, part)
		} else {
			meta = append(meta, part)
		}
	}
	p.where = strings.Join(all, " AND ")
	p.metaWhere = strings.Join(meta, " AND ")
	p.docWhere = strings.Join(doc, " AND ")
	return nil
}

// nodeSQL renders a pushed tree: a leaf's condition, or a group's children in
// parentheses, joined with its operator. counter is the number of the last
// placeholder written, shared by the whole statement.
func nodeSQL(n spi.PushNode, counter *int) (string, []any, error) {
	if n.Leaf != nil {
		return leafSQL(*n.Leaf, counter)
	}
	parts := make([]string, len(n.Children))
	var args []any
	for i, c := range n.Children {
		sql, childArgs, err := nodeSQL(c, counter)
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

// binder numbers the placeholders of one statement and collects the arguments
// of one leaf.
type binder struct {
	counter *int
	args    []any
}

// bind adds an argument and returns its placeholder, which the condition may
// use several times.
func (b *binder) bind(v any) string {
	*b.counter++
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(*b.counter)
}

// leafSQL renders a leaf classifyLeaf does not leave to the kernel, from the
// kernel's own reading of the operand and never from the operand as it was
// sent. The error is a leaf with no SQL — a metadata field with no column, a
// wildcard path, a condition that has to parse the stored text: it fails the
// plan rather than falling back to some other reading of the field.
//
// Every expression is total: no stored value makes one raise an error,
// whatever order PostgreSQL evaluates the conditions in.
func leafSQL(l spi.LeafView, counter *int) (string, []any, error) {
	b := &binder{counter: counter}
	render := dataLeafSQL
	if l.Source == spi.SourceMeta {
		render = metaLeafSQL
	}
	sql, err := render(l, b)
	if err != nil {
		return "", nil, err
	}
	return sql, b.args, nil
}

// errNoSQL is a leaf the planner has no SQL for, which fails the plan.
// classifyLeaf keeps a data leaf that parses the stored text with the kernel.
// The other such leaves are a metadata field declared as a type its column does
// not hold (creationDate as String, state as a number) and a path that
// addresses no single value; spi.ConditionToFilter builds neither, and
// spi.PlanPushdown pushes no wildcard path.
func errNoSQL(l spi.LeafView, what string) error {
	return fmt.Errorf("no SQL for %s on field %q", what, l.Path)
}

// dataLeafSQL renders a leaf over a field of the entity's data.
//
// A stored value is tested only against the conditions of its own JSON kind,
// so each condition carries a test of the kind and they are joined with OR; a
// leaf with no condition matches no row.
//
// Each reading of the field is written one way in every condition, which is
// the way an index on it is declared:
//
//	numbers   cyoda_jsonb_numeric(doc->'p')
//	text      (doc->>'p') COLLATE "C"
//
// Safety invariant: l.Path is interpolated into single-quoted JSON keys, so it
// has to satisfy the filter-path grammar, which admits no character that could
// end the literal. spi.PlanPushdown refuses any other path,
// validateFilterPaths does at the Search() boundary (path_validation.go), and
// so does the parse here.
func dataLeafSQL(l spi.LeafView, b *binder) (string, error) {
	hops, err := spi.ParseFilterPath(l.Path)
	if err != nil {
		return "", err
	}
	if pathAccessors(hops) == nil {
		return "", errNoSQL(l, "a path that addresses no single value")
	}
	value := jsonbExtractJSONB("doc", l.Path)
	text := jsonbExtractText("doc", l.Path)

	// A path that ends in a "[N]" subscript addresses an element of an array
	// and nothing of any other value, but PostgreSQL's -> with an integer
	// returns a scalar itself. Testing the value under the last subscript is
	// enough: a scalar that an earlier one returned is no array either, and
	// has no field.
	array := arrayUnderLastSubscript(hops)
	if l.Kind == spi.LeafUnary {
		switch {
		case l.Op == spi.FilterIsNull && array == "":
			return text + " IS NULL", nil
		case l.Op == spi.FilterIsNull:
			return "jsonb_typeof(" + array + ") <> 'array' OR " + text + " IS NULL", nil
		case array == "":
			return text + " IS NOT NULL", nil
		}
		return "jsonb_typeof(" + array + ") = 'array' AND (" + text + " IS NOT NULL)", nil
	}

	var parts []string
	number := "cyoda_jsonb_numeric(" + value + ")"
	stored := storedText{
		gate:     "jsonb_typeof(" + value + ") = 'string'",
		equals:   "(" + text + `) COLLATE "C"`,
		ordering: "(" + text + `) COLLATE "C"`,
	}
	for _, c := range l.Numeric {
		if sql, ok := numericConditionSQL(number, c, b); ok {
			parts = append(parts, sql)
		}
	}
	if r := l.NumericRange; r != nil {
		if sql, ok := numericRangeSQL(number, l.Op, *r, b); ok {
			parts = append(parts, sql)
		}
	}
	if len(l.Temporal) > 0 || len(l.TemporalRanges) > 0 {
		return "", errNoSQL(l, "a temporal condition")
	}
	for _, c := range l.Others {
		switch v := c.Value.(type) {
		case string:
			parts = append(parts, stored.compare(l.Op, v, b))
		case bool: // equality only
			parts = append(parts, fmt.Sprintf("%s = '%t'::jsonb", value, v))
		default:
			return "", errNoSQL(l, fmt.Sprintf("a %s condition", c.Type))
		}
	}
	if r := l.StringRange; r != nil {
		parts = append(parts, stored.between(l.Op, *r, b))
	}
	if l.Kind == spi.LeafStringOp {
		parts = append(parts, stored.contains(l.Op, l.Operand, b))
	}

	if len(parts) == 0 {
		return "FALSE", nil
	}
	sql := joinConditions(parts, " OR ")
	if array != "" {
		sql = "jsonb_typeof(" + array + ") = 'array' AND (" + sql + ")"
	}
	return sql, nil
}

// arrayUnderLastSubscript is the SQL of the value that the last subscript of a
// path is applied to, or "" when the path ends in a name.
func arrayUnderLastSubscript(hops []spi.PathHop) string {
	if len(hops[len(hops)-1].Subs) == 0 {
		return ""
	}
	steps := pathAccessors(hops)
	return "doc->" + strings.Join(steps[:len(steps)-1], "->")
}

// metaLeafSQL renders a leaf over a metadata column. An instant column has
// temporal conditions only and a text column text and UUID conditions only; a
// field declared otherwise has no SQL. The columns are NOT NULL and need no
// test of the kind, but a text column holds an absent value as the empty text.
func metaLeafSQL(l spi.LeafView, b *binder) (string, error) {
	col, err := metaColumnFor(l.Path)
	if err != nil {
		return "", err
	}
	if metaColumnIsTimestamp(col) {
		return instantLeafSQL(l, col, b)
	}
	stored := storedText{equals: col, ordering: col + ` COLLATE "C"`, emptyAbsent: true}
	if indexCollatedC[col] {
		stored.equals = stored.ordering
	}
	switch l.Kind {
	case spi.LeafUnary:
		if l.Op == spi.FilterIsNull {
			return stored.equals + " = ''", nil
		}
		return stored.present(), nil
	case spi.LeafStringOp:
		return stored.contains(l.Op, l.Operand, b), nil
	case spi.LeafBetween:
		if r := l.StringRange; r != nil {
			return stored.between(l.Op, *r, b), nil
		}
	case spi.LeafCompare:
		if len(l.Others) == 1 {
			switch v := l.Others[0].Value.(type) {
			case string:
				return stored.compare(l.Op, v, b), nil
			case uuid.UUID: // the column holds the canonical spelling
				return stored.compare(l.Op, v.String(), b), nil
			}
		}
	}
	return "", errNoSQL(l, fmt.Sprintf("a %s condition", l.OperandType))
}

// instantLeafSQL renders a leaf over an instant column.
func instantLeafSQL(l spi.LeafView, col string, b *binder) (string, error) {
	switch {
	case l.Kind == spi.LeafUnary && l.Op == spi.FilterIsNull:
		return col + " IS NULL", nil
	case l.Kind == spi.LeafUnary:
		return col + " IS NOT NULL", nil
	case len(l.Temporal) == 1:
		return instantConditionSQL(col, l.Temporal[0].Op, l.Temporal[0].At, b), nil
	case len(l.TemporalRanges) == 1:
		lower, upper := rangeOps(l.Op)
		r := l.TemporalRanges[0]
		return instantConditionSQL(col, lower, r.Lo, b) + " AND " + instantConditionSQL(col, upper, r.Hi, b), nil
	}
	return "", errNoSQL(l, fmt.Sprintf("a %s condition", l.OperandType))
}

// indexCollatedC names the text metadata columns whose index is COLLATE "C"
// (idx_entities_model_entity_id). The indexes on the other columns have the
// database's collation.
var indexCollatedC = map[string]bool{"entity_id": true}

// compareSQL is the SQL operator of a comparison.
var compareSQL = map[spi.FilterOp]string{
	spi.FilterEq: " = ", spi.FilterGt: " > ", spi.FilterGte: " >= ", spi.FilterLt: " < ", spi.FilterLte: " <= ",
}

// rangeOps are the comparisons with the lower and the upper bound of a range.
func rangeOps(op spi.FilterOp) (lower, upper spi.FilterOp) {
	if op == spi.FilterBetweenInclusive {
		return spi.FilterGte, spi.FilterLte
	}
	return spi.FilterGt, spi.FilterLt
}

// storedText is stored text as SQL.
//
// The kernel orders text by byte, which is what COLLATE "C" does; the
// database's own collation need not. Equality is byte equality under every
// collation a database can have as its default, so under EQUALS a metadata
// column has the collation of its index instead, without which the index does
// not serve the condition.
type storedText struct {
	gate     string // the test that the value is text; "" for a text column
	equals   string // the value under EQUALS
	ordering string // the value under every other operator
	// emptyAbsent is set for a metadata column, which holds an absent value as
	// the empty text.
	emptyAbsent bool
}

// present is the test that a metadata column holds a value.
func (s storedText) present() string { return s.equals + " <> ''" }

// gated restricts cond to stored text. In a metadata column that is every
// value but the empty one, which is excluded where cond would select it
// (selectsEmpty); elsewhere cond stands alone.
func (s storedText) gated(cond string, selectsEmpty bool) string {
	switch {
	case !s.emptyAbsent:
		return s.gate + " AND " + cond
	case selectsEmpty:
		return s.present() + " AND " + cond
	}
	return cond
}

func (s storedText) compare(op spi.FilterOp, operand string, b *binder) string {
	value := s.ordering
	if op == spi.FilterEq {
		if operand == "" && s.emptyAbsent {
			return "FALSE"
		}
		value = s.equals
	}
	selectsEmpty := op == spi.FilterLte || op == spi.FilterLt && operand != "" || op == spi.FilterGte && operand == ""
	return s.gated(value+compareSQL[op]+b.bind(operand), selectsEmpty)
}

func (s storedText) between(op spi.FilterOp, r spi.StringRange, b *binder) string {
	lower, upper := rangeOps(op)
	// The lower bound leaves the empty text out, unless it is the empty text
	// itself and inclusive.
	return s.gated(s.ordering+compareSQL[lower]+b.bind(r.Lo)+" AND "+s.ordering+compareSQL[upper]+b.bind(r.Hi),
		lower == spi.FilterGte && r.Lo == "")
}

// contains renders CONTAINS, STARTS_WITH and ENDS_WITH, which test stored text
// only. Every text contains, starts with and ends with the empty operand.
//
// STARTS_WITH also states the range of texts that ^@ implies. PostgreSQL
// derives that range from a constant, but not from the parameter of a cached
// generic plan, and an index serves the range only.
func (s storedText) contains(op spi.FilterOp, operand string, b *binder) string {
	switch {
	case operand == "" && s.emptyAbsent:
		return s.present()
	case operand == "":
		return s.gate
	}
	p := b.bind(operand)
	switch op {
	case spi.FilterContains:
		return s.gated("strpos("+s.ordering+", "+p+") > 0", false)
	case spi.FilterEndsWith:
		return s.gated("right("+s.ordering+", char_length("+p+")) = "+p, false)
	}
	cond := s.ordering + " ^@ " + p + " AND " + s.ordering + " >= " + p
	if next, ok := prefixSuccessor(operand); ok {
		cond += " AND " + s.ordering + " < " + b.bind(next)
	}
	return s.gated(cond, false)
}

// numericLimits are the digits PostgreSQL's numeric holds. A stored number is
// within them: jsonb keeps numbers as numeric and refuses any other.
var numericLimits = spi.NumericLimits{IntegerDigits: 131072, FractionDigits: 16383}

// numericBoundSQL renders "number op v", with the operand brought within
// numeric's limits: PostgreSQL raises an error on a numeric beyond them. The
// condition has to have an outcome other than spi.NumericNever.
func numericBoundSQL(number string, c spi.LimitedCondition, b *binder) string {
	if c.Outcome == spi.NumericAlways {
		return number + " IS NOT NULL"
	}
	return number + compareSQL[c.Op] + b.bind(c.Value.ExponentString()) + "::numeric"
}

// numericConditionSQL renders one numeric condition: the comparison, and the
// test that the declared type admits the stored number. number is NULL for
// anything but a number, which no comparison with it selects. ok is false when
// the condition matches no number.
func numericConditionSQL(number string, c spi.NumericSubCondition, b *binder) (sql string, ok bool) {
	limited := spi.LimitNumericCondition(c.Op, c.Value, numericLimits)
	if limited.Outcome == spi.NumericNever {
		return "", false
	}
	return numericBoundSQL(number, limited, b) + " AND " + admissionSQL(number, c.Type), true
}

// numericRangeSQL renders a range over numbers: both bounds, and the test that
// one of the declared types admits the stored number. ok is false when the
// range holds no number, which is decided before either bound is bound: a
// parameter the statement does not name fails it.
func numericRangeSQL(number string, op spi.FilterOp, r spi.NumericRange, b *binder) (sql string, ok bool) {
	lower, upper := rangeOps(op)
	lo := spi.LimitNumericCondition(lower, r.Lo, numericLimits)
	hi := spi.LimitNumericCondition(upper, r.Hi, numericLimits)
	if lo.Outcome == spi.NumericNever || hi.Outcome == spi.NumericNever {
		return "", false
	}
	admitted := make([]string, len(r.Types))
	for i, t := range r.Types {
		admitted[i] = admissionSQL(number, t)
	}
	return numericBoundSQL(number, lo, b) + " AND " + numericBoundSQL(number, hi, b) +
		" AND (" + strings.Join(admitted, " OR ") + ")", true
}

// instantConditionSQL renders a comparison of an instant column with at. The
// column holds whole microseconds. An instant between two of them equals
// neither, is after the lower one and before the upper one, so the comparison
// with the lower one is exact once it includes or excludes that one as at does.
// UnixMicro is the lower one, before 1970 too, and every operand the kernel
// reads is in the column's range.
func instantConditionSQL(col string, op spi.FilterOp, at time.Time, b *binder) string {
	lower := time.UnixMicro(at.UnixMicro()).UTC()
	if !at.Equal(lower) {
		switch op {
		case spi.FilterEq:
			return "FALSE"
		case spi.FilterGte:
			op = spi.FilterGt
		case spi.FilterLt:
			op = spi.FilterLte
		}
	}
	return col + compareSQL[op] + b.bind(lower)
}

// jsonbExtractText returns a SQL expression that extracts the filter path as
// text from a JSONB root expression, rendered hop by hop over
// spi.ParseFilterPath rather than a "." split: a name hop renders as
// ->'name', and a "[N]" subscript renders as an INTEGER accessor ->N — never
// ->>'N' — because a text key against a JSONB array yields null (see
// docs/cloud-parity/path-grammar.md section 9). Every accessor but the final
// one uses ->; the final one uses ->> so the result comes back as text.
//
// path is assumed already validated by validateJSONPath (or
// validateFilterPaths/validateGroupAndAggregatePaths/validateOrderSpecs) at
// the Search()/GroupedAggregate() boundary, so the parse below cannot
// practically fail; an unparseable path renders as root->>"" (an empty text
// key, == no path was given) rather than panicking, keeping this function
// total for a defensively-reached unvalidated caller.
func jsonbExtractText(root, path string) string {
	hops, err := spi.ParseFilterPath(path)
	if err != nil {
		return fmt.Sprintf("%s->>''", root)
	}
	steps := pathAccessors(hops)
	if len(steps) == 0 {
		return fmt.Sprintf("%s->>''", root)
	}
	var b strings.Builder
	b.WriteString(root)
	for i, step := range steps {
		op := "->"
		if i == len(steps)-1 {
			op = "->>"
		}
		b.WriteString(op)
		b.WriteString(step)
	}
	return b.String()
}

// jsonbExtractJSONB returns a SQL expression that extracts the filter path
// as JSONB (NOT text) from a JSONB root expression — every accessor uses ->,
// including the final one. It feeds what needs a jsonb input: jsonb_typeof,
// cyoda_jsonb_numeric and the comparison with a JSON boolean. Hop rendering
// mirrors jsonbExtractText: a "[N]" subscript is an INTEGER accessor, never a
// quoted text key.
func jsonbExtractJSONB(root, path string) string {
	hops, err := spi.ParseFilterPath(path)
	if err != nil {
		return root
	}
	var b strings.Builder
	b.WriteString(root)
	for _, step := range pathAccessors(hops) {
		b.WriteString("->")
		b.WriteString(step)
	}
	return b.String()
}

// pathAccessors flattens a parsed filter path's hops into the ordered
// sequence of "->" accessor operands jsonbExtractText/jsonbExtractJSONB
// chain together: a hop's name contributes a single-quoted text-key operand,
// and each of its "[N]" subscripts contributes an unquoted integer operand.
// The grammar guarantees a name holds no quote, so the single-quoting here
// is never escaped and never needs to be.
//
// A "[*]" subscript has no accessor. For a path with one the result is nil,
// which jsonbExtractText/jsonbExtractJSONB treat as they treat a path that
// does not parse: the expression reads no field. Leaving out the subscript
// alone would read the array itself, which is a value the path does not
// address. No caller passes such a path: spi.PlanPushdown pushes no wildcard
// leaf, and validateGroupAndAggregatePaths and validateOrderSpecs refuse one
// as a group key, an aggregate or a sort key.
func pathAccessors(hops []spi.PathHop) []string {
	var steps []string
	for _, hop := range hops {
		steps = append(steps, "'"+hop.Name+"'")
		for _, sub := range hop.Subs {
			if sub.Wildcard {
				return nil
			}
			steps = append(steps, strconv.Itoa(sub.Index))
		}
	}
	return steps
}

// admissionSQL renders, as a SQL boolean, whether the numeric value expr is
// admitted by the declared numeric type t. The rule and every bound come from
// spi.NumericAdmissionOf; no bound is written here. A type with no numeric
// admission is never admitted.
//
// expr is interpolated into the SQL text, once per test, and must be a SQL
// expression of type numeric that the caller built from a validated path
// (for example cyoda_jsonb_numeric over a path expression the planner has
// already checked). Nothing taken from a request may reach expr except through
// such a path expression. For a type with a test, a NULL expr yields NULL, which
// a WHERE clause treats as not admitted; UNBOUND_DECIMAL renders TRUE, so the
// caller excludes a NULL value itself.
func admissionSQL(expr string, t spi.DataType) string {
	a, ok := spi.NumericAdmissionOf(t)
	if !ok {
		return "FALSE"
	}
	var tests []string
	if a.Whole {
		tests = append(tests, "("+expr+") = trunc("+expr+")")
	}
	if a.Bounded {
		tests = append(tests, "("+expr+") BETWEEN '"+a.Min.ExponentString()+"'::numeric AND '"+a.Max.ExponentString()+"'::numeric")
	}
	if a.MaxDigits > 0 {
		tests = append(tests,
			"scale(trim_scale("+expr+")) <= "+strconv.Itoa(a.MaxScale),
			"cyoda_numeric_digits("+expr+") <= "+strconv.Itoa(a.MaxDigits))
	}
	if len(tests) == 0 {
		return "TRUE"
	}
	return "(" + strings.Join(tests, " AND ") + ")"
}

// prefixSuccessor returns the least text above every text that starts with p,
// in code-point order, which is the byte order of UTF-8. With it, "starts with
// p" is the range p <= s < successor. It is false when no text is above them
// all: p is empty or holds only U+10FFFF.
//
// The last code point is incremented, never the last byte: "п" ends in 0xBF,
// and the byte after it makes no UTF-8, which PostgreSQL refuses as a
// parameter. The surrogates D800-DFFF are no code points of any text, so the
// increment steps over them. A last U+10FFFF has no successor: it is dropped
// and the code point before it is incremented.
func prefixSuccessor(p string) (string, bool) {
	p = strings.TrimRight(p, string(utf8.MaxRune))
	last, size := utf8.DecodeLastRuneInString(p)
	if size == 0 {
		return "", false
	}
	next := last + 1
	if next == 0xD800 {
		next = 0xE000
	}
	return p[:len(p)-size] + string(next), true
}
