# Typed Values Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Keep each value's JSON type everywhere a condition or a grouped statistic reads it. Refuse an operand that fits no declared type. Group by typed value. Compare dates at full precision.

**Architecture:** The SPI kernel (`cyoda-go-spi`) owns admission, matching, the temporal values and group keys. cyoda-go's validator, its workflow-criterion evaluator and the storage plugins call the kernel and never stringify an operand. The work lands in the SPI first: it is pushed and pinned, then cyoda-go and its plugins follow.

**Tech Stack:** Go 1.27.5, gjson, PostgreSQL 18, SQLite (modernc), testcontainers.

**Spec:** `docs/superpowers/specs/2026-12-15-typed-values-design.md` (cyoda-go worktree `feat+442-exact-pushdown`).

## Global Constraints

**Repositories and branches**
- SPI work happens in `/Users/paul/go-projects/cyoda-light/cyoda-go-spi/.worktrees/pushdown-plan`, branch `feat/pushdown-plan` (draft PR cyoda/cyoda-go-spi#97).
- cyoda-go work happens in `/Users/paul/go-projects/cyoda-light/cyoda-go/.claude/worktrees/feat+442-exact-pushdown`, branch `feat/442-exact-pushdown` (PR #761).
- No new branches or PRs.

**Rules the code must follow**
- No conversion between JSON types anywhere. A quoted number is not a number, a quoted boolean is not a boolean, a number is not text, and the number `2024` is not a year.
- Date and time operands are strict. A string has a date or time type only when `ClassifyTemporalString(s)` returns that type and the field declares it. There is no conversion between precisions and no UTC guess.
- Dates and times compare at full precision, to the nanosecond. Nothing is cut to milliseconds.
- Group keys:
  - numbers group by exact value and come back as a canonical `json.Number`;
  - booleans come back as `bool`;
  - STRING comes back as its text;
  - dates come back as canonical ISO-8601 (ZONED_DATE_TIME in UTC with `Z`; seconds always present where the type has them; fractional seconds only as needed);
  - UUIDs come back lowercase;
  - null, absent, empty built-ins, and objects or arrays come back as `nil`.
- Group order: count descending, then the key: `nil` < `false` < `true` < numbers by value < strings by bytes.

**Error codes**
- `CONDITION_TYPE_MISMATCH`: operand has no type; operator does not apply; NULL-only field with an operand.
- `INVALID_FIELD_PATH`: path not in the schema; container path with an operand. Both unchanged.
- `INVALID_GROUP_BY_PATH`: groupBy path that is container-only or NULL-only.
- `INVALID_AGGREGATION_FIELD`: aggregation field without a numeric type.
- `WORKFLOW_FAILED`: criterion mismatch.

**Built-in field types**
- `state` and `transitionForLatestSave` (alias `previousTransition`): STRING.
- `id` and `transactionId`: UUID.
- `creationDate` and `lastUpdateTime`: ZONED_DATE_TIME.
- An empty built-in value is absent.

**Shipped artefacts:** no issue numbers in code, comments, errors, help or OpenAPI.

**Docker:** use only containers that your own test run starts through testcontainers. No connections to localhost services you did not start.

**Commands:** never `git stash`, never `-count=1`, never `make test-full` or `make race`.

**Test-running policy (narrowest tier per step)**
- SPI: `go test ./...` in the SPI worktree.
- cyoda-go, one package: `go test ./internal/<pkg>/...`.
- Plugins: `cd plugins/<name> && go test ./...`.
- E2E, one test: `go test -timeout 30m -run '<TestName>' ./internal/e2e/...`.
- Full local gate, at the end of each cyoda-go task: `make test`, full output to a file in the scratch directory, then read the summary.

**Pinning.** The controller does this between tasks, never the implementer:
1. Push the SPI branch.
2. In cyoda-go: `go get github.com/cyoda/cyoda-go-spi@<sha>`, then `make repin-plugins`, then `go mod tidy` in the root and in each plugin.
3. Commit as `chore: pin cyoda-go-spi to <sha7>`.
4. Locally the uncommitted `go.work` use line points at the SPI worktree; it is never committed.

## Review Focus

1. A mixed field `[ZONED_DATE_TIME, STRING]` holding both a date-time and text. A SQL backend answering a text leaf exactly would return the date-time rows. Task 6 must have a parity scenario with an exact-pushable operator: EQUALS, a text operator, and an ordering.
2. Sub-millisecond date values. `…00.0001Z` and `…00.0009Z` are different in a filter, in a group key and in `orderBy`. Covered by Task 2 (kernel), Task 5 (backends, SQL range rendering) and Task 6 (parity).
3. A number group key beyond float64, such as `123456789012345678901234567890`. It must come back with the exact digits, and EQUALS on the key must find the group. Covered by Task 4 (kernel) and Task 5 (each backend's native grouping, or its decline).
4. `transactionId IS_NULL` on writes made outside a transaction. It must be true on memory, SQLite and PostgreSQL, where the SQL columns hold `''`. Covered by Task 3 (kernel), Task 5 (backends) and Task 6 (parity).
5. An async search admitted on one schema and run on another. It is never an empty success. Covered by Task 7.

---

## SPI tasks

### Task 1: Typed admission and matching in the kernel

**Files**
- Modify (SPI):
  - `eval_leaf.go`, `prepared_filter.go`, `filter_match.go`, `filter.go`, `errors.go`, `parse_typed.go`;
  - `temporal_subtype.go`: delete the resolution graph (`upPaths`, the down-scale paths, `TemporalSubCondition` op mutation); keep `ParseTemporalSubtype` and `ClassifyTemporalString`;
  - `condition_filter.go`: delete `dataCoercion` and `FilterCoercion`;
  - `operand.go`, `CHANGELOG.md`.
- Test (SPI):
  - `eval_leaf_admission_test.go` (new);
  - `eval_leaf_test.go`, `temporal_subtype_test.go`, `prepared_filter_test.go`: the existing cases that encode a coercion are rewritten to the typed rule or deleted;
  - `spitest/pushdown_corpus.go`: the cases named in spec §6 are converted.

**Interfaces**

Produces:
- `func ExpandLeaf(op FilterOp, operand any, values []any, declared []DataType) (Expansion, error)`. The operand is the raw `Filter.Value`: `string`, `json.Number`, `bool`, or a Go integer or float (number).
- `var ErrOperandTypeMismatch = errors.New("operand type mismatch")`, wrapped in an `*OperandTypeMismatchError{Path string; Op FilterOp; OperandKind string; Declared []DataType}`. `errors.Is(err, ErrOperandTypeMismatch)` must hold, and `Error()` truncates the operand as `truncateOperand` does today.
- `Prepare` returns that error for an inadmissible leaf. It no longer calls `OperandString` except for text-operator fragments and patterns.
- `func StringTypeOf(s string, declared []DataType) (DataType, bool)` implements spec §3:
  - the `ClassifyTemporalString` type, if declared;
  - else `String`, if declared;
  - else `UUIDType` when declared and `uuid.Parse` accepts `s`;
  - else none.

Behaviour (spec §4.1–§4.3), all in the kernel:
- **Admission by operand kind.** A number has the declared numeric types. A bool has `Boolean`. A string has its `StringTypeOf` type.
- **Operators.** Text operators need a string operand and a declared `String`. Ordering applies to numbers, `String` and the date and time types.
- **Ranges.** A range needs both bounds of the same type.
- **Refused fields.** A NULL-only or empty `Declared` set is refused for any operator with an operand. IS_NULL and NOT_NULL are always admitted.
- **Matching.** A stored string is typed with `StringTypeOf` on the same `declared`. A positive operator compares only stored values of the operand's type. A present value of any other type, or an untyped one, is a non-match for a positive operator and a match for a negative one. Null or absent matches no binary operator.
- **Deleted.** The unreachable both-false branch for an unreadable stored number (`eval_leaf.go:463-471`) is deleted.

- [ ] **Step 1: Write the failing admission table test** `TestExpandLeaf_AdmissionTable` in `eval_leaf_admission_test.go`. It is table-driven over `{op, operand, declared, wantErr bool}`. Rows:
  - `EQUALS "7"` on `[Integer]`: error.
  - `EQUALS 7` (json.Number) on `[String]`: error.
  - `CONTAINS true` on `[String]`: error.
  - `EQUALS "true"` on `[Boolean]`: error.
  - `EQUALS json.Number("2024")` on `[Year]`: error.
  - `LESS_THAN "2024"` on `[ZonedDateTime]`: error.
  - `EQUALS "2024-01-01T10:00:00+02:00"` on `[LocalDateTime]`: error.
  - `EQUALS "2024-01-01T10:00:00"` on `[ZonedDateTime]`: error.
  - `GREATER_THAN true` on `[Boolean]`: error.
  - `CONTAINS "x"` on `[ZonedDateTime]`: error.
  - `CONTAINS "x"` on `[Integer]`: error.
  - `EQUALS 1` on `[Null]`: error.
  - `EQUALS 1` on `nil`: error.
  - `BETWEEN ["2024-01-01","zzz"]` on `[LocalDate, String]`: error.
  - Admitted, no error:
    - `EQUALS 7.5` on `[Integer]`;
    - `EQUALS "42"` on `[Integer, String]`;
    - `EQUALS 42` on `[Integer, String]`;
    - `LIKE "a%"` on `[String]`;
    - `GREATER_THAN "2024-06-01"` on `[LocalDate, String]`;
    - `EQUALS "2024-01-01T00:00:00Z"` on `[ZonedDateTime]`;
    - `IS_NULL` on `[Null]`;
    - `EQUALS "a"` on `[String]`.

  Assert `errors.Is(err, ErrOperandTypeMismatch)` for every error row.

- [ ] **Step 2: Run it.** `go test -run TestExpandLeaf_AdmissionTable ./...` (SPI). Expected: FAIL, because the signature still takes a string and the coercions admit the refused rows.

- [ ] **Step 3: Write the failing matching table test** `TestEvalLeaf_TypedMatching` over `{op, operand, declared, stored JSON, want bool}`. Rows:
  - `EQUALS 42` on `[Integer, String]`: stored `42` true; stored `"42"` false.
  - `EQUALS "42"` on the same field: stored `"42"` true; stored `42` false.
  - `GREATER_THAN "b"` on `[ZonedDateTime, String]`: stored `"2024-01-01T00:00:00Z"` false; stored `"c"` true.
  - `CONTAINS "2024"` on `[ZonedDateTime, String]`: stored `"2024-01-01T00:00:00Z"` false; stored `"x2024"` true.
  - `NOT_CONTAINS "2024"` on the same field: stored `"2024-01-01T00:00:00Z"` true.
  - `GREATER_THAN "2024-06-01"` on `[LocalDate, String]`: stored `"hello"` false.
  - `NOT_EQUAL 5` on `[Integer]`: stored `"hello"` (untyped) true; stored `null` false.
  - `EQUALS 5` on `[Integer]`: stored `"5"` false.

- [ ] **Step 4: Run it.** Expected: FAIL.

- [ ] **Step 5: Implement.** Change `ExpandLeaf`, `prepareNode`, `expandCompare`, `expandBetween` and `evalCompare` as described in Behaviour. `OperandString` stays exported, and its doc says "text-operator fragments and patterns only". Delete `FilterCoercion`, `Filter.Coercion`, `dataCoercion`, the temporal resolution graph, and every caller of these. The `Expansion` keeps one family per operand type.

- [ ] **Step 6: Convert the conformance corpus** (`spitest/pushdown_corpus.go`).
  - Every case named in spec §6 whose operand is now refused leaves the Search corpus.
  - It becomes a row in a new `spitest` admission check, `PrepareRefusesMismatchedOperands`, run by the Searcher suite. Each row asserts that `spi.Prepare` returns `ErrOperandTypeMismatch`.
  - Cases still admissible keep their rows, with the expected matches recomputed by the typed rule.
  - The generators and `FuzzPushdown` emit only admissible operands. They use the operand kind of a declared type.

- [ ] **Step 7: Run.** `go test ./...` (SPI). Expected: PASS.

- [ ] **Step 8: CHANGELOG.** Add an SPI `CHANGELOG.md` **Breaking** entry: "`ExpandLeaf` takes the operand with its JSON kind; operands that fit no declared type are refused with `ErrOperandTypeMismatch`; `FilterCoercion` removed (notified: cyoda/cyoda-go-cassandra#126)". Commit as `feat!: typed operand admission and matching`.

### Task 2: Full-precision dates and times

**Files**
- Modify (SPI): `temporal_subtype.go`, `temporal.go`, `eval_leaf.go`, `pushdown.go`, `order_compare.go`, `filter_match.go`, `CHANGELOG.md`.
- Test (SPI): `temporal_precision_test.go` (new), `order_compare_test.go`, `spitest/pushdown_corpus.go`.

**Interfaces**

Produces:
- `func (tv TemporalValue) At() time.Time`: full precision. A zone-less type is read on the UTC wall clock; ZONED_DATE_TIME keeps its instant. It replaces `Millis()`, which is deleted.
- `type TemporalSubCondition struct { Type DataType; At time.Time; Op FilterOp }`
- `type TemporalRange struct { Type DataType; Lo, Hi time.Time }`
- `func CompareTemporal(op FilterOp, stored, cmp time.Time) bool`. `ParseTemporalMillis` is deleted.
- In `order_compare.go`, meta dates and data-field dates under `OrderTemporal` order at full precision (spec §4.7).

- [ ] **Step 1: Failing test.** `TestTemporal_FullPrecision`. Rows:
  - `EQUALS "2024-01-01T00:00:00Z"` vs stored `"2024-01-01T00:00:00.0009Z"`: false.
  - `GREATER_THAN "2024-01-01T00:00:00.0005Z"` vs stored `"…00.0007Z"`: true.
  - `EQUALS "2024-01-01T01:00:00+01:00"` vs stored `"2024-01-01T00:00:00Z"`: true.
  - `EQUALS "10:00:00.000000001"` on `[LocalTime]` vs stored `"10:00:00"`: false.
- [ ] **Step 2: Failing test.** `TestOrderTemporal_SubMillisecondOrders`: two meta dates 1µs apart order by time, not by entity id.
- [ ] **Step 3: Run.** Expected: FAIL.
- [ ] **Step 4: Implement** the full precision described above.
- [ ] **Step 5: Corpus.** Add the `SubMillisecondDates` cases to the Searcher corpus (filter EQUALS and ordering over `[ZonedDateTime]` data values 100ns apart). Update every case that relied on the floor.
- [ ] **Step 6: Run.** `go test ./...` (SPI). Expected: PASS.
- [ ] **Step 7: CHANGELOG.** Breaking entry: "temporal values compare at full precision; `Millis`, `ParseTemporalMillis` removed; `TemporalSubCondition.At`, `TemporalRange.Lo/Hi` are `time.Time`". Commit as `feat!: full-precision temporal comparison`.

### Task 3: Built-in fields and the pushdown view

**Files**
- Modify (SPI): `condition_filter.go` (`lifecycleToFilter`), `filter_match.go` (`metaGjsonResult`, `extractFilterMetaValue`), `pushdown.go` (`LeafView`, `viewOf`), `CHANGELOG.md`.
- Test (SPI): `condition_filter_test.go`, `filter_match_test.go`, `pushdown_test.go`, `spitest/pushdown_corpus.go`.

**Interfaces**

Produces:
- `lifecycleToFilter` stamps `Declared`:
  - `[UUIDType]` for `id` and `transactionId`;
  - `[String]` for `state`, `transitionForLatestSave` and `previousTransition`;
  - `[ZonedDateTime]` for `creationDate` and `lastUpdateTime`.
- The meta bridge reports `""` for `transactionId`, `state` and `transitionForLatestSave` as absent.
- `LeafView` gains:
  - `OperandType DataType`: the operand's type for LeafCompare and LeafBetween; `String` for LeafStringOp; zero for LeafUnary.
  - `Declared []DataType`: a copy.
  - `func (l LeafView) TextAmongDates() bool`: true when the leaf compares as `String` (a text operator, or `OperandType == String`) and `Declared` also holds a date or time type.
- The `LeafView` doc sentence "A String condition or range applies to all stored text, also text that reads as a date …" is replaced by the typed rule. A backend may classify such a leaf as `LeafExact` only if its SQL excludes stored strings that `StringTypeOf` types as a date. Otherwise it is at most `LeafSuperset`.

- [ ] **Step 1: Failing tests.**
  - `TestLifecycle_TypedMetaFields`:
    - `state EQUALS 5`, `id STARTS_WITH "ab"` and `creationDate LESS_THAN "2024"` → `ErrOperandTypeMismatch` from `Prepare`.
    - `id EQUALS "<UPPERCASE uuid>"` matches the lowercase stored id.
  - `TestMeta_EmptyIsAbsent`: `transactionId IS_NULL` is true for `EntityMeta{TransactionID: ""}`; `transactionId NOT_EQUAL <uuid>` is false for it.
  - `TestLeafView_TextAmongDates`: true for `CONTAINS` on `[ZonedDateTime, String]` and for `EQUALS "abc"` there. False for `EQUALS "2024-01-01T00:00:00Z"` there, and for `CONTAINS` on `[String]`.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement** as described in Interfaces.
- [ ] **Step 4: Corpus.** Add `MixedTextAndDates` cases: a field `[ZonedDateTime, String]` holding `"2024-01-01T00:00:00Z"` and `"2024x"`, under `EQUALS "2024x"`, `CONTAINS "2024"`, `GREATER_THAN "2"` and `NOT_CONTAINS "2024"`. Add `EmptyTransactionId`: IS_NULL and NOT_NULL on `transactionId`.
- [ ] **Step 5: Run.** `go test ./...` (SPI). Expected: PASS.
- [ ] **Step 6: CHANGELOG and commit.** Breaking entry: "built-in fields typed; empty built-ins are absent; `LeafView` carries `OperandType`/`Declared`". Commit as `feat!: typed built-in fields and pushdown view`.

### Task 4: Typed group keys

**Files**
- Modify (SPI): `grouped_values.go`, `grouped_aggregator.go` (`GroupExpr`, `GroupKeyEntry` doc), `errors.go`, `CHANGELOG.md`.
- Test (SPI): `grouped_values_test.go`, `spitest/grouped_aggregator.go`.

**Interfaces**

Produces:
- `GroupExpr` gains `Declared []DataType`: the group-by path's declared types, stamped by the caller.
- `func GroupKeyValue(g GroupExpr, e *Entity) (any, error)` returns a key under spec §5.1 and the Global Constraints:
  - `json.Number` canonical, `bool`, `string` (STRING text, or a canonical date, or a lowercase UUID), or `nil`;
  - `ErrStaleSchema` for a date-shaped string whose date type is not declared, when STRING is not declared either.
- `var ErrStaleSchema = errors.New("stored value outside the declared schema")`
- `func CanonicalNumberKey(raw string) (json.Number, error)`: one exact spelling per value. `5`, `5.0` and `5e0` give `5`; `-0` gives `0`. It is a valid JSON number.
- `func CompareGroupKeyValue(a, b any) int`: `nil` < `false` < `true` < numbers by exact value < strings by bytes.

- [ ] **Step 1: Failing test** `TestGroupKeyValue_Typed`:
  - `5`, `5.0` and `5e0` → `json.Number("5")`.
  - `"5"` → `"5"`.
  - `true` → `true`.
  - `123456789012345678901234567890` → the same digits.
  - `"2024-01-01T01:00:00+01:00"` on `[ZonedDateTime]` → `"2024-01-01T00:00:00Z"`.
  - `"2024-01-01T00:00:00.5Z"` → `"2024-01-01T00:00:00.5Z"`.
  - `"2024-01-01T10:00"` on `[LocalDateTime]` → `"2024-01-01T10:00:00"`.
  - An object → `nil`.
  - `"2024-01-01"` on `[Year]` → `ErrStaleSchema`.
  - `"2024-01-01"` on `[Year, String]` → `"2024-01-01"`.
  - State `""` → `nil`.
- [ ] **Step 2: Failing test** `TestCompareGroupKeyValue_Order`: sorting `["b", json.Number("10"), nil, true, json.Number("9"), false, "a"]` gives `[nil, false, true, 9, 10, "a", "b"]`.
- [ ] **Step 3: Run.** Expected: FAIL.
- [ ] **Step 4: Implement.**
- [ ] **Step 5: Conformance.** In `spitest/grouped_aggregator.go`, a backend's native grouping is checked against the tally with typed keys. Add fixture rows `5`, `5.0`, `"5"`, `true` and a 30-digit number.
- [ ] **Step 6: Run.** `go test ./...` (SPI). Expected: PASS.
- [ ] **Step 7: CHANGELOG and commit.** Breaking entry. Commit as `feat!: typed group keys`.

After Task 4 the controller pushes the SPI branch and pins cyoda-go (Global Constraints). The controller pins the SPI after Task 4. Each plugin module then builds on its own in Task 5; the root module builds again after Task 6.

---

## cyoda-go tasks

### Task 5: Storage plugins on the typed kernel

**Files**
- Modify:
  - `plugins/postgres/query_planner.go`, `plugins/postgres/searcher.go`, `plugins/postgres/grouped_stats.go`;
  - `plugins/sqlite/query_planner.go`, `plugins/sqlite/searcher.go`, `plugins/sqlite/grouped_stats.go`;
  - `plugins/memory/grouped_stats.go` (`encodeGroupKey`) and any other file that no longer compiles;
  - a new PostgreSQL migration only if a SQL function must change (see below).
- Test: each plugin's existing unit tests, and the spitest conformance each plugin already runs.

**Interfaces**

Consumes: Tasks 1–4 (SPI surface), pinned by the controller.

Produces: the three plugins pass the SPI conformance (`Searcher/*`, `GroupedAggregator/*`, PushdownSoundness, the pushdown corpus) with the new SPI.

Rules the plugins must follow (spec §4.4, §4.5, §4.7, §5.4):
- An operand the kernel refuses makes `Search` fail with an error that wraps `spi.ErrOperandTypeMismatch` with `%w`.
- Date leaves compare at full precision. A SQL comparison coarser than the operand is `LeafSuperset` only if it rounds outward. The meta columns (microseconds) can be exact for an operand at microsecond precision or coarser. An operand with a bound outside the column's range is handled by the kernel's outward-rounding rule, never by wrapping.
- A leaf with `TextAmongDates()` is `LeafExact` only when the SQL excludes strings that the kernel types as dates; otherwise it is `LeafSuperset`.
- `id` and `transactionId` compare by the canonical text of the UUID operand.
- An empty `state`, `transactionId` or `transitionForLatestSave` (`''` in the column) reads as absent in every predicate, IS_NULL and NOT_NULL included.
- `ORDER BY` on meta dates does not floor to milliseconds. A data-field sort under `OrderTemporal` renders exactly or is left to the engine; say which in the report.
- Native grouping returns typed keys equal to the tally (`spi.GroupKeyValue`), or declines. Numbers group by exact value. A group-by path that declares a date or time type declines, unless the plugin can render the canonical key exactly. `encodeGroupKey` and every bucket encoder carry a type tag.

PostgreSQL functions: the millisecond helper from migration `000005` is dropped in a new up migration if nothing uses it any more, with a down migration that restores it.

- [ ] **Step 1: Compile.** Make each plugin build against the new SPI. Run each plugin's suite and record every failure, with its cause, in the report.
- [ ] **Step 2: Fix by rule.** For each failure, decide from the rules above, fix it, and add a unit test in the plugin where the conformance does not already cover the case: a sub-microsecond operand on a meta date, a NOT_CONTAINS over a mixed text-and-date field, an empty `transactionId` under NOT_EQUAL, and a 30-digit number as a group key.
- [ ] **Step 3: Run.** `go test ./...` in each plugin. Expected: PASS. PostgreSQL uses testcontainers.
- [ ] **Step 4: Commit** one commit per plugin: `fix(postgres): typed values`, `fix(sqlite): typed values`, `fix(memory): typed values`.

### Task 6: Validator, workflow criteria and sort on the typed kernel

**Files**
- Modify:
  - `internal/domain/search/condition_type_validate.go`: replace `operandParsesDeclared`, `rangeBoundsParseTogether` and the lifecycle branch with a kernel admission call;
  - `internal/domain/search/condition_validation.go`: refresh once on a type mismatch;
  - `internal/domain/search/orderclass.go`, `orderresolve.go`: fold to text only for a field with several string-kind types; set `OrderSpec.Type`; delete `spi.IsTemporalMetaField` use if it becomes unused;
  - `internal/domain/workflow/criterion_eval.go`, `criterion_tree.go`: evaluate with `spi.ConditionToFilter` + `spi.Prepare`;
  - delete `internal/match`, moving any still-used helper next to its caller;
  - `internal/domain/entity/grouped_stats_service.go`: compile against `GroupKeyValue(…) (any, error)` and set `GroupExpr.Declared`;
  - `e2e/parity/*.go`, `registry.go`, `registry_count_test.go`.
- Test:
  - `internal/domain/search/condition_type_validate_test.go` and the other search tests that encode coercion;
  - `internal/domain/workflow/criterion_eval_test.go`;
  - `internal/e2e/search_operand_type_test.go` (new), `internal/e2e/criterion_operand_type_test.go` (new), `internal/e2e/search_boundary_test.go`;
  - parity as listed below.

**Interfaces**

Consumes: Tasks 1–5.

Produces:
- `search.ValidateConditionValueTypes(fields, cond) error` keeps its signature. A kernel `ErrOperandTypeMismatch` maps to `CONDITION_TYPE_MISMATCH` (check it before `ErrUnevaluableLeaf`). The container-path and unknown-path rows stay `INVALID_FIELD_PATH`. The 400 detail names the field the client sent: an alias such as `previousTransition` is named as sent, not as its canonical name.
- `ValidateConditionForModel` refreshes the model once when the type step fails, as it does for a missing path.
- Workflow criteria hold an `spi.PreparedFilter`. `internal/match` no longer exists.

- [ ] **Step 1: Failing tests (unit).**
  - In `condition_type_validate_test.go`: the spec §4.1 path table (absent → `INVALID_FIELD_PATH`; container with operand → `INVALID_FIELD_PATH`; container IS_NULL accepted; NULL-only with operand → `CONDITION_TYPE_MISMATCH`; NULL-only IS_NULL accepted) and one refused row per operand kind.
  - A refresh test with a fake model store whose first read is `[Year]` and second is `[Year, String]`: `CONTAINS "x"` is admitted after one refresh.
  - The existing tests that assert acceptance of coercions are rewritten to expect refusal: `TestSearch_StringFieldWithNumericValue_Accepted`, `IntegerFieldWithStringValue`, the `"true"` on BOOLEAN case, and the state-any-operand case.
- [ ] **Step 2: Failing tests (e2e).**
  - `internal/e2e/search_operand_type_test.go` asserts 400 `CONDITION_TYPE_MISMATCH` for `EQUALS "7"` on a number field on direct search, async submit, conditional delete and the grouped-stats condition; `state EQUALS 5`, `id STARTS_WITH "ab"` and `creationDate LESS_THAN "2024"` → 400; a NULL-only field with an operand → `CONDITION_TYPE_MISMATCH`; `transactionId IS_NULL` → 200.
  - `internal/e2e/criterion_operand_type_test.go` asserts 400 `WORKFLOW_FAILED` with the mismatch in the detail for entity create, entity update, manual transition, transitions query and an automated cascade.
  - `TestQuotedNumber_SameOnEverySurface` becomes `TestQuotedNumber_RefusedOnEverySurface`.
- [ ] **Step 3: Run** `go test ./internal/domain/search/... ./internal/domain/workflow/...` and the new e2e files. Expected: FAIL.
- [ ] **Step 4: Implement** the changes listed under Files.
- [ ] **Step 5: Parity.** Rewrite the coercion scenarios to the typed rule: `SearchQuotedNumber` → `SearchQuotedNumberRefused`; `SearchQuotedNumberOnMixedField` (each kind sees only its stored kind); `SearchUnquotedOperandOnTextField` (refused); `SearchDateOperandOnMixedField`; `SearchPolymorphicIntStringExpansion`; `SearchStringOpsCaseSensitivityAndNonTextual`; the poly part of `SearchUnsatisfiableComparisonPolarity`; `SearchCoarseDateOnMeta` (refused); `GroupedStats_MixedValues` to typed keys. Add `SearchMixedTextAndDates` on `[ZONED_DATE_TIME, STRING]` with EQUALS, CONTAINS, GREATER_THAN and NOT_CONTAINS; `SearchSubMillisecondDates`, filter and `orderBy` on a data date, including two offsets of one instant; `SearchEmptyTransactionId`. Update the search-sort scenario and `TestSortEntities_SubMillisecondTemporalTie` to full precision. Register the new scenarios and bump `registry_count_test.go`.
- [ ] **Step 6: Run** the touched packages, the two e2e files, then `make test` with output to a file. Expected: PASS, 0 failed.
- [ ] **Step 7: Commit** in logical commits: `fix(search): operands must fit a declared type`; `refactor(workflow): criteria evaluate with the SPI kernel; delete internal/match`; `test(parity): typed operand scenarios`.

### Task 7: Async jobs and gRPC conditions

**Files**
- Modify: `internal/domain/search/service.go` (`runAsyncJob`), `internal/grpc/search.go`.
- Test: `internal/domain/search/service_async_test.go`, `internal/grpc/search_test.go`, `internal/e2e/async_search_failure_reason_test.go`.

**Interfaces**

Consumes: Task 6.

- [ ] **Step 1: Failing tests.**
  - Async: a job whose condition the run's schema refuses after a refresh fails, with reason code `CONDITION_TYPE_MISMATCH`, and is never `SUCCESSFUL` with zero rows. Unit test with a fake schema source whose read at run time refuses.
  - gRPC: a direct search and a snapshot search with `EQUALS 12345678901234567890123` on a number field. The kernel receives `json.Number("12345678901234567890123")`, asserted through a stored entity holding that value and matched. A refused leaf on each gives the envelope `Success=false`, `Error.Code=CONDITION_TYPE_MISMATCH`. Also: gRPC entity create and transition with a mismatched criterion give `Error.Code=WORKFLOW_FAILED`.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Decode gRPC conditions with numbers preserved (`decoder.UseNumber()` or `strictjson` with `PreserveNumbers`) and no float round trip.
  - `runAsyncJob` maps `ErrOperandTypeMismatch` to the job failure reason.
- [ ] **Step 4: Run.** `go test ./internal/grpc/... ./internal/domain/search/...` and the async e2e file. Expected: PASS.
- [ ] **Step 5: Commit** as `fix(search): async refusal and exact gRPC operands`.

### Task 8: Grouped statistics: typed keys, order and path rules

**Files**
- Modify:
  - `internal/domain/entity/grouped_stats_accumulator.go` (`buildGroupKey`, `compareGroupKey`);
  - `grouped_stats_service.go`: stamp `GroupExpr.Declared`; retry once on `ErrStaleSchema`, then 500;
  - `grouped_stats_validation.go` and `grouped_stats_handler.go`: the spec §5.3 path table;
  - `grouped_stats_types.go`;
  - `api/openapi.yaml` (`GroupKeyEntry.value`, default alias text), then `go generate ./api`;
  - `e2e/parity/grouped_stats.go`, `search_boundary.go` (`GroupedStats_MixedValues`).
- Test:
  - `grouped_stats_accumulator_test.go`, `grouped_stats_service_test.go`, `grouped_stats_validation_test.go`;
  - `internal/e2e/grouped_stats_test.go`.

**Interfaces**

Consumes: Task 4 (`GroupKeyValue`, `CompareGroupKeyValue`, `CanonicalNumberKey`, `ErrStaleSchema`).

Produces: `GroupKeyEntryWire.Value` holds `json.Number`, `bool`, `string` or `nil`, and is marshalled as such.

- [ ] **Step 1: Failing tests.**
  - Accumulator: `5` and `"5"` are two buckets; `5` and `5.0` are one; keys `9` < `10`.
  - Validation: groupBy on a container-only path or a NULL-only path → `INVALID_GROUP_BY_PATH`; `sum` on a STRING field → `INVALID_AGGREGATION_FIELD`.
  - Service: `ErrStaleSchema` on the first run and success after a refresh; a persistent `ErrStaleSchema` → 500.
  - e2e:
    - the response JSON carries `{"value": 5}` and `{"value": "5"}` as two groups;
    - one test per §5.3 error row;
    - EQUALS on a returned number key and on a returned date key counts the same as the group.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement.**
  - The tally keys with `GroupKeyValue` and sorts with `CompareGroupKeyValue`; buckets are told apart by a type-tagged encoding.
  - The native path of the plugins is Task 5's; this task only consumes it.
- [ ] **Step 4: Parity.** Rewrite `GroupedStats_MixedValues`: keys `true`, `false`, `5` (number), `"5"` (string), `null`. Add `GroupedStats_TypedKeys`: `5`/`5.0`/`5e0` in one group; a 30-digit number; a ZONED_DATE_TIME at two offsets of one instant; ordering.
- [ ] **Step 5: Run.** The touched packages, the e2e file, then `make test`. Expected: PASS.
- [ ] **Step 6: Commit** as `fix(stats): typed group keys`.

### Task 9: Documentation

**Files**
- Modify:
  - help: `cmd/cyoda/help/content/predicates.md`, `search.md`, `crud.md`, `workflows.md`;
  - help errors: `errors/CONDITION_TYPE_MISMATCH.md`, `errors/INVALID_AGGREGATION_FIELD.md`, `errors/INVALID_GROUP_BY_PATH.md`, `errors/INVALID_FIELD_PATH.md`, `errors/INVALID_CONDITION.md`;
  - `internal/common/error_codes.go` comments;
  - `docs/cloud-parity/operator-semantics.md`, `grouped-statistics.md`, `README.md`;
  - `CHANGELOG.md` (Fixed);
  - the exact-pushdown design's bug table (`docs/superpowers/specs/2026-12-08-442-exact-pushdown-design.md`);
  - `COMPATIBILITY.md`.

Steps:
- [ ] **Step 1: Find the stale sentences.** `grep -rn -i 'treated the same\|treated identically\|upscale\|share the bucket\|share a bucket\|asText\|millisecond' cmd/cyoda/help docs/cloud-parity internal/common/error_codes.go`. Save the list. Every hit that states a conversion or the millisecond floor is rewritten.
- [ ] **Step 2: Rewrite.** Each topic states the client rules of spec §4–§5:
  - the `NOT_CONTAINS "2024"` example;
  - `NOT_EQUAL` against `NOT(EQUALS)`;
  - full precision;
  - typed group keys and their order;
  - the error tables.

  State rules and what a client can do, never storage internals.
- [ ] **Step 3: Verify.** Re-run the Step 1 grep. Expected: no hit that states a conversion or a floor. Run `go test ./cmd/cyoda/...` (the help tests). Expected: PASS.
- [ ] **Step 4: CHANGELOG and COMPATIBILITY.** Add a `CHANGELOG.md` **Fixed** entry:
  - operands must fit a declared type;
  - built-in fields typed;
  - strict and full-precision dates;
  - typed group keys;
  - aggregation and groupBy path checks;
  - gRPC exact numbers.

  Update the `COMPATIBILITY.md` row for the SPI pin.
- [ ] **Step 5: Commit** as `docs: typed values`.

### Task 10: PostgreSQL 18 as the baseline

`cyoda_try_float8`, and `cyoda_number_text` which calls it, catch an exception
and are `PARALLEL SAFE`. PostgreSQL allows that from version 17 on; on 14 to 16
a parallel plan over them can fail. PostgreSQL 18 is the version cyoda-go is
built and tested on.

**Files**
- Modify:
  - every `postgres:17-alpine` and `postgres:16-alpine` image: `.github/workflows/ci.yml`, `.github/workflows/helm-chart-ci.yml`, `cmd/cyoda/migrate_test.go`, `e2e/parity/postgres/fixture.go`, `e2e/parity/postgres/multinode_fixture.go`, `e2e/parity/txsearchryw/main_test.go`, `internal/e2e/e2e_test.go`, `internal/testpg/testpg_test.go`, `plugins/postgres/main_test.go`, `scripts/preflight-docker.sh`, and the compose files in `scripts/` and `examples/`;
  - the stated versions: `docs/plugins/POSTGRES.md`, `docs/plugins/README.md`, `docs/PRD.md`, `docs/ARCHITECTURE.md`, `scripts/multi-node-docker/README.md`.

Steps:
- [ ] **Step 1: List the places.** `git grep -n -i -E 'postgres:1[0-9]|postgres(ql)? ?1[0-9]'`, without `docs/superpowers`. Save the list.
- [ ] **Step 2: Move the images to `postgres:18-alpine`.** The 18 image keeps its data under `/var/lib/postgresql`, not `/var/lib/postgresql/data`: change the volume mounts of the compose files accordingly.
- [ ] **Step 3: State the version.** "PostgreSQL 18" is the baseline; 17 is the oldest version the functions allow. Remove the advice that applies only to 14.
- [ ] **Step 4: Verify.** Run `plugins/postgres`, then `make test`. Expected: PASS. The Step 1 search shows no older version outside measurements that name the version they were made on.
- [ ] **Step 5: Commit** as `chore(postgres): PostgreSQL 18 is the baseline`.

---

### Task 11: The engine's async search runner (spec §4.8)

**Spec:** §4.8, with its rows in §6, §7.1, §7.2 and §8. The spec is the
requirement; this task names files and order only.

**Files:**
- SPI (`../cyoda-go-spi/.worktrees/pushdown-plan`): `search_store.go`
  (`AsyncSearchRunner`, `PreparedJob`, the replaced marker, rewritten
  obligation and `SearchJob.Condition` note), `plugin.go`
  (`WithAsyncSearchRunner`, `FactoryConfig.AsyncSearchRunner`), `errors.go`
  (`ErrSearchCeilingExceeded`, `ErrRecoveredPanic`, the widened
  `ErrSearchResultLimitExceeded` doc), `spitest/` (the self-executing
  conformance suite with a stub runner), `CHANGELOG.md`.
- cyoda-go: `internal/domain/search/` (the runner over the caching factory
  and the health latch; the core shared with `runAsyncJob`;
  `FailureReason`; `GetAsyncStatus` without the store-type check;
  `jobFailureFallback` deleted; the ceiling sentinel in place of
  `searchCeilingExceeded`), `plugins/postgres/ceilings.go` (wrap the
  sentinel), `app/app.go` (build the runner before `NewFactory`, pass the
  option, bind before `Start`), the parity registry (typed-value scenarios
  also through async search), the docs and tests §8 lists,
  `COMPATIBILITY.md`, `CHANGELOG.md`.

**Interfaces:** as §4.8 names them.

- [ ] SPI: failing tests for the new types and the conformance suite (run
      against a stub self-executing store in the SPI's own tests), then the
      SPI change; `go test ./...`, `go vet ./...`; commit.
- [ ] cyoda-go: failing runner and service tests from §7.2's row (each shown
      RED), then the runner, the shared core, the wiring and the deletions;
      the async parity variants; the doc and test updates of §8.
- [ ] Verify: SPI tests; the three plugin modules and the root built against
      the SPI worktree through a scratch go.work; the touched packages; the
      named parity scenarios; `make test` with the scratch go.work; output to
      a file. No `make test-full`, `make race` or `-count=1` (except parity on
      postgres).
- [ ] Commit (SPI and cyoda-go separately); the controller pushes the SPI and
      re-pins.

## After the tasks (controller)
- Final whole-branch review and the `cyoda-go-security-audit` on the exact head.
- Push. CI green on the printed check list.
- Ask Paul to approve the merges.

**Notices: draft them, post only with Paul's OK**
- an update to cyoda/cyoda-go-cassandra#126;
- a Cloud CaaS ticket (operand typing; the 500 for text operators on number fields; full-precision dates);
- the PR #761 body, adding `Closes #487` and `Closes #480`, each on its own line.
