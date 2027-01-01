# PostgreSQL plugin performance harness

A manual harness that answers performance questions about the PostgreSQL
plugin on one agreed data profile, with the plugin's own statements. It exists
because recommendations drawn from hand-written SQL on small, in-memory,
history-free data have been wrong.

**It is never part of CI or of any automated test run.** Every file carries
`//go:build perf`, so `go build`, `go vet`, `go test`, `make test`,
`make test-full`, `make race` and every CI job leave it out. No Makefile target
or workflow refers to it. It runs only by hand. (CI's shellcheck job lints
`scripts/perf.sh`, which runs it, like every script; it does not run it.)

## Running it

Docker must be running, with the `postgres:18-alpine` image present locally.
From anywhere in the repository:

```sh
# Tier S, the documented-indexes overlay beside the current layout; prints the
# run's summary at the end.
scripts/perf.sh -t S -o overlays/documented-indexes.sql

# Keep the dataset for later runs; drop it when done.
scripts/perf.sh -t M -k
scripts/perf.sh -t M -a drop

# The variables and the command a run would use, without running it.
scripts/perf.sh -t M -o overlays/documented-indexes.sql -n
```

`scripts/perf.sh -h` (or `--help`) lists the flags: `-t` tier, `-s`
scenario, `-o` overlays (looked up in the current directory, then in this
one, and passed as absolute paths), `-p` installation mode, `-r` repetitions, `-k` keep, `-a` action,
`-n` dry run. Each sets the variable of the table below, overriding the
environment; every other `CYODA_PERF_*` variable in the environment reaches
the harness unchanged. The script shows the harness's progress as it runs and
keeps the full output in a log file, moved into the run's directory as
`go-test.log` once the run has written its results. At the end it prints
`summary.md` (below); a failed run exits 1 with the last lines of the log and
the log's path, and prints the summary too if the run wrote one. `-a generate`
and `-a drop` say what they did; they write no summary. Usage errors exit 2;
run from outside a checkout of the repository, the script exits 1.

The script runs the harness with `go test`. The same, by hand, from this
directory:

```sh
# Generate (or reuse) the dataset, measure, write the results; a dataset this
# run generated is dropped at the end unless CYODA_PERF_KEEP=1.
go test -tags perf -run '^TestPerf$' -count=1 -timeout 0 -v .

# The generator's gate on its own.
go test -tags perf -run '^TestShapeCheck' -count=1 -timeout 0 -v .
```

`-count=1` is required: without it go test may replay a cached result of an earlier run as if this one had measured, so `TestPerf` and `TestShapeCheck` refuse to run.

Every parameter is an environment variable:

