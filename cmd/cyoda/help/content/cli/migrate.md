---
topic: cli.migrate
title: "cyoda migrate — run storage migrations"
stability: stable
see_also:
  - config
  - config.database
  - cli.init
---

# cli.migrate

## NAME

cli.migrate — run schema migrations for the configured storage backend and exit.

## SYNOPSIS

`cyoda migrate [--timeout <duration>]`

## DESCRIPTION

`cyoda migrate` is a short-lived process that applies pending schema migrations for the configured storage backend, then exits cleanly — no admin listener, no background loops, no lingering goroutines.

It loads the same configuration the server does: the env files (system config, user config, `./.env` and the `CYODA_PROFILES` files; see the profile loader in `cyoda help config`), then all `CYODA_*` environment variables with `_FILE` suffix resolution, identically to the main server process. A variable set in the shell wins over the same variable in any env file; a `_FILE` variant from a file still beats the plain variable.

Dispatch is on `CYODA_STORAGE_BACKEND`:

- **memory** — No-op; exits 0. The memory backend has no schema to migrate.
- **sqlite** — No-op; exits 0. SQLite applies migrations lazily on first open; the migrate subcommand is not needed.
- **postgres** — Runs the postgres plugin's embedded migration logic against `CYODA_POSTGRES_URL`. Exits 0 on success, 1 on error.
- **other** — Exits 1 with "unknown storage backend".

The migrate subcommand respects the schema-compatibility contract: it refuses to run if the database schema is newer than the code's embedded maximum version. This prevents a rollback from accidentally downgrading a schema.

The primary consumer is the Helm chart's pre-install and pre-upgrade Job, which runs `cyoda migrate` before starting the server to ensure the schema is up to date.

## OPTIONS

- `--timeout <duration>` — Maximum duration for the migration run (default: 5 minutes). The run stops only between two migrations: one that is running finishes first, so the command can take longer. Do not kill it meanwhile. Accepts Go duration strings: `30s`, `2m`, `10m`, etc.

## ENVIRONMENT VARIABLES

- `CYODA_STORAGE_BACKEND` — Selects the backend to migrate (bare default: `memory`; `sqlite` after `cyoda init` has written its user config, or from the system config the deb and rpm packages install).
- `CYODA_POSTGRES_URL` — PostgreSQL DSN, required when backend is `postgres`. Accepts `CYODA_POSTGRES_URL_FILE` variant.
- `CYODA_POSTGRES_ENTITY_PERIODS` — whether the schema is installed with the period table (default: `true`). Set it to the same value here and on every node. See `cyoda help config database`.

## EXIT CODES

- `0` — Migration succeeded (or was a no-op for memory/sqlite), or `-h` / `--help` (the usage goes to stderr).
- `1` — Runtime error: bad config, database unreachable, migration failure, timeout, or an internal error.
- `2` — Flag-parse error, or an argument `migrate` does not take. No configuration is read.

## EXAMPLES

```
# Migrate postgres schema (reads CYODA_POSTGRES_URL from environment)
CYODA_STORAGE_BACKEND=postgres \
  CYODA_POSTGRES_URL="postgres://user:pass@localhost/cyoda" \
  cyoda migrate

# Migrate with a custom timeout
CYODA_STORAGE_BACKEND=postgres \
  CYODA_POSTGRES_URL="postgres://user:pass@localhost/cyoda" \
  cyoda migrate --timeout 2m

# No-op — memory or sqlite backend
cyoda migrate
```

## UPGRADING A POSTGRESQL DATABASE FROM V0.9.X OR EARLIER

1. Choose the value of `CYODA_POSTGRES_ENTITY_PERIODS` (see `cyoda help config database`). The upgrade fixes it.
2. Stop every node. A node of the earlier version must not run while the database is migrated, or against the upgraded database.
3. Back up the database. The earlier version cannot start on an upgraded database, also when a later migration of the same run fails.
4. Run `cyoda migrate`, or start one node with `CYODA_POSTGRES_AUTO_MIGRATE=true`.
5. Start the nodes of the new version.

