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
- G5. A statement that evaluates the document decompresses it once per row, however many expressions reference it, and returns the stored column; a statement that needs the document only for output reads it once. On SQLite an index-served order reads each document once in all cases (§5.6).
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
- PostgreSQL index rule: `plugins/postgres/migration_index_guard_test.go` asks for `CREATE INDEX CONCURRENTLY` on an existing table, but `CONCURRENTLY` deadlocks this project's concurrent multi-node boot (golang-migrate holds one advisory lock for the whole run; reproduced by `TestRunMigrateWithDSN_ConcurrentWithNodeBoot`, recorded at `migration_index_guard_test.go:37-60` and `000013_sm_audit_tx_index.up.sql:23-32`). Every index migration since 000008 uses a plain `CREATE INDEX` with a grandfather entry; this one does the same.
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

**Empty values.** An empty state, transition or transaction id is stored as `''`. For each of these fields the builder first establishes whether the API can produce an empty value (a workflow always assigns a state; transition and transaction id need checking). For a field the API cannot leave empty, nothing more is written: no special SQL, no test (API guarantees, not storage guards). For a field it can, what each surface reports follows the shared kernel and memory, which today the SQL backends do not all match:
- Filter (`IS_NULL`, `NOT_NULL`, comparisons): as `extractFilterMetaValue` / `metaGjsonResult` (`cyoda-go-spi filter_match.go`) decide for the field. The builder reads the kernel per field and writes the SQL to match.
- Group by state: `''` is the null bucket (`plugins/memory/grouped_stats.go:628-632`); SQL uses `NULLIF(state, '')`. PostgreSQL today produces a `''` bucket; that divergence is fixed here.
- Sort: empty sorts as today's PostgreSQL `NULLIF(..., '')` rule (`plugins/postgres/searcher.go:417-431`).
- `CountByState`: only relevant if an empty state is reachable; Cassandra never indexes an empty state (`cyoda-go-cassandra internal/store/index_engine.go:179`), so a reachable empty state would also need an SPI rule and a Cassandra fix.
A conformance case with an entity whose reachable-empty fields are empty pins filter, grouping and sort on every backend (§7).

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

**Deletion on `entity_versions` is `change_type = 'DELETED'`**, not a separate boolean. The SPI defines deletion that way (`EntityVersionMeta.Deleted` "is canonical: derived from ChangeType == "DELETED"", `cyoda-go-spi types.go`), SQLite already uses it, and a second column would be a second source of truth. On `entities`, `deleted` stays (partial indexes use `WHERE NOT deleted`); the store's write statements set `deleted` and `change_type` together. There is no database `CHECK` between them: it would guard only against this plugin's own write statements, which the conformance cases cover, and on SQLite (`STRICT` tables) it would force a full table rebuild.

**Document column:** PostgreSQL `entity_versions.doc` and SQLite `entity_versions.data` are `NULL` for a deleted version: a deletion has no data, and no reader returns it (§4). PostgreSQL drops `NOT NULL` on `entity_versions.doc`. `entities.doc` / `entities.data` stay `NOT NULL`; a delete leaves them unchanged.

### 5.2 Write path

- **PostgreSQL save** writes the `entities` row once. The upsert sets the document and every metadata column in the same statement; `change_type` is `'CREATED'` on insert and `'UPDATED'` in the `DO UPDATE` arm, and `version` is `1` / `entities.version + 1` as today. The second `UPDATE entities SET doc` is deleted: it existed only because the document embedded the version and change type.
- **PostgreSQL delete** no longer reads or rewrites the document. It updates the `entities` metadata columns and inserts a tombstone version with `doc = NULL`.
- **PostgreSQL in-place replacement of a pending version** (`replacePendingVersionRow`, `replacePendingSave`, `entity_store.go:482-555`): when a transaction deletes an entity it already saved, the version row gets `doc = NULL` and the tombstone's columns; when it saves an entity it already deleted, the row gets the document and the save's columns back. Every column is written on every replacement.
- **Tombstone columns** on every SQL backend: `change_type = 'DELETED'`, `transition = ''`, transaction id and attribution of the deleter, `state` = the entity's state when it was deleted (as PostgreSQL stores today; no reader reports it).
- **SQLite save, delete, commit flush and same-transaction create-then-delete** (`entity_store.go:421-532, 856-874`; `txmanager.go:486-522, 964-1087`) write columns instead of the `meta` BLOB. A delete now also sets `change_type = 'DELETED'`, `transition = ''`, `transaction_id` and the attribution columns on the `entities` row, as PostgreSQL does.
- `entity_doc.go` (`entityMeta`, the merge and strip) and SQLite's `entityMetaDB`, `marshalEntityMeta`, `marshalTombstoneMeta`, `unmarshalEntityMeta`, `parseStoredMeta` are deleted. The stored document is the domain data. The existing rules stay: data must be a JSON object (JSON `null` is refused, `entity_doc.go:89-91`); empty data is stored and read back as `{}`. The bytes PostgreSQL returns for `Data` stay as they are today (today they pass through `encoding/json` over `map[string]json.RawMessage`: top-level keys in Go's sorted order, nested values compacted in jsonb's own key order, HTML-escaped — `entity_doc.go:128-135`); the builder may produce them more cheaply but not differently. A test pins one document with nested objects, mixed key lengths and `<>&`, with expected bytes captured from today's output.
- Commit stamping (`stampOwnCommitInstant`, `stampCommitInstant`, `cyoda_stamp`) is unchanged: it already writes columns only.