| variable | default | meaning |
|---|---|---|
| `CYODA_PERF_ACTION` | `run` | `run` (prepare, measure, report), `generate` (prepare and keep), `drop` (remove the container and volume) |
| `CYODA_PERF_SCENARIO` | `single` | `single`, `many-small`, `one-large`, `new-tenant` |
| `CYODA_PERF_TIER` | `S` | `S`, `M`, `L` (below) |
| `CYODA_PERF_ENTITIES` | tier's | entities per model, over all tenants |
| `CYODA_PERF_ENTITY_PERIODS` | `true` | the installation mode of the dataset's schema: with the table `entity_periods` (`true`) or without it (`false`), as `CYODA_POSTGRES_ENTITY_PERIODS` chooses it for a deployment. The harness sets that variable itself. A kept dataset of the other mode is refused |
| `CYODA_PERF_MODELS` | `3` | models (`order`, `customer`, `shipment`, `invoice`, `ticket`) |
| `CYODA_PERF_VERSIONS_MEAN` | `6` | mean versions per entity |
| `CYODA_PERF_DELETE_RATE` / `_RECREATE_RATE` | `0.02` / `0.5` | entities with a delete; share of those saved again |
| `CYODA_PERF_ZIPF_S` | `1.2` | skew of the state distribution |
| `CYODA_PERF_SEED` | `1` | generator seed |
| `CYODA_PERF_TIMELINE_DAYS` | `365` | span of the history, ending an hour before generation |
| `CYODA_PERF_SMALL_TENANTS` | `200` / `100` | many-small: tenants; one-large: small tenants |
| `CYODA_PERF_LARGE_SHARE` | `0.5` | one-large: the large tenant's share |
| `CYODA_PERF_NEW_TENANT_SHARE` | `0.1` | new-tenant: its size relative to `ENTITIES` |
| `CYODA_PERF_SCHED_RATE` | `0.02` | live entities with a waiting scheduled task |
| `CYODA_PERF_SEARCH_JOBS` | `3` | finished search jobs per measured tenant |
| `CYODA_PERF_CONTAINER` | `cyoda-perf-<shape>-<tier>` | container (and `<name>-data` volume) of the dataset |
| `CYODA_PERF_KEEP` | `0` | `1` keeps the container and volume this run created; a reused one is always kept |
| `CYODA_PERF_IMAGE` | `postgres:18-alpine` | server image |
| `CYODA_PERF_SHARED_BUFFERS` | `256MB` | `shared_buffers` |
| `CYODA_PERF_EFFECTIVE_CACHE_SIZE` | `1GB` | `effective_cache_size` |
| `CYODA_PERF_MEMORY` | `2g` | container memory limit; bounds its page cache too |
| `CYODA_PERF_DISK_BUDGET_GB` / `_RESERVE_GB` | `12` / `4` | largest dataset; free VM disk kept for other work |
| `CYODA_PERF_OVERLAYS` | none | comma-separated SQL files, one candidate layout each; not with `new-tenant` |
| `CYODA_PERF_REPS` | `5` | repetitions; results are medians |
| `CYODA_PERF_COLD` | `1` | measure cold (one restart per catalog entry) |
| `CYODA_PERF_DROP_CACHES` | `0` | `1` also drops the Docker VM's page cache on each restart; affects every container on the VM |
| `CYODA_PERF_OUT` | `<user cache dir>/cyoda-perf` | results directory (`~/Library/Caches/cyoda-perf` on macOS, `~/.cache/cyoda-perf` on Linux); each run creates `<run id>/` (0700, refused if it exists) and writes `results.json`, `report.md` and `summary.md` (0600) in it |

Generation is the slow part, so keep a dataset you will measure again:
`CYODA_PERF_KEEP=1` on the first run, then the same variables (the container
name follows from scenario and tier) on later runs. A run that reuses a
dataset leaves it in place; only `CYODA_PERF_ACTION=drop` removes it. A
dataset records its parameters, the plugin migration it was migrated to and
a SHA-256 of the generator (its SQL, a revision of its Go side and the claims
the SPI derives for a sample document, so a change to the claim tokens refuses
a dataset made before it). One made by another generator or with other
parameters is refused, not overwritten, and so is one migrated past the
plugin's latest migration. One at an older migration is brought up to date on
reuse: the shape check runs first, in a
scratch database at the latest migration (a failure refuses the dataset,
which is left as it was), then the plugin's migrations run on it, its
migrated tables are checked for columns the bulk rows do not write, the
harness schema is reinstalled, the database analysed and checkpointed, and
the new migration recorded; the report's dataset record
keeps the migration it was generated at. Remove a refused dataset with
`CYODA_PERF_ACTION=drop` and generate it again.

The harness drives Docker through testcontainers-go with its reaper disabled,
so a kept dataset survives the run. A sandbox that blocks the Docker socket
blocks the harness. Before it creates or starts anything, it refuses a
container of the dataset's name that does not carry its `cyoda.perf=1`
label: it never starts, or runs a command in, a container it did not make.

## The profile

- **Tenants.** `single`: one tenant (the common case). `many-small`: the same
  data spread over many small tenants. `one-large`: one large tenant among many
  small ones. `new-tenant`: the single dataset plus a tenant loaded at run time
  with autovacuum off on `entities`, `entity_versions`, `unique_claims`,
  `scheduled_tasks` and `entity_periods` and no `ANALYZE`, so the planner's statistics have not
  sampled it; the run deletes it and resets autovacuum afterwards. It takes
  no overlays: each layout is analysed, which would sample the tenant.
- **Models.** Three by default, with 12, 6 and 18 workflow states; states are
  drawn Zipf-skewed, so a few dominate. `order` declares a unique key on
  `$.ref`, so `unique_claims` holds a row per live order.
