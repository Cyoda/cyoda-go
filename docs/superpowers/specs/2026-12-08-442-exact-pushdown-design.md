# Exact search pushdown, operator indexes and unique-key lookup — design

Issues: #442 (tighten pushed leaves toward EXACT), #553 (the SQL pre-filter drops rows the
kernel matches). Milestone v0.10.0. Branch `feat/442-exact-pushdown` from release/v0.10.0
0ef63554.

## 1. Intent

A field search on PostgreSQL or SQLite does only the work its indexes allow, and returns
exactly the rows the kernel would return — never fewer.

Three things stand in the way today:

1. Every pushed comparison is a *sound superset* (only `IS_NULL`/`NOT_NULL` are exact,
   `plugins/postgres/query_planner.go:58-60`, `plugins/sqlite/query_planner.go:46-48`).
   One such leaf makes the whole filter the residual (`postgres/query_planner.go:151-158`):
   Go re-checks every candidate, Search pushes no `LIMIT`, and a grouped aggregate with a
   condition streams every candidate into a Go tally instead of running SQL `GROUP BY`
   (`postgres/grouped_stats.go:394-399`, `sqlite/grouped_stats.go:251-256`). Baseline at tier
   L (handoff `perf-baseline/BASELINE.md` §3): `iterate_priority_gte_4` returns 40% of the
   model to Go, 5.6 s for the call.
