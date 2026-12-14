package postgres

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
)

// sqlPlan holds the result of translating a spi.Filter into SQL.
// where + args represent the pushable portion as a SQL WHERE fragment.
// postFilter is the residual filter that must be evaluated in Go.
//
// This mirrors the sqlite plugin's sqlPlan in shape so that cross-backend
// parity tests in e2e/parity/ can assert identical pushable/residual splits.
//
// SQL-pushdown soundness contract: the pushed SQL WHERE is a best-effort
// NARROWING — the kernel (spi.Prepare/PreparedFilter.Match, re-run over the
// candidates the SQL returns) is authoritative. The invariant is that the
// pushed SQL returns a SUPERSET of the kernel's matches (it never misses
// one). A leaf is EXACT when its SQL matches the kernel bit-for-bit (only
// IsNull/NotNull — see leafExact); every other pushed leaf is at best a
// SOUND SUPERSET (float8/text SQL can over-select relative to the precise
// bignum/temporal kernel, so the kernel must re-check). The SQL
// LIMIT/OFFSET/GROUP-BY fast path (gated on postFilter == nil) is allowed
// ONLY when the whole plan is exact.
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
	postFilter          *spi.Filter
	// preparedPostFilter is postFilter compiled for per-row evaluation. It is
	// non-nil EXACTLY when postFilter is non-nil.
	//
	// postFilter itself stays a *spi.Filter and stays the field the planner's
	// own predicates read, because its NIL-NESS is what gates LIMIT pushdown
	// (runSearch), native GROUP BY (GroupedAggregate) and the
	// collection-loop shape (runSearch). A zero spi.PreparedFilter means
	// match-all, not absent, so replacing the field outright — or pairing a
	// value with a bool — would put that invariant back in play at every
	// consumer. Row loops read this field; planner decisions read postFilter.
	preparedPostFilter *spi.PreparedFilter
}

// leafExact reports whether a pushed leaf's SQL matches the kernel bit-for-bit.
// Only presence checks (IsNull/NotNull) are exact: SQL IS NULL / IS NOT NULL is
// identical to the kernel's absent/null semantics. Every other pushable op is at
// best a SOUND SUPERSET (see leafToSQL), so its candidates must be re-checked by
// the kernel. Mirrors sqlite's leafExact exactly.
func leafExact(op spi.FilterOp) bool {
	return op == spi.FilterIsNull || op == spi.FilterNotNull
}

// allPushedExact walks a pushed filter subtree (as produced by dissect) and
// reports whether every leaf in it is leafExact. AND/OR branches recurse.
// Used by planQuery to decide whether the SQL is provably exact (fast path) or
// must trigger a full kernel re-check.
func allPushedExact(f spi.Filter) bool {
	switch f.Op {
	case spi.FilterAnd, spi.FilterOr:
		// An empty group is never EXACT: exactness is a claim about leaves and
		// an empty group has none — its identity semantics (empty AND = true,
		// empty OR = false) are the kernel's to apply. Unreachable by
		// construction (dissect never pushes an empty group); fails safe.
		if len(f.Children) == 0 {
			return false
		}
		for _, c := range f.Children {
			if !allPushedExact(c) {
				return false
			}
		}
		return true
	default:
		return leafExact(f.Op)
	}
}

// planFor is the entry point every search path plans through. It adds the
// match-all guard planQuery cannot make on its own: a zero-value spi.Filter
// means "match all", but planQuery treats the empty Op as a non-pushable leaf
// and would install the zero filter as its own residual. That residual matches
// everything, so results stay correct while LIMIT pushdown and native GROUP BY
// are silently lost. Mirrors the guard in the sqlite plugin.
//
// The error return is spi.Prepare's: a leaf the kernel genuinely cannot
// evaluate (a comparison or range operand fitting no declared type, a
// pattern that will not compile, ...) makes the whole filter unplannable, wrapping
// spi.ErrUnevaluableLeaf. Callers propagate it rather than degrading to a
// plan that matches nothing.
func planFor(filter spi.Filter) (sqlPlan, error) {
	if filter.Op == "" {
		return sqlPlan{}, nil
	}
	return planQuery(filter)
}