- **Documents.** 2–10 KB of realistic JSON (customer, address, amounts, tags,
  a due date, order lines, notes), skewed toward the small end; text fields are base64 of
  SHA-512 digests, so they do not compress and are stored out of line in
  TOAST, as large real documents are. The metadata is in columns, exactly as
  the plugin writes it, and a deleted version's document is NULL.
- **History.** About 5.5 versions per entity on average (geometric), with
  deletes and re-creates at a small rate, each version committed at its own
  stamp; stamps increase per entity and spread over a year. Each table is
  loaded in commit-stamp order: `entity_versions` as commits append, `entities`
  by last update (a row is rewritten on every update).
- **Periods.** In a dataset with the period table, the load fills
  `entity_periods` from `entity_versions` as migration 000029 does, in the
  order of the periods' ends and into the existing indexes, as commits do.
  The load then compares every row with the ones `entity_versions` gives, and
  `creation_date` and `last_modified` of every entity with its versions, and
  fails on a difference.
- **Small tables** are written through the plugin's API: models, scheduled
  tasks (`ReconcileForEntity`), search jobs and their results. Scheduled tasks
  are armed at the generation instant, which the dataset records, with due
  times spread from a day before it to thirty days after; the `ClaimDue`
  entry asks for the tasks due at that instant, so about one in 31 is due
  however old the dataset is (a new-tenant tenant is armed at the same
  instant).
- **Server.** PostgreSQL 18 with its data on a Docker volume (disk, not tmpfs),
  the schema from the plugin's own migrations (`postgres.RunMigrateWithDSN`), connected as
  a non-superuser role that owns the database, as production connects. Small
  `shared_buffers` and a container memory limit make the larger tiers behave
  larger than memory. Autovacuum is on; the fresh load is vacuumed and
  analysed once, the state a long-running database is in, and checkpointed,
  as is every layout change and the new tenant's load, so the measurement
  does not run under a checkpoint's writes.

## Tiers

The tiers model local and small-to-mid installations: 7,500 to 75,000
entities per model. Sizes are entities per model, summed over tenants, three
models. The disk
model (`estimateDatasetBytes`) was calibrated on generated datasets: about
38 KB per entity on disk (5.5 versions of ~4.6 KB stored documents plus rows and
indexes); the estimate adds 15%, and 415 bytes per replaced version for the
period table. The table below is with it.

| tier | per model | entities | estimate | vs. 256 MB shared_buffers |
|---|---|---|---|---|
| S | 7,500 | 22,500 | 0.95 GiB | ~3.8x |
| M | 25,000 | 75,000 | 3.2 GiB | ~13x |
| L | 75,000 | 225,000 | 9.5 GiB | ~38x |

What the harness measures holds at these sizes. Plan choices (an index or a
sequential scan, the join order), the planner's statistics sampling, B-tree
depth and costs that grow with the table at much larger sizes are outside
what it measures.

Before generating, the harness refuses a dataset whose estimate plus 1.5 GiB of
WAL exceeds `CYODA_PERF_DISK_BUDGET_GB`, or the VM's free space less
`CYODA_PERF_DISK_RESERVE_GB`.

A run that the disk check refuses, or whose setup fails, removes the container
and volume it created; a container it reused is left alone. A run also refuses
a `<name>-data` volume whose container is gone: the volume still holds the
earlier run's data directory and passwords, which a new container cannot use.
Remove it with `docker volume rm <name>-data` and run again.

## The shape check

