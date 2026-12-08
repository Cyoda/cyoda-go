# Entity metadata in real columns (PostgreSQL and SQLite) — design

Issue: cyoda-go#489 (absorbs #732). Milestone v0.10.0. Branch `feat/489-meta-columns` from `release/v0.10.0`.

## 1. Intent

The PostgreSQL plugin keeps entity metadata inside the entity's JSON document, under the key `_meta`. The SQLite plugin keeps it in a separate JSON BLOB column, `meta`. This causes two problems.

1. **Data loss on PostgreSQL.** The write replaces any top-level `_meta` field in the entity's data with the metadata block (`plugins/postgres/entity_doc.go:92`), and the read deletes it (`:117`). An entity whose data has a `_meta` field loses that field without an error. `_meta` is a legal field name (`e2e/parity/model_field_name.go:86`). Memory and SQLite keep it.
2. **Read cost on both backends.** A statement that filters, counts or groups on metadata must read and decode the document (PostgreSQL) or the `meta` BLOB (SQLite) of every row it visits. On PostgreSQL each separate reference to `doc` in a statement decompresses the document again. The performance baseline (tier L, 75,000 entities per model) measured 298k–458k pages for count and statistics by state, and 571k–765k pages for point-in-time reads, partly for this reason.

**Ruling (Paul, 2026-12-07):** state, deleted and all other standard metadata fields are real, typed columns. The stored document holds only the entity's domain data. A statement reads each row's document at most once, and a statement that needs only metadata does not read the document. SQLite is in scope, in the same change. The schema migration converts existing rows in place.

The Cassandra plugin already stores its metadata in columns and needs no schema change.

## 2. Goals, non-goals, anti-goals

**Goals**
- G1. On PostgreSQL and SQLite, every `spi.EntityMeta` field and the deletion fact are columns on `entities` and `entity_versions`. PostgreSQL `doc` and SQLite `data` hold domain data only. SQLite's `meta` column is dropped.
- G2. An entity whose data has a top-level `_meta` field round-trips unchanged on every backend.
- G3. A data-source condition on `$._meta...` (a model that declares a `_meta` field) matches the entity's own data on every backend, including `IS_NULL` / `NOT_NULL`, in search and grouped statistics.
- G4. A statement that needs only metadata reads no document: count, count by state, grouped statistics by state only, the point-in-time liveness check, the transaction-id check, version history metadata.
- G5. A statement that needs the document reads it at most once per row (PostgreSQL; SQLite where measurement shows repeated reads cost pages, §5.6).
- G6. The migration converts existing rows in place on both backends. A migration test proves it.
- G7. Metadata search, sort and grouping (`SourceMeta`) return the same results as before.

