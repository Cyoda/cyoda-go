# PostgreSQL point-in-time read cost — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A model-wide read at an instant T on PostgreSQL costs the entities that exist at T, not every entity the model ever held.

**Architecture:** A read at T is `unchanged UNION ALL changed`. The unchanged part reads `entities`; the changed part reads `entity_periods` in "with" mode, or probes `entity_versions` in "without" mode. The mode is chosen when the schema is installed, and the table's existence is its only record. A page at T walks `entities` in id order and stops at the page's end, in both modes.

**Tech Stack:** Go 1.27.5, pgx v5, golang-migrate, PostgreSQL 18, `btree_gist`, testcontainers-go, Helm.

**Spec:** `docs/superpowers/specs/2026-12-27-751-point-in-time-read-cost-design.md`. Read §2 to §8 before any task. "Spec §n" below refers to it.

## Global Constraints

- Work in this worktree, branch `feat/751-pit-read-cost`. All plugin paths below are under `plugins/postgres/` unless they start elsewhere. That module has its own `go.mod`: run its tests from inside it.
- No change to the API, the SPI, or the memory, SQLite and Cassandra backends.
- Setting: `CYODA_POSTGRES_ENTITY_PERIODS`, boolean, default `true`. A non-boolean value is a configuration error, not the default.
- Session setting for the migrations: `cyoda.entity_periods` = `on` or `off`; anything else, or none, makes the migration raise.
- The store factory takes its mode from the database, never from the variable.
- Every statement on `entity_periods` compares `tenant_id`, `model_name` and `model_version` as well as `model_key`.
- A commit never succeeds without its period rows in "with" mode. Nothing after `cyoda_stamp` in a commit waits on a lock.
- `T` always comes from the caller. A new real-time read carries `// realtime: <reason>`.
- `log/slog` only. No issue or task numbers in code, comments, errors, help or documents, except specs, plans, commits and the PR body. Comments describe the present state, not what changed.
- Commit after each green step group. Messages end with `Co-Authored-By: Claude Opus 5.6 <noreply@anthropic.com>`.

## Test-running policy

Run what the change can break, once, and no more. CI runs everything on the PR.

| Tier | Command | When |
|---|---|---|
| T0 | `go test . -run '^(TestA\|TestB)$'` in `plugins/postgres` | RED and GREEN: the task's own tests and the existing ones the task names |
| T1 | `go test ./... > <scratchpad>/task<N>-t1.log 2>&1; echo "exit $?"` in `plugins/postgres` | three times in all: end of Task 1 (seeds), Task 5 (the old query is gone), Task 8 (both modes complete) |
| T2 | `go test -count=1 ./e2e/parity/<backend> -run '<selector>'` | Task 10 only, the named scenarios |
| T3 | `make test`, and `go vet ./...` in the root and the plugin | once, before the PR |
| T4 | CI on the PR | the full suite; never `make test-full` or `make race` locally |

No re-run after a change to a comment, a document or a name that compiles. A review fix re-runs the tests of what it touched. A selector that matches nothing prints `[no tests to run]`: check that the named tests ran. Reviewers run no suites and execute no command from a document.

Add no test beyond those listed unless a defect is found; then one test for that defect. Prefer another row in an existing table to a new test function, and do not repeat at a higher layer what a plugin test already proves.

## Review Focus

1. **An entity deleted and created again after T, or before it** — its `creation_date` stays version 1's, so a T inside the gap must not return it, and a T after the gap must. Task 2, `TestPITReads_RecreatedEntity`.
2. **T exactly equal to a commit instant** — the version written at T is returned and the one it replaced is not; never both, never neither. Task 2, the instants of `TestPITReads_MatchHistory`.
3. **A sort key that is absent or a stray type, with members in both parts and a limit** — the merged order is `spi.LessByOrder`'s. Task 5, `TestPITSearch_MergedOrder`.
4. **A database on an ICU default collation** — ids and text keys still merge in byte order. Task 5, `TestPITSearch_MergedOrder`, collation case.
5. **`btree_gist` installed by an administrator in another schema** — migration, commits and reads work. Task 6, `TestMigratePeriods_ExtensionInAnotherSchema`.

## File structure

| File | Responsibility |
|---|---|
| `migrations/000028_entities_model_modified.{up,down}.sql` | history check, `idx_entities_model_modified`; both modes |
| `migrations/000029_entity_periods.{up,down}.sql` | "with" objects and their fill; nothing for `off` |
| `pit_read.go` (new) | the two parts, the page walk, the one function that differs by mode |
| `entity_periods.go` (new) | mode: parsing, detection, mismatch error, extension install; the period insert |
| `search_base.go` | current-state base, `docRoot`, `docReader`, `committedQuerier`; loses `pitLatest`, `pitBaseQuery`, `pitBaseQueryTemplate`, `pitMetaBaseQuery`, `pitModelQuery` |
| `pit_reference_test.go`, `pit_differential_test.go` (new) | the reference query and the differential test |

