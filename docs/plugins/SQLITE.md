# `sqlite` storage plugin

## Capabilities

Persistent, zero-ops single-node storage. Embedded in-process via a
pure-Go (WASM) SQLite driver — no CGO, clean cross-compilation,
future [sqlite-vec](https://github.com/asg017/sqlite-vec) support. The
ideal backend for desktop binary users, edge deployments, and
containerised single-node production.

Search predicate pushdown to SQL, for `EQUALS`, the ordering operators,
`BETWEEN`, `BETWEEN_INCLUSIVE`, `CONTAINS`, `STARTS_WITH`, `ENDS_WITH`,
`IS_NULL` and `NOT_NULL`. On text, booleans, metadata and dates and times in
entity data SQL answers the condition alone; a date or time compares by its
date key (`cyoda_date_key`), the instant to the nanosecond. On numbers SQL
selects a slightly wider range, and the filter kernel re-checks those rows in
Go. The kernel also re-checks the rows of a text operand under any operator
but `EQUALS` on a field that also declares a date or time type: SQL compares
the stored text, which also selects the stored dates, and the kernel drops
them. Every other operator, a `NOT`, a `[*]` path and a UUID comparison on a
data field are left to the kernel.

## Concurrency model

Application-layer Snapshot Isolation with First-Committer-Wins
(SI+FCW). SQLite provides only database-level write locking (zero
write concurrency); cyoda's SI+FCW layer gives entity-level conflict
detection on top.

An exclusive `flock` on the database file is acquired at startup and
held for the process lifetime. A second cyoda process against the
same file fails fast with a clear error. The flock is required
because the SI+FCW state (committed-log, active-transaction set) is
per-process — two processes sharing a file would have independent
conflict-detection state and silently corrupt each other.

`flock` does not work on NFS, but SQLite itself is unreliable on NFS,
so the restriction is implicit in choosing SQLite at all.

Reads run on a second connection pool, separate from the writer. The
writer holds a single connection (SQLite is single-writer); the reader
pool defaults to `GOMAXPROCS` clamped to 4..8 and is tunable via
`CYODA_SQLITE_READER_POOL_SIZE` — see the operational notes below for
why a memory-constrained container should lower it. WAL
journal mode is what makes this safe — readers run concurrently with
each other and with the writer. Without the split, one long streaming
scan holding its cursor open would block every concurrent write and
every interactive read behind it. WAL is therefore a hard requirement,
not a tuning choice.

## Transaction manager

Application-layer SI+FCW `TransactionManager`; SQLite is the
durability layer, not the concurrency controller. Reference:
`plugins/sqlite/txmanager.go`.

## Data model and schema

Mirrors the PostgreSQL logical schema with SQLite optimisations:

- JSONB columns stored as `BLOB` with `jsonb()` / `json()` functions —
  2-5× faster `json_extract()` than TEXT JSON. Plugin asserts
  `sqlite_version() >= 3.45.0` at startup.
- `STRICT` tables. A table with a large BLOB column is a rowid table with
  the BLOB column last, so a read that needs only the other columns never
  reads the BLOB's overflow pages, and a read of the BLOB reads it once per
  row. `entities`, `entity_versions`, `models`, `kv_store`, `messages`,
  `sm_audit_events` and `search_jobs` are such tables. Tables without a large
  BLOB (for example `search_job_results`) stay `WITHOUT ROWID`.
- INTEGER timestamps (Unix microseconds) — 15-25% smaller, 15-30% faster
  point lookups than TEXT timestamps.

**Entity metadata is columns.** `entities` and `entity_versions` hold each
metadata field in a column of its own (state, transition, change type, change
user and executor, transaction id, creation and submit times). `data` holds the
entity's domain data only and is the last column. A deleted version is
`change_type = 'DELETED'` with a `NULL` `data`; `entities.deleted` marks a
deleted entity. The state index is `idx_entities_state` on `entities (tenant_id,
model_name, model_version, state, 0 + updated_at) WHERE deleted = 0`. `entities_readable` and
`entity_versions_readable` expose the columns and the decoded `data`.
`entity_versions` is a rowid table whose primary key
`(tenant_id, entity_id, version)` is a unique index. A statement that evaluates
`data` evaluates it once per row; a row it also returns, in an order no index
serves, has its `data` read once more for the output. An `ORDER BY entity_id`
over current state is served by `idx_entities_model_id` and reads each
document once.

**Reads at an instant.** A read at an instant T, and a read inside a
transaction, whose T is the transaction's snapshot, selects each entity's
latest version at or before T. For one entity,
`idx_entity_versions_submit_time` finds it. A read of a model joins two parts
in one statement:

- The entities unchanged since T (last change at or before T), from `entities`, live
  rows only.
- The entities changed since T that existed at T, through
  `idx_entities_model_changed`, with one lookup in
  `idx_entity_versions_submit_time` for the version of each. A deleted
  version is dropped.

`GetPage` walks `idx_entities_model_id` in entity-id order instead, with the
same lookup, and stops at the page's end. No read visits a version replaced
before T or the row of an entity deleted before T. A count, or a count by
state, reads the unchanged part from `idx_entities_state` alone.

`idx_entities_model_changed` and `idx_entities_model_id` hold deleted entities
too, and hold the dates (and the latter the deleted flag) as expressions, for
example `updated_at + 0`. Only these statements spell them so, which keeps
SQLite from choosing the two indexes for a condition or sort on the last
update or creation time. `idx_entities_state` holds its date as `0 + updated_at`,
so that none of these indexes serves the others' statements.

The statements name the indexes they depend on (`INDEXED BY`) and fix the join
order (`CROSS JOIN`), so the plans hold without planner statistics, which the
plugin does not gather (no `ANALYZE`, no `PRAGMA optimize`), and with those an
operator's `ANALYZE` leaves, also for a tenant that has grown since.
`TestPlans_FollowTheRowsNotTheTenantsHistory` pins these plans and that of the
commit's audit stamp in all three cases, and
`TestSnapshotReads_CostFollowsTheLiveEntities` the work the reads do. The
design is in [ADR 0007](../adr/0007-sqlite-point-in-time-reads.md).

**Operator indexes.** The plugin creates no index on entity data; `cyoda help
crud` (Index guidance — sqlite) lists the expressions an operator indexes per
field type. Each documented index has the prefix `(tenant_id, model_name,
model_version)` and the predicate `WHERE deleted = 0`, the live-row term of
every statement over live entities (Search, Iterate, grouped statistics). The
predicate lets the planner match the index to that term on an analysed file.
Without it, on a file where one model holds every row, `ANALYZE` has run and
the documented indexes exist, SQLite reads the whole table and sorts it for a
numeric sort in either direction rather than read the index on
`cyoda_number_order`; on that file the date sorts and the conditions are
served without it. SQLite matches a partial index to each term of an OR by
that term alone, so a condition repeats
`deleted = 0` in every OR term: the two terms of a numeric condition, each
served by one of its two indexes, and the terms of an OR of conditions or of a
field's declared types. A read at an instant or inside a transaction renders
the same condition in both its parts, and these indexes serve it in the part
of the unchanged entities; they serve no sort of such a read. SQL gets a
condition of at most 800 entries, with at most 100 members of ANDs on a path to
an entry. Of a larger outer AND it gets the members that fit, and of a larger
outer OR nothing: SQLite refuses an expression more than 1,000 operators deep,
and its planning time grows with the square of the entries, most with those of
an AND. The rest is tested in Go. An OR of two terms is rendered with a third that
matches no row (`state = NULL`): SQLite's work to plan nested ORs of exactly two
terms doubles with each, until it runs out of memory. A data sort renders the
class's key, then one `cyoda_sort_tail` term (the kind of a value of another
kind, the value, and the entity id), so that SQLite reads the order from the
key's index and sorts only within equal keys. A Boolean `EQUALS` renders
`json_extract(data, '$.p') = 1` (`= 0` for false) beside a `json_type` test
that keeps numbers out, which an index on `json_extract(data, '$.p')` serves.

