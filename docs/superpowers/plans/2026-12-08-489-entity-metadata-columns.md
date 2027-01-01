# Entity metadata in real columns — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move every standard entity metadata field out of the PostgreSQL JSON document and the SQLite `meta` BLOB into typed columns, so a `_meta` data field round-trips and metadata-only statements read no document.

**Architecture:** One schema migration per backend converts existing rows in place (PostgreSQL 000019, SQLite 000015). Each plugin's codec, write statements, read scans, query planner and grouped statistics switch to the columns in one task per backend. Conformance (spitest) and parity scenarios are written first and fail on the unfixed code.

**Tech Stack:** Go 1.27.4, PostgreSQL 18 (pgx v5, golang-migrate), SQLite (ncruces/go-sqlite3, golang-migrate `NoTxWrap`), cyoda-go-spi `spitest`, `e2e/parity`.

**Spec:** `docs/superpowers/specs/2026-12-07-489-entity-metadata-columns-design.md` (read it with this plan; section numbers below refer to it).

## Global Constraints

- PostgreSQL `doc` and SQLite `data` hold domain data only; no `_meta` reference in PostgreSQL production code, no `json_extract(... meta ...)` in SQLite production code (exit checks in Task 9).
- New PostgreSQL columns: `NOT NULL`, **no defaults**. New SQLite columns: `NOT NULL DEFAULT ''` (text).
- Deletion on `entity_versions` is `change_type = 'DELETED'`; no `deleted` column on version tables; no `CHECK` between `entities.deleted` and `change_type`.
- Tombstone columns on every SQL backend: `change_type = 'DELETED'`, `transition = ''`, deleter's transaction id and attribution, `state` = the entity's state when deleted; PostgreSQL `entity_versions.doc` / SQLite `entity_versions.data` = `NULL`.
- PostgreSQL state index: plain `CREATE INDEX` (not `CONCURRENTLY`) inside 000019, plus a grandfather entry in `plugins/postgres/migration_index_guard_test.go` with its reason (spec §3).
- A migration that meets a corrupt row (PostgreSQL document without `_meta`; SQLite `meta IS NULL`) fails and changes nothing.
- PostgreSQL down migration refuses (raises, changes nothing) if any document has a top-level `_meta` key.
- PostgreSQL `Data` bytes returned to callers are byte-identical to today's for the same stored document.
- No issue numbers in code, comments, errors, help or OpenAPI (PR body and commits only).
- Business time only from the injected clock; this change adds no time reads.
- Verification follows the Test-running policy below. CI green on the PR head is "done". Never `make test-full` / `make race` locally. Never `go test -short ./...`.

**Settled by research (spec §5.1, §5.4 left these to the builder):**
- No metadata field can be empty through the API: a workflow must have an initial state (`internal/domain/workflow/validate.go:559`); every save carries a transition name, `loopback` when the request names none (`cmd/cyoda/help/content/crud.md:734`); API writes always run in a transaction. So no empty-value SQL rules and no empty-value conformance case are written (API guarantees, not storage guards).
- Meta names that reach the plugins are the SPI's six: `id`, `state`, `creationDate`, `lastUpdateTime`, `transitionForLatestSave`, `transactionId` (`lifecycleToFilter`, `internal/domain/search/orderresolve.go:32`, default order `service.go:1475`). Storage aliases in `directMetaColumns` / `metaBlobKey` stay only if Task 4/6 Step 1's grep finds a caller.

## Test-running policy

Full suites are slow (`make test` about 2 min with Docker; plugin modules several minutes each; `internal/e2e` about 10 min; the perf harness up to an hour per tier). Run the narrowest tier that answers the step's question; climb a tier only at the points named below.

| Tier | Command | When |
|---|---|---|
| T0 — one test | `go test ./plugins/<p> -run '^TestName$'` (or `-run 'TestConformance/.*/<Case>'` for a spitest case) | every RED and GREEN step |
| T1 — one plugin module | `cd plugins/<p> && go test ./... > <scratchpad>/<task>-t1.log 2>&1` | once at the end of a task that changes that plugin, before its last commit |
| T2 — named parity scenarios, one backend | `go test -count=1 ./e2e/parity/<backend> -run '^TestParity$/^(Name1\|Name2)$'` | when a task changes behaviour a parity scenario covers; list per task below. `-count=1` only here: the parity fixture builds the server outside the test cache |
| T3 — `make test` | `make test > <scratchpad>/<task>-t3.log 2>&1` | only three times: end of Task 4, end of Task 6, and Task 10 before the PR |
| T4 — CI | push to the PR | full suite incl. `internal/e2e`, plugins, race; never locally |
| `internal/e2e` | `go test -timeout 30m ./internal/e2e -run '^(TestA\|TestB)$'` | only the tests a task edits, once, in that task |

