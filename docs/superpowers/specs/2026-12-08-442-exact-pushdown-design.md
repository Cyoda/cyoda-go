# Exact search pushdown, operator indexes and unique-key lookup — design

Issues: #442 (tighten pushed leaves toward EXACT), #553 (the SQL pre-filter drops rows the
kernel matches). Milestone v0.10.0. Branch `feat/442-exact-pushdown` from release/v0.10.0
0ef63554.

## 1. Intent

A field search on PostgreSQL or SQLite does only the work its indexes allow, and returns
exactly the rows the kernel would return — never fewer.

Seven things stand in the way today:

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
   - a quoted number: the planners compared `"42"` with a stored number as text. Typed
     values since refuse such an operand (400 `CONDITION_TYPE_MISMATCH`), so the case is
     closed by refusal, not by pushdown;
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
5. A condition on a date or time field in entity data is never pushed
   (`postgres/query_planner.go:73`, `sqlite/query_planner.go:62`): a search with one is
   re-checked in Go row by row, pushes no `LIMIT`, runs no native `GROUP BY`, and no index
   serves it. The one SQL reading of a stored date at full precision, `cyoda_date_order`
   (PostgreSQL migration 000021), cannot be indexed: it calls `cyoda_number_text` by an
   unqualified name, and since PostgreSQL 17 `CREATE INDEX`, `REINDEX`, `ANALYZE`, `VACUUM`,
   `CLUSTER` and materialized-view creation and refresh run with the search path
   `pg_catalog, pg_temp`. Probed on 18.7: `CREATE INDEX` on it fails
   with `function cyoda_number_text(text) does not exist` once a stored value at the path is
   a number.
6. A unique key compares a date as text, while a condition compares it as a value.
   `tokenize` (`cyoda-go-spi/unique_signature.go`) claims every string by its bytes, so on a
   `ZONED_DATE_TIME` key `"2024-01-01T00:00:00Z"` and `"2024-01-01T01:00:00+01:00"` are
   accepted as two values, though `EQUALS` with either finds both. Numbers are claimed by
   value (`42` and `42.0` collide); dates are not.
7. Neither SQL backend sorts numbers as the kernel does. The kernel sorts by
   `spi.NumberSortValue` of the stored number: the correctly rounded float64,
   ±Inf beyond float64's range, 0 below it. PostgreSQL's sort expression
   `cyoda_try_float8(doc->>'p')` is NULL for `1e400`, `-1e400` and `1e-400` (probed), so they
   sort with the absent values, last, by id; the kernel orders
   `-1e400, -1, 1e-400 (as 0), 5, 1e400, absent`. SQLite's `CAST(json_extract(..) AS REAL)`
   is not correctly rounded (§5.3): `1.00000000000000011102230246251565404236316680908203124`
   and `…126` tie as 1 where the kernel separates them, `167296.634425856245799` lands one
   step off, and `0.<100000 zeros>25e100001` (2.5) sorts as 0 (probed, SQLite 3.54.1). Inside
   a transaction SQLite also merges its SQL-ordered rows with a buffer sorted by
   `spi.LessByOrder` (`sqlite/searcher.go:269-285`), so the two disagreeing orders interleave
   out of order (no row is lost).

## 2. Decisions

Taken with Paul:

- **D1 — PostgreSQL indexes are the operator's.** cyoda-go creates no automatic index on
  data fields. It makes sure the indexes an operator adds are used, and `cyoda help` says
  which expression to index for each field type.