The key functions (`cyoda_date_key`, `cyoda_number_order`,
`cyoda_string_key`, `cyoda_bool_key`) and `cyoda_sort_tail` are Go functions
registered `DETERMINISTIC` and `INNOCUOUS` on every connection the plugin
opens. SQLite holds no copy of them, so a connection without them cannot
create an index over one, and once such an index exists it cannot write
`entities`, `REINDEX` the index, or `ANALYZE`, `VACUUM` or run `PRAGMA
integrity_check` on the file (`unknown function`); it can still read the
table. A database file with such an index is written only through cyoda-go.
An index holds the functions' results, so a change to what one returns is a
change to stored data; `TestFunctions_Golden` pins them.

**`cyoda index`.** An operator creates the documented indexes, and runs those
maintenance statements on a file with one, through `cyoda index <statement>`
(`RunIndexStatement`): one `CREATE [UNIQUE] INDEX`, `DROP INDEX`, `REINDEX`,
`ANALYZE`, `VACUUM [schema-name]` (not `VACUUM INTO`) or `PRAGMA
[schema-name.]integrity_check` statement, classified by its leading keywords
(any letter case, comments skipped; a schema name bare or quoted as SQLite
quotes an identifier), run on one connection from `openDB` with the pragmas
the writer applies. Any other
statement is refused with `ErrStatementNotAccepted` before the file is opened;
a second statement in the text, which SQLite's prepare finds in the first
statement's tail, is refused before the first runs. It takes the file lock
(`<path>.lock`) the store takes, so it runs only while cyoda-go is stopped. It
opens the file `mode=rw`, so it never creates one, runs no migration, and
refuses a dirty migration state, a schema newer than the binary (as the store
does) and one older (start cyoda-go once with `CYODA_SQLITE_AUTO_MIGRATE=true`,
the default, to migrate it). A `PRAGMA integrity_check` whose report is not
`ok` fails with the report.