Rules:
- Logs of T1/T3 runs go to a file in the scratchpad; read the failures from the file, never `| tail`.
- Never run two T1/T3 runs at the same time on this machine (Docker load causes start-up flakes), and never edit a worktree while a run reads it. Streams B and C serialise their T3 runs.
- A T3 failure that is not in the touched area is checked against the release base before it is called pre-existing.
- Task reviewers do not run suites; they may run a T0 test to settle a specific doubt.
- Do not re-run a tier that already passed on the same code.
- A `-run` selector that matches nothing prints `ok … [no tests to run]`. On every T0/T2 run, confirm the named test ran: add `-v` to a single-test run, or check the log for `--- PASS: <name>` / `--- FAIL: <name>`.

## Review Focus

1. **User data whose `_meta` looks like ours** — data `{"_meta":{"deleted":true,"state":"X"}}`: the entity is still listed, found, counted under its real state, and point-in-time readable. Test: Task 1 `DataFieldNamedMetaRoundTrips` includes `deleted:true` in the payload's `_meta`.
2. **Same-transaction write sequences** (save→delete, delete→save, create→delete in one transaction): every column is right after the in-place replacement of a pending version. Test: Task 4 Step 1 `TestReplacePendingVersion_WritesAllColumns`.
3. **Two nodes migrating one database at once** with the new migration: no deadlock. Test: existing `TestRunMigrateWithDSN_ConcurrentWithNodeBoot` passes in Task 4 (run explicitly).
4. **Deleted-then-re-created entities converted by the SQLite migration**: each tombstone's `state` / `created_at` come from the version before it, not from the re-created row. Test: Task 6 migration seed includes delete → re-create.
5. **Large (TOAST-stored) documents**: correctness unchanged and the document-once mechanism holds. Test: Task 7 harness tier M; `Data` byte pin (Task 3) uses a document over 2 KB.

---

## Streams

- **A (SPI + parity, RED first):** Tasks 1–2. Must land before B and C so their tests are RED.
- **B (PostgreSQL):** Tasks 3, 4, 5, 7. **C (SQLite):** Tasks 6, 8. B and C touch disjoint plugin directories and may run in parallel worktrees branched from the head after Task 2; merge C into B's branch before Task 9.
- **D (wrap-up):** Tasks 9–10.

Run the perf baseline (Task 7 Step 1) **before** Task 4 changes PostgreSQL.

---

### Task 1: SPI conformance cases (cyoda-go-spi)

**Files (repo `/Users/paul/go-projects/cyoda-light/cyoda-go-spi`, branch `feat/meta-field-and-asat-delete` from `main`):**
- Modify: `spitest/entity.go` (registration list at `:16-96`, new case bodies at the end of the file)

**Interfaces:**
- Produces: `spitest` cases `Entity/DataFieldNamedMetaRoundTrips` and `Entity/GetAsAt/AfterDelete`, picked up by every backend's conformance run.

Follow `MAINTAINING.md` in that repo. Mid-milestone: no tag. Local development in cyoda-go uses an **uncommitted** line `use /Users/paul/go-projects/cyoda-light/cyoda-go-spi` in the worktree's `go.work`, removed before the pin commit (Task 10).

- [ ] **Step 1: Write `testEntityDataFieldNamedMetaRoundTrips`** — register as `"DataFieldNamedMetaRoundTrips"`. Save (in a transaction) an entity with `e.Meta.State = "approved"` and data `{"_meta":{"state":"X","deleted":true,"k":1},"a":1}`. Assert, comparing data with `require.JSONEq`:
  - `Get` → data equal to the saved data; `Meta.State == "approved"`.
  - `GetAsAt(now)` → same data, same state.
  - `GetPage` over the model → the entity is present with the same data.
  - `CountByState` → `{"approved": 1}`.
  - `GetVersionByTransaction(id, txID)` → `Entity.Data` equal to the saved data.
- [ ] **Step 2: Write `testEntityGetAsAtAfterDelete`** — register as `"GetAsAt/AfterDelete"`. Two subtests: `NonTx` (save, record `t1 = now`, delete outside a transaction, `t2 = now`) and `InTx` (save and delete each in its own transaction). Assert `GetAsAt(t1)` returns the entity and `GetAsAt(t2)` returns an error that `errors.Is(err, spi.ErrNotFound)`.
- [ ] **Step 3: Run the SPI module's own build** — `go vet ./...` in the SPI repo. (spitest does not run inside the SPI repo.)
- [ ] **Step 4: Run against cyoda-go with the local `go.work` use line (T0 only)** — `go test ./plugins/sqlite -run 'TestConformance/.*/GetAsAt/AfterDelete'` → FAIL (returns an entity); `go test ./plugins/postgres -run 'TestConformance/.*/DataFieldNamedMetaRoundTrips'` → FAIL (`_meta` missing); both cases on `./plugins/memory` → PASS. Do not run the whole conformance suite here.
- [ ] **Step 5: Commit in the SPI repo, push the branch, open a PR into `main`** (title only plus a short body; attribution footer). Do not merge yet: it merges with the cyoda-go PR (Task 10).

---

### Task 2: Parity scenarios (RED)

