---
paths:
  - "**/*.go"
---
# Race Detector Discipline

`go test -race` is not a local gate. CI's `race` job runs `make race` on every PR
push; that is the race check. Do not run it locally as well. When to run which
tests is CLAUDE.md Gate 5; this file adds what is special about `-race`.

Use `make race` (defined in `Makefile`) when you do run it, so local and CI run
exactly the same scope.

## Rules

- **During iteration** (subagent dispatch, single-task verification, between commits):
  use a scoped run like `go test ./internal/foo/...`, or `make test` (unit +
  cross-backend parity) when the change reaches across packages. No `-race`.
  Do NOT reach for `go test -short ./...`: it reports `ok` for the parity
  suites and `internal/e2e` while running none of them, so its green means
  less than it appears to. See `scripts/testreport`.
- **Before and after a push**, to a PR or to a release branch: let CI's `race`
  job run. Reproduce a race it reports with `-race` on the package concerned;
  `make race` only if the race shows nowhere else, or once at the end of a
  change that no CI run follows.
- **If a race-related bug is suspected**: run `-race` on the specific package
  while debugging, then drop it once the fix lands.
- **If you touch `internal/e2e`** and want race coverage on the change:
  `go test -race -run 'TestFoo' ./internal/e2e/` with the tests you changed.
  Don't add E2E to the `make race` scope — see "Scope" below.

## Scope

`make race` runs `go test -race -timeout=15m` over every package **except**
`internal/e2e` (the full HTTP-stack E2E suite). Excluded because race
instrumentation pushes that single package past Go's default 10m per-package
timeout, and the production code paths it covers (engine cascade, cluster
dispatch, store mutexes, model caches) are also exercised by the
workflow / cluster / plugin unit tests — which retain race coverage. The
unique-coverage loss is the narrow class of races reachable only through HTTP
ordering between concurrent inbound requests, and no current E2E test fans
out parallel clients to trigger them.

`internal/e2e/openapivalidator` (a middleware library) is kept in scope — only
the top-level `internal/e2e` test driver is excluded.

If you write a `TestConcurrent*`-style E2E test that genuinely needs race
coverage, prefer reshaping it into a domain-package unit test that calls the
production code directly (faster, narrower, gets race coverage from
`make race` automatically). Extending the carve-out should be the last resort.

## Why

`-race` instrumentation makes tests 2-10x slower per the documented overhead.
Running it at every step burns wall-clock time without finding new bugs —
races that exist after a small change were almost certainly there before. The
run CI makes on every PR push catches what matters.
