# `postgres` storage plugin

## Capabilities

Durable multi-node storage backed by PostgreSQL. Each transaction
holds a `pgx.Tx` handle in one cyoda node's process memory — cyoda's
multi-node architecture pins each transaction to its owning node via
`txID → pgx.Tx` affinity, giving active-active HA without
distributed-transaction overhead.

**Works against any managed PostgreSQL platform (18 baseline, 17 minimum):**
AWS RDS, Google Cloud SQL, Azure Database for PostgreSQL, Supabase, Neon, Aiven,
Crunchy Bridge, Render, Fly.io Postgres, DigitalOcean Managed
Databases, and self-hosted.

## Concurrency model

The postgres plugin runs every transaction under PostgreSQL's
`REPEATABLE READ` isolation (snapshot isolation) and layers
**application-level, row-granular first-committer-wins** validation on
top at commit time. SERIALIZABLE is not used: the plugin's
`TransactionManager` calls `pool.BeginTx(ctx, pgx.TxOptions{IsoLevel:
pgx.RepeatableRead})` and relies on a per-transaction `readSet` /
`writeSet` to detect conflicts that snapshot isolation alone would
miss.

Before `pgxTx.Commit(ctx)`, the TM re-reads the current committed
versions of every entity the transaction read, compares them against
the snapshot captured at read time, and aborts with
`spi.ErrConflict` on any mismatch. Write-write conflicts are handled
by PostgreSQL's own tuple-level locks raised from
`INSERT`/`UPDATE`/`DELETE` statements — those surface as SQLSTATE
`40001` at DML time or commit time.

**Error-code handling (`classifyError`):** two PostgreSQL error
classes mean "the database rolled this transaction back cleanly, a
retry on a fresh snapshot is safe" — `40001`
(`serialization_failure`) and `40P01` (`deadlock_detected`). Both are
wrapped into `spi.ErrConflict` so callers can retry uniformly; the
original `*pgconn.PgError` stays in the error chain for observability.

A server that is down is wrapped as `spi.ErrStorageUnavailable`, a retryable
`503`: `57P03` (starting up, shutting down, in recovery), `53300` (no
connection slot left), a server the network cannot reach, and a session ended
by a shutdown (`57P01`, `57P02`). On a `COMMIT` a shutdown stays unmarked,
because the commit may have been applied. The exceptions are the commits that
apply nothing twice when repeated: a schema extension, a model unlock, a
scheduled task's bookkeeping and an async search's results. The rest of
class `53`, such as `53100` (disk full), stays unmarked too, and the log
names the cause.

A transaction that `Begin` opens, and the own transaction of an entity
write, a schema extension or a model unlock, sets `app.current_tenant` via
`SELECT set_config('app.current_tenant', $1, true)` immediately after
`BEGIN`. The tables' row-level security policies read it, but row-level
security is not supported and the policies take no effect (see
"Row-level security" below); tenant isolation is each statement's
`tenant_id` predicate.

## Transaction manager

Full transaction-lifecycle implementation
(`plugins/postgres/transaction_manager.go`, ~366 lines) covering:

- **Lifecycle:** `Begin` / `Commit` / `Rollback` / `Join` /
  `GetSubmitTime`. `Begin` allocates a time-ordered UUID, starts a
  `REPEATABLE READ` `pgx.Tx`, sets the RLS tenant, and registers the
  transaction in the in-process `txRegistry`.
- **Savepoints:** full `Savepoint` / `RollbackToSavepoint` /
  `ReleaseSavepoint` support, backed by PostgreSQL's native
  `SAVEPOINT` / `ROLLBACK TO` / `RELEASE SAVEPOINT` plus a per-txState
  savepoint stack that snapshots and restores the application
  readSet/writeSet in lockstep with the database.
- **Row-granular validation:** commit-time re-read of the readSet
  (`validateInChunks`) drives the first-committer-wins check.
- **Transaction registry:** the `txRegistry` is a mutex-guarded
  `txID → pgx.Tx` map — the single source of truth for active
  transactions on a node.
- **Commit-instant stamping:** immediately before `COMMIT` — after
  read-set validation — the TM takes one instant from `cyoda_stamp` (see
  "Consistency time and commit stamping") and applies it to every row the
  transaction wrote, by narrow-column
  `UPDATE`s over `entity_versions`, `entities` and the audit events
  labelled with the transaction. The provisional value each insert writes,
  `CURRENT_TIMESTAMP`, is fixed at transaction *start*; the commit-phase
  stamp is what dates a write.
  See "Bi-temporal versioning" below for which values move.