### 5.3 Read path

- Every reader builds `spi.EntityMeta` from columns, including ID, tenant, model and version. `Data` is the document for a live version, `nil` for a deleted version.
- **Metadata-only statements read no document:** `Count`, `CountByState` (no `COALESCE`, uses the state index; the point-in-time variants use a point-in-time base that projects no document), grouped statistics grouped only by state, the point-in-time liveness filter (`change_type <> 'DELETED'` replaces `(doc->'_meta'->>'deleted')::boolean`), `compareTxID` / `committedTxID`, `GetVersionMetadata`, and the existence checks SQLite runs through `getSnapshot` (tx `Delete`, tx `Exists`).
- **SQLite `GetAsAt`** reads `change_type` from the column and returns not-found for a deleted version (fixes the defect in §4).
- SQLite reports `''` for an empty `state`, `transition` or transaction id, as memory and PostgreSQL do (today it can report NULL-derived empties from an omitted BLOB key; the observable value is the same empty string).

### 5.4 Search, sort and grouping on metadata

- `fieldExpr`, `orderByFieldExpr` and grouped statistics map every meta name the engine accepts to its column. The accepted names are the SPI's (`cyoda-go-spi order_class.go:101-108`, `filter_match.go:88-133`): `id`, `state`, `creationDate`, `lastUpdateTime`, `transitionForLatestSave`, `transactionId`, and the storage aliases each plugin already accepts (`directMetaColumns`, `metaBlobKey`). The builder lists which names actually reach each plugin and maps each one.
- The fallback arm that reads an unknown meta path from the document or BLOB is removed. A meta path with no column is an error from the planner (it is unreachable after engine validation; the error is the fail-closed answer, not a fallback).
- `metaJSONKey` / `metaBlobKey` are replaced by a name→column table per plugin. On PostgreSQL one table serves both bases: the point-in-time base already projects version columns under the `entities` names (`ev.transaction_time AS last_modified`, `search_base.go:61`), and it projects the new columns the same way. On SQLite the version base (`entity_versions`, used by point-in-time and in-transaction reads) names some fields differently (`submit_time` for `updated_at`, `user_id` for `change_user`, no `created_at` today); the version base projects them under the `entities` names, or the planner resolves per base — the builder picks one. The tables serve `validateOrderSpecs` as the allow-list. A planner test covers every name on every base.
- A **data** path `_meta.x` compiles to `doc->'_meta'->>'x'` (PostgreSQL) / `json_extract(data, '$._meta.x')` (SQLite) exactly as before. With the metadata gone from the document, that now reads the user's own field, which is G3. No special case is written for it.

### 5.5 Indexes

- PostgreSQL: drop `entities_state_idx`; create `(tenant_id, model_name, model_version, state) WHERE NOT deleted` with a plain `CREATE INDEX` in the conversion migration (§3), plus a grandfather entry in `migration_index_guard_test.go` with its reason. The conversion already rewrites every row of the table, so the index build adds no new lock period. `idx_ev_transaction` and other indexes are unchanged.
- SQLite: add the same state index on `entities` as `idx_entities_state … WHERE deleted = 0`, the spelling the count statements use, so SQLite answers a count by state from the index alone (`USING COVERING INDEX`). SQLite has no expression index on `meta` to drop.
- #749 may later reorder these with every other index.

### 5.6 Reading the document once per row

Requirement (G5): a statement that evaluates the document (a data condition, sort key, group key or aggregate) decompresses and decodes each row's document at most once, however many expressions reference it.

