---
topic: config.database
title: "database configuration"
stability: stable
see_also:
  - config
  - run
  - cli.migrate
  - errors.STORAGE_UNAVAILABLE
---

# config.database

## NAME

config.database — storage backend selection and per-backend connection settings.

## SYNOPSIS

Select the backend with `CYODA_STORAGE_BACKEND`. Configure the chosen backend via its
per-backend variables (`CYODA_SQLITE_*` or `CYODA_POSTGRES_*`). The `memory` backend
requires no additional configuration.

## OPTIONS

### Backend selection

- `CYODA_STORAGE_BACKEND` — storage backend to use: `sqlite`, `postgres`, or `memory`
  (bare default: `memory`; `cyoda init` writes `CYODA_STORAGE_BACKEND=sqlite` to
  `~/.config/cyoda/cyoda.env`, so the effective default after `cyoda init` is `sqlite`)

### SQLite backend (`CYODA_SQLITE_*`)

Used when `CYODA_STORAGE_BACKEND=sqlite`.

- `CYODA_SQLITE_PATH` — path to the SQLite database file (default: `~/.local/share/cyoda/cyoda.db` on Linux/macOS XDG; `%LocalAppData%\cyoda\cyoda.db` on Windows)
- `CYODA_SQLITE_AUTO_MIGRATE` — run embedded SQL migrations on startup (default: `true`)
- `CYODA_SQLITE_BUSY_TIMEOUT` — busy timeout for lock contention (default: `5s`)
- `CYODA_SQLITE_CACHE_SIZE` — SQLite page cache size in KiB, **per connection** (default: `64000`)
- `CYODA_SQLITE_READER_POOL_SIZE` — max concurrent read connections (default: `GOMAXPROCS` clamped to `4`..`8`; minimum 1, and a value below it falls back to the default)

The prefix `CYODA_SQLITE_` is used to namespace all SQLite configuration variables.

**Reader pool and memory.** The page cache is per connection, so resident memory
scales with the pool: the ceiling is `(readers + 1) × CYODA_SQLITE_CACHE_SIZE`
(the writer holds one too) — with the defaults on an 8-CPU host that is
9 × 62.5 MiB ≈ 562 MiB. The pool size derives from `GOMAXPROCS`, which follows
the CPU quota and is blind to the memory limit, so a container that is generous
on cores and tight on memory must set `CYODA_SQLITE_READER_POOL_SIZE` down.
Lower it, not `CYODA_SQLITE_CACHE_SIZE` — that shrinks the writer's cache along
with the readers'. The floor of 4 exists so a small container still keeps an
interactive read off the back of a long streaming scan.

### PostgreSQL backend (`CYODA_POSTGRES_*`)

Used when `CYODA_STORAGE_BACKEND=postgres`. Requires PostgreSQL 18; 17 is the oldest
version that works.

- `CYODA_POSTGRES_URL` — PostgreSQL connection string, e.g. `postgres://user:pass@host/db`
  (required when using postgres backend)
- `CYODA_POSTGRES_URL_FILE` — file path for `CYODA_POSTGRES_URL` (takes precedence)
- `CYODA_POSTGRES_MAX_CONNS` — maximum pool connections (default: `25`)
- `CYODA_POSTGRES_MIN_CONNS` — minimum pool connections (default: `5`)
- `CYODA_POSTGRES_MAX_CONN_IDLE_TIME` — max idle time before closing a connection (default: `5m`)
- `CYODA_POSTGRES_AUTO_MIGRATE` — run embedded SQL migrations on startup (default: `true`)
- `CYODA_POSTGRES_SCHEDULER_CONNS` — connections in the scheduler's own pool, kept apart from the main pool so that entity transactions cannot starve scheduled-task claims, run bookkeeping, or the async-search heartbeat and claim. The scheduler heartbeat opens one more connection of its own. At least `2`; a smaller or malformed value fails startup (default: `10`)
- `CYODA_POSTGRES_MODEL_CONNS` — connections in the model store's own pool, kept apart from the main pool so that entity transactions cannot starve model reads, schema extensions, or model administration. Schema extensions use at most half of them (one extension slot per two connections, at least one), so reads always have connections left. A write that extends waits for a free slot until the request ends; each extension holds its slot for one short transaction. The model pool takes the statement and idle-in-transaction ceilings below from the main pool, and waits for a model's row lock without a lock timeout. At least `2`; a smaller or malformed value fails startup (default: `8`)
- `CYODA_POSTGRES_ENTITY_PERIODS` — whether the database is installed with the period table (`true`) or without it (`false`); see Period table below. Fixed at installation, and the same on every node. A value that is not a boolean fails startup (default: `true`)

The prefix `CYODA_POSTGRES_` is used to namespace all PostgreSQL configuration variables.

#### Period table

`CYODA_POSTGRES_ENTITY_PERIODS` chooses one of two installation modes. Every read
returns the same result in both; they differ in cost.

- **`true`** — counts, counts by state, and, outside a transaction, grouped statistics that
  group by state only, with no aggregation and with no condition or a condition on state,
  cost about the same at an old `pointInTime` as at a recent one. Other reads at an old `pointInTime` gain
  less. In return, each commit writes one more row for every entity version it replaces,
  about 400 bytes with its indexes, and the database needs the extension `btree_gist`.
- **`false`** — commits write no such row and no extension is needed. Reads at a recent
  `pointInTime` cost about the same as with `true`. Each entity that existed at the
  instant and has changed since costs an extra lookup. A read of the whole model looks up
  all of them, a page of a list only those up to its end.

Keep `true` if you read counts or statistics at past dates. Choose `false` if you read at
recent instants only, for example to page a list consistently, or if the extension is not
available.