**Files:**
- Create: `e2e/parity/meta_field_name.go`
- Modify: `e2e/parity/registry.go` (add 4 entries; header comment count), `e2e/parity/registry_count_test.go:13` (`278` → `282`), `e2e/parity/search_path_key.go:219-256` (doc comment of `RunSearchMetaBlockNotMatchableAsDataPath`: the collision is fixed; remove "unreachable, not fixed" wording)

**Interfaces:**
- Consumes: `client.Client` methods `ImportModel`, `CreateEntity`, `GetEntity`, `GetEntityAt`, `GetEntityAtRaw`, `DeleteEntity`, `ListEntitiesByModelAt`, and the search / grouped-stats helpers used by `search_path_key.go` and `grouped_stats.go`.
- Produces: `RunEntityDataFieldNamedMetaRoundTrips`, `RunSearchDataPathUnderMeta`, `RunSearchLifecycleBesideDataMetaFields`, `RunGetEntityAtAfterDelete`.

- [ ] **Step 1: `RunEntityDataFieldNamedMetaRoundTrips`** — model sample `{"_meta":{"state":"s","deleted":true,"n":1},"a":1}`, import + lock; create with data `{"_meta":{"state":"user","deleted":true,"n":7},"a":1}`. Assert JSON-equal data on `GetEntity`, `GetEntityAt(LatestChangeTime)`, and in `ListEntitiesByModelAt(now)`; `meta.state` is the workflow's state, not `"user"`.
- [ ] **Step 2: `RunSearchDataPathUnderMeta`** — same model shape, three entities with `_meta.n` = 1, 2 and one without `_meta.n` (sample must declare it; omit in data). Assert:
  - data condition `$._meta.n EQUALS 2` → exactly that entity;
  - `$._meta.n IS_NULL` → exactly the one without it; `NOT_NULL` → the other two;
  - `$._meta.state EQUALS "user"` → the entities whose data has it (the workflow state is not matched);
  - sort by data path `$._meta.n` ascending → order 1, 2, (missing last, per existing sort rule);
  - grouped stats grouped by `$._meta.n` → buckets 1, 2, null with counts 1, 1, 1.
- [ ] **Step 3: `RunSearchLifecycleBesideDataMetaFields`** — model declaring `_meta.creationDate` (string) and `_meta.transitionForLatestSave` (string); create one entity with data values `"1999-01-01T00:00:00Z"` and `"not-a-transition"`. Assert lifecycle condition `transitionForLatestSave EQUALS "loopback"` finds it; `creationDate GREATER_THAN` (an instant just before creation) finds it; lifecycle `transitionForLatestSave EQUALS "not-a-transition"` finds nothing.
- [ ] **Step 4: `RunGetEntityAtAfterDelete`** — create, `t1 := LatestChangeTime`, delete, `t2 := LatestChangeTime` of the delete (or `now` after it). Assert `GetEntityAt(t1)` is the entity; `GetEntityAtRaw(t2)` status `404` and error code `ENTITY_NOT_FOUND`.
- [ ] **Step 5: Register the four in `registry.go`, update the count to 282.**
- [ ] **Step 6: Run T2 for the four new scenarios** on `memory`, `sqlite` and `postgres` (`-run '^TestParity$/^(EntityDataFieldNamedMetaRoundTrips|SearchDataPathUnderMeta|SearchLifecycleBesideDataMetaFields|GetEntityAtAfterDelete)$'`). Expected: Steps 1–2 fail on postgres only, Step 4 fails on sqlite only, Step 3 passes everywhere; any other failure is a defect in the scenario. Run `go test ./e2e/parity -run '^TestParityScenario'` (T0) for the count and name uniqueness. No `make test` here.
- [ ] **Step 7: Commit** (`test(parity): _meta data field, data paths under _meta, as-at read after delete`).

---

### Task 3: PostgreSQL — pin today's `Data` bytes

**Files:**
- Create: `plugins/postgres/entity_data_bytes_test.go`

- [ ] **Step 1: Write `TestEntityData_BytesUnchanged`** — save (store API) an entity whose data is a document over 2 KB with nested objects, keys of mixed lengths at top level and nested (`"bb"`, `"a"`, `"ccc"`), and string values containing `<`, `>`, `&`; read it back with `Get`, `GetAsAt`, `GetPage` and search; assert each returns exactly the byte string in the test's `want` constant.
- [ ] **Step 2: Capture `want`** from the current code's output (run once, paste the bytes, comment that they were captured from the pre-change codec). Run → PASS.
- [ ] **Step 3: Commit** (`test(postgres): pin the bytes returned for entity data`).

---

### Task 4: PostgreSQL — metadata in columns (the switch)

One review unit; intermediate commits inside it may be red, the task's last commit is green.