- **Period rows:** on a database installed with the period table, the commit
  phase inserts, after the stamp, one row into `entity_periods` for every
  version the commit replaces, unless that version is a deletion (see "Reads
  of a model at an instant" below). A write outside a transaction does the
  same in its own commit. When the insert fails, because the replaced version
  is missing or is not earlier than its successor, the commit fails and
  nothing is stored.
- **Submit-time bookkeeping:** the same instant is the transaction's
  submit time. It is recorded both in an in-process map (the fast path)
  and durably in the `submit_times` table, inside the committing
  transaction, so `GetSubmitTime` answers on any node and after a restart
  rather than only on the node that committed. Both copies carry a 1-hour
  TTL; the table's pruning runs after commit, on the pool, rate-limited —
  never inside the committing transaction, where an unscoped housekeeping
  `DELETE` could make two unrelated tenants' commits abort each other.

- **One version per entity per transaction:** an in-transaction `Save`,
  `CompareAndSave` or `Delete` writes to the database at once, on the
  transaction's connection. When the transaction already wrote the entity's
  current pending version (the `entity_versions` row at `entities.version`
  carrying this transaction's id), the write updates that row and the
  `entities` row in place instead of adding a version; the change type comes
  from whether a version before this transaction exists. A delete followed
  by a re-create in one transaction is one version, as on memory and sqlite
  (`docs/CONSISTENCY.md` §6). The transaction holds the entity's row lock
  from that write until it ends, or until a rollback to a savepoint undoes the
  write.
- **Commit-time key check:** a save inside a transaction does no
  unique-key work; the transaction records each entity it wrote with the
  bytes of its last write. At commit, after read-set validation and before
  the commit stamp, it first releases the claims of every entity it wrote.
  It then reads in one statement the unique-key definitions of the stored
  model of every entity whose final write is a save (no lock, no state
  check), in the transaction. The commit borrows no second connection. It
  then inserts the claims of its final entities, computed with those
  definitions, in a fixed order. A duplicate fails on `unique_claims_uq`
  (`spi.ErrUniqueViolation`). A write outside a transaction runs the same
  steps in its own statements.

The real serialization guarantee is the combination of PostgreSQL's
`REPEATABLE READ` snapshot + tuple locks + the TM's first-committer
validation — not `SERIALIZABLE` alone.

### `pgx.Tx` single-owner property

A `pgx.Tx` is held by exactly one goroutine on exactly one node.
There is no mechanism for two nodes to share a PostgreSQL transaction
handle: the handle is a pointer into a `pgxpool.Conn` that only exists
in the process that acquired it.

Consequences:

- No distributed locking is needed for transaction access.
- No fencing tokens are needed to prevent stale writes from a revoked
  owner — if the owning node dies, PostgreSQL rolls back the
  transaction on connection loss / idle timeout.
- cyoda's multi-node dispatch routes every subsequent operation on a
  `txID` back to the node that began it. The gossip-backed cluster
  registry advertises which node owns which transaction; any peer
  that receives a request for someone else's txID proxies the
  request rather than trying to rehydrate the handle locally.
- The `txRegistry` (`sync.RWMutex`-protected `map[string]pgx.Tx`) is
  the single source of truth for active transactions on a node.

### Consistency time and commit stamping

Migration `000016_consistency_time` adds a sequence, a tenant-key table and
two functions. The contract they implement is `docs/CONSISTENCY.md` §1a.

- `cyoda_stamp_floor` — a `bigint` sequence holding the highest stamp or
  consistency time issued, in microseconds since the epoch. The migration
  sets it to the highest stamp already stored in `entity_versions` and
  `submit_times`. `search_jobs.point_in_time` is not a source: it holds a
  caller-chosen instant, which must not move the floor.
- `consistency_tenant_keys` — one row per tenant: `tenant_id` and
  `tenant_key`, an `int4` drawn from `consistency_tenant_key_seq` (starts at
  1; a `CHECK` keeps it above 0). Keys are unique, so two tenants never share
  commit markers. Rows are never deleted. Each store factory, with its
  transaction manager, keeps one cache of tenant keys; it looks a tenant's key
  up the first time it needs it, in a short `READ COMMITTED` transaction of
  its own, before any commit phase (at
  `Begin`, before a non-transactional write opens its own transaction, and at
  the start of a consistency-time call); a commit's own transaction never
  reads the table. A failed lookup fails the operation. The table carries the
  same tenant row-level security policy as the other tenant-scoped tables.
- `cyoda_stamp(tenant_key, at_us)` — called once per commit, at the top level of the
  commit transaction, by `stampCommitInstant` and `stampOwnCommitInstant` in
  place of `clock_timestamp()`. It returns `max(clock, floor + 1)` and moves
  the floor there, so no two commits share a stamp and stamps never go back.
  It also takes a transaction-level advisory lock `(tenant_key, xact_key)` —
  the commit's in-flight marker — held until the transaction ends, after its
  rows are visible.
- `cyoda_consistency_time(tenant_key, wait_budget_ms, at_us)` — raises the floor to
  `C = max(clock, floor)` so every later stamp is above `C`, then takes and
  releases a shared lock on each of the tenant's in-flight markers, waiting
  for those commits to end. The call runs on its own pool connection in
  autocommit, never on a transaction's connection. The wait budget is 10 s,
  or `CYODA_POSTGRES_STATEMENT_TIMEOUT` when that is above 0 and lower; a
  budget that runs out (`55P03` or `57014`) is `ErrConsistencyTimeUnavailable`.

`clock` is `clock_timestamp()` when `at_us` is NULL, which is every call in
production. A test clock (migration `000017`) passes its own time in
microseconds as `at_us`; the floor, locks and timeouts are unchanged.

Advisory keys use the two-int form (`objsubid = 2`), which nothing else in the
plugin uses (the scheduler and the migrator use the one-bigint form):
`(0, 0)` is the floor mutex, held for microseconds; `(tenant_key, n)` with
`tenant_key` from `consistency_tenant_keys` (never 0) and `n` in `1..2^31-1`
is a commit marker.

**Load.** Each consistency-time computation reads `pg_locks`, a snapshot of
the instance-wide lock table. The engine bounds this to two concurrent calls
per tenant per node. Operators who expose the API to untrusted callers at a
high request rate should rate-limit at ingress.

**Commit-phase limits.** Inside `cyoda_stamp`, `lock_timeout` is 2 s, so a
commit that cannot get the floor mutex fails with `55P03`, rolls back, and is
a retryable `503 STORAGE_UNAVAILABLE`. The function also lowers
`idle_in_transaction_session_timeout` to at most 5 s for the rest of the
transaction: a pause of more than 5 s between the stamp and `COMMIT` aborts
the commit. After the stamp, the commit updates only rows it wrote itself and
inserts period rows only of entities whose row lock it holds, so it never
waits on another transaction's lock, and a fenced read made while the
caller holds a transaction cannot deadlock with the commits it waits for.

**Roles.** The plugin normally connects as the owner of these objects. A
non-owner role, which must have `BYPASSRLS` (see "Row-level security"), needs
`SELECT, UPDATE` on `cyoda_stamp_floor`, `SELECT, INSERT` on
`consistency_tenant_keys`, `USAGE` on `consistency_tenant_key_seq`, `USAGE` on
the schema, and `EXECUTE` on both functions (granted to `PUBLIC` by default).
On a database with the period table it also needs `SELECT, INSERT` on
`entity_periods` and `EXECUTE` on `cyoda_model_key` (likewise granted).
Follow standard PostgreSQL practice and give no untrusted role `CREATE` on the
schemas in cyoda's search path; PostgreSQL does this for the `public` schema by
default.

**Replicas.** With asynchronous replicas, a failover to a host whose clock is
behind can stamp below a consistency time already returned — the same
exposure as losing commits on an asynchronous failover. Each
`cyoda_consistency_time` call commits its floor update durably.

## Model store and the model pool

Models live in `models` (one row per model: state, change level, unique keys
and the base schema in `doc`) and `model_schema_extensions`, an append-only
log of schema deltas and savepoints per model. The model store never joins
the caller's transaction, and runs on a pool of its own, sized by
`CYODA_POSTGRES_MODEL_CONNS` (default `8`, floor `2`), so entity transactions
cannot starve model reads, extensions or model administration. The pool takes
the main pool's statement and idle-in-transaction ceilings and sets
`lock_timeout` to `0`. It reports through the `cyoda.storage.pool.connections`
gauge under `pool="model"`.

**Reads.** `Get` reads the doc, the latest savepoint and the deltas after it
in one statement, so one snapshot: a read racing `Unlock` sees it whole or
not at all. It returns the latest committed model whatever transaction the
caller holds. Inside a transaction its connection acquire is bounded by
`CYODA_POSTGRES_ACQUIRE_TIMEOUT`, as every second connection is.

**Extensions.** `ExtendSchema` takes an extension slot (at most half the
pool's connections, at least one; the wait lasts until the caller's context
ends), then a connection under the acquire timeout, and runs one short
`READ COMMITTED` transaction: set the tenant, `SELECT … FOR NO KEY UPDATE`
the model's `models` row, fold the log in a statement of its own, compare the delta's
result with the current schema byte for byte and write nothing when they are
equal, insert the delta, and insert a savepoint of the folded schema once
`CYODA_SCHEMA_SAVEPOINT_INTERVAL` of this model's deltas follow its latest
savepoint. The row lock writes no row version; it serialises the extenders of
one model and conflicts with the `UPDATE` of `Lock`, `Unlock`,
`SetChangeLevel` and `Save` and with `Delete`. It is held only for this
transaction, never for an entity transaction. Under it every statement sees
every earlier extension's commit, so `seq` order is commit order and a
savepoint holds every delta with a lower `seq`. The transaction takes one row
lock at `READ COMMITTED`, so it cannot fail with `40001` or `40P01`:
contention is a wait. A nil `ApplyFunc` is refused.

**Administration.** `Lock`, `Save`, `Delete` and `SetChangeLevel` are one
statement each; `Lock` writes no savepoint. `Unlock` updates the state first
(taking the row lock every extension takes), folds the log into `doc` and
clears the log, in one transaction. `Save` and `Delete` each clear the
model's extension log in the same statement, so a saved model's schema is
the saved one alone and a deleted model leaves no log behind. The store checks no model state and counts no entities: the API
keeps the model rules (`cyoda help models`, LIFECYCLE).

## Scheduled tasks and the scheduler pool

Scheduled tasks live in `scheduled_tasks`, keyed by `(tenant_id, id)`. Each
task has a life (its arm token, drawn on every arm), a status (`WAITING`,
`RUNNING`, `FAILED`) and, while `RUNNING`, a claim (claim token and owner
incarnation). Two more tables serve the scheduler: `scheduled_task_marks`,
keyed by `(tenant_id, task_id, arm_token)`, records that an owner was about
to hand a life off to a processor that is not safe to repeat; `scheduler_owners`
holds one liveness record per pnode incarnation, stamped by the database
clock. CHECK constraints enforce the row's own consistency:
`scheduled_tasks_status_chk` limits `status` to the three values,
`scheduled_tasks_claim_chk` requires a claim exactly while `RUNNING`,
`scheduled_tasks_claim_pair_chk` requires `claim_token` and `claim_owner` to
be both set or both `NULL`, `scheduled_tasks_failed_chk` requires a failure
reason exactly while `FAILED`, and `scheduled_tasks_last_error_len_chk` caps
`last_error` at 1024 bytes — the store rejects a longer one before any
statement runs. A partial unique index, `scheduled_tasks_one_running_per_entity_uq`
on `(tenant_id, entity_id) WHERE status = 'RUNNING'`, is the one place the
database itself enforces "at most one running task per entity".

**Writes in the entity transaction.** Arming, cancelling, removing a fired
task, the segment stamp and `Fail` write task rows straight into the open
entity transaction (`REPEATABLE READ`). A task row that another transaction
changed after the snapshot raises `40001`, mapped to `spi.ErrConflict`;
`40P01` maps the same way. A row the transaction wrote stays locked until it
ends.

**The scheduler pool.** Claims, marks, attempt records, give-backs, owner
records and sweeps never join the caller's transaction. They run on a pool of
their own, sized by `CYODA_POSTGRES_SCHEDULER_CONNS` connections (default
`10`, floor `2`), so entity transactions cannot starve them. The async-search
heartbeat and claim run there too, as does the cross-tenant
`ScheduledTaskStore.SchedulerActivity` read a platform clock move polls. The scheduler heartbeat has one more
connection of its own, used only for `ScheduledTaskStore.Heartbeat`. Every
scheduler connection uses `READ COMMITTED`, `statement_timeout` 30s,
`idle_in_transaction_session_timeout` 10s and `lock_timeout` 2s — fixed
ceilings that overwrite whatever the DSN says — and every acquire is bounded
at 5s. `GET /scheduled-tasks` (`Query`) and every `Get` outside an open
transaction of the task's own tenant read on the main pool. Both scheduler
pools report through the existing `cyoda.storage.pool.connections` gauge,
under `pool="scheduler"` and `pool="heartbeat"` (`pool="main"` is the main
pool).

**`ClaimDue`** is one transaction on the scheduler pool: rank the due tasks
(one per entity, each tenant within its limit, tenants taking turns), lock
them with `FOR UPDATE SKIP LOCKED`, claim them with a conditional `UPDATE`,
and read their marks while the locks are held. The ranking never reads a
tenant's backlog. The claim first lists its tenants once: a loose index scan
of `scheduled_tasks_waiting_due_idx` reads each tenant's earliest `WAITING`
task (one probe per tenant with a `WAITING` task) and keeps the tenants whose
earliest task is due, plus, for a lost-owner claim, the tenants with a
`RUNNING` task. Per listed tenant, the ranking reads in
`(next_attempt_time, id)` order only the tasks that are their entity's
earliest claimable task, up to the most turns the claim can give that tenant,
plus as many lost-owner `RUNNING` tasks. Each walked row is checked with
per-row index probes by `(tenant, entity)` — `scheduled_tasks_waiting_entity_idx`
and `scheduled_tasks_one_running_per_entity_uq` — written as `LIMIT 1` scalar
subqueries so no plan turns them into a scan of the tenant's rows, and against
the claim's exclusions through a hashed `= ANY`. The cut comes after the
one-per-entity choice, so the result is the one a ranking of every due task
would give. A ranking round costs, per listed tenant, the rows it passes
before that tenant's last turn: its candidates, the busy or excluded rows,
the tasks of entities with a `RUNNING` task, and the later due tasks of the
entities already met — at most *n* times the tasks one entity can hold, which
is one per scheduled transition of its current state, never growing with the
number of the tenant's due entities. A claim ranks again after
each round that finds busy rows or held entities, about one round per
per-tenant limit of them. The claim transaction turns JIT off and forces
custom plans (`set_config(..., true)`). A per-entity, transaction-scoped
PostgreSQL advisory lock serialises claimers: a claimer takes an entity's lock
for the rest of its transaction, and a rival claimer of the same entity can
only take that lock once this one has committed or rolled back — PostgreSQL
makes a commit visible before it releases the lock. So a claim's own `UPDATE`
sees, for every entity it holds, either no sibling `RUNNING` or a sibling whose
commit is already visible; its `NOT EXISTS` check passes over that entity
either way, and a claim never meets a sibling claim at
`scheduled_tasks_one_running_per_entity_uq`. A row an open entity transaction
holds, or that another claimer's advisory lock already covers, is passed over
rather than waited for, and its turn goes to the next claimable task, a
sibling on the same entity included. Any claim error — including a unique
violation at that index, which would mean the invariant above was somehow
broken — is returned and the claim rolls back: a lock wait is
`spi.ErrTaskBusy`, a deadlock `spi.ErrConflict`, nothing is swallowed.

**`MarkUnsafe`** share-locks the task row with `NOWAIT` and inserts the mark.
A row held by another transaction answers `spi.ErrTaskBusy` at once.

**Errors.** SQLSTATE classes `22`, `23` and `42` carry `spi.ErrStoreRejected`
in every store of the plugin — the database will refuse the same statement
again. A lock wait past `lock_timeout` (`55P03`) answers `spi.ErrTaskBusy`
for `MarkUnsafe`, `RecordAttempt`, and the async-search `Heartbeat` (it
stamps `search_jobs` and runs on this same scheduler pool); a busy heartbeat
tick is treated as transient and missed, not a lost claim, and is retried on
the next tick. `ScheduledTaskStore.Heartbeat` itself is a plain upsert into
`scheduler_owners` with no row contention to answer busy for.

**Tenant isolation.** Every tenant-facing statement filters on `tenant_id`.
`ClaimDue`, `GiveBackIdle`, the owner methods and the sweeps are cross-tenant
and no API reaches them, so none of the three tables is under row-level
security. The comment in migration `000004` claims every write carried a
tenant predicate; that was not so, and `000014` records the correction.

## Data model and schema

The postgres plugin uses a normalized relational schema. The entity's
domain data is a JSONB document (`doc`); the entity's metadata is typed
columns. The document holds domain data only, so a data field named `_meta`
is an ordinary field. The plugin creates no GIN index on `doc`.

**Bi-temporal versioning:** `entity_versions` is the append-only
history table (columns grouped by meaning, not in their physical order:
the columns `000019` adds follow `doc`):

```sql
CREATE TABLE entity_versions (
    tenant_id        TEXT        NOT NULL,
    entity_id        TEXT        NOT NULL,
    model_name       TEXT        NOT NULL,
    model_version    TEXT        NOT NULL,
    version          BIGINT      NOT NULL,
    valid_time       TIMESTAMPTZ NOT NULL,
    transaction_time TIMESTAMPTZ NOT NULL,                     -- no default since 000017
    wall_clock_time  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    transaction_id   TEXT        NOT NULL DEFAULT '',            -- 000012
    creation_date    TIMESTAMPTZ NOT NULL,                     -- 000012; no default since 000017
    state                TEXT    NOT NULL,                     -- 000019; no default
    transition           TEXT    NOT NULL,                     -- 000019
    change_type          TEXT    NOT NULL,                     -- 000019
    change_user          TEXT    NOT NULL,                     -- 000019
    change_user_kind     TEXT    NOT NULL,                     -- 000019
    change_executor_id   TEXT    NOT NULL,                     -- 000019
    change_executor_kind TEXT    NOT NULL,                     -- 000019
    doc              JSONB,                                    -- NULL on a DELETED version
    PRIMARY KEY (entity_id, tenant_id, version),                -- 000024
    FOREIGN KEY (tenant_id, entity_id)
        REFERENCES entities (tenant_id, entity_id) ON DELETE RESTRICT  -- 000012
);
```

- `valid_time` — **the commit instant of the transaction that wrote this
  revision.** Nothing supplies it: no API accepts a caller-chosen
  effective time, so "application-supplied" was never true of this
  column. It is defined as the instant a revision became effective, and
  it equals `transaction_time` for every write the system can make today;
  the two are kept separate because a backdated write — which would carry
  an earlier `valid_time` against a current `transaction_time` — is the
  case the bi-temporal model reserves them for, and that is **not
  implemented**.
- `transaction_time` — the commit instant of the same transaction: when
  the revision became visible. The insert writes a provisional value only,
  holding the column non-null until the commit-phase stamp overwrites it:
  `CURRENT_TIMESTAMP`, fixed at transaction start and exactly the value the
  stamp exists to replace, or a test clock's reading when there is one. The
  same provisional value fills `entity_versions.valid_time` and
  `entities.last_modified`, and `entities.creation_date` on an entity's first
  revision; every revision's `creation_date` copies `entities.creation_date`.
  This is the value read back as `lastUpdateTime`.
- `wall_clock_time` — `clock_timestamp()` at the inserting statement: the
  physical moment the row was written, independent of the transaction and
  never restamped, kept for debugging and analysis. Nothing reads it. Under
  a test clock it keeps physical time, so it differs from the business
  times.
- `transaction_id` — the transaction that committed the row, stamped by
  the store and never taken from the caller; the empty string for a
  non-transactional write. The commit phase finds its own rows by it
  (`idx_ev_transaction`), and so does `GetVersionByTransaction`. A write
  outside a transaction stores the empty id and ignores the caller's. The
  read is committed-only and matches at most one row.
- `creation_date` — the commit instant of the transaction that *created*
  the entity, carried onto every later revision. A later transaction
  never restamps it.

`entities` carries the same pair of columns for the current row
(`creation_date`, `last_modified`, both migration `000012`).

**Metadata lives in columns, not in the document.** `doc` holds the
entity's domain data only. Each metadata field is a column on `entities`
and on `entity_versions`:

| Column | Meaning |
|---|---|
| `state` | the entity's workflow state |
| `transition` | the transition the version was saved with; `''` on a `DELETED` version |
| `change_type` | `CREATED`, `UPDATED` or `DELETED` |
| `change_user`, `change_user_kind` | who made the change, and the kind of identity |
| `change_executor_id`, `change_executor_kind` | the client that made the change (the executor), as distinct from the attributed user |
| `transaction_id` | the transaction that committed the row (on `entities` since `000019`) |
| `creation_date`, `last_modified` | the commit instants (`000012`; `last_modified` is `transaction_time` on a version) |

All are `NOT NULL` with no default, so a write that omits one fails. A
`DELETED` version has `change_type = 'DELETED'` and a `NULL` `doc`; its
`state` is the entity's state when it was deleted. A deleted entity keeps its
`entities` row with `deleted = true`.

Because the commit-phase stamp touches narrow columns only, it is an
`UPDATE` of those columns rather than a rewrite of every JSONB document the
transaction wrote, which would roughly double a transaction's write volume
and end `entity_versions`' append-only property.

A statement that evaluates a document decompresses it once per row for the
expressions no index serves, however many there are; a row it also returns has
its document read once more for the output. Over `entities`, which serves the
current state and the unchanged part of a read at an instant, an expression
that an index on `entities` serves — a text, number, boolean or date
condition's comparison — reads the stored `doc` column instead, so that the
index can match it. The keys of a sort always read the decompressed document,
so no operator's index gives the order: a direct search returns every match or
is refused and an async search stores every match, so a walk of the index in
that order could not stop early. An index serves an expression when it is a
valid, ready btree index on `entities` that has the expression as a key column,
with its collation and default operator class, and no predicate other than
`NOT deleted`. Every store factory reads the catalog when it is created, and again
every 60 seconds until it is closed, outside any transaction; statements use
its latest answer and never read the catalog themselves. So an index created or
dropped is used, or no longer used, by a search, grouped statistics and the
selection of a delete by condition from the factory's next successful read. A
failed read when the factory is created fails its creation; a failed later read
keeps the previous answer and is logged at WARN. The answer chooses which of
two copies of one document an expression reads, never the rows a statement
returns. The operator indexes `cyoda help crud` documents (Index guidance —
postgres) have the prefix `(tenant_id, model_name, model_version)` and no
predicate: PostgreSQL keeps statistics on an index expression only for an index
without one, and without them a range with one bound is estimated at a third of
the rows and not served from the index. Every function such an expression names
is `IMMUTABLE` and calls nothing outside `pg_catalog` or resolves its names
when it is created (`BEGIN ATOMIC`), so the index builds, rebuilds and is
analysed under the search path PostgreSQL uses for maintenance. In the changed
part of a read at an instant every expression reads the decompressed document.
A statement that needs only metadata reads no document. The state index is
`entities_state_idx ON entities (tenant_id, model_name, model_version, state)
WHERE NOT deleted`.

A single-entity as-at read probes the version chain, then reports not-found
when the version at the instant is the entity's deletion:

```sql
SELECT <entity columns> FROM (
  SELECT <version columns> FROM entity_versions ev
  WHERE ev.tenant_id = $1 AND ev.entity_id = $2
    AND ev.valid_time <= $3
  ORDER BY ev.valid_time DESC, ev.transaction_time DESC, ev.version DESC
  LIMIT 1) v
WHERE change_type <> 'DELETED';
```

`version DESC` is the final key, so the order is total. Committed versions
of one entity do not tie on the two time keys: a transaction writes at most
one version of each entity, and commit stamps strictly increase.

**Reads of a model at an instant.** `Count`, `CountByState`, grouped
statistics, `Search` and `Iterate` at an instant T read two disjoint parts,
joined by `UNION ALL` in one statement and so on one snapshot:

- **Unchanged:** the rows of `entities` with `NOT deleted AND last_modified
  <= T`. The current row is the version at T. The state index and an
  operator's data-field index serve the filter here; no index serves a sort.
- **Changed:** the entities created at or before T and changed since. Their
  version at T is found in one of two ways, by the installation mode:
  - with the period table, by the row of `entity_periods` whose period holds
    T, through a GiST index. The row holds the state, so a read that needs
    only ids and states reads no version; any other joins `entity_versions`
    by key.
  - without it, by the rows of `entities` with `last_modified > T AND
    creation_date <= T`, found through `idx_entities_model_modified`, and one
    probe of `idx_ev_bitemporal` for each, with the ordering and tiebreak
    above. A version that is a deletion drops out.

`GetPage` at T is one statement in both modes. It walks
`idx_entities_model_entity_id` in id order, skips the entities that do not
exist at T, takes the current row or probes the history for each other, and
stops at the end of the page.

The filter is applied inside each part; ordering, grouping and aggregation
run once above both. A search that the database can evaluate in full has a
`LIMIT` of one more than the search may return, and each part stops at it.
The parts themselves are not ordered: an answered search has fewer matches than
the limit, so reading a part in the order of the sort could not stop early.
`Iterate`, which async search uses, has no limit and reads every match, and at
an instant it too is ordered only above the parts.

The split rests on these properties: `entities` keeps a row for every entity
that has ever existed (delete is a soft delete, and the foreign key above
enforces it), `last_modified` is the commit instant of the current version and
`creation_date` that of version 1, versions are numbered without gaps and
dated in increasing order, and an entity's model reference never changes (see
below).

**The period table.** `CYODA_POSTGRES_ENTITY_PERIODS` chooses at installation
whether the database has it. Its existence is the only record of the mode: a
node or `cyoda migrate` whose setting differs from the database stops with an
error, and nothing changes the mode of an installed database.

```sql
CREATE TABLE entity_periods (                                   -- 000029
    entity_id     TEXT        NOT NULL,
    tenant_id     TEXT        NOT NULL,
    version       BIGINT      NOT NULL,
    model_name    TEXT        NOT NULL,
    model_version TEXT        NOT NULL,
    state         TEXT        NOT NULL,
    model_key     BIGINT      NOT NULL,
    period        TSTZRANGE   NOT NULL CHECK (NOT isempty(period)),
    PRIMARY KEY (entity_id, tenant_id, version)
);
CREATE INDEX idx_entity_periods_model_period
    ON entity_periods USING gist (model_key, period);
```

It has one row per replaced version that is not a deletion. The period runs
from the version's `valid_time` to its successor's, the end excluded. Rows are
inserted once, by the commit that replaces the version, and never updated.
`model_key` is a 64-bit hash of tenant, model name and model version
(`cyoda_model_key`), so that the index compares an integer; every statement
also compares the three values, so two models with one key never mix. The
index needs the extension `btree_gist`, which is a trusted extension: a role
with `CREATE` on the database can install it. The table takes about 400 bytes
per replaced version with its indexes, about 300 when they are freshly built.

**Row-level security (RLS) is not supported.** The migrations enable RLS
on the tenant tables with a policy that compares `tenant_id` against the
session variable `app.current_tenant`, set via `set_config(..., true)` at
transaction start:

```sql
ALTER TABLE entities ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_entities ON entities
    USING (tenant_id = current_setting('app.current_tenant', true));
```

**These policies take no effect.** cyoda connects as the table owner or as a
role with `BYPASSRLS`, and RLS is `ENABLE`d but not `FORCE`d — both bypass
every policy. Tenant
isolation is the explicit `WHERE tenant_id = $1` predicate every statement
carries, and nothing else: a tenant-scoping bug in application code
**would** leak data. The scheduler's three tables have no policy at all;
see "Scheduled tasks and the scheduler pool".

Running cyoda under an enforced policy, as a role that neither owns the tables
nor has the attribute `BYPASSRLS`, or with RLS forced, is not supported:
`app.current_tenant` is set with `set_config(..., true)`,
which is transaction-local, so no statement outside a transaction carries
it, and under an enforced policy those reads would match no row and answer
a confident, wrong "not found".

**Schema (all tables):**

| Table | Purpose | Primary key |
|-------|---------|-------------|
| `entities` | Current entity state (one row per entity) | `(tenant_id, entity_id)` |
| `entity_versions` | Append-only bi-temporal history | `(entity_id, tenant_id, version)` |
| `entity_periods` | Period of each replaced version; only on a database installed with it | `(entity_id, tenant_id, version)` |
| `models` | Model descriptors (JSON) | `(tenant_id, model_name, model_version)` |
| `kv_store` | Generic key-value (workflows, configs) | `(tenant_id, namespace, key)` |
| `messages` | Edge messages with binary payload | `(tenant_id, message_id)` |
| `sm_audit_events` | State-machine audit trail | `(entity_id, tenant_id, event_id)` |
| `search_jobs` | Async search job metadata | `(tenant_id, id)` |
| `search_job_results` | Entity ID results per job | `(job_id, seq)`, FK to `search_jobs` |
| `submit_times` | Durable transaction submit instants (1-hour TTL) | `(tenant_id, tx_id)` |
| `consistency_tenant_keys` | Per-tenant commit-marker key (consistency time) | `tenant_id`; `tenant_key` unique |
| `scheduled_tasks` | Scheduled tasks: life, status, claim, attempt record | `(tenant_id, id)` |
| `scheduled_task_marks` | Unsafe-dispatch marks, one per life | `(tenant_id, task_id, arm_token)` |
| `scheduler_owners` | Scheduler liveness, one row per pnode incarnation | `owner` |

Workflows live in `kv_store` under a dedicated namespace.

**Tenant predicates and indexes.** All tenants share the tables, and
PostgreSQL estimates a tenant's rows from the most-common-values list of
`tenant_id`. When every tenant the last `ANALYZE` sampled is in that list, a
tenant that is not (a new one, or one that has grown since) is estimated at
one row, and every index that leads with `tenant_id` looks equally cheap for
it. A statement that finds one row can then be planned through an index that
reads all of the tenant's rows. Two forms keep a point statement on its own
key:

- The point indexes of `entity_versions` and `sm_audit_events` lead with
  `entity_id` or `transaction_id`, which the planner estimates without the
  tenant: the primary keys above, `idx_ev_bitemporal (entity_id, tenant_id,
  valid_time DESC, transaction_time DESC)`, `idx_ev_transaction
  (transaction_id, tenant_id, entity_id, version)`, `idx_sm_events_tx
  (entity_id, tenant_id, transaction_id)` and `idx_sm_events_transaction
  (transaction_id, tenant_id)`.
- `entities`, `unique_claims` and `scheduled_tasks` keep indexes that lead
  with `tenant_id`, because they serve a tenant's listings, searches and
  scheduler scans, and the data-field indexes an operator adds to `entities`
  have the same prefix. A statement on these tables, or on `models`, that
  addresses rows by a key below the tenant (an entity id, a task id, the
  entities of a claim, a model reference) writes the tenant as an
  uncorrelated subquery, `tenant_id = (SELECT $1::text)`. The planner
  estimates the subquery's value as any unknown value, from the number of
  distinct tenants, so an index bound by the tenant alone is estimated at a
  tenant's share of the table and the point index wins; a statement that
  joins `models` from a list of model references starts from the list. With
  one tenant the estimate is the same as for `tenant_id = $1`. A listing (a
  statement over a whole model of the tenant) writes `tenant_id = $1`: the
  planner needs the tenant's statistics for it. One listing writes the
  subquery form: the entities changed since an instant, which can be few in a
  large model. The rule, and the statements it covers, are stated on
  `tenantParam` (`plugins/postgres/tenant_param.go`), and a test checks the plugin's
  statements against it. Every other table has, after `tenant_id`, the same
  column in each index that leads with `tenant_id`, so it has one path for a
  tenant's point statement; a test checks that too. The estimate can also
  misorder a join with no index tie: a statement that joins a tenant's table
  from a list of keys (as the claim check joins `models` from the model
  references) writes the tenant the same way, whatever the table's indexes.

PostgreSQL's own check of the `entity_versions → entities` foreign key,
which runs on every insert of a version, is a statement the plugin cannot
write: `SELECT 1 FROM entities WHERE tenant_id = $1 AND entity_id = $2`.
The check for a tenant `ANALYZE` has not sampled can be planned through
`idx_entities_model_entity_id`, or through a data-field index on `entities`,
and read every entity of the tenant, but only on a custom plan.
`idx_entities_model_modified` leads with the model, so the check does not use
it. PostgreSQL keeps the check's plan per statement per connection, not per
tenant. After five custom plans on a connection it uses the generic plan when
that is estimated no more expensive. In our measurement it was: from the sixth
check the connection used the generic plan, which reads the primary key. The
pool opens new connections under load and closes connections idle for
`CYODA_POSTGRES_MAX_CONN_IDLE_TIME`, so the first checks of a new connection
can meet a tenant `ANALYZE` has not sampled that is already large, and those
checks can read every entity of that tenant.

**Run `ANALYZE` after a new tenant has loaded much data** into a database it
shares with other tenants: at least on `entities` and `entity_versions`, and
on `entity_periods` where it exists. Until PostgreSQL has statistics for the
tenant, its lists, counts and searches can read more rows than they need, and
so can the foreign-key check above. Results are never affected. Autovacuum
analyzes a table only after about a tenth of its rows have changed
(`autovacuum_analyze_scale_factor`, default `0.1`), so in a large shared
database one tenant's load may not trigger it. Lower the setting for these
tables, or schedule `ANALYZE`. The tables' owner, the database's owner, a
superuser or a role with the `MAINTAIN` privilege on the tables can run it; for
any other role PostgreSQL gives a warning and skips the table.

```sql
ANALYZE entities, entity_versions;
ALTER TABLE entities SET (autovacuum_analyze_scale_factor = 0.01);
ALTER TABLE entity_versions SET (autovacuum_analyze_scale_factor = 0.01);
-- on a database installed with the period table:
ANALYZE entity_periods;
ALTER TABLE entity_periods SET (autovacuum_analyze_scale_factor = 0.01);
```

**An entity's model reference is immutable.** `model_name` /
`model_version` are fixed when the entity row is created; the `entities`
upsert refuses to change them on an existing row and `Save` returns
`spi.ErrEntityModelMismatch` (surfaced as `400 ENTITY_MODEL_MISMATCH`)
instead of rewriting them. All three in-tree backends enforce this, and
the SPI conformance suite requires it of every backend. Rewriting the
reference would strand the entity's earlier-model history: a point-in-time
read issued under the original model would lose the entity entirely, with
no error.

**Migrations:** SQL migrations ship embedded in the binary via
`//go:embed migrations/*.sql` and are applied on startup by
`golang-migrate` when `CYODA_POSTGRES_AUTO_MIGRATE=true` (the
default). Migrations run **first**; the schema-compatibility check then
runs against a settled schema (`ensureSchemaWith`). A node booting
alongside a peer's in-flight migration therefore waits for it rather
than reading the dirty flag outside any lock and exiting. A database
newer than the binary's embedded migrations is still refused — that
check reads the version under golang-migrate's own advisory lock — and
a schema left genuinely dirty by a failed migration is still a fatal
error requiring manual intervention. With
`CYODA_POSTGRES_AUTO_MIGRATE=false` the compatibility check is the only
phase. A dedicated `cyoda migrate` subcommand (`RunMigrateWithDSN`) is
available for operators who prefer to apply migrations out-of-band.

## Canonical entity-ID order

`GetPage` (paged entity listing), the entity-ID tie-break under a
user-field `OrderBy`, and an explicit entity-ID `OrderBy` all order by the
postgres plugin's canonical entity-ID order: **byte-wise ascending**,
enforced with `COLLATE "C"` on every `entity_id ORDER BY` — the database's
configured default collation may not be `"C"` and can otherwise reorder
entity IDs differently from Go's byte-wise string comparison, so `COLLATE
"C"` is pinned explicitly rather than relied on as a server default. The
supporting index is `idx_entities_model_entity_id` on `(tenant_id,
model_name, model_version, entity_id COLLATE "C")`. It covers every entity of
a model, deleted ones included: a page at an instant must see an entity
deleted *since* the instant, whose current row carries `deleted = true`. A
page of the current state filters on `NOT deleted` after the index lookup. This order is stable and
deterministic but is **not** guaranteed identical to another storage
engine's canonical order — each in-house backend documents byte-wise
ascending as its native behaviour, but a client that depends on
cross-backend identical list order is relying on an accident, not a
contract. See `docs/cloud-parity/` for the public-API-facing statement of
this rule.

## Configuration (env vars)

The plugin advertises its env vars via
`DescribablePlugin.ConfigVars()` (`plugins/postgres/plugin.go`); they
are rendered in the binary's `--help`.

| Var | Default | Purpose |
|---|---|---|
| `CYODA_POSTGRES_URL` (or `CYODA_POSTGRES_URL_FILE`) | *(required)* | PostgreSQL connection string. The `_FILE` variant reads the value from a file path and takes precedence if both are set (trailing whitespace trimmed). Implemented in `resolveSecretWith`. |
| `CYODA_POSTGRES_MAX_CONNS` | `25` | `pgxpool.Pool` maximum connections. |
| `CYODA_POSTGRES_MIN_CONNS` | `5` | `pgxpool.Pool` minimum (warm) connections. |
| `CYODA_POSTGRES_MAX_CONN_IDLE_TIME` | `5m` | Idle connection reap threshold (Go duration syntax). |
| `CYODA_POSTGRES_AUTO_MIGRATE` | `true` | Run embedded SQL migrations on startup. When `false`, the binary refuses to start if the database schema is older than the code. |
| `CYODA_POSTGRES_ENTITY_PERIODS` | `true` | Whether the database is installed with the period table (see "Reads of a model at an instant"). Fixed when the schema is created or upgraded; the same on every node. A value that is not a boolean fails startup. |
| `CYODA_POSTGRES_SCHEDULER_CONNS` | `10` | Size of the scheduler pool (see "Scheduled tasks and the scheduler pool"). At least `2`; an invalid value fails startup. The scheduler heartbeat has one more connection of its own. |
| `CYODA_POSTGRES_MODEL_CONNS` | `8` | Size of the model pool (see "Model store and the model pool"): model reads, schema extensions and model administration. Extensions hold at most half of it. At least `2`; an invalid value fails startup. |
| `CYODA_SCHEMA_SAVEPOINT_INTERVAL` | `64` | A model's deltas per savepoint of its extension log; bounds how many deltas a read folds. Minimum `1`; a value below it falls back to the default. Shared with the sqlite plugin — not plugin-namespaced. |
| `CYODA_POSTGRES_STATEMENT_TIMEOUT` | `5m` | Maximum run time for a single SQL statement. Server-side, carried in the connection startup packet. |
| `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` | `5m` | Maximum time a connection may sit idle inside an open transaction. Server-side, carried in the connection startup packet. Must clear the longest legitimate idle gap — a compute-node callout bounded by `responseTimeoutMs` (default `30s`). |
| `CYODA_POSTGRES_ACQUIRE_TIMEOUT` | `10s` | Deadline on the wait for a free pooled connection, after which the request fails with `503 STORAGE_UNAVAILABLE`. Applied by the pool, not the server — `pgxpool.Config` has no acquire-timeout field. |
| `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` | `30m` | Statement ceiling for async search scans, which legitimately run far longer than an interactive statement. Applied server-side as `SET LOCAL` in the scan's own transaction. |
| `CYODA_POSTGRES_MIGRATE_LOCK_TIMEOUT` | `5m` | Maximum lock wait on the migration connection. That connection disables the two statement ceilings above, so a long index build is not cancelled mid-flight; what stays bounded is waiting. |

The five ceilings each take a Go duration (`30s`, `5m`, `1h`); `0`
disables that limit. They are the only vars here that reject a
malformed value instead of falling back to the default — a
silently-defaulted ceiling is a silently removed safety limit.
`CYODA_POSTGRES_STATEMENT_TIMEOUT` and `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT`
may also be set in `CYODA_POSTGRES_URL`; a value there is left alone
unless the environment variable is also set, in which case the
environment variable wins and the override is logged at WARN. See
`cyoda help config database` and `cyoda help errors STORAGE_UNAVAILABLE`.

### Managed-platform notes

Platforms that front PostgreSQL with **PgBouncer in transaction
pooling mode** (Supabase port 6543, Neon pooled endpoint) strip
prepared-statement caching mid-session. `pgx`'s default extended-query
protocol uses prepared statements.

**Migrating and starting need a direct connection**, not one through a
transaction pooler that drops or rejects startup parameters. The connection
that migrates, and that checks the schema at every start, sends its settings
as startup parameters: `lock_timeout`, `statement_timeout`,
`idle_in_transaction_session_timeout` and `cyoda.entity_periods`, which tells
migration `000029` the installation mode. Without the last one that migration
fails. A node starts and serves with the same `CYODA_POSTGRES_URL`.

Options:

- Use the platform's **direct-connection endpoint** (Supabase 5432,
  Neon direct) — recommended for cyoda.
- Set `default_query_exec_mode=exec` on the `pgx` pool to force
  simple-query mode — accepts a small per-query overhead in exchange
  for pooler compatibility. This helps only with a pooler that passes the
  startup parameters on to PostgreSQL.

cyoda uses transaction-scoped `set_config(..., true)` for the RLS tenant
setting (which takes no effect; see "Row-level security") and for the commit-phase limits in `cyoda_stamp`.
While it serves requests, the one session-level lock it takes is the floor mutex
`(0, 0)` taken inside `cyoda_stamp` and `cyoda_consistency_time`, for
microseconds. It cannot leak: it is taken in a guarded block that releases it
on every exit, including a cancel, and a connection on which either function
returned an error is closed instead of going back to the pool.

## Operational notes and limits

- PostgreSQL 18 is the baseline; 17 is the oldest version that works (the `PARALLEL SAFE` function `cyoda_try_float8` catches an exception, which PostgreSQL allows from 17).
- Recommended HA mode: primary + streaming replica with automatic
  failover.
- Cluster-mode cyoda uses Postgres for durable storage and cyoda's
  own gossip registry for node discovery and transaction-owner
  routing — the two are orthogonal.
- Scale-out is bounded by the PostgreSQL primary's write capacity.
  Read-replicas are not yet wired in to cyoda.
- Schema-compatibility contract: the binary refuses to start if the
  database schema is newer than the code, and (with
  `CYODA_POSTGRES_AUTO_MIGRATE=false`) if it is older. Dirty
  migration state is fatal.
- **Migration `000008` (adds `idx_entities_model_entity_id`) blocks writers
  to `entities` for the duration of its index build**, on an upgrade of a
  populated deployment. It uses a plain `CREATE INDEX`, not `CREATE INDEX
  CONCURRENTLY` — the usual rule for an index added on a table that already
  holds data (see `cyoda help cli.migrate`, ADDING AN INDEX MIGRATION).
  `CONCURRENTLY` is deliberately not used here because it provably
  deadlocks this project's concurrent multi-node boot path: golang-migrate
  holds one session-level advisory lock for a migrator's entire run, and
  `CONCURRENTLY`'s own multi-phase build waits on every other backend's
  in-flight statement — including a second node's migrator merely blocked
  trying to acquire that same advisory lock, which still holds an active
  snapshot from PostgreSQL's perspective. That is a genuine lock cycle
  (`SQLSTATE 40P01`), reproduced empirically, not a theoretical concern. A
  plain `CREATE INDEX` avoids the deadlock at the cost of a brief
  writer-blocking window during the build — size the maintenance window to
  the `entities` table's row count before upgrading a populated instance.
  **Structural gap:** the migration runner has no retry tolerance for a
  deadlock-killed advisory-lock acquisition, so any future migration that
  adds an index to an already-populated table hits the same choice between
  `CONCURRENTLY` (deadlocks concurrent multi-node boot) and a plain
  `CREATE INDEX` (blocks writers) until the runner grows that tolerance.
- **Migrations `000011`, `000012` and `000013` each block writers on an
  upgrade of a populated deployment**, for the same structural reason and
  with the same plain-`CREATE INDEX` choice. Size one maintenance window
  to cover all three.
  - `000011` rebuilds `idx_entities_model_entity_id` without its partial
    predicate. It builds the replacement under a temporary name first and
    only then drops and renames, so **readers are blocked for a moment
    rather than for the build** — the naive drop-then-create holds
    `AccessExclusiveLock` across the whole build, because the file runs as
    one implicit transaction, and blocks every `SELECT` against `entities`
    cluster-wide for its duration.
  - `000012` adds the four temporal columns, backfills them from the
    documents, adds `idx_ev_transaction`, adds the `entity_versions →
    entities` foreign key, and creates `submit_times`. The foreign key is
    added `NOT VALID` and validated by a following statement, but both run
    inside one implicit transaction — the whole file does — so the
    `SHARE ROW EXCLUSIVE` the `ADD CONSTRAINT` takes is held until the file
    commits, across the historical validation scan of `entity_versions`.
    **Writers to `entities` and `entity_versions` are blocked for that whole
    span**; size the window for it. Readers are unaffected.
    The backfill itself is a full pass over `entity_versions` and
    `entities` — its duration scales with history, not with live entities.
  - `000013` adds `idx_sm_events_tenant_tx` (replaced by
    `idx_sm_events_transaction` in `000025`), the index the commit-phase
    audit stamp filters on. A plain `CREATE INDEX` takes `SHARE` on
    `sm_audit_events`, so audit writers — which now includes every
    committing transaction — block for the build; readers never do.
- **Migration `000014` blocks readers and writers of `scheduled_tasks`** while
  it runs. It alters the table (a rewrite, for the per-row arm token), backfills
  it and builds five indexes in one implicit transaction under
  `ACCESS EXCLUSIVE`. No other table is locked. The table holds one row per
  armed timer.
- **Migration `000019` blocks readers and writers of `entities` and
  `entity_versions`** while it runs. It adds the metadata columns, fills them
  from each document's `_meta` block, removes the block, and rebuilds the
  state index, all in one implicit transaction under `ACCESS EXCLUSIVE`. Its
  duration scales with the number of rows and versions. A row whose document
  is not a JSON object, or has no `_meta` object, makes the migration fail.
  The data and schema are then unchanged, but the migration version is left
  marked dirty at 19, and the next start or `cyoda migrate` refuses with
  `database migration state is dirty at version 19`. The operator repairs the
  row, sets the recorded version back to 18 with the dirty flag cleared, and
  runs the migration again (`cyoda help cli migrate`). The index is a plain
  `CREATE INDEX` for the reason given for `000013`. The migration analyzes both
  tables when it is done. The rewrite leaves a dead version of every row,
  which autovacuum reclaims; a `VACUUM` of both tables after the migration
  makes that space reusable at once. The down migration writes
  the `_meta` block back; it does not restore the data of a deleted version.
  It refuses a database that holds a document with a top-level `_meta` data
  field: the data and schema are then unchanged, and the version is left
  marked dirty at 18.
- **Migrations `000024` and `000025` block readers and writers of
  `entity_versions`, then of `sm_audit_events`,** while they run. Each
  rebuilds the primary key and the point indexes of its one table to lead
  with `entity_id` or `transaction_id`, in one implicit transaction under
  `ACCESS EXCLUSIVE`; their durations scale with the number of versions and
  of audit events. `000024` also drops `idx_ev_model`. `000026` and `000027`
  drop `idx_search_jobs_tenant` and `idx_entities_model`, which no statement
  needs (`entities_state_idx` has the same leading columns and predicate as
  `idx_entities_model`), each locking its table for a moment. Each file
  locks one table, so a migration never holds one table while it waits for
  another's lock.
- **Migrations `000028` and `000029` require every node to be stopped.**
  `000028` first checks the stored history: each entity must have versions
  numbered from 1 without gaps and dated in increasing order, with
  `creation_date` equal to the first version's date and `last_modified` to the
  current version's. History that v0.8.x wrote can break this. The migration
  then fails, names the number of such entities and changes nothing, and the
  version is left marked dirty at 28; the database must be created anew. It
  then builds `idx_entities_model_modified`. Writers of `entities` wait for
  the build, readers do not. `000029` creates `entity_periods`,
  fills it from `entity_versions` and builds its index, or creates nothing in
  the other mode. It blocks nobody. `btree_gist` is installed before the first
  migration starts, so a refusal leaves the schema version clean. The down
  migration leaves the extension in place.
- **Every index on `entities` is written by every save.** The commit stamp
  changes `last_modified`, which `idx_entities_model_modified` holds, so an
  update of an entity is never a heap-only (HOT) update, and each one adds an
  entry to every index of the table, an operator's included.

## When to use / when not to use

**Use:** clustered production, high consistency requirements,
audit/compliance workloads, any deployment where a managed PostgreSQL
platform is the infrastructure baseline.

**Don't use:** single-process desktop deployments (use `sqlite`),
workloads whose write volume exceeds what a single Postgres primary
can sustain (consider the commercial `cassandra` plugin).