**Non-goals**
- Index shape for tenant statistics (#749). The new state index follows the current index convention. #749 later applies its rule to every index, this one included.
- Exact pushdown of field and unique-key search (next work item, #442 area).
- The point-in-time period table (#751). This change makes the liveness check a column read; #751 builds on it.
- A new API, error code or client-visible field. The client contract does not change, except that the `_meta` data-loss defect is gone.

**Anti-goals (a failure even if it works)**
- Two sources of truth for one metadata value (a column and a copy in a document or BLOB).
- A fallback that reads metadata from the old location when a column is empty.
- A migration that leaves a half-converted database. Each backend's conversion is one atomic step; a row it cannot convert fails the migration.
- Any `_meta` reference left in PostgreSQL production code, or any `json_extract(... meta ...)` left in SQLite production code.

## 3. Constraints

- Correctness over availability; fail closed (`.claude/rules/correctness-over-availability.md`).
- Backend parity: memory, SQLite, PostgreSQL and Cassandra must agree on every contract this change touches.
- TDD per `.claude/rules/tdd.md`; RED must be shown on the unfixed code for each defect.
- PostgreSQL index rule: an index on an existing table is created `CONCURRENTLY`, alone in its migration file (`plugins/postgres/migration_index_guard_test.go`).
- SQLite migrations run with `NoTxWrap: true` (`plugins/sqlite/migrate.go`); a file that needs atomicity writes its own `BEGIN; … COMMIT;` (as 000009 and 000010 do). `DROP COLUMN` refuses a column that a view uses: views `entities_readable` and `entity_versions_readable` (`000001:122-132`) reference `meta` and must be recreated.
- No production instances exist; no downgrade path to an older binary is required beyond the usual `.down.sql` files.
- Business time comes from the injected clock (`.claude/rules/time-reads.md`); this change adds no time reads.

## 4. Current state (verified 2026-12-07)

**PostgreSQL** (last migration 000018)
- `entities`: `tenant_id, entity_id, model_name, model_version, version, deleted, doc, creation_date, last_modified`. No `transaction_id` column.
- `entity_versions`: `tenant_id, entity_id, model_name, model_version, version, valid_time, transaction_time, wall_clock_time, transaction_id, creation_date, doc`. No `deleted` or `change_type` column.
- `_meta` keys (`entity_doc.go:13-35`): id, tenant_id, model_name, model_version, version, state, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id, transition, deleted.
- The read path takes ID, tenant, model and version from `_meta` rather than from the row's columns (`entity_doc.go:101-158`).
- A save writes the `entities` row twice: an upsert with `doc = 'null'` to learn the version, then `UPDATE entities SET doc` with the version embedded (`entity_store.go:300-356`).
- A delete reads the full document, rewrites `_meta` and writes it to `entities` and to a tombstone version; the tombstone keeps the previous domain data (`entity_store.go:919-1042`). No reader returns a tombstone's data: `GetVersionByTransaction` never matches a deleted version (`entity_store.go:1337-1339`), and it is the only SPI reader that returns an `EntityVersion` with an entity (`cyoda-go-spi persistence.go:507`).
- `entities_state_idx` indexes `(doc->'_meta'->>'state')`; `CountByState` wraps the state in `COALESCE`, so the index is not used (`entity_store.go:1163`, `000002:44-46`).
- Statements that read `doc` more than once per row: current-state search and iterate (each pushed leaf references `doc` once or twice, each data sort key once more), the point-in-time base (`search_base.go:54-70`), `CountByState`, `GroupedAggregate` (`grouped_stats.go:411-479`), `GetVersionByTransaction`.
- `fieldExpr` maps meta paths through `metaJSONKey`, `directMetaColumns`, `directTemporalMetaColumns`, with a fallback `doc->'_meta'->>path` (`query_planner.go:472-490`).

**SQLite** (last migration 000014)
- `entities`: `…, version, data BLOB NOT NULL, meta BLOB, deleted, created_at, updated_at`.
- `entity_versions` (`WITHOUT ROWID`): `…, version, data BLOB, meta BLOB, change_type, transaction_id, submit_time, user_id`.
- `meta` holds `entityMetaDB` (`entity_store.go:50-66`). A tombstone's `meta` holds only attribution kind and executor (`marshalTombstoneMeta`, `:96-103`).
- A delete does not update `entities.meta`: the deleted row keeps the last save's metadata (`entity_store.go:856-858`, `txmanager.go:1068-1070`).
- Metadata reads: `CountByState` (`:1206-1221`), state grouping (`grouped_stats.go:419`), the overlay state projection (`tx_overlay.go:208-220`), `committedTxID` (`:637-639`), `GetVersionMetadata` (`:1540-1594`), `fieldExpr` / `orderByFieldExpr` via `metaBlobKey` (`searcher.go:382-388`, `query_planner.go:510-524`).

**Defect found during research (SQLite):** `GetAsAt` (`entity_store.go:745-770`) selects `json(ev.meta)` but not the `change_type` column, and decides "deleted" from `e.Meta.ChangeType`, which it fills from the BLOB. A tombstone BLOB has no change type, so the check never fires: an as-at read at an instant after a delete returns an entity with no data and blank metadata instead of not-found. No conformance case covers an as-at read after a delete (`cyoda-go-spi spitest/entity.go:55-58`).

**Cassandra:** metadata is stored in columns (`internal/cql/migrations/000001`, `000004`). Its lifecycle indexer, however, reads the prior state from `_meta.state` inside the entity's own previous data (`internal/tx/tx_coordinator.go:953-962`, `ExtractMetaState`). A conformance case plants `{"_meta":{"state":…}}` in the data to exercise that path (`spitest/entity.go:805-835`). This is a Cassandra defect outside this change (§8).

## 5. Design

### 5.1 Columns

New columns are `NOT NULL` with default `''` for text, matching the Go zero values (no `COALESCE` in statements). Existing columns keep their names.

| `spi.EntityMeta` field | PostgreSQL `entities` | PostgreSQL `entity_versions` | SQLite `entities` | SQLite `entity_versions` |
|---|---|---|---|---|
| ID, TenantID, ModelRef, Version | existing | existing | existing | existing |
| CreationDate | `creation_date` (existing) | `creation_date` (existing) | `created_at` (existing) | **`created_at`** new |
| LastModifiedDate | `last_modified` (existing) | `transaction_time` (existing) | `updated_at` (existing) | `submit_time` (existing) |
| TransactionID | **`transaction_id`** new | existing | **`transaction_id`** new | existing |
| ChangeType | **`change_type`** new | **`change_type`** new | **`change_type`** new | existing |
| deletion fact | `deleted` (existing) | `change_type = 'DELETED'` | `deleted` (existing) | `change_type = 'DELETED'` |
| State | **`state`** new | **`state`** new | **`state`** new | **`state`** new |
| TransitionForLatestSave | **`transition`** new | **`transition`** new | **`transition`** new | **`transition`** new |
| ChangeUser | **`change_user`** new | **`change_user`** new | **`change_user`** new | `user_id` (existing) |
| ChangeUserKind | **`change_user_kind`** new | **`change_user_kind`** new | **`change_user_kind`** new | **`change_user_kind`** new |
| ChangeExecutor.ID / .Kind | **`change_executor_id`**, **`change_executor_kind`** new | same, new | same, new | same, new |

**Deletion on `entity_versions` is `change_type = 'DELETED'`**, not a separate boolean. The SPI defines deletion that way (`EntityVersionMeta.Deleted` "is canonical: derived from ChangeType == "DELETED"", `cyoda-go-spi types.go`), SQLite already uses it, and a second column would be a second source of truth. On `entities`, `deleted` stays (partial indexes use `WHERE NOT deleted`), and a `CHECK (deleted = (change_type = 'DELETED'))` keeps the two consistent.

**Document column:** PostgreSQL `entity_versions.doc` and SQLite `entity_versions.data` are `NULL` for a deleted version: a deletion has no data, and no reader returns it (§4). PostgreSQL drops `NOT NULL` on `entity_versions.doc`. `entities.doc` / `entities.data` stay `NOT NULL`; a delete leaves them unchanged.

### 5.2 Write path

- **PostgreSQL save** writes the `entities` row once. The upsert sets the document and every metadata column in the same statement; `change_type` is `'CREATED'` on insert and `'UPDATED'` in the `DO UPDATE` arm, and `version` is `1` / `entities.version + 1` as today. The second `UPDATE entities SET doc` is deleted: it existed only because the document embedded the version and change type.
- **PostgreSQL delete** no longer reads or rewrites the document. It updates the `entities` metadata columns and inserts a tombstone version with `doc = NULL`.
- **SQLite save, delete, commit flush and same-transaction create-then-delete** (`entity_store.go:421-532, 856-874`; `txmanager.go:486-522, 964-1087`) write columns instead of the `meta` BLOB. A delete now also sets `change_type = 'DELETED'`, `transaction_id` and the attribution columns on the `entities` row, as PostgreSQL does.
- `entity_doc.go` (`entityMeta`, the merge and strip) and SQLite's `entityMetaDB`, `marshalEntityMeta`, `marshalTombstoneMeta`, `unmarshalEntityMeta`, `parseStoredMeta` are deleted. The marshal step is the domain data as given (the existing `null` and empty-object rules stay: data that is JSON `null` is refused; `{}` round-trips as `{}`).
- Commit stamping (`stampOwnCommitInstant`, `stampCommitInstant`, `cyoda_stamp`) is unchanged: it already writes columns only.

### 5.3 Read path

- Every reader builds `spi.EntityMeta` from columns, including ID, tenant, model and version. `Data` is the document for a live version, `nil` for a deleted version.
- **Metadata-only statements read no document:** `Count`, `CountByState` (no `COALESCE`, uses the state index), grouped statistics grouped only by state, the point-in-time liveness filter (`change_type <> 'DELETED'` replaces `(doc->'_meta'->>'deleted')::boolean`), `compareTxID` / `committedTxID`, `GetVersionMetadata`, and the existence checks SQLite runs through `getSnapshot` (tx `Delete`, tx `Exists`).
- **SQLite `GetAsAt`** reads `change_type` from the column and returns not-found for a deleted version (fixes the defect in §4).

### 5.4 Search, sort and grouping on metadata

- `fieldExpr`, `orderByFieldExpr` and grouped statistics map every meta name the engine accepts to its column. The accepted names are the SPI's (`cyoda-go-spi order_class.go:101-108`, `filter_match.go:88-133`): `id`, `state`, `creationDate`, `lastUpdateTime`, `transitionForLatestSave`, `transactionId`, and the storage aliases each plugin already accepts (`directMetaColumns`, `metaBlobKey`). The builder lists which names actually reach each plugin and maps each one.
- The fallback arm that reads an unknown meta path from the document or BLOB is removed. A meta path with no column is an error from the planner (it is unreachable after engine validation; the error is the fail-closed answer, not a fallback).
- `metaJSONKey` / `metaBlobKey` are replaced by one name→column table per plugin, which also serves `validateOrderSpecs` as the allow-list.
- A **data** path `_meta.x` compiles to `doc->'_meta'->>'x'` (PostgreSQL) / `json_extract(data, '$._meta.x')` (SQLite) exactly as before. With the metadata gone from the document, that now reads the user's own field, which is G3. No special case is written for it.

### 5.5 Indexes

- PostgreSQL: drop `entities_state_idx`; create `(tenant_id, model_name, model_version, state) WHERE NOT deleted` `CONCURRENTLY` in its own migration file. `idx_ev_transaction` and other indexes are unchanged.
- SQLite: add the same state index on `entities`. SQLite has no expression index on `meta` to drop.
- #749 may later reorder these with every other index.

### 5.6 Reading the document once per row

Requirement (G5): in a statement that needs the document, each row's document is read and decoded at most once, however many leaves, sort keys, group keys and aggregates reference it.

- **PostgreSQL.** Each `doc->…` reference to a compressed or out-of-line document decompresses it again. The builder first proves a mechanism on the perf harness, then applies it to every statement in §4's list. Candidate (not yet measured): project the document once from a subquery that PostgreSQL does not flatten, in a form that forces decompression there (e.g. `doc || '{}'::jsonb`), and let every outer reference use that value. The measurement must show page counts per row independent of the number of references. If no mechanism achieves this, the builder stops and reports to Paul before going further; the rest of the change does not depend on it.
- **SQLite.** The builder measures whether repeated `json_extract(data, …)` on one row re-reads overflow pages. If it does, the same pattern applies; if SQLite already caches the column value, nothing changes and the measurement is recorded in the PR.
- The point-in-time base on SQLite projects `json(ev.data)` as text and references it again outside; that becomes a single read of the BLOB.

### 5.7 Migrations

**PostgreSQL 000019 (conversion, one transaction):**
1. Add the new columns to `entities` and `entity_versions` (nullable first).
2. Fill them from `doc->'_meta'`: `state`, `transition`, `change_type`, `change_user`, `change_user_kind`, `change_executor_id`, `change_executor_kind`; `entities.transaction_id`. A missing key becomes `''`. On `entity_versions`, `change_type` is `'DELETED'` where `_meta.deleted` is true.
3. Set `doc = NULL` on deleted versions; set `doc = doc - '_meta'` everywhere else.
4. Set `NOT NULL`, defaults and the `entities` `CHECK`. A row that violates the check fails the migration.
5. Drop `entities_state_idx`.

**PostgreSQL 000020:** `CREATE INDEX CONCURRENTLY` for the state index, alone in its file.

**SQLite 000015 (one `BEGIN; … COMMIT;`):** drop the two `*_readable` views; add the columns; fill them from `json_extract(json(meta), '$.…')` (tombstone versions: kind and executor from the BLOB, `change_type` is already a column; `created_at` on versions from the BLOB's `creation_date`); drop `meta` from both tables; recreate the views without `meta`; add the state index.

Both get `.down.sql` files that restore the previous layout (metadata back into the document / BLOB), following the existing pattern.

Migration numbers are as of this branch; if #749's branch lands first, renumber.

## 6. Cross-repo

- **cyoda-go-spi** (PR into `main`, cyoda-go pseudo-pins `main`; no tag mid-milestone):
  - `Entity/DataFieldNamedMetaRoundTrips`: an entity with data `{"_meta":{"state":"x","k":1},"a":1}` saves and reads back unchanged through `Get`, `GetAsAt`, `GetPage`, search and `GetVersionByTransaction`; its `Meta` is the store's, not the payload's.
  - `GetAsAt/AfterDelete`: an as-at read at an instant after a delete returns `ErrNotFound`, on both the non-transactional and the transactional delete path.
- **cyoda-go-cassandra:** file an issue: the lifecycle indexer takes the prior state from the user's data (`ExtractMetaState`), so normal data gives an empty prior state, and a user field `_meta.state` drives the index. It should use the stored state. When it is fixed, the `_meta` plant in `spitest/entity.go:805-835` is removed. The new SPI cases surface on its next dependency update.
- **Cloud:** no contract change. `docs/cloud-parity/path-grammar.md:91-93` already states the intended contract ("A model that declares a field named `_meta` reads that field, never the engine's block"); this change makes PostgreSQL meet it. No parity doc.

## 7. Tests

No endpoint, status code or error code changes, so there is no error table. Coverage matrix:

| Scenario | Unit (plugin) | spitest (all backends) | Parity (HTTP, all backends) | internal/e2e (PG) |
|---|---|---|---|---|
| Data with top-level `_meta` round-trips (get, list, PIT get, history by tx) | codec tests replaced | `DataFieldNamedMetaRoundTrips` | new scenario | — |
| Model declaring `_meta`: data condition on `$._meta.state` incl. `IS_NULL`/`NOT_NULL`, search and grouped stats | planner SQL tests | — | new scenario; `SearchMetaBlockNotMatchableAsDataPath` doc updated | — |
| As-at read after a delete is not-found | — | `GetAsAt/AfterDelete` (RED on SQLite) | existing `PITDeletedSinceInstant` | — |
| Metadata search/sort/group unchanged | planner SQL tests updated | existing cases | existing `Search*Meta*`, `GroupedStats_*` | — |
| Metadata-only statements read no document | plan/SQL tests (PG `EXPLAIN`, SQLite `EXPLAIN QUERY PLAN` where applicable) | — | — | — |
| Document read once per row | SQL-shape test per statement builder | — | — | — |
| Migration converts existing rows | PG: seed at 18 → migrate → read back (pattern `migration_backfill_test.go`); SQLite: seed at 14 → migrate (pattern `migration_000013_internal_test.go`) | — | — | — |
| Single write per PG save | reviewed, not unit-tested (no test hooks in production code) | — | — | — |

gRPC: not covered separately. The change is below both entry points; the behaviour is a storage property tested once at the store (`spitest`) and once end to end (parity).

Tests that write raw `_meta` documents or the `meta` BLOB are rewritten to the column layout (list in the research notes: PostgreSQL `ceilings_e2e_test.go`, `entity_store_nontx_atomic_test.go`, `entity_versions_fk_test.go`, `searcher_test.go`, `entity_store_cas_atomic_test.go`, `entity_store_save_delete_lock_order_test.go`, `entity_doc_columns_test.go`, `grouped_stats_test.go`, `cyoda_try_float8_test.go`, `query_planner_test.go`; SQLite `meta_integrity_internal_test.go`, `attribution_internal_test.go`, `deleted_buffered_tombstone_internal_test.go`, `query_planner_test.go`; `internal/e2e/storage_ceilings_e2e_test.go:839,855`, `internal/e2e/scheduled_run_endings_test.go:373`). Tests whose only purpose was the BLOB/`_meta` codec are deleted with the codec.

**Performance evidence:** before/after on the perf harness (branch `perf/harness`, applied locally, not committed here) for count and statistics by state, point-in-time reads, field search and grouped statistics, on the agreed profile. Numbers go in the PR body.

## 8. Documentation

- `cmd/cyoda/help/content/crud.md:557, 563-564` (deletion-marker filter, `entities_state_idx` expression, index advice).
- `cmd/cyoda/help/content/search.md:111` (review; the sentence becomes literally true on every backend).
- `docs/plugins/POSTGRES.md:354-431, 485, 640-668` (schema, `_meta.transaction_id`, migration list; also remove the claim of GIN indexes that do not exist, `:355`).
- `docs/plugins/SQLITE.md` (schema and migration list).
- `docs/cloud-parity/entity-patch.md:57`, `docs/PROCESSOR_EXECUTION_MODES.md:428-429` (`_meta.transaction_id` wording).
- Code comments naming `_meta` or the BLOB in both plugins.
- CHANGELOG `## [Unreleased]`: `### Fixed` — PostgreSQL keeps a top-level `_meta` data field; SQLite as-at read after a delete. `### Changed` — PostgreSQL migrations 000019/000020 and SQLite 000015 move entity metadata into columns and convert existing rows.

## 9. Left to the builder

- Exact SQL of each migration and statement, within §5.
- The name→column tables per plugin (after listing which meta names reach each plugin).
- The document-once mechanism, after measurement (§5.6).
- Order of commits, as long as each commit has its failing test first.