## Order

Tasks run in sequence: each uses the one before it. Tests are green after every task. The branch lands as a whole: a database migrated between Tasks 6 and 7 misses period rows and must be created anew. Task 11 can run beside Task 9 or 10 (disjoint files).

---

### Task 1: History check and the index on `entities`

**Files:**
- Create: `migrations/000028_entities_model_modified.up.sql`, `.down.sql`, `migration_000028_test.go`
- Modify: `migration_index_guard_test.go` (grandfathered entry), `consistency_time_test.go:822-826` (seed)

**Interfaces:**
- Produces: `idx_entities_model_modified ON entities (model_name, model_version, tenant_id, last_modified, creation_date)`.

- [ ] **Step 1: Write the failing tests** in `migration_000028_test.go`. Each uses `newCTPool(t, freshCTDatabase(t), 4, nil)`, `postgres.MigrateToVersionForTest(pool, 27)`, a SQL seed, then `MigrateToVersionForTest(pool, 28)`.
  - `TestMigration000028_CreatesIndex`: `pg_get_indexdef('idx_entities_model_modified'::regclass)` contains `(model_name, model_version, tenant_id, last_modified, creation_date)`; migrating to 27 again removes it.
  - `TestMigration000028_AcceptsSoundHistory`: an entity with versions 1, 2 (deleted), 3 at increasing instants migrates.
  - `TestMigration000028_RefusesBrokenHistory`: a table of one broken entity beside a sound one: `version missing` (1, 3), `first version missing` (2 only), `equal instants`, `decreasing instants`, `last_modified differs from the current version`, `creation_date differs from version 1`, `current version has no row` (entities.version 3, versions 1 and 2). Assert for each:

```go
if err == nil || !strings.Contains(err.Error(), "1 entities hold history from before v0.9.0") {
	t.Fatalf("migrate = %v, want the refusal naming one entity", err)
}
// Nothing changed: no index, and both entities' rows are as seeded.
```

- [ ] **Step 2: Run them.** Expected: FAIL, no migration 28.
- [ ] **Step 3: Write the migration.** The up file is a `DO` block that counts the entities breaking any fact of Spec §4 and raises, then the `CREATE INDEX`:

```sql
RAISE EXCEPTION '% entities hold history from before v0.9.0', broken
    USING HINT = 'Create the database anew: its version dates cannot answer a read at an instant.';
```

  Compare each version with its predecessor through `lag()` over `(PARTITION BY entity_id, tenant_id ORDER BY version)`. The down file drops the index. The header states the lock profile: SHARE on `entities` for the build.
- [ ] **Step 4: Correct the seed** at `consistency_time_test.go:822`: use one instant for `creation_date`, `last_modified` and `valid_time`, keep `transaction_time` two hours ahead. Add the guard entry with its own derived lock profile (one plain `CREATE INDEX`; `CONCURRENTLY` is excluded by the migrator's advisory lock, as in 000013's entry).
- [ ] **Step 5: Run** the new tests, `TestMigrations_IndexesOnExistingTablesAreConcurrent` and `TestConsistencyTimeMigration_SeedsFloorFromStoredStamps`. Expected: PASS. Then T1: tests that seed inconsistent rows and then migrate fail here; correct their seeds, never the check.
- [ ] **Step 6: Commit** `feat(postgres): index entities by change date; refuse history that cannot answer an instant (#751)`.

---

### Task 2: The reference and the differential test, on today's reads

**Files:**
- Create: `pit_reference_test.go`, `pit_differential_test.go`

**Interfaces:**
- Produces:
  - `type refRow struct { ID string; Version int64; State string; Doc string }`
  - `func referenceAt(t *testing.T, pool *pgxpool.Pool, tenant spi.TenantID, model spi.ModelRef, at time.Time) []refRow` — sorted by id in byte order; reads `entity_versions` only.
  - `type pitHistory struct { Tenants []spi.TenantID; Models []spi.ModelRef; Instants []time.Time }`
  - `func randomHistory(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool, seed uint64) pitHistory`
  - `func comparePITReads(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool, h pitHistory) []string` — the differences found, each naming the read, tenant, model and instant.
  - `func pitModes(t *testing.T, run func(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool))` — one subtest per mode on a fresh database; until Task 6 only `"without"`.

