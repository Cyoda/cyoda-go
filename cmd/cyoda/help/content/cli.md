---
topic: cli
title: "cyoda CLI — subcommand reference"
stability: stable
see_also:
  - config
  - run
  - quickstart
---

# cli

## NAME

cli — the cyoda command-line interface.

## SYNOPSIS

`cyoda [<subcommand> [<arguments>]]`

## DESCRIPTION

cyoda is a Go binary that embeds the full platform: API server, schema engine, workflow runner, and storage plugins. Invoked with no subcommand, or with `serve`, it starts the server. The server takes no flags: its configuration comes from environment variables only (see `cyoda help config`). Subcommands provide operational affordances — `init` for first-run bootstrap, `health` for readiness probes, `migrate` for schema migrations, `index` for SQLite index statements that need cyoda-go's SQL functions, `token` for signing an admin token offline, `sidecar` for letting a plain web service be a compute node.

Global flags `--help` (or `-h`) and `--version` (or `-v`) are recognized in place of a subcommand. `-h` or `--help` after a subcommand prints that subcommand's help and exits `0`: `init`, `migrate`, `index` and `token` print their flag usage; `serve`, `health`, `sidecar` and `help` print their help topic when `-h` or `--help` is the only argument after them.

An argument cyoda does not recognise is an error: an unknown subcommand or flag (the server has no flags), or an argument given to a subcommand or global flag that takes none. cyoda then prints `cyoda: unknown command "<arg>"` (or the matching message for a flag or an extra argument) and the usage summary to stderr, and exits `2` without loading any configuration or starting a server.

A command that fails with an internal error on the goroutine that runs it, a panic included, exits `1`. A panic on another goroutine, one the command starts (`serve` starts its servers and background tasks on goroutines of their own), that the goroutine does not recover ends the process with Go's status `2` (see `cyoda help cli serve`).

## SUBCOMMANDS

- `cyoda` or `cyoda serve` — start the API server. See `cyoda help cli serve`. Exit codes: `0` clean shutdown after SIGINT/SIGTERM; `1` startup failure (configuration validation, OTel init, port bind, backend connect); `2` an argument after `serve` other than a lone `-h` / `--help`, a hard exit forced by a second signal, or a panic that a goroutine `serve` starts does not recover.
- `cyoda init [--force]` — Write a starter user config enabling sqlite. See `cyoda help cli init`. Exit codes: `0` success or idempotent no-op; `1` I/O error; `2` bad flags or arguments.
- `cyoda health` — Probe `/readyz` on the admin listener. See `cyoda help cli health`. Exit codes: `0` readyz returned 200; `1` connection error, non-200 status, or `CYODA_ADMIN_PORT` is not a port number; `2` any argument other than a lone `-h` / `--help`.
- `cyoda migrate [--timeout <duration>]` — Run schema migrations for the configured backend and exit. See `cyoda help cli migrate`. Exit codes: `0` success or no-op (memory/sqlite); `1` runtime error (bad config, DB unreachable, migration failure, timeout); `2` bad flags or arguments.
- `cyoda index [--timeout <duration>] <statement>` — Run one SQLite index statement (`CREATE [UNIQUE] INDEX`, `DROP INDEX`, `REINDEX`, `ANALYZE`, `VACUUM` without `INTO`, or `PRAGMA integrity_check`) on the configured database file with cyoda-go's SQL functions, while cyoda-go is stopped. See `cyoda help cli index`. Exit codes: `0` the statement ran; `1` runtime error (a backend other than sqlite, no database file, the file in use, a schema of another version or a dirty migration state, the statement's failure, a `PRAGMA integrity_check` report other than `ok`, timeout); `2` bad flags or arguments, or a statement of another kind or followed by a second statement.
- `cyoda token --tenant <tenantId> [--user <userId>] [--roles <r1,r2>] [--ttl <duration>]` — Sign a short-lived admin token with the signing key and print it. See `cyoda help cli token`. Exit codes: `0` token printed; `1` key or configuration error; `2` flag error or unexpected argument.
- `cyoda sidecar` — Take callouts from cyoda and give them to an application as HTTP requests. See `cyoda help cli sidecar`. Exit codes: `0` ended by SIGINT/SIGTERM; `1` configuration error, port bind, or an application that no longer accepts connections; `2` any argument other than a lone `-h` / `--help`.
- `cyoda help [<topic>...] [--format=<fmt>]` — Browse the help topic tree. See `cyoda help cli help`. Exit codes: `0` topic found, or a lone `-h` / `--help`; `1` render failure; `2` unknown topic or action, bad `--format`, or `-h` / `--help` followed by more arguments.

## OPTIONS

- `--help`, `-h` — Print top-level help summary. Exit code: `0`; `2` if any argument follows it.
- `--version`, `-v` — Print the binary's ldflag-injected version, commit SHA, and build date. Exit code: `0`; `2` if any argument follows it.

## CONFIGURATION

All server configuration is via environment variables with the `CYODA_` prefix. Variables can be placed in `.env` files and loaded automatically using profiles. See `cyoda help config` for the full reference.

## EXAMPLES

```
# Start the server with defaults: mock auth, sqlite storage once
# "cyoda init" or the deb/rpm package has written a config, in-memory before
cyoda

# First-run bootstrap then start
cyoda init && cyoda

# Check version of an installed binary
cyoda --version

# Run with profiles: postgres storage + observability
CYODA_PROFILES=postgres,otel cyoda

# Run via docker compose (dev helper)
./scripts/dev/run-docker-dev.sh
```

## SEE ALSO

- config
- run
- quickstart
