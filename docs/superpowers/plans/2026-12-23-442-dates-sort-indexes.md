# Dates in Entity Data, the Kernel's Numeric Sort, and Operator Indexes — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A date condition on entity data is pushed to SQL through an indexable date key; both SQL backends sort numbers exactly as the kernel does; every documented operator index is used and survives maintenance; and the choices the spec leaves to measurement are made on the harness.

**Architecture:** One date key per backend (`cyoda_date_key`: PL/pgSQL calling only `pg_catalog` on PostgreSQL, a deterministic Go function on SQLite) serves conditions and sorts, replacing `cyoda_date_order`. One numeric sort key per backend gives the kernel's sort value. The PostgreSQL renderer takes the document root as a parameter, so index-matchable expressions read the stored column and `readsDocument` is retired. Golden, plan and maintenance tests pin all of it.

**Tech Stack:** Go 1.27.5, cyoda-go-spi (`main`, pseudo-pinned), PostgreSQL 18 (`postgres:18-alpine` and `postgres:18`), SQLite 3.54.1 (ncruces/go-sqlite3), the manual perf harness (`//go:build perf`).

**Spec:** `docs/superpowers/specs/2026-12-08-442-exact-pushdown-design.md` — this plan covers D5, D7, D9 (the §5.3 measurement), D10, §1 items 5 and 7, §5.5, §5.7, §7, §8.1 (dates and sort numbers), §8.2 V16/V17, §9, and the date, sort and index rows of §10 and §11. Plan 2 (`2026-12-23-442-unique-keys-typed-and-lookup.md`) covers unique keys.

## Global Constraints

- `cyoda_date_key(<value>, '<T>')`: `<T>` a SQL literal type name (`YEAR`, `YEAR_MONTH`, `LOCAL_DATE`, `LOCAL_TIME`, `LOCAL_DATE_TIME`, `ZONED_DATE_TIME`), never a bind parameter, never the enum integer.
- PostgreSQL date key: `numeric` = seconds·10^9 + nanoseconds since 1970 of `TemporalValue.At()`; NULL for another type's value, a non-string, JSON null, an absent path. SQLite date key: BLOB = seconds with the sign bit flipped, then nanoseconds, big-endian (the encoding `sqlDateOrder` uses today).
- Numeric sort key, a JSON number x: `+Infinity` iff `x ≥ 2^1024 − 2^970`, `-Infinity` iff `x ≤ −(2^1024 − 2^970)`, `0` (never `-0`) iff `|x| ≤ 2^-1075`, else `|x|::numeric::float8` negated for a negative x (musl misrounds some negative subnormals converted directly); NULL for anything else. SQLite: `spi.NumberSortValue` of the verbatim literal.
- Sort shape for every class (spec D13, §5.8): the class's own key `[DESC] NULLS LAST` (numbers: the numeric sort key; text: `cyoda_string_key`; booleans: `cyoda_bool_key`; date type T: `cyoda_date_key`), then the stray tail (kind rank 1 number, 2 string, 3 boolean, 4 object/array ascending NULLS LAST in both directions; stray number `NumberSortValue`, stray string bytes, stray boolean, each `[DESC] NULLS LAST`; every tail term NULL for an own value, absent and null), then the entity id.
- Every PostgreSQL function an index can name is IMMUTABLE PARALLEL SAFE, total (never raises), and calls only `pg_catalog` (or is `BEGIN ATOMIC`). Every SQLite one is registered DETERMINISTIC|INNOCUOUS on every connection.
- `cyoda_date_order` is removed on both backends.
- No automatic indexes. No new error codes. No issue numbers or history in code, comments, errors or help.
- No performance claim or choice without a harness measurement on the benchmark profile (one tenant, PG 18 on disk; tiers M and L).
- SPI: no tag; PR into SPI `main`; pseudo-pin.

## Test-running policy

As Plan 2: T0 one test per RED/GREEN; T1 one module once per task (log to the scratchpad); T2 named parity scenarios per backend; `internal/e2e` with a selector for the task's tests only; T3 `make test` once in Task 8; CI is the full suite. The harness runs by hand only (`cd plugins/postgres/perf && go test -tags perf -run '^TestPerf$' -count=1 -timeout 0 -v . > <scratchpad>/perf-<run>.log 2>&1`); measurement steps say which statements and tiers. Reviewers run no suites and no harness.

## Review Focus

1. **A date range on a field declared `[LOCAL_DATE, STRING]`** holding `"hello"`, `"2024-06-01"` and a zoned string — only the local dates are compared; the text and the zoned string are not selected. Task 3 (corpus case `DateKeyMixedField`) and Task 4.
2. **A descending date sort with `LIMIT`** over values that are not dates of T, absent and null — dates first (newest first), then the others by text descending, absent and null last; identical to the kernel. Task 3/4 (`TestDateSort_MatchesKernel`, both directions).
3. **A numeric sort inside a SQLite transaction** with buffered writes — the merged order equals the committed order rules (`LessByOrder`). Task 4 (`TestNumberSort_InTxMatchesKernel`).
4. **An operator who created a documented index, then the plugin is upgraded** — `REINDEX` and `ANALYZE` succeed with numbers, strings, booleans, nulls, objects and every date type stored at the path. Task 6 (maintenance test).
5. **A point-in-time search and an async search with a date condition** — same rows as the kernel; the stored-column placement does not apply there. Task 5 (`TestDocRoot_PointInTimeUnchanged`) and the corpus's point-in-time sample.

## Streams

