# Operator semantics — Cloud twin-alignment spec

cyoda-go leads this contract. Cloud aligns to the same evaluation rules.

This document defines what an operator means once a path is resolved: which
operands a field admits, how an operand is compared against a value, how null and absent values behave, and which
Cloud behaviours cyoda-go deliberately does not copy.

`path-grammar.md` defines how a path is written and what it addresses. The two
documents divide as follows: that one is the left side of a predicate, this one
is the operator and the right side.

## 1. Typed operands, same-type comparison

An operand keeps its JSON type. No value is converted from one JSON type to
another, in either direction, on any surface: search (sync and async, HTTP
and gRPC), conditional delete, the grouped-statistics condition and workflow
criteria.

**Admission.** A leaf with an operand is accepted only when the operand has a
type on the field and the operator applies to that type (table below). An
operand's type on a field with declared types `D`:

| Operand | Has the type |
|---|---|
| JSON number | every numeric type in `D` |
| JSON boolean | `BOOLEAN`, if in `D` |
| JSON string | the date or time type the string is written in, if in `D`; else `STRING`, if in `D`; else `UUID`, if in `D` and the string is a UUID in the 36-character hyphenated form, either case |
| null, object, array | none (`400 INVALID_CONDITION`, section 5), except the two bounds of a range |

A stored string has its type by the same rule — the rule ingestion uses to
admit it. `UUID` is declared only on the built-in fields `id` and
`transactionId`.

| Operators | Apply to |
|---|---|
| `EQUALS`, `NOT_EQUAL` | every type |
| `GREATER_THAN`, `GREATER_OR_EQUAL`, `LESS_THAN`, `LESS_OR_EQUAL`, `BETWEEN`, `BETWEEN_INCLUSIVE` | numeric types, `STRING`, each date and time type |
| the sixteen string and pattern operators (section 4) | a string operand on a field that declares `STRING`; the operand is a fragment or a pattern, not a value, so any string is admitted |
| `IS_NULL`, `NOT_NULL` | every field, no operand |

The two bounds of a range have one type on the field: on `[LOCAL_DATE,
STRING]`, `["2024-01-01", "2024-12-31"]` is a date range and `["2024-01-01",
"zzz"]` is refused. A field that declares only `NULL` admits no operand.

Every other leaf is `400 CONDITION_TYPE_MISMATCH`, decided before any entity
is read. The detail names the field as the client spelled it, the operator,
the operand's JSON kind, the operand (bounded in length) and the declared
types. Examples: `EQUALS "7"` on `INTEGER`; `EQUALS 7` on `STRING`;
`EQUALS "true"` on `BOOLEAN`; `GREATER_THAN false` on `BOOLEAN`;
`CONTAINS "7"` on `INTEGER`; `STARTS_WITH "2024"` on `LOCAL_DATE`;
`GREATER_THAN "2023"` on `LOCAL_DATE`; `state EQUALS 5`;
`id STARTS_WITH "ab"`; `creationDate LESS_THAN "2024"`.

A refusal is decided on the model as stored: when a node's cached schema
refuses a leaf, the node reads the schema once more and decides on that read
(the same one refresh a path refusal gets, `path-grammar.md` section 6).

**Built-in fields.** `state` and `transitionForLatestSave` are `STRING`, `id`
and `transactionId` are `UUID`, `creationDate` and `lastUpdateTime` are
`ZONED_DATE_TIME`. An empty value of a built-in field is absent: `IS_NULL`
matches it, and no operator with an operand does, negative ones included.

