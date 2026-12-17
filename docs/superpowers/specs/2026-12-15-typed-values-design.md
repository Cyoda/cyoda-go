# Typed values in conditions and grouped statistics

## 1. Intent

A value keeps its JSON type everywhere a condition or a grouped statistic reads
it. A condition operand is accepted only when it fits a type the field
declares. A positive operator compares it only with stored values of that
type; a negative operator is its complement over present values. A grouped
statistic keys each group by the value's meaning under its type. One concept,
applied by the shared filter kernel and every surface and backend that uses
it, replaces the conversions between types that grew case by case.

The defect this removes: the kernel turns every operand into text before it
looks at a type (`spi.OperandString` in `Prepare`, `prepared_filter.go:188`;
the same call in cyoda-go's type validator, `condition_type_validate.go:345,363`,
and in the criterion evaluator, `internal/match/prepared.go:206`). So `7`,
`"7"`, `true` and `"true"` are indistinguishable, and each declared type then
tries to parse the text:

- `"7"` matches a stored number 7; `7` and `true` are compared as text on a
  text field;
- the number `2024` is read as a year;
- `"2024"` on a date-time field is moved to the start of the year, and an
  offset-less date-time on a zoned field is read as UTC;
- text operators run on any field and any operand;
- grouped statistics key every scalar by its JSON text: `5` and `"5"` share a
  group, `5` and `5.0` do not, and numbers sort as text.

These are bugs, and the fix is a bug fix, not a contract change.

Precedent: document databases (MongoDB, Couchbase, Firestore, DynamoDB, Cosmos
DB, PostgreSQL `jsonb`) never convert between JSON types, and group `5` and
`"5"` separately with numbers grouped by value. Databases with a schema reject
an operand that does not fit (PostgreSQL: `text_col = 7` is an error, and
`date_col < '2024'` is an error). cyoda-go has a schema, so a mismatch is a
400, not a silent empty answer.

## 2. Goals, non-goals, anti-goals

Goals:
- One written rule for operand admission, matching, operators per type,
  group keys and aggregation, implemented once in the SPI kernel and used by
  every surface: search (sync and async, HTTP and gRPC), conditional delete,
  the grouped-statistics condition, workflow criteria at run time.
- Every backend (memory, SQLite, PostgreSQL, and Cassandra through the SPI)
  answers by the same rule; the conformance corpus proves it.
- Every doc, help topic, test and conformance case that states a conversion
  between types is corrected; the conversion code is deleted.

Non-goals:
- Workflow import does not check data-field operand types (the model may not
  exist yet); a mismatched criterion fails when it runs, as any faulty
  criterion does. Built-in field operands are checked at import, as today.
- Numeric value rules inside the number family stay as they are (ruling (b)
  of the exact-pushdown design): `7.5` on INTEGER is admitted; EQUALS matches
  nothing, an ordering operator rounds, an operand beyond a type's range
  becomes the per-type rewrite.
- How model discovery types data is unchanged.

Anti-goals:
- No conversion from one JSON type to another, in either direction, anywhere.
- No silent empty answer for a condition that cannot be meaningful: it is a
  400.
- No backend-specific typing: a backend that cannot group or compare a type
  exactly declines to the tally or marks the leaf superset, never
  approximates.
- No answer computed from a schema older than the data it reads (§4.6).

## 3. Terms

- **JSON kind** of a value: number, string, boolean, null, object, array.
  An in-process operand maps by Go type: `json.Number` and the Go integer and
  float types are number, `string` is string, `bool` is boolean.
- **Declared types** of a field: the `TypeSet` of its schema node
  (`FieldDescriptor.Types`). Each declared type has one JSON kind:

  | Declared type | JSON kind |
  |---|---|
  | INTEGER, LONG, BIG_INTEGER, UNBOUND_INTEGER, DOUBLE, BIG_DECIMAL, UNBOUND_DECIMAL | number |
  | BOOLEAN | boolean |
  | STRING, LOCAL_DATE, LOCAL_DATE_TIME, LOCAL_TIME, ZONED_DATE_TIME, YEAR, YEAR_MONTH | string |
  | UUID (built-in fields only) | string |
  | NULL | null |

  Model discovery and the sample-data import declare no other type on a data
  field: a JSON string is discovered as one of the six date and time types or
  STRING (`inferDataType`, `holdsScalar`). CHARACTER, TIME_UUID and
  BYTE_ARRAY are never declared on a data field and get no rules here; UUID
  is declared only on the built-in fields `id` and `transactionId`.