- **PostgreSQL.** Each expression that names a compressed or out-of-line `doc` decompresses it again. A statement that evaluates the document therefore evaluates one decompressed copy per row, and every data expression reads that copy:
  - The copy is `jsonb_concat(doc, '{}'::jsonb)`. It detoasts its argument and returns it unchanged, because an entity document is always an object.
  - Current state: a function lateral `CROSS JOIN LATERAL jsonb_concat(e.stored_doc, '{}'::jsonb) AS d(doc)` over the entities scan. It is parallel-safe.
  - At an instant: the copy is made inside the version lateral, after the liveness filter and the metadata conjuncts, behind `OFFSET 0`. The planner therefore neither pulls it up nor memoizes the lateral on the stored document. The data conjuncts apply above it. To place them, the statement builder splits the pushed filter at its top-level AND into metadata conjuncts and data conjuncts.
  - Grouped statistics compute the group keys and aggregate arguments from the copy in an inner query, and group that query's scalar columns.
  - The statement returns the stored column, not the copy, so a sort carries the stored value (a pointer for an out-of-line document) and the computed keys, never a decompressed document. A row that is both evaluated and returned has its document read once more at output.
  - A statement that needs the document only for output names the stored column once and reads it once.
- Metadata predicates, the tenant/model predicates, the index-ordered `ORDER BY entity_id` and `LIMIT` stay where they can still reject rows and stop the scan before any document is read. Only rows that reach a data predicate, a data sort key or the output have their document read.
- `document_once_sql_test.go` pins the statement shapes and plans. `pit_plan_test.go` pins one version probe per entity on `idx_ev_bitemporal` for the point-in-time forms. `entity_page_plan_test.go` pins the paging plans. The perf harness covers a selective metadata filter with `LIMIT`, default-ordered paging, field searches with two to four leaves and a data sort key, grouped statistics with data group keys and aggregates, and the point-in-time base.
- **SQLite.** On a rowid table, SQLite keeps a large column value it has read from overflow pages for the rest of the row, so further `json_extract(data, …)` references to the same row read no more pages. Both entity tables are rowid tables:
  - `entity_versions` is not `WITHOUT ROWID`. In a `WITHOUT ROWID` table the whole record is the b-tree key, so a record larger than the cell limit reloads its overflow chain on every key comparison of every seek, and the column cache does not apply.
  - `data` is the last column of both tables, so a metadata column is read without walking the overflow chain of the document before it.
  - A statement whose order an index serves (`ORDER BY entity_id` on current state, in either direction) is one statement that reads each document once.
  - Any other ordered full-row read orders and pages over keys in an inner query and reads `data` only for the chosen rows, so the sort carries keys, never documents. A row that is both evaluated and returned has its document read once more at output.
  - Point-in-time and in-transaction statements evaluate the stored BLOB directly and call `json()` once, for output.
  - `document_once_sql_test.go`, `current_rows_test.go` and `pit_rows_test.go` pin the statement shapes, the plans and the order, paging and filter semantics.

### 5.7 Migrations