**Matching.** A positive operator compares the operand only with stored values
of the operand's type, each under its own comparison: a number by value,
exactly (arbitrary precision, correct beyond 2^53, under each declared numeric
type's admission); a boolean by value; text by its bytes; a date or time with
stored values of exactly that type, by value at full precision (section 3); a
UUID by value, so case does not matter. A present value of another type, or
one the declared types do not type, is false under a positive operator.

**Negative operators** (`NOT_EQUAL`, the `NOT_*` forms, the `INOT_*` forms)
are the complement of their positive twin over **present** values, including
a present value of another type. Null and absent match neither (section 2).
On `[ZONED_DATE_TIME, STRING]` holding `"2024-01-01T00:00:00Z"`, `"x2024"`
and `"abc"`:

| Leaf | Matches |
|---|---|
| `CONTAINS "2024"` | `"x2024"` |
| `NOT_CONTAINS "2024"` | `"2024-01-01T00:00:00Z"`, `"abc"` |
| `GREATER_THAN "b"` | `"x2024"` |
| `EQUALS "2024-01-01T01:00:00+01:00"` | `"2024-01-01T00:00:00Z"` |
| `EQUALS "2024-01"` | nothing: `YEAR_MONTH` is not declared, so the operand is text |

On `[INTEGER, STRING]`, `EQUALS 42` sees only stored numbers and `EQUALS "42"`
only stored text.

**What Cloud does today, and must change.** Cloud turns every operand into
text and re-parses it against each declared type. So `"7"` matches a stored
7, the number `2024` is read as a year, `"2024"` on a date-time field is moved
to the start of the year, an offset-less date-time on a zoned field is read as
UTC, and a string operator on a field that is not `STRING` answers `400` when
the operand does not parse into the field's type, `500` when it does, and an
empty result for an operand its numeric bucketing drops. An ordering operator
on a `BOOLEAN` compares `false < true`. Cloud must admit and match by the
tables above and refuse everything else with `400 CONDITION_TYPE_MISMATCH`.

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

## 3. Dates and times: strict operands, full precision

Six date and time types exist: `YEAR`, `YEAR_MONTH`, `LOCAL_DATE`,
`LOCAL_DATE_TIME` (no offset), `ZONED_DATE_TIME` (an offset or `Z` required)
and `LOCAL_TIME`. A string has exactly one of them, the most specific it
parses as; the seconds are optional and a fraction may follow them.

**Strict operands.** An operand is written in the format of a date or time
type the field declares. There is no conversion between precisions: `"2024"`
is a `YEAR` and is refused on a `LOCAL_DATE` field; a coarse value is never
moved to the start of a period; an offset-less date-time is never read as UTC
on a `ZONED_DATE_TIME` field; a date-time with an offset is refused on a
`LOCAL_DATE_TIME` field. On a field that also declares `STRING`, a string in
the format of an undeclared date type is text. The built-in `creationDate` and
`lastUpdateTime` are `ZONED_DATE_TIME`: `"2024-01-01T00:00:00Z"` is admitted,
`"2024"`, `"2024-01-01"` and `"2024-01-01T00:00:00"` are refused.

**Full precision.** A value is compared exactly as written, to the nanosecond,
never cut to milliseconds: two values that differ below a millisecond are
different. Digits finer than a nanosecond are dropped. A `ZONED_DATE_TIME`
compares by its instant; a zone-less type compares by its wall-clock value
with values of the same type only. `creationDate` and `lastUpdateTime` compare
as the store stamps them and reports them in the entity's metadata, so an
operand one microsecond after a reported stamp does not equal it. Each backend
compares the stamp it reports; the contract is that the value reported is the
value compared.

**Sort.** A search `orderBy` on a data field that declares one date or time
type (and possibly null) orders chronologically at full precision, a
`ZONED_DATE_TIME` by instant, with the entity id breaking a tie. A field that
declares several string-kind types (two date types, or a date and `STRING`)
has no single chronological order and orders by its stored text.
`search-sort.md` states the ordering classes.

## 4. The operator set

Twenty-six operators exist, in three groups:

| Group | Operators | Admitted |
|---|---|---|
| comparison and ordering | `EQUALS`, `NOT_EQUAL`, `GREATER_THAN`, `GREATER_OR_EQUAL`, `LESS_THAN`, `LESS_OR_EQUAL`, `BETWEEN`, `BETWEEN_INCLUSIVE` | by the operand's type (section 1) |
| presence | `IS_NULL`, `NOT_NULL` | on every field, with no operand |
| string and pattern | `CONTAINS`, `NOT_CONTAINS`, `STARTS_WITH`, `NOT_STARTS_WITH`, `ENDS_WITH`, `NOT_ENDS_WITH`, `LIKE`, `MATCHES_PATTERN`, and the case-insensitive family `IEQUALS`, `INOT_EQUAL`, `ICONTAINS`, `INOT_CONTAINS`, `ISTARTS_WITH`, `INOT_STARTS_WITH`, `IENDS_WITH`, `INOT_ENDS_WITH` | a string operand, on a field that declares `STRING` |

The string and pattern operators compare their
fragment or pattern only with stored text (`STRING`). On a field that declares
other types beside `STRING`, a stored value that is not text — a number, a
boolean, a date — is never stringified: it gives a positive operator false and
a negative operator true.

### Inside the numeric types an operand keeps its value

Numbers have their own value rules, unchanged by typing: `7.5` on `INTEGER`
is admitted, `EQUALS` matches nothing, and an ordering operator compares by
value. So `$.n NOT_EQUAL 12.5` on an `INTEGER` field matches every entity
holding a number at `n`, because no integer is 12.5. PostgreSQL agrees:
`select 5::int <> 12.5` is `t`. This is an answer about the entity, not a
refusal.

### `NOT_EQUAL x` is not `NOT(EQUALS x)`

They differ in two ways. When the path reaches no present value (absent,
`null`, `[]`, an array of nulls, or no array under `[*]`), `NOT_EQUAL "x"` is
false and `NOT(EQUALS "x")` is true. When a `[*]` path reaches one value equal
to `"x"` and another that differs, `NOT_EQUAL "x"` is true and
`NOT(EQUALS "x")` is false. On every other value they agree, also on a present
value of another type (both true). `negation.md` is the full `NOT` contract.

A condition on a data field is admitted and matched by the field's declared
types, so it cannot be answered without the model schema. `path-grammar.md`
section 6 states the resulting rule.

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

## 7. Pushdown never changes a result

A backend may translate part of a condition into its own query language. That is
an optimisation.

- The evaluator's rules define match and non-match. Results do not differ
  across backends however tightly or loosely a backend narrows.
- A backend whose plan is not exact re-checks the candidates it selected, and
  its answer is final for that request — the engine does not re-check them
  again. So the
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
- A backend renders the operand as the evaluator admitted it, with its type
  on the field (section 1), and compares it only with stored values of that
  type: a number under each declared numeric type, text as text, a date or
  time as a value of its type at full precision (section 3), a UUID by value.
  An operand beyond the range of a backend's own numeric type keeps the
  evaluator's meaning. A text comparison rendered on the plain stored text of
  a field that also declares a date or time type selects the stored dates too,
  so it is at most a superset unless the query excludes them.
- A date or time condition on a data field compares by a date key: a function
  of the stored value and the condition's type that is the value's instant to
  the nanosecond for a string the evaluator types as that type, and no key for
  any other value. Two spellings of one instant have one key. The key is an
  ordinary indexable expression, so an index on it serves the condition, and
  on SQLite a sort by the field.
- On PostgreSQL every pushed leaf is exact, except a string operator on a
  field that also declares a date or time type, which is a superset. Numbers
  compare as decimals under the admission rule of each declared type, for every
  stored number and every operand; text compares in byte order; a date or time
  on a data field compares by its date key; the metadata
  instants `creationDate` and `lastUpdateTime` compare at the column's
  microseconds, an operand between two microseconds restated so that nothing
  is rounded. Not pushed: a UUID comparison on a data field, whose spellings
  differ, and a text operand holding U+0000, which PostgreSQL text cannot
  hold.
- On SQLite, text, boolean, string-operator, metadata and data-field date and
  time leaves are exact, except a string operator on a field that also
  declares a date or time type, which is a superset. A
  numeric leaf is a sound superset: SQLite's conversion of a long stored number
  to a double can be one binary64 step away from the correctly rounded value,
  so the pushed range carries a margin and the re-check decides. A UUID
  comparison on a data field is not pushed.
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
- The negative-operator rule (section 1) governs the leaf `NOT` wraps, not
  `NOT` itself: `NOT` inverts whatever two-valued answer the leaf already
  gives (section 4 shows where `NOT(EQUALS x)` and `NOT_EQUAL x` differ).
- A leaf that cannot be evaluated at all — an undeclared path, an operand
  with no type on its field, a pattern that will not compile — is refused
  before evaluation, on every surface. Nothing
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
- Operand admission, section 1, every operator against every declared type
  and operand kind: `cyoda-go-spi`'s `eval_leaf_admission_test.go`
  (`TestExpandLeaf_AdmissionTable`); one refused leaf per kind on direct and
  async search, conditional delete and the grouped-statistics condition, and
  the built-in fields: `internal/e2e/search_operand_type_test.go`; over gRPC,
  direct and snapshot search with exact number operands:
  `internal/grpc/search_test.go`.
- An empty built-in value is absent, section 1: a criterion on a create sees
  no `transitionForLatestSave` (`IS_NULL` matches, `NOT_EQUAL "X"` does not),
  on single and collection create, `internal/e2e/criterion_empty_builtin_test.go`;
  over gRPC, `internal/grpc/criterion_empty_builtin_test.go`; on every
  backend, `e2e/parity/transition_start_value.go`
  (`CriterionSeesStartVersionTransition/create_sees_absent`). The operand type
  of a `lifecycle` clause at workflow import, `400 VALIDATION_FAILED`:
  `internal/e2e/criterion_empty_builtin_test.go`
  (`TestCriterionLifecycleOperandType_RefusedAtImport`).
- Matching over mixed fields and negative operators over values of another
  type, sections 1 and 3, on every backend: `e2e/parity/search_boundary.go`
  (`RunSearchMixedTextAndDates`, `RunSearchDateOperandOnMixedField`,
  `RunSearchSubMillisecondDates`).
- The built-in date fields, section 3 — strict operands and full precision:
  `internal/domain/search/condition_type_validate_test.go`,
  `internal/domain/workflow/criterion_temporal_test.go` and
  `internal/e2e/search_temporal_test.go`.
- The workflow-criterion door: the operator table and the operand type of a
  `lifecycle` clause at import, `internal/domain/workflow/criterion_operator_test.go`
  and `criterion_temporal_test.go`; a data-field operand with no type at
  evaluation, `400 WORKFLOW_FAILED` on create, update, manual transition,
  cascade and the transitions query, `internal/e2e/criterion_operand_type_test.go`,
  and over gRPC `internal/grpc/criterion_operand_type_test.go`.
- End to end, on a running backend and over both entry points:
  `internal/e2e/search_unknown_operator_test.go`,
  `internal/e2e/workflow_criterion_operator_test.go`,
  `internal/e2e/search_temporal_test.go`,
  `internal/e2e/grouped_stats_temporal_test.go`,
  `internal/grpc/search_unknown_operator_test.go` and
  `internal/grpc/search_temporal_test.go`.
- The negative-operator rule, per operator and per stored-value type family,
  including the polymorphic `[INTEGER, String]` case: `cyoda-go-spi`'s
  `eval_leaf_test.go` (`TestEvalLeaf_UnsatisfiableComparisonFollowsPolarity`,
  `TestEvalLeaf_UnsatisfiableComparisonReachabilityMatrix`), and cross-backend in
  `e2e/parity/negation.go`.
- `NOT` itself: see the Test surface section of `docs/cloud-parity/negation.md`.
