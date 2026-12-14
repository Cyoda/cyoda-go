# Exact search pushdown, operator indexes and unique-key lookup — design

Issues: #442 (tighten pushed leaves toward EXACT), #553 (the SQL pre-filter drops rows the
kernel matches). Milestone v0.10.0. Branch `feat/442-exact-pushdown` from release/v0.10.0
0ef63554.

## 1. Intent

A field search on PostgreSQL or SQLite does only the work its indexes allow, and returns
exactly the rows the kernel would return — never fewer.

Four things stand in the way today:

1. Every pushed comparison is a *sound superset* (only `IS_NULL`/`NOT_NULL` are exact,
   `plugins/postgres/query_planner.go:58-60`, `plugins/sqlite/query_planner.go:46-48`).
   One such leaf makes the whole filter the residual (`postgres/query_planner.go:151-158`):
   Go re-checks every candidate, Search pushes no `LIMIT`, and a grouped aggregate with a
   condition streams every candidate into a Go tally instead of running SQL `GROUP BY`
   (`postgres/grouped_stats.go:394-399`, `sqlite/grouped_stats.go:251-256`). Baseline at tier
   L (handoff `perf-baseline/BASELINE.md` §3): `iterate_priority_gte_4` returns 40% of the
   model to Go, 5.6 s for the call.