**Files:**
- Create: `plugins/postgres/migrations/000019_entity_meta_columns.up.sql`, `.down.sql`
- Create: `plugins/postgres/entity_columns.go` (replaces the codec in `entity_doc.go`, which is deleted)
- Create: `plugins/postgres/migration_000019_test.go`
- Modify: `plugins/postgres/entity_store.go` (save `:175-420`, `replacePendingVersionRow` `:482-492`, `replacePendingSave` `:503-541`, `compareTxID` `:745`, `Get` `:769-777`, `GetAsAt` `:801-829`, `deleteOn` `:875-1072`, `Count`/`CountByState` `:1120-1211`, `getPageCurrent`/`getPageAsAt` `:1267-1325`, `getVersionByTransactionQuery` `:1337-1384`, `GetVersionMetadata` `:1418-1462`, `scanEntities` `:1482-1485`), `search_base.go`, `searcher.go` (`metaJSONKey` `:289-295`, `orderByFieldExpr` `:364-426`), `query_planner.go` (`directMetaColumns`, `directTemporalMetaColumns`, `fieldExpr` `:472-490`), `path_validation.go:173-196`, `grouped_stats.go` (`:309-313`, `:568`), `migration_index_guard_test.go` (grandfather entry)
- Modify tests listed in spec §7 for PostgreSQL and `internal/e2e/storage_ceilings_e2e_test.go:836-855`, `internal/e2e/scheduled_run_endings_test.go:373`, comment `internal/e2e/entity_unstorable_test.go:118`
- Delete: `plugins/postgres/entity_doc.go`, `entity_doc_test.go`, `entity_doc_empty_test.go`, `entity_doc_null_test.go` (their still-relevant rules move to `entity_columns_test.go`: JSON `null` refused, `{}` round-trips, deleted version has nil data)

**Interfaces:**
- Produces (in `entity_columns.go`):
  - `type metaColumns struct { State, Transition, ChangeType, ChangeUser, ChangeUserKind, ChangeExecutorID, ChangeExecutorKind, TransactionID string }`
  - `func metaColumnsOf(m spi.EntityMeta) metaColumns`
  - `func validateEntityData(data []byte) ([]byte, error)` — returns the bytes to store: `{}` for empty data, error for JSON `null` / non-object.
  - `func entityDataOut(doc []byte, deleted bool) []byte` — nil for a deleted version; otherwise today's normalisation (unmarshal into `map[string]json.RawMessage`, `json.Marshal`) so Task 3's pin holds.
  - `const entityColumnList` — the select list every current-state read uses: `entity_id, tenant_id, model_name, model_version, version, state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id, deleted, creation_date, last_modified, doc`; and `func scanEntity(row pgx.Row) (*spi.Entity, error)` for it.
  - `var metaFieldColumn = map[string]string{"id": "entity_id", "state": "state", "creationDate": "creation_date", "lastUpdateTime": "last_modified", "transitionForLatestSave": "transition", "transactionId": "transaction_id"}` — replaces `metaJSONKey`, `directMetaColumns`, `directTemporalMetaColumns`; also the `validateOrderSpecs` allow-list. An unknown meta path is a planner error (no fallback).
- The point-in-time base (`search_base.go`) projects every version column under the `entities` name (`ev.transaction_time AS last_modified`, `ev.change_type`, `ev.state`, …) so `metaFieldColumn` serves both bases.