- **Type of a string**, stored or operand, on a field: the date or time type
  `ClassifyTemporalString(s)` returns, if the field declares it (the exact
  rule ingestion uses, `admit.go` `holdsScalar`); otherwise STRING, if the
  field declares STRING; otherwise none. On UUID: the
  36-character hyphenated form, in either case, compared by value. So on `[LOCAL_DATE_TIME]`,
  `"2024-01-01T10:00:00+02:00"` has no type (it classifies as
  ZONED_DATE_TIME), and on `[LOCAL_DATE, STRING]` `"2024-06-01"` is a
  LOCAL_DATE and `"hello"` is a STRING.
- **Type family**: number (all numeric types), boolean, text (STRING), each
  date and time type on its own, UUID.

## 4. Conditions

### 4.1 Admission (when a leaf is accepted)

A leaf with an operand is accepted when its operand has a type on the field
and its operator applies to that type (§4.2). Otherwise the request is refused
with 400 `CONDITION_TYPE_MISMATCH`.

- A **JSON number** operand has every declared numeric type.
- A **JSON boolean** has BOOLEAN, if declared.
- A **JSON string** has its type under §3. Date and time operands are strict:
  an operand is written in the format of the declared type itself; there is
  no conversion between precisions, no coarse form moved to the start of a
  period, and no offset-less date-time read as UTC on a zoned field.
- **Text operators** take a fragment or a pattern, not a value: their operand
  is any JSON string, admitted when the field declares STRING.
- A **null, object or array** operand is refused as today
  (`spi.ValidateOperand`), except the two-element range operand.
- A **range operand** (`BETWEEN`, `BETWEEN_INCLUSIVE`): both bounds have the
  same type on the field. On `[LOCAL_DATE, STRING]`,
  `["2024-01-01", "2024-12-31"]` is a date range and `["2024-01-01", "zzz"]`
  is refused.

The 400 detail names the path, the operator, the operand's JSON kind and the
field's declared types.

Paths that hold no comparable value:

| Path | Any operator with an operand | IS_NULL, NOT_NULL |
|---|---|---|
| not in the schema | 400 `INVALID_FIELD_PATH` (unchanged) | 400 `INVALID_FIELD_PATH` (unchanged) |
| object or array only (a container) | 400 `INVALID_FIELD_PATH` (unchanged) | accepted (unchanged) |
| NULL only | 400 `CONDITION_TYPE_MISMATCH` | accepted |

### 4.2 Operators per type family

| Operators | Apply to |
|---|---|
| EQUALS, NOT_EQUAL | every family |
| GREATER_THAN, GREATER_OR_EQUAL, LESS_THAN, LESS_OR_EQUAL, BETWEEN, BETWEEN_INCLUSIVE | number, text, each date and time type |
| CONTAINS, STARTS_WITH, ENDS_WITH, their NOT_ forms, LIKE, MATCHES_PATTERN, IEQUALS, INOT_EQUAL, ICONTAINS, ISTARTS_WITH, IENDS_WITH and their INOT_ forms | text, with a string operand |
| IS_NULL, NOT_NULL | every field, no operand |

An operator that applies to none of the operand's types on the field is 400
`CONDITION_TYPE_MISMATCH`: for example GREATER_THAN on BOOLEAN or on `id`,
CONTAINS on a date or a number field.

### 4.3 Matching (what a leaf compares)

A positive operator compares the operand only with stored values of the
operand's type, each under its own type's comparison:

- number with stored JSON numbers, by value, under each declared numeric
  type's admission (unchanged);
- boolean with stored booleans;
- text, and text operators, with stored strings of type STRING, by bytes;
- a date and time type with stored strings of exactly that type, by value
  (ZONED_DATE_TIME by instant), at the precision of §4.7;
- UUID with stored UUIDs, by value.

On `[INTEGER, STRING]`, `EQUALS 42` sees only stored numbers and `EQUALS "42"`
only stored text. On `[ZONED_DATE_TIME, STRING]`, `CONTAINS "x"` sees only
stored strings that are not date-times; `EQUALS "2024-01-01T00:00:00Z"`
compares stored date-times by instant; `GREATER_THAN "b"` compares stored
text by bytes and never sees a date-time.

