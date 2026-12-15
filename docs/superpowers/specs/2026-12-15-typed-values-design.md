# Typed values in conditions and grouped statistics

## 1. Intent

A value keeps its JSON type everywhere a condition or a grouped statistic reads
it. A condition operand is accepted only when it fits a type the field
declares, and it is compared only with stored values of that type. A grouped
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
  criterion does.
- Numeric value rules inside the number family stay as they are (ruling (b)
  of the exact-pushdown design): `7.5` on INTEGER is admitted; EQUALS matches
  nothing, an ordering operator rounds, an operand beyond a type's range
  becomes the per-type rewrite.
- How model discovery types data (for example a 4-digit text discovered as
  YEAR) is unchanged.

Anti-goals:
- No conversion from one JSON type to another, in either direction, anywhere.
- No silent empty answer for a condition that cannot be meaningful: it is a
  400.
- No backend-specific typing: a backend that cannot group or compare a type
  exactly declines to the tally, never approximates.

## 3. Terms

- **JSON kind** of a value: number, string, boolean, null, object, array.
- **Declared types** of a field: the `TypeSet` of its schema node
  (`FieldDescriptor.Types`). Each declared type has one JSON kind:

  | Declared type | JSON kind |
  |---|---|
  | INTEGER, LONG, BIG_INTEGER, UNBOUND_INTEGER, DOUBLE, BIG_DECIMAL, UNBOUND_DECIMAL | number |
  | BOOLEAN | boolean |
  | STRING, CHARACTER, LOCAL_DATE, LOCAL_DATE_TIME, LOCAL_TIME, ZONED_DATE_TIME, YEAR, YEAR_MONTH, UUID, TIME_UUID | string |
  | BYTE_ARRAY | string (not comparable; see §5) |
  | NULL | null |

- **String-kind types** are the rows of kind string. A string is **written in**
  a string-kind type when it parses as exactly that type:
  `ParseTemporalSubtype(s, t)` for the six date and time types (ZONED_DATE_TIME
  requires an offset), the hyphenated 8-4-4-4-12 form in either case for UUID
  (TIME_UUID additionally version 1), exactly one character for CHARACTER, and
  any string for STRING.