- [ ] **Step 1: Alias grep** — `grep -rn "directMetaColumns\|\"entity_id\"\|\"model_name\"\|\"created_at\"" plugins/postgres --include=*.go` and the spitest cases for `spi.Filter{Source: spi.SourceMeta` with storage-alias paths. Keep an alias in `metaFieldColumn` only for a caller found; note the result in the commit message.
- [ ] **Step 2: Write the migration test** `TestMigration000019_ConvertsExistingRows` (pattern: `migration_backfill_test.go`, helpers `DropSchemaForTest`, `MigrateToVersionForTest`): migrate to 18; seed with today's layout: a live entity (full `_meta`), an entity with an empty-object payload, a deleted entity with its tombstone version (tombstone doc keeps the previous data, as today), a version whose `_meta` lacks `change_user_kind`. Migrate to 19. Assert per row: each new column equals the `_meta` value (missing key → `''`); `doc` no longer has `_meta`; tombstone `doc IS NULL` and `change_type = 'DELETED'`; `entities_state_idx` gone, new state index present; `information_schema.columns.column_default` is NULL for every new column.
- [ ] **Step 3: Write `TestMigration000019_RefusesDocWithoutMeta`** — seed one `entities` row whose doc has no `_meta`; migrate to 19 → error; schema version still 18; row unchanged.
- [ ] **Step 4: Write `TestMigration000019_DownRefusesUserMeta`** and `TestMigration000019_DownRestoresLayout` — at 19, a document with a top-level `_meta` key → down migration errors and nothing changes; without one → down restores `_meta` blocks equal to the seeded ones from Step 2 (round trip).
- [ ] **Step 5: Run the three tests** — FAIL (no migration).
- [ ] **Step 6: Write `000019` up**, in this order: corrupt-row check (`DO $$ … RAISE EXCEPTION … $$` if any `entities`/`entity_versions` doc lacks `_meta`); `ALTER TABLE … ADD COLUMN` (nullable); `UPDATE` fill from `doc->'_meta'` with `COALESCE(…, '')`; `entity_versions.change_type = 'DELETED'` where `(doc->'_meta'->>'deleted')::boolean`; `doc = NULL` on deleted versions (after `ALTER COLUMN doc DROP NOT NULL`), `doc = doc - '_meta'` elsewhere; `SET NOT NULL` with no default; `DROP INDEX entities_state_idx`; `CREATE INDEX entities_state_idx ON entities (tenant_id, model_name, model_version, state) WHERE NOT deleted`. Add the grandfather entry in `migration_index_guard_test.go` naming the reason (same deadlock as 000013; the conversion already rewrites every row). Write `000019` down (refusal check, then inverse). Run Steps 2–4 → PASS.
- [ ] **Step 7: Write `TestReplacePendingVersion_WritesAllColumns`** — in one transaction: save → delete (row: `doc IS NULL`, `change_type='DELETED'`, `transition=''`, deleter attribution, state kept); delete → save (row: doc restored, `change_type` `UPDATED`/`CREATED` as today's `setSaveChangeType`, all attribution columns of the save); create → delete. Read the rows with SQL. Run → FAIL.
- [ ] **Step 8: Switch writers** — save: one upsert that sets `doc` and every metadata column (`change_type` `'CREATED'` in `VALUES`, `'UPDATED'` in `DO UPDATE`; returns `version, (xmax = 0)`); delete `UPDATE entities SET version, deleted = true, change_type = 'DELETED', transition = '', state, transaction_id, change_user*, change_executor*, last_modified` with no `doc` read or write, tombstone `INSERT … doc = NULL`; both pending-replacement statements name every column. Delete the second `UPDATE entities SET doc`. Run Step 7 → PASS.
- [ ] **Step 9: Switch readers** — every reader builds `spi.EntityMeta` from columns via `scanEntity` / the version equivalent; `GetAsAt` and the PIT base filter `change_type <> 'DELETED'`; `getVersionByTransactionQuery` uses `change_type <> 'DELETED'`; `compareTxID` reads `entities.transaction_id`; `GetVersionMetadata` reads columns; `CountByState` uses `state` without `COALESCE`; grouped stats `GroupExprState` → `state`; `fieldExpr` / `orderByFieldExpr` use `metaFieldColumn`. Keep `orderByFieldExpr`'s existing `NULLIF(…, '') COLLATE "C"` wrapping for text keys.
- [ ] **Step 10: Rewrite the PostgreSQL tests** that plant or read `_meta` (spec §7 list) and the two `internal/e2e` files; update planner SQL expectations in `query_planner_test.go`; `cyoda_try_float8_test.go` `TestEntitiesStateIdx` asserts the new index definition; `grouped_stats_test.go:885-945` asserts the new index is used by a `state = $1` count.
- [ ] **Step 11: Iterate with T0 and T2.** While fixing Steps 9–10, run single tests (T0) and the postgres parity scenarios most exposed to this change (T2, `./e2e/parity/postgres`): the four from Task 2, `SearchLifecycleCondition`, `SearchStringMetaVocabulary`, `SearchSortMetaState`, `SearchSortMetaCreationDate`, `SearchTemporalCreationDate`, `SearchTemporalLastUpdateTime`, `GroupedStats_CountByState`, `GroupedStats_PointInTime`, `TemporalPointInTimeRetrieval`, `TemporalGetAsAtPopulatesFullMeta`, `PITDeletedSinceInstant`, `PITCreatedAfterInstant`, `SearchPointInTime`, `HistoryTransitionPerVersion`, `HistoryReadsChangesMetadataAndTransactionLookup`, `AttributionTombstoneUniformity`, `AttributionExecutorRoundTrip`, `EntityEmptyDocumentRoundTrips`, `EntityDeleteAllPointInTime`.
- [ ] **Step 12: Task-end verification, once each:** T1 for `plugins/postgres` (includes the full conformance suite and `TestRunMigrateWithDSN_ConcurrentWithNodeBoot`); the edited `internal/e2e` tests by name; then T3. Expected: all PASS; Task 1's `DataFieldNamedMetaRoundTrips`, Task 2's Steps 1–2 and Task 3 PASS on postgres.
- [ ] **Step 13: Exit check** — `grep -rn "_meta" plugins/postgres --include=*.go | grep -v _test.go` → empty. Commit (`feat(postgres): entity metadata in columns, document holds domain data only`).

---

### Task 5: PostgreSQL — metadata-only statements read no document

**Files:**
- Modify: `plugins/postgres/search_base.go` (add a point-in-time base without `doc`), `entity_store.go` (`Count` asAt, `CountByState` asAt use it), `grouped_stats.go` (state-only grouping without aggregates uses the current-state table or the doc-free PIT base)
- Create: `plugins/postgres/metadata_only_sql_test.go`
- Modify: `plugins/postgres/export_test.go` (export the statement builders the test inspects)

**Interfaces:**
- Produces: `func pitMetaBaseQuery(...) string` beside the existing PIT base, projecting the same columns minus `doc`.

- [ ] **Step 1: Write `TestMetadataOnlyStatements_ReferenceNoDocument`** — for each statement builder (Count current + asAt, CountByState current + asAt, grouped stats by state only current + PIT, `compareTxID`, `GetVersionMetadata`, the PIT liveness filter), assert the generated SQL contains no `doc` identifier (word-boundary match). Run → FAIL for the asAt variants and PIT grouping.
- [ ] **Step 2: Implement `pitMetaBaseQuery`** and route the metadata-only statements to it. T0: Step 1, `pit_plan_test.go`, `entity_page_plan_test.go` → PASS. T2 on postgres: `GroupedStats_PointInTime`, `ConsistencyTime_StatsHonourPointInTime`, `EntityDeleteAllPointInTime`, `PITDeletedSinceInstant`. T1 `plugins/postgres` once. No T3 (Task 10 covers it).
- [ ] **Step 3: Commit** (`perf(postgres): metadata-only statements read no document`).

---

### Task 6: SQLite — as-at read after delete, then metadata in columns

**Files:**
- Create: `plugins/sqlite/migrations/000015_entity_meta_columns.up.sql`, `.down.sql`, `plugins/sqlite/migration_000015_internal_test.go`, `plugins/sqlite/entity_columns.go`
- Modify: `plugins/sqlite/entity_store.go` (`entityMetaDB` and helpers `:50-154` deleted; `scanEntityFromRow` `:158-197`; `scanVersionEntity` `:201-247`; `saveDirectlyLocked` `:421-532`; `committedTxID` `:637-639`; `getDirect` `:683-688`; `getSnapshot` `:707-719`; `GetAsAt` `:740-770`; `Delete` `:856-874`; `CountByState` `:1206-1221`; `countByStateAsAt` `:1250-1253`; `getPageDirectQuery` `:1321-1326`; `GetVersionByTransaction` `:1434-1510`; `GetVersionMetadata` `:1540-1594`), `txmanager.go` (`insertDeletedBufferedTombstone` `:486-522`, `flushToSQLite` `:964-1087`), `searcher.go` (`searchCurrentStateBase` `:162-169`, `searchSnapshotBase` `:185-198`, `metaBlobKey` `:382-388`, `orderByFieldExpr` `:444-479`), `query_planner.go` (`directMetaColumns` `:481-490`, `fieldExpr` `:510-524`), `path_validation.go:160-181`, `grouped_stats.go` (`:300-306`, `:419`), `tx_overlay.go` (`:77`, `:205-220`), `post_filter.go` (if it reads aliases)
- Modify tests in spec §7 for SQLite; delete `meta_integrity_internal_test.go` (the BLOB integrity it tests no longer exists; its NULL-meta rule moves to the migration test)

**Interfaces:**
- Produces (in `entity_columns.go`): `type metaColumns struct` with the same fields as PostgreSQL's; `func metaColumnsOf(m spi.EntityMeta) metaColumns`; scan helpers for the current-state and version column lists; a meta-name→column table per base (`entities` and `entity_versions`: `submit_time` for `updated_at`, `user_id` for `change_user`) or a version base that projects the `entities` names — implementer's choice; `TestMetaFieldColumns_EveryNameEveryBase` pins it.

- [ ] **Step 1: Fix the as-at read on the current layout first** — Task 1's `GetAsAt/AfterDelete` and Task 2's `RunGetEntityAtAfterDelete` are RED on SQLite. In `GetAsAt` select `ev.change_type` and decide deletion from it. T0 for the conformance case, T2 on sqlite for `GetEntityAtAfterDelete` → PASS. Commit (`fix(sqlite): an as-at read after a delete is not-found`).
- [ ] **Step 2: Alias grep** as Task 4 Step 1, for `plugins/sqlite` (`directMetaColumns`, `metaBlobKey`, `post_filter.go`).
- [ ] **Step 3: Write `TestMigration15_ConvertsExistingRows`** (helpers `migrateTo`, `openMigrationDB`): at 14 seed a live entity; an entity saved twice; an ordinary delete (entities row keeps the last save's BLOB); a same-transaction create→delete (version-1 tombstone, `txmanager.go:486-522`); a delete → re-create. At 15 assert: every new column from the BLOB (`omitempty` keys → `''`); deleted entities rows take `change_type='DELETED'`, transaction id / user / kind / executor of their latest tombstone, `transition=''`, `state` from their BLOB; tombstones take `state` and `created_at` from the version before them, or from the `entities` row for a version-1 tombstone; `meta` column gone; both `*_readable` views exist without `meta`; state index exists.
- [ ] **Step 4: Write `TestMigration15_RefusesNullMeta`** — a row with `meta IS NULL` → migration errors; version still 14; data unchanged. And `TestMigration15_DownRestoresLayout`.
- [ ] **Step 5: Run** → FAIL. **Write `000015` up** inside `BEGIN; … COMMIT;`: drop views; `ADD COLUMN … NOT NULL DEFAULT ''` (and `created_at INTEGER NOT NULL DEFAULT 0` on versions, filled next); fill using `json_extract(json(COALESCE(meta, 'missing-meta')), '$.…')` and the deleted-row / tombstone rules of Step 3; `DROP COLUMN meta` on both tables; recreate views; `CREATE INDEX idx_entities_state ON entities (tenant_id, model_name, model_version, state) WHERE NOT deleted`. Write down. Run → PASS.
- [ ] **Step 6: Switch writers** (save, delete, commit flush, buffered tombstone): every column named; delete also sets the entities row's `change_type='DELETED'`, `transition=''`, transaction id and attribution; tombstone rows follow Global Constraints.
- [ ] **Step 7: Switch readers and the planner** — scans read columns (`GetAsAt` keeps Step 1's rule on the column); `CountByState` / `countByStateAsAt` / overlay state projection / grouped state use `state`; `committedTxID` reads `transaction_id`; `fieldExpr` / `orderByFieldExpr` / `validateOrderSpecs` use the new table. Write `TestMetaFieldColumns_EveryNameEveryBase` (planner output for each of the six names on the current-state and the snapshot base compiles and names an existing column — run each generated statement against a migrated DB with `EXPLAIN QUERY PLAN`).
- [ ] **Step 8: Rewrite SQLite tests** in spec §7; update planner SQL expectations.
- [ ] **Step 9: Iterate with T0 and T2** (sqlite: the Task 4 Step 11 scenario list). **Task-end verification, once each:** T1 for `plugins/sqlite`, then T3 (not at the same time as another stream's T3). Expected PASS, including Task 1/2 cases on sqlite.
- [ ] **Step 10: Exit check** — `grep -rn "json(meta)\|json(ev.meta)\|meta BLOB\|entityMetaDB" plugins/sqlite --include=*.go | grep -v _test.go` → empty. Commit (`feat(sqlite): entity metadata in columns, meta BLOB dropped`).

---

### Task 7: PostgreSQL — read each document once per row (measure first)

**Files:**
- Modify (only after Step 3 passes): `plugins/postgres/search_base.go`, `searcher.go`, `query_planner.go`, `grouped_stats.go`, `entity_store.go` (`GetVersionByTransaction`)
- Create: `plugins/postgres/document_once_sql_test.go`

**Measurement setup:** a scratch local branch `scratch/489-perf` (never pushed) = this branch + `git cherry-pick 33a8e0ea 3dcf55d7 ec3e8273` (the harness, branch `perf/harness`). Fix the harness's `literals()` empty-string defect (`perf/measure_test.go:254-256`) on the scratch branch only. Run: `cd plugins/postgres/perf && go test -tags perf -run '^TestPerf$' -timeout 0 -v .` (README there), scenario `single`, tier M only, full logs to files in the scratchpad. Generation is the expensive part: generate each layout's dataset once with `CYODA_PERF_KEEP=1` and reuse it; spike iterations use `CYODA_PERF_COLD=0 CYODA_PERF_REPS=3`; only the final before/after comparison uses the defaults (cold, 5 reps).

- [ ] **Step 1: Baseline** — reuse the existing tier-M `single` run on the same base commit (51db79f9): `~/.claude/projects/-Users-paul-go-projects-cyoda-light-cyoda-go/handoff-2026-12-07/perf-baseline/20261207T011025Z-single-m/` (`results.json`, `report.md`). Run a new baseline only for a statement that run did not measure (check the catalog first); then before Task 4 changes PostgreSQL.
- [ ] **Step 2: Spike the mechanism** on the scratch branch for one statement (field search): project the document once from a subquery PostgreSQL does not flatten, in a form that forces decompression there (candidate `doc || '{}'::jsonb`), with tenant/model/metadata predicates, index-ordered `ORDER BY entity_id` and `LIMIT` kept where they still reject rows before any document is read.
- [ ] **Step 3: Decide** — PASS if, on tier M, pages per returned row no longer grow with the number of document references, the selective-metadata-filter and paging cases are no slower than Step 1, and `EXPLAIN` shows no sort over decompressed documents where today's plan sorted pointers. **If it does not pass, STOP: report the measurements to Paul and do not continue this task.** Tasks 8–10 proceed without it.
- [ ] **Step 4: Write `TestDocumentReferencedOnce`** — for search (current + PIT), iterate, grouped stats, `GetVersionByTransaction`: the generated SQL references the document column exactly once below the projection that forces decompression. Run → FAIL.
- [ ] **Step 5: Apply the mechanism** to those statement builders. T0: Step 4, `pit_plan_test.go`, `entity_page_plan_test.go` → PASS. T2 on postgres: the search, sort, grouped-stats and PIT scenarios of Task 4 Step 11. T1 `plugins/postgres` once. Then one final harness run (defaults) for the after numbers. No T3 (Task 10 covers it).
- [ ] **Step 6: Commit** (`perf(postgres): each statement reads a row's document once`). Put Step 1 / Step 6 numbers in the scratchpad for the PR body.

---

### Task 8: SQLite — data read once (measure)

**Files:** possibly `plugins/sqlite/searcher.go`, `grouped_stats.go`; `plugins/sqlite/document_once_sql_test.go` only if a change is made.

- [ ] **Step 1: Measure** with a Go benchmark in a scratch file (not committed): 20,000 entities with 8 KB data; a search with three data leaves and a data sort key vs one leaf; compare `PRAGMA`-reported page reads (`sqlite3_stmt_status` via the driver if available, else wall time over 5 runs). Also the PIT base, where `json(ev.data)` is projected as text and referenced again.
- [ ] **Step 2: Decide** — if extra references cost no extra page reads (SQLite caches the column value), record the numbers for the PR and change nothing except the PIT base's text round trip (Step 3). Otherwise apply the Task 7 pattern and add `TestDataReferencedOnce`.
- [ ] **Step 3: PIT base** — `searchSnapshotBase` projects `ev.data` (the BLOB), and the outer query calls `json()` once for output. Planner expressions on the base use the BLOB. Test: existing PIT search/grouped tests PASS; the SQL-shape assertion in `TestDataReferencedOnce` or a new `TestSnapshotBaseProjectsBlob`. Commit (`perf(sqlite): point-in-time base reads the data BLOB once`).

---

### Task 9: Documentation and exit checks

**Files:**
- Modify: `cmd/cyoda/help/content/crud.md:557, 563-564`, `cmd/cyoda/help/content/search.md:111` (review only), `docs/plugins/POSTGRES.md:354-431, 485, 640-668` (also delete the non-existent GIN index claim at `:355`), `docs/plugins/SQLITE.md` (schema, migration list), `docs/cloud-parity/entity-patch.md:57`, `docs/PROCESSOR_EXECUTION_MODES.md:428-429`, `CHANGELOG.md` (`## [Unreleased]`), `COMPATIBILITY.md` (SPI pin)

- [ ] **Step 1: Docs** — present tense, client view in help (no storage behaviour in help beyond the existing index notes); POSTGRES.md and SQLITE.md describe the new columns and migrations.
- [ ] **Step 2: CHANGELOG** — `### Fixed`: PostgreSQL keeps a top-level `_meta` field in entity data, and a data path under `_meta` reads the entity's own data; SQLite reads as at an instant after a delete report not-found. `### Changed`: PostgreSQL migration `000019` and SQLite `000015` move entity metadata into columns and convert existing rows in place; both lock the entity tables for the conversion; PostgreSQL's down migration refuses a database holding a `_meta` data field.
- [ ] **Step 3: Exit checks** (paste output in the PR body): Task 4 Step 12 grep, Task 6 Step 10 grep, `grep -rn "entities_state_idx.*_meta\|doc->'_meta'" docs cmd --include=*.md` (historical `docs/superpowers/**` and `docs/release-notes/**` excluded) → empty.
- [ ] **Step 4: Commit** (`docs: entity metadata columns`).

---

### Task 10: Cross-repo, gates, PR

- [ ] **Step 1: Cassandra issue** — file in `cyoda/cyoda-go-cassandra`: the two defects of spec §6 (prior state from user data via `ExtractMetaState`; lifecycle conditions on `creationDate` / `transitionForLatestSave` planned against data paths `_meta.*`), and that the new spitest / parity cases expose them on the next dependency update. Title only plus that body; no internal ticket ids.
- [ ] **Step 2: SPI** — merge the Task 1 PR into cyoda-go-spi `main` (`gh api` merge per reference notes). Remove the `go.work` use line. One pin commit: `go get github.com/cyoda/cyoda-go-spi@main`, `go mod tidy`, `make repin-plugins`, tidy again; `COMPATIBILITY.md` row.
- [ ] **Step 3: Verify, once** — after the pin commit: T3 (`make test`), `go vet ./...`, and `go vet ./...` in each `plugins/*`. All PASS. The plugin modules are not re-run here unless the pin changed them since their T1 (it changes only `go.mod`/`go.sum`; CI runs them). Then push and open the PR (Step 5); CI is the full-suite gate. Fix waves after review re-run only T0/T2 for what they touch, plus T1 of a touched plugin; CI re-runs the rest.
- [ ] **Step 4: Gates on the exact head** — `superpowers:requesting-code-review` with a fresh-context reviewer over the whole branch; fix waves get a new reviewer; then `cyoda-go-security-audit` on the final head (tenant isolation of every rewritten statement: each keeps its `tenant_id` predicate; no interpolated meta path remains).
- [ ] **Step 5: PR** into `release/v0.10.0` (check the base before `gh pr create`), body: summary, `Closes #489`, migration notes, Task 7/8 numbers, exit-check output, Cassandra issue link. CI green on the PR head is done.
