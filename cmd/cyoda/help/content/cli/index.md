---
topic: cli.index
title: "cyoda index — run one SQLite index statement"
stability: stable
see_also:
  - crud
  - cli.migrate
  - config
---

# cli.index

## NAME

cli.index — run one statement that creates, drops or maintains an index on the SQLite database file, with cyoda-go's SQL functions, and exit.

## SYNOPSIS

`cyoda index [--timeout <duration>] <statement>`

## DESCRIPTION

The SQLite indexes `cyoda help crud` documents for sorts and date conditions (Index guidance — sqlite) are built over cyoda-go's own SQL functions: `cyoda_string_key`, `cyoda_bool_key`, `cyoda_number_order` and `cyoda_date_key`. Only a connection cyoda-go opens has them. A connection without them cannot create an index over them. Once such an index exists, a connection without them cannot write the indexed table, rebuild the index (`REINDEX`), `ANALYZE` or `VACUUM` the file, or run `PRAGMA integrity_check` on it. `cyoda index` runs one such statement on the configured database file, on a connection with the functions, then exits; writes run through cyoda-go.

It runs exactly one statement of one of these kinds:

- `CREATE [UNIQUE] INDEX` — creates an index.
- `DROP INDEX` — drops an index.
- `REINDEX` — rebuilds indexes.
- `ANALYZE` — gathers the statistics SQLite's planner reads.
- `VACUUM` — rewrites the database file in place. `VACUUM INTO`, which writes a copy elsewhere, is refused.
- `PRAGMA integrity_check` — checks the file and its indexes, and prints the report to stdout.

The statement is one argument. The documented index expressions contain single quotes (`'$.p'`), so in a POSIX shell put the statement in double quotes and write each `$` as `\$`, as the first example below does. Keywords are read in any letter case, after any comments. A semicolon, whitespace and comments may follow the statement. Any other statement, and a second statement after the first, is refused, and nothing runs. Drop only an index you created: the indexes cyoda-go creates are part of its schema.

It loads the same configuration the server does: the env files (see the profile loader in `cyoda help config`), then all `CYODA_*` environment variables. Dispatch is on `CYODA_STORAGE_BACKEND`:

- **sqlite** — Runs the statement on the database file at `CYODA_SQLITE_PATH`.
- **postgres** — Exits 1. The postgres backend's key functions are in the PostgreSQL database, so any PostgreSQL client (for example `psql`) runs index statements there.
- **memory** — Exits 1. The memory backend has no indexes.
- **other** — Exits 1 with "unknown storage backend".

On sqlite, `cyoda index` opens the database file as cyoda-go does, under the same exclusive lock (`<path>.lock`). Stop cyoda-go first: while another cyoda-go process has the file open, `cyoda index` exits 1 with "another cyoda-go instance is using `<path>`; stop it and run cyoda index again". It neither creates a database file nor migrates one. It exits 1 if no file exists at the path, if the file's migration state is dirty or its schema is newer than the binary's (as cyoda-go refuses to start on either), and if the file's schema is older than the binary's: start cyoda-go once with `CYODA_SQLITE_AUTO_MIGRATE=true` (the default), which migrates the file, then run `cyoda index` again.

Its success log records the statement's kind and duration, not the statement.

## OPTIONS

- `--timeout <duration>` — Maximum duration of the run (default: 30 minutes). Accepts Go duration strings: `30s`, `10m`, `2h`, etc. A statement still running at the timeout is interrupted, and the command exits 1.

## ENVIRONMENT VARIABLES

- `CYODA_STORAGE_BACKEND` — Selects the backend (bare default: `memory`; `sqlite` after `cyoda init` has written its user config, or from the system config the deb and rpm packages install).
- `CYODA_SQLITE_PATH` — The database file (see `cyoda help config database`).
- `CYODA_SQLITE_BUSY_TIMEOUT` and `CYODA_SQLITE_CACHE_SIZE` — Apply to the connection as they do to cyoda-go's.

## EXIT CODES

- `0` — The statement ran; for `PRAGMA integrity_check`, the report is `ok`. Also `-h` / `--help` (the usage goes to stderr).
- `1` — Runtime error: a backend other than sqlite, no database file, the file in use, a schema of another version or a dirty migration state, the statement's failure, a `PRAGMA integrity_check` report other than `ok`, the timeout, or an internal error.
- `2` — Flag-parse error, a number of arguments other than one, or a statement of another kind or followed by a second statement.

## EXAMPLES

```
# Stop cyoda-go, then index the numeric field amount for a sort
cyoda index "CREATE INDEX entities_amount_key_idx
  ON entities (tenant_id, model_name, model_version, cyoda_number_order(data -> '\$.amount'))
  WHERE deleted = 0"

# Check the file and its indexes
cyoda index 'PRAGMA integrity_check'

# Rebuild the file, with a longer timeout for a large database
cyoda index --timeout 2h VACUUM
```

## SEE ALSO

- crud
- cli.migrate
- config