## POSTGRESQL INSTALLATION ERRORS

**`the period table needs the extension btree_gist, which could not be installed`** — the role that migrates may not create the extension, or the server does not have it. Migrations have not started, so nothing has to be repaired. Do one of these, then run again:

- have an administrator run `CREATE EXTENSION btree_gist` in this database, or grant the role `CREATE` on the database;
- set `CYODA_POSTGRES_ENTITY_PERIODS=false`, here and on every node, to install without the period table.

**`CYODA_POSTGRES_ENTITY_PERIODS=true, but this database was installed without the period table`**, or the reverse — the setting differs from the mode the database was installed in. The error names the value to set, on every node. To get the other mode, install a new database.

**`N model(s) have a unique key from before v0.10.0: this database cannot be upgraded and was not changed`** — v0.9.x saved unique keys without the date types of their fields, and compared dates in them as text. They are not converted. The refusal comes before the first change: the schema version is as it was, not dirty, and the earlier version still runs on the database. To use the new version, follow MOVING TO A NEW DATABASE. SQLite refuses such a file in the same words when a node with automatic migration opens it.

**`N entities hold history from before v0.9.0: this database cannot answer a read at an instant and must be created anew`** — the database holds entity versions that v0.8.x wrote with dates that do not follow the order of the versions. There is no repair: create a new database, or restore the backup and keep running the earlier version.

The refusal leaves the database marked dirty at version 28, and later runs report only `database migration state is dirty at version 28`. Other failures leave the same mark: a full disk, a lock timeout, a run that was killed. So look for the refusal in the log of the **first** failed run. If it is not there, recover as described under RECOVERING FROM A DIRTY MIGRATION STATE, with every node stopped: migration 28 leaves nothing to undo, so reset the version to 27 and run again. That run succeeds, or shows what is wrong. If it reports that `idx_entities_model_modified` already exists, PostgreSQL completed migration 28 after the first run was killed: set the version to 28 with `dirty = false`, and run again.

A run that fails or is killed during migration 29, which creates the period table, leaves the database marked dirty at version 29. With every node stopped, reset the version to 28 and run again; do not set it to 29 at once. PostgreSQL applies migration 29 completely or not at all, so there is nothing to undo. The run succeeds, or shows what is wrong. If it reports that the function `cyoda_model_key` already exists, PostgreSQL may have completed migration 29 after the first run was killed. Check that the table is there:

```sql
SELECT to_regclass('entity_periods');
```

Only if this returns `entity_periods`, set the version to 29 with `dirty = false`, and run again. If it returns NULL, migration 29 is not complete: do not set the version to 29.

**A run that was killed during migrations 19 to 27** leaves the database marked dirty at that version N. PostgreSQL applies each of them completely or not at all, and it can complete one after the run was killed. With every node stopped, wait until no statement of the migration is running (`SELECT pid, state, query FROM pg_stat_activity WHERE datname = current_database();`). Then find out whether migration N is complete:

- N is 19: it is complete if this returns a row:

```sql
SELECT 1 FROM information_schema.columns
 WHERE table_schema = current_schema() AND table_name = 'entities' AND column_name = 'state';
```

- N is 20 to 27: reset the version to N-1 and run again. If the run reports that something the migration creates already exists, or that something it drops does not exist, migration N was complete.

If it is complete, set the version to N with `dirty = false`, and run again. If it is not, set it to N-1 and run again. Do not repair rows after a run that was killed: on a converted database migration 19 reports `hold a document without a _meta block` for good data.

## CHECKING STORED CRITERIA

Version 0.10.0 decides conditions by type, and neither the migration nor a workflow import checks the operands on data fields. So go through the criteria of every stored workflow, pre-checks of `function` conditions included, before the upgrade.

These are refused when the criterion is evaluated. The save fails with `400 WORKFLOW_FAILED`, and a scheduled transition can fail for good:

