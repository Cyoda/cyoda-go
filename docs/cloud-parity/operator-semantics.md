# Operator semantics — Cloud twin-alignment spec

cyoda-go leads this contract. Cloud aligns to the same evaluation rules.

This document defines what an operator means once a path is resolved: how an
operand is compared against a value, how null and absent values behave, and which
Cloud behaviours cyoda-go deliberately does not copy.

`path-grammar.md` defines how a path is written and what it addresses. The two
documents divide as follows: that one is the left side of a predicate, this one
is the operator and the right side.

## 1. Same-type, type-directed comparison

An operand is compared against the field's **declared type or types**. A field
may carry more than one across the entities of a model.

The operand is parsed against every declared type. A JSON number operand and a
numeric-looking string operand are treated identically. There is no cross-type
coincidental match: an operand that parses only as a string never matches a
numerically stored value, and a numeric operand never matches a stored string.

Numbers compare through arbitrary-precision integer and decimal types, not
`float64`. Comparison is correct beyond 2^53.

A comparison or range operand that fits none of the declared types of a known
field that the operator applies to is `400 CONDITION_TYPE_MISMATCH`.

**An operator must apply to at least one declared type**, or the condition is
`400 CONDITION_TYPE_MISMATCH` too:

| Operators | Need a declared type that is |
|---|---|
| the sixteen string and pattern operators (section 4) | text: `STRING` or `CHARACTER` |
| `GREATER_THAN`, `GREATER_OR_EQUAL`, `LESS_THAN`, `LESS_OR_EQUAL` | ordered: numeric, text or temporal |
| `BETWEEN`, `BETWEEN_INCLUSIVE` | numeric, `STRING` or temporal, with both bounds parsing into the same type |

A comparison or range operand must parse into one of the types the operator
applies to. A field with a matching type among several takes the operator.

On a numeric or boolean field a string operator can never be satisfied, and a
negated one is satisfied by every value — an answer that only looks like one.
A boolean or an identifier has no order, only equality, so an ordering
operator on one matches nothing. A temporal or identifier value is stored as a
JSON string, and the evaluator could test it as text; it is **not** text by
decision: it compares by its own type, so a date is queried with the ordering
and range operators, never as a string. The rule covers the temporal meta
fields (`creationDate`, `lastUpdateTime`) as `ZonedDateTime` fields.

Cloud has no such check. A string operator on a field that is not `STRING`
answers `400` when the operand does not parse into the field's type, `500` when
it does (the string matcher refuses the typed value), and an empty result for
an operand its numeric bucketing drops. An ordering operator on a `BOOLEAN`
compares `false < true`. Cloud must refuse both with `400`, as cyoda-go does.

## 2. Null and absent never match

**A missing or JSON-`null` value never matches any binary operator, including a
negative one.** `NOT_EQUAL`, `NOT_CONTAINS`, the `INOT_*` family and every other
negated operator answer non-match on null rather than evaluating as "not the
positive result".

The two presence tests are the exception, because they ask about presence rather
than compare a value: `IS_NULL` matches a missing or null value, `NOT_NULL` does
not.

This is a deliberate divergence. Cloud's core-libs matchers guard `!positive` by
type-slot presence, so a slot that is present but null can satisfy a negative
condition under Cloud's model. cyoda-go's single-document model has no per-type
slot. The simpler rule — null never matches — is also what SQL, PostgreSQL JSONB
and CouchDB Mango do. cyoda-go adopts it.

`MATCHES_PATTERN` follows the same rule. It never matches null, and it never
throws.

## 3. Temporal comparison accepts coarse operands

`creationDate` and `lastUpdateTime` operands do not have to be full
offset-bearing RFC3339 instants. A coarser value — `"2024"`, `"2024-09"`, an
offset-less date-time — is accepted, upscaled through the temporal-resolution
graph, and compared as an instant.

Data fields compare temporally through the same graph. Six subtypes carry it:
`LocalDate`, `LocalDateTime`, `LocalTime`, `ZonedDateTime`, `Year`, `YearMonth`.
Upscale, downscale and the imprecise-`EQUALS` drop behave identically for a data
field and a meta field.

## 4. The operator set

Twenty-six operators exist. They split into three groups, and the split decides
what happens when a field has no declared type.