**Models.** `models` holds each model's state, change level and base
schema; `model_schema_extensions` is the append-only log of its schema
deltas and savepoints, numbered per model. `Get` reads the doc and folds
the log in one deferred read transaction on the reader pool, so a read
racing `Unlock` sees it whole or not at all, and it ignores the caller's
transaction. `ExtendSchema` runs in a write transaction of its own, never
the caller's: it writes nothing for a delta the schema already holds,
appends the delta, and appends a savepoint once
`CYODA_SCHEMA_SAVEPOINT_INTERVAL` of the model's deltas follow its latest
savepoint. A `SQLITE_BUSY` the busy timeout did not absorb is retried after a
short pause until the caller's context ends; there is no retry budget, and
contention is never reported as a conflict. `Lock` changes the state only
and writes no savepoint; `Unlock` folds the log into the doc and clears it
in one transaction. `Save` and `Delete` each clear the model's log in the
same transaction, so a saved model's schema is the saved one alone and a
deleted model leaves no log behind. `SetChangeLevel` is one in-place update
of the change level. The store checks no model state and
counts no entities: the API keeps the model rules (`cyoda help models`,
LIFECYCLE).

**Commit-time model check.** Before anything else, the commit flush reads the
stored row of every entity the transaction saved, also of one it deleted again.
A row of another model refuses the commit (`spi.ErrEntityModelMismatch`): a
write outside a transaction created it after the save, and an entity's model
never changes.

**Commit-time key check.** A save inside a transaction does no unique-key
work. In the commit flush, `commitClaims` reads the unique-key definitions of
the stored model of every entity whose final write is a save with the flush's own SQL
transaction (never through the model store, whose single writer connection
the flush already holds; no state check), releases the claims of every
written or deleted entity, then inserts the final entities' claims computed from their buffered
bytes (`spi.ErrPartialUniqueKey`, `spi.ErrUniqueViolation` on the unique
index). A save outside a transaction runs the same function in its own write
transaction.

Migrations via `golang-migrate` with embedded SQL files — same pattern
as the postgres plugin. Runs automatically on startup when
`CYODA_SQLITE_AUTO_MIGRATE=true` (the default).

- `000015` moves entity metadata from the `meta` BLOB into columns and
  rebuilds `entities` and `entity_versions` with `data` last;
  `entity_versions` becomes a rowid table. It converts
  existing rows in place in one write transaction, and recreates the
  indexes and the two `*_readable` views. A corrupt row makes it fail: a
  `meta` that is `NULL` or not valid JSON, a live version whose `meta` has
  no integer creation date, a deleted version whose entity has neither an
  `entities` row nor an earlier live version, or a deleted entity with no
  deleted version. The data and schema are then unchanged, but the migration
  version is left marked dirty at 15, and the next start refuses with
  `database migration state is dirty at version 15`. The operator repairs
  the row, sets the recorded version back to 14 with the dirty flag cleared,
  and starts the node again (`cyoda help cli migrate`).