2. The superset rule is broken, so searches silently return too few rows:
   - numbers (#553): the planners bind the raw operand — PostgreSQL as float8 through
     `cyoda_try_float8`, SQLite as int64/float64 (`postgres/query_planner.go:602-615`,
     `sqlite/query_planner.go:519-536`). `amount < 1e400` returns nothing; a stored value
     above float8 range is invisible on PostgreSQL; on SQLite a large whole number can be
     dropped by a fractional operand, and an INTEGER/REAL comparison is not float-rounded
     (`[LONG]` stored `9007199254740993.0`, `EQUALS 9007199254740993` is missed), and
     SQLite's own reading of a 20-or-more-digit literal can differ from Go's by one binary64
     step, so a Go-converted operand misses it (§5.3);
   - temporal metadata: a coarse operand such as `creationDate < "2024-01-01"` — accepted by
     validation (`internal/domain/search/condition_type_validate.go:390-396`) — is bound as
     `spi.ParseTemporalMillis(operand)` with its `ok` discarded, i.e. `0`
     (`postgres/query_planner.go:853-855`, `sqlite/query_planner.go:660-661`), so the search
     returns nothing;
   - SQLite `ENDS_WITH ""`: `substr(col, -0)` is the whole string, so the kernel's `true`
     becomes `false` for every row (`sqlite/query_planner.go:594`);
   - a quoted number: validation accepts `"value": "42"` on a numeric field and the kernel
     reads it as the number 42, but both planners choose the comparison from the operand's
     Go type and compare text (`postgres/query_planner.go:585-593`, `:733-740`;
     `sqlite/query_planner.go:412-417`, where a text bind never equals a stored number).
     Over HTTP, with `i` = 42 and 100: `i EQUALS "42"` returns nothing on SQLite;
     `i EQUALS "42.0"` and `i GREATER_THAN "42"` return nothing on either; memory answers
     all three. On a number field this predicate is refused (D10). On a field that holds both
     numbers and strings it stays valid, and PostgreSQL drops rows there too (`EQUALS "42.0"`
     misses a stored `42`);
   - UUID-typed fields, where the kernel compares parsed UUIDs and the SQL compares text, so
     another spelling of the same UUID is dropped. Model inference never declares that type
     today, so no search over the API reaches it; the planner must still not under-select.
3. No index serves a data-field condition out of the box, and the operator indexes that
   `cyoda help crud` recommends (`cmd/cyoda/help/content/crud.md:561-580`) are no longer used
   on PostgreSQL since #489: the filter reads the document through the lateral
   `jsonb_concat(e.stored_doc, '{}')` (`postgres/search_base.go:204-215`), and a predicate on
   that value cannot match an index on `entities.doc`. Probed on PG 18: the same
   `doc->>'ref' = 'R77'` is an Index Scan on the base column and a Seq Scan + Function Scan
   filter in the doc-once form; written against `e.stored_doc` inside the doc-once form it is
   an Index Scan again.
4. A search on a unique-key value reads the whole model although `unique_claims` holds the
   answer keyed by value (`postgres/migrations/000003_unique_claims.up.sql`, UNIQUE
   (tenant_id, model_name, model_version, key_id, signature)). Baseline `search_ref`:
   585,729 buffers at tier L for one row; a probe through `unique_claims_uq` read 7.

## 2. Decisions

Taken with Paul:

- **D1 — PostgreSQL indexes are the operator's.** cyoda-go creates no automatic index on
  data fields. It makes sure the indexes an operator adds are used, and `cyoda help` says
  which expression to index for each field type.
- **D10 — a quoted operand on a number field is refused** (Paul). See §5.7.
- **D2 — no rejection for size.** An operand beyond a type's range keeps the meaning the kernel
  gives it (Cloud's semantics, `cyoda-go-spi/numeric_bucket.go:135-199`): beyond the range,
  `<` becomes "the field is present" and `>` matches nothing; EQUALS against an operand too
  precise for `DOUBLE` matches nothing; on integer types `n > 12.5` is `n >= 13`.
- **D3 — the SQL is built from the kernel's own per-type rewrite** (the expansion), never
  from the raw operand. The type rules are defined once, in the SPI.
- **D4 — exact only where provable.** A leaf is EXACT only when this design proves its SQL
  equal to the kernel for every storable value and a differential test checks it. Every
  other pushed leaf is a sound superset with the full kernel re-check.
- **D5 — measure first** on the agreed profile with the harness (§9).
- **D6 — unique-key lookup on every in-tree backend**, under §6.
- Out of scope: automatic indexes; point-in-time search (#751); the Cassandra plugin (§11).

Settled in this design (the author's calls, open to Paul's review):

- **D7 — sort semantics do not change.** The kernel orders numbers by their float value
  (`cyoda-go-spi/order_compare.go:75`) and every backend sorts the same way; that is a
  cross-backend contract this work does not touch. A numeric sort is therefore served by an
  index on the existing sort expression (§7.1), not by the exact-decimal filter expression.
- **D8 — unique-key search relies on the existing rule for changing keys; the system does
  not protect against breaking it** (Paul). `cyoda help models` already says: change a
  model's state or unique keys only while no transaction that will write its entities is
  open. If a model is unlocked and its unique keys are changed while such a transaction is
  in flight, the entity it commits can lack its claim. Until that entity is next saved, its
  key value is not protected against duplicates (already so today) and an EQUALS search on
  the key does not return it (new with §6). No guard is added; operators are told plainly
  (§11).
- **D9 — SQLite numbers stay SUPERSET** unless §5.3's measured option proves out. SQLite
  reads a JSON number as int64 or float64, and no comparison over those is exact for every
  storable value (§5.3).

## 3. Terms

- **Kernel**: `spi.Prepare` / `PreparedFilter.Match` and `spi.EvalLeaf`
  (`cyoda-go-spi/eval_leaf.go`). It is the definition of a match.
- **Expansion**: the kernel's once-per-query rewrite of one leaf against the field's declared
  types (`ExpandLeaf`, `eval_leaf.go:186-227`): numeric sub-conditions
  (`NumericSubCondition{Type, Value, Op, NotNull}`), temporal sub-conditions, "other"
  conditions (String, Character, Boolean, UUID, TimeUUID); for ranges, precise bounds.
- **Family**: the JSON kind of a stored value — number, string, boolean. In `evalCompare`
  (`eval_leaf.go:469-565`) only the sub-conditions of the stored value's own family take
  part; absent or JSON null is a non-match for every binary operator.
- **Storable range**: every number cyoda-go accepts lies within PostgreSQL `numeric`'s
  limits (≤ 131072 digits before the point, ≤ 16383 after); ingest refuses anything beyond
  on every backend (`internal/domain/model/ingest/storable.go:25-38`).
- **EXACT leaf**: its SQL selects a row if and only if the kernel matches it.
- **SUPERSET leaf**: its SQL selects every row the kernel matches, and maybe more.
- **Exact plan**: no residual and every pushed leaf EXACT. Only an exact plan skips the
  re-check, pushes Search's `LIMIT limit+1` and runs native `GROUP BY`.

## 4. SPI changes

### 4.1 One pushdown split, with a read-only view of each leaf

Both plugins carry the same split of a filter into pushed SQL and Go re-check (greedy AND,
all-or-nothing OR, empty groups and `NOT` never pushed, match-all, "exact or re-check the
whole filter"), each with the same tests and a comment that the two must stay identical. The
split depends on the filter alone, so it moves to the SPI, once. A plugin supplies two
things: how it classifies a leaf — residual, SUPERSET or EXACT — and the SQL of a leaf.

The SPI prepares the filter, walks the prepared tree and hands the plugin, per leaf, a
read-only view of the leaf's expansion, which `PreparedFilter` keeps private today:

- the operator family (unary / compare / between / string op);
- compare: the numeric sub-conditions (type, value as `Decimal`, op, NotNull), the temporal
  sub-conditions (type, floored epoch milliseconds, op), the other-type conditions (type,
  parsed value);
- between: numeric types and `Decimal` bounds, temporal ranges, string bounds;
- string op: the operand.

A family without a sub-condition is empty in the view (for a positive operator: no row of
that family matches). The view exposes values only and adds no evaluation; a planner never
re-prepares a leaf, and what it receives is a copy it cannot use to change the kernel's.

The residual the SPI returns is the whole prepared filter, present exactly when the plan is
not exact.

### 4.2 Numeric admission as data

`AdmitsNumeric` (`numeric_admit.go:32`) gates every numeric candidate. Export its rule per
type as data a planner can render: wholeness required or not; inclusive magnitude bounds;
for `DOUBLE` the precision rule (≤ 15 significant digits and scale ≤ 292 after stripping
trailing zeros, `isDoubleBucketPrecise`). `AdmitsNumeric` stays the single Go definition,
built from the same constants.

### 4.3 Operands outside a backend's range

Expansion values are kept unrounded in several places: UNBOUND_INTEGER and UNBOUND_DECIMAL
sub-conditions, BIG_DECIMAL in-range values at full scale (`numeric_bucket.go:178-185`), and
every BETWEEN bound (`expandBetween`, `eval_leaf.go:323-331`). PostgreSQL refuses to cast
`1e131072`, `1e-16384` or `1e2000000000` to `numeric` (probed: "value overflows numeric
format"), so binding them raw would turn a valid search into a 500.

Add an SPI helper that decides one numeric sub-condition or BETWEEN bound against given
limits (digits before and after the point) and returns one of: *always true for an admitted
present number*, *always false*, or a value within the limits with an op. The rule, for a
stored value `x` within the limits, applied to the operand's value after stripping trailing
zeros (BETWEEN bounds arrive unstripped, `eval_leaf.go:324-330`):

- zero is zero, whatever its written exponent (`0e2000000000`), and renders as `0`;
- operand above the top: `<`, `<=` → true; `>`, `>=`, `=` → false (below the bottom:
  mirror); for a BETWEEN bound, the bound side follows the same rule;
- operand with more fractional digits than the limit: `=` → false; for `>` and `<=` the
  operand is replaced by its floor at the limit's scale (toward −∞), for `<` and `>=` by its
  ceiling (toward +∞) — no value with at most that many fractional digits lies strictly
  between the operand and the replacement, so the comparison is unchanged for every stored
  value; truncation toward zero would be wrong for negatives (`-5e-16384` with `>` would
  become `> 0` and drop `0`);
- a ceiling or floor that carries past the top is decided by the first rule;
- the result renders as the stripped coefficient with an exponent, so no value is expanded
  into a long digit string and no written scale exceeds the limit (PostgreSQL applies its
  scale limit to the literal as written: `1e-16383` is accepted, `1.0e-16383` overflows).

PostgreSQL passes `numeric`'s limits. The argument rests on the storable range (§3): no
stored value lies beyond those limits.

### 4.4 Claim signatures for an EQUALS leaf

A helper beside `ComputeClaims` (`unique_signature.go`) returns, for an EQUALS leaf's
expansion, the value tokens a stored value equal under the kernel can carry: `s{len}:{v}`
(length in bytes, as `tokenize`) for a String or Character condition, `b:true|b:false` for
Boolean, `n:{big.Rat}` for each numeric EQUALS sub-condition. It returns "not usable" —
the search then takes the ordinary path — when the expansion has a temporal, UUID or TimeUUID
condition, or when a numeric operand is outside the range in which it can safely build a
`big.Rat` (stripped coefficient over 64 digits, or stripped exponent beyond a bound the
builder sets with margin over `canonNum`'s). It never answers "no match" from the bounds:
`canonNum` checks the exponent as written, so `10e6144` is stored and claimed while
`1e6145`, the same value, is past ±6144 once stripped. A missing token must never become a
missed holder. A composite key's
signature is the product of its fields' token sets, joined as `computeOneClaim` joins them.

### 4.5 Contract text and comments

- `doc.go:120-123`: a pushed leaf is EXACT or SUPERSET; a backend skips the re-check only
  for an exact plan; a pushed predicate never under-selects.
- `spi.UniqueKey`: D8's consequence for search.
- `condition_filter.go:77-80`, `:544-546`, `:578-579` and `search_store.go:110-112`
  describe comparison leaves with empty `Declared` as annihilating to false in
  `evalLeafFilter`, which no longer exists; `Prepare` rejects them (V9). Correct all four.

### 4.6 Conformance (spitest)

Search cases every backend (Cassandra included) inherits:

- the boundary corpus (§8.1) as stored values and operands, each answer compared with the
  kernel run in-process over the same documents;
- unique-key search cases (§6.5).

SPI release mechanics: mid-milestone, no tag — PR into SPI `main`, cyoda-go pseudo-pins it.

## 5. Planner design

### 5.1 Rendering rule

For each pushed leaf the planner renders the expansion, not `f.Value`:

    leaf SQL = OR over families F in the expansion:
                 (kind-gate(F) AND family-condition(F))

- kind-gate: PostgreSQL `jsonb_typeof(doc->…) = 'number'|'string'|'boolean'`; SQLite
  `json_type(data, '$.p') IN ('integer','real')` / `= 'text'` / `IN ('true','false')`. Meta
  columns are typed and need none.
- family-condition: the family's sub-conditions joined with OR, each rendered from its own
  type, op and value.
- A family with no sub-condition contributes nothing; a leaf with none at all is `FALSE`.
- A `NotNull` sub-condition, and a §4.3 "always true", renders as kind-gate AND admission —
  "a present number of an assignable type" (`eval_leaf.go:492-494`).

`NOT_EQUAL`, `LIKE` and the negated or case-insensitive string ops are not pushed
(`postgres/query_planner.go:396-406`), so operator polarity never arises.

A comparison leaf with empty or `[Null]` `Declared` never reaches the planner: `Prepare`
rejects it ("parses into no declared type", V9).

### 5.2 Numbers — PostgreSQL (EXACT for every numeric type)

- Value: the jsonb number as `numeric`, through an IMMUTABLE helper that returns NULL for
  anything but a jsonb number (`cyoda_jsonb_numeric(doc->'a'->'b')`, name the builder's), so
  the expression is total and indexable. Never `->>` text and never float8.
- Operand and bounds: the expansion's `Decimal`, decided by §4.3 against `numeric`'s
  limits, bound as `numeric` text in exponent form. The sub-condition's own op; no `>`→`>=`
  widening.
- Admission per type from §4.2, as IMMUTABLE SQL functions, every bound rendered from the
  SPI's own constants and never as `abs(v) <= max` (the BIG_DECIMAL bounds are asymmetric:
  −2^127/10^18 and (2^127−1)/10^18, `numeric_bucket.go:128-129`):
  - integer types: `v = trunc(v)` and `v BETWEEN floor AND ceiling`;
  - BIG_DECIMAL: `v BETWEEN bd128Min AND bd128Max`;
  - DOUBLE: `v BETWEEN -max AND max` with max `9.99999999999999e292`,
    `scale(trim_scale(v)) <= 292`, and
    significant digits ≤ 15, where significant digits are
    `length(rtrim(ltrim(replace(trim_scale(abs(v))::text, '.', ''), '0'), '0'))`
    (1 for zero);
  - UNBOUND_INTEGER: `v = trunc(v)`; UNBOUND_DECIMAL: true.
  A review probe found 0 mismatches against `AdmitsNumeric` over 20,054 values × 7 types,
  but its set lacked the BIG_DECIMAL minimum, which `abs(v)` wrongly refused; the plugin's
  admission test (§8.4) includes every type's bounds and bounds ±1 ulp of the last digit.
- BETWEEN: the expansion's bounds through §4.3, exclusive or inclusive per op, admission
  over the declared numeric types (`evalBetween`, `eval_leaf.go:586-596`).

Why it is exact: jsonb holds every storable number as `numeric` without loss (V1);
`ParseDecimal` of PostgreSQL's rendering of it is the same decimal and never fails (V3);
so value comparison is identical, and admission rendered from the same constants is
identical (V2).

### 5.3 Numbers — SQLite (SUPERSET)

SQLite compares an INTEGER and a REAL exactly, not after rounding the integer
(`1000000000000010000 = 1.00000000000001e18` is false), `json_type` says `'integer'` for
`9223372036854775808` while `json_extract` returns a REAL, and a stored REAL such as
`9007199254740993.0` reads back as `…992.0`. No comparison over `json_extract` values is
therefore exact for every storable value (V5, V6).

Every numeric leaf on SQLite renders in the REAL domain on both sides, as a widened range:

    json_type(data, '$.p') IN ('integer','real')
      AND CAST(json_extract(data, '$.p') AS REAL) BETWEEN ?lo AND ?hi   -- or one side only

SQLite's text-to-float conversion is not correctly rounded: it reads at most 19 significant
digits, so for literals of 20 or more digits (BIG_INTEGER, UNBOUND_INTEGER, BIG_DECIMAL,
UNBOUND_DECIMAL values, including large ids) it can land one binary64 step away from Go's
`ParseFloat` of the same literal (review probe: 46,593 of 60,000 20-digit near-halfway
literals; stored `{"p":167296.634425856245799}` missed by `EQUALS` with a Go-converted
operand). Two different spellings of one value can also convert differently. So the bounds
are not the operand's float but a margin around it:

- `lo`/`hi` are the operand's float64 moved outward by K = 2 steps (`math.Nextafter`).
  Derivation, from the routine the driver embeds (SQLite 3.54.1 `sqlite3AtoF`, translated
  at `ncruces/go-sqlite3-wasm/v6@v6.5.35401/sqlite3.go:44032`): it keeps 19 or 20
  significant digits and drops the rest toward zero (relative error below 5.5e-19); the
  conversion of the kept digits matched Go's correctly rounded `ParseFloat` on 399,790
  near-halfway literals; 199,922 literals of 20–40 digits were never more than one step
  off. So one step of error, plus one of margin. The plugin states this with the source
  reference. A property test converts the stored side through SQLite itself, over the
  §8.1 corpus and several spellings of each value, and fails if any distance reaches K —
  a driver upgrade that changes the routine is caught;
- the derivation holds only for a written exponent below 100,000 in magnitude: beyond it
  the routine caps the exponent at 10,000, so `0.<100000 zeros>25e100001` (the value 2.5,
  storable, accepted by ingest) reads as `0`. Such a literal is over 99,000 characters
  whenever its value is within float range, so the numeric condition adds
  `OR length(data -> '$.p') > 1000`: a long literal is always a candidate and the re-check
  decides. (A short literal with a huge exponent is ±Inf on both sides, which the clamp
  below handles.);
- `>`/`>=` keep only `lo`, `<`/`<=` only `hi`, EQUALS and BETWEEN both;
- an operand beyond float64 range clamps to ±Inf (decided from the `Decimal`'s exponent,
  never by rendering it as text), and is never NULL;
- `-0` and `0` are equal floats; subnormals compare by value.

Rounding is monotonic, so a stored value the kernel matches converts into the widened
range. This cannot under-select. Admission is left to the re-check.

Measured option: SQLite can call Go. A deterministic SQL function registered on every
connection the plugin opens could compare the stored literal (`data -> '$.p'` returns it
verbatim, V6) with the operand by the kernel's own `Decimal`, making numeric leaves EXACT.
The plugin registers no function today. It is adopted only if the harness shows the exact
plan's gains (native `GROUP BY`, no re-check) outweigh the per-row call cost, and only with a
test that every connection carries the function; otherwise D9 stands.

### 5.4 Strings, characters, booleans

- String: PostgreSQL `jsonb_typeof = 'string' AND (doc->>'p') COLLATE "C" <op> $n` for EQUALS
  too (index match, V13); SQLite `json_type = 'text' AND json_extract(...) <op> ?` (BINARY).
  Byte order equals `strings.Compare` on valid UTF-8 (V7).
- Character: as String plus `char_length(x) = 1` (`eval_leaf.go:533-539`).
- Boolean: EQUALS only (`eqNeResult`); an ordering op on the Boolean family has no
  sub-condition.
- `CONTAINS`, `STARTS_WITH`, `ENDS_WITH` behind the `'string'` gate are EXACT: the kernel
  never stringifies a non-string (`eval_leaf.go:412-420`), and byte and character substring
  tests agree on valid UTF-8 (V8). PostgreSQL `STARTS_WITH` renders as
  `(x) COLLATE "C" ^@ $n`, which an index on `((doc->>'p') COLLATE "C")` serves as a range
  (V13) — but only in a custom plan: in a generic plan of a cached prepared statement the
  range is not derived from the parameter (probed). The planner adds the range itself,
  `x >= $prefix AND x < $successor` under `COLLATE "C"`, which `^@` implies, so exactness is
  unchanged. The successor is computed per code point, not per byte (incrementing a byte
  can yield invalid UTF-8 — `¿`, `п` end in `0xBF` — which PostgreSQL refuses as a
  parameter): increment the last rune, skipping D800–DFFF; a trailing U+10FFFF is dropped
  and the increment carries to the rune before it; a prefix made only of U+10FFFF gets no
  upper bound. UTF-8 byte order is code-point order, so `p ≤ s < succ(p)` holds exactly
  when `s` starts with `p`. Tests include the prefixes `п`, `¿`, U+007F and U+10FFFF. SQLite `ENDS_WITH` renders as
  `(length(?) = 0 OR substr(col, -length(?)) = ?)`.
- BETWEEN on a String field: lexicographic bounds, `COLLATE "C"` on PostgreSQL.

### 5.5 What stays SUPERSET or is not pushed

SQLite numbers (§5.3). Not pushed at all: wildcard paths; a data-field leaf whose expansion
holds a temporal, UUID or TimeUUID condition (the kernel parses the stored string, and no SQL
over its text is a superset worth pushing: `uuid.Parse` accepts spellings SQL equality does
not). The decision reads the expansion, not the declared types, so a
`[ZONED_DATE_TIME, STRING]` field compared with a plain string is a String condition and is
pushed. SQLite's multi-declared comparison leaves (`sqlite/query_planner.go:355`)
become eligible under §5.1, since the kind gate separates families.

### 5.6 Meta fields

- `id`, `state`, `transitionForLatestSave`, `transactionId`: text columns, declared
  `[String]` (`condition_filter.go:425-451`), NOT NULL; the kernel's bridge treats `""` as
  present (`filter_match.go:33-46`). EXACT (V10). On PostgreSQL, EQUALS carries the
  collation of the column's shipped index, so the index stays usable (`entity_id`'s index is
  `COLLATE "C"`, `000011_entities_model_index_all.up.sql:39`; `entities_state_idx` uses the
  default, `000019…up.sql:142`, and `state COLLATE "C" = …` was probed to lose it); equality
  under any deterministic collation is byte equality, so exactness does not depend on it.
  Ordering ops and BETWEEN carry `COLLATE "C"`.
- `creationDate`/`lastUpdateTime`: rendered from the expansion — the temporal
  sub-condition (floored epoch milliseconds `m` and op) for a comparison, the temporal range
  (`tempRanges`, exclusive or inclusive per op) for BETWEEN — never from
  `ParseTemporalMillis(f.Value)` or `f.Values[i]`; this fixes the coarse-operand defect
  (§1) for both shapes. The column is compared raw, without flooring it, as the half-open
  millisecond interval the kernel's floor implies: `< m` is `c < start(m)`, `<= m` is
  `c < start(m+1)`, `>= m` is `c >= start(m)`, `> m` is `c >= start(m+1)`, `= m` is
  `start(m) <= c < start(m+1)`, where `start(m)` is the first instant of millisecond `m`
  (a timestamptz on PostgreSQL, `1000·m` microseconds on SQLite). This is exact and can use an
  index.

### 5.7 A quoted operand on a number or boolean field

A comparison or range operand given as a JSON string does not fit a numeric type or
`BOOLEAN`. When the field declares no other type the operand fits, the condition is refused
with the existing `400 CONDITION_TYPE_MISMATCH`: `EQUALS "42"` on an `INTEGER` field,
`EQUALS "true"` on a `BOOLEAN` field, a BETWEEN with one quoted bound on a number field. The
client sends `42`, `true`.

- One place: `validateSimpleConditionType`
  (`internal/domain/search/condition_type_validate.go:110`), which every surface runs —
  direct and async search, grouped statistics, conditional delete, HTTP and gRPC, and a
  workflow criterion when it is evaluated (there the save fails with `WORKFLOW_FAILED`).
  An `array` clause is checked through the clauses it stands for.
- A field that also declares a type the string fits (`[INTEGER, STRING]`) accepts it as
  before and matches as before: the stored number 42 and the stored string `"42"`. The
  kernel does not change, so the planner still renders both families.
- A number operand on a text field is unchanged.
- This replaces the rule "a JSON number operand and a numeric-looking string operand are
  treated identically" (`docs/cloud-parity/operator-semantics.md` §1). Cloud parses the
  operand's text (`PolymorphicTypeConversions.kt`, `parseToPolymorphicConditions`) and must
  follow.

## 6. Unique-key lookup

### 6.1 When it applies

All of:

- current state outside a transaction on every backend, or inside a transaction on
  PostgreSQL only (§6.4); never at a point in time;
- the filter is one leaf or a top-level AND whose EQUALS leaves on `Source=data` paths cover
  every field of one of the model's unique keys (key fields `$.a.b`, filter paths `a.b`);
- §4.4 returns tokens for each of those leaves.

### 6.2 Rendering

One statement; the EQUALS leaves stay in the WHERE (exact or superset per §5), so the added
conjunct only changes the access path and needs only be a superset of the matches:

    ( NOT EXISTS (<the model row still defines key k with exactly these fields>)
      OR entity_id IN (SELECT entity_id FROM unique_claims
                       WHERE tenant_id = $t AND model_name = $m AND model_version = $v
                         AND key_id = $k AND signature = ANY($sigs)) )

The planner chose `k` from key definitions it read before building the statement. The
`NOT EXISTS` arm makes the conjunct true if those definitions no longer hold when the
statement runs, so a stale read can never narrow the result.

### 6.3 Why claims are a superset of EQUALS matches

Every live entity of a keyed model holds a claim for each key whose fields are present:
keys are set only on an unlocked model (`internal/domain/model/service.go:592`), a model
unlocks only when empty (`spi persistence.go:598-599`, `model/service.go:371`), and a write
whose key value cannot be tokenised is refused (`ErrPartialUniqueKey`). A kernel-equal value
carries one of §4.4's tokens: string equality is byte equality; numeric equality is
`Decimal` equality, which is `big.Rat` equality; boolean equality is identity. The one
exception is a caller breaking D8's rule.

### 6.4 Per backend and inside a transaction

- **PostgreSQL**: claims are written at commit (`commit_claims.go`), so inside a transaction
  they lack its own saves. Add `OR entity_id = ANY($written)`, the ids the transaction wrote
  (`txState.WrittenEntities`, `txstate.go:177-179`). Claims and entities are read in the
  transaction's REPEATABLE READ snapshot, so they agree. Entities it deleted are dropped by
  `NOT deleted`; entities it moved off the value by the kept EQUALS leaves. The builder
  confirms `WrittenEntities` after a savepoint rollback still covers every id whose row the
  transaction changed (a superset is enough).
- **SQLite**: outside a transaction only. Inside one, committed rows are read as of
  `tx.SnapshotTime` (`sqlite/searcher.go:321-322`) while claims hold current holders: a
  value moved by a later commit makes the lookup point at the new holder and miss the
  entity that held it at the snapshot.
- **memory**: outside a transaction only, with the key definitions, the claim map and the
  entities read under one hold of the store's read lock (V12). Inside a transaction the same
  snapshot problem as SQLite applies (`plugins/memory/searcher.go:121`).

### 6.5 Tests

Search by key value returns the holder; after the holder is deleted, nothing; after the value
moves to another entity, the new holder only; on PostgreSQL inside a transaction, the
transaction's own uncommitted holder and not an entity it moved off the value or deleted; on
SQLite and memory inside a transaction where a later commit moved the value, the
snapshot's holder; numeric key `42` found by `42.0` and `4.2e1`; a `[INTEGER, STRING]` key
finds `42` and `"42"`; stored `10e6144` found by `1e6145` (lookup not usable, ordinary path);
an operand of 65+ digits or `1e2000000000` (no error, kernel's answer); composite key fully
covered; partially covered (no lookup, same result).

## 7. Operator indexes

### 7.1 Indexable expressions (PostgreSQL)

`cyoda help crud` states one expression per use, and the planner's SQL contains exactly that
expression where an index can match it:

| field type | expression to index | serves |
|---|---|---|
| String, Character | `((doc->>'p') COLLATE "C")` | EQUALS, ranges, STARTS_WITH, sort |
| numeric | `cyoda_jsonb_numeric(doc->'p')` | EQUALS, ranges |
| numeric | `cyoda_try_float8(doc->>'p')` (the existing sort expression) | sort |
| Boolean | `(doc->'p')` | EQUALS |

Each with the shipped prefix `(tenant_id, model_name, model_version, …) WHERE NOT deleted`;
the prefix order is #749's to settle (§11). Probes: the string index served EQUALS, ranges
and `^@`; the numeric index served ranges and `ORDER BY … LIMIT` (V13, V14).

### 7.2 Doc-once and index use

Index-matchable predicates and ORDER BY keys are applied to the stored column
(`e.stored_doc`), where an index can match them; other document expressions keep reading the
decompressed value. On a scan without an index such a predicate decompresses the document
once more per row it tests. Measure (§9) and choose between:

- always place index-matchable expressions on the stored column; or
- only when a matching index exists (catalog lookup, cached per model and invalidated on
  DDL the builder can detect, or re-read per statement).

Criterion: the harness's scan statements do not regress beyond noise against the #489
numbers, and an operator index is used whenever PostgreSQL's planner would choose it.

The document root is a parameter of rendering, chosen per statement shape, not a name the
fragments hard-code and a regex later classifies:

- current state: index-matchable expressions over the stored column, the rest over the
  decompressed value, both in the entities-level WHERE;
- point in time: unchanged — `docWhere` applies at the outer `latest` level
  (`search_base.go:225-227`, `pitLatest` 78-86), over the decompressed value; the alias `e`
  is not in scope there, and no entities index serves a point-in-time read anyway. Async
  search always runs at a point in time (`internal/domain/search/service.go:1195-1205`), so
  this shape is common;
- grouped aggregate: current state as above; at a point in time
  (`grouped_stats.go:504-509`, the `pit` branches of `groupedMetaQuery` and
  `groupedDocOnceQuery`) as point in time.

`readsDocument` (`\bdoc\b`, `search_base.go:165-168`) does not match `stored_doc`. With the
root a parameter, the meta/doc split is known at rendering and the regex is retired from all
its callers: `entityScanQuery`, `setWhere`'s metaWhere/docWhere split
(`query_planner.go:174,190`), and the grouped query choice (`grouped_stats.go:506`).

### 7.3 SQLite

`cyoda help crud` recommends `json_extract(data, '$.variantId')`; the string and boolean
conjuncts keep that form (V15). A numeric conjunct reads `CAST(json_extract(...) AS REAL)`
(§5.3), which that index does not serve; the help names `CAST(json_extract(data, '$.p') AS
REAL)` for numeric fields.

### 7.4 Guard

Plan tests in each plugin create the documented indexes and assert they are used for EQUALS,
a range, STARTS_WITH and a sort where §7.1 says they serve it — a later rewrite cannot
silently stop index use. They run the statement through the plugin's real execution mode
(pgx's cached prepared statements), and also under `plan_cache_mode = force_generic_plan`,
since PostgreSQL may switch a cached statement to its generic plan.

## 8. Validation of the logic

### 8.1 Boundary corpus

Stored values and operands as raw JSON numbers, not Go literals: `0`, `-0`, `5`, `5.0`,
`5.000000000000000000`, `4.2e1`, `2^53 ± 1`, `2^54 + 3`, `9007199254740993.0`,
`1000000000000010000`, int32 and int64 min/max and ±1 beyond, `9223372036854775808`, `1e308`,
`1.7976931348623157e308`, `1e309`, `1e400`, `-1e400`, `1e-320`, `1e-400`, `-1e-400`,
`1e±20000`, `1e±2000000000`, `-5e-16384`, `-1e-20000`, `0e2000000000` (operands and
BETWEEN bounds only), 15- and 16-significant-digit decimals, 20- to 39-digit decimals and
integers placed near binary64 halfway points in several spellings (`167296.634425856245799`,
`1.67296634425856245799e5`, `167296634425856245799e-15`), `0.1`, every numeric type's
admission bounds and bounds ±1 in the last digit (both BIG_DECIMAL bounds),
`0.<100000 zeros>25e100001` (2.5, which SQLite reads as 0), `10e6144` as a
stored unique key searched by `1e6145`, `"42"` beside `42`, booleans,
non-ASCII and 4-byte UTF-8 strings, empty string, absent field, JSON null; temporal meta
operands `"2024-01-01"`, `"2023"`, and an instant inside a stored millisecond. Every numeric
operand both as a JSON number and as a quoted string; UUID spellings (upper case, braces,
`urn:uuid:`) under `[UUID]`.
Fields declared with each single type and with `[INTEGER, STRING]` and `[LONG, DOUBLE]`.

### 8.2 Verification points (settled by the logic review, PG 18.7 / SQLite 3.54.1)

| V | result | evidence |
|---|---|---|
| V1 jsonb holds storable numbers as `numeric` losslessly | true | 23 corpus values; `1e131071`, `1e-16383` store, beyond is refused |
| V2 admission SQL = `AdmitsNumeric` | true for §5.2's formulation | 20,054 values × 7 types, 0 mismatches |
| V3 `ParseDecimal` never fails on PostgreSQL output | true | plain digits within bounds; no NaN/Inf in jsonb |
| V4 every expansion value binds | false as first drafted | fixed by §4.3 |
| V5 SQLite stored `'real'` under integer types exact | never | fixed by §5.3 |
| V6 SQLite literal text available | true (`data -> '$.p'` verbatim) | basis of §5.3's option |
| V7 `COLLATE "C"`/BINARY = `strings.Compare` | true | 20,000 random UTF-8 pairs |
| V8 substring ops agree | true except SQLite `ENDS_WITH ""` | fixed in §5.4 |
| V9 empty/`[Null]` Declared comparison | rejected by `Prepare` | §5.1 |
| V10 meta text NULL vs `""` | agree; columns NOT NULL | 000019; SQLite 000015 |
| V11 temporal meta | column side true (no store holds an instant before 1970: submit times are raised above it); operand side false | fixed in §5.6 |
| V12 memory claim lookup consistent | outside a transaction under one read lock; not inside | §6.4 |
| V13 string index use | true with `COLLATE "C"`; STARTS_WITH via `^@` | EXPLAIN, 50k rows |
| V14 numeric index use | true for ranges and ORDER BY; stored-column placement required | EXPLAIN |
| V15 SQLite `json_extract` index use | true; not through `CAST` | EXPLAIN QUERY PLAN |

The review ran on Alpine PostgreSQL (musl), where the default collation also sorts bytewise;
it says nothing about glibc or ICU defaults, which is why every string comparison carries
`COLLATE "C"`.

### 8.3 Arguments

- **Family OR is exact**, given exact sub-conditions: the kernel matches iff a sub-condition
  of the stored value's own family matches, and absent/null never matches a binary op; the
  SQL ORs the same sub-conditions behind gates that fail on NULL.
- **Claims are a superset of EQUALS matches** (§6.3), and a stale key read cannot narrow
  (§6.2).
- **The fast path is safe**: only an exact plan takes it; any SUPERSET or residual leaf
  installs the full filter as the residual, as `planQuery` does today
  (`postgres/query_planner.go:154`). `NOT` is never pushed (`dissect`), so no SUPERSET leaf
  is ever inverted into a subset.
- **Aggregate values**: a conditioned grouped aggregate that becomes exact moves from the
  Go tally to native `GROUP BY`. Bucket membership is identical; aggregate values follow the
  native path's existing semantics, which unconditioned and presence-only aggregates already
  take today — no new kind of divergence. The builder confirms the existing parity
  tolerance covers SUM/AVG/MIN/MAX under a condition.
- **Not verified**: whether schema collapse (e.g. `[LONG, DOUBLE]` to DOUBLE) can leave a
  stored value its declared type does not admit. Admission is rendered regardless, so the
  answer does not change the SQL.

### 8.4 Differential tests

- Per plugin, the soundness property test (`postgres/soundness_property_test.go:184`,
  `sqlite/soundness_property_test.go:312`) runs the shared corpus (§8.5) and asserts, per
  leaf and per plan: SQL ⊇ kernel always; SQL = kernel for every plan classified exact; the
  full search = kernel.
- A fuzz test generates leaves (op, declared set, operand) over the corpus and checks the
  same three properties.
- An admission test compares §5.2's SQL functions with `AdmitsNumeric` over a fuzzed set.

### 8.5 Bug regressions and test consolidation

The defects of §1 item 2 are bugs in shipped behaviour. The existing tests could not see
them: the soundness corpora hold numbers from −50 to 300 only, declare them `Double` only
(`code` apart), take no coarse temporal operand, and check `ENDS_WITH` with one non-empty
suffix.

**Every defect has a named regression test**, at two levels, each shown failing on the
current planners for the defect's own reason before the fix:

| defect | backend |
|---|---|
| operand above float8 range (`< 1e400`) binds as NULL | PostgreSQL, SQLite |
| stored value above float8 range invisible | PostgreSQL |
| large whole number dropped by a fractional operand | SQLite |
| INTEGER/REAL comparison not float-rounded (`9007199254740993.0` under `[LONG]`) | SQLite |
| 20-or-more-digit literal read one step away from Go | SQLite |
| long literal with a huge written exponent read as `0` | SQLite |
| coarse temporal meta operand bound as `0`, comparison and BETWEEN | PostgreSQL, SQLite |
| `ENDS_WITH ""` matches nothing | SQLite |
| quoted number compared as text on a `[INTEGER, STRING]` field (`EQUALS "42.0"`) | PostgreSQL |
| another spelling of a UUID dropped (not reachable over the API) | PostgreSQL, SQLite |

- unit: a planner test asserts the SQL and bound arguments of that leaf;
- differential: a corpus case asserts the candidate set and the search result against the
  kernel on the real database. A pushed predicate hides a missing row from the re-check, so
  the candidate set is asserted on its own, before the re-check.

If a row of the table turns out not to fail on one of the named backends, the table is
corrected; no test is kept for a defect that did not exist.

**One corpus.** The corpus, the leaf builders, the kernel oracle and the three assertions of
§8.4 exist once, exported from the SPI's `spitest`, parameterised by the backend's store and
an optional function that returns the candidate ids before the re-check. Both plugins and
Cassandra call it. The two plugin copies (corpus, builders, oracle) are deleted.

**Clean-up of the planner tests**, in both plugins:

- `FuzzQueryPlanner` (SQLite only) asserts no soundness: its consistency check and
  `verifyResidualOps` have empty bodies. The differential fuzz test of §8.4 replaces it and
  runs on both backends.
- The `_KNOWNBUG` tests pin bugs that are fixed. Their cases become corpus cases; the tests
  go.
- The split (§4.1) is tested once, in the SPI; the plugins' copies of those tests (AND/OR/NOT
  splitting, empty groups, residual presence, match-all, wildcards) go with the copies of the
  code.
- One test per operator and operand kind (`…_JSONNumberOperand`, `…_ComparisonOps_*`,
  `…_Between_*`, the temporal meta family) becomes one table per plugin: leaf → SQL,
  arguments, class. 35 test names exist in both plugins' `query_planner_test.go`; after this
  the only planner tests a plugin holds are about its own SQL.
- Where a test asserts that SQL is *correct*, the assertion moves to the corpus; the unit
  tables assert only what SQL a plugin renders and how it classifies it.
- `Task N` markers and comments that tell the history of a past bug are removed from the
  test files touched.

**Nothing is lost in the move.** Each removed test is mapped to the table row or corpus case
that replaces it, in the commit that removes it. After the consolidation, each defect of the
table above is put back into the planner, one at a time, and the suite must fail each time;
so must it for a widened op classified EXACT, a dropped kind gate, and a `NOT` pushed over a
SUPERSET leaf.

## 9. Measurement

First, separately: rebase `perf/harness` onto 0ef63554, make its generator write the
metadata columns, drop its `state_coalesce_index` overlay, fix its two known defects
(handoff `HANDOFF.md` §4), and re-take the baseline (tiers M and L, single tenant). Then on
the same harness:

- `search_ref` with the claim lookup (direct search only: async search runs at a point in
  time and never uses it);
- `search_customer_order_by_amount` with and without the documented operator indexes;
- `iterate_priority_gte_4` and a conditioned grouped aggregate, residual vs exact;
- every scan statement of the #489 table, for the §7.2 choice;
- SQLite: the §5.3 option against the REAL-domain superset;
- write statements, to confirm no change.

## 10. Errors and coverage

No new error codes and no API shape change. One condition that was accepted is now refused
(§5.7, existing code `CONDITION_TYPE_MISMATCH`). The other behaviour changes are bug fixes
(§1.2: rows previously lost are returned) and performance. The other codes these paths raise
(`INVALID_CONDITION`, `INVALID_FIELD_PATH`, `SEARCH_RESULT_LIMIT`,
`GROUP_CARDINALITY_EXCEEDED`) keep their conditions; §4.3 keeps operands beyond `numeric` from
becoming a 500.

| scenario | unit (planner) | plugin differential | e2e (PG) | parity (all) | gRPC |
|---|---|---|---|---|---|
| `amount < 1e400` returns all | ✓ | ✓ | ✓ | ✓ | — |
| stored `1e400` found by `> 100` | ✓ | ✓ | ✓ | ✓ | — |
| operand `1e2000000000` / `1e-20000`: kernel's answer, no error | ✓ | ✓ | ✓ | ✓ | — |
| SQLite `n > 18014398509481986.5`, `[LONG]` `9007199254740993.0`, 20+-digit near-halfway literals | ✓ | ✓ | — | ✓ | — |
| BIG_DECIMAL minimum found by EQUALS and `< 1e400` (PG exact path) | ✓ | ✓ | — | ✓ | — |
| BETWEEN with bound `0e2000000000`; `> -5e-16384` keeps `0` | ✓ | ✓ | ✓ | ✓ | — |
| `creationDate < "2024-01-01"` | ✓ | ✓ | ✓ | ✓ | — |
| SQLite `ENDS_WITH ""` | ✓ | ✓ | — | ✓ | — |
| quoted number or boolean on a field of that type: `400 CONDITION_TYPE_MISMATCH` on direct, async, grouped statistics, conditional delete; `WORKFLOW_FAILED` for a criterion | ✓ (validator) | — | ✓ | ✓ | ✓ |
| quoted number on `[INTEGER, STRING]`: matches number and string | ✓ | ✓ | — | ✓ | — |
| UUID spellings under `[UUID]` (API cannot reach it) | ✓ | ✓ | — | — | — |
| exact plan: no re-check, LIMIT probe, bounded-or-fail unchanged | ✓ | ✓ | ✓ | ✓ | — |
| conditioned grouped aggregate runs native GROUP BY, same buckets | ✓ | ✓ | ✓ | ✓ | — |
| polymorphic `[INTEGER, STRING]` EQUALS | ✓ | ✓ | — | ✓ (exists) | — |
| unique-key lookup §6.5 | ✓ | ✓ | ✓ | ✓ | — |
| operator index used per §7.1 | — | plan test | — | — | — |

gRPC: the refusal of §5.7 gets one test on the search door. For the rest, search and grouped
stats reach the same `SearchService` and store calls as HTTP and no envelope changes, so no
new gRPC test (waiver).

## 11. Documentation and follow-ups

- `cyoda help crud`: index guidance per §7.1 and §7.3; `cyoda help search`: results are
  identical on every backend (instead of "the kernel is authoritative for every match
  decision"); `cyoda help models`: an EQUALS search covering a whole unique key is served by
  the key.
- `cyoda help models` (LIFECYCLE, and the unlock and unique-keys operations) states clearly,
  for operators: stop all writes to a model before unlocking it or changing its unique keys;
  the system does not protect against doing this while a transaction is saving entities of
  the model; and what follows if it happens (D8): a duplicate key value can be accepted, and
  a search by the key can miss the entity, until that entity is next saved.
- `docs/cloud-parity/operator-semantics.md` §7: numeric leaves are no longer described as
  superset-by-design on PostgreSQL.
- §5.7: `cyoda help predicates`, `search`, `errors` and `errors.CONDITION_TYPE_MISMATCH`, `docs/cloud-parity/operator-semantics.md`
  §1, `CHANGELOG` under Breaking, and a Cloud ticket.
- SPI comments and contract (§4.5).
- Cassandra issue: unique-key lookup; adopt `spi.Prepare` and the new conformance cases;
  two unverified observations — its scan limit `CYODA_CASSANDRA_SEARCH_SCAN_LIMIT`
  contradicts `cyoda help search`, and a point-in-time full scan may drop entities deleted
  after the instant (`search_adapters.go:356-358`).
- #749 decides the index prefix order; §7.1 follows it.

## 12. Left to the builder

SQL helper names; admission as one function per type or one with
a type argument; the §7.2 placement and the §5.3 option, by measurement; the split into PRs
(the harness rebase is independent and goes first; the bug fixes of §1 item 2 and their tests
come before the exact plans, the key lookup and the index work that build on them).