// planQuery translates a spi.Filter tree into a SQL WHERE clause and an
// optional residual filter for post-processing in Go.
//
// Dissection strategy (must match sqlite's planQuery exactly so parity tests
// see the same pushable/residual split given the same input):
//   - Greedy AND: extract pushable children into SQL, collect non-pushable as residual
//   - Conservative OR: only push down if ALL children are pushable, otherwise entire OR is residual
//   - Leaf nodes: pushable ops produce SQL fragments; non-pushable become residual
//
// Soundness gate: unless the plan is fully EXACT — no residual AND every pushed
// leaf satisfies leafExact — the FULL original filter is installed as postFilter
// so the kernel re-checks every candidate the narrowing SQL returns. This also
// disables the SQL LIMIT/OFFSET/GROUP-BY fast path (gated on postFilter == nil).
//
// Callers go through planFor, not here: planQuery has no match-all guard.
//
// The error return propagates spi.Prepare's — see planFor's doc comment.
// Evaluability is checked UNCONDITIONALLY, on the whole input filter, before
// dissection ever runs — never as a by-product of preparing the residual.
// Only IsNull/NotNull are leafExact, so a filter built entirely from those
// (e.g. a single bogus-path IsNull leaf, or an AND/OR of two IsNull/NotNull
// leaves where one addresses a path spi.Prepare cannot resolve) plans fully
// pushable and EXACT: postFilter stays nil and no residual is ever prepared.
// Gating the spi.Prepare call on "postFilter != nil" would let that shape
// skip the check entirely and push SQL that means something else — IS NULL
// on a JSON key that never exists is true for EVERY row, so an unevaluable
// filter would silently select everything (fail-open), while the memory
// backend correctly rejects the same filter — a three-backend divergence
// this project treats as a defect. Preparing the full filter up front closes
// that gap for every plan shape, and its result is reused below instead of
// preparing the same full filter a second time when it also becomes the
// residual.
func planQuery(filter spi.Filter) (sqlPlan, error) {
	preparedFull, err := spi.Prepare(filter)
	if err != nil {
		return sqlPlan{}, err
	}

	pushed, residual := dissect(filter)
	plan := sqlPlan{postFilter: residual}
	if pushed != nil {
		if err := plan.setWhere(*pushed); err != nil {
			return sqlPlan{}, err
		}
	}
	// If the plan is not provably exact (there is a residual, or any pushed leaf
	// is only a SOUND SUPERSET), the narrowing SQL may over-select, so the kernel
	// must re-check every candidate against the FULL original filter.
	if residual != nil || (pushed != nil && !allPushedExact(*pushed)) {
		full := filter
		plan.postFilter = &full
		plan.preparedPostFilter = &preparedFull
	}
	return plan, nil
}