- [ ] **Step 1: Write the reference query:** per entity the row with the highest `version` where `valid_time <= T`, kept if `change_type <> 'DELETED'`.
- [ ] **Step 2: Write `randomHistory`:** 15 entities per tenant and model (2 × 2), about 5 operations each: create, update, delete, re-create; inside a transaction with 1–4 entities, outside one, and inside a transaction where a savepoint is rolled back and another write follows. Documents: `{"n":<int>,"s":<text>,"opt":<absent in a third of them>}`. `Instants`: every distinct `valid_time`, each minus one microsecond, one hour before the first, one hour after the last. Log the seed.
- [ ] **Step 3: Write `comparePITReads`** for every read of Spec §6.2 through the store's API at every instant: `Count`; `CountByState` with no states and with two; `GetPage` in pages of 7 until empty; `Search` with no filter, with `n >= 50`, with a state condition, and with a filter that leaves a residual, each sorted by `n` descending and by default; `Iterate` with `n >= 50`, sorted and not; `GroupedAggregate` by state, by state with a state condition, by `s`, and by state with `sum(n)`. Expected values come from `referenceAt` and Go code over its rows.
- [ ] **Step 4: Write `TestPITReads_MatchHistory`** (one fixed seed) and `TestPITReads_RecreatedEntity` (create t1, delete t2, create t3, update t4; assert ids and versions at t1, t2, between t2 and t3, t3, t4, and t4 minus 1 µs). Run. Expected: PASS on today's code; this records the behaviour to keep.
- [ ] **Step 5: Write `TestPITReads_ComparisonHasTeeth`:** after a history, move one `entity_versions.valid_time` by one microsecond *between* computing the reference rows and reading; assert `comparePITReads` returns at least one difference. To allow it, `comparePITReads` takes its reference rows through a `func(...) []refRow` parameter whose default is `referenceAt`. Run. Expected: PASS.
- [ ] **Step 6: Commit** `test(postgres): compare every read at an instant with the version history (#751)`.

---

### Task 3: Counts and state statistics from two parts

**Files:**
- Create: `pit_read.go`, `pit_buffers_test.go`
- Modify: `entity_store.go` (`Count`, `CountByState`, `countPITQuery`, `countByStatePITQuery`), `grouped_stats.go` (`groupedMetaQuery`), `export_test.go`, `metadata_only_sql_test.go`

**Interfaces:**
- Produces, in `pit_read.go` (`$1` tenant, `$2` model name, `$3` model version, `$4` T throughout):
  - `type pitCols int` with `pitStateOnly` (entity_id, version, state) and `pitMeta` (`entityMetaColumnList`).
  - `func pitUnchangedMeta(cols pitCols, where string) string`
  - `func pitChangedMeta(periods bool, cols pitCols, where string) string` — `periods` is ignored until Task 8; both values give the version probe.
  - `func pitMetaRows(periods bool, cols pitCols, where string) string` — the two joined by `UNION ALL`; `where` is already shifted and names bare columns, valid at the level of each part's derived table.
  - `func stateOnlyFilter(f spi.Filter) bool` — true for the zero filter and for one whose every leaf is the metadata field `state`.
- `entityStore` and `StoreFactory` gain no field yet; callers pass `false`.

- [ ] **Step 1: Write the failing test** `TestPITCount_BuffersFollowLiveEntities` in `pit_buffers_test.go`: two databases with 500 live entities, one with 500 and one with 20,000 deleted ones, seeded by bulk SQL that satisfies Spec §2, analysed. `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)` of the production statements of `Count` and `CountByState` at a T after the last change:

```go
if big > 2*small {
	t.Errorf("%s at a recent instant reads %d buffers with 20,000 deleted entities, %d with 500", name, big, small)
}
```

- [ ] **Step 2: Run it.** Expected: FAIL, the large model reads many times more.
- [ ] **Step 3: Implement.** Shapes:

```sql
-- unchanged
SELECT <cols> FROM entities
 WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3 AND NOT deleted AND last_modified <= $4
-- changed, "without"
SELECT <cols> FROM (SELECT v.* FROM entities e CROSS JOIN LATERAL (<pitVersionAt>) v
 WHERE e.tenant_id = (SELECT $1::text) AND e.model_name = $2 AND e.model_version = $3
   AND e.last_modified > $4 AND e.creation_date <= $4) latest
 WHERE change_type <> 'DELETED'
```

  Write the tenant with `tenantParam("$1")`. `GroupedAggregate` groups once above `pitMetaRows`, with `pitStateOnly` when it groups by state alone and `stateOnlyFilter(filter)`, else `pitMeta`.
- [ ] **Step 4: Run** the new test, `TestPITReads_*`, `TestMetadataOnlyStatements_*` and `TestTenantParam_*`. Expected: PASS. Update `tenant_param.go`'s rule text: a listing whose rows are the entities changed since an instant writes `tenantParam`, because an unsampled tenant is otherwise planned through an index that reads all its rows.
- [ ] **Step 5: Commit** `perf(postgres): counts at an instant read the entities that exist then (#751)`.

---

### Task 4: The page walk

**Files:**
- Modify: `pit_read.go`, `entity_store.go` (`getPageAsAt`), `export_test.go`
- Test: `entity_page_plan_test.go`, `pit_buffers_test.go`

**Interfaces:**
- Produces: `const getPageAtQuery string` (`$1` to `$4` as above, `$5` limit, `$6` offset), exported to tests as `GetPageAtQueryForTest`. It returns `entityColumnList`.