A **negative operator** (NOT_EQUAL, the NOT_ forms, the INOT_ forms) is true
for a present value exactly when its positive operator is false, including a
present value of another type; a null or absent value matches no binary
operator, positive or negative. So `NOT_CONTAINS "2024"` on
`[ZONED_DATE_TIME, STRING]` returns every stored date-time, including one
whose text contains `2024`, because a date-time is not text. This is the
kernel's polarity today; the help states it with that example. The branch that
answers false for both EQUALS and NOT_EQUAL on an unreadable stored number
(`eval_leaf.go:463-471`) is unreachable, since admission parses stored numbers
with the same function, and is deleted.

`NOT_EQUAL x` and `NOT(EQUALS x)` differ, unchanged, and the help says how:
on a null or absent value (false and true), on an array path where some
element differs and another equals (true and false), and on an empty array
(false and true).

### 4.4 Built-in fields

| Field | Declared type |
|---|---|
| `state`, `transitionForLatestSave` (alias `previousTransition`) | STRING |
| `id`, `transactionId` | UUID |
| `creationDate`, `lastUpdateTime` | ZONED_DATE_TIME |

They follow §4.1–§4.3. So `state EQUALS 5`, `id STARTS_WITH "ab"` and
`creationDate LESS_THAN "2024"` are 400.

An empty built-in value is absent, not an empty string: `transactionId` of a
write outside a transaction, and an empty `transitionForLatestSave` or
`state`. `transactionId IS_NULL` selects writes outside a transaction. The
SQL backends render the same (`''` in the metadata columns reads as absent).

### 4.5 Where it applies

The kernel decides admission and matching (`spi.Prepare` with the operand's
JSON kind; `ExpandLeaf` takes a typed operand; `OperandString` leaves the
evaluation path and is used only for text-operator fragments and patterns).
cyoda-go's validator (`ValidateConditionValueTypes`), its lifecycle branch,
and the criterion evaluator (`internal/match`) call the kernel's admission
instead of their own stringifying oracle, so every surface refuses the same
leaves with the same detail:

- HTTP search sync and async (`search/service.go`), gRPC direct and snapshot
  search (`internal/grpc/search.go`), conditional delete
  (`entity/service.go`), the grouped-statistics condition;
- workflow criteria when they run (selection, manual, automated cascade,
  scheduled, the transitions query, and the local units of a function
  criterion), refused as 400 `WORKFLOW_FAILED` with the mismatch in its
  detail.

gRPC decodes the condition with numbers preserved (`json.Number`), so an
integer above 2^53 and the spelling `42.0` reach the kernel unchanged.

**Pushdown.** `LeafView` carries the leaf's operand type and the field's
declared string-kind types. A text leaf, or a leaf typed STRING, on a field
that also declares a date or time type is at most `LeafSuperset` unless the
backend renders the classification in SQL; the Go re-check then drops stored
strings of another type. The `LeafView` sentence "A String condition or range
applies to all stored text, also text that reads as a date" is replaced by
this rule.

### 4.6 Schema freshness

Typed matching reads the field's declared types. A node's cached schema can
lag a widening made on another node by a lost broadcast, up to the cache lease
(`modelcache/cache.go`). A locked schema only widens, and a stored value
always fits the newest schema. The rules below make every answer the one the
newest schema gives.

- **Admission:** a leaf refused for a type mismatch refreshes the schema once,
  as a missing path does today, and is decided on the fresh schema.
- **Text, dates and booleans** need nothing more than admission, with one
  exception. §3 puts date types first, so where the stale schema declares the
  date or time type an operand is written in, the operand has the same type on
  the stale and the newest schema. A stored value the stale schema cannot type
  is a present value of another type under the newest schema too, so a
  positive operator does not match it and a negative operator does (§4.3).
  The exception is a date or time type added beside STRING. Two concurrent
  first writes, one bringing a date and one other text, fold to
  [LOCAL_DATE, STRING], and a node that cached the schema after the text
  write alone holds [STRING]. There a date-shaped operand and a stored date
  are STRING and compare as text. This is inside the window described for
  numbers below.
- **Numbers depend on the declared numeric type.** A field widened from
  INTEGER to DOUBLE evaluates `EQUALS 7.5` and `GREATER_THAN 7` by INTEGER's
  rules on a stale node, and silently misses a stored 7.5 or 7.6. Admission
  cannot see this. It is the window `cyoda help models` (SCHEMA EXTENSION)
  documents: until the invalidation broadcast arrives, another node can
  silently miss a widened type. This design keeps that contract.
