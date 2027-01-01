# SQLite plugin: the exact numeric option

A manual benchmark of one design option: whether the SQLite plugin's numeric
conditions should call an exact Go comparison function instead of rendering a
REAL-domain superset that Go re-checks.

**It is never part of CI or of any automated test run.** `bench_test.go`
carries `//go:build perf`, so `go build`, `go vet`, `go test`, `make test`,
`make test-full`, `make race` and every CI job leave it out. It runs only by
hand.

## The question

SQLite compares numbers over `json_extract` values in binary64, so no such
comparison is exact for every storable number. The plugin renders every
numeric condition as a range in the REAL domain, widened by two binary64 steps
on each side, with a literal of more than 1,000 characters always a candidate.
The condition selects a superset; the kernel re-checks each candidate in Go,
and a grouped aggregate with such a condition is declined
(`spi.ErrAggregationNotPushdownable`), so the engine iterates the condition and
tallies in Go.

The option: a deterministic Go function registered on every connection,
`cyoda_number_cmp(data -> '$.p', operand, type)`, compares the stored literal
(which `->` returns verbatim) with the operand by the kernel's `spi.Decimal`,
after the type's admission (`spi.AdmitsNumeric`). The condition is then exact:
no re-check, and a grouped aggregate runs as one `GROUP BY`. The cost is a
call from SQLite into Go and a decimal parse for every row the condition tests.

It is adopted only if the conditioned aggregate and the iteration gain and the
plain search does not regress beyond noise.

## Running it

From `plugins/sqlite`:

```sh
go test -tags perf -run '^TestNumericOption$' -count=1 -timeout 0 -v ./perf/
```

`-count=1` is required: without it go test may replay a cached result of an
earlier run as if this one had measured, and the test refuses to run.

| variable | default | meaning |
|---|---|---|
| `CYODA_SQLITE_PERF_ENTITIES` | `75000` | entities in the one model |
| `CYODA_SQLITE_PERF_REPS` | `7` | timed repetitions per arm, after one priming call |
| `CYODA_SQLITE_PERF_DIR` | a test temporary directory | where the database file is written; it is removed at the end |

The data is 75,000 entities of one model, written through the plugin's entity
store in batches of 1,000, one version each, then `ANALYZE`. Each document is
2-10 KB of JSON (2048 + 8192·u² bytes, as the PostgreSQL harness sizes them,
incompressible filler) with an `amount` of two decimals in [0, 10000), a
`priority` in 1..5 and one of 20 `region`s. 75,000 is the largest tier of the
PostgreSQL harness (75,000 entities per model): the performance work stays at
local tiers, so the benchmark does not use the 1,000,000 entities the design
first named.

## What it measures

Three operations:

- `search_amount_range`: `Search` with `amount BETWEEN_INCLUSIVE [5000, 5100]`
  (about 1% of the entities), limit 1,000;
- `iterate_priority_gte_4`: `Iterate` with `priority >= 4` (about 40%),
  drained;
- `stats_region_sum_amount_priority_gte_4`: the grouped aggregate, group by
  region, sum of amount, with `priority >= 4`.

Each three ways:

- **plugin**: the plugin's own methods, as they are. For the aggregate, the
  plugin declines and the benchmark iterates the condition and tallies in Go,
  as the engine's streaming tally does;
- **exact function**: the plugin's statement (current-state full rows in
  entity id order, or the grouped statement with the plugin's group key and
  SUM) with the condition rendered by `cyoda_number_cmp` alone, no re-check,
  run on a connection that registers the function;
- **superset AND exact function**: the same, with the plugin's superset range
  kept in front of the function, so an index on the REAL value can serve it
  and the function runs only on candidates.

The stand-in renders a BETWEEN as two calls of the function, one per bound,
so the function-alone search reads and parses the stored number twice for
every row. A one-call range form would roughly halve that, which would narrow
the search comparison without an index (296-299 against 230-240 ms) in the
option's favour; it cannot change the comparison with the indexes, where no
index serves the function and the superset arm calls it only on the ~800
candidates.

Each in two layouts: no operator index, then the operator indexes for numeric
conditions in their documented form: on `entities`, the shipped prefix
`(tenant_id, model_name, model_version, ...)`, then
`CAST(json_extract(data, '$.p') AS REAL)` and, in a second index,
`length(data -> '$.p')`, each with `WHERE deleted = 0`, for `amount` and for
`priority`, followed by `ANALYZE`.