- **A (harness):** Task 1 — independent, its own PR into `release/v0.10.0`, first. Its baseline is needed by Tasks 5 and 7.
- **B (SPI):** Task 2 — SPI branch `feat/date-key-number-sort` from `main`; PR into `main`, pin.
- **C:** Tasks 3 (PostgreSQL) and 4 (SQLite) after the pin, in parallel worktrees. Task 5 after 3. Task 6 after 3, 4, 5. Task 7 after 1 and 6. Task 8 last.
- Plan 3's feature PR may share the branch with Plan 2's or follow it; Plan 2's SPI PR merges first if both are open (both touch `spitest`).

---

### Task 1: The perf harness, rebased and fixed; a new baseline

**Files (branch `perf/harness`, worktree `.claude/worktrees/perf+harness`):**
- Modify: `plugins/postgres/perf/generate_test.go`, `gensql_test.go` (metadata columns), `plugins/postgres/perf/shape_test.go:196` (the `wall_within_1s` profile property), `plugins/postgres/perf/measure_test.go:254-256` (`literals()`), `plugins/postgres/perf/README.md`
- Delete: `plugins/postgres/perf/overlays/state_coalesce_index.sql`, `.down.sql`

- [ ] **Step 1:** `git rebase origin/release/v0.10.0` (the branch sits on 51db79f9; #489 and #761 landed since). Resolve conflicts; `go vet -tags perf ./plugins/postgres/perf/...` clean.
- [ ] **Step 2: Failing tests (run with `-tags perf`, no Docker needed for these):** `TestGenSQL_WritesMetaColumns` (the generated entity insert names every metadata column of migration 000019 and leaves `_meta` out of `doc`); `TestLiterals_EmptyStringIsNotNull` (`literals([]any{""})` renders `''`, not `NULL`); `TestShapeProfile_NoWallBound` (the row profile the shape check compares between the plugin's tenant and the generated tenant holds `wall_before_stamp` and no bound on `transaction_time − wall_clock_time`: the plugin guarantees the order, not a gap, and the gap grows under load).
- [ ] **Step 3:** Run → FAIL. **Step 4:** Fix: generator writes the columns as the plugin's own `Save` does; `literals()` binds an empty string explicitly as text (`pgtype.Text{String: "", Valid: true}`); remove `wall_within_1s` from the profile. Delete the overlay and its README row. **Step 5:** Run → PASS.
- [ ] **Step 6: Baseline.** Tiers M and L, scenario `single`, `CYODA_PERF_KEEP=1`, `CYODA_PERF_REPS=5`, cold. Copy each `report.md` and `results.json` to `/Users/paul/.claude/projects/-Users-paul-go-projects-cyoda-light-cyoda-go/handoff-2026-12-07/perf-baseline/v0.10.0-<tier>/`. Keep the containers for Tasks 5 and 7.
- [ ] **Step 7: Commit** (`perf: harness on metadata columns; empty-string binds; wall tolerance`), push, PR into `release/v0.10.0`, CI green (the harness is outside every CI job; CI proves it changes nothing else), then the review and security gates.

---

### Task 2: SPI — the numeric sort rule, the date-key class proof, and the corpus

**Files:**
- Modify: `cyoda-go-spi/order_compare.go` (≈:44-92), `cyoda-go-spi/pushdown.go` (`ParsesStoredText` ≈:184, its doc), `cyoda-go-spi/spitest/pushdown_corpus.go` (§8.1 date and sort values), `cyoda-go-spi/spitest/pushdown.go`
- Create: `cyoda-go-spi/order_compare_number_test.go`, `cyoda-go-spi/temporal_classify_property_test.go`, `cyoda-go-spi/spitest/sort_soundness.go`

**Interfaces:**
- Produces: `func NumberSortValue(raw string) (float64, bool)` (the kernel's numeric sort value of a JSON value's raw text; false for a non-number) — used by `LessByOrder` and by SQLite's `cyoda_number_order`; `LeafView.ParsesStoredText` true only for a UUID condition on a data field; `func SortSoundness(t *testing.T, h SortHarness)` with `type SortHarness struct { Factory spi.StoreFactory; Ctx context.Context; InTx bool }` — stores the §8.1 sort values (numbers incl. thresholds, every date type in several spellings, text, booleans, null, absent) on fields declared numeric and each date type, runs `Search` with each order class ascending and descending, with and without `Limit`, and compares the order with `LessByOrder` over the same rows.

- [ ] **Step 1: Failing tests** — `TestLessByOrder_NonNumberAfterNumbers` (numeric sort over `5`, `"NaN"`, `"abc"`, `1`, null, absent: ascending `1, 5, "NaN", "abc", null/absent`; descending `5, 1, "abc", "NaN", null/absent`); `TestNumberSortValue_Thresholds` (`2^1024 − 2^970` → +Inf, the value just below → `math.MaxFloat64`, `2^-1075` → 0, just above → `5e-324`, `1e400` → +Inf, `-1e400` → −Inf, `1e-400` → 0, `-0` → 0, `"5"` → false); `TestParseTemporalSubtype_ImpliesClassify` (property: over `spitest`'s date corpus plus 200,000 fuzzed date-shaped strings from a fixed seed, for each of the six types, `ParseTemporalSubtype(s, T)` succeeds ⇒ `ClassifyTemporalString(s) = T`); `TestParsesStoredText_OnlyUUID`.
- [ ] **Step 2:** Run → FAIL. **Step 3: Implement** `NumberSortValue` (the SPI's correctly rounded `JSONNumberFloat64` of a number; false otherwise) and the kernel rule D13 for every order class: own values first by the class's key, then strays grouped by kind (numbers by `NumberSortValue`, strings by bytes, booleans false before true, objects and arrays by id), direction inside each group, absent and null last. Narrow `ParsesStoredText`. **Step 4:** Run → PASS.
- [ ] **Step 5: Corpus.** Add §8.1's date values (every bullet of its "Dates in entity data" paragraph) to `storedTemporals` and named cases `DateKeyMixedField` (`[LOCAL_DATE, STRING]`), `DateKeyTwoDateTypes` (`[LOCAL_DATE, ZONED_DATE_TIME]`), `DateKeyNonStrings` (number, boolean, null at a date path), and the sort numbers to a new `storedSortNumbers`. Write `SortSoundness`. Run `go test ./...` in the SPI → PASS.
- [ ] **Step 6: Commit** — `feat(order): numbers sort as the kernel defines, non-numbers after; date-key corpus`. SPI PR into `main` (no tag); merge; pin in cyoda-go (`make repin-plugins`, `go mod tidy`), one commit.

---

### Task 3: PostgreSQL — the date key, the numeric sort key, conditions and sorts

**Files:**
- Create: `plugins/postgres/migrations/000023_date_key_number_order.up.sql`, `.down.sql`; `plugins/postgres/date_key.go`, `plugins/postgres/date_key_test.go`, `plugins/postgres/sort_soundness_test.go`, `plugins/postgres/golden_functions_test.go`, `plugins/postgres/testdata/functions.golden`
- Modify: `plugins/postgres/query_planner.go` (`classifyLeaf` ≈:71-78, `dataLeafSQL` ≈:230-305), `plugins/postgres/searcher.go` (`orderByFieldExpr` ≈:337-366), `plugins/postgres/grouped_stats.go` (any date or numeric sort/group key it renders), `plugins/postgres/date_order_test.go` (becomes the date-key parse test)

**Interfaces:**
- Consumes: `NumberSortValue`, `SortSoundness`, the corpus (Task 2).
- Produces: SQL `cyoda_date_key(v jsonb, t text) RETURNS numeric`; SQL `cyoda_number_order(v jsonb) RETURNS float8`; SQL `cyoda_string_key(v jsonb) RETURNS text`; SQL `cyoda_bool_key(v jsonb) RETURNS boolean`; Go `func dateKeyOperand(at time.Time) *big.Int` (seconds·1e9 + nanos, bound as `numeric`); `func dateKeySQL(valueExpr string, t spi.DataType) string`; `func numberOrderSQL(valueExpr string) string`.

- [ ] **Step 1: Failing tests** — `TestDateKey_ReadsDatesAsTheKernel` (rename of `TestDateOrder_ReadsDatesAsTheKernel`: for every corpus string and each type, `cyoda_date_key(to_jsonb(s), 'T')` is non-NULL iff `ParseTemporalSubtype(s, T)` succeeds, and then equals `dateKeyOperand(v.At())`; numbers, booleans, null → NULL); `TestNumberOrder_MatchesKernel` (for every `storedSortNumbers` and `storedNumbers` literal, `cyoda_number_order(v::jsonb)` = `NumberSortValue(v)`; text, boolean, null → NULL); `TestPostgres_SortSoundness` (runs `spitest.SortSoundness`, `InTx` true); `TestDateLeafSQL` (table: `EQUALS`, `GT`, `BETWEEN_INCLUSIVE` on `[ZONED_DATE_TIME]` → `cyoda_date_key(<doc>->'p', 'ZONED_DATE_TIME') = $n` etc.; class EXACT); `TestDateKey_NoUnqualifiedCalls` (the function's `prosrc` names no `cyoda_` identifier); `TestFunctions_Golden` (outputs of `cyoda_date_key` per type, `cyoda_number_order` and `cyoda_jsonb_numeric` over the corpus, vs `testdata/functions.golden`, `-update` to rewrite).
- [ ] **Step 2:** Run → FAIL (functions missing).
- [ ] **Step 3: Migration 000023.** `cyoda_date_key`: the parse of 000021's `cyoda_date_order`, with every helper inlined or replaced by `pg_catalog` calls, returning the numeric key; `cyoda_number_order`: per Global Constraints, comparing against the two thresholds as `numeric` literals; both `IMMUTABLE PARALLEL SAFE`, `SET search_path` not used (it blocks inlining; qualification makes it unnecessary). Drop `cyoda_date_order` and any helper only it used. The down migration restores 000021's functions verbatim.
- [ ] **Step 4: Render.** `classifyLeaf`: a temporal condition on a data field is EXACT (Task 2's property holds); only UUID stays residual. `dataLeafSQL` ORs, per temporal sub-condition, `dateKeySQL(...) <op> $k` with the operand from `dateKeyOperand`. `orderByFieldExpr`: every class renders the §5.8 shape: `OrderTemporal` → the date key; `OrderNumeric` → `numberOrderSQL`; `OrderText` → `cyoda_string_key(v) COLLATE "C"`; `OrderBool` → `cyoda_bool_key(v)`; then the stray tail, then id. Migration 000023 also adds `cyoda_string_key(jsonb) text` and `cyoda_bool_key(jsonb) boolean` (IMMUTABLE PARALLEL SAFE, total, `pg_catalog` only); `TestFunctions_Golden` covers them.
- [ ] **Step 5:** Run Step 1's tests → PASS. Write the golden file, read it, and check ten date lines and the threshold lines by hand against Global Constraints before committing it.
- [ ] **Step 6:** T1 `plugins/postgres` (includes `PushdownSoundness` and the fuzz seed corpus) → PASS.
- [ ] **Step 7: Commit** — `feat(postgres): push date conditions through an indexable date key; sort numbers as the kernel`.

---

### Task 4: SQLite — the date key and the numeric sort key

**Files:**
- Modify: `plugins/sqlite/sql_functions.go` (register `cyoda_date_key`, `cyoda_number_order`, `cyoda_string_key`, `cyoda_bool_key`; remove `cyoda_date_order`; rewrite the comment at :18-22), `plugins/sqlite/query_planner.go` (`classifyLeaf` ≈:60-70, the data-leaf renderer), `plugins/sqlite/searcher.go` (`orderByFieldExpr` ≈:513-535, `sortEntitiesByOrder` ≈:278)
- Create: `plugins/sqlite/date_key_test.go`, `plugins/sqlite/sort_soundness_test.go`, `plugins/sqlite/golden_functions_test.go`, `plugins/sqlite/testdata/functions.golden`

**Interfaces:**
- Consumes: `spi.ParseTemporalSubtype`, `NumberSortValue`, `SortSoundness` (Task 2).
- Produces: SQL `cyoda_date_key(json_text, type_name) → BLOB|NULL`; SQL `cyoda_number_order(json_text) → REAL|NULL`; SQL `cyoda_string_key(json_text) → TEXT|NULL`; SQL `cyoda_bool_key(json_text) → INTEGER|NULL`; Go `func dateKeyBlob(at time.Time) []byte`.

- [ ] **Step 1: Failing tests** — `TestDateKey_ReadsDatesAsTheKernel` (as Task 3, over SQLite, comparing with `dateKeyBlob`); `TestNumberOrder_MatchesKernel`; `TestSQLite_SortSoundness` (`spitest.SortSoundness`, `InTx` true); `TestNumberSort_InTxMatchesKernel` (inside a transaction with two buffered writes, the merged numeric order over `1e400`, `-1e400`, `1e-400`, `167296.634425856245799`, a 20-digit literal and `"abc"` equals `LessByOrder`); `TestDateLeafSQL` (as Task 3, `data -> '$.p'`); `TestFunctions_Golden`.
- [ ] **Step 2:** Run → FAIL. **Step 3: Implement** the four functions (`cyoda_number_order` with `NumberSortValue`, `cyoda_date_key` with `ParseTemporalSubtype`, `cyoda_string_key` and `cyoda_bool_key` over `json_type`); render conditions and sorts as Task 3, every class in the §5.8 shape with the stray kind from `json_type` with `data -> '$.p'` as the value; the comment at :18-22 states that a database file with an index over these functions needs them on every connection that writes it, and every connection the plugin opens registers them. **Step 4:** Run → PASS; T1 `plugins/sqlite` → PASS.
- [ ] **Step 5: Commit** — `feat(sqlite): push date conditions through a date key; sort numbers as the kernel`.

---

### Task 5: PostgreSQL — the document root as a rendering parameter

**Files:**
- Modify: `plugins/postgres/query_planner.go` (`setWhere` ≈:109-190), `plugins/postgres/search_base.go` (`entityScanQuery` ≈:145-165, `docOnceScanQuery` ≈:204, delete `readsDocument` and `docColumnRE`), `plugins/postgres/grouped_stats.go` (≈:504-569)
- Create: `plugins/postgres/doc_root_test.go`

**Interfaces:**
- Produces: `type docRoot struct { stored, decompressed string }` passed to every fragment renderer; each fragment reports whether it is index-matchable and whether it reads the decompressed document, so the meta/doc split and the doc-once choice are known at rendering.

- [ ] **Step 1: Failing tests** — `TestDocRoot_CurrentStateIndexable` (a String EQUALS, a numeric range, a date range and a numeric and a date sort render over `e.stored_doc` in the entities-level WHERE / ORDER BY; a `CONTAINS` leaf renders over the decompressed `doc`); `TestDocRoot_PointInTimeUnchanged` (with `pit` set, every document fragment renders over the decompressed value at the `latest` level, as `search_base.go:225-227` does today); `TestDocRoot_GroupedShapes` (current-state and point-in-time grouped queries per the spec's §7.2 bullets); `TestNoReadsDocumentRegex` (`grep`-style test: the package source holds no `docColumnRE`).
- [ ] **Step 2:** Run → FAIL. **Step 3: Implement** the root parameter: current state places index-matchable expressions on the stored column always (the first option of §7.2). **Step 4:** Run → PASS; T1 `plugins/postgres` → PASS.
- [ ] **Step 5: Measure the §7.2 choice.** On Task 1's kept M and L datasets, run every scan statement of the #489 table with this build against the Task 1 baseline. Criterion: no scan statement regresses beyond the README's noise floor. If one does, implement the second option (place on the stored column only when a matching index exists, from a `pg_index`/`pg_get_indexdef` lookup per statement, no cache) with a test `TestDocRoot_StoredOnlyWithIndex`, and measure again. Record the numbers and the choice in the commit message and the task report.
- [ ] **Step 6: Commit** — `refactor(postgres): render the document root per statement shape; retire readsDocument`.

---

### Task 6: Index guard, maintenance and image coverage

**Files:**
- Create: `plugins/postgres/index_use_test.go`, `plugins/postgres/index_maintenance_test.go`, `plugins/sqlite/index_use_test.go`
- Modify: the PostgreSQL test fixture (image selection), `.github/workflows/` job that runs `plugins` (one extra run of the two new PostgreSQL tests on `postgres:18`)

- [ ] **Step 1: Failing tests** — `TestIndexUse_DocumentedExpressions` (PostgreSQL, 20,000 entities, the §7.1 table's indexes with the shipped prefix, plus each `DESC NULLS LAST` sort index: EXPLAIN of the plugin's own statement shows the index for String EQUALS, range and STARTS_WITH, numeric range, numeric sort ascending and descending, Boolean EQUALS, date range, date sort ascending and descending; run once through pgx's cached prepared statement and once after `SET plan_cache_mode = force_generic_plan`); `TestIndexMaintenance_RebuildAndAnalyze` (a path holding a number, string, boolean, null, object and a date of each type; every documented index created; `REINDEX TABLE entities` and `ANALYZE entities` succeed); SQLite `TestIndexUse_DocumentedExpressions` (EXPLAIN QUERY PLAN uses `json_extract(data,'$.p')` for String EQUALS, `CAST(json_extract(...) AS REAL)` for a numeric filter, `cyoda_number_order(data -> '$.p')` and `cyoda_date_key(data -> '$.p', 'T')` for their sort and range; a file with such an index written through a plugin connection).
- [ ] **Step 2:** Run → each FAILS only where expected (record which; a test that passes before any change is a guard, keep it, note it). **Step 3:** Fix any statement shape that stops index use. **Step 4:** Run → PASS on `postgres:18-alpine`; then with the fixture's image variable set to `postgres:18` → PASS. Add the CI step.
- [ ] **Step 5: Commit** — `test(search): documented operator indexes are used and survive maintenance`.

---

### Task 7: Measurement — the §9 list and the SQLite option

**Files:**
- Modify: `plugins/postgres/perf/catalog_test.go` (statements below), `plugins/postgres/perf/README.md`
- Create: `plugins/sqlite/perf/bench_test.go` (`//go:build perf`), `plugins/sqlite/perf/README.md`

- [ ] **Step 1: Catalog.** Add statements: `search_ref` with the claim lookup; `search_customer_order_by_amount` with and without the documented indexes (overlay files under `perf/overlays/`); `iterate_priority_gte_4` and a conditioned grouped aggregate; a date range and a date sort in both directions on a data field, with and without the date-key index, and the same on the pre-change build (residual); the per-row cost of `cyoda_date_key` on an unindexed scan; the write statements. Run M and L.
- [ ] **Step 2: Date key cost.** If an unindexed date range is slower than the pre-change residual path at either tier beyond noise, rewrite `cyoda_date_key` in a cheaper form (SQL-language with `pg_catalog` regex and arithmetic) under Task 3's tests and golden file, and measure again.
- [ ] **Step 3: SQLite option (§5.3).** Benchmark, 1M entities, one model, 2–10 KB documents: a numeric range search, an iterate with a numeric leaf, and a conditioned grouped aggregate, REAL-domain superset vs an exact Go comparison function. Adopt the option only if the aggregate and iterate gain and the plain search does not regress beyond noise; then implement it in `plugins/sqlite` under `PushdownSoundness` with a test that every connection registers the function. Otherwise D9 stands, and the README records the numbers.
- [ ] **Step 4:** Write the measurements to `handoff-2026-12-07/perf-baseline/442-plan3.md` and summarise them in the PR body. **Step 5: Commit** — `perf: measure date keys, operator indexes and the SQLite numeric option`.

---

### Task 8: Parity, end-to-end, documentation, verification

**Files:**
- Create: `e2e/parity/search_date_pushdown.go`, `internal/e2e/search_date_key_test.go`, `internal/e2e/search_sort_number_test.go`
- Modify: `e2e/parity/registry.go`, `e2e/parity/search_sort.go`, `cmd/cyoda/help/content/crud.md`, `cmd/cyoda/help/content/search.md`, `docs/cloud-parity/operator-semantics.md` (§7), `CHANGELOG.md`

- [ ] **Step 1: Failing tests** — parity `SearchDateRangeOnData` (two spellings of one instant, a pre-1970 date, a local date on `[LOCAL_DATE, STRING]` beside text: same rows on every backend), `SearchSortDataNumericBeyondFloat` (`1e400`, `-1e400`, `1e-400`, `0`, `5`: ascending `-1e400, 0 = 1e-400 (id order), 5, 1e400`); extend `RunSearchSortDataDate` with a descending case and a non-date value; e2e `TestSearch_DateRangeOnDataField` (HTTP direct search), `TestSearch_SortNumbersBeyondFloat64` (HTTP, both directions).
- [ ] **Step 2:** Run (T2 on memory, sqlite, postgres; e2e selector) → FAIL before Tasks 3–4 are merged into this branch, PASS after (record both).
- [ ] **Step 3: Help.** `crud.md`: the index table of §7.1 per backend, every index with the prefix `(tenant_id, model_name, model_version, …)`; on PostgreSQL no `WHERE` clause (PostgreSQL uses expression statistics only for an index without one), on SQLite `WHERE deleted = 0` on every form (§7.3), with the date-key expression per type, the `DESC NULLS LAST` form for descending sorts, the numeric sort key, the SQLite note that a table with such an index can be written only through cyoda-go; `search.md`: results are identical on every backend; numbers beyond float64 sort as ±Inf and below it as 0 if the page states numeric order. Read every sentence about indexes and sort in both pages and correct any that no longer holds.
- [ ] **Step 4:** `operator-semantics.md` §7: numeric and date leaves are exact on PostgreSQL. CHANGELOG (v0.10.0): Fixed — numeric sort beyond float64 range and long literals matches on every backend; Changed — date conditions on entity data are evaluated in the database and can use an operator index; Added — index guidance per field type.
- [ ] **Step 5: Follow-ups.** Cassandra issue comment: the kernel's stray-value sort rule D13 for every class; `SortSoundness`; date-key corpus. Comment on #442 and #749 (the prefix order of §7.1 follows #749).
- [ ] **Step 6: Verify** — `make preflight`; T3 `make test` to a log; `go vet ./...` and per plugin; read the log.
- [ ] **Step 7:** Commit, push, PR into `release/v0.10.0`; CI green on the exact head; review and `cyoda-go-security-audit` gates on that head.

---

### Task 9: `cyoda index` — run one SQLite index statement with cyoda-go's functions (the human's decision "A")

**Why:** the documented SQLite operator indexes are built over cyoda-go's own functions (`cyoda_date_key`, `cyoda_number_order`, `cyoda_string_key`, `cyoda_bool_key`; see `plugins/sqlite/sql_functions.go`), which exist only on connections cyoda-go opens. No other tool can create them, and once one exists, statements that recompute it (writes, `REINDEX`) fail elsewhere. cyoda-go gets one command that runs a single index statement on the configured SQLite file with those functions registered.

**Files:**
- Create: `cmd/cyoda/index.go`, `cmd/cyoda/index_test.go`, `cmd/cyoda/help/content/cli/index.md`
- Modify: `cmd/cyoda/commands.go` (register `index`), `plugins/sqlite/` (an exported entry point + its test), `cmd/cyoda/help/content/crud.md` (the SQLite index paragraph), `docs/plugins/SQLITE.md`, `CHANGELOG.md` (v0.10.0 Added), `README.md` if it lists CLI commands, any help topic that lists commands (e.g. `cli/help.md`)

**Behaviour (decided):**
- `cyoda index [--timeout <duration>] '<statement>'` — exactly one positional argument. Default timeout 30m. Exit codes as `cyoda migrate`: 0 success; 1 runtime error; 2 flag/argument misuse (including a refused statement kind); -h/--help prints usage, 0.
- Loads configuration exactly as `cyoda migrate` does (`app.LoadEnvFiles`, `app.DefaultConfig`). Dispatch on `CYODA_STORAGE_BACKEND`: `sqlite` runs; `postgres` exits 1 saying the key functions live in the PostgreSQL database, so index statements run with any PostgreSQL client (e.g. psql); `memory` exits 1 saying the memory backend has no indexes; other → 1 unknown backend.
- Accepts exactly one statement of these kinds: `CREATE [UNIQUE] INDEX [IF NOT EXISTS] …`, `DROP INDEX [IF EXISTS] …`, `REINDEX …`, `ANALYZE …`. Verify on a real file whether `VACUUM` and `PRAGMA integrity_check` fail without the functions once such an index exists; if they do, accept `VACUUM` and `PRAGMA integrity_check` too (maintenance on such a file has no other tool) and say so in the help. Anything else is refused (exit 2) with a message naming the accepted kinds. One statement only: a second statement after `;` is refused (a single trailing `;` and surrounding whitespace/comments are fine). Classify robustly: case-insensitive keywords, leading SQL comments (`--`, `/* */`) skipped; use SQLite's own prepare to detect a trailing second statement (non-empty tail) rather than splitting on `;` yourself.
- Opens the database the way the plugin does — same path from the plugin's config (`CYODA_SQLITE_PATH`), the same exclusive file lock (`<path>.lock`; if another process holds it, exit 1: "another cyoda-go instance is using <path>; stop it and run cyoda index again"), connections from `openDB` so every function is registered. It does not create a missing database file (exit 1 if the file does not exist) and does not run migrations; it refuses a database whose schema version is newer than this binary's (same compatibility rule the plugin applies on open) and one whose schema is older than current (tell the operator to start cyoda-go once to migrate). Reuse the plugin's existing helpers rather than duplicating them.
- Logs with slog: success at INFO with the statement kind and duration; errors at ERROR. Never logs secrets (there are none here, but keep the statement text out of INFO logs — kind and target name only).
- Production code has no test hooks; the plugin entry point is ordinary exported API (e.g. `sqlite.ExecMaintenance(ctx context.Context, getenv func(string) string, statement string) error` or similar — name it for what it does).

**Help and docs:**
- `cli/index.md` in the style of `cli/migrate.md` (NAME, SYNOPSIS, DESCRIPTION, OPTIONS, EXIT STATUS, EXAMPLES): what it runs, the accepted kinds, that cyoda-go must be stopped (the file lock), that it does not migrate or create a database, the PostgreSQL/memory answers; an example creating a documented SQLite index from `cyoda help crud`.
- `crud.md` SQLite paragraph: replace the sentences that say no tool other than cyoda-go can create such an index with how to create them: `cyoda index '<statement>'` while cyoda-go is stopped; keep the true sentence that other programs can read but not write the table, and add that `REINDEX` (and `VACUUM` if verified) on such a file runs through `cyoda index`. Present tense, exact, no history.
- `SQLITE.md` and CHANGELOG (Added: `cyoda index`) to match. `see_also` links between `cli.index`, `crud` and `cli.migrate` where they help.

**Tests (TDD — each RED first):**
- Unit (`cmd/cyoda/index_test.go`): argument parsing (no argument, two arguments, `--timeout`, `-h`); statement classification table — accepted: each kind in upper/lower/mixed case, with leading comments, with `IF [NOT] EXISTS`, `UNIQUE`, trailing `;`; refused: `SELECT 1`, `DROP TABLE entities`, `PRAGMA journal_mode=delete`, `ATTACH …`, `CREATE TABLE …`, `CREATE INDEX …; DROP TABLE entities`, an empty string, a comment only; backend dispatch for memory/postgres/unknown (no database needed).
- Plugin integration (`plugins/sqlite`): create a database through the store factory, write a few entities, close it; run the entry point with a documented `CREATE INDEX … cyoda_number_order(…) … WHERE deleted = 0`; reopen the store: a write succeeds and a sorted search's EXPLAIN QUERY PLAN uses the new index; `REINDEX` of it succeeds; held lock → the refusal error; missing file → error and no file created; schema newer than the binary → refusal.
- `go test ./cmd/cyoda/...` including the help topic tests (every command has a topic; topics parse).

**Verification:** the new tests by name; `go test ./cmd/cyoda/...`; `cd plugins/sqlite && go test ./...` (log to scratchpad); `go vet` in root and plugins/sqlite; `go mod tidy -diff` in both.

**Commit:** `feat(cli): cyoda index runs one SQLite index statement with cyoda-go's functions`.

---

### Task 10: the PostgreSQL index lookup is cached per node and refreshed every 60 seconds (Paul's ruling 1A, 2026-12-26)

**Why:** `currentRoot` (plugins/postgres/search_base.go:206) reads the catalog (`indexColumnsOn`, plugins/postgres/index_lookup.go:90) on every current-state statement that reads a data field: 0.6–1.5 ms per search. The answer only picks which of two copies of the same document an expression reads, so a stale answer changes speed, never rows. Operators create and drop indexes rarely; Paul accepted that a new or dropped index takes effect within 60 seconds.

**Behaviour (decided):**
- One cached `indexColumns` per store factory (per database and schema the factory's sessions resolve; the catalog holds no tenant data, so tenants share it). Not per entityStore/tenant.
- A cached answer younger than 60 seconds is used without a catalog read. The first statement that finds it older (or absent) reads the catalog and replaces it; concurrent statements do not each read it (one refresh at a time; others use the answer being replaced or wait for the refresh — pick the simpler correct one and say why).
- A failed catalog read fails the statement exactly as today (no stale fallback is added or removed silently — keep today's error behaviour for the reading statement).
- The 60-second interval is a constant (no env var). The time read is real time and carries `// realtime: <reason>` (see .claude/rules/time-reads.md; internal/platformclock/time_reads_test.go enforces it).
- Rows returned never depend on the cache: the existing soundness suites (`TestPushdownSoundness_EveryIndex`, `TestPostgres_SortSoundness_EveryIndex`) and the index-use tests must still pass. Where an existing test creates or drops an index after the factory has already answered a lookup, make the test correct without a test hook (e.g. open a fresh factory after the DDL, or create indexes before the first search) — never add an exported knob, a package-level var or an interval parameter for tests (project rule: no test hooks in production code; caching is a non-functional property, reviewed not unit-tested). If you believe a hook is unavoidable, stop and report.
- Update every sentence that says the lookup runs per statement / nothing is cached: the comment at index_lookup.go:11-19, `cmd/cyoda/help/content/crud.md` (Index guidance: say a created or dropped index is used by searches within 60 seconds), `docs/plugins/POSTGRES.md`, the spec `docs/superpowers/specs/2026-12-08-442-exact-pushdown-design.md` §7.2, CHANGELOG. Grep for "per statement", "every statement", "Nothing is cached", "next statement" across those and help/docs to catch every phrasing. Present tense, no history, no issue numbers in shipped files.

### Task 11: every `cyoda` command turns a panic into exit 1 (Paul, 2026-12-26: "I would expect that to be the norm")

**Why:** the SQLite driver (ncruces go-sqlite3 v0.37.0) can panic instead of returning an error when SQLite reports an error inside an index definition (e.g. `cyoda index "REINDEX …"` on a file with an index over a function this binary lacks). An unrecovered panic exits with Go's status 2, which collides with the CLI's "misuse" exit code, and dumps a goroutine trace. Recovering at the command dispatcher makes this the norm for every command, not a special case in `cyoda index`.

**Behaviour (decided):**
- `main` (cmd/cyoda/main.go:60) runs the resolved command through one function that recovers a panic raised on the command's goroutine: logs it with slog at ERROR (the panic value and the command name; no credentials can be in it, but do not print request data either) and returns exit code 1. Make it a small function taking the command (or its run func) and args so it is testable without a hook.
- `serve`'s server goroutines are not covered (their own recovery already exists at the gRPC/HTTP boundaries); state that in a comment, not in help.
- Help: the EXIT STATUS sections of cli topics that list codes say 1 for a runtime error; check that "a panic" needs no separate sentence (it is a runtime error). No help change unless a sentence becomes untrue.
- Tests, RED first: (a) unit: a command whose run panics → exit 1 and an ERROR log line; a normal command's code passes through. (b) integration in cmd/cyoda (or wherever runIndex's tests live): a real driver panic — create a SQLite file whose index uses a function registered only on the creating connection (see the reproduction at /Users/paul/.claude/projects/-Users-paul-go-projects-cyoda-light-cyoda-go/handoff-2026-12-07/ncruces-panic-repro/main.go), then run the `index` command's run path through the dispatcher with `REINDEX <that index>` → exit 1, no crash. Confirm on the unfixed code that this panics (RED). If the real trigger cannot be reached through the command (e.g. the schema check refuses the file first), say so and keep the unit test only.
- Do not upgrade the driver.

**Verification for both:** the new/changed tests by name; `cd plugins/postgres && go test ./... > /private/tmp/claude-501/s/939237651686/scratchpad/t10-pg.log 2>&1` (Docker is available; it takes ~7 min); `go test ./cmd/cyoda/... ./internal/platformclock/...`; go vet in root and plugins/postgres; gofmt; `go mod tidy -diff` in touched modules.
**Commits:** one per task: `perf(postgres): the index lookup is cached per node for 60 seconds` and `fix(cli): a command that panics exits 1`.

---

### Task 12: `scripts/perf.sh` runs the PostgreSQL perf harness and prints a summary (Paul, 2026-12-26: option A, wrapped as a script)

**Why:** the harness (`plugins/postgres/perf/`, build tag `perf`, `TestPerf`) writes `report.md` and `results.json` to a run directory and prints only progress lines and the two paths. Paul wants one command that runs it and prints the test metadata and the performance results.

**Behaviour (decided):**
1. **Summary written by the harness.** At the end of every `TestPerf` run, the harness writes `summary.md` next to `report.md` and `results.json` (0600, in the same 0700 run directory), rendered from the same `runResult` as the report:
   - **Metadata:** run id, build (the git commit and whether the tree is dirty, if the harness can read it cheaply without shelling out per entry; otherwise omit — do not add a dependency), scenario, tier, repetitions, cold/warm and whether the VM page cache was dropped, number of other containers on the Docker host, PostgreSQL server version, dataset (entities per model, models, live entities, versions, size on disk, generated or reused, shape check result), and the overlays measured.
   - **Timings:** one row per catalog entry and tenant, one column group per layout (median ms, with min–max). With two or more layouts, add the ratio of each layout's median to the first layout's ("current"). FAILED entries are shown as FAILED. Keep it readable in an 80–120-column terminal; no plans or buffers (those stay in report.md).
   - **Last lines:** the paths of `report.md` and `results.json`.
   - Logging the summary path with `t.Logf` like the other two paths. Do not print the summary from Go with fmt/os.Stdout (the project logs with slog; the script prints the file).
2. **The script** `scripts/perf.sh` (bash, `set -euo pipefail`, shellcheck clean: CI lints every `scripts/*.sh`):
   - Usage: `scripts/perf.sh [-t S|M|L] [-s single|many-small|one-large|new-tenant] [-o overlay.sql[,overlay.sql…]] [-r reps] [-k] [-a run|generate|drop]` and `-h`. Flags map to `CYODA_PERF_TIER`, `CYODA_PERF_SCENARIO`, `CYODA_PERF_OVERLAYS` (paths relative to the caller's directory or to `plugins/postgres/perf/` — resolve to absolute paths before passing), `CYODA_PERF_REPS`, `CYODA_PERF_KEEP=1`, `CYODA_PERF_ACTION`. Every other `CYODA_PERF_*` variable already in the environment passes through unchanged. A flag overrides the same variable from the environment.
   - Runs from any working directory inside the repo (finds the repo root with `git rev-parse --show-toplevel`, runs `go test -tags perf -run '^TestPerf$' -count=1 -timeout 0 -v .` in `plugins/postgres/perf`).
   - Writes the full `go test` output to a log file in the run's output area (or a temp file whose path it prints), and shows the progress lines on the terminal as it runs (tee is fine).
   - On success prints the summary file (found from the harness's logged path, not by guessing the newest directory). On failure exits non-zero, prints the log path and the last lines that explain the failure, and prints the summary too if one was written.
   - `-a drop` and `-a generate` print no summary (there is none); say what happened.
   - Exit codes: 0 success; 1 harness failure; 2 usage error.
3. **Docs:** `plugins/postgres/perf/README.md` "Running it" leads with the script (keep the raw `go test` form as the underlying command); the README's statement that no Makefile target or workflow refers to the harness stays true (the script is not run by CI; shellcheck only lints it). CONTRIBUTING.md: one line where performance or manual tooling is mentioned, if such a place exists; otherwise none. No issue numbers in shipped files.

**Tests (TDD):**
- Go unit test (build tag `perf`, in the existing `report_unit_test.go` style): the summary rendered from a fixed `runResult` with two layouts and one FAILED entry contains the metadata lines, the ratio column and FAILED, and no plan text. RED first.
- A script test `scripts/perf_test.sh` in the style of `scripts/check-spi-pin-sync_test.sh`: argument parsing and env mapping without running the harness. Make the script testable by its own design (e.g. a `--print-env` or dry-run flag that prints the variables and the command it would run, and exits 0) — that is a user-facing feature, not a hook; document it in `-h`. Cover: defaults, each flag, env passthrough, flag overriding env, overlay path resolution, unknown flag → exit 2.
- One real end-to-end run on tier S: `scripts/perf.sh -t S -o overlays/documented-indexes.sql` with a container name of your own (`CYODA_PERF_CONTAINER=cyoda-perf-task12-s`), then `scripts/perf.sh -t S -a drop` with the same name. Check Docker VM free disk first (`docker system df`; the harness refuses on its own if short). Paste the printed summary into the report file. Do NOT touch any other container, and never `cyoda-perf-single-m`/`-l`.

**Verification:** the new tests; `bash scripts/perf_test.sh`; `shellcheck scripts/perf.sh scripts/perf_test.sh` if shellcheck is installed (say if not); `cd plugins/postgres && go vet -tags perf ./perf/ && go test -tags perf -run 'Unit|Summary' ./perf/` (whatever the non-Docker unit tests are named — check the README); gofmt.

**Commit:** `perf: scripts/perf.sh runs the PostgreSQL harness and prints a summary`.