- **Group keys:** a number, a boolean, and a string that is not date-shaped
  have the same key under every schema. A date-shaped string whose date or
  time type the group-by path does not declare is keyed STRING if STRING is
  declared. If neither is declared, the schema is stale: `GroupKeyValue`
  returns `ErrStaleSchema`, the service refreshes the schema once and runs
  again, and if the value is still untyped the request fails closed (500 with
  a ticket). Such a value is never keyed `null`.
- **Async search:** the job runs on its node's current schema. A leaf that
  the job's schema refuses after a refresh fails the job with
  `CONDITION_TYPE_MISMATCH` as its reason, never an empty result.

### 4.7 Time precision

Dates and times compare at full precision: a value is compared exactly as
written, to the nanosecond, never cut to milliseconds. The kernel's
millisecond floor (`TemporalValue.Millis`, `TemporalSubCondition.Millis`,
`ParseTemporalMillis`, `TemporalRange.LoMillis`, `cyoda_epoch_millis`) is
replaced by a full-precision value and comparison; an operand and a stored
value that differ below a millisecond are different.

The built-in dates have the precision the store stamps them with: microseconds
on PostgreSQL and SQLite, whole milliseconds on Cassandra (its hybrid logical
clock). Each backend compares the stamp as it reports it; the contract is that
the value reported is the value compared.

Search `orderBy` on a date or time follows the same rule: a field whose
declared non-null types are one single date or time type orders
chronologically at full precision (a ZONED_DATE_TIME by instant), and the
entity id breaks a tie. A field that declares several string-kind types (two
date types, or a date and STRING) has no single chronological order; it
orders by its stored text, as today. Backends that cannot render the
chronological order of a data field exactly in SQL sort the matched set in
the engine; a search never pages a partial set, so no page is wrong. The millisecond floor in
`order_compare.go` (`orderTimeResult`) and in the SQL `ORDER BY` renderings
is removed, and the sort parity scenario and
`TestSortEntities_SubMillisecondTemporalTie` change with it.

A SQL backend that cannot render a comparison at full precision (for example a
date in entity data compared through a millisecond or microsecond expression)
marks the leaf superset and the Go re-check decides.

Why the floor existed: the sort design floored to milliseconds so every
backend would order the built-in dates alike, because Cassandra stamps them
in whole milliseconds; the date-filter design reused that resolution for every
date. Comparing each stamp as reported keeps the backends consistent without
discarding precision the other backends store.

### 4.8 Async jobs on a store that runs its own jobs

An async job's condition, order and failure reason follow the engine's rules
on every backend: the condition is held to the tenant's current model with
the one refresh of §4.6 and translated; the order is the engine's decoded
`orderBy`; a failure is classified and worded by the engine's one funnel
(`jobFailureMessage`). A store that runs its own jobs
(`spi.SelfExecutingSearchStore`) keeps only the scan: where its shards run,
how they read rows, and how it persists results.

- **The runner.** The engine gives the store factory an
  `spi.AsyncSearchRunner` through the factory option
  `spi.WithAsyncSearchRunner`, as it gives the clock and the cluster
  broadcaster. It has two methods.
  - `PrepareJob(ctx, tenant, model, condition, searchOpts)` returns an
    `spi.PreparedJob`: the filter, its `spi.PreparedFilter`, and the
    `[]spi.OrderSpec` to order results by. It refuses an empty tenant. It
    reads the model under a system context for `tenant`, as the search reaper
    and the scheduler read a tenant's data with no client request, and reads
    no other tenant's model. It decodes the stored condition and options as
    the reclaim path does (`decodeStoredJob`); one that does not decode is a
    defect (ticketed server error), not a client error. It then runs the core
    `runAsyncJob` runs: the condition held to the current model (one refresh
    if the node's copy refuses it), translated (a translate failure is a
    server error, as in `runAsyncJob`), and prepared. A refusal is an engine
    error carrying its 400 code. A panic inside `PrepareJob` is recovered
    there as the async run recovers one: value and stack logged under a
    ticket, the health latch tripped, a ticketed error returned.
  - `FailureReason(ctx, jobID, err)` returns the reason to record and logs
    the failure once per call. An engine error (`common.AppError`) in the
    chain is rendered as it is, never reworded. A plugin-side condition is
    recognised only by SPI sentinels that render fixed engine text: the
    search ceiling (`spi.ErrSearchCeilingExceeded`) gives the ceiling text;
    `spi.ErrSearchResultLimitExceeded` gives `SEARCH_RESULT_LIMIT`; an outage
    (`spi.ErrStorageUnavailable`) gives `STORAGE_UNAVAILABLE`; `spi.ErrRecoveredPanic` trips the health latch and
    gives a ticketed server error. Anything else, including a kernel sentinel
    a plugin built itself, is a ticketed server error. A plugin error's text
    reaches the log, never the reason.