- **Type of a stored string** on a field: the most specific declared
  string-kind type it is written in, in this order: the date and time types
  (by `ClassifyTemporalString`, the rule model discovery uses), UUID,
  TIME_UUID, CHARACTER, STRING. A stored string written in no declared type is
  STRING if STRING is declared; otherwise it has no type and no comparison
  operator matches it (it can only be selected by IS_NULL / NOT_NULL and the
  negative operators' polarity, §4.3).
- **Type family** of a declared type: number (all numeric types), boolean,
  text (STRING, CHARACTER), each date and time type on its own, UUID with
  TIME_UUID.

## 4. Conditions

### 4.1 Admission (when a leaf is accepted)

A leaf with an operand is accepted when its operand fits at least one declared
type of the field, and its operator applies to at least one of those fitting
types (§4.2). Otherwise the request is refused with 400
`CONDITION_TYPE_MISMATCH`.

- A **JSON number** operand fits every declared numeric type.
- A **JSON boolean** fits BOOLEAN.
- A **JSON string** fits each declared string-kind type it is written in
  (§3). Date and time operands are strict: an operand is written in the format
  of the declared type itself; there is no conversion between precisions, no
  coarse form moved to the start of a period, and no offset-less date-time
  read as UTC on a zoned field.
- A **null, object or array** operand is refused as today
  (`spi.ValidateOperand`), except the two-element range operand.
- A **range operand** (`BETWEEN`, `BETWEEN_INCLUSIVE`): both bounds fit the
  same declared type.
- A field with **no declared scalar type** (absent from the schema, only
  object or array, only NULL) refuses every operator except IS_NULL and
  NOT_NULL. An absent path stays 400 `INVALID_FIELD_PATH`.

The 400 detail names the path, the operator, the operand's JSON kind and the
field's declared types.

### 4.2 Operators per type family

| Operators | Apply to |
|---|---|
| EQUALS, NOT_EQUAL | every family |
| GREATER_THAN, GREATER_OR_EQUAL, LESS_THAN, LESS_OR_EQUAL, BETWEEN, BETWEEN_INCLUSIVE | number, text, each date and time type |
| CONTAINS, STARTS_WITH, ENDS_WITH, their NOT_ forms, LIKE, MATCHES_PATTERN, IEQUALS, INOT_EQUAL, ICONTAINS, ISTARTS_WITH, IENDS_WITH and their INOT_ forms | text only, with a string operand |
| IS_NULL, NOT_NULL | every field, no operand |

An operator applied to a field none of whose fitting types it applies to is
400 `CONDITION_TYPE_MISMATCH` (for example GREATER_THAN on BOOLEAN or UUID,
CONTAINS on a date or a number field, a pattern on a UUID).

### 4.3 Matching (what a leaf compares)

A positive operator compares the operand only with stored values of a type the
operand fits, each under its own type's comparison:

- number with stored JSON numbers, by value, under each declared numeric
  type's admission (unchanged);
- boolean with stored booleans;
- text with stored strings whose type (§3) is STRING or CHARACTER, by bytes;
- a date and time type with stored strings of exactly that type, by value
  (ZONED_DATE_TIME by instant);
- UUID with stored strings of type UUID or TIME_UUID, by value.

On `[INTEGER, STRING]`, `EQUALS 42` sees only stored numbers and `EQUALS "42"`
only stored text. On `[ZONED_DATE_TIME, STRING]`, `CONTAINS "x"` sees only
stored strings that are not date-times, and
`EQUALS "2024-01-01T00:00:00Z"` compares stored date-times by instant and
stored text by bytes (a stored text equal to that operand is a date-time, so
only instants can match).

Negative operators (NOT_EQUAL, the NOT_ and INOT_ forms) are the negation of
their positive operator for every present value, including present values of
another type; a null or absent value matches no binary operator, positive or
negative. This is the kernel's current polarity rule, kept and stated.

### 4.4 Built-in fields

| Field | Declared type |
|---|---|
| `state`, `transitionForLatestSave` (alias `previousTransition`) | STRING |
| `id`, `transactionId` | UUID |
| `creationDate`, `lastUpdateTime` | ZONED_DATE_TIME |

They follow §4.1–§4.3. So `state EQUALS 5`, `id STARTS_WITH "ab"` and
`creationDate LESS_THAN "2024"` are 400.

### 4.5 Where it applies

The kernel decides admission and matching (`spi.Prepare` with the operand's
JSON kind; `ExpandLeaf` takes a typed operand; `OperandString` leaves the
evaluation path). cyoda-go's validator (`ValidateConditionValueTypes`) and the
criterion evaluator (`internal/match`) call the kernel's admission instead of
their own stringifying oracle, so every surface refuses the same leaves with
the same detail:

- HTTP search sync and async (`search/service.go`), gRPC direct and snapshot
  search (`internal/grpc/search.go`), conditional delete
  (`entity/service.go`), the grouped-statistics condition;
- workflow criteria when they run (selection, manual, automated cascade,
  scheduled, the transitions query), refused as 400 `WORKFLOW_FAILED` with the
  mismatch in its detail.

An async search is checked at submit; the schema only widens after locking,
so a leaf admitted at submit stays admitted when the job runs.

gRPC decodes the condition with numbers preserved (`json.Number`), so an
integer above 2^53 and the spelling `42.0` reach the kernel unchanged.

## 5. Grouped statistics

### 5.1 Group keys

A group key is the stored value under its type's meaning, returned in one
canonical form:

| Stored value (by its type, §3) | Groups by | Key returned |
|---|---|---|
| number | numeric value (`5`, `5.0`, `5e0`, `-0` and `0` are one group each) | a JSON number in one canonical spelling of that value |
| boolean | value | `true` / `false` |
| STRING, CHARACTER | exact text | the string |
| ZONED_DATE_TIME | instant | ISO-8601 in UTC with `Z`, fractional seconds only as needed |
| other date and time types | value of that type | the type's ISO-8601 form, fractional seconds only as needed |
| UUID, TIME_UUID | value | lowercase 8-4-4-4-12 |
| null, object, array, absent; a string with no type (§3) | — | `null` |
| `state` | text | the state name; empty state is `null` |

So `5` and `"5"` are two groups, `{"value": 5}` and `{"value": "5"}`; and a
client that searches `EQUALS <key>` on the group-by path finds exactly the
entities its group counted (for `null`, IS_NULL finds them).

### 5.2 Order

Groups are ordered by count descending, then by key element by element:
`null`, then `false`, `true`, then numbers by value, then string-kind keys by
the bytes of the canonical key.

### 5.3 Aggregations and group-by paths

- An aggregation `field` must declare a numeric type; otherwise 400
  `INVALID_AGGREGATION_FIELD`. A field that also declares other types
  aggregates its stored numbers only (unchanged).
- A `groupBy` path must declare a scalar type; a path declared only as an
  object or array is 400 `INVALID_GROUP_BY_PATH`. A path that also declares a
  scalar keys its objects and arrays as `null` (unchanged).
- The OpenAPI default alias text is corrected to what the server answers,
  `<op>_<field>` without `$.` (`sum_amount`).

### 5.4 Backends

The tally (`spi.GroupKeyValue`, the accumulator key encoding, the sort) is the
definition. A native `GROUP BY` produces the same groups and keys or declines
to the tally (`ErrAggregationNotPushdownable`), never approximates. Numbers
must be grouped by exact value: a backend that cannot prove two stored numbers
equal or different exactly (for example SQLite's REAL beyond 15 significant
digits) declines. A backend that cannot classify a stored string's type in its
query language (a group-by field with a date, time or UUID type, or with more
than one string-kind type) declines. Which shapes each backend groups natively
is the builder's call, measured.

## 6. SPI surface

- `Prepare` / `ExpandLeaf` take the operand with its JSON kind; admission
  failures are a sentinel (`ErrOperandTypeMismatch`, matchable with
  `errors.Is`) carrying path, operator, operand kind and declared types; the
  type-mismatch text wrapped with `%v` today becomes this sentinel.
- `OperandString` is used only where text is meant (text operators and
  patterns), never to compare.
- `FilterCoercion` / `Filter.Coercion` (read by no one) is deleted.
- `GroupKeyValue` returns a typed key (`json.Number`, `bool`, `string`, `nil`)
  under §5.1; `GroupKeyEntry.Value` is documented accordingly; a helper for
  the key order and the canonical number spelling is exported for in-process
  backends.
- The conformance corpus: cases that encode a conversion between types
  (QuotedNumberEquals, QuotedNumberOrders, QuotedBoolean,
  QuotedNumberOnMixedField, CoarseTemporalMeta, BooleanOperandOfStringOp,
  NumberOperandOnTextField, DateOperandOnYearField, DateOperandOnMixedField,
  StringOpOnDateField) are rewritten to the typed rule: refused shapes leave
  the Search corpus and become admission cases (`Prepare` refuses them);
  mixed fields are tested with each operand kind against each stored kind.
  The generators produce only admissible operands. The SPI change is
  breaking and is announced on cyoda/cyoda-go-cassandra#126.

## 7. Errors and coverage

### 7.1 Error table

| Surface | Condition shape | Status / code |
|---|---|---|
| `POST /search/direct/{name}/{version}` | operand does not fit; operator does not apply; field without scalar type | 400 `CONDITION_TYPE_MISMATCH` |
| same | path not in the schema | 400 `INVALID_FIELD_PATH` (unchanged) |
| `POST /search/async/{name}/{version}` | as direct, at submit | 400 `CONDITION_TYPE_MISMATCH` / `INVALID_FIELD_PATH` |
| gRPC direct and snapshot search | as direct | error envelope, `Success=false`, `Error.Code=CONDITION_TYPE_MISMATCH` |
| `DELETE /entity/{name}/{version}` with a condition | as direct | 400 `CONDITION_TYPE_MISMATCH` |
| `POST /entity/stats/{name}/{version}/query` | condition as direct | 400 `CONDITION_TYPE_MISMATCH` |
| same | aggregation field without numeric type | 400 `INVALID_AGGREGATION_FIELD` |
| same | groupBy path only object or array | 400 `INVALID_GROUP_BY_PATH` |
| transitions (entity create, update, manual transition, transitions query; automated and scheduled runs) | criterion mismatch | 400 `WORKFLOW_FAILED` (scheduled: the task fails with its existing failure reason) |

### 7.2 Coverage matrix

| Scenario | Unit (SPI + cyoda-go) | e2e HTTP | gRPC | Parity |
|---|---|---|---|---|
| number / string / boolean operand on each type family: admitted or refused | kernel admission table, every operator × declared type × operand kind | one test per surface for a refused leaf (search sync, async, delete, stats condition, criterion) | one refused leaf | — |
| strict dates: coarse, finer, offset-less on zoned, valid | kernel table | search refused + accepted | — | accepted leaf returns the same rows on every backend |
| operators not applying (ordering on BOOLEAN/UUID, text ops on non-text) | kernel table | one per family | — | — |
| mixed field `[INTEGER, STRING]`, `[ZONED_DATE_TIME, STRING]`: each operand kind sees only its stored kind | kernel + corpus | — | — | scenario |
| negative operators over other-kind values | kernel + corpus | — | — | scenario |
| built-in fields typed | kernel table | `state EQUALS 5`, `id STARTS_WITH`, `creationDate < "2024"` refused | — | — |
| gRPC keeps number spelling and >2^53 integers | — | — | test | — |
| group keys typed, numbers by value, dates by instant, UUID canonical, order | GroupKeyValue + order unit tests; native = tally per plugin | stats response shape | — | scenario on every backend |
| aggregation on non-numeric field, groupBy object-only | validation unit tests | one test each | — | — |

## 8. Documents to change

- Help: `predicates.md` (operand typing), `search.md` (type-directed
  comparison, coarse meta dates), `crud.md` (group keys, order, aggregation
  fields), `errors/CONDITION_TYPE_MISMATCH.md`, `errors/INVALID_AGGREGATION_FIELD.md`,
  `errors/INVALID_GROUP_BY_PATH.md`, `errors/INVALID_CONDITION.md` (fields with
  no declared type), `workflows.md` if it restates search rules.
- `internal/common/error_codes.go` comments.
- `docs/cloud-parity/operator-semantics.md`, `grouped-statistics.md`,
  `README.md` rows; a Cloud ticket ([CaaS], component CaaS) for operand typing
  (Cloud converts every operand to text and re-parses it; it answers 500 for a
  text operator on a number field); Cloud has no value-grouped statistics.
- `api/openapi.yaml`: `GroupKeyEntry.value` description; default alias text.
- `CHANGELOG.md` (Fixed) and the exact-pushdown design's bug table, whose
  quoted-operand rows become refusals.
- SPI CHANGELOG (Breaking) and the cassandra#126 notice.

## 9. Left to the builder

- The canonical number spelling (one exact spelling per value, a valid JSON
  number; for example plain digits for exponents within a small range, else
  `d.ddd…e±n`).
- The sentinel's name and fields, and the detail wording.
- Which group-by shapes each SQL backend computes natively (§5.4), measured on
  the benchmark profile.
- The order in which the work lands inside this branch; the kernel change and
  its conformance cases come first.

## 10. Decided by Paul, and the designer's calls

Paul decided:
- Operands fit a declared type or the request is refused.
- Nothing is converted between JSON types.
- Date and time operands are strict.
- Group keys are typed, numbers group by value, and dates and UUIDs group by
  meaning with a canonical key.
- The fix is a bug fix.

Calls made by the designer, open to correction:
- §3: how a stored string is typed on a field with several string-kind types,
  and the precedence order.
- §3: a UUID operand may be written in either case.
- §4.3: negative operators keep the kernel's polarity over values of another
  type.
- §4.4: `id` and `transactionId` are typed as UUIDs.
- §5.2: the order across key kinds.
- §5.3: aggregation and group-by path checks against declared types.