| Group | Operators | Needs a declared type |
|---|---|---|
| comparison and ordering | `EQUALS`, `NOT_EQUAL`, `GREATER_THAN`, `GREATER_OR_EQUAL`, `LESS_THAN`, `LESS_OR_EQUAL`, `BETWEEN`, `BETWEEN_INCLUSIVE` | yes |
| presence | `IS_NULL`, `NOT_NULL` | no |
| string and pattern | `CONTAINS`, `NOT_CONTAINS`, `STARTS_WITH`, `NOT_STARTS_WITH`, `ENDS_WITH`, `NOT_ENDS_WITH`, `LIKE`, `MATCHES_PATTERN`, and the case-insensitive family `IEQUALS`, `INOT_EQUAL`, `ICONTAINS`, `INOT_CONTAINS`, `ISTARTS_WITH`, `INOT_STARTS_WITH`, `IENDS_WITH`, `INOT_ENDS_WITH` | no |

The eight in the first group need a type slot to compare in. Two different
things are rejected before evaluation, with two different codes, and they
must not be conflated: an operand that parses into none of a **known**
field's declared types the operator applies to is `400
CONDITION_TYPE_MISMATCH` (section 1); a field carrying **no declared type at
all** has nothing for this check to apply to,
so it is accepted here and instead fails at preparation with `400
INVALID_CONDITION` (`errors.INVALID_CONDITION`), because the leaf cannot be
evaluated against any type. The polarity rule below applies only once an
operand has been accepted against a real declared type: a stored value whose
own type produces no surviving sub-condition for that operand still gets a
determinate answer — **a positive operator answers non-match, `NOT_EQUAL`
answers match instead**. The other eighteen never read a declared type and
keep evaluating.

The sixteen string and pattern operators stringify the **operand** only, and
apply only to a field with a text type (section 1). On a field that has a text
type among others, a stored value that is not textual gives a positive
operator non-match; it is never stringified to be compared. The seven negative operators in this group
(`NOT_CONTAINS`, `NOT_STARTS_WITH`, `NOT_ENDS_WITH`, `INOT_EQUAL`,
`INOT_CONTAINS`, `INOT_STARTS_WITH`, `INOT_ENDS_WITH`) answer match instead,
by the same polarity rule. The two presence tests compare nothing at all —
they read whether the value is present and non-null, and are unaffected by
either rule.

### An unsatisfiable comparison follows operator polarity

When a condition has already been accepted — its operator applies to at
least one of a known field's declared types and, for a comparison or range
operator, its operand parses into one of the types the operator applies to —
evaluation still runs per stored-value type family. A family whose declared
type produced no surviving sub-condition for that operand gives a
determinate answer about the entity for that family (*no value of this family
can satisfy this comparison*), not a failure to evaluate. **The answer
follows the operator's polarity**: false for a positive operator, true for a
negative one. This never applies to a comparison or range operand that
parses into none of the declared types the operator applies to — that is
rejected before evaluation instead (section 1, `400
CONDITION_TYPE_MISMATCH`). It also never applies to a field with no declared
type at all: there is no declared-type check to run, so evaluation is
attempted and fails at preparation with `400 INVALID_CONDITION` instead — a
different code, because it is a different failure (nothing to check against,
not a check that failed).

This is decided **per stored-value type family**, not for the whole
expansion. A field declared `[INTEGER, String]` is not exempt: the string
branch may accept an operand the numeric branch drops, but a numeric-typed
entity's own family still had nothing surviving, and its answer still follows
polarity.

Measured, field declared `INTEGER`, entity `{"n":5}`:

| Leaf | Answers |
|---|---|
| `$.n EQUALS 12.5` | false |
| `$.n NOT_EQUAL 12.5` | **true** |

`$.n NOT_EQUAL 12.5` matches every entity holding a number at `n`, because 5
is not 12.5. PostgreSQL agrees: `select 5::int <> 12.5` is `t`.

This is not a rejection: `$.n EQUALS 12.5` is a well-formed question whose
answer is "no", the same way PostgreSQL answers `f` rather than erroring. Nor
does it touch a coarse temporal operand — `EQUALS "2024"` on a `LocalDate`
field still floors to `2024-01-01` and compares, because the operand *is*
satisfiable by the field's declared type (section 3). Null and absent values
are unaffected either way — section 2's gate runs first and applies uniformly
to every binary operator, positive or negative.

This is why a condition cannot be answered without the model schema. A mixed
condition does not degrade uniformly — it answers a short result set that looks
complete. `path-grammar.md` section 6 states the resulting rule.

An operator name outside this set is `400 INVALID_CONDITION`, on every surface
that carries a condition, workflow import included. It is not mapped onto a near
match: a misspelling routed to a pattern operator answers a different question and
returns the rows the caller meant to exclude.

## 5. Operand rules

These operand shapes are refused with `400 INVALID_CONDITION`, because each
one otherwise fails silently or differs between backends:

| Operand | Rule |
|---|---|
| an object | refused — an object denotes no scalar any operator compares against |
| an array, under any operator other than `BETWEEN` / `BETWEEN_INCLUSIVE` | refused — no other operator takes a set of values; unrefused, one backend compares the array's text, another matches every row under `NOT_EQUAL` and none under `EQUALS` |
| `BETWEEN` / `BETWEEN_INCLUSIVE` with other than two entries, or an entry that is `null`, an object or an array | refused — the operator needs exactly `[lo, hi]`, both non-null scalars |
| an uncompilable `LIKE` or `MATCHES_PATTERN` pattern | refused |

A `MATCHES_PATTERN` operand is checked **twice**, and both checks are required.

The raw operand is parsed first. Then the anchored form the evaluator actually
compiles is parsed. Neither check subsumes the other: the anchored form of `)|(`
is `\A(?:)|()\z`, which compiles and whose first branch matches every stored
value, so checking only the anchored form admits a pattern that matches
everything. Checking only the raw form admits patterns the anchoring then breaks.

## 6. Pattern dialects

`MATCHES_PATTERN` uses Go RE2: whole-string anchored, case-sensitive. Cloud uses
`java.util.regex` through `Pattern.matches`. The two dialects diverge on
backreferences and some lookaround forms. This divergence is accepted and is not
reconciled. `cyoda help predicates` states it for the caller.

`LIKE` is a glob dialect, not a regular expression. `like-glob-grammar.md` defines
it.

## 7. Pushdown narrows; it does not decide

A backend may translate part of a condition into its own query language. That is
an optimisation.

- The evaluator is the sole authority for match and non-match. Results do not
  differ across backends however tightly or loosely a backend narrows.
- A backend that narrows re-checks the candidates it selected, and its answer is
  final for that request — the engine does not re-check them again. So the
  re-check inside a backend and the evaluator the engine runs when nothing was
  pushed must be the same resolver. `path-grammar.md` section 10 states that
  requirement.
- Each pushed leaf is **exact** — the backend predicate matches the evaluator
  exactly — or a **sound superset**, which may over-select and requires the
  re-check. The fast path, which skips the re-check and pushes paging and
  grouping into the backend, runs only when every leaf is pushed and exact. One
  leaf that is not drops the whole plan to a full re-check, with paging applied
  after it and, for grouped stats, the streaming tally.
- A backend predicate must never under-select. A row a query drops is never
  re-examined, so over-selection is recoverable and under-selection is not.
- `LIKE` and `NOT_EQUAL` are evaluated by the evaluator only; no backend
  predicate is pushed for them.
- A backend renders the operand as the evaluator reads it against the field's
  declared types, never as it was sent: a quoted number on a numeric field is
  that number, a quoted boolean on a boolean field is that boolean, a coarse
  temporal operand is the range it denotes (section 3), and an operand beyond
  the range of a backend's own numeric type keeps the evaluator's meaning.
- On PostgreSQL every pushed leaf is exact. Numbers compare as decimals under
  the admission rule of each declared type, for every stored number and every
  operand; text compares in byte order; the metadata instants `creationDate`
  and `lastUpdateTime` compare as millisecond ranges. Not pushed: a comparison
  on a data field that parses the stored text (a date, a UUID, a TimeUUID),
  whose spellings differ, and a text operand holding U+0000, which PostgreSQL
  text cannot hold.
- On SQLite, text, boolean, string-operator and metadata leaves are exact. A
  numeric leaf is a sound superset: SQLite's conversion of a long stored number
  to a double can be one binary64 step away from the correctly rounded value,
  so the pushed range carries a margin and the re-check decides. A comparison
  on a data field that parses the stored text is not pushed.
- The memory backend pushes nothing. It has no narrowing step, so it is sound
  with nothing to re-check.

## 8. Not ported from Cloud

cyoda-go does not copy these Cloud behaviours:

- the two non-identical `BETWEEN` representations in Cloud's condition model;
- `BETWEEN`'s `double`-widening of its bounds, which loses precision — cyoda-go
  compares `BETWEEN` and `BETWEEN_INCLUSIVE` bounds with the same precise numeric
  type as every other comparison;
- the `BETWEEN` UUID-comparator inconsistency;
- `Matches` reporting null through a null-pointer exception — section 2 applies
  to `MATCHES_PATTERN` like every other binary operator.

`searchInStrings` is out of scope. Cloud can store a textual value in both its
typed slot and a separate `strings` slot. cyoda-go's single-classification model
has no per-type slot and cannot express "matches under either of two type
branches" this way.

## 9. Backend support

Memory, SQLite and PostgreSQL evaluate predicates identically. The commercial
backend implements the same rules. The cross-backend parity suite checks
predicate-evaluation consistency across every backend wired into it.

## 10. `NOT`

`NOT` is a group operator that inverts its single child's two-valued answer.
`docs/cloud-parity/negation.md` is the full contract — the wire form, the
one-condition rule, the truth table, the universal-quantifier reading over a
list, and the two asymmetries with an absent field and with the presence
tests. This section states only how `NOT` interacts with the operator rules
above:

- `NOT` never rewrites a leaf by De Morgan into its negative twin, and never
  distributes over a group's children. `NOT(EQUALS)` is not `NOT_EQUAL`; a
  negated `AND` is not an `OR` of negated children. The rewrite changes the
  answer, both over a list and over an absent field.
- The polarity rule above governs the leaf `NOT` wraps, not `NOT` itself:
  `NOT` inverts whatever two-valued answer the leaf already gives, including
  an answer the polarity rule produced.
- A leaf that cannot be evaluated at all — an undeclared path, a pattern that
  will not compile — is refused before evaluation, on every surface. Nothing
  reaches `NOT` in a state where refusing versus inverting is ambiguous; see
  `unevaluable-criterion-fails-save.md` for the workflow-criterion door.

## Test surface

- The operator table and the type/operand-shape checks it drives:
  `internal/domain/search/operators_test.go` and
  `internal/domain/search/handler_unknown_operator_test.go` (an unknown operator
  answers `INVALID_CONDITION`, section 2).
- The `array` clause's operator and operands, checked as its positional
  `simple` clauses (section 8 of `path-grammar.md`), so every operator rule in
  this document applies to them:
  `internal/domain/search/array_condition_validate_test.go`.
- An operator that applies to none of the field's declared types, section 1:
  `internal/domain/search/condition_type_operator_test.go`; on every HTTP
  surface and the workflow-criterion door,
  `internal/e2e/search_text_operator_type_test.go`; over gRPC,
  `internal/grpc/search_text_operator_type_test.go`; cross-backend,
  `e2e/parity/search_type_directed.go`
  (`SearchTextOperatorOnNonTextField400`,
  `SearchOrderingOperatorOnUnorderedField400`).
- The temporal meta fields, section 3 — a string or pattern operator on
  `creationDate` or `lastUpdateTime` rejected before either evaluator sees it:
  `internal/domain/search/condition_type_validate_test.go` and
  `internal/domain/workflow/criterion_temporal_test.go`.
- The workflow-criterion door, which enforces the same operator table at import
  rather than at evaluation: `internal/domain/workflow/criterion_operator_test.go`.
- End to end, on a running backend and over both entry points:
  `internal/e2e/search_unknown_operator_test.go`,
  `internal/e2e/workflow_criterion_operator_test.go`,
  `internal/e2e/search_temporal_test.go`,
  `internal/e2e/grouped_stats_temporal_test.go`,
  `internal/grpc/search_unknown_operator_test.go` and
  `internal/grpc/search_temporal_test.go`.
- The unsatisfiable-comparison polarity rule, per operator and per stored-value
  type family, including the polymorphic `[INTEGER, String]` case: `cyoda-go-spi`'s
  `eval_leaf_test.go` (`TestEvalLeaf_UnsatisfiableComparisonFollowsPolarity`,
  `TestEvalLeaf_UnsatisfiableComparisonReachabilityMatrix`), mirrored in
  `internal/match/operators_test.go`, and cross-backend in
  `e2e/parity/negation.go`.
- `NOT` itself: see the Test surface section of `docs/cloud-parity/negation.md`.