- **One implementation.** `runAsyncJob` runs the same core (it already
  decodes, checks, translates and words failures the same way), so every
  backend refuses, translates, orders and words a failure alike. The search
  ceiling becomes one SPI sentinel, `spi.ErrSearchCeilingExceeded`, which the
  PostgreSQL plugin wraps in place of the duck-typed
  `SearchCeilingExceeded()` method; the ceiling text names no backend's
  setting.
- **Startup order.** The runner is built over the caching store factory and
  the health latch, and bound to them before the engine calls the store's
  `Start`. A self-executing store takes no work before `Start`. An unbound
  `PrepareJob` is a defect and returns a ticketed error; it never waits.
- **The store's obligation.**
  - Take the filter, the prepared filter and the order only from
    `PrepareJob`; re-check every candidate row with the prepared filter;
    order results by the returned specs (`spi.LessByOrder`,
    `spi.MergeOrdered` across shards). Ship no condition parser, evaluator
    or comparator of its own.
  - Record a failed job's reason only from `FailureReason`, for every
    failure, including a refusal, its own recovered panic (wrapping
    `spi.ErrRecoveredPanic`) and its own limits (a timeout wraps
    `spi.ErrSearchCeilingExceeded`; a result-count limit wraps
    `spi.ErrSearchResultLimitExceeded`).
  - A cancelled job or a revoked shard is not a failure: when the job's or
    shard's context has ended, take the cancel or revoke path and do not call
    `FailureReason`, as `runAsyncJob` checks its context before it records.
  - Serve one deterministic reason per job: the reason recorded by the
    failed shard with the lowest shard id. Each shard calls `FailureReason`
    once for its own failure.
  - The interface's marker method is replaced by one only a store written
    against the runner implements, so a store that has not adopted it no
    longer satisfies `SelfExecutingSearchStore` and is run by the engine
    instead. Given no runner, a self-executing store refuses to create a job.
- **Shards and schema freshness.** Each shard prepares on its own node's
  model read. During a widening, two shards of one job can type a value
  differently, as two nodes can for two direct searches: this is inside the
  window of §4.6.
- **Serving.** The status read serves a failed job's recorded reason as it
  is, for every store. The store-type check and the fixed text
  `search failed unexpectedly` are deleted.
- **Cassandra.** The plugin adopts this under cyoda/cyoda-go-cassandra#127,
  with the typed kernel of #126. Its async path today ignores `orderBy` and
  evaluates with its own parser and evaluator; both end with the adoption.

## 5. Grouped statistics

### 5.1 Group keys

A group key is the stored value under its type's meaning (§3, on the
group-by path's declared types), returned in one canonical form:

| Stored value | Groups by | Key returned |
|---|---|---|
| number | numeric value: `5`, `5.0` and `5e0` are one group; `-0` and `0` are one group | a JSON number in the one canonical spelling of that value |
| boolean | value | `true` / `false` |
| STRING | exact text | the string |
| ZONED_DATE_TIME | instant, at the precision of §4.7 | ISO-8601 in UTC with `Z`, seconds always present, fractional seconds only as needed; an instant whose UTC year falls outside 0000–9999 is spelled with one fixed whole-hour offset, so the key still reads back |
| other date and time types | value of that type, at the precision of §4.7 | the type's ISO-8601 form, seconds always present where the type has them, fractional seconds only as needed |
| null or absent | — | `null` |
| object or array, on a path that also declares a scalar | — | `null` (unchanged) |
| `state` | text | the state name |

Round trip: for every key except `null`, `EQUALS <key>` on the group-by path
finds exactly the entities its group counted. For `null`, IS_NULL finds the
null and absent members, not the objects and arrays.

### 5.2 Order