- **an operand that is not the JSON type of its field**: `"5"` on a number, `"true"` on a boolean, `7` on text, or a number or boolean with a text operator (`CONTAINS 7`);
- **a date or time not written in the format of a type its field declares**, whether shorter or longer: `"2024"` or `"2024-01-01"` on `creationDate`, `lastUpdateTime` or a `ZONED_DATE_TIME` field, a date-time on a `LOCAL_DATE`, `YEAR`, `YEAR_MONTH` or `LOCAL_TIME` field, a date-time with an offset on a `LOCAL_DATE_TIME` field;
- **a range whose two bounds have no type in common** on the field;
- **a text or ordering operator on `id` or `transactionId`**, such as `STARTS_WITH` or `GREATER_THAN`, or an operand there that is not a UUID.

These give another result **without an error**:

- **a field that declares several types**, such as `INTEGER` and `STRING`, or `LOCAL_DATE` and `STRING`. An operand matches only stored values of its own type: `EQUALS "7"` no longer matches the number `7`, `EQUALS 7` no longer matches the text `"7"`, and `STARTS_WITH "2024"` no longer matches a date. A negative operator, such as `NOT_EQUAL` or `NOT_CONTAINS`, matches those values instead;
- **`transitionForLatestSave`** (alias `previousTransition`). It is the transition of the version the request started from, no longer the one the request names. On a create it is absent: `IS_NULL` matches it, and `NOT_EQUAL "X"` does not;
- **dates and times that differ by less than a millisecond**. They are compared to the nanosecond, so `EQUALS` no longer matches them.

To find the refused ones, send each condition without its `function` parts as a direct search for the model (`cyoda help search`) to a server of the new version that has the same model. It applies the same checks and answers `400` with the reason. The second list needs reading.

If a criterion needs a correction, keep clients away during the upgrade and start every node with `CYODA_SCHEDULER_ENABLED=false`. Otherwise scheduled transitions that fell due during the upgrade run on the old criteria at once. Import the corrected workflows, then restart the nodes with the scheduler on and let clients write again.

## MOVING TO A NEW DATABASE

For a database from v0.9.x that the new version refuses. Nothing is converted, and the new version cannot open the old database, so take out everything you need with the version that wrote it.

1. With the earlier version running on the old database, export the workflows of every model (`GET /api/model/{entityName}/{modelVersion}/workflow/export`), and read out the entities and messages you want to keep. Note each model's unique keys, which its export carries (`GET /api/model/export/SIMPLE_VIEW/{entityName}/{modelVersion}`), and its change level, which no API returns. Read the levels from the database; an empty value means that none was set:

```sql
-- PostgreSQL
SELECT tenant_id, model_name, model_version, doc->>'changeLevel' FROM models;
-- SQLite
SELECT tenant_id, model_name, model_version, json_extract(doc, '$.changeLevel') FROM models;
```

2. Correct the exported workflows. An export by v0.9.x leaves out `"attachEntity": false` of a processor, and an import reads a missing value as `true`: add it where it was set. Correct the criteria as CHECKING STORED CRITERIA says.
3. Start the new version on an empty database. Create the M2M clients, signing key pairs and trusted keys again: they are in the old database only.
4. For each model: import it from sample data, set its change level and its unique keys, and lock it.
5. Import the workflows **before** you load any entity. An export cannot be posted back unchanged: see *Re-importing an export* in `cyoda help workflows`. Without a workflow, an entity runs the built-in default workflow: the write succeeds, with only a `Cyoda-Warning` header and a line in the log.
6. Load the entities. Each one is created anew: it gets a new id, starts in the initial state of its workflow and has no earlier history. Automated transitions and their processors run again, so an effect outside cyoda, such as a message sent, can repeat.

## ADDING AN INDEX MIGRATION

An index on a table that already holds data must be built with `CREATE INDEX CONCURRENTLY`, alone in its own migration file. A plain `CREATE INDEX` takes a lock that conflicts with every insert, update and delete on that table for the whole build.