**The mode is fixed at installation**: when the schema is created, or when a database of
v0.9.x or earlier is upgraded. No command changes it later. A node, or `cyoda migrate`,
whose setting differs from the database stops with an error that names the value to set.

**The extension.** `cyoda migrate`, or the first node that migrates, installs `btree_gist`
itself when its role has the `CREATE` privilege on the database. Otherwise an administrator
runs `CREATE EXTENSION btree_gist` in the database before the first start. See
`cyoda help cli migrate`.

#### Statistics of new tenants

After a new tenant has loaded much data into a database it shares with other tenants, run
`ANALYZE`, at least on the tables `entities` and `entity_versions`, and on `entity_periods`
where it exists. Until PostgreSQL has statistics for the tenant, its lists, counts and
searches can read more than they need; results are never affected. Autovacuum analyzes a
table only after about a tenth of its rows have changed, so in a large shared database lower
`autovacuum_analyze_scale_factor` for these tables, or schedule `ANALYZE`. The tables'
owner, the database's owner, a superuser or a role with the `MAINTAIN` privilege on the
tables can run it; for any other role PostgreSQL gives a warning and skips the table.

#### Ceilings

Five limits bound how long the storage layer waits or runs. Each accepts a Go duration
(`30s`, `5m`, `1h`); `0` disables that limit. A malformed value fails startup rather than
falling back to the default — a silently-defaulted ceiling is a silently removed safety
limit.

Two are carried in the connection startup packet, so every pooled connection is bounded
from its first statement:

- `CYODA_POSTGRES_STATEMENT_TIMEOUT` — maximum run time for a single SQL statement; `0` disables it (default: `5m`)
- `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` — maximum time a connection may sit idle inside an open transaction (default: `5m`)

The other three each bound one path:

- `CYODA_POSTGRES_ACQUIRE_TIMEOUT` — deadline on the wait for a free pooled connection, after which the operation fails with `503 STORAGE_UNAVAILABLE`. Applied by the pool, not the server (default: `10s`). It bounds the wait when the operation opens a transaction — every entity create, update, patch and delete, a schema extension and a model unlock (on the model pool), and the async-search scan and its result writes — and when the operation needs a second connection while its transaction already holds one: a point-in-time read, a model read (on the model pool), an async-search job record or a key-value statement issued inside a transaction. A schema extension's wait for an extension slot comes before its connection and is not bounded by it. A statement issued outside a transaction is not bounded by it, so ordinary pool contention does not fail it: an entity read, list, search, statistics or change-history read, an audit read, and any other model, workflow, message or key-value read or write waits until a connection is returned or the client disconnects. The statement and idle-in-transaction ceilings above, and `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` for an async-search scan, bound how long a connection is held
- `CYODA_POSTGRES_MIGRATE_LOCK_TIMEOUT` — maximum lock wait on the migration connection. That connection disables the two ceilings above, so a long index build is not cancelled mid-flight; what stays bounded is waiting (default: `5m`)
- `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` — statement ceiling applied per async search scan, which legitimately runs far longer than an interactive statement (default: `30m`; `0` disables it, leaving the scan unbounded)

A job that hits the async search ceiling fails with `search exceeded the async
search ceiling — narrow the query, or have the operator raise or disable the
ceiling`. That ceiling is deliberate operator
configuration. PostgreSQL, SQLite and memory put no other bound on search work:
they meter no rows and impose no scan budget of their own. A backend that runs
async searches itself, as a commercial backend can, may limit how many entities one
job matches; a job past that limit fails with the `failureReason`
`SEARCH_RESULT_LIMIT` (see the search help topic). Bounding search **time** is the caller's —
`timeoutMillis` on direct search, job cancellation on async.

`CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` reclaims a transaction nothing is driving any more.
It must clear the longest legitimate idle gap, which is a compute-node callout bounded by
`responseTimeoutMs` (default `CYODA_CALLOUT_RESPONSE_TIMEOUT_MS`, `30s`; at most `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`, `60s`) — set it below that and healthy work is killed
mid-flight. It applies per gap, not per transaction: a cascade writes between callouts,
which restarts the clock, so a long cascade need only keep each gap under the ceiling.

Each compute-node callback that joins a transaction, and each `ASYNC_NEW_TX` processor, runs in a
savepoint of that transaction, which PostgreSQL holds as a subtransaction. More than 64 callbacks
that write in one transaction overflow PostgreSQL's per-session subtransaction cache, which slows
snapshots for every session of the server while that transaction is open. Keep the writing
callbacks of one operation below that number.

`CYODA_POSTGRES_STATEMENT_TIMEOUT` and `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` can also be set
in `CYODA_POSTGRES_URL` (`?statement_timeout=...`). A value there is left alone unless the
environment variable is also set, in which case the environment variable wins and the
override is logged at WARN.

See `cyoda help errors STORAGE_UNAVAILABLE` for what a client sees when a ceiling fires.

### Memory backend

Used when `CYODA_STORAGE_BACKEND=memory`. No additional configuration needed. Data is
not persisted across restarts. Suitable for development and testing only.

## EXAMPLES

**SQLite (default after `cyoda init`):**

```
CYODA_STORAGE_BACKEND=sqlite
CYODA_SQLITE_PATH=/var/data/cyoda.db
CYODA_SQLITE_AUTO_MIGRATE=true
```

**PostgreSQL:**

```
CYODA_STORAGE_BACKEND=postgres
CYODA_POSTGRES_URL=postgres://cyoda:secret@localhost:5432/cyoda
CYODA_POSTGRES_MAX_CONNS=50
```

**In-memory (tests/dev):**

```
CYODA_STORAGE_BACKEND=memory
```

## SEE ALSO

- config
- run
- cli.migrate
- errors.STORAGE_UNAVAILABLE