Groups are ordered by count descending, then by key element by element:
`null`, then `false`, `true`, then numbers by value, then string-kind keys.
String-kind keys are ordered by their type under the dimension's declared
types (§3), in one fixed order of types, and within a type by meaning: a date
or time type by its value at the precision of §4.7, so chronologically, also
across the year limits of §5.1; STRING and the state by the bytes of the text.
This is the
grouped-statistics order; search `orderBy` keeps its own order.

### 5.3 Aggregations and group-by paths

| Path | `groupBy` | aggregation `field` |
|---|---|---|
| not in the schema | 400 `INVALID_FIELD_PATH` (unchanged) | 400 `INVALID_FIELD_PATH` (unchanged) |
| object or array only, or NULL only | 400 `INVALID_GROUP_BY_PATH` | 400 `INVALID_AGGREGATION_FIELD` |
| declares no numeric type | accepted | 400 `INVALID_AGGREGATION_FIELD` |
| declares a numeric type and others | accepted | accepted; aggregates its stored numbers only (unchanged) |

The OpenAPI default alias text is corrected to what the server answers,
`<op>_<field>` without `$.` (`sum_amount`). The OpenAPI `GroupKeyEntry.value`
says a number key is exact and that a client must decode it without float
rounding to search with it.

### 5.4 Backends

The tally (`spi.GroupKeyValue`, the accumulator key encoding, the sort) is the
definition. It takes the group-by path's declared types. A native `GROUP BY`
produces the same groups and keys or declines to the tally
(`ErrAggregationNotPushdownable`), never approximates. Numbers are grouped by
exact value: a backend that cannot prove two stored numbers equal or different
exactly (for example SQLite's REAL beyond 15 significant digits) declines. A
backend that cannot render a stored string's type in SQL (a group-by path with
a date or time type) declines. Which shapes each backend groups natively is
the builder's call, measured.

## 6. SPI surface

- `Prepare` / `ExpandLeaf` take the operand with its JSON kind; admission
  failures are a sentinel (`ErrOperandTypeMismatch`, matchable with
  `errors.Is`) carrying path, operator, operand kind and declared types; the
  type-mismatch text wrapped with `%v` today becomes this sentinel.
- `GroupKeyValue` reports an untypable date-shaped string with a sentinel
  (`ErrStaleSchema`) that the caller answers by §4.6.
- `LeafView` carries the operand type and the field's declared string-kind
  types; its contract sentence on text is rewritten (§4.5).
- `OperandString` is used only for text-operator fragments and patterns.
- `FilterCoercion` / `Filter.Coercion` (read by no one) is deleted.
- `GroupKeyValue` takes the declared types and returns a typed key
  (`json.Number`, `bool`, `string`, `nil`) under §5.1; `GroupKeyEntry.Value`
  is documented accordingly; the key order and the canonical number and date
  spellings are exported for in-process backends.
- The meta bridge reports an empty built-in value as absent (§4.4).
- §4.8: `AsyncSearchRunner`, `PreparedJob`, `WithAsyncSearchRunner`,
  `FactoryConfig.AsyncSearchRunner`, `ErrSearchCeilingExceeded`,
  `ErrRecoveredPanic`, `ErrStorageUnavailable` (replacing the duck-typed
  `StorageUnavailable()` marker everywhere, as the ceiling's); the `SelfExecutingSearchStore` marker replaced and its
  obligation and the `SearchJob.Condition` note rewritten;
  `ErrSearchResultLimitExceeded` documented for a self-executing async job;
  a spitest conformance suite for a self-executing store, run with a stub
  runner: the filter and order come only from `PrepareJob`; every failure
  records exactly the stub's `FailureReason` (refusal, panic, timeout, result
  limit, a write error); a cancel ends CANCELLED; the reason is the lowest
  failed shard's; no runner means `CreateJob` refuses.
- The conformance corpus: cases that encode a conversion between types
  (QuotedNumberEquals, QuotedNumberOrders, QuotedBoolean,
  QuotedNumberOnMixedField, CoarseTemporalMeta, BooleanOperandOfStringOp,
  NumberOperandOnTextField, DateOperandOnYearField, DateOperandOnMixedField,
  StringOpOnDateField) are rewritten to the typed rule: refused shapes leave
  the Search corpus and become admission cases (`Prepare` refuses them);
  mixed fields are tested with each operand type against each stored type,
  under operators a backend may push exactly. The generators produce only
  admissible operands. The SPI change is breaking and is announced on
  cyoda/cyoda-go-cassandra#126.