`CONCURRENTLY` must be the file's only statement. The migration driver sends a file as a single simple query, and PostgreSQL wraps a multi-statement simple query in an implicit transaction — inside which `CONCURRENTLY` cannot run.

An index created in the same migration as its own table needs no `CONCURRENTLY`: that table is empty and no writer can reach it yet.

**In this project every index added to a populated table has taken a documented exception to that rule**, because `CONCURRENTLY` deterministically deadlocks cyoda's concurrent multi-node boot: the migration driver holds one session-level advisory lock for a migrator's entire run, and `CONCURRENTLY`'s multi-phase build waits on every other backend's in-flight statement — including a second node's migrator merely blocked on that same advisory lock. That is a genuine lock cycle, reproduced deterministically, and two nodes racing to auto-migrate is the primary deployment shape. A plain `CREATE INDEX` is used instead, at the cost of blocking writers to that table for the build. The exception is not automatic: a static guard over the migration files rejects a plain `CREATE INDEX` on a pre-existing table unless the file is listed explicitly, and each listing carries its own lock-profile reasoning rather than citing precedent. Derive the lock profile for the migration you are writing, write it down, then add the entry.

## SQLITE HISTORY REFUSAL

**`entities hold history from before v0.9.0: this database cannot answer a read at an instant and must be created anew`** — the database holds entity versions whose numbers or dates do not follow each other, as v0.8.x could write them. There is no repair: start with a new database file, or keep running the earlier version on a backup of the file from before the upgrade.

The refusal changes no data and leaves the database marked dirty at version 18. Later runs report only `database migration state is dirty at version 18`, so look for the refusal in the log of the first failed run.

## SQLITE RUN KILLED DURING MIGRATIONS 15 TO 18

A node that is killed during migrations 15 to 18 leaves the file marked dirty at that version N. SQLite applies each of them completely or not at all, so there is nothing to undo, and it can have completed one before the node was killed. Reset the version to N-1 and start the node again. If that start reports one of these, migration N was complete:

- N is 15: `no such column: meta`
- N is 18: `index idx_entities_model_changed already exists`

Then set the version to N with `dirty = false`, and start the node again. Migrations 16 and 17 can run a second time.

## RECOVERING FROM A DIRTY MIGRATION STATE

A migration that dies partway leaves the schema half-applied and the migration state marked dirty. Startup then refuses with `database migration state is dirty at version N`, on both PostgreSQL and SQLite.

A migration that refused the stored data fails again on every run until the data is dealt with, so read the error of the first failed run (for PostgreSQL versions 28 and 29, see POSTGRESQL INSTALLATION ERRORS; for SQLite versions 15 to 18, see SQLITE HISTORY REFUSAL and SQLITE RUN KILLED DURING MIGRATIONS 15 TO 18). Otherwise recovery is three steps: undo what the failed migration left behind, point the recorded version back at the last good migration, re-run.

**1. Undo the partial work.** On PostgreSQL the usual cause is a `CREATE INDEX CONCURRENTLY` that failed, which leaves an INVALID index behind. Find it and drop it — concurrently, so live traffic is unaffected:

```sql
SELECT indexrelid::regclass AS index_name FROM pg_index WHERE NOT indisvalid;
DROP INDEX CONCURRENTLY <index_name>;
```

Anything else — a partly-created table, a column added but not backfilled — has to be reversed by hand against the failed migration's SQL.

**2. Reset the recorded version.** There is no `cyoda migrate` subcommand for this. Do it in SQL, with no server and no `cyoda migrate` running against the database:

```sql
UPDATE schema_migrations SET version = <N-1>, dirty = false;
```

If N is 1, delete the row instead — nothing has been applied:

```sql
DELETE FROM schema_migrations;
```

**3. Re-run.** `cyoda migrate` on PostgreSQL; on SQLite, restart the node, which applies migrations at open.

Never edit `schema_migrations` while a node may be migrating. If the flag appeared during a rolling upgrade, confirm no peer is mid-migration first — a node that finishes migrating clears the flag itself.

## SEE ALSO

- config
- config.database
- cli.init