- [ ] **Step 1: Write the failing test** `TestGetPageAt_StopsAtThePage`: 5,000 live entities, analysed; a first page of 100 reads at most a tenth of the buffers of a page of 5,000, the plan names `idx_entities_model_entity_id` and holds no `Sort` node.
- [ ] **Step 2: Run it.** Expected: FAIL if today's statement sorts; if it already passes, keep it as the guard and make the RED the next step's plan assertion that an unchanged entity's row does not probe `entity_versions` (`idx_ev_bitemporal` loops = 0 at a T after the last change).
- [ ] **Step 3: Implement.** The walk and its filter are one statement in both modes:

```sql
SELECT <entityColumnList> FROM entities e CROSS JOIN LATERAL (
    SELECT <e's columns> WHERE e.last_modified <= $4
    UNION ALL
    SELECT <columns> FROM (<pitVersionAt with doc>) v WHERE e.last_modified > $4 AND v.change_type <> 'DELETED'
) r
 WHERE e.tenant_id = $1 AND e.model_name = $2 AND e.model_version = $3
   AND e.creation_date <= $4 AND NOT (e.deleted AND e.last_modified <= $4)
 ORDER BY e.entity_id COLLATE "C" LIMIT $5 OFFSET $6
```

  Keep the `LATERAL` form only if the plan evaluates the probe solely for changed entities; the test decides.
- [ ] **Step 4: Run** the new test, `TestPITReads_*`, the existing page tests. Expected: PASS.
- [ ] **Step 5: Commit** `perf(postgres): a page at an instant stops at the page's end (#751)`.

---

### Task 5: Search, Iterate and document statistics from two parts; the old base goes

**Files:**
- Modify: `pit_read.go`, `search_base.go`, `searcher.go`, `grouped_stats.go`, `unique_lookup.go`, `export_test.go`
- Test: `pit_search_test.go` (new), `document_once_sql_test.go`, `pit_plan_test.go`, `query_planner_test.go`, `metadata_only_sql_test.go`, `entity_columns_test.go`

**Interfaces:**
- Produces:
  - `type orderTerm struct{ expr, direction string }` and `func orderTerms(order []spi.OrderSpec, d *docReader) ([]orderTerm, error)`, the entity-id tiebreaker included; `orderByClause` renders from it, so both states share one rule.
  - `type pitPlans struct{ unchanged, changed sqlPlan }` and `func (s *entityStore) planAt(filter spi.Filter) (pitPlans, error)`: `unchanged` over `s.currentRoot()`, `changed` over `statementRoot(true)`. The residual is `unchanged.residual`.
  - `func (s *entityStore) pitScanQuery(entityName, modelVersion string, at time.Time, plans pitPlans, order []spi.OrderSpec, limit int) (string, []any, error)` — `limit` 0 means none.
  - `func pitDocRows(periods bool, colsUnchanged, colsChanged string, plans pitPlans, readsU, readsC docReads, baseArgs int) (string, []any)` — each part reads each document once.
  - `currentRoot()` loses its parameter. `entityScanQuery` keeps the current state only.
- Consumes: `pitUnchangedMeta`, `pitChangedMeta` (Task 3).

- [ ] **Step 1: Write the failing tests** in `pit_search_test.go`:
  - `TestPITSearch_UsesOperatorIndex`: with an operator's index on `cyoda_string_key(doc->'code')`, 5,000 entities unchanged since T; the plan of `Search` on `code` at T names that index. Same for a sort by an indexed field with a limit: no `Sort` over the unchanged part.
  - `TestPITSearch_MergedOrder`: six entities, three unchanged and three changed since T, keys `5`, `"x"` (stray), absent, spread over both parts; `Search` at T with limit 6 ascending and descending equals the reference rows sorted by `spi.LessByOrder`; again on a database created with `LOCALE_PROVIDER icu ICU_LOCALE 'en-US'` and ids that differ only in case.
  - `TestPITSearch_LimitProbe`: four matches in the unchanged part and three in the changed part; limit 7 returns 7, limit 6 returns `spi.ErrSearchResultLimitExceeded`.
  - `TestPITStats_GroupInBothParts`: one group with members in both parts is one bucket; `count`, `sum`, `avg`, `min`, `max` equal the values over all members; with `MaxBuckets` = the number of groups there is no overflow, with one fewer there is.
- [ ] **Step 2: Run them.** Expected: `UsesOperatorIndex` FAILS. The others pass on today's code and guard the change.
- [ ] **Step 3: Implement.** With a limit:

```sql
SELECT <entityColumnList> FROM (
    (SELECT <cols>, <expr_i> AS sk_i … <unchanged, filter> ORDER BY <expr_i dir_i> LIMIT $n)
    UNION ALL
    (SELECT <cols>, <expr_i> AS sk_i … <changed, filter> ORDER BY <expr_i dir_i> LIMIT $n)
) u ORDER BY sk_0 <dir_0>, … LIMIT $n
```

  Without a limit the parts are neither ordered nor limited. The key expression in a part's `ORDER BY` is the expression itself, so an index can match it. The collation of a text key travels with its column; the ICU case proves it. Filter arguments are bound once per part, the changed part's placeholders shifted past the unchanged part's. Statistics project group keys and aggregate arguments in each part and group once above.
- [ ] **Step 4: Delete the old base:** `pitLatest`, `pitBaseQuery`, `pitBaseQueryTemplate`, `pitMetaBaseQuery`, `pitModelQuery`, the point-in-time branch of `docOnceScanQuery` that is no longer called, their exports, and comments that describe the walk over every entity. Exit check, expected empty:

```bash
grep -rnE 'pitLatest|pitBaseQuery|pitMetaBase|pitModelQuery|PITBaseQueryForTest|PITMetaBaseQueryForTest' plugins/postgres
```

  `TestPITBaseQuery_ProbesPerEntity` becomes `TestPITChangedPart_ProbesPerEntity` over the changed part, with half the entities changed since T.
- [ ] **Step 5: Extend `TestPITCount_BuffersFollowLiveEntities`** to `Search` with a limit and to grouped statistics by a data field, and rename it `TestPITReads_BuffersFollowLiveEntities`. Run it, `TestPITReads_*`, `TestDocumentReferencedOnce`, `TestDocumentOnce_Plans`. Expected: PASS.
- [ ] **Step 6: T1, commit** `perf(postgres): searches and statistics at an instant read two disjoint parts (#751)`.

---

### Task 6: The installation mode

**Files:**
- Create: `entity_periods.go`, `entity_periods_mode_test.go`, `migrations/000029_entity_periods.{up,down}.sql`, `migration_000029_test.go`
- Modify: `config.go`, `plugin.go`, `migrate.go`, `store_factory.go`, `config_defaults_test.go`, `export_test.go`, `migrate_concurrency_test.go`

**Interfaces:**
- Produces:
  - `config.EntityPeriods bool`; `func envEntityPeriods(getenv func(string) string) (bool, error)`, used by `parseConfig` and `RunMigrateWithDSN`. Error: `CYODA_POSTGRES_ENTITY_PERIODS=%q is not a boolean`.
  - `func hasEntityPeriods(ctx context.Context, q Querier) (bool, error)` — `to_regclass(quote_ident(current_schema()) || '.entity_periods') IS NOT NULL`.
  - `func checkEntityPeriodsMode(ctx context.Context, pool *pgxpool.Pool, want bool) error` with both messages of Spec §3.
  - `func installPeriodExtension(ctx context.Context, db *sql.DB) error`
  - `migrationRuntimeParams`, `openDB`, `ensureSchema`, `ensureSchemaWith`, `runMigrations`, `runMigrationsWith`, `migratePoolConfig` each take `periods bool` directly after their last existing non-hook parameter.
  - `StoreFactory.periods bool`, set in `newStoreFactoryWithKeys` from `hasEntityPeriods`; `entityStore.periods`, set in `EntityStore`; `TransactionManager.periods`, set in `setTransactionManager` from the factory, so a manager built on its own cannot miss it.
  - Tests: `MigrateWithoutPeriodsForTest(pool) error`; `MigrateToVersionForTest` installs the extension; `pitModes` runs `"with"` and `"without"`.

- [ ] **Step 1: Write the failing tests.**
  - `TestEnvEntityPeriods`: `""`→true, `"true"`, `"false"`, `"0"`, `"1"`; `"maybe"`, `"on"` and `" "` are errors.
  - `TestMigratePeriods_FreshDatabase`: "with" creates the table, `idx_entity_periods_model_period`, `cyoda_model_key`, the tenant policy, and row-level security; "without" creates none of them and no `btree_gist`. Both end at version 29.
  - `TestMigratePeriods_FillsFromHistory`: a `randomHistory` written at version 28; after 29 the table equals the rows of Spec §4 derived from `entity_versions` in Go.
  - `TestMigratePeriods_MissingSetting`: running the file on a connection without `cyoda.entity_periods`, and with `maybe`, raises an error naming the setting.
  - `TestMigratePeriods_Down`: 29 → 28 drops the objects, keeps the extension, and works in "without" mode too.
  - `TestMigratePeriods_ExtensionInAnotherSchema`: `CREATE SCHEMA ext; CREATE EXTENSION btree_gist SCHEMA ext` first; migration and a commit succeed.
  - `TestMigratePeriods_ExtensionRefused`: a role without `CREATE` on the database: the error names `CREATE EXTENSION btree_gist` and `CYODA_POSTGRES_ENTITY_PERIODS=false`; `schema_migrations.dirty` is false; `false` then succeeds. `cyoda_stamp` and the other objects must belong to that role: grant it the schema.
  - `TestMigratePeriods_ConcurrentInstall`: two "with" migrations at once on a fresh database both succeed.
  - `TestEnsureSchema_ModeMismatch`: both directions, with auto-migrate and without, give the exact message of Spec §3; a matching mode starts. Run it for `RunMigrateWithDSN` too.
  - `TestStoreFactory_ModeFromDatabase`: a factory over a "without" database has `periods` false whatever the variable says.