The bulk rows are set-based SQL (`gensql_test.go`), so they are only as good as
their likeness to what the plugin writes. Before every generation the harness
proves it: in a scratch database it writes a sample tenant through the plugin's
own entity store and transaction manager — one transaction per version, with
saves, deletes, re-creates and unique claims — and generates a twin tenant
from the same plan with the bulk SQL. `compareShape` pairs the two tenants'
rows by model, ref and version and compares 16 keys per version row (the
metadata columns' values, document key types, the domain digest, identity relations,
v1-UUID formats, stamp order and relations, version numbering, stored size and
compression) and the current rows' relations and claims. It also refuses a
column of `entities`, `entity_versions` or `unique_claims` that the bulk SQL
does not write (a column the plugin fills that the bulk rows would leave to
its default), and compares the two tenants' row counts in every table with a
`tenant_id` column, except `submit_times` and `consistency_tenant_keys`,
which every API commit fills and the bulk rows do not (see Limits). The rows of
`entity_periods` of both tenants, those the commits wrote and those the
generator filled, must be the ones `entity_versions` gives. Any
mismatch refuses the generation. `TestShapeCheckDetectsWrongBulkRows` shows
the check fails on 23 kinds of wrong bulk row (20 without the period table).

## Measurement

The catalog (`catalog_test.go`) calls the plugin's methods: `Get`, `Exists`,
`Count`, `CountByState` (plain and filtered), `GetPage` (first and deep),
`Search` (pushed-down conditions built by `spi.ConditionToFilter` from
wire-syntax conditions, as the engine does; ORDER BY; LIMIT; the unique-key
lookup; a text range and a date range on data fields that scan every live
entity when no index serves them; the date range's matches sorted by the
date in both directions), grouped statistics (plain and with a condition, the latter
taking the engine's `Iterate` and tally when the store declines it) and the
`Iterate` path on its own, the point-in-time variants at 60% of the history
(`pit_*`), at an old instant (`pit_old_*`: the 5th percentile of
`last_modified` over all the model's entities; about 89% of those that existed
then have changed since) and, for the counts, at a recent one (`pit_recent_*`:
the 99th percentile, so 1% of the model's entities have changed since),
`GetAsAt`, version metadata, version by transaction,
update/create/delete transactions with their commit stamp and unique claims,
the scheduler's `ClaimDue` and `Query` pages, and search-job result pages.

A pgx tracer on the session's pool records the SQL and arguments the plugin
sends, so every statement is the plugin's own, including dynamically built
SQL. For each entry:

- **Method time**: wall time of the call, warm, median of the repetitions,
  measured twice. PostgreSQL plans a prepared statement for its arguments (a
  custom plan) the first five times a connection runs it; from then on it runs
  one generic plan, unless it estimates that to cost more. The two can differ
  much, so an entry is timed for its **first calls**, from the third on (two
  unrecorded calls precede them) and with custom plans forced, and for its **settled calls**, after five
  unrecorded calls, with the plans the server chooses. Each timing starts on a
  fresh connection, so an entry's plans do not depend on the entries before
  it. The settled calls are always timed second, on buffers the first ones
  have warmed, so a small gain over the first calls is not a gain of the plan.
  The report says which kind of plan the settled calls ran, counted in
  `pg_prepared_statements`; it is blank for `sched_claim_due`, which runs on
  the scheduler's own connections. An entry with a failed call is marked
  FAILED in the report and has no timings (they would be the error path's),
  and the run fails after writing the report.
- **Arguments.** The entity and the customer the entries ask for are picked by
  rank among the entities live when the run starts. The write entries change
  that set, so a later run on a kept dataset, like a run on another dataset,
  can ask for another customer, and its customer searches return another number
  of rows.
- **Per statement**: `PREPARE`, then `EXPLAIN (ANALYZE, BUFFERS, SERIALIZE
  BINARY) EXECUTE` with the captured arguments under `plan_cache_mode` forced
  to custom and to generic. `SERIALIZE BINARY` converts every result row as
  for the wire, so returned documents are fetched from TOAST: without it
  `EXPLAIN ANALYZE` discards rows unread and leaves out the 2–10 KB TOAST
  reads. One timed execution gives the plan, its shared buffers hit/read,
  and the serialization's time, buffers and output volume; the medians of
  execution and planning time come from the repetitions, run with `TIMING
  OFF` (per-node clock reads inflate row-heavy plans). The execution time
  includes serialization. Each execution runs in a savepoint that is rolled
  back. The pgx-measured time of the statement inside the real call is
  reported next to it. The statements a commit sends in one round trip are
  timed as their results arrive, so the first of them carries the round trip.
- **Writes** are replayed after their transaction committed. Each statement
  runs after the statements its call ran before it (inside the same
  savepoint), so it meets the rows its transaction had written by then. A
  create is replayed as a create: its entity id, transaction id and
  unique-key value are replaced by fresh ones. An update or a delete targets
  the entity the call changed: its version insert meets the committed row
  and cannot run (the plan is shown without ANALYZE, and so is that of its
  period insert; the later statements run
  without it, the committed row standing in), and its submit-time insert
  takes the ON CONFLICT arm the call did not. A delete's replay meets the
  entity already deleted. The report marks a plan `use client ms` when its
  replay failed, took an ON CONFLICT arm the call did not (an update's
  entities upsert takes it in the call too and is not marked), or belongs to
  a delete.
- **Cold**: after a container restart (empty `shared_buffers`), one timed
  custom execution of each statement. The Docker VM's page cache survives a
  restart unless `CYODA_PERF_DROP_CACHES=1`; the report says which.

## Candidate layouts

`CYODA_PERF_OVERLAYS` names SQL files applied after the migrations, one layout
each; the catalog runs on `current` first and then on each overlay, side by
side in one report. Layouts are measured one after the other, so caches and
background work differ between them: the entries an overlay cannot affect show
the run's noise floor, and plan shape and buffer counts compare more reliably
than milliseconds. An overlay `x.sql` with an `x.down.sql` next to it is
reverted after its layout; one without stays applied.

`overlays/documented-indexes.sql` creates operator indexes over the fields the
catalog's conditions read, each on `entities` with the shipped
prefix `(tenant_id, model_name, model_version, ...)`, no predicate, and the
expression the plugin's SQL reads: `((doc->'customer'->>'id') COLLATE "C")`,
`cyoda_jsonb_numeric(doc->'priority')`, and
`cyoda_date_key(doc->'dueDate', 'LOCAL_DATE')` both ascending and
`DESC NULLS LAST`. No search reads an index in the order of its sort: the
sorted entries show an index that serves the condition, with the matches sorted
above it. Its `.down.sql` drops them:

```sh
CYODA_PERF_OVERLAYS=overlays/documented-indexes.sql go test -tags perf -run '^TestPerf$' -count=1 -timeout 0 -v .
```

## Output

`results.json` holds everything: the build (the commit `git` reports for the
work tree, and whether it had uncommitted changes; left out where `git`
cannot tell), dataset parameters, sizes and shape-check result, settings,
and per layout, tenant, entry and statement the timings,
buffers, plan summaries and full plans, and the number of other containers
running on the Docker host when the measurement started (work that competes
with it; a quiet machine has none). `report.md` is the readable summary
(tier, layout, scenario, statement, plan mode, median ms, buffers, plan).
`summary.md` is the short form `scripts/perf.sh` prints: the run's metadata
(build, scenario,
tier, repetitions, cold mode, other containers, server version, dataset,
shape check, layouts) and each entry's method time per layout, first calls and
settled calls, median and min-max, with the settled calls' plan kind, each
overlay's ratio to the first layout and FAILED for a failed entry; it ends with the paths of `report.md` and `results.json`. All
three are written to a new, private run directory under `CYODA_PERF_OUT`,
created when the run starts, so a second run with the same id (same
scenario and tier, started in the same second) fails before any work. The
default lies in the user's cache directory, which the system may clear: set
`CYODA_PERF_OUT` to keep results elsewhere.

## Limits

- The tiers stop at 75,000 entities per model (see Tiers): plan choices,
  statistics sampling, B-tree depth and size-dependent costs of much larger
  installations are outside what the harness measures.
- The generated tables carry no update bloat: every row is inserted once, in
  stamp order, then vacuumed, while a long-running database has the dead
  tuples, page splits and free space of its updates and deletes. Heap and
  index sizes, and the pages a scan visits, are those of a freshly loaded
  table.
- `sm_audit_events` is not generated: the commit stamp's audit update runs
  against an empty table.
- `submit_times` holds only the harness's own commits: the history ends an hour
  before generation, beyond the table's one-hour retention.
- `consistency_tenant_keys` gets a tenant's row at the tenant's first commit
  through the plugin, which is the run's first measured write.
- Write entries change the dataset slightly on every run (a few updated,
  created and deleted entities per repetition).