Before timing, every arm is called once and its answer compared with the
plugin's (the same entity ids; the same buckets, counts exact, sums within
1e-6 relative); a difference fails the run. The arms then alternate within
each repetition, so load on the machine falls on all of them alike. The report
is min, median and max wall time per arm. A difference counts as real only
when one arm's max is below the other's min by more than 1 ms.

The hand-written statements copy the plugin's shapes (`searcher.go`
`currentRowsQuery`, `grouped_stats.go` `groupedAggregateQuery` and
`aggregateExprToSQL`, `query_planner.go` `numberWithin`); the plugin arm runs
the plugin's own code. A change to those shapes is a reason to re-read the
statements here before trusting a new run.

## Results

Two runs, 75,000 entities, average document 4,787 bytes, file 833 MiB, 7
repetitions, SQLite 3.54.1, on a loaded machine (18 containers of other
projects running, load average 10-20). Wall time in ms; each cell is min /
median / max of run 1, then of run 2:

| layout | operation | plugin (superset + re-check) | exact function | superset AND exact function |
|---|---|---|---|---|
| no operator index | search, amount range (797 matches) | 215 / 240 / 823 ; 225 / 230 / 756 | 279 / 299 / 421 ; 291 / 296 / 660 | 212 / 225 / 649 ; 222 / 229 / 733 |
| no operator index | iterate, priority >= 4 (29,932) | 329 / 340 / 359 ; 348 / 355 / 829 | 276 / 283 / 292 ; 295 / 303 / 354 | 301 / 312 / 323 ; 316 / 348 / 1420 |
| no operator index | grouped aggregate, priority >= 4 | 576 / 619 / 988 ; 601 / 714 / 1846 | 567 / 647 / 1243 ; 577 / 718 / 1653 | 583 / 625 / 1745 ; 619 / 632 / 969 |
| documented numeric indexes | search, amount range | 6.7 / 7.5 / 8.6 ; 7.2 / 8.2 / 8.5 | 277 / 285 / 319 ; 296 / 299 / 590 | 16.8 / 17.2 / 19.0 ; 18.1 / 22.8 / 27.2 |
| documented numeric indexes | iterate, priority >= 4 | 325 / 341 / 368 ; 346 / 359 / 404 | 278 / 285 / 299 ; 291 / 301 / 1499 | 300 / 314 / 330 ; 319 / 336 / 1436 |
| documented numeric indexes | grouped aggregate, priority >= 4 | 581 / 894 / 1765 ; 586 / 603 / 1475 | 553 / 634 / 1060 ; 577 / 592 / 1215 | 474 / 614 / 1440 ; 489 / 498 / 844 |

Every arm returned the plugin's answer in both runs.

- **Iteration:** the exact function gains about 55 ms (16%) over the plugin;
  without an index its max is below the plugin's min in run 1 (292 vs 329) and
  its median is lower in both runs. Behind the superset range the gain is
  smaller, and beyond noise only in run 1 without an index.
- **Grouped aggregate:** no gain beyond noise; inconclusive at this load.
  Without an index the ranges overlap and the medians differ by less than 5%.
  With the indexes the superset-and-function arm has a lower floor in both
  runs, min 474 / 489 ms against the plugin's 581 / 586 (about 17% lower;
  medians 614 / 498 against 894 / 603), but the ranges overlap (max 1,440 /
  844 against 1,765 / 1,475). Grouping in SQL still calls the group key and
  reads `amount` through JSON for every matching row, which is the work the
  Go tally does.
- **Search:** without an index the exact function alone is slower (median
  296-299 against 230-240; not beyond the plugin's max, which one slow
  repetition sets). With the documented indexes it regresses beyond noise:
  the function cannot use an index, so the search reads every entity (277-590
  ms against 7-9 ms); kept behind the superset range, which the index serves,
  it still costs more than double (17-27 ms against 7-9 ms) because it parses
  every candidate in Go where the plugin re-checks the same candidates after
  reading them.

The option is not adopted: the plain search regresses beyond noise, which
alone fails the adoption rule, and the aggregate shows no gain beyond noise. D9 stands: SQLite numeric conditions stay a REAL-domain superset
with the re-check in Go, and the plugin registers no comparison function.