## 7. Errors and coverage

### 7.1 Error table

| Surface | Shape | Status / code |
|---|---|---|
| `POST /search/direct/{name}/{version}` | operand has no type on the field; operator does not apply; NULL-only field with an operand | 400 `CONDITION_TYPE_MISMATCH` |
| same | path not in the schema; container path with an operand | 400 `INVALID_FIELD_PATH` (unchanged) |
| `POST /search/async/{name}/{version}` | as direct, at submit | 400 `CONDITION_TYPE_MISMATCH` / `INVALID_FIELD_PATH` |
| async job, every store | leaf refused by the job's schema after refresh | job fails, reason `CONDITION_TYPE_MISMATCH` |
| async job on a self-executing store | any failure | reason from `FailureReason`: client code, outage code, ceiling text, `SEARCH_RESULT_LIMIT`, or `SERVER_ERROR` with a ticket; never plugin text |
| gRPC direct search, gRPC snapshot search | as direct | envelope `Success=false`, `Error.Code=CONDITION_TYPE_MISMATCH` |
| `DELETE /entity/{name}/{version}` with a condition | as direct | 400 `CONDITION_TYPE_MISMATCH` |
| `POST /entity/stats/{name}/{version}/query` | condition as direct | 400 `CONDITION_TYPE_MISMATCH` |
| same | groupBy container-only or NULL-only | 400 `INVALID_GROUP_BY_PATH` |
| same | aggregation field without numeric type | 400 `INVALID_AGGREGATION_FIELD` |
| entity create, entity update, manual transition, transitions query (HTTP) | criterion mismatch | 400 `WORKFLOW_FAILED` |
| gRPC entity create, gRPC transition | criterion mismatch | envelope `Error.Code=WORKFLOW_FAILED` |
| automated cascade, scheduled run | criterion mismatch | the cascade fails the write (400 `WORKFLOW_FAILED`); the scheduled task fails with its existing failure reason |
| `POST /entity/stats/{name}/{version}/query` | group-by value still untyped after refresh | 500 with ticket |

### 7.2 Coverage matrix

| Scenario | Unit (SPI + cyoda-go) | e2e HTTP | gRPC | Parity |
|---|---|---|---|---|
| operand of each kind on each type family: admitted or refused | kernel admission table, every operator × declared type × operand kind | one refused leaf per surface: search sync, async, delete, stats condition | one refused leaf on direct and one on snapshot | — |
| criterion mismatch | match tests | create, update, manual transition, transitions query, automated cascade | create, transition | — |
| scheduled run with a mismatched criterion | engine test: the task fails with its reason | — | — | — |
| strict dates: coarse, finer, offset on LOCAL_DATE_TIME, offset-less on zoned, valid | kernel table | search refused + accepted | — | accepted leaf returns the same rows on every backend |
| operators not applying (ordering on BOOLEAN or `id`, text operators on non-text) | kernel table | one per family | — | — |
| NULL-only and container paths | validator tests | one per row of §4.1's path table | — | — |
| mixed `[INTEGER, STRING]`, `[ZONED_DATE_TIME, STRING]`, `[LOCAL_DATE, STRING]`: each operand type sees only its stored type, including text ops and ordering over date-shaped text | kernel + corpus | — | — | scenario, with an exact-pushable operator |
| negative operators over other-type values; `NOT_CONTAINS` over date-times | kernel + corpus | — | — | scenario |
| built-in fields typed; empty `transactionId` IS_NULL | kernel table | `state EQUALS 5`, `id STARTS_WITH`, `creationDate < "2024"` refused; `transactionId IS_NULL` | — | scenario on every backend |
| gRPC keeps number spelling and >2^53 integers | — | — | test | — |
| full precision: operands and stored values differing below a millisecond, in filters, group keys and `orderBy` | kernel + order unit tests | — | — | filter + sort scenario on data-field dates |
| stale schema: admission refresh; untyped stored value matched as another type; untypable group key refreshes then fails closed | kernel + service tests | — | — | — |
| async job refused at run time | service test | — | — | — |
| self-executing store (§4.8) | runner tests: refusal; ceiling, result-limit, outage, panic sentinels; engine error wrapped in plugin text rendered unchanged; plugin-built kernel sentinel → server error; two tenants with one model name and different schemas; empty tenant refused; stale cache refreshed through the caching factory; panic in `PrepareJob` latches; unbound runner errors; service test: status serves the stored reason for a fake self-executing store; spitest conformance (§6) | waived: no in-tree self-executing store | — | the typed-value scenarios also run through async search |
| group keys typed, numbers by value, dates by instant, round trip, order | GroupKeyValue + order unit tests; native = tally per plugin | stats response shape | — | scenario on every backend |
| aggregation and groupBy path rows of §5.3 | validation unit tests | one test per row | — | — |