- `000016` converts `models`, `kv_store`, `messages`, `sm_audit_events` and
  `search_jobs` from `WITHOUT ROWID` to rowid tables, with their BLOB columns
  last.
- `000017` rebuilds `idx_entity_versions_model` with `entity_id`,
  `submit_time` and `version` after the model columns.
- `000018` creates `idx_entities_model_changed`, adds columns to
  `idx_entities_state` and `idx_entities_model_id`, and drops
  `idx_entity_versions_model`. It first checks the stored history: every
  entity has versions 1 to its current one, each dated after the one before,
  and its row carries the dates of the first and the last. A database that
  breaks this, as one with entities written before v0.9.0 may, is refused with
  `entities hold history from before v0.9.0`. Its data and indexes are
  unchanged, the migration version is left marked dirty at 18, and the
  database must be created anew.

## Canonical entity-ID order

`GetPage` (paged entity listing), the entity-ID tie-break under a
user-field `OrderBy`, and an explicit entity-ID `OrderBy` all order by the
sqlite plugin's canonical entity-ID order: **byte-wise ascending** — SQLite's
default `BINARY` collation, which agrees with Go's native `<` string
comparison. This order is stable and deterministic but is **not**
guaranteed identical to another storage engine's canonical order — each
in-house backend documents byte-wise ascending as its native behaviour, but
a client that depends on cross-backend identical list order is relying on
an accident, not a contract. See `docs/cloud-parity/` for the
public-API-facing statement of this rule.

## Configuration (env vars)

| Var | Default | Purpose |
|---|---|---|
| `CYODA_SQLITE_PATH` | `$XDG_DATA_HOME/cyoda/cyoda.db` on Linux/macOS (fallback `~/.local/share/cyoda/cyoda.db`); `%LocalAppData%\cyoda\cyoda.db` on Windows | Database file path |
| `CYODA_SQLITE_AUTO_MIGRATE` | `true` | Run embedded SQL migrations on startup |
| `CYODA_SQLITE_BUSY_TIMEOUT` | `5s` | Wait time for write lock before returning `SQLITE_BUSY` |
| `CYODA_SQLITE_CACHE_SIZE` | `64000` (KiB) | Page cache size in KiB, **per connection** (one writer plus the reader pool) |
| `CYODA_SQLITE_READER_POOL_SIZE` | `GOMAXPROCS` clamped to `4`..`8` | Max concurrent reader connections. Minimum 1; a value below it falls back to the default |
| `CYODA_SCHEMA_SAVEPOINT_INTERVAL` | `64` | A model's deltas per savepoint (counted since its latest savepoint); bounds how many deltas a read folds. Minimum 1; a value below it falls back to the default. Shared with the postgres plugin — not plugin-namespaced |

## Operational notes and limits

- **No CGO.** Uses [`ncruces/go-sqlite3`](https://github.com/ncruces/go-sqlite3)
  (WASM-based); ~2-3× slower on micro-benchmarks than native C SQLite.
  Accepted for clean cross-compile and the sqlite-vec roadmap.
- **Tenant isolation is application-layer only.** No RLS (SQLite has no
  native row-level security). Same trust model as the memory plugin.
- **Single-process, single-node.** See concurrency model for the flock
  requirement.
- **NFS unsupported.**
- **Reader connections cost memory and file handles.** `CYODA_SQLITE_CACHE_SIZE`
  is a *per-connection* page cache, so peak page-cache use is
  `(CYODA_SQLITE_READER_POOL_SIZE + 1) × CYODA_SQLITE_CACHE_SIZE` — the writer
  holds one too. With the defaults on an 8-CPU host that is ≈ 562 MiB. The pool
  size derives from `GOMAXPROCS`, which follows the CPU quota and is blind to the
  memory limit, so a container generous on cores and tight on memory should lower
  `CYODA_SQLITE_READER_POOL_SIZE` — not `CYODA_SQLITE_CACHE_SIZE`, which shrinks
  the writer's cache along with the readers'. Idle reader connections are closed
  after 5 minutes of inactivity, and the pool is read-only (`PRAGMA query_only`).

## When to use / when not to use

**Use:** desktop binary users, containerised single-node production,
embedded deployments, edge devices, any scenario where "memory plugin
but must survive restart" is the requirement.

**Don't use:** multi-node deployments, multi-process deployments,
NFS-mounted storage, workloads that need horizontal write scale (go to
postgres or the commercial cassandra plugin).