// setWhere renders the pushed filter into where, metaWhere and docWhere. The
// top-level conjuncts are rendered in order with one placeholder counter, as
// toSQL renders the whole filter, so the three strings share args' numbering
// and where is toSQL's rendering of pushed.
func (p *sqlPlan) setWhere(pushed spi.Filter) error {
	argCounter := 0
	if pushed.Op != spi.FilterAnd {
		sql, args, err := toSQL(pushed, &argCounter)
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
		sql, args, err := toSQL(c, &argCounter)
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

// dissect splits a filter tree into a pushable portion and a residual portion.
func dissect(f spi.Filter) (pushed *spi.Filter, residual *spi.Filter) {
	switch f.Op {
	case spi.FilterAnd:
		return dissectAnd(f)
	case spi.FilterOr:
		return dissectOr(f)
	default:
		if isLeafPushable(f) {
			return &f, nil
		}
		return nil, &f
	}
}

// dissectAnd implements greedy AND dissection: push pushable children to SQL,
// collect non-pushable children as residual.
func dissectAnd(f spi.Filter) (*spi.Filter, *spi.Filter) {
	var pushedChildren, residualChildren []spi.Filter
	for _, child := range f.Children {
		p, r := dissect(child)
		if p != nil {
			pushedChildren = append(pushedChildren, *p)
		}
		if r != nil {
			residualChildren = append(residualChildren, *r)
		}
	}

	var pushed, residual *spi.Filter

	switch len(pushedChildren) {
	case 0:
		// nothing to push
	case 1:
		pushed = &pushedChildren[0]
	default:
		pushed = &spi.Filter{Op: spi.FilterAnd, Children: pushedChildren}
	}

	switch len(residualChildren) {
	case 0:
		// no residual
	case 1:
		residual = &residualChildren[0]
	default:
		residual = &spi.Filter{Op: spi.FilterAnd, Children: residualChildren}
	}

	return pushed, residual
}

// dissectOr implements conservative OR dissection: only push if ALL children
// are fully pushable, otherwise the entire OR is residual.
func dissectOr(f spi.Filter) (*spi.Filter, *spi.Filter) {
	// An explicit empty OR is the OR identity (false, matches nothing) — a
	// shape toSQL cannot express: joining zero fragments yields no predicate
	// at all (i.e. TRUE, matches everything). Route it to the residual so the
	// kernel applies the identity. Note the asymmetry with the empty AND,
	// whose identity (true) IS what dissectAnd's (nil, nil) means.
	if len(f.Children) == 0 {
		return nil, &f
	}
	for _, child := range f.Children {
		if !isFullyPushable(child) {
			return nil, &f
		}
	}
	return &f, nil
}

// isFullyPushable returns true if the entire filter subtree can be pushed to SQL.
func isFullyPushable(f spi.Filter) bool {
	switch f.Op {
	case spi.FilterAnd, spi.FilterOr:
		// Empty groups are identity shapes (empty AND = true, empty OR =
		// false) that toSQL cannot express — joinChildren over zero children
		// emits "" standalone and a malformed "()" nested. Never pushable;
		// the enclosing OR goes residual and the kernel applies the identity.
		if len(f.Children) == 0 {
			return false
		}
		for _, c := range f.Children {
			if !isFullyPushable(c) {
				return false
			}
		}
		return true
	default:
		return isLeafPushable(f)
	}
}

// isLeafPushable is the LEAF-LEVEL pushability decision, layered on top of the
// op-level isPushable. The op-level set MUST stay identical across postgres and
// sqlite (see isPushable); the leaf-level layer MAY diverge per backend, since
// the mirror contract requires identical RESULTS (the kernel is authoritative
// on both), not identical pushed WHERE clauses.
//
// DATA temporal comparison leaves route to the residual: meta temporal fields
// store a single full instant that the epoch-ms push (temporalLeafToSQL /
// cyoda_epoch_millis) compares soundly, but data temporal fields store bare
// ISO-subtype strings whose comparison needs the kernel's temporal-subtype
// resolution — an imprecise-floor op mutation (e.g. `>= 2024-09-09` on a Year
// field becomes `> 2024`) that a flat epoch-ms compare cannot reproduce as a
// sound superset (and cyoda_epoch_millis returns NULL for a bare subtype,
// under-selecting to zero rows). Presence checks (IsNull/NotNull) are
// coercion-independent and stay pushable. Mirrors sqlite's isLeafPushable.
func isLeafPushable(f spi.Filter) bool {
	if !isPushable(f.Op) {
		return false
	}
	if pathHasWildcard(f.Path) {
		return false
	}
	if f.Coercion == spi.CoerceTemporal && f.Source == spi.SourceData && isComparisonOp(f.Op) {
		return false
	}
	return true
}

// pathHasWildcard reports whether path contains a "[*]" array subscript
// anywhere along its hops. There is no SQL form for a wildcard leaf until a
// quantifier node exists — pushing it as a scalar comparison would silently
// drop every matching row, and a narrowing WHERE cannot be recovered by the
// residual re-check. Detected structurally via spi.ParseFilterPath and
// PathSub.Wildcard, never by matching the literal "[*]" substring: the parse
// is the one place that knows what is a subscript versus what merely looks
// like one. Mirrors sqlite's pathHasWildcard.
//
// f.Path reaching isLeafPushable has already passed validateFilterPaths at
// the Search()/GroupedAggregate() boundary, so a parse error here is not
// expected in practice. But the default direction still matters: treating
// an unparseable path as "definitely not a wildcard" would let
// isLeafPushable push it down as a scalar comparison, which for an ACTUAL
// wildcard drops every matching row with no way for the residual re-check
// to recover them (the exact hazard this function's own doc above
// describes). true — "might be a wildcard, don't push" — is the fail-closed
// default, matching .claude/rules/correctness-over-availability.md.
func pathHasWildcard(path string) bool {
	hops, err := spi.ParseFilterPath(path)
	if err != nil {
		return true
	}
	for _, hop := range hops {
		for _, sub := range hop.Subs {
			if sub.Wildcard {
				return true
			}
		}
	}
	return false
}

// isComparisonOp reports whether op is a scalar comparison (Eq/Ne/Gt/Lt/Gte/
// Lte/Between). String ops (Contains/StartsWith/EndsWith) and presence checks
// (IsNull/NotNull) are not comparisons in this sense. Mirrors sqlite's
// isComparisonOp.
func isComparisonOp(op spi.FilterOp) bool {
	switch op {
	case spi.FilterEq, spi.FilterNe, spi.FilterGt, spi.FilterLt,
		spi.FilterGte, spi.FilterLte, spi.FilterBetween, spi.FilterBetweenInclusive:
		return true
	}
	return false
}

// isPushable returns true if a leaf operation can be translated to SQL as a
// sound superset of the kernel (see the sqlPlan soundness contract).
//
// Ne is deliberately NOT pushable: SQL "!=" UNDER-selects under float8/text
// collision (a value != operand precisely but float8/text-equal is a kernel
// match the SQL "!=" wrongly excludes), and "!=" rarely narrows anyway — so Ne
// is residual-only (kernel-evaluated). BetweenInclusive IS pushable: SQL BETWEEN
// is inclusive [lo,hi], a sound superset of the inclusive kernel between (and,
// by float8 monotonicity, of any value the kernel matches).
//
// Like is deliberately NOT pushable (as of this commit), but the ORIGINAL reason
// no longer holds and is recorded here so it is not repeated: the kernel used to
// translate LIKE into a regex, whose grammar SQL LIKE could not be aligned to.
// The kernel now matches LIKE as a glob whose grammar IS SQL's — see
// cyoda-go-spi like_pattern.go and the FilterLike godoc, which names
// `LIKE ... ESCAPE '\'` as the reference. What still blocks a pushdown is
// collation, not grammar: postgres's LIKE is case-sensitive but differs from
// the kernel on non-ASCII folding, and SQLite's is ASCII-case-INsensitive by
// default (an over-select, so sound only while the residual re-check is kept).
// Enabling it needs its own soundness argument per backend; until one exists
// Like stays residual-only so the kernel evaluates it correctly. leafToSQL's
// LIKE branch is kept below (unreachable via isPushable, like Ne) for mirror
// totality with sqlite.
//
// IMPORTANT: this set MUST match sqlite's isPushable exactly. Adding or
// removing an op here without doing the same in sqlite breaks the parity
// invariant relied on by the cross-backend tests in e2e/parity/.
func isPushable(op spi.FilterOp) bool {
	switch op {
	case spi.FilterEq, spi.FilterGt, spi.FilterLt,
		spi.FilterGte, spi.FilterLte, spi.FilterContains,
		spi.FilterStartsWith, spi.FilterEndsWith,
		spi.FilterIsNull, spi.FilterNotNull,
		spi.FilterBetween, spi.FilterBetweenInclusive:
		return true
	}
	return false
}

// toSQL recursively converts a (fully pushable) filter tree to a SQL WHERE
// fragment and bound arguments. The tree must contain no empty groups —
// joining zero fragments renders "" standalone and a malformed "()" nested;
// dissect guarantees none reach here (empty groups are identity shapes the
// kernel owns). argCounter is a monotonically increasing
// placeholder index used to generate $1, $2, ... — it MUST be shared across
// the whole tree so each leaf gets a unique placeholder number.
//
// The error is a meta field with no column (metaColumnFor): it fails the plan
// rather than falling back to some other reading of the field.
func toSQL(f spi.Filter, argCounter *int) (string, []any, error) {
	switch f.Op {
	case spi.FilterAnd:
		return joinChildren(f.Children, " AND ", argCounter)
	case spi.FilterOr:
		return joinChildren(f.Children, " OR ", argCounter)
	default:
		return leafToSQL(f, argCounter)
	}
}

// joinChildren produces a parenthesized, joined SQL fragment for each child.
func joinChildren(children []spi.Filter, sep string, argCounter *int) (string, []any, error) {
	parts := make([]string, 0, len(children))
	var allArgs []any
	for _, c := range children {
		sql, args, err := toSQL(c, argCounter)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, "("+sql+")")
		allArgs = append(allArgs, args...)
	}
	return strings.Join(parts, sep), allArgs, nil
}

// temporalEpochMillisExpr wraps a resolved field expression for a
// CoerceTemporal comparison (temporalLeafToSQL, orderByFieldExpr's
// OrderTemporal case). A TIMESTAMPTZ meta column (creation_date,
// last_modified — metaColumnIsTimestamp) needs no text parse: a plain epoch
// extraction, floored to the same millisecond resolution
// cyoda_epoch_millis(text) uses for the JSONB-text form (migration 000005),
// so a boundary comparison agrees bit-for-bit regardless of which branch
// produced it — required for cross-backend parity with the epoch-ms-floored
// comparison memory/sqlite perform. A temporal data field is RFC3339 text
// inside the document and needs cyoda_epoch_millis's text-regex parse.
func temporalEpochMillisExpr(source spi.FieldSource, resolved string) string {
	if source == spi.SourceMeta && metaColumnIsTimestamp(resolved) {
		return "floor(extract(epoch from " + resolved + ") * 1000)::bigint"
	}
	return "cyoda_epoch_millis(" + resolved + ")"
}

// fieldExpr returns the SQL expression for a filter field's value.
//
// A SourceMeta path names a metadata field, which is a column
// (metaFieldColumn, shared with orderByFieldExpr in searcher.go). A meta name
// with no column is an error: it has no other reading, and the document holds
// the entity's data, not its metadata.
//
// A SourceData path is extracted from the document as text, doc->>'<path>'
// (or doc->'a'->>'b' for a nested dotted path).
//
// Safety invariant: f.Path is interpolated into single-quoted JSON-key
// literals and therefore MUST have been validated by validateFilterPaths at
// the Search() boundary (see path_validation.go). The validator rejects any
// character that could terminate a quoted literal.
func fieldExpr(f spi.Filter) (string, error) {
	if f.Source == spi.SourceMeta {
		return metaColumnFor(f.Path)
	}
	return jsonbExtractText("doc", f.Path), nil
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
// including the final one. Used to feed jsonb_typeof for D4 non-scalar
// coercion in grouped-stats group-key expressions; jsonb_typeof needs a
// jsonb input, not text. Hop rendering mirrors jsonbExtractText: a "[N]"
// subscript is an INTEGER accessor, never a quoted text key.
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
// A "[*]" subscript has no accessor form — postgres's -> operator has no
// wildcard spelling — so it is not expected to reach here: isLeafPushable
// (query_planner.go) refuses a wildcard filter leaf before it can be pushed,
// and validateGroupAndAggregatePaths/validateOrderSpecs refuse one on the
// group-by/aggregate/sort surfaces, so every legitimate caller path is
// guarded before this function ever sees a wildcard hop.
//
// A defensively-reached wildcard returns nil (steps so far discarded, not
// just the subscript) rather than continuing with the name it belongs to:
// jsonbExtractText/jsonbExtractJSONB treat nil the same safe way they treat
// an unparseable path (root->>"" / root unchanged) — a non-match, not a
// value. Dropping only the subscript used to leave the hop's name in the
// chain, so jsonbExtractText("doc", "tags[*]") rendered doc->>'tags' — the
// whole array's text form, a real but WRONG value, exactly the
// wrong-but-available answer class path-grammar.md §9/§10 close everywhere
// else. A rejection (degrading to "no path") is the safe response here; a
// silent drop that renders the container is not.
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

// isNumericValue reports whether v is a Go numeric type (int*/uint*/float*)
// or a json.Number — the SPI's predicate parser decodes numeric search
// operands as json.Number (a string-kind type, via json.Decoder.UseNumber)
// to preserve precision losslessly, so it must route through the numeric
// branch exactly like a native Go numeric would, not the lexical branch a
// string-kind type would otherwise fall to.
// Numeric values use cyoda_try_float8 + ::float8 for safe overflow-free
// comparisons; non-numeric values use lexicographic text comparison.
func isNumericValue(v any) bool {
	switch v.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64,
		json.Number:
		return true
	}
	return false
}

// numericArg converts an operand already routed through the numeric branch
// (isNumericValue(v) == true) into a value pgx can encode against a
// ::float8 cast. A json.Number is a string-kind type with no bool/float8
// encode plan of its own — pgx needs an actual Go numeric — so it is
// parsed to float64 here (cyoda_try_float8's own arithmetic is float8, so
// no precision is lost by this conversion beyond what float8 already
// bounds). Native Go numeric types pass through unchanged.
func numericArg(v any) any {
	if n, ok := v.(json.Number); ok {
		f, err := n.Float64()
		if err != nil {
			// Unreachable in practice: the SPI parser only ever produces a
			// json.Number from a syntactically valid JSON number literal,
			// so Float64() cannot fail. Fail closed rather than bind a
			// malformed value: this leaf never matches.
			return nil
		}
		return f
	}
	return v
}

// textArg normalizes an operand for binding against a text-typed doc->>'path'
// extraction. A Go bool cannot be encoded into text (OID 25) by pgx — it has no
// bool->text encode plan — so a boolean operand is rendered as its text form
// ("true"/"false"), which is exactly how doc->>'path' renders a stored JSON
// boolean. This mirrors the lexicographic text comparison used for strings and
// the memory/sqlite backends. Non-bool values pass through unchanged.
func textArg(v any) any {
	if b, ok := v.(bool); ok {
		return strconv.FormatBool(b)
	}
	return v
}

// orderExpr returns the SQL expression used as the LHS of an ordering
// comparison (Gt/Lt/Gte/Lte/Between). For numeric values it wraps the field
// in cyoda_try_float8(...) so overflow/non-numeric content returns NULL
// rather than raising. For string values it uses the plain text expression.
// The bool result indicates whether numeric mode was used (callers append
// ::float8 to the placeholder accordingly).
func orderExpr(field string, numeric bool) string {
	if numeric {
		// Only the JSONB-extracted forms need the wrapper; for a text meta
		// column we still wrap for consistency — the function is total over
		// text input.
		return fmt.Sprintf("cyoda_try_float8(%s)", field)
	}
	return field
}

// nextPlaceholder bumps the counter and returns the corresponding $N token.
func nextPlaceholder(counter *int) string {
	*counter++
	return fmt.Sprintf("$%d", *counter)
}

// leafToSQL translates a single leaf filter node to SQL with NULL/3VL handling.
//
// NULL/3VL rules (mirrored from sqlite):
//   - is_null/not_null: presence checks, handled first — see below.
//   - eq/gt/lt/gte/lte/between: wrap with IS NOT NULL guard so missing fields
//     don't silently evaluate to NULL (which WHERE would filter out, diverging
//     from Go semantics where missing != value is true)
//   - ne: wrap with IS NULL OR so missing fields match (Go treats missing != value as true)
//   - String ops (contains, starts_with, ends_with): use strpos/substr/right, not LIKE
//   - like: uses LIKE with ESCAPE '\' and value preprocessing
//
// Numeric eq/ne and ordering ops route the field expression through
// cyoda_try_float8 and cast the placeholder to float8 so overflow/non-numeric
// content returns NULL rather than raising 22003, and so a numeric operand is
// compared numerically against the text-typed doc->>'path' extraction (a raw
// numeric bind against a text column fails to encode) — the regex+EXCEPTION
// helper is defined in migration 000002. String values keep text comparison;
// boolean operands are rendered to their text form ("true"/"false") via textArg
// so they encode against the text-typed extraction (see textArg).
func leafToSQL(f spi.Filter, counter *int) (string, []any, error) {
	field, err := fieldExpr(f)
	if err != nil {
		return "", nil, err
	}
	sql, args := leafSQL(f, field, counter)
	return sql, args, nil
}

// leafSQL is leafToSQL's body, over the leaf's resolved field expression.
func leafSQL(f spi.Filter, field string, counter *int) (string, []any) {
	// Presence checks (IS_NULL/NOT_NULL) are coercion-independent: a raw
	// null-check on the field expression is correct regardless of f.Coercion, so
	// they are handled here BEFORE the CoerceTemporal routing below —
	// mirroring spi.evalLeafFilter's ordering. Routing these into
	// temporalLeafToSQL would fall into its default branch, whose
	// sqlOpForTemporal has no case for IsNull/NotNull and falls back to
	// "=" — previously silently corrupting the predicate into
	// "cyoda_epoch_millis(col) = $1" bound to ms=0 (1970-01-01), matching
	// every non-null row instead of performing a null check.
	switch f.Op {
	case spi.FilterIsNull:
		return fmt.Sprintf("%s IS NULL", field), nil
	case spi.FilterNotNull:
		return fmt.Sprintf("%s IS NOT NULL", field), nil
	}
	if f.Coercion == spi.CoerceTemporal {
		return temporalLeafToSQL(f, field, counter)
	}
	switch f.Op {
	case spi.FilterEq:
		// Numeric operand: cyoda_try_float8 coerces the field to float8, so a field stored
		// as a numeric-looking string (e.g. "30") coerces and matches — intentional, matching
		// sqlite's type-coercing comparison and the S4 numeric-equality intent; string operands
		// use plain text comparison.
		//
		// No COLLATE "C" needed here (unlike orderingOp/BETWEEN below): "="/"!="
		// don't order, they test identity, and every collation this plugin can
		// produce — including one created with LOCALE_PROVIDER 'icu' — is
		// DETERMINISTIC (Postgres's default; nondeterministic collations, which
		// can equate byte-distinct strings, require opting in with `deterministic
		// = false` at CREATE COLLATION/DATABASE time, which nothing here does). A
		// deterministic collation still tie-breaks on codepoint identity, so its
		// notion of "equal" is exactly byte equality — the same one the kernel's
		// Go `==` uses. Only the ordering operators (Gt/Lt/Gte/Lte, BETWEEN) are
		// collation-sensitive, because ICU orders letters differently from byte
		// value even where it still calls two byte-distinct strings unequal.
		if isNumericValue(f.Value) {
			col := orderExpr(field, true)
			p := nextPlaceholder(counter)
			return fmt.Sprintf("(%s IS NOT NULL AND %s = %s::float8)", col, col, p), []any{numericArg(f.Value)}
		}
		col := field
		p := nextPlaceholder(counter)
		return fmt.Sprintf("(%s IS NOT NULL AND %s = %s)", col, col, p), []any{textArg(f.Value)}
	case spi.FilterNe:
		// See FilterEq above: no COLLATE "C" needed — "!=" is equality's
		// negation, not an ordering comparison.
		if isNumericValue(f.Value) {
			col := orderExpr(field, true)
			p := nextPlaceholder(counter)
			return fmt.Sprintf("(%s IS NULL OR %s != %s::float8)", col, col, p), []any{numericArg(f.Value)}
		}
		col := field
		p := nextPlaceholder(counter)
		return fmt.Sprintf("(%s IS NULL OR %s != %s)", col, col, p), []any{textArg(f.Value)}
	case spi.FilterGt:
		// SOUND SUPERSET: strict ">" would UNDER-select — a stored value a
		// sub-ULP beyond the operand collides to the same float8, so ">" wrongly
		// excludes a kernel match. Relax to ">=" (float8 rounding is monotonic,
		// so x > operand ⟹ float8(x) >= float8(operand)); the kernel re-check
		// removes the boundary false-positives.
		return orderingOp(f, field, ">=", counter)
	case spi.FilterLt:
		// SOUND SUPERSET: strict "<" relaxed to "<=" for the same reason.
		return orderingOp(f, field, "<=", counter)
	case spi.FilterGte:
		return orderingOp(f, field, ">=", counter)
	case spi.FilterLte:
		return orderingOp(f, field, "<=", counter)
	case spi.FilterContains:
		col := field
		p := nextPlaceholder(counter)
		return fmt.Sprintf("strpos(%s, %s) > 0", col, p), []any{fmt.Sprint(f.Value)}
	case spi.FilterStartsWith:
		col := field
		p1 := nextPlaceholder(counter)
		p2 := nextPlaceholder(counter)
		sv := fmt.Sprint(f.Value)
		return fmt.Sprintf("substr(%s, 1, length(%s)) = %s", col, p1, p2), []any{sv, sv}
	case spi.FilterEndsWith:
		// postgres substr(col, -N) does NOT mean "last N characters" the way
		// sqlite's does — postgres substr's start position is 1-indexed and a
		// non-positive start just shifts the (clamped) window forward from
		// position 1, returning the whole remaining string. right(col, N) is
		// postgres's actual "last N characters" primitive, so use that
		// instead (sqlite keeps its substr(col, -N) form — see this file's
		// sibling in plugins/sqlite, which is correct there).
		col := field
		p1 := nextPlaceholder(counter)
		p2 := nextPlaceholder(counter)
		sv := fmt.Sprint(f.Value)
		return fmt.Sprintf("right(%s, char_length(%s)) = %s", col, p1, p2), []any{sv, sv}
	case spi.FilterLike:
		col := field
		p := nextPlaceholder(counter)
		return fmt.Sprintf("%s LIKE %s ESCAPE '\\'", col, p), []any{escapeLike(fmt.Sprint(f.Value))}
	case spi.FilterBetween, spi.FilterBetweenInclusive:
		// SOUND SUPERSET: SQL BETWEEN is inclusive [lo,hi]. For the inclusive
		// kernel between that is exact-on-value; for the exclusive kernel between
		// (FilterBetween) the inclusive SQL is a strict superset (kernel re-check
		// enforces the open bounds). float8 rounding is monotonic, so a value the
		// kernel matches always falls within the float8 [lo,hi] the SQL tests.
		//
		// BETWEEN is an ordering comparison (col >= lo AND col <= hi under the
		// hood), so the text branch needs COLLATE "C" for the same reason
		// orderingOp does: byte order, matching the kernel's strings.Compare and
		// orderByFieldExpr's ORDER BY collation (searcher.go).
		//
		// f.Values holds exactly two scalar bounds: this function only runs on
		// the pushed half planQuery's dissect produces, and planQuery calls
		// spi.Prepare on the WHOLE filter first, which refuses a range leaf
		// whose Values is not such a pair (spi.ValidateOperand).
		numeric := isNumericValue(f.Values[0]) && isNumericValue(f.Values[1])
		col := orderExpr(field, numeric)
		p1 := nextPlaceholder(counter)
		p2 := nextPlaceholder(counter)
		if numeric {
			return fmt.Sprintf("(%s IS NOT NULL AND %s BETWEEN %s::float8 AND %s::float8)",
				col, col, p1, p2), []any{numericArg(f.Values[0]), numericArg(f.Values[1])}
		}
		return fmt.Sprintf("(%s IS NOT NULL AND (%s) COLLATE \"C\" BETWEEN %s AND %s)",
			col, col, p1, p2), []any{textArg(f.Values[0]), textArg(f.Values[1])}
	}
	// Unreachable: leafToSQL only ever receives a genuine leaf (dissect never
	// pushes a branch op into it). FilterNot is the first branch op whose
	// accidental arrival here would have been silently absorbed as this
	// match-all default instead of failing loudly — AND/OR never risked it,
	// since a group either stayed fully residual or was flattened per-child
	// before reaching this function.
	return "1=1", nil
}

// temporalLeafToSQL translates a CoerceTemporal leaf (spi.Filter.Coercion ==
// spi.CoerceTemporal) into SQL. Presence checks (IsNull/NotNull) never reach
// this function — leafToSQL handles them first, coercion-independent. The
// field expression is wrapped in cyoda_epoch_millis(...) (migration 000005)
// so chronological comparisons
// compare as bigint epoch-ms rather than lexicographic text — matching the
// canonical temporal-scalar rule shared by spi.ParseTemporalMillis /
// spi.CompareTemporal and the sqlite/memory Go evaluators.
//
// Operands are parsed to int64 epoch-ms Go-side via spi.ParseTemporalMillis
// and bound as ordinary $N args (never string-formatted into the SQL text) —
// cyoda_epoch_millis is NULL-safe/total, so a malformed operand simply binds
// as 0 with ok=false discarded; upstream validation guarantees operands here
// are valid offset-bearing RFC3339 instants, so this is defensive only.
//
// NULL/3VL rules mirror the non-temporal leaf shapes: BETWEEN/Eq/Gt/Lt/Gte/Lte
// require the column IS NOT NULL (a NULL/unparseable stored value never
// matches a positive comparison); NE uses IS NULL OR != so a NULL/unparseable
// stored value vacuously satisfies "not equal" (matching CompareTemporal's
// vacuous-true-for-NE rule). For creationDate/lastUpdateTime specifically
// (TIMESTAMPTZ meta columns), the underlying column is NOT NULL, so the IS
// NOT NULL guard is always true and NE's IS NULL OR arm is unreachable —
// harmless, and kept rather than special-cased, so this function stays one
// shape for every temporal field regardless of storage.
func temporalLeafToSQL(f spi.Filter, field string, counter *int) (string, []any) {
	col := temporalEpochMillisExpr(f.Source, field)
	switch f.Op {
	case spi.FilterBetween, spi.FilterBetweenInclusive:
		// f.Values holds exactly two scalar bounds, as in leafToSQL's arm.
		lo, _ := spi.ParseTemporalMillis(fmt.Sprint(f.Values[0]))
		hi, _ := spi.ParseTemporalMillis(fmt.Sprint(f.Values[1]))
		p1 := nextPlaceholder(counter)
		p2 := nextPlaceholder(counter)
		return fmt.Sprintf("(%s IS NOT NULL AND %s BETWEEN %s AND %s)", col, col, p1, p2), []any{lo, hi}
	case spi.FilterNe:
		ms, _ := spi.ParseTemporalMillis(fmt.Sprint(f.Value))
		p := nextPlaceholder(counter)
		return fmt.Sprintf("(%s IS NULL OR %s != %s)", col, col, p), []any{ms}
	default:
		ms, _ := spi.ParseTemporalMillis(fmt.Sprint(f.Value))
		p := nextPlaceholder(counter)
		return fmt.Sprintf("(%s IS NOT NULL AND %s %s %s)", col, col, sqlOpForTemporal(f.Op), p), []any{ms}
	}
}

// sqlOpForTemporal maps a comparison FilterOp to its SQL operator for the
// default (non-BETWEEN, non-NE) branch of temporalLeafToSQL. IsNull/NotNull
// never reach here — leafToSQL intercepts them before CoerceTemporal routing
// even applies (see leafToSQL's doc comment), so this function's domain is
// Eq/Gt/Lt/Gte/Lte only.
func sqlOpForTemporal(op spi.FilterOp) string {
	switch op {
	case spi.FilterGt:
		// SOUND SUPERSET: relaxed from strict ">" to ">=" (the kernel does
		// temporal-subtype resolution the SQL doesn't, so the strict form can
		// UNDER-select; the full-filter kernel re-check enforces strictness).
		return ">="
	case spi.FilterLt:
		return "<="
	case spi.FilterGte:
		return ">="
	case spi.FilterLte:
		return "<="
	default: // spi.FilterEq
		return "="
	}
}

// orderingOp emits a comparison clause for Gt/Lt/Gte/Lte. Numeric values
// route through cyoda_try_float8 with a ::float8 cast on the placeholder;
// string values use plain text comparison under COLLATE "C" — byte-order
// comparison, mirroring orderByFieldExpr's ORDER BY collation (searcher.go)
// so this WHERE-clause comparison agrees with both it and the kernel's
// strings.Compare. Without it, a narrowing WHERE range under a non-C
// database collation can disagree with the kernel's full-filter re-check
// and drop a row the kernel would have matched — unrecoverably, since a row
// the WHERE excludes is never fetched for the re-check to save.
func orderingOp(f spi.Filter, field, sqlOp string, counter *int) (string, []any) {
	numeric := isNumericValue(f.Value)
	col := orderExpr(field, numeric)
	p := nextPlaceholder(counter)
	if numeric {
		return fmt.Sprintf("(%s IS NOT NULL AND %s %s %s::float8)", col, col, sqlOp, p), []any{numericArg(f.Value)}
	}
	return fmt.Sprintf("(%s IS NOT NULL AND (%s) COLLATE \"C\" %s %s)", col, col, sqlOp, p), []any{textArg(f.Value)}
}

// escapeLike escapes LIKE wildcards (%, _, \) in a user-provided value
// so they are treated as literal characters with ESCAPE '\'.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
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