**PostgreSQL 000019 (conversion, one transaction):**
1. Add the new columns to `entities` and `entity_versions` (nullable first).
2. Check first: a document with no `_meta` block is a corrupt row (today's reader refuses it, `entity_doc.go:107-110`); if any exists, raise an error and change nothing. Then fill from `doc->'_meta'`: `state`, `transition`, `change_type`, `change_user`, `change_user_kind`, `change_executor_id`, `change_executor_kind`; `entities.transaction_id`. A missing key inside the block becomes `''`. On `entity_versions`, `change_type` is `'DELETED'` where `_meta.deleted` is true.
3. Set `doc = NULL` on deleted versions; set `doc = doc - '_meta'` everywhere else.
4. Set `NOT NULL`, with **no defaults**: every writer names every column, and a write that leaves one out fails instead of storing `''` (this also makes a write from an older binary fail rather than store a deleted version that reads as live).
5. Drop `entities_state_idx`; create the state index (§5.5).

**SQLite 000015:** before its transaction, the file refuses a row with a NULL `meta` (a corrupt row, refused by today's reader); the refusal changes nothing. Then, in one `BEGIN; … COMMIT;`, it rebuilds `entities` and `entity_versions` by SQLite's table-rebuild procedure (create the new table, copy, drop the old one, rename, recreate every index), because `ADD COLUMN` can only append and `data` must be the last column (§5.6). The new tables keep `STRICT` and their primary keys; `entity_versions` is a rowid table (§5.6). The copy fills the columns from `json_extract(meta, '$.…')` by the rules below. The two `*_readable` views are recreated without `meta`, and the state index is added (§5.5).
- Tombstone versions: kind and executor from the tombstone BLOB; `change_type` and `user_id` are already columns; `state` and `created_at` from the version before it, or from the `entities` row for a version-1 tombstone (a same-transaction create-then-delete, `txmanager.go:486-522`); the tombstone BLOB has neither. Live versions take `created_at` from their BLOB's `creation_date`. The migration test seeds a version-1 tombstone.
- Deleted `entities` rows: today a SQLite delete never updates `entities.meta`, so their BLOB holds the last save's change type and transaction. They take `change_type = 'DELETED'` and the transaction id, user, kind and executor of their latest tombstone version; `transition` is `''` (as a PostgreSQL delete clears it); `state` comes from the BLOB (a delete keeps the state).
- A NULL `state`, `transition` or `transaction_id` (BLOB omitted the key) becomes `''`, which is what memory and PostgreSQL report.

Both get `.down.sql` files that restore the previous layout (metadata back into the document / BLOB), following the existing pattern. The PostgreSQL down migration first checks every `entities` and `entity_versions` document for a top-level `_meta` key and, if any has one, raises an error and changes nothing: merging the metadata back would destroy that user field. SQLite's down migration restores a separate BLOB and has no such hazard.

**Locking.** PostgreSQL 000019 rewrites every row of `entities` and `entity_versions` in one transaction under `ACCESS EXCLUSIVE`; SQLite 000015 holds the write lock for its whole transaction. Both tables are unavailable for the duration. This is acceptable: there are no production instances, and the conversion is a one-time step.

Migration numbers are as of this branch; if #749's branch lands first, renumber.

## 6. Cross-repo

- **cyoda-go-spi** (PR into `main`, cyoda-go pseudo-pins `main`; no tag mid-milestone):
  - `Entity/DataFieldNamedMetaRoundTrips`: an entity with data `{"_meta":{"state":"x","k":1},"a":1}` saves and reads back unchanged through `Get`, `GetAsAt`, `GetPage`, search and `GetVersionByTransaction`; its `Meta` is the store's, not the payload's.
  - `GetAsAt/AfterDelete`: an as-at read at an instant after a delete returns `ErrNotFound`, on both the non-transactional and the transactional delete path.
- **cyoda-go-cassandra:** file one issue with two defects that break G3 there:
  1. The lifecycle indexer takes the prior state from the user's data (`internal/tx/tx_coordinator.go:953-962`, `ExtractMetaState`), so normal data gives an empty prior state, and a user field `_meta.state` drives the index. It should use the stored state. When it is fixed, the `_meta` plants in `spitest/entity.go:805-835` and `:864-888` are removed.
  2. Lifecycle conditions on `creationDate` and `transitionForLatestSave` are planned against the data index paths `_meta.creationDate` / `_meta.transitionForLatestSave` (`search/planner.go:90-98`), so a model that declares those fields supplies candidates from user data and real matches are dropped.
  The new SPI and parity cases surface both on its next dependency update.
- **Cloud:** no contract change. `docs/cloud-parity/path-grammar.md:91-93` already states the intended contract ("A model that declares a field named `_meta` reads that field, never the engine's block"); this change makes PostgreSQL meet it. No parity doc.

## 7. Tests

No endpoint, status code or error code changes, so there is no error table. Coverage matrix:

| Scenario | Unit (plugin) | spitest (all backends) | Parity (HTTP, all backends) | internal/e2e (PG) |
|---|---|---|---|---|
| Data with top-level `_meta` round-trips (get, list, PIT get, history by tx) | codec tests replaced | `DataFieldNamedMetaRoundTrips` | new scenario | — |
| Model declaring `_meta`: data condition on `$._meta.state` incl. `IS_NULL`/`NOT_NULL`, sort by and group by a `$._meta.*` data path, search and grouped stats | planner SQL tests | — | new scenario; `SearchMetaBlockNotMatchableAsDataPath` doc updated | — |
| Model declaring `_meta.creationDate` and `_meta.transitionForLatestSave`: lifecycle conditions on those meta fields match the entity's metadata, not the data | — | — | new scenario (exercises Cassandra defect 2) | — |
| `Data` bytes unchanged in form (key order, compaction, `<>&`) | PG codec test | — | — | — |
| As-at read after a delete is not-found | — | `GetAsAt/AfterDelete` (RED on SQLite) | new scenario: `GET` one entity with `pointInTime` after its delete is not-found (RED on SQLite) | — |
| Reachable-empty metadata fields (§5.1): filter `IS_NULL`/`NOT_NULL`, grouping, sort | — | new case, all backends | — | — |
| Metadata search/sort/group unchanged | planner SQL tests updated | existing cases | existing `Search*Meta*`, `GroupedStats_*` | — |
| Metadata-only statements read no document | SQL-shape test: the statement does not reference `doc` / `data` (a plan cannot show decompression) | — | — | — |
| Document read once per row | SQL-shape test per statement builder; TOAST block counts on the perf harness | — | — | — |
| PG down migration refuses when a document has `_meta` | migration test | — | — | — |
| Migration converts existing rows (incl. SQLite deleted entities and version-1 tombstones) | PG: seed at 18 → migrate → read back (pattern `migration_backfill_test.go`); SQLite: seed at 14 → migrate (pattern `migration_000013_internal_test.go`) | — | — | — |
| Migration refuses a corrupt row (no `_meta` block / NULL `meta`) | migration test per backend | — | — | — |
| Single write per PG save | reviewed, not unit-tested (no test hooks in production code) | — | — | — |

gRPC waiver: not covered separately — the change is below both entry points, a storage property tested once at the store (`spitest`) and once end to end over HTTP (parity).

Cassandra runs the new parity and conformance cases on its next dependency update. A scenario that updates an entity whose data has `_meta.state` and then counts by state may fail there until its lifecycle-indexer defect is fixed (§6); the Cassandra issue says so.

Tests that write raw `_meta` documents or the `meta` BLOB are rewritten to the column layout (PostgreSQL `ceilings_e2e_test.go`, `entity_doc_test.go`, `entity_doc_empty_test.go`, `entity_doc_null_test.go`, `post_filter_meta_test.go`, `migration_backfill_test.go` (keeps seeding the version-11 layout; only its read-back changes), `entity_store_nontx_atomic_test.go`, `entity_versions_fk_test.go`, `searcher_test.go`, `entity_store_cas_atomic_test.go`, `entity_store_save_delete_lock_order_test.go`, `entity_doc_columns_test.go`, `grouped_stats_test.go`, `cyoda_try_float8_test.go`, `query_planner_test.go`; SQLite `meta_integrity_internal_test.go`, `attribution_internal_test.go`, `deleted_buffered_tombstone_internal_test.go`, `query_planner_test.go`; `internal/e2e/storage_ceilings_e2e_test.go:839,855`, `internal/e2e/scheduled_run_endings_test.go:373`, comment at `internal/e2e/entity_unstorable_test.go:118`). Tests whose only purpose was the BLOB/`_meta` codec are deleted with the codec.

**Performance evidence:** before/after on the perf harness (branch `perf/harness`, applied locally, not committed here) for count and statistics by state, point-in-time reads, field search and grouped statistics, on the agreed profile. Numbers go in the PR body.

## 8. Documentation

- `cmd/cyoda/help/content/crud.md:557, 563-564` (deletion-marker filter, `entities_state_idx` expression, index advice).
- `cmd/cyoda/help/content/search.md:111` (review; the sentence becomes literally true on every backend).
- `docs/plugins/POSTGRES.md:354-431, 485, 640-668` (schema, `_meta.transaction_id`, migration list; also remove the claim of GIN indexes that do not exist, `:355`).
- `docs/plugins/SQLITE.md` (schema and migration list).
- `docs/cloud-parity/entity-patch.md:57`, `docs/PROCESSOR_EXECUTION_MODES.md:428-429` (`_meta.transaction_id` wording).
- Code comments naming `_meta` or the BLOB in both plugins.
- `COMPATIBILITY.md` for the `cyoda-go-spi` pin bump (Gate 4).
- CHANGELOG `## [Unreleased]`: `### Fixed` — PostgreSQL keeps a top-level `_meta` data field; SQLite as-at read after a delete; any empty-value surface the builder fixes under §5.1 (e.g. PostgreSQL's `''` state bucket, SQLite `IS_NULL` on an empty field), if reachable. `### Changed` — PostgreSQL migration 000019 and SQLite 000015 move entity metadata into columns and convert existing rows.

## 9. Left to the builder

- Exact SQL of each migration and statement, within §5.
- The name→column tables per plugin (after listing which meta names reach each plugin).
- On SQLite, whether the document-once pattern applies, after measurement (§5.6).
- Order of commits, as long as each commit has its failing test first.