- [ ] **Step 2: Run them.** Expected: FAIL to compile, then fail.
- [ ] **Step 3: Implement.** In 000029, one `DO` block reads `current_setting('cyoda.entity_periods', true)` and runs the "with" DDL of Spec §4 through `EXECUTE`. The key function, the only copy of the formula:

```sql
CREATE FUNCTION cyoda_model_key(tenant text, name text, version text) RETURNS bigint
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    RETURN ('x' || substr(md5(length(tenant)::text || ':' || tenant || length(name)::text || ':' || name
                              || length(version)::text || ':' || version), 1, 16))::bit(64)::bigint;
```

  The fill orders by the period's end, then come the index build and `ANALYZE entity_periods`. The extension is installed only when the database's version is below 29. The down file uses `DROP TABLE IF EXISTS` and `DROP FUNCTION IF EXISTS`.
- [ ] **Step 4: Run** the new tests, `TestConfigVars_DefaultsMatchParseConfig`, `TestEnsureSchema_*`, `TestRunMigrateWithDSN_*`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(postgres): installation mode for the entity period table (#751)`. State in the commit body that period rows are written from the next commit on, and that no read uses them yet.

---

### Task 7: Every commit writes its period rows

**Files:**
- Modify: `entity_periods.go`, `transaction_manager.go` (`stampCommitInstant`), `entity_store.go` (`stampOwnCommitInstant`), `tenant_param_test.go` if its rule sees the new statement
- Test: `entity_periods_write_test.go` (new)

**Interfaces:**
- Produces: `func insertPeriods(ctx context.Context, q Querier, sel periodSelector) error` with `type periodSelector struct{ tenant, txID, entityID string; version int64 }`: `txID` set selects by `transaction_id`; otherwise by `(entity_id, tenant_id, version)`. The statement is Spec §5's.
- Test helper: `func assertPeriodsMatchHistory(t *testing.T, pool *pgxpool.Pool)` — the table equals the rows derived from `entity_versions`; `TestMigratePeriods_FillsFromHistory` uses it too.

- [ ] **Step 1: Write the failing tests.**
  - `TestPeriods_MatchHistory`: `randomHistory` in "with" mode, then `assertPeriodsMatchHistory`.
  - `TestPeriods_SavepointRollback`: an update rolled back to a savepoint leaves no row; an update after it leaves one.
  - `TestPeriods_CommitRefused`: with version 1's row removed (foreign key and all, by SQL), and with version 1's `valid_time` moved to 2100, an update fails to commit, inside a transaction and outside one; the entity still reads at its old version and no period row exists.
  - `TestPeriods_WithoutModeWritesNothing`: commits succeed on a "without" database.
  - `TestPeriods_CompareAndSave`: one row after a compare-and-save outside a transaction.
- [ ] **Step 2: Run them.** Expected: FAIL, the table stays empty.
- [ ] **Step 3: Implement**, as the last statement on `entities` data in each stamp function, only when `periods` is true. A constraint violation (23502, 23514, 22000) is an internal error: it must not be classified as a retryable conflict. Extend `stampCommitInstant`'s lock note: the insert can only conflict on a key for an entity whose `entities` row this transaction holds.
- [ ] **Step 4: Run** the new tests and `commit_instant_test.go`'s. Expected: PASS.
- [ ] **Step 5: Commit** `feat(postgres): a commit records the period of each version it replaces (#751)`.

---

### Task 8: Reads at T use the period table

**Files:**
- Modify: `pit_read.go`, the callers that pass `false` (now `s.periods`), `export_test.go`
- Test: `pit_differential_test.go`, `pit_buffers_test.go`, `pit_isolation_test.go` (new)

**Interfaces:**
- Consumes: `entityStore.periods` (Task 6), rows from Task 7.
- Produces: the `periods` branch of `pitChangedMeta` and of `pitDocRows`. No other function in the package branches on the mode for reads.

- [ ] **Step 1: Write the failing tests.**
  - `TestPITReads_OldInstantFollowsLiveEntities` ("with" only): a constant 500 entities alive at an old T, with 500 or 20,000 created and deleted since; `Count` and `CountByState` at the old T read at most twice the buffers.
  - `TestPITCount_ReadsNoVersionRow` ("with" only): the plans of `Count`, `CountByState` and statistics by state with a state condition do not name `entity_versions`.
  - `TestPITReads_ModelKeyCollision`: replace `cyoda_model_key` by one that returns 1 and rewrite `model_key` to 1 on all rows; two models in each of two tenants; `comparePITReads` finds no difference.
  - Teeth, in `pit_differential_test.go`: on a "with" database, moving one period's end by one microsecond gives a difference; deleting one period row gives a difference.
- [ ] **Step 2: Run them.** Expected: FAIL (the teeth because reads ignore the table).
- [ ] **Step 3: Implement.** State-only columns read `entity_periods` alone; every other read joins the version:

```sql
SELECT <cols> FROM entity_periods p
  JOIN entity_versions ev ON ev.entity_id = p.entity_id AND ev.tenant_id = p.tenant_id AND ev.version = p.version
 WHERE p.model_key = cyoda_model_key($1::pg_catalog.text, $2::pg_catalog.text, $3::pg_catalog.text) AND p.tenant_id = $1
   AND p.model_name = $2 AND p.model_version = $3 AND p.period @> $4::timestamptz
```

  Documents are decompressed once per row, after the metadata conjuncts, as in "without" mode.
- [ ] **Step 4: Run** the new tests, `TestPITReads_*` and `TestPITSearch_*` in both modes. Expected: PASS.
- [ ] **Step 5: Run `TestConformance` in both modes:** `newConformancePool` takes the mode; `TestConformance` runs `"with"` and `"without"` subtests. Expected: PASS. T1.
- [ ] **Step 6: Commit** `perf(postgres): reads at an old instant use the period table (#751)`.

---

### Task 9: Plans for a tenant the planner has not sampled

**Files:**
- Modify: `tenant_index_plan_test.go`, and `pit_read.go` or `entity_periods.go` where a plan is wrong

- [ ] **Step 1: Correct and extend the seed:** `last_modified` equals version 3's `valid_time`; `creation_date` equals version 1's; `transaction_time` agrees. Add to `listModel`, per tenant, 20 deleted entities for each live one. In "with" mode fill `entity_periods` by the migration's fill statement and add it to `planTables`.
- [ ] **Step 2: Run the fixture in both modes** (`newPlanFixture(t, periods bool)`) and add listings at an instant before the last changes and at one after them: `GetPage`, `Count`, `CountByState`, `Search` on a field, sorted `Search` with a limit, grouped statistics by state and by a data field, `Iterate`. The period insert is covered by the existing transaction operations: check the log contains it.
- [ ] **Step 3: Run** `TestUnsampledTenant_PointStatementsReadOnlyTheirRows`. For each statement that reads the tenant, apply `tenantParam` first; if that does not fix it, change the statement, not the bound. Expected at the end: PASS in both modes.
- [ ] **Step 4: Prove the guard:** replace `tenantParam("$1")` in the "without" changed part by `$1`; the test must fail. Restore it.
- [ ] **Step 5: Commit** `test(postgres): instant reads of an unsampled tenant read their rows (#751)`.

---

### Task 10: The running product

**Files:**
- Modify: `e2e/parity/temporal.go` (`RunPITDeletedSinceInstant`)
- Create: `e2e/parity/postgres/entity_periods_test.go`

**Interfaces:**
- Consumes: `FreshStackFixture.NewFreshStack(t, env)`; client methods `ListEntitiesByModelAt`, `SyncSearchAt`, `QueryGroupedStats`.

- [ ] **Step 1: Extend `RunPITDeletedSinceInstant`** with a second entity deleted before the instant: at the instant the list, the search, the statistics by state and the entity count each hold the first entity and not the second. Use the client's existing calls; where the client has no call at an instant for the count, add one beside `ListEntitiesByModelAt`. Run it on memory, sqlite and postgres. Expected: PASS on all three. A difference on one backend is a bug to report, not a case to drop.
- [ ] **Step 2: Write `TestEntityPeriodsFalse_ReadsAtAnInstant`:** a fresh stack with `CYODA_POSTGRES_ENTITY_PERIODS=false`; over HTTP create, update and delete entities; at an instant before the update the list, search, count and statistics give the old states and documents. This is the spec's end-to-end case; it lives here because this fixture starts a binary with its own environment and database.
- [ ] **Step 3: Write `TestEntityPeriods_NodeRefusesOtherMode`:** `cyoda migrate` with `true`, then a node with `false` on that database exits non-zero and prints the message of Spec §3.
- [ ] **Step 4: Confirm the gRPC and HTTP point-in-time tests cover the default mode:** list them with `grep -rln 'pointInTime\|PointInTime' internal/grpc internal/e2e` and name them in the PR body. Do not run them here: CI does.
- [ ] **Step 5: Commit** `test: reads at an instant on an installation without the period table (#751)`.

---

### Task 11: Helm and documentation

**Files:**
- Modify: `deploy/helm/cyoda/values.yaml`, `values.schema.json`, `templates/configmap.yaml`, `README.md` of the chart; `cmd/cyoda/help/content/config/database.md`, `crud.md`, `search.md` (PAGINATION), `helm.md`, `cli/migrate.md`; `README.md`; `docs/PRD.md`, `docs/ARCHITECTURE.md`, `docs/plugins/POSTGRES.md`; `CHANGELOG.md`; `docs/adr/README.md`
- Create: `docs/adr/0006-postgres-point-in-time-reads.md`

- [ ] **Step 1: Chart.** `postgres.entityPeriods: true`, a boolean in the schema, rendered as `CYODA_POSTGRES_ENTITY_PERIODS: {{ .Values.postgres.entityPeriods | quote }}` in the ConfigMap that the migration Job and the pods share. Check: `helm template` with the default and with `--set postgres.entityPeriods=false` renders `"true"` and `"false"`; `--set-string postgres.entityPeriods=maybe` is refused.
- [ ] **Step 2: Help**, one topic at a time, by Spec §10 and these rules: say what an operator or client can rely on and do; no internals of the period table. `config/database.md`: the variable, how to choose, fixed at installation, the extension. `crud.md`: which reads at T can use an operator's index, and that async search still reads and stores every match. `search.md` line 400 now says no operator index serves an async search: correct it. `cli/migrate.md`: the extension error, the mode mismatch, the refusal of history from before v0.9.0 with its dirty version. `helm.md`: the value, and scaling to zero before `helm upgrade`.
- [ ] **Step 3: Find every other statement of the old behaviour:**

```bash
grep -rnEi 'every entity (the|of the) model|per[- ]entity probe|probes each|no operator index|lateral|idx_ev_bitemporal' README.md docs/PRD.md docs/ARCHITECTURE.md docs/CONCURRENCY.md docs/plugins cmd/cyoda/help/content
```

  Read each hit and correct the ones that are no longer true.
- [ ] **Step 4: ADR 0006:** context, the decision (two parts; the period table as an installation mode, "with" as default), and the alternatives rejected with their measured numbers from Spec §8. `CHANGELOG.md` under Unreleased: Breaking (all nodes stopped before the upgrade; history from before v0.9.0 refused; `btree_gist` needed by default), Added (the variable and chart value), Changed (cost of reads at an instant). `COMPATIBILITY.md` only if the chart `version:` changes.
- [ ] **Step 5: Run** `go test ./cmd/cyoda/... ./app/...`. Expected: PASS. **Commit** `docs: point-in-time reads and the period table (#751)`.

---

### Task 12: The performance harness and the final numbers

**Files:**
- Modify: `perf/dataset_test.go`, `perf/gensql_test.go`, `perf/catalog_test.go`, `perf/shape_check_test.go`, `perf/session_test.go`, `perf/config_test.go`, `perf/README.md`, `scripts/perf.sh`

**Interfaces:**
- Consumes: the fill statement of 000029, `assertPeriodsMatchHistory` (as SQL).

- [ ] **Step 1:** The harness takes the mode (`CYODA_PERF_ENTITY_PERIODS`, default `true`), records it in the dataset's parameters, and refuses a kept dataset of the other mode. After the bulk load in "with" mode it fills `entity_periods`, builds nothing twice, and fails if the rows differ from those derived from `entity_versions`.
- [ ] **Step 2:** Catalogue entries at an old instant (the 5th percentile of `last_modified`) beside the existing ones: `pit_old_count`, `pit_old_count_by_state`, `pit_old_page_first`, `pit_old_search_customer`.
- [ ] **Step 3: Measure tier M** in "with" and "without" mode; the baseline is the kept `v0.10.0-after-749` run. It needs 4.5 GiB of free Docker disk beyond the reserve.
- [ ] **Step 4: Check the limits:** `tx_update`, `tx_create`, `tx_delete` in "with" mode within 10% of the baseline; `pit_old_count` in "with" mode at most twice `pit_count` and at least three times faster than in "without" mode. If one fails, stop and bring Paul the numbers.
- [ ] **Step 5: Commit** `perf(postgres): harness entries for an old instant and both modes (#751)`.

---

## After the last task

1. T3, then `superpowers:verification-before-completion`.
2. `superpowers:requesting-code-review`: a fresh reviewer over the whole branch.
3. PR into `release/v0.10.0`. Body: summary, both modes, the measured table, the upgrade steps, `Closes #751`.
4. `cyoda-go-security-audit` by a new reviewer over the whole range, on the exact final head, again after any fix.
5. CI green on that head, read from the printed check list. The merge needs Paul's approval.

## Spec coverage

| Spec | Task |
|---|---|
| §3 modes, startup check, extension | 6, 10 (Step 3) |
| §3 Helm, upgrade | 11 |
| §4 index, history check | 1 |
| §4 period table, key, fill | 6 |
| §5 writes | 7 |
| §6.1, §6.2 | 3, 5, 8 |
| §6.3 page walk | 4 |
| §7 reference, differential, matrix | 2, 6–8, 10 |
| §8 plan tests, buffers, measurements | 3–5, 8, 9, 12 |
| §9 nothing to build | – |
| §10 documentation | 11 |