2. The superset rule is broken for numbers (#553, open, high severity). The planners bind the
   raw operand: PostgreSQL as float8 through `cyoda_try_float8`, SQLite as int64/float64
   (`postgres/query_planner.go:602-615`, `sqlite/query_planner.go:519-536`). An operand above
   float8 range binds as NULL and the search returns nothing; a stored value above float8
   range is invisible on PostgreSQL; on SQLite a large whole number can be dropped by a
   fractional operand.
3. No index serves a data-field condition out of the box, and the operator indexes that
   `cyoda help crud` recommends (`cmd/cyoda/help/content/crud.md:561-580`) are no longer used
   on PostgreSQL since #489: the filter reads the document through the lateral
   `jsonb_concat(e.stored_doc, '{}')` (`postgres/search_base.go:204-215`), and a predicate on
   that value cannot match an index on `entities.doc`. Probed on PG 18 (50k rows): the same
   `doc->>'ref' = 'R77'` is an Index Scan on the base column and a Seq Scan + Function Scan
   filter in the doc-once form; written against `e.stored_doc` inside the doc-once form it
   is an Index Scan again.

A search on a unique-key value is the extreme case: `unique_claims` already holds the answer
keyed by value (`postgres/migrations/000003_unique_claims.up.sql`, UNIQUE (tenant_id,
model_name, model_version, key_id, signature)), but Search reads the whole model (baseline:
`search_ref`, 585,729 buffers at tier L for one row). A probe joining through
`unique_claims_uq` read 7 buffers.

## 2. Decisions taken with Paul

- **D1 — PostgreSQL indexes are the operator's.** cyoda-go creates no automatic index on
  data fields. Its job is to make sure the indexes an operator adds are used, and to say in
  `cyoda help` which expression to index for each field type.
- **D2 — no new rejections.** An operand beyond a type's range keeps the meaning the kernel
  already gives it (Cloud's semantics, `cyoda-go-spi/numeric_bucket.go:135-199`): beyond the
  range, `<` becomes "the field is present" and `>` matches nothing; EQUALS against an
  operand too precise for `DOUBLE` matches nothing; on integer types `n > 12.5` is `n >= 13`.
- **D3 — the SQL is built from the kernel's own per-type rewrite**, never from the raw
  operand. The type rules (range, admission, rounding, folding, dropped EQUALS) are defined
  once, in the SPI, and every SQL backend renders them. Re-deriving them per planner is the
  root cause of #553.
- **D4 — exact only where provable.** A leaf is EXACT only when the design below proves its
  SQL equal to the kernel for every stored value, and a differential test checks it. Every
  other pushed leaf stays a sound superset with the full kernel re-check.
- **D5 — measure first.** No performance claim without the harness on the agreed profile
  (one tenant, 2–10 KB documents, PG 18 on disk). The harness is brought onto the #489
  layout before any measurement (§9).
- **D6 — unique-key lookup on every in-tree backend**, under the conditions in §6.
- Out of scope: automatic indexes; point-in-time search (#751); the Cassandra plugin (an
  issue is filed, §11).

## 3. Terms

- **Kernel**: `spi.Prepare` / `PreparedFilter.Match` and `spi.EvalLeaf`
  (`cyoda-go-spi/eval_leaf.go`). It is the definition of a match.
- **Expansion**: the kernel's once-per-query rewrite of one leaf against the field's declared
  types (`ExpandLeaf`, `eval_leaf.go:186-227`): numeric sub-conditions
  (`NumericSubCondition{Type, Value, Op, NotNull}`), temporal sub-conditions, and "other"
  conditions (String, Character, Boolean, UUID, TimeUUID); for ranges, precise bounds.
- **Family**: the JSON kind of a stored value — number, string, boolean. In `evalCompare`
  (`eval_leaf.go:469-565`) only the sub-conditions of the stored value's own family take
  part; absent or JSON null is a non-match for every binary operator.
- **EXACT leaf**: its SQL selects a row if and only if the kernel matches it.
- **SUPERSET leaf**: its SQL selects every row the kernel matches, and maybe more.
- **Exact plan**: no residual and every pushed leaf EXACT. Only an exact plan skips the
  re-check, pushes Search's `LIMIT limit+1` and runs native `GROUP BY`.

## 4. SPI changes

### 4.1 A read-only view of a leaf's expansion

`PreparedFilter` keeps each leaf's `Expansion` private (`prepared_filter.go`). Add an
exported, read-only view that a planner can walk alongside the `Filter` it plans:

- per leaf: the operator family (unary / compare / between / string op), and
- for a compare leaf: the numeric sub-conditions (type, value as `Decimal`, op, NotNull),
  the temporal sub-conditions, the other-type conditions (type, parsed value);
- for a between leaf: numeric types and `Decimal` bounds, temporal ranges, string bounds;
- whether the expansion is *void* for a family (no sub-condition), which for a positive
  operator means "no row of that family matches".

The view exposes values only; it adds no evaluation. Its shape is the builder's call, under
two rules: a planner can reach the view of the leaf it is rendering without re-preparing,
and the view cannot be mutated.

### 4.2 Numeric admission as data

`AdmitsNumeric` (`numeric_admit.go:32`) gates every numeric candidate. A planner needs its
rule per type as data it can render: for each numeric `DataType`, whether wholeness is
required, the inclusive magnitude bounds, and for `DOUBLE` the precision rule
(≤ 15 significant digits and scale ≤ 292 after stripping trailing zeros,
`isDoubleBucketPrecise`). Export the bounds and rule kind; `AdmitsNumeric` stays the single
Go definition and is built from the same constants.

### 4.3 Claim signatures for an EQUALS leaf

Add a helper beside `ComputeClaims` (`unique_signature.go`) that returns, for an EQUALS
leaf's expansion, the set of value tokens a stored value equal under the kernel can carry:
`s{len}:{v}` for a String or Character condition, `b:true|b:false` for Boolean,
`n:{big.Rat}` for each numeric sub-condition with Op EQUALS. It returns "not usable" when
the expansion has a temporal, UUID or TimeUUID condition, or any numeric sub-condition that
is not EQUALS. A composite key's signature is the product of its fields' token sets, joined
as `computeOneClaim` joins them. The token encoding then lives in one file.

### 4.4 Contract text

`doc.go:120-123` says a planner pushes what it can because "the kernel re-checks every
candidate". Restate the contract: a pushed leaf is EXACT or SUPERSET; a backend may skip
the re-check only for an exact plan; a pushed predicate never under-selects.

### 4.5 Conformance (spitest)

Add search cases every backend (Cassandra included) inherits:

- the #553 boundary corpus as stored values and operands (§8.1), each answer compared with
  the kernel run in-process over the same documents;
- unique-key search cases (§6.5).

SPI release mechanics: mid-milestone, no tag — PR into SPI `main`, cyoda-go pseudo-pins it.

## 5. Planner design (PostgreSQL and SQLite)

### 5.1 Rendering rule

For each pushed leaf the planner renders the *expansion*, not `f.Value`:

    leaf SQL = OR over families F present in the expansion:
                 (kind-gate(F) AND family-condition(F))

- kind-gate: PostgreSQL `jsonb_typeof(doc->…) = 'number'|'string'|'boolean'`; SQLite
  `json_type(data, '$.p') IN ('integer','real')` / `= 'text'` / `IN ('true','false')`.
  Meta columns are typed and need none.
- family-condition: the family's sub-conditions joined with OR, each rendered from its own
  type, op and value (§5.2–5.4).
- A void family contributes nothing. A leaf whose every family is void is `FALSE`.
- A sub-condition with `NotNull` renders as kind-gate AND admission(type) — "a present
  number of an assignable type" (`eval_leaf.go:492-494`).

Operator polarity (`isNegativeOp`) does not arise: `NOT_EQUAL`, `LIKE` and the negated or
case-insensitive string ops are not pushed and stay residual-only
(`postgres/query_planner.go:396-406`).

### 5.2 Numbers — PostgreSQL (EXACT for every numeric type)

- Value: the jsonb number read as `numeric`, through an IMMUTABLE helper that returns NULL
  for anything but a jsonb number (e.g. `cyoda_jsonb_numeric(doc->'a'->'b')`), so the
  expression is total and indexable. Never `->>` text and never float8.
- Operand: the sub-condition's `Decimal`, bound as `numeric` text. Comparison is exact
  decimal comparison, with the sub-condition's op (no `>`→`>=` widening).
- Admission: rendered per type from §4.2 — wholeness `v = trunc(v)`; inclusive bounds; for
  `DOUBLE` the significant-digit and scale rule on `trim_scale(v)`. One SQL function per
  rule, IMMUTABLE, so a plan reads `cyoda_admits_double(v)` rather than a long expression.
- `BETWEEN`/`BETWEEN_INCLUSIVE`: bounds are the expansion's precise `Decimal`s
  (`expandBetween`, no rounding); exclusive or inclusive per op; admission over the declared
  numeric types (`evalBetween`, `eval_leaf.go:586-596`).

Soundness argument to verify (§8.2, V1–V3): PostgreSQL `numeric` holds every number a jsonb
document can hold, exactly; the kernel's `ParseDecimal` of the same value gives the same
decimal; therefore value comparison is identical, and admission rendered from the same
constants is identical.

### 5.3 Numbers — SQLite (EXACT for INTEGER, LONG, DOUBLE; SUPERSET for the rest)

SQLite reads a JSON number as int64 or float64. A leaf is EXACT only when both sides are
read without loss:

- INTEGER / LONG fields: the expansion's operand is a folded whole number inside the type's
  range (`foldToInt`), so it binds as int64 exactly. The stored value is exact when
  `json_type` is `'integer'`. A stored `'real'` (e.g. `5.0`) is whole only if it is a whole
  float; its exactness needs the proof in V5. Until V5 holds, the leaf renders
  `json_type = 'integer' AND …` as the exact part and keeps `'real'` rows as candidates
  (SUPERSET).
- DOUBLE fields: admitted values have ≤ 15 significant digits (`numeric_admit.go:20-29`),
  and the expansion rounds the operand into that set; a decimal of ≤ 15 significant digits
  round-trips uniquely through binary64, so float comparison preserves order and equality
  between two such values. The stored side is exact only when the stored literal itself has
  ≤ 15 significant digits; SQLite must be able to tell (V6). If it cannot, DOUBLE stays
  SUPERSET on SQLite.
- UNBOUND_INTEGER, UNBOUND_DECIMAL, BIG_INTEGER, BIG_DECIMAL: SUPERSET. The rendered
  predicate must never drop a row SQLite cannot read exactly: a stored or operand value
  outside int64/float64 is a candidate (`… IS NULL OR …`-style guard or a clamp in the safe
  direction), never a NULL comparison.
- An operand outside what SQLite can bind exactly (after the kernel rewrite only possible
  for the four types above) is never bound as NULL: the bound is widened in the safe
  direction or the leaf goes residual (#553 defect 1).

### 5.4 Strings, characters, booleans

- String (single family): PostgreSQL `jsonb_typeof = 'string' AND (doc->>'p') COLLATE "C"
  <op> $n`; SQLite `json_type = 'text' AND json_extract(...) <op> ?` (BINARY). Byte order
  equals Go `strings.Compare` for valid UTF-8 (V7).
- Character: as String plus `char_length(x) = 1` (`eval_leaf.go:533-539`).
- Boolean: EQUALS only (`eqNeResult`); ordering ops on a Boolean family are void.
- `CONTAINS`, `STARTS_WITH`, `ENDS_WITH`: kind-gate `'string'` makes them EXACT — the kernel
  never stringifies a non-string (`eval_leaf.go:412-420`) and substring tests on valid
  UTF-8 agree by bytes and by characters (V8).
- `BETWEEN` on a String field: lexicographic bounds, `COLLATE "C"` on PostgreSQL.

### 5.5 What stays SUPERSET everywhere

Temporal data fields (already residual-only, `postgres/query_planner.go:317-319`); any leaf
whose declared types include a temporal, UUID or TimeUUID type (the kernel parses stored
strings, `uuid.Parse` accepts spellings SQL equality does not); wildcard paths; a leaf with
empty `Declared` (the kernel treats it as no type; it is rendered `FALSE` for a comparison
only if V9 confirms `condition_filter.go:71-105`, otherwise SUPERSET). SQLite's
multi-declared comparison leaves (`sqlite/query_planner.go:355`) become eligible under §5.1,
since the kind gate separates families.

### 5.6 Meta fields

`id`, `state`, `transitionForLatestSave`, `transactionId` are text columns compared as
`[String]` (`condition_filter.go:425-451`); EXACT with `COLLATE "C"` for ordering ops. The
kernel bridges meta values through `json.Marshal` (`filter_match.go:33-46`), so an empty
string is a present value — the same as a non-NULL `''` column (V10).
`creationDate`/`lastUpdateTime`: the kernel compares floored epoch milliseconds of
`[ZonedDateTime]`; the column comparison `floor(extract(epoch from col) * 1000)` with the
strict operator is EXACT if V11 holds; otherwise SUPERSET as today.

## 6. Unique-key lookup

### 6.1 When it applies

All of:

- current-state search or iterate (no point in time: claims hold current holders only);
- the filter is one leaf or a top-level AND whose EQUALS leaves on `Source=data` paths cover
  every field of one of the model's unique keys (key fields are `$.a.b`, filter paths `a.b`);
- §4.3 returns tokens for each of those leaves.

### 6.2 Rendering

An extra conjunct that only changes the access path — the EQUALS leaves stay in the WHERE
(exact or superset as §5 decides):

    entity_id IN (SELECT entity_id FROM unique_claims
                  WHERE tenant_id = $t AND model_name = $m AND model_version = $v
                    AND key_id = $k AND signature = ANY($sigs))

Because the EQUALS leaves are kept, the conjunct needs only to be a superset of the matches
(§8.3). It never decides a match on its own.

### 6.3 Key definitions

The key definitions are read from the store's own model row, in the same snapshot as the
claims — one statement, or the same transaction. A cached definition is not safe: keys
change while the model is unlocked and empty, and a stale key would look up a key that no
longer has claims and under-select. (`spi.UniqueKey`: "No caller passes unique-key
definitions.")

### 6.4 Per backend and inside a transaction

- **PostgreSQL**: claims are written at commit (`commit_claims.go`), so inside a
  transaction they lack the transaction's own saves. Add `OR entity_id = ANY($written)`, the
  ids the transaction wrote (`txState.WrittenEntities`, `txstate.go:177-179`); claims and
  entities are read in the transaction's REPEATABLE READ snapshot, so they agree. Entities
  the transaction deleted are dropped by `NOT deleted`; entities it moved off the value are
  dropped by the kept EQUALS leaves.
- **SQLite**: the committed query takes the conjunct; buffered writes are matched by the
  existing overlay (`searcher.go:305-445`). One statement, one snapshot.
- **memory**: the claim map reflects the latest commit while an in-transaction search reads
  at `tx.SnapshotTime` (`plugins/memory/searcher.go:121`); a lookup there can miss an entity
  whose value changed after the snapshot. Use the claim map only when the read of the map
  and the read of the entities are one consistent view (V12); otherwise memory scans as
  today.

### 6.5 Tests

Search by key value returns the holder; after the holder is deleted, nothing; after the
value moves to another entity, the new holder only; inside a transaction, the transaction's
own uncommitted holder, and not an entity it moved off the value or deleted; numeric key
`42` found by operand `42.0` and `4.2e1`; a `[INTEGER, STRING]` key finds both `42` and
`"42"`; composite key fully covered; partially covered (no lookup, same result).

## 7. Operator indexes (PostgreSQL)

### 7.1 Indexable expressions

`cyoda help crud` states one expression per field type, and the planner's SQL contains
exactly that expression in an index-usable position:

| field type | expression to index | serves |
|---|---|---|
| String, Character | `((doc->>'p') COLLATE "C")` | EQUALS, ranges, sort, STARTS_WITH (V13) |
| numeric | `cyoda_jsonb_numeric(doc->'p')` | EQUALS, ranges, sort (V14) |
| Boolean | `(doc->'p')` | EQUALS |

Each with the shipped prefix `(tenant_id, model_name, model_version, …) WHERE NOT deleted`
(the prefix order is #749's to settle; §11).

### 7.2 Doc-once and index use

The planner applies an indexable predicate to the stored column (`e.stored_doc`), below the
doc-once lateral, so an index matches it; other document expressions keep reading the
decompressed value. On a scan without an index, that predicate decompresses the document
for its own expression once more per row it tests. Measure (§9) and choose between:

- always place the indexable conjunct on the stored column; or
- place it there only when a matching index exists (catalog lookup, cached per model).

Criterion: the harness's scan statements may not regress beyond noise against the #489
numbers; an operator index must be used whenever PostgreSQL's planner would choose it.

### 7.3 SQLite

`cyoda help crud` recommends `json_extract(data, '$.variantId')`. The planner's comparison
conjunct must keep that exact expression form (V15).

### 7.4 Guard

Plan tests in each plugin create the documented index and assert it is used for EQUALS,
a range and a sort on each type — a later rewrite cannot silently stop index use.

## 8. Validation of the logic

The reviewer validates every statement in this section against the code and, where a probe
is named, by running it in a throwaway container or in-memory database.

### 8.1 Boundary corpus

Stored values and operands, each as raw JSON numbers, not Go literals: `0`, `-0`, `5`,
`5.0`, `5.000000000000000000`, `4.2e1`, `2^53 ± 1`, `2^54 + 3`, int32 and int64 min/max and
±1 beyond, `1e308`, `1.7976931348623157e308`, `1e309`, `1e400`, `-1e400`, `1e-320`,
`1e-400`, `-1e-400`, 15- and 16-significant-digit decimals, `0.1`, values at DOUBLE's and
BIG_DECIMAL's admission bounds, a string `"42"` beside a number `42`, booleans, non-ASCII and
4-byte UTF-8 strings, empty string, absent field, JSON null. Fields declared with each single
type and with `[INTEGER, STRING]`, `[LONG, DOUBLE]`.

### 8.2 Verification points (each settled with evidence before planning)

- **V1** jsonb stores every number cyoda-go accepts on PostgreSQL as `numeric` without loss,
  and `(doc->'p')::numeric` equals `ParseDecimal` of the kernel's view of the same value.
- **V2** The admission SQL equals `AdmitsNumeric` on the corpus and on a fuzzed set, per
  type, including DOUBLE's stripped precision on whole numbers with trailing zeros (1000 →
  precision 1) and scale ≤ 292.
- **V3** `ParseDecimal` cannot fail on a value PostgreSQL returns (`evalCompare` fails
  closed on it, `eval_leaf.go:472-480`); if it can, those values are rendered non-matching.
- **V4** Every sub-condition the expansion can emit (rounded DOUBLE, folded integer,
  NotNull, void) is covered by §5.1–5.3.
- **V5** SQLite: a stored `'real'` under an INTEGER/LONG field — when is it exact?
- **V6** SQLite: can the planner tell a stored literal's significant digits (JSONB keeps the
  number's text)? Decides DOUBLE exactness on SQLite.
- **V7** `COLLATE "C"` on a UTF8 database and SQLite BINARY order equal `strings.Compare`.
- **V8** `strpos`/`substr`/`right` and SQLite `instr`/`substr` agree with
  `strings.Contains/HasPrefix/HasSuffix` on valid UTF-8, including combining marks.
- **V9** What the kernel does with an empty `Declared` comparison leaf.
- **V10** Meta text columns: NULL vs `''` agree with the kernel's bridge.
- **V11** `creationDate`/`lastUpdateTime`: column epoch-ms equals the kernel's millis for
  the same instant (microsecond values, negative epochs).
- **V12** memory: is a claim-map lookup consistent with the view an in-transaction or
  non-transactional search reads?
- **V13–V15** The index expressions in §7 are chosen by PostgreSQL/SQLite for the rendered
  predicates (EXPLAIN on a populated table).

### 8.3 Arguments to attack

- **Family OR is exact.** The kernel matches iff some sub-condition of the stored value's
  own family matches (`evalCompare`), and absent/null never matches a binary op. The SQL
  ORs the same sub-conditions, each behind its family's kind gate, and a NULL extraction
  fails every gate. So the two agree — given each sub-condition's SQL is exact.
- **Claims are a superset of EQUALS matches.** Every live committed entity of a keyed model
  holds a claim for each key whose fields are present: keys are set only on an unlocked
  model (`internal/domain/model/service.go:592`), a model is unlocked only when empty
  (`spi persistence.go:598-599`), and a write whose key value cannot be tokenised is refused
  (`ErrPartialUniqueKey`). A kernel-equal value carries one of the tokens §4.3 returns:
  string equality is byte equality; numeric equality is `Decimal` equality, which is
  `big.Rat` equality; boolean equality is identity. Inside a transaction the written ids
  cover what the claims miss (§6.4).
- **The fast path is safe.** It runs only on an exact plan; any SUPERSET or residual leaf
  installs the full filter as the residual, as today.

### 8.4 Differential tests

- Per plugin, the soundness property test (`postgres/soundness_property_test.go:184`,
  `sqlite/soundness_property_test.go:312`) gains the §8.1 corpus and asserts, per leaf and
  per plan: SQL ⊇ kernel for every plan; SQL = kernel for every plan classified exact.
- A fuzz test generates leaves (random op, declared set, operand) over the corpus and
  checks the same two properties.
- RED is proven per backend shape before each GREEN (`feedback_conformance_case_vacuity`):
  the #553 cases fail on the current planners.

## 9. Measurement

Before design-dependent work: rebase `perf/harness` onto 0ef63554, make its generator write
the metadata columns, drop its `state_coalesce_index` overlay, fix its two known defects,
and re-take the baseline (tier M and L, single tenant). Then measure, on the same harness:

- `search_ref` with the claim lookup;
- `search_customer_order_by_amount` with and without the documented operator index;
- `iterate_priority_gte_4` and a conditioned grouped aggregate, residual vs exact;
- every scan statement of the #489 table, for the §7.2 choice;
- write statements, to confirm no change.

## 10. Errors and coverage

No new error codes, no API shape change, no changed status. Behaviour changes are bug fixes
(#553: rows previously lost are returned) and performance. Existing codes these paths raise
(`INVALID_CONDITION`, `INVALID_FIELD_PATH`, `CONDITION_TYPE_MISMATCH`, `SEARCH_RESULT_LIMIT`,
`GROUP_CARDINALITY_EXCEEDED`) keep their conditions.

| scenario | unit (planner) | plugin differential | e2e (PG) | parity (all) | gRPC |
|---|---|---|---|---|---|
| #553 defect 1: `amount < 1e400` returns all | ✓ | ✓ | ✓ | ✓ | — (same service path) |
| #553 defect 2: stored `1e400` found by `> 100` | ✓ | ✓ | ✓ | ✓ | — |
| #553 defect 3: `n > 18014398509481986.5` (SQLite) | ✓ | ✓ | — | ✓ | — |
| exact plan: no re-check, LIMIT probe, bounded-or-fail unchanged | ✓ | ✓ | ✓ | ✓ | — |
| conditioned grouped aggregate runs native GROUP BY, same buckets | ✓ | ✓ | ✓ | ✓ | — |
| polymorphic `[INTEGER, STRING]` EQUALS | ✓ | ✓ | — | ✓ (exists) | — |
| unique-key lookup cases §6.5 | ✓ | ✓ | ✓ | ✓ | — |
| operator index used (EQUALS, range, sort per type) | — | plan test | — | — | — |

gRPC: search and grouped stats reach the same `SearchService` and store calls as HTTP; no
gRPC envelope changes. Waiver: no new gRPC test (no error class changes).

## 11. Documentation and follow-ups

- `cyoda help crud` index guidance per type (§7.1) for PostgreSQL and SQLite; `cyoda help
  search` states that results are identical on every backend rather than that "the kernel is
  authoritative for every match decision"; `cyoda help models` may say that an EQUALS search
  on a whole unique key is served by the key.
- `docs/cloud-parity/operator-semantics.md` §7: numeric leaves are no longer described as
  superset-by-design.
- SPI `doc.go` contract (§4.4).
- Cassandra issue: unique-key lookup; adopt `spi.Prepare` and the new conformance cases;
  plus two unverified observations from this research — its scan limit
  `CYODA_CASSANDRA_SEARCH_SCAN_LIMIT` contradicts `cyoda help search`, and a point-in-time
  full scan may drop entities deleted after the instant (`search_adapters.go:356-358`).
- #749 decides the index prefix order; §7.1's prefix follows it.

## 12. Left to the builder

The view's Go shape (§4.1); SQL helper names; whether admission is one function per type or
one with a type argument; the §7.2 placement, by measurement; the split into PRs (the
harness rebase is independent and goes first).