## 8. Documents to change

- Help: `predicates.md` (operand typing, negative-operator polarity with the
  `NOT_CONTAINS` example, `NOT_EQUAL` against `NOT`), `search.md` (type-directed
  comparison, built-in fields, time precision, `orderBy` on dates), `crud.md` (group keys, order,
  aggregation fields), `workflows.md` (a criterion that cannot be admitted
  fails the transition), `errors/CONDITION_TYPE_MISMATCH.md`,
  `errors/INVALID_AGGREGATION_FIELD.md`, `errors/INVALID_GROUP_BY_PATH.md`,
  `errors/INVALID_FIELD_PATH.md` (grouped statistics does check paths against
  the schema), `errors/INVALID_CONDITION.md` (fields with no declared type).
- `internal/common/error_codes.go` comments.
- `docs/cloud-parity/operator-semantics.md`, `grouped-statistics.md`,
  `README.md` rows; a Cloud ticket ([CaaS], component CaaS) for operand typing
  (Cloud converts every operand to text and re-parses it; it answers 500 for a
  text operator on a number field); Cloud has no value-grouped statistics.
- `api/openapi.yaml`: `GroupKeyEntry.value` description; default alias text.
- `CHANGELOG.md` (Fixed) and the exact-pushdown design's bug table, whose
  quoted-operand rows become refusals.
- SPI CHANGELOG (Breaking) and the cassandra#126 notice.
- §4.8: `docs/ARCHITECTURE.md` (Failure reason; the self-executing store),
  `cmd/cyoda/help/content/search.md` and `errors/CONDITION_TYPE_MISMATCH.md`
  (the async failure reason now holds on every store), and every other doc
  that names the fixed text or the store-type check, including
  `docs/cloud-parity/async-search-failure-reason.md` and `search.md`'s
  ceiling text; the tests that assert the fixed text
  (`internal/grpc/snapshot_failure_reason_test.go`,
  `status_response_internal_test.go`,
  `e2e/parity/client/async_search_test.go`, `failure_reason_test.go`,
  `reaper_self_executing_test.go`); SPI CHANGELOG and `COMPATIBILITY.md` SPI
  row; cassandra#127.

## 9. Left to the builder

- The canonical number spelling (one exact spelling per value, a valid JSON
  number).
- The sentinels' names and fields, and the detail wording.
- Which group-by shapes and which mixed-field leaves each SQL backend
  computes exactly (§4.5, §5.4), measured on the benchmark profile.
- The order in which the work lands inside this branch; the kernel change and
  its conformance cases come first.

## 10. Decided by Paul, and the designer's calls

Paul decided:
- Operands fit a declared type or the request is refused.
- Nothing is converted between JSON types.
- Date and time operands are strict.
- Dates and times compare at full precision, never cut to milliseconds.
- Group keys are typed, numbers group by value, and dates and UUIDs group by
  meaning with a canonical key.
- The fix is a bug fix.

Calls made by the designer, open to correction:
- §3: an operand string has a type by the same rule as a stored string (the
  ingestion rule), so a date-shaped operand on `[LOCAL_DATE, STRING]` is a
  date, never also text.
  A leaf that names the declared type it targets, which removes this
  ambiguity, is a separate enhancement (cyoda/cyoda-go#762).
- §4.1: text operators take any string on a field that declares STRING.
- §4.1, §5.3: error codes for absent, container-only and NULL-only paths.
- §4.3: negative operators keep the kernel's polarity over values of another
  type.
- §4.4: `id` and `transactionId` are UUIDs; an empty built-in value is
  absent.
- §4.6: refresh once on a type mismatch; an untyped stored value matches as a
  value of another type; an untypable group key refreshes once, then fails
  closed.
- §5.1: objects and arrays keep the `null` key.
- §5.2: the order across key kinds.
- §4.7: search `orderBy` on a single-type date field moves to chronological
  full precision, so a sort and a filter on the same field agree; a field
  with several string-kind types keeps ordering by its text.