- **D2 — no new operand rejections.** An operand beyond a type's range keeps the meaning the kernel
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
- **D10 — a date condition on entity data is pushed, through an indexable date key**
  (§5.7, §7.1). The operator indexes the key expression as any other (D1). This is the
  pattern SQL engines use for dates inside JSON — an expression index over a parse function
  that depends on its input alone (MySQL functional indexes over a cast, SQL Server computed
  columns with a deterministic `CONVERT` style, SQLite's date functions). Rejected: a cast
  to `timestamptz` (it reads `DateStyle` and `TimeZone`, so PostgreSQL refuses it in an
  index; it also rounds to microseconds and accepts spellings the kernel refuses); a
  comparison of the stored text (two spellings of one value are two texts: it under-selects);
  a column the system fills on every write, by trigger or generated column (an automatic
  index in all but name, against D1, paid by every write); a function labelled IMMUTABLE
  over a cast (the label would be false); a normalised date format required of writers
  (the document is stored as written, and the kernel accepts several spellings).
- **D11 — a unique key compares values as a condition does** (Paul: the text comparison of
  dates is a bug). A claim token follows the value's type on the field (§4.7).
- Out of scope: automatic indexes; point-in-time search (#751); the Cassandra plugin (§11).

Settled in this design (the author's calls, open to Paul's review, unless marked Paul):

- **D7 — sort semantics do not change.** The kernel orders numbers by their float value
  (`cyoda-go-spi/order_compare.go:92`), beyond float64's range as ±Inf and below it as 0.
  Neither SQL backend does today (§1 item 7), a bug fixed here: on each backend the numeric
  sort key becomes a total function that gives the kernel's sort value of the stored value
  (§7.1, §7.3). A numeric sort is served by an index on that sort expression,
  not by the exact-decimal filter expression.
- **D13 — a value of another kind in a sort** (Paul). A sort orders a data field by one
  class: numbers, text, booleans, or one date type (`order_class.go:56-58` refuses a field
  of mixed classes). Its own values are the numbers, the strings, the booleans, or the
  strings that parse as the field's date type. Any other present value is a stray; only a
  node sorting on an out-of-date schema meets one. Every class applies one rule:
  - its own values first, by the class's sort key;
  - then the strays, grouped by JSON kind in this fixed order: numbers by their
    `NumberSortValue`, strings by bytes, booleans false before true, then objects and
    arrays, which have no order among them (the entity id decides);
  - absent and null last.

  Groups keep their order in both directions; the requested direction applies inside each
  group. Strays are grouped by kind rather than ordered by their text because no SQL
  backend can reproduce the kernel's text of a stray: the kernel writes `1e400` as `+Inf`
  where PostgreSQL writes 401 digits and SQLite returns a number, and PostgreSQL rewrites
  an object's text. Each group's order is a native comparison on every backend.
  Today the kernel sorts a stray under a numeric sort by `gjson`'s `Float()` (strings
  through Go's float grammar, `"NaN"` as NaN, which `cmpOrderFloat` calls equal to every
  value, so the sort has no consistent order); PostgreSQL's boolean sort casts the text and
  fails the whole search on a stray string; PostgreSQL's text sort and SQLite's sorts order
  strays by each database's own rules. All of these change with this design: the sort
  shape is §5.6's on both SQL backends, for every class.
- **D8 — model administration happens on an idle system** (Paul). Unlocking a model,
  changing its unique keys and importing into it are rare events done while the system is
  idle; operators ensure that, not the platform. Nothing in this design handles them
  overlapping writes, searches or cached copies of the model.
- **D9 — SQLite numbers stay SUPERSET** unless §5.3's measured option proves out. SQLite
  reads a JSON number as int64 or float64, and no comparison over those is exact for every
  storable value (§5.3).
- **D12 — a unique-key field gains no date or time type after the key is defined.** A
  write whose schema extension would add one to a key field is refused, as one that would
  make the field non-scalar is today. This makes every claim token independent of the
  schema version and of the node that computes it (§4.7).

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
  sub-conditions (type, value at full precision as `time.Time`, op), the other-type conditions (type,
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

A helper beside `ComputeClaims` (`unique_signature.go`) returns, for an EQUALS leaf's view
and one field of a key, the value tokens a stored value equal under the kernel carries. A
string operand is tokenised by the same function `ComputeClaims` uses, with the key's
recorded date and time types (§4.7), so an operand and a holder of equal value always have
one token. The view holds the conditions of the operand's type
only (`LeafView`, `pushdown.go`), so the answer is one token, or one per numeric
sub-condition:

- a string operand (a String, Character or temporal condition): its token under the key's
  record —
  `s{len}:{v}`, or the date token of §4.7;
- a Boolean condition: `b:true` or `b:false`;
- each numeric EQUALS sub-condition: `n:{big.Rat}`.

It returns "not usable" — the search then takes the ordinary path — for a UUID condition
(data fields never declare UUID), when a token cannot be bound on the backend (a PostgreSQL
text parameter holding U+0000, which `classifyLeaf` already keeps for the kernel), or when a
numeric operand is outside the range in which it can safely build a `big.Rat` (stripped
coefficient over 64 digits, or stripped exponent beyond a bound the builder sets with margin
over `canonNum`'s). It never answers "no match" from the bounds: `canonNum` bounds the
exponent after subtracting the fraction digits, without stripping zeros
(`unique_signature.go:184`, `:264-265`), so `10e6144` is stored and claimed while `1e6145`,
the same value, has to be tokenised by the helper's own wider bound. A missing token must
never become a missed holder. A composite key's signature is the product of its fields'
token sets, joined as `computeOneClaim` joins them.

### 4.5 Contract text and comments

- `doc.go:120-123`: a pushed leaf is EXACT or SUPERSET; a backend skips the re-check only
  for an exact plan; a pushed predicate never under-selects.
- `spi.UniqueKey`: the recorded date and time types (§4.7).
- `condition_filter.go:77-80`, `:544-546`, `:578-579` and `search_store.go:110-112`
  describe comparison leaves with empty `Declared` as annihilating to false in
  `evalLeafFilter`, which no longer exists; `Prepare` rejects them (V9). Correct all four.

### 4.6 Conformance (spitest)

Search cases every backend (Cassandra included) inherits:

- the boundary corpus (§8.1) as stored values and operands, each answer compared with the
  kernel run in-process over the same documents;
- unique-key search cases (§6.5).

SPI release mechanics: mid-milestone, no tag — PR into SPI `main`, cyoda-go pseudo-pins it.

### 4.7 Claim tokens follow the value's type

A claim token is the value a condition compares, so two values `EQUALS` calls equal have
one token and two it calls different have two. This holds for every type a data field can
declare; UUID, which only the built-in fields declare, is outside it (the kernel compares a
UUID ignoring letter case, a token compares bytes).

- a number: `n:{big.Rat}` (unchanged);
- a boolean: `b:true` / `b:false` (unchanged);
- a string whose type on the key field is a date or time type T — `StringTypeOf` over the
  date and time types the key records for the field: `t:{T}:{s}.{n}`, where `{T}` is the
  type's name written as a literal in the SPI (`ZONED_DATE_TIME`, `LOCAL_DATE`, …, never
  `DataType.String()`, so a rename cannot change a token), `{s}` the seconds of
  `TemporalValue.At()` since 1970 rounded toward −∞, and `{n}` its nanoseconds, nine
  zero-padded digits. `At()` is the instant of a `ZONED_DATE_TIME` and the wall clock read
  in UTC of a zone-less type. Values of two types never share a token, as `EQUALS` never
  matches across types;
- any other string: `s{len}:{v}` (unchanged).

**The record.** `spi.UniqueKey` records, per field, the field's date and time types when the
key is defined (a new field, parallel to `Fields`; name the builder's), persisted as type
names, since `DataType` is a bare integer with no JSON form (`cyoda-go-spi/datatype.go:6`)
and the stores marshal `spi.UniqueKey` whole (`postgres/model_store.go:49`,
`sqlite/model_store.go:35`). cyoda-go sets it from the schema in `SetUniqueKeys` and again
whenever an import merges a new schema into an unlocked model that has keys
(`model/service.go:180-221`); each saves the whole descriptor, so schema, keys and records in
a row agree. The record lists type names in one canonical order, and an empty record (a field with no
date or time type) is stored as an empty list, distinct from no record (no `omitempty`;
`postgres/model_store.go:49` marshals `uniqueKeys` with it). It is required: a key
definition without one is an internal error (no stored model predates it).
`ComputeClaims` types each string with it and nothing else, so a plugin needs no schema. The
SPI change is breaking: a store that builds a `UniqueKey` without the record fails
`ComputeClaims`. The record's type names are the SPI's own literals, the table the claim
tokens use, so renaming a `DataType` changes neither stored form.

**Why the types are fixed (D12).** A write extends the schema from its node's cached copy
(`internal/domain/model/ingest/validate.go:89-188`), and the store folds the change into the
model. A cached copy can be out of date, so the result of a fold depends on which node
extended it. Example, field `[LOCAL_DATE]`: one node adds STRING for `"hello"`; a node that
has not seen that yet adds `ZONED_DATE_TIME` for `"2024-01-01T00:00:00Z"`; the fold gives
`[LOCAL_DATE, STRING, ZONED_DATE_TIME]`. A zoned string written between the two folds is
STRING (claimed by bytes) and afterwards a `ZONED_DATE_TIME` (claimed by value): a later
write of the same instant in another spelling would not collide with it. No rule over the
live schema avoids this, because nodes disagree about the live schema. With the types fixed
at the key's definition, the token of a value is a function of the value and the key alone.
Claims are computed at commit from the store's key definitions, not from a node's cache
(`postgres/commit_claims.go:79-95`).

**The guard** sits beside the non-scalar one (`ingest/validate.go:138-155`). It looks at the
date and time types this write's extension adds to a key field, and refuses the write if
the key does not record one of them. Every write that can extend the schema passes it —
create, collection create and update, update, processor output (scheduled transitions
included); PATCH validates strictly and never extends (`entity/service.go:2276-2284`).

It decides on a fresh read of the model, never on the cache alone:

- **Whenever a schema check refuses a write against the cached schema**, the refusal is
  decided again on a fresh read, and only a refusal on the fresh schema stands. A node whose
  cache lacks a STRING another node already added would otherwise refuse a value every
  up-to-date node accepts as text (`schema/admit.go:225-240`), and a 4xx is not retried.
  This is one rule for every refusal that depends on the schema — the D12 guard, the
  non-scalar key guard, a change-level violation, strict validation (PATCH) — as typed
  values already decide a refused condition on a fresh schema (typed-values design §4.6).
  Refusals that do not depend on the schema (a root that is no object, a field name the
  path grammar cannot address, `ingest/validate.go:85,104`) read nothing. A refusal that
  stands costs one model read each time (`RefreshAndGet` skips the cache,
  `modelcache/factory.go:152-158`); refusals are not a hot path.
- A failed fresh read is classified as any model read is: `spi.ErrStorageUnavailable` →
  503 retryable (`common.StorageUnavailable`, `common/errors.go:208-217`); model not found →
  404 `MODEL_NOT_FOUND`; the client's own timeout → 408 (`common.ClassifyRequestTimeout`);
  anything else → 500 with a ticket. Never the cached answer. On processor output the error
  carries `ingest.ErrInternalSchema`, so `processor_output.go:70-73` keeps its class.
- `ValidateOrExtend` returns the fresh descriptor, so the processor pipeline
  (`processor_output.go:78`) and the collection loop (`entity/service.go:2028-2033`) do not
  repeat the stale check per item.

A refusal that stands is 422 `INVALID_UNIQUE_KEY_DEFINITION`, naming the key, the field and
the type, and saying what the client can do: a model holding data cannot gain the type,
because unlocking needs an empty model; such a value is accepted as text once the field
declares STRING. Additions that change no token stay allowed: a numeric type, BOOLEAN,
NULL, and STRING (a string whose date type is not recorded is claimed by bytes before and
after STRING is added, because `StringTypeOf` prefers a declared date type,
`parse_typed.go:56-63`).

On a key field `[LOCAL_DATE]`, `"2024-01-01T00:00:00Z"` is refused (it is no LOCAL_DATE,
and the key does not compare zoned instants); `"hello"` is accepted as text. Once the field
declares STRING, a zoned string is admitted as text with no extension, and is claimed and
compared as text, as on any `[LOCAL_DATE, STRING]` field.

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

SQLite numbers (§5.3). A text leaf on a field that also declares a date or time type, other
than EQUALS (`LeafView.StoredTextSelectsDates`). Not pushed at all: wildcard paths, negative
operators (`PlanPushdown`), and a UUID condition on a data field (model discovery never
declares UUID on a data field, so the API cannot reach it). Date and time conditions are
pushed (§5.7). `LeafView.ParsesStoredText` is true for both today
(`cyoda-go-spi/pushdown.go:184-185`) and both planners keep any leaf it marks for the
kernel; its doc and the two `classifyLeaf`s change so that only the UUID case stays residual
and a date condition is rendered over the date key.

### 5.6 Meta fields

- `id`, `state`, `transitionForLatestSave`, `transactionId`: text columns. EXACT. An empty
  `state`, `transitionForLatestSave` or `transactionId` is an absent value, which every leaf
  reads as absent (`LeafView.SelectsEmptyText`). On PostgreSQL, EQUALS carries the collation
  of the column's shipped index, so the index stays usable (`entity_id`'s index is
  `COLLATE "C"`; `state`'s uses the default, and `state COLLATE "C" = …` was probed to lose
  it); equality under any deterministic collation is byte equality, so exactness does not
  depend on it. Ordering ops and BETWEEN carry `COLLATE "C"`.
- `creationDate`/`lastUpdateTime`: the column holds the stamp at the store's precision
  (microseconds on PostgreSQL and SQLite), and the operand is compared at full precision
  through `spi.StoredInstantCondition`, which rounds an operand finer than the column outward
  (`postgres/query_planner.go:497-503`). EXACT, and served by an index on the column.

### 5.7 Dates in entity data

A date or time condition (`LeafView.Temporal`, `TemporalRanges`) on a data field renders over
a date key:

    cyoda_date_key(<value at the path>, '<T>')

where `<T>` is the type's name as a SQL literal on both backends, never a bind parameter and
never the integer enum (an index matches only the identical expression). It is the key of
the stored value if it is a value of type T, and SQL NULL for anything else:
another type's value, any non-string, JSON null, an absent path. Keys of type T order as the
kernel orders values of T (`CompareTemporal`): by `TemporalValue.At()`, the instant of a
`ZONED_DATE_TIME`, the wall clock read in UTC of a zone-less type, to the nanosecond. Two
spellings of one value have one key.

- **Condition.** `key <op> $k` for each temporal sub-condition, with its own op; BETWEEN as
  two bounds, exclusive or inclusive per op. The operand's key is computed in Go from the
  sub-condition's `At` by one function per plugin, tested against the SQL function over the
  corpus. A NULL key matches no comparison, so the function is its own kind gate, and the
  leaf ORs with the other families' conditions as in §5.1.
- **PostgreSQL.** `cyoda_date_key(v jsonb, t text) RETURNS numeric`, PL/pgSQL, IMMUTABLE
  PARALLEL SAFE, calling only `pg_catalog` functions, so it can be indexed and survives
  `REINDEX` and `ANALYZE` under the maintenance search path. Key: `seconds · 10^9 +
  nanoseconds` since 1970 as `numeric` (years 0000–9999 exceed `bigint`). The parse is the
  one migration 000021 wrote for `cyoda_date_order`, which `TestDateOrder_ReadsDatesAsTheKernel`
  already checks against `spi.ParseTemporalSubtype`. Probed on 18.7: such a function builds an
  index over a column holding dates, numbers and text, `REINDEX` passes with a number stored,
  the index serves a range as an Index Cond, two spellings of one instant have one key, and a
  date before 1970 orders first. A review fuzz of 225,029 strings against the six types
  (1,350,174 pairs, 10,999 of them dates) found no difference between this parse and
  `ParseTemporalSubtype`.
- **SQLite.** `cyoda_date_key(data -> '$.p', '<T>')`, a Go function registered DETERMINISTIC
  and INNOCUOUS on every connection (as `cyoda_date_order` is, `sqlite/sql_functions.go:27-31`),
  built on `spi.ParseTemporalSubtype`. Key: a BLOB of the seconds with the sign bit turned and
  the nanoseconds, big-endian, the encoding `sqlDateOrder` uses for a date today. An index on
  it can only be written by a connection that registers the function, which every
  connection the plugin opens does; the help says so (§11).
- **Sort.** A data field sorted as a date (`spi.OrderTemporal`) orders by
  `cyoda_date_key(v, T) [DESC] NULLS LAST`, then the stray tail of §5.8, then the entity id
  (two spellings of one date tie on the key and the tail, as in the kernel). This is the order
  `cyoda_date_order` gives today, and `cyoda_date_order` is removed on both backends, so one
  parse serves filter and sort. Probed: with `LIMIT`, PostgreSQL reads the key index in order
  and sorts only within equal keys (Incremental Sort, Presorted Key).
- **Class.** SUPERSET to start, the re-check decides. The leaf is EXACT when, for every
  string `s` and declared set, `cyoda_date_key(s, T)` is non-NULL exactly when
  `StringTypeOf(s, declared) = T`. The SQL function accepts what `ParseTemporalSubtype(s, T)`
  accepts (the existing test); what remains to prove is that `ParseTemporalSubtype(s, T)`
  succeeds only for a string `ClassifyTemporalString` types as T. The review's fuzz found no
  counter-example over the same set. The builder makes it a property test in the SPI over the
  corpus and a fuzzed string set; while it holds, the leaf is classified EXACT, and the §8.4
  differential test checks it on both databases.

### 5.8 Sort shape

Every data-field sort, on both SQL backends and for every class, renders:

1. the class's own key `[DESC] NULLS LAST`. The key is NULL for anything but the class's
   own values (D13):
   - numbers: the numeric sort key (§7.1), the kernel's `NumberSortValue`;
   - text: `cyoda_string_key(v)`, the string for a JSON string, else NULL, `COLLATE "C"`
     on PostgreSQL and `BINARY` on SQLite;
   - booleans: `cyoda_bool_key(v)`, the boolean for a JSON boolean, else NULL;
   - date type T: `cyoda_date_key(v, 'T')` (§5.7);
2. the stray tail, each term NULL for an own value, an absent path and JSON null, so two
   own values that tie on the key (`5` and `5.0`, two spellings of one date) tie here too,
   as in the kernel:
   - the stray's kind rank — 1 number, 2 string, 3 boolean, 4 object or array — ascending,
     `NULLS LAST`, in both directions;
   - the stray number's `NumberSortValue` `[DESC] NULLS LAST`;
   - the stray string's bytes `[DESC] NULLS LAST` (`COLLATE "C"`, `BINARY`);
   - the stray boolean `[DESC] NULLS LAST`;
3. the entity id.

On SQLite, items 2 and 3 are one term, `cyoda_sort_tail(v, class, desc, entity_id)`: a
BLOB of the kind group, the stray's value encoded so that its bytes order as the value in
the requested direction, then the id; for a sort with more than one key, every key's tail
but the last omits the id. The order is the one above. The tail is one term so that SQLite
can read the order from the key's index; a multi-term tail makes SQLite sort every row.

The key functions are IMMUTABLE PARALLEL SAFE and total on PostgreSQL and registered
DETERMINISTIC|INNOCUOUS on SQLite, like the date key, so an operator can index the key
(§7.1); the tail is never indexed. PostgreSQL computes every sort term for every row it
sorts, so a date sort evaluates the date key up to three times per string row (key, rank,
stray string); a `LIMIT` read in key-index order pays it only for the rows it reads. The
harness measures the sort cost with and without an index (§9).
`spitest.SortSoundness` checks the order against `LessByOrder` on every backend, for every
class, both directions.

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

    entity_id IN (SELECT entity_id FROM unique_claims
                  WHERE tenant_id = $t AND model_name = $m AND model_version = $v
                    AND key_id = $k AND signature = ANY($sigs))

Key fields are matched to filter paths by their parsed hops, not as strings.

### 6.3 Why claims are a superset of EQUALS matches

Every live entity of a keyed model holds a claim for each key whose fields are present:
keys are set only on an unlocked model (`internal/domain/model/service.go:592`), a model
unlocks only when empty (`spi persistence.go:598-599`, `model/service.go:371`), and a write
whose key value cannot be tokenised is refused (`ErrPartialUniqueKey`). A value the kernel
finds equal to the operand carries the operand's token (§4.4, §4.7): the kernel compares an
operand only with stored values of its own type (typed values); text equality is byte
equality; date and time equality is equality of `TemporalValue.At()` within one type, which
is what the date token encodes, and the stored string has the operand's type under the
key's recorded types because D12 keeps them equal to the field's date and time types;
numeric equality is `Decimal` equality, which is `big.Rat` equality; boolean equality is
identity.

### 6.4 Per backend and inside a transaction

- **PostgreSQL**: claims are written at commit (`commit_claims.go`), so inside a transaction
  they lack its own saves. The candidate set adds the ids the transaction wrote
  (`txState.WrittenEntities`, `txstate.go:177-179`) inside the subquery —
  `entity_id IN (<claims> UNION ALL SELECT unnest($written::text[]))` — not as an `OR` beside
  it: PostgreSQL does not turn an `IN` under `OR` into a join, so the `OR` form reads every
  row of the model (EXPLAIN, 20,000 entities). Claims and entities are read in the
  transaction's REPEATABLE READ snapshot, so they agree. Entities it deleted are dropped by
  `NOT deleted`; entities it moved off the value by the kept EQUALS leaves. The builder
  confirms `WrittenEntities` after a savepoint rollback still covers every id whose row the
  transaction changed (a superset is enough).
- **SQLite**: outside a transaction only. Inside one, committed rows are read as of
  `tx.SnapshotTime` (`sqlite/searcher.go:321-322`) while claims hold current holders: a
  value moved by a later commit makes the lookup point at the new holder and miss the
  entity that held it at the snapshot.
- **memory**: outside a transaction only, with the claim map and the entities read under one
  hold of the store's read lock (V12); the key definitions are the ones the search passes
  (D8: they change only on an idle system). Inside a transaction the same
  snapshot problem as SQLite applies (`plugins/memory/searcher.go:121`).

### 6.5 Tests

Search by key value returns the holder; after the holder is deleted, nothing; after the value
moves to another entity, the new holder only; on PostgreSQL inside a transaction, the
transaction's own uncommitted holder and not an entity it moved off the value or deleted; on
SQLite and memory inside a transaction where a later commit moved the value, the
snapshot's holder; numeric key `42` found by `42.0` and `4.2e1`; on `[INTEGER, STRING]`,
`EQUALS 42` finds the number only and `EQUALS "42"` the text only; a `ZONED_DATE_TIME` key
found by another spelling of the instant, and a `LOCAL_TIME` key `"10:00"` found by
`"10:00:00"`; on `[LOCAL_DATE, STRING]`, `"2024-06-01"` found as a date and `"hello"` as
text; stored `10e6144` found by `1e6145` (the test asserts the row, not the path); an operand of
65+ digits or `1e2000000000` (no error, kernel's answer); composite key fully covered;
partially covered (no lookup, same result); an operand holding U+0000 on PostgreSQL (no error, no row).

Claim tokens (§4.7): two spellings of one instant on a `ZONED_DATE_TIME` key are refused as
a duplicate (409 `UNIQUE_VIOLATION`); on `[LOCAL_DATE, STRING]` two texts that spell one
zoned instant are two values; a write that would add a date or time type to a key field is
refused, 422 `INVALID_UNIQUE_KEY_DEFINITION`; a zoned string on a key field the stored
schema already declares STRING for is accepted as text by a node whose cached schema lacks
STRING (the fresh re-read); adding STRING, a numeric type or BOOLEAN to a key field is
accepted; an import merging a date type into an unlocked keyed model updates the record; a
failed fresh read answers as any model read (503, 404, 408, 500).

## 7. Operator indexes

### 7.1 Indexable expressions (PostgreSQL)

`cyoda help crud` states one expression per use, and the planner's SQL contains exactly that
expression where an index can match it:

| field type | expression to index | serves |
|---|---|---|
| String | `((doc->>'p') COLLATE "C")` | EQUALS, ranges, STARTS_WITH |
| String | `(cyoda_string_key(doc->'p') COLLATE "C")` | sort |
| numeric | `cyoda_jsonb_numeric(doc->'p')` | EQUALS, ranges |
| numeric | the numeric sort key (below) | sort |
| Boolean | `(doc->'p')` | EQUALS |
| Boolean | `cyoda_bool_key(doc->'p')` | sort |
| date or time type T | `cyoda_date_key(doc->'p', 'T')` | EQUALS, ranges, sort |

The numeric sort key is a total IMMUTABLE function of `doc->'p'`, calling only `pg_catalog`,
whose value for a JSON number is the kernel's sort value (`spi.NumberSortValue`, the
correctly rounded float64) and NULL for anything else; it replaces `cyoda_try_float8` in the
sort (§1 item 7). For a number: `+Infinity` exactly when `x ≥ 2^1024 − 2^970`, `-Infinity`
mirrored, `0` exactly when `|x| ≤ 2^-1075`, and otherwise `|x|::numeric::float8`, negated
for a negative x. On 18.7 (musl) the conversion of a magnitude matched Go's `ParseFloat` at
every probed point including halfway cases and subnormals (it raises exactly where Go gives
±Inf or 0, hence the thresholds); converting a negative value directly misrounded 30 of 9,000
long negative subnormal midpoints toward 0, so the key converts the magnitude, and negation
is exact. The key is never `-0`: every zero is `+0`, as `NumberSortValue` gives. The sort renders it in §5.8's shape. The builder's corpus test compares it with the kernel over every stored value of §8.1.

Each with the shipped prefix `(tenant_id, model_name, model_version, …)` and no `WHERE`
clause: PostgreSQL uses statistics on an index expression only for an index without a
predicate, and without them a range with one bound is estimated at a third of the rows and
not served from the index. The plugin also recognises an index whose predicate is exactly
`NOT deleted`. The prefix order is #749's to settle (§11). Every sort renders `NULLS LAST` in both
directions, so a plain index serves an ascending sort and a descending sort needs the same
expression declared `DESC NULLS LAST` (probed for the date key; the help says it for every
type). Probes: the string index served EQUALS, ranges and `^@`; the numeric index served
ranges and `ORDER BY … LIMIT` (V13, V14); the date key served ranges and both sorts (V16).

Each function an index expression names is IMMUTABLE and calls nothing outside
`pg_catalog`, or resolves its names when it is created (`BEGIN ATOMIC`, as
`cyoda_jsonb_numeric` does), so the index can be built, re-built and analysed under the
search path PostgreSQL 17+ uses for maintenance (§1 item 5).

### 7.2 Doc-once and index use

Index-matchable predicates and ORDER BY keys are applied to the stored column
(`e.stored_doc`) only when a matching index exists; other document expressions, and those no
index serves, read the decompressed value. On a scan without an index such a predicate read
from the stored column would decompress the document once more per row it tests.

Whether a matching index exists is read from the catalog (`indexColumnsQuery`,
`plugins/postgres/index_lookup.go`) by each store factory, for every tenant (the catalog holds
no tenant data). Every factory, whichever constructor builds it, reads it when it is created,
after the migrations; a failed read fails the factory's creation, as an unreachable database
does. Then a goroutine of the factory reads it again every 60 seconds, on a pooled
connection outside any transaction, and stops when the factory closes. A failed refresh keeps
the previous answer and is logged at WARN. A statement only loads the latest answer: it never
reads the catalog, waits for a read or fails because of one. An index created or dropped is
used, or no longer used, by the current-state statements that read the answer (Search, Iterate,
GroupedAggregate: a direct search, grouped statistics and the selection of a delete by
condition) from the factory's next successful read, which can come later than 60 seconds
after the change when the read waits for a connection or fails; the answer only picks which of
two copies of one document an expression reads, so an older answer changes speed, never rows.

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

`cyoda help crud` recommends `json_extract(data, '$.variantId')`, after the prefix
`(tenant_id, model_name, model_version, …)` as on PostgreSQL, for every SQLite form below;
the string and boolean conjuncts keep that form (V15): a string conjunct compares
`json_extract(data, '$.p')` with the operand, and a Boolean EQUALS renders
`json_extract(data, '$.p') = 1` (`= 0` for false), the value SQLite reads a JSON boolean
as, with `json_type(data, '$.p') = 'true'` (`'false'`) beside it to keep the number out. A numeric conjunct reads `CAST(json_extract(...) AS REAL)`
(§5.3), which that index does not serve; the help names `CAST(json_extract(data, '$.p') AS
REAL)` with `length(data -> '$.p')` beside it for numeric filters (the conjunct ORs the two,
§5.3), `cyoda_number_order(data -> '$.p')` for a numeric sort (below),
and `cyoda_date_key(data -> '$.p', 'T')` for a date or time field,
with the note that only a connection that registers the function can write a table
with such an index (§5.7).

Every SQLite form carries `WHERE deleted = 0`, the live-row term of every current-state
statement (Search, Iterate, grouped statistics): the partial predicate lets the planner match
the index to the statement's live-row term on an analysed file. Without it, on a file where
one model holds every row, `ANALYZE` has run and the documented indexes exist, SQLite reads
the whole table and sorts it for a numeric sort in either direction rather than read
`cyoda_number_order`'s index; on that file the date sorts and the conditions are served
without it. SQLite matches a
partial index to each term of an OR by that term alone, so a condition rendered for the
current state repeats `deleted = 0` in every OR term: the two terms of a numeric condition,
each served by one of the pair, and the terms of an OR of conditions or of a field's declared
types. A condition rendered for `entity_versions` (a point in time, a transaction's snapshot)
has no such term and is unchanged.

The numeric sort on SQLite renders `cyoda_number_order(data -> '$.p')`, a Go function
registered DETERMINISTIC and INNOCUOUS on every connection, that returns, for a JSON number,
`spi.NumberSortValue` of the verbatim text — the kernel's sort value by the kernel's own
code — and NULL for anything else; `cyoda_string_key` and `cyoda_bool_key` are registered
the same way; every sort renders §5.8's shape, as on PostgreSQL. It replaces `CAST(json_extract(..) AS REAL)` in the
sort, so the SQL order and the in-transaction buffer's `LessByOrder` order are one order.

### 7.4 Guard

Plan tests in each plugin create the documented indexes and assert they are used for EQUALS,
a range, STARTS_WITH and a sort in both directions where §7.1 says they serve it — a later
rewrite cannot silently stop index use. They run the statement through the plugin's real
execution mode (pgx's cached prepared statements), and also under
`plan_cache_mode = force_generic_plan`, since PostgreSQL may switch a cached statement to
its generic plan.

A maintenance test on PostgreSQL creates every documented index over a path that holds a
number, a string, a boolean, null, an object and a date of each type, then runs `REINDEX`
and `ANALYZE`. A function that calls another by an unqualified name fails it.

### 7.5 An indexed function is part of the stored data

Once an operator indexes `cyoda_date_key`, `cyoda_jsonb_numeric` or a numeric sort key, the
index holds the function's results; once a model has unique keys, `unique_claims` holds
claim tokens. Changing what such a function or `ComputeClaims` returns makes the stored
results wrong without an error: an index scan loses rows, the key lookup misses a holder, a
duplicate is accepted. `CREATE OR REPLACE FUNCTION` does not rebuild dependent indexes on
PostgreSQL. On SQLite, and for claim tokens on every backend, the function is Go code in the
process (`ParseTemporalSubtype`, gjson, Go's `time.Parse` and `strconv.ParseFloat`), so an
SPI pin, a dependency update or a Go toolchain update can change it.

- Every indexable function is total: it returns a value or NULL for every jsonb value and
  never raises. A raise would fail every write of that document and every `REINDEX`.
- A golden test per plugin pins each indexable function's output over the corpus (§8.1),
  and one in the SPI pins `ComputeClaims`'s tokens over the corpus's numbers, texts and
  dates. A change to a pinned output fails the test, so it cannot happen unnoticed.
- Such a change is then a deliberate, breaking change to stored data, and ships with a
  migration designed with it: for an index, a rebuild of the indexes that depend on the
  function (PostgreSQL `pg_depend`; SQLite `sqlite_master` entries naming it), stated in the
  release notes since it locks; for claim tokens, a recompute of every claim of the changed
  kind, run from Go before any node serves writes, which fails closed — the upgrade stops —
  if the recomputed tokens collide. Nothing of this is built now; the golden tests are.
- The maintenance test (§7.4) and the golden tests run on the musl image the repository uses
  (`postgres:18-alpine`) and on a glibc image (`postgres:18`), since `numeric::float8` may go
  through the C library's `strtod`.
- The documented data indexes use `COLLATE "C"`, which has no collation version; nothing in
  them depends on the database's default collation.
- `sqlite/sql_functions.go:18-22` says no index uses the plugin's functions, so a database
  file does not depend on them. That becomes false and is rewritten: a file with such an
  index needs the function on every connection that writes it.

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
operands at full precision, an instant inside a stored microsecond. A quoted number or
boolean on a number or boolean field is a refused operand (typed values). UUID spellings
(upper case, braces, `urn:uuid:`) under `[UUID]`.
Dates in entity data, stored and as operands, for each of the six types: two spellings of
one value (`Z` and `+00:00`, `+01:00` an hour later, a one-digit hour, `,` for `.`, a
fraction of 1 to 9 digits and trailing zeros), years 0000 and 9999, dates before 1970,
29 February in a leap and a common year, an invalid day, hour 24, offset `+24:00`, a
string of one type on a field of another, a date-shaped string on `[STRING]` and on
`[LOCAL_DATE, STRING]`, a number and a boolean at a date path; offset minute 60
(`+00:60`, `+24:60`), `-00:00`, `+0100`, lower-case `t` and `z`, minute or second 60; a
fraction of 10 or more digits; instants whose UTC year leaves 0000–9999
(`0000-01-01T00:00:00+01:00`, `9999-12-31T23:59:59-05:00`); `1900-02-29` and `2000-02-29`;
a zoned date-time without seconds (`…T10:00Z`); `"10:00"` beside `"10:00:00"`. Numbers for
the sort: `1e400`, `-1e400`, `1e-400` beside ordinary values and an absent field;
`2^1024 − 2^970` and the value just below it, `2^-1075` and the value just above it,
`1e-320`; `1.00000000000000011102230246251565404236316680908203124` beside `…126`;
`167296.634425856245799`; `0.<100000 zeros>25e100001`; `-0`.
Fields declared with each single type and with `[INTEGER, STRING]`, `[LONG, DOUBLE]`,
`[LOCAL_DATE, STRING]` and `[LOCAL_DATE, ZONED_DATE_TIME]`.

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
| V16 date key index (PostgreSQL) | builds and re-indexes with mixed kinds stored; serves a range; serves an ascending sort, and a descending one from a `DESC NULLS LAST` index (Incremental Sort) | PG 18.7, 20,003 rows |
| V17 `cyoda_date_order` indexable | false: `CREATE INDEX` fails once a number is stored (maintenance search path) | PG 18.7 |

The review ran on Alpine PostgreSQL (musl), where the default collation also sorts bytewise;
it says nothing about glibc or ICU defaults, which is why every string comparison carries
`COLLATE "C"`.

### 8.3 Arguments

- **Family OR is exact**, given exact sub-conditions: the kernel matches iff a sub-condition
  of the stored value's own family matches, and absent/null never matches a binary op; the
  SQL ORs the same sub-conditions behind gates that fail on NULL.
- **Claims are a superset of EQUALS matches** (§6.3).
- **The fast path is safe**: only an exact plan takes it; any SUPERSET or residual leaf
  installs the full filter as the residual, as `planQuery` does today
  (`postgres/query_planner.go:154`). `NOT` is never pushed (`dissect`), so no SUPERSET leaf
  is ever inverted into a subset.
- **Aggregate values**: a conditioned grouped aggregate with an exact plan runs in the native
  `GROUP BY`, so native and Go tally must agree. The tally is the definition: a bucket key is
  the value's typed key (typed values §5.1), so `5` and `"5"` are two buckets and `5` and
  `5.0` one; only JSON numbers within float64 are aggregated. Both SQL backends render exactly that. Sums and averages may differ in the last
  digit; the parity tolerance covers it.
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

| defect | backend | under typed values (2026-12-15-typed-values-design.md) |
|---|---|---|
| operand above float8 range (`< 1e400`) binds as NULL | PostgreSQL, SQLite | fixed as stated |
| stored value above float8 range invisible | PostgreSQL | fixed as stated |
| large whole number dropped by a fractional operand | SQLite | fixed as stated |
| INTEGER/REAL comparison not float-rounded (`9007199254740993.0` under `[LONG]`) | SQLite | fixed as stated |
| 20-or-more-digit literal read one step away from Go | SQLite | fixed as stated |
| long literal with a huge written exponent read as `0` | SQLite | fixed as stated |
| coarse temporal meta operand bound as `0`, comparison and BETWEEN | PostgreSQL, SQLite | the operand is refused, 400 `CONDITION_TYPE_MISMATCH` |
| `ENDS_WITH ""` matches nothing | SQLite | fixed as stated |
| quoted number compared as text (`EQUALS "42.0"`, `GREATER_THAN "42"`) | PostgreSQL, SQLite | the operand is refused, 400 `CONDITION_TYPE_MISMATCH` |
| quoted boolean compared as text (`EQUALS "true"`) | SQLite | the operand is refused, 400 `CONDITION_TYPE_MISMATCH` |
| unquoted boolean operand of a string op (`CONTAINS true`) bound as a boolean | SQLite | the operand is refused, 400 `CONDITION_TYPE_MISMATCH` |
| unquoted number with an ordering op on a text field (`> 0`) compared as a number | PostgreSQL | the operand is refused, 400 `CONDITION_TYPE_MISMATCH` |
| date operand on a `[ZONED_DATE_TIME, STRING]` field; string op on a date field | PostgreSQL | the date operand is compared with the stored dates only; a string op on a field without `STRING` is refused, 400 `CONDITION_TYPE_MISMATCH` |
| native grouped statistics: booleans keyed `1`/`0`, `5` and `"5"` in two buckets, text aggregated as 0 (SQLite); numeric-looking text aggregated (PostgreSQL) | PostgreSQL, SQLite | booleans keyed `true`/`false` and text not aggregated, as stated; `5` and `"5"` in two buckets is the rule on every backend (typed keys) |
| another spelling of a UUID dropped (not reachable over the API) | PostgreSQL, SQLite | the other letter case is equal; any spelling but the 36-character hyphenated form is no UUID |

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
- every scan statement of the #489 table, against §7.2's criterion;
- a date range on a data field and a date sort, both directions, with and without the
  documented date-key index, against today's residual path; the per-row cost of
  `cyoda_date_key` on a scan without an index (PL/pgSQL), which decides whether the
  function is rewritten in a cheaper form before release;
- SQLite: the §5.3 option against the REAL-domain superset;
- write statements, to confirm no change.

## 10. Errors and coverage

No new error codes and no API shape change. Behaviour changes are bug fixes (§1 item 2: rows
previously lost are returned; §1 item 6: two spellings of one date on a unique key are now a
duplicate, 409 `UNIQUE_VIOLATION`), one new refusal (D12: a write that would add a date or
time type to a unique-key field, 422 `INVALID_UNIQUE_KEY_DEFINITION`, the code the non-scalar
guard answers; on processor output the processor-output rejection), a schema refusal decided
on a fresh read (a stale node no longer refuses what the fresh schema accepts; a failed read
answers as any model read), and performance. The codes these paths raise
(`INVALID_CONDITION`, `INVALID_FIELD_PATH`, `CONDITION_TYPE_MISMATCH`, `SEARCH_RESULT_LIMIT`,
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
| quoted number: `EQUALS "42"`, `"42.0"`, `GREATER_THAN "42"` (now a 400 refusal before any planner runs) | ✓ | — | ✓ | ✓ | — |
| UUID spellings under `[UUID]` (API cannot reach it) | ✓ | ✓ | — | — | — |
| exact plan: no re-check, LIMIT probe, bounded-or-fail unchanged | ✓ | ✓ | ✓ | ✓ | — |
| conditioned grouped aggregate runs native GROUP BY, same buckets | ✓ | ✓ | ✓ | ✓ | — |
| polymorphic `[INTEGER, STRING]` EQUALS | ✓ | ✓ | — | ✓ (exists) | — |
| unique-key lookup §6.5 | ✓ | ✓ | ✓ | ✓ | — |
| date condition on a data field pushed, same rows as the kernel (§5.7) | ✓ | ✓ | ✓ | ✓ | — |
| date sort, both directions, same order as today (§5.7) | ✓ | ✓ | — | ✓ (exists) | — |
| unique key: two spellings of one instant refused, 409 | ✓ | ✓ | ✓ | ✓ | ✓ |
| unique key: date type added to a key field refused, 422 | ✓ | — | ✓ | ✓ | ✓ |
| unique key: same refusal reached through processor output (the client sees the processor-output rejection, `workflow/processor_output.go:68-76`) | ✓ | — | ✓ | — | — |
| unique key: collection create/update, per-item 409 and 422 | ✓ | — | ✓ | — | — |
| unique key: stale cached schema accepts what the fresh schema accepts (fresh re-read) | ✓ (`ValidateOrExtend` with a stale descriptor) | — | — | — | — |
| unique key: import into an unlocked keyed model updates the record | ✓ | — | ✓ | — | — |
| numeric sort matches the kernel: beyond and below float64, the thresholds, 20+-digit and long literals, inside a transaction on SQLite (§1 item 7) | ✓ | ✓ | ✓ | ✓ | — |
| fresh read fails: storage unavailable 503, model deleted 404, client timeout 408 | ✓ | — | — | — | — |
| every sort class: strays after the class's values, grouped by kind, both directions (D13, stale-schema case) | ✓ (kernel) | ✓ | ✓ | — | — |
| any schema refusal of a write is decided on a fresh read (change level, PATCH strict) | ✓ | — | — | — | — |
| claim tokens pinned (§7.5) | ✓ (SPI golden) | — | — | — | — |
| operator index used per §7.1, both sort directions | — | plan test | — | — | — |
| documented indexes survive REINDEX and ANALYZE (§7.4) | — | maintenance test | — | — | — |
| date-key index used on SQLite, and a file with one written through the plugin | — | plan test | — | — | — |
| indexable functions' output pinned (§7.5) | — | golden test | — | — | — |

gRPC: search and grouped stats reach the same `SearchService` and store calls as HTTP; no
envelope or error class changes, so no new gRPC search test (waiver). An entity write over
gRPC reaches the same unique-key check and schema guard as HTTP; one gRPC test per new
trigger asserts the envelope (`Success` false, `Error.Code` `UNIQUE_VIOLATION` and
`INVALID_UNIQUE_KEY_DEFINITION`).

## 11. Documentation and follow-ups

- `cyoda help crud`: index guidance per §7.1 and §7.3, with the date-key expression per
  date or time type and the `DESC NULLS LAST` form for descending sorts; on SQLite, that a
  table with a date-key index can be written only through cyoda-go; `cyoda help search`: results are
  identical on every backend (instead of "the kernel is authoritative for every match
  decision"); `cyoda help models`: an EQUALS search covering a whole unique key is served by
  the key.
- `cyoda help models` (unique keys): a key compares values as a condition does — a number
  by value, a date or time by value within its type, text by bytes; a key field's date and
  time types are fixed when the key is defined, and a write that would add one is refused
  (422) — the remedy being that a model holding data cannot gain the type (unlocking needs an
  empty model), and that such a value is accepted as text once the field declares STRING.
  Correct any sentence that says or implies keys compare text.
- `cyoda help crud` and `cyoda help search` (sort): numbers beyond float64 sort as ±Inf and
  below it as 0 on every backend, if the help states the numeric order at all.
- `docs/cloud-parity/unique-key-value-equality.md` (Gate 7): key values compare as conditions
  do, and the D12 refusal; a Cloud ticket ([CaaS]) to match.
- `cyoda help models` (LIFECYCLE, and the unlock and unique-keys operations): unlocking a
  model and changing its unique keys are done only on an idle system, and operators ensure
  it (D8).
- `docs/cloud-parity/operator-semantics.md` §7: numeric leaves are no longer described as
  superset-by-design on PostgreSQL.
- SPI comments and contract (§4.5).
- Cassandra issue: persist the key's recorded date and time types with the key; the claim
  tokens change for dates (`ComputeClaims`); Cassandra releases claims by recomputing them
  from the old document (`internal/store/unique_claims.go`, `computeClaimSets`), so a token
  change leaves old claims unreleased unless they are migrated (no Cassandra users today,
  so no migration now); the kernel's numeric-sort change for non-numbers;
  unique-key lookup; adopt `spi.Prepare` and the new conformance cases;
  two unverified observations — its scan limit `CYODA_CASSANDRA_SEARCH_SCAN_LIMIT`
  contradicts `cyoda help search`, and a point-in-time full scan may drop entities deleted
  after the instant (`search_adapters.go:356-358`).
- #749 decides the index prefix order; §7.1 follows it.

## 12. Left to the builder

SQL helper names and the name of the key's recorded-types field; admission as one function
per type or one with a type argument; the §5.3 option and the form of
`cyoda_date_key` on PostgreSQL, by measurement; the numeric sort key's SQL form, provided it
is total, IMMUTABLE and calls only `pg_catalog`; the proof that decides §5.7's class; the split into PRs
(the harness rebase is independent and goes first; the bug fixes of §1 item 2 and their tests
come before the exact plans, the key lookup and the index work that build on them).
