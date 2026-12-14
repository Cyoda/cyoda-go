# Search Pushdown Correctness — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A search on PostgreSQL and SQLite returns exactly the rows the kernel matches — the row-losing bugs are fixed, each with its own regression test — a quoted operand on a number field is refused, and a plan proven exact skips the Go re-check.

**Architecture:** The split of a filter into pushed SQL and Go re-check moves from the two plugins into the SPI, once. Each plugin keeps only a leaf classifier and a leaf renderer, and renders the kernel's own expansion of the operand instead of the raw operand. One exported corpus in `spitest` compares pushed SQL, full search and kernel on every backend; it replaces the per-plugin copies.

**Tech Stack:** Go 1.27.4, cyoda-go-spi, PostgreSQL 18 (pgx v5, golang-migrate), SQLite 3.54.1 (ncruces/go-sqlite3), `spitest`, `e2e/parity`, `internal/e2e`.

**Spec:** `docs/superpowers/specs/2026-12-08-442-exact-pushdown-design.md`. This plan covers §4.1–4.3, §4.5, the corpus half of §4.6, §5 (with the refusal of §5.7), §8 and the matching rows of §10 and §11. The unique-key lookup (§4.4, §6) and operator indexes with their measurements (§7, §9) are separate plans that build on this one.

## Global Constraints

- **Never under-select.** A pushed predicate may return too many rows, never too few. A leaf is EXACT only where spec §5 proves it and the corpus checks it.
- SQL is rendered from the kernel's expansion (`spi.LeafView`), never from `Filter.Value` / `Filter.Values`.
- One new refusal only: a quoted operand on a number or boolean field, `400 CONDITION_TYPE_MISMATCH` (spec §5.7). No other rejection, error code, status or API shape changes. An operand beyond PostgreSQL `numeric` never becomes a 500.
- Numeric bounds in SQL come from `spi.NumericAdmissionOf`; no bound is retyped in a plugin, and none is written as `abs(v) <= max`.
- PostgreSQL limits given to `spi.LimitNumericCondition`: 131072 digits before the point, 16383 after.
- SQLite numeric margin K = 2 binary64 steps; long-literal guard `length(data -> '$.p') > 1000`.
- Every string comparison on a PostgreSQL data field carries `COLLATE "C"`. EQUALS on a meta column carries the collation of its shipped index (`entity_id`: `"C"`; `state`: none).
- PostgreSQL `doc` placement is unchanged here: expressions read `doc`, and `readsDocument` stays (the index plan replaces both).
- No issue numbers, task numbers or bug history in code, comments, errors or help.
- A test is removed only in the commit whose body names the corpus case or table row that replaces it.
- No performance claim in the PR; the harness work measures later.
- SPI: no tag; PR into SPI `main`; cyoda-go pseudo-pins; the `go.work` `use` line for the SPI is never committed.

## Test-running policy

| Tier | Command | When |
|---|---|---|
| T0 — one test | `go test ./plugins/<p> -run '^TestName$' -v` (SPI: `go test . -run …`) | every RED and GREEN step |
| T1 — one module | `cd plugins/<p> && go test ./... > <scratchpad>/<task>-t1.log 2>&1` (SPI: `go test ./...`) | once at the end of a task that changes it |
| T2 — named parity scenarios | `go test -count=1 ./e2e/parity/<backend> -run '^TestParity$/^(A\|B)$' -v` | Task 7, all three backends |
| T3 — `make test` | `make test > <scratchpad>/<task>-t3.log 2>&1` | once, Task 9, before the PR |
| `internal/e2e` | `go test -timeout 30m ./internal/e2e -run '^(TestA\|TestB)$' -v` | only Task 7's new tests |
| T4 — CI | push to the PR | the full suite; never `make test-full` / `make race` locally |

Rules: T1/T3 logs go to a file and are read from the file. Never two T1/T3 runs at once. A selector that matches nothing prints `ok … [no tests to run]`: confirm `--- PASS: <name>`. Reviewers run no suites. A T3 failure outside the touched area is compared with the release base before it is called pre-existing.

## Review Focus

1. **A quoted number hidden inside a larger condition** — in a NOT, an `array` clause, or as one bound of a BETWEEN: refused like a plain one, and nothing is deleted by a conditional delete that carries it. Task 6 (`TestValidateConditionTypes_QuotedOperand`), Task 7 (`TestQuotedNumber_RefusedOnEverySurface`).
2. **Nested, positional and digit-named paths** — `$.a.b`, `$.tags[0]`, `$.obj.0` with a numeric operand: rendered as jsonb accessors, same rows as the kernel. Task 2 corpus paths.
3. **Search inside a transaction and at a point in time** — the new SQL runs over the transaction overlay and the version table: same rows as outside. Task 2 corpus modes.
4. **A limit equal to the number of matches** — an exact plan now pushes `LIMIT limit+1`: limit = matches succeeds, limit = matches − 1 is refused, for an exact and for a re-checked filter. Task 2 corpus, `limit` cases.
5. **Grouped statistics with a numeric condition over values beyond float64** — native `GROUP BY` now runs: same buckets, counts and aggregates on every backend. Task 7 (`GroupedStats_NumericCondition`).

## Streams

- **A (SPI):** Tasks 1, 2 — first.
- **B (SQLite):** Task 3. **C (PostgreSQL):** Tasks 4, 5. Disjoint directories; may run in parallel worktrees branched after Task 2's pin. Merge C and D into B's branch before Task 7.
- **D:** Task 6 (root module only; independent of A–C, may run at any time).
- **E:** Tasks 7, 8, 9, after B, C and D are merged.

SPI work happens in a worktree of `../cyoda-go-spi` on branch `feat/pushdown-plan` from `main` a34a66a.

---

### Task 1: SPI — one pushdown split, admission as data, operand limits

**Files (cyoda-go-spi):**
- Create: `pushdown.go`, `pushdown_test.go`, `numeric_limits.go`, `numeric_limits_test.go`
- Modify: `numeric_admit.go`, `numeric_admit_test.go`, `decimal.go` (add `ExponentString`), `decimal_test.go`
- Modify comments: `doc.go:120-123`, `condition_filter.go:77-80`, `:544-546`, `:578-579`, `search_store.go:110-112`

**Interfaces — Produces:**

```go
// pushdown.go
type LeafClass int
const (
	LeafResidual LeafClass = iota // not pushed
	LeafSuperset                  // pushed; the kernel re-checks
	LeafExact                     // pushed; SQL selects exactly the kernel's matches
)

type LeafKind int
const (
	LeafUnary LeafKind = iota
	LeafStringOp
	LeafCompare
	LeafBetween
)

type LeafView struct {
	Kind   LeafKind
	Op     FilterOp
	Source FieldSource
	Path   string
	// LeafCompare
	Numeric  []NumericSubCondition
	Temporal []TemporalSubCondition
	Others   []OtherCondition
	// LeafBetween; nil / empty when the family does not take part
	NumericRange   *NumericRange
	TemporalRanges []TemporalRange
	StringRange    *StringRange
	// LeafStringOp
	Operand string
}
type OtherCondition struct { Type DataType; Value any } // string, rune, bool or uuid.UUID
type NumericRange struct { Types []DataType; Lo, Hi Decimal }
type TemporalRange struct { Type DataType; LoMillis, HiMillis int64 }
type StringRange struct { Lo, Hi string }

// ParsesStoredText reports a data-field leaf holding a temporal, UUID or
// TimeUUID condition: the kernel parses the stored string.
func (l LeafView) ParsesStoredText() bool

type PushNode struct { Op FilterOp; Children []PushNode; Leaf *LeafView } // Leaf set exactly on leaves
type Pushdown struct {
	Pushed   *PushNode       // nil: no predicate to push
	Residual *PreparedFilter // the whole filter; nil exactly when the plan is exact
}
func PlanPushdown(f Filter, classify func(LeafView) LeafClass) (Pushdown, error)

// numeric_admit.go
type NumericAdmission struct {
	Whole     bool // no fractional part
	Bounded   bool
	Min, Max  Decimal // inclusive, meaningful when Bounded
	MaxDigits int     // significant digits after stripping; 0: no limit
	MaxScale  int     // scale after stripping; meaningful when MaxDigits > 0
}
func NumericAdmissionOf(t DataType) (NumericAdmission, bool) // false for a non-numeric type
func (a NumericAdmission) Admits(v Decimal) bool

// numeric_limits.go
type NumericLimits struct { IntegerDigits, FractionDigits int }
type NumericOutcome int
const (
	NumericCompare NumericOutcome = iota // compare with Op and Value
	NumericAlways                        // true for every admitted present number
	NumericNever
)
type LimitedCondition struct { Outcome NumericOutcome; Op FilterOp; Value Decimal }
func LimitNumericCondition(op FilterOp, v Decimal, lim NumericLimits) LimitedCondition

// decimal.go — stripped coefficient, then "e<exp>" unless the exponent is 0; zero is "0"
func (d Decimal) ExponentString() string
```

`PlanPushdown` rules: `Op == ""` → zero `Pushdown`. It prepares the filter first and returns `Prepare`'s error unchanged, for every shape. It asks `classify` only for a leaf whose op is one of EQ, GT, GTE, LT, LTE, CONTAINS, STARTS_WITH, ENDS_WITH, IS_NULL, NOT_NULL, BETWEEN, BETWEEN_INCLUSIVE, whose path has no `[*]`, and that is not a string op on `creationDate`/`lastUpdateTime`; every other leaf is residual. AND pushes its pushable children (one child: unwrapped); OR pushes only if every descendant leaf is pushable and no group in it is empty; NOT is residual. An empty AND at the root, or whose children all vanish, is match-all (both fields nil). `Residual` is set when anything was not pushed or any pushed leaf is not `LeafExact`.

- [ ] **Step 1: Failing tests for the split** — `pushdown_test.go`, one table `TestPlanPushdown` (filter, classify result per path, want pushed shape, want `Residual != nil`). Rows: match-all; empty AND; empty OR; empty OR inside AND; empty AND inside OR; single exact leaf; single superset leaf; AND of exact + NE (pushes the exact leaf, residual); AND with one child (unwrapped); OR all exact; OR with a MATCHES_REGEX child (nothing pushed); AND holding a pushable OR; AND holding an unpushable OR; NOT over an exact leaf; wildcard path; CONTAINS on `creationDate`; IS_NULL on a wildcard-free path with an unpreparable sibling (returns `ErrUnevaluableLeaf`). Plus `TestPlanPushdown_LeafView`: `n > 12.5` on `[INTEGER]` gives `Numeric == [{Integer, 12, FilterGt}]`; `"42"` (a string) and `json.Number("42")` on `[INTEGER, STRING]` give equal views with one numeric and one String condition; `creationDate < "2024-01-01"` gives one temporal condition with `Millis == 1704067200000`; changing a returned slice element does not change a later `Residual.Match` or a second `PlanPushdown`.
- [ ] **Step 2: Run** `go test . -run '^TestPlanPushdown'` — FAIL: `undefined: PlanPushdown`.
- [ ] **Step 3: Implement `pushdown.go`** by walking the prepared tree beside the filter; clone the expansion's slices into the view.
- [ ] **Step 4: Run** the same selector — PASS.
- [ ] **Step 5: Failing tests for admission** — `TestNumericAdmissionOf`: for each of the 7 numeric types, `Admits` equals the expected answer at Min, Max, and one unit in the last place beyond each (BIG_DECIMAL Min is `-170141183460469231731.687303715884105728`, Max `170141183460469231731.687303715884105727`), and for DOUBLE at 15 and 16 digits and scale 292 and 293. `FuzzNumericAdmission`: `NumericAdmissionOf(t).Admits(v) == AdmitsNumeric(t, v)`.
- [ ] **Step 6: Run** — FAIL: undefined. **Implement** `NumericAdmissionOf`/`Admits`; make `AdmitsNumeric` call them so the rule exists once. **Run** the new tests and `go test . -run 'AdmitsNumeric|EvalLeaf|Bucket'` — PASS.
- [ ] **Step 7: Failing tests for limits** — `TestLimitNumericCondition` with limits `{131072, 16383}` (u = `1e-16383`):

| op, value | want |
|---|---|
| `<`, `<=` `1e131072` | Always |
| `>`, `>=`, `=` `1e131072` | Never |
| `>`, `>=` `-1e131072` | Always |
| `<`, `<=`, `=` `-1e131072` | Never |
| `<` `9.5e131071` | Compare, unchanged |
| `=` `1e-16384` | Never |
| `>` `-5e-16384` | Compare `>` `-1e-16383` |
| `<=` `5e-16384` | Compare `<=` `0` |
| `<` `5e-16384` | Compare `<` `1e-16383` |
| `>=` `5e-16384` | Compare `>=` `1e-16383` |
| `=` `0e2000000000` | Compare `=` `0` |
| `=` `1.0e-16383` | Compare `=` `1e-16383` |
| `<` (131072 nines).(16384 nines) | Always (the ceiling carries past the top) |
| `<` `1e2000000000`; `>` `1e-2000000000` | Always; Compare `>` `0` — each within 1 s |

  and `TestDecimalExponentString`: `120`→`12e1`, `12`→`12`, `-0.5`→`-5e-1`, `0e5`→`0`, `1.0e-16383`→`1e-16383`.
- [ ] **Step 8: Run** — FAIL: undefined. **Implement.** Decide zero and far-out-of-range values from precision and scale, without scaling the coefficient. **Run** — PASS.
- [ ] **Step 9: Correct the comments** (spec §4.5): `doc.go` states the EXACT/SUPERSET contract and that a pushed predicate never under-selects; the four `evalLeafFilter` comments say `Prepare` rejects such a leaf. Check: `grep -rn evalLeafFilter --include='*.go' .` prints nothing.
- [ ] **Step 10: Run** `go test ./... && go vet ./...` — PASS. **Commit** `feat: one pushdown split, numeric admission as data, operand limits`.

---

### Task 2: SPI — the shared corpus

**Files (cyoda-go-spi):**
- Create: `spitest/pushdown.go` (harness, assertions, fuzz), `spitest/pushdown_corpus.go` (documents, operands, named cases)
- Modify: `spitest/searcher.go` (register `Searcher/Boundary`), `spitest/README.md`

**Interfaces — Consumes:** `spi.Prepare`, `spi.Filter`, `spitest.EnsureLockedModel`. **Produces:**

```go
type PushdownHarness struct {
	Factory spi.StoreFactory
	Ctx     context.Context // carries the tenant
	// Candidates returns the ids the pushed predicate selects before any Go
	// re-check, at pit when non-nil, and whether the backend's plan is exact.
	Candidates func(ctx context.Context, model spi.ModelRef, f spi.Filter, pit *time.Time) (ids []string, exact bool, err error)
}
func PushdownSoundness(t *testing.T, h PushdownHarness)
func FuzzPushdown(f *testing.F, h PushdownHarness)
```

For every filter `Prepare` accepts, `PushdownSoundness` asserts: (1) candidates ⊇ kernel; (2) `exact` ⇒ candidates = kernel; (3) `Search` = kernel. It fails if fewer than 90% of the generated filters that declare a parseable operand were evaluated, or if a named case's kernel answer differs from the ids written in the case.

Corpus:
- **Documents:** one per stored value, under `v`, and copies of five of them under `a.b`, `tags[0]` and `obj.0`. Values: every stored value of spec §8.1 as a raw JSON literal.
- **Declared sets:** each numeric type alone, `[STRING]`, `[CHARACTER]`, `[BOOLEAN]`, `[UUID]`, `[INTEGER, STRING]`, `[LONG, DOUBLE]`, `[ZONED_DATE_TIME, STRING]`.
- **Operands:** every operand of spec §8.1, numbers both as `json.Number` and as a quoted string; prefixes and suffixes `""`, `п`, `¿`, U+007F, U+10FFFF, a 4-byte character.
- **Modes:** outside a transaction; inside one, where one document is written uncommitted, one committed document is changed and one deleted; at a point in time after which one document was changed.
- **Meta:** `state`, `id`, `transitionForLatestSave`, `transactionId` with each string op and ordering op; `creationDate`/`lastUpdateTime` with each comparison and BETWEEN against a stored entity's own instant, the same instant ± 1 ms, `"2024-01-01"`, `"2023"`, `"2099-01-01"`.
- **Limits:** for one exact-on-PostgreSQL and one always-re-checked filter, `Limit` = matches succeeds and `Limit` = matches − 1 returns `spi.ErrSearchResultLimitExceeded`.

Named cases, each with its expected ids (these are the regression tests of spec §8.5; `Searcher/Boundary` runs only these, through `Search`, so every backend including Cassandra inherits them cheaply):

| name | stored | filter |
|---|---|---|
| `OperandAboveFloat64` | `5`, `1e308` | `[UNBOUND_DECIMAL] v < 1e400` |
| `StoredAboveFloat64` | `1e400`, `5` | `[UNBOUND_DECIMAL] v > 100` |
| `FractionalOperandBesideLargeInteger` | `18014398509481987` | `[LONG] v > 18014398509481986.5` |
| `LargeIntegerWrittenWithFraction` | `9007199254740993.0` | `[LONG] v = 9007199254740993` |
| `TwentyDigitDecimal` | `167296.634425856245799` | `[UNBOUND_DECIMAL] v = 167296.634425856245799` |
| `LongLiteralHugeExponent` | `0.<100000 zeros>25e100001` | `[DOUBLE] v = 2.5` |
| `QuotedNumberOnMixedField` | `42`, `42.0`, `"42"`, `100` | `[INTEGER, STRING]`: `v = "42"` → the first three; `v = "42.0"` → the two numbers; `v > "42"` → `100` |
| `CoarseTemporalMeta` | any | `creationDate < "2099-01-01"`; BETWEEN `"2001"`, `"2099"` |
| `EndsWithEmpty` | `"abc"`, `""`, `5` | `[STRING] v ENDS_WITH ""` |
| `UUIDSpelling` | `"550E8400-E29B-41D4-A716-446655440000"` | `[UUID] v = 550e8400-e29b-41d4-a716-446655440000` |
| `BigDecimalMinimum` | `-170141183460469231731.687303715884105728` | `[BIG_DECIMAL]` `=` itself; `< 1e400` |
| `OperandBeyondDecimalColumn` | `0`, `5` | `v > -5e-16384`, `v < 1e2000000000`, BETWEEN `0e2000000000`, `10` |

- [ ] **Step 1: Write the corpus, harness and `Searcher/Boundary` registration.** Inside the SPI there is no store to run it on; `spitest/pushdown_test.go` checks the corpus itself: `TestPushdownCorpus_NamedCasesMatchKernel` evaluates every named case in-process and compares with its ids.
- [ ] **Step 2: Run** `go test ./spitest -run '^TestPushdownCorpus'` — PASS; change one expected id, see it FAIL, change it back.
- [ ] **Step 3: See it RED on the current planners.** In the cyoda-go worktree add the SPI to `go.work` (uncommitted) and run the memory, SQLite and PostgreSQL conformance selectors `go test ./plugins/<p> -run 'TestConformance/.*/Boundary' -v`. Expected: memory PASS; SQLite FAIL on `OperandAboveFloat64`, `FractionalOperandBesideLargeInteger`, `LargeIntegerWrittenWithFraction`, `TwentyDigitDecimal`, `LongLiteralHugeExponent`, `CoarseTemporalMeta`, `EndsWithEmpty`, `UUIDSpelling`; PostgreSQL FAIL on `OperandAboveFloat64`, `StoredAboveFloat64`, `QuotedNumberOnMixedField`, `CoarseTemporalMeta`, `UUIDSpelling`. Record the actual list in the task report. A listed case that passes: correct spec §8.5's table, and keep the case only if it still guards a rule.
- [ ] **Step 4: Commit** `feat(spitest): pushdown corpus`. Push, open the SPI PR into `main`. Pin cyoda-go and its plugins to the pushed commit (`go get` in the root and each plugin, `go mod tidy`, `make check-spi-pin-sync`), update `COMPATIBILITY.md`'s pin. The pin commit carries `Skip` entries for exactly the red cases, so every commit builds green; Tasks 3 and 4 remove them.

---

### Task 3: SQLite — planner on the shared split

**Files:**
- Modify: `plugins/sqlite/query_planner.go`, `searcher.go`, `tx_overlay.go`, `grouped_stats.go`, `export_test.go`, `conformance_test.go`
- Rewrite: `plugins/sqlite/query_planner_test.go`, `plugins/sqlite/soundness_property_test.go`
- Adapt callers: `grouped_stats_test.go`, `entity_columns_internal_test.go`, `document_once_sql_test.go`, `searcher_zero_filter_test.go`
- Delete: `plugins/sqlite/query_planner_empty_group_test.go`, `plan_for_test.go`, `prepared_postfilter_test.go`

**Interfaces — Consumes:** Task 1's and Task 2's. **Produces** (internal):

```go
type sqlPlan struct { where string; args []any; residual *spi.PreparedFilter }
func planFor(filter spi.Filter) (sqlPlan, error) // spi.PlanPushdown(filter, classifyLeaf), then render
func classifyLeaf(l spi.LeafView) spi.LeafClass
func leafSQL(l spi.LeafView) (string, []any, error)
```

`classifyLeaf`: `ParsesStoredText()` → Residual; any numeric sub-condition or range → Superset; else Exact.

Rendering (`T` = `json_type(data, '$.p')`, `J` = `json_extract(data, '$.p')`; families joined with OR; no family → `0`):

| leaf | SQL |
|---|---|
| IS_NULL / NOT_NULL | `J IS NULL` / `J IS NOT NULL` |
| numeric `>`,`>=` / `<`,`<=` / `=`,BETWEEN | `T IN ('integer','real') AND (CAST(J AS REAL) >= ? [and/or] <= ? OR length(data -> '$.p') > 1000)` |
| numeric NotNull | `T IN ('integer','real')` |
| String | `T = 'text' AND J <op> ?`; BETWEEN with the op's own bounds |
| Character | String form `AND length(J) = 1` |
| Boolean EQ | `T = 'true'` / `T = 'false'`; another op contributes nothing |
| CONTAINS / STARTS_WITH / ENDS_WITH | `T = 'text' AND instr(J, ?) > 0` / `substr(J, 1, length(?)) = ?` / `substr(J, -length(?)) = ?`; operand `""` → `T = 'text'` |
| meta text | the same conditions on the column, without `T` |
| `creationDate`, `lastUpdateTime` | half-open ranges over the raw column, `1000*m` microseconds (spec §5.6) |

The operand's float is `strconv.ParseFloat(v.ExponentString(), 64)` with the range error ignored (it yields ±Inf or 0), moved two `math.Nextafter` steps outward. The constant's comment states spec §5.3's derivation and source reference.

- [ ] **Step 1: RED** — replace `soundness_property_test.go` with `TestPushdownSoundness` (calls `spitest.PushdownSoundness`) and `FuzzPushdown` (calls `spitest.FuzzPushdown`), replacing `FuzzQueryPlanner`; `SearchCandidateIDsForTest` gains `pit *time.Time` and returns `exact`. Remove this plugin's `Skip` entries. Run `go test ./plugins/sqlite -run '^TestPushdownSoundness$|TestConformance/.*/Boundary'` — FAIL with `UNDER-SELECT` on Task 2 Step 3's SQLite cases.
- [ ] **Step 2: RED** — rewrite `query_planner_test.go` as `TestLeafSQL`: one table (leaf → SQL, args, class) with every row of the rendering table for a data path, plus nested `a.b`, positional `tags[0]`, each meta column, `[INTEGER, STRING] = "42"` (two families), `n > 12.5` on `[INTEGER]` (bounds around 12), `= 1e400` (bounds ±Inf side), `[DOUBLE] = 0.12345678901234567` (no family → `0`), a UUID leaf and a temporal data leaf (Residual). Keep the path-grammar and meta-vocabulary tests that assert rejection.
- [ ] **Step 3: RED** — `TestNumericMargin`: for every numeric literal of the corpus in each of its spellings, and 100,000 generated 15–40-digit literals near halfway points, `CAST(json_extract(jsonb(?), '$') AS REAL)` is less than 2 steps from Go's `ParseFloat`, for literals up to 1000 characters.
- [ ] **Step 4: Implement** the planner; `planFor` renders `Pushdown.Pushed`, and consumers gate on `plan.residual == nil` where they read `postFilter`, and match with `*plan.residual` where they read `preparedPostFilter`. Delete what nothing calls: `dissect*`, `isFullyPushable`, `isPushable`, `isLeafPushable`, `pathHasWildcard`, `planQuery`, `leafExact`, `allPushedExact`, `toSQL`'s leaf path, `bindArg`, `comparisonBind`, `isTextStorageClass`, `operandText`, `temporalLeafToSQL`, `sqlOpForTemporal`, `escapeLike`, the `FilterNe` and `FilterLike` branches.
- [ ] **Step 5: GREEN** — run Steps 1–3's tests. PASS. Run the fuzz test 60 s: `go test ./plugins/sqlite -run '^$' -fuzz '^FuzzPushdown$' -fuzztime 60s` — no failure.
- [ ] **Step 6: Delete the replaced tests.** For each removed test name, write in the commit body the corpus case, `TestLeafSQL` row or SPI `TestPlanPushdown` row that replaces it; a test with no replacement is ported, not dropped. Check: `grep -nE 'KNOWNBUG|Task [0-9]+' plugins/sqlite/*_test.go` prints nothing for the files touched.
- [ ] **Step 7: T1** for `plugins/sqlite` — PASS. **Commit** `fix(sqlite): search no longer loses rows on large or long numbers, coarse dates and empty suffixes`.

---

### Task 4: PostgreSQL — SQL helpers

**Files:**
- Create: `plugins/postgres/migrations/000020_exact_number_predicates.up.sql`, `.down.sql`, `plugins/postgres/numeric_admission_test.go`
- Modify: the migration-count or version assertions that the new migration moves (find with `grep -rn '19' plugins/postgres/*_test.go | grep -i migrat`)

**Interfaces — Produces:** SQL functions, both `LANGUAGE sql IMMUTABLE PARALLEL SAFE`:
- `cyoda_jsonb_numeric(v jsonb) RETURNS numeric` — the number, or NULL for SQL NULL and any other JSON kind.
- `cyoda_numeric_digits(v numeric) RETURNS integer` — significant digits after stripping zeros on both ends, 1 for zero (expression in spec §5.2).

and the Go renderer `func admissionSQL(expr string, t spi.DataType) string` in `query_planner.go`, built from `spi.NumericAdmissionOf`: `trunc` for `Whole`, `BETWEEN min AND max` with `ExponentString` literals for `Bounded`, `scale(trim_scale(x)) <= MaxScale AND cyoda_numeric_digits(x) <= MaxDigits` for `MaxDigits > 0`, `TRUE` for UNBOUND_DECIMAL.

- [ ] **Step 1: RED** — `TestAdmissionSQL_MatchesKernel`: for every stored number of the corpus, each type's Min and Max and one unit in the last place beyond, and 20,000 seeded random decimals, over all 7 types: `SELECT <admissionSQL>` equals `spi.AdmitsNumeric`. `TestJSONBNumeric`: number, string `"42"`, true, null, object, missing key → value, NULL, NULL, NULL, NULL, NULL. Run — FAIL: `function cyoda_jsonb_numeric(jsonb) does not exist`.
- [ ] **Step 2: Implement** the migration and `admissionSQL`. **Run** — PASS. Run the plugin's migration up/down tests (`go test ./plugins/postgres -run 'Migrat'`) — PASS.
- [ ] **Step 3: Commit** `feat(postgres): number extraction and admission in SQL`.

---

### Task 5: PostgreSQL — planner on the shared split

**Files:**
- Modify: `plugins/postgres/query_planner.go`, `searcher.go`, `search_base.go`, `grouped_stats.go`, `export_test.go`, `conformance_test.go`, `pushdown_collation_test.go`
- Rewrite: `plugins/postgres/query_planner_test.go`, `plugins/postgres/soundness_property_test.go`
- Adapt callers: `grouped_stats_test.go`, `searcher_test.go`
- Delete: `plugins/postgres/query_planner_empty_group_test.go`, `plan_for_test.go`, `prepared_postfilter_test.go`, `query_planner_bool_test.go`

**Interfaces — Consumes:** Tasks 1, 2, 4. **Produces** (internal): as Task 3, with `sqlPlan{where, metaWhere, docWhere string; args []any; residual *spi.PreparedFilter}` and `leafSQL(l spi.LeafView, counter *int)`. `setWhere` keeps its top-level split over `PushNode` children.

`classifyLeaf`: `ParsesStoredText()` → Residual; else Exact.

Rendering (`N` = `cyoda_jsonb_numeric(doc->'p')`, `S` = `(doc->>'p') COLLATE "C"`, gate `G(k)` = `jsonb_typeof(doc->'p') = 'k'`; families joined with OR; no family → `FALSE`):

| leaf | SQL |
|---|---|
| IS_NULL / NOT_NULL | `doc->>'p' IS NULL` / `IS NOT NULL` |
| numeric sub-condition, after `LimitNumericCondition` | Compare: `N <op> $n::numeric AND admission(N)`, bound as `ExponentString`; Always and NotNull: `N IS NOT NULL AND admission(N)`; Never: nothing |
| numeric BETWEEN | both bounds through `LimitNumericCondition` with `>`/`<` or `>=`/`<=`; admission over the declared numeric types joined with OR |
| String | `G(string) AND S <op> $n` |
| Character | String form `AND char_length(doc->>'p') = 1` |
| Boolean EQ | `doc->'p' = 'true'::jsonb` / `'false'::jsonb`; another op contributes nothing |
| CONTAINS / ENDS_WITH | `G(string) AND strpos(doc->>'p', $n) > 0` / `right(doc->>'p', char_length($n)) = $n` |
| STARTS_WITH | `G(string) AND S ^@ $n AND S >= $n AND S < $m`, `$m` the code-point successor; no upper bound when there is none; operand `""` → `G(string)` |
| meta text | the same conditions on the column, without `G`; EQUALS collation per Global Constraints, every other op `COLLATE "C"` |
| `creationDate`, `lastUpdateTime` | half-open ranges over the raw column with timestamptz bounds (spec §5.6) |

`func prefixSuccessor(p string) (string, bool)`: increment the last code point, skipping D800–DFFF; drop trailing U+10FFFF and carry; false when nothing is left.

- [ ] **Step 1: RED** — `TestPrefixSuccessor`: `"a"`→`"b"`, `"п"`→`"р"`, `"¿"`→`"À"`, `"\x7f"`→`"\u0080"`, `"퟿"`→`""`, `"a\U0010FFFF"`→`"b"`, `"\U0010FFFF"`→false, `""`→false. Run — FAIL: undefined. Implement. PASS.
- [ ] **Step 2: RED** — `TestPushdownSoundness` and `FuzzPushdown` as in Task 3 Step 1; remove this plugin's `Skip` entries. FAIL with `UNDER-SELECT` on Task 2 Step 3's PostgreSQL cases.
- [ ] **Step 3: RED** — `query_planner_test.go` as `TestLeafSQL`: the rendering table's rows, the nested, positional, multi-family and residual rows of Task 3 Step 2, `v < 1e131072` (Always), `v > -5e-16384` (bound `-1e-16383`), `state = 's'` without a collation, `id = 'x'` with `COLLATE "C"`, and placeholder numbering across an AND of three leaves. `pushdown_collation_test.go` keeps its ICU database and self-checks, and runs `spitest.PushdownSoundness` on it in place of its own two assertions.
- [ ] **Step 4: Implement**; consumers as in Task 3 Step 4. Delete what nothing calls: the functions of Task 3's list, and `isNumericValue`, `numericArg`, `textArg`, `orderExpr`, `orderingOp`. `temporalEpochMillisExpr` and `cyoda_try_float8` stay for ORDER BY and aggregates.
- [ ] **Step 5: GREEN** — Steps 2–3 PASS; fuzz 60 s without failure; `go test ./plugins/postgres -run 'StateIdx|Plan|Explain|DocOnce'` — PASS (the state index and document-once plans still hold).
- [ ] **Step 6: Delete the replaced tests**, mapped in the commit body as in Task 3 Step 6, with the same grep check.
- [ ] **Step 7: T1** for `plugins/postgres` — PASS. **Commit** `fix(postgres): search no longer loses rows; an exact plan skips the re-check`.

---

### Task 6: Refuse a quoted operand on a number or boolean field

**Files:**
- Modify: `internal/domain/search/condition_type_validate.go` (`validateSimpleConditionType`, `:110`), `condition_type_validate_test.go`
- Modify: every test or fixture that quotes a number on a number field — known: `internal/domain/workflow/handler_test.go:1632` (import only; change to `100`), `e2e/externalapi/scenarios/06-entity-delete.yaml:119` (`10`). Find the rest by running the packages below.
- Modify: `cmd/cyoda/help/content/predicates.md:54`, `search.md:404`, `errors.md:88`, `errors/CONDITION_TYPE_MISMATCH.md`, `docs/cloud-parity/operator-semantics.md` §1

**Interfaces — Produces:** `func typesForOperand(applicable []schema.DataType, operand any) []schema.DataType` — `applicable` without the numeric types and `BOOLEAN` when `operand` is a Go `string`; otherwise `applicable` unchanged. The existing parse checks (scalar, each BETWEEN bound, both bounds together) run against its result; for BETWEEN, the intersection over both bounds. An empty result is the same `errConditionTypeMismatch`.

- [ ] **Step 1: RED** — `TestValidateConditionTypes_QuotedOperand`:

| declared | condition | want |
|---|---|---|
| `[INTEGER]` | `= "42"`, `!= "42"`, `> "42"` | mismatch |
| `[DOUBLE]` | BETWEEN `"9"`, `"101"`; BETWEEN `9`, `"101"` | mismatch |
| `[INTEGER]` | `array` clause `EQUALS`, values `["1"]`; NOT over `= "42"` | mismatch |
| `[BOOLEAN]` | `= "true"` | mismatch |
| `[INTEGER, BOOLEAN]` | `= "42"` | mismatch |
| `[INTEGER]` / `[BOOLEAN]` | `= 42` / `= true` | accepted |
| `[INTEGER, STRING]` | `= "42"`, `= 42`; BETWEEN `"1"`, `"9"` | accepted |
| `[STRING]` | `= "42"`, `= 42` | accepted |
| `[LOCAL_DATE]` / `[YEAR]` | `> "2024"` | accepted |
| `[UUID]` | `=` a UUID string | accepted |

  The error names the field, the operand (bounded by `truncateOperand`) and says a number or boolean operand is written without quotes. Run `go test ./internal/domain/search -run '^TestValidateConditionTypes_QuotedOperand$' -v` — FAIL on the mismatch rows.
- [ ] **Step 2: Implement.** Run — PASS. Then `go test ./internal/domain/... ./internal/grpc/... ./internal/match/...`: a failing test that quoted a number on a number field by accident is changed to a JSON number; one that asserts quoted equals unquoted on such a field is changed to assert the refusal.
- [ ] **Step 3: Documents.** State the rule as a client needs it: write a number or boolean without quotes; a quoted operand fits text, date/time and UUID fields, and on a field that holds both numbers and text it matches either form. Remove the "treated the same" sentences. Check the result: `grep -rniE 'treated (the same|identically)|parsed identically' cmd/cyoda/help docs/cloud-parity` shows no such claim for a number field. Cloud: §1 says Cloud must refuse it too.
- [ ] **Step 4: Commit** `fix(search)!: a quoted operand on a number or boolean field is refused`.

---

### Task 7: Parity and end-to-end

**Files:**
- Create: `e2e/parity/search_boundary.go`, `internal/e2e/search_boundary_test.go`
- Modify: `e2e/parity/registry.go`, `e2e/parity/search_bounded*.go` only if a scenario below already exists there

**Parity scenarios** (register each; expected ids written in the scenario; model samples are the stored documents themselves, so the declared types fit):

| scenario | spec §10 row |
|---|---|
| `SearchNumberBeyondFloat64` — `amount < 1e400`, stored `1e400` with `> 100` | 1, 2 |
| `SearchOperandBeyondStorableNumber` — `1e2000000000`, `1e-20000`, `-5e-16384`, BETWEEN from `0e2000000000`: 200 and the kernel's answer | 3, 6 |
| `SearchLargeAndLongNumbers` — the LONG, 20-digit and BIG_DECIMAL-minimum cases | 4, 5 |
| `SearchQuotedNumberRefused400` — `= "42"`, `> "42"`, BETWEEN `"9"`, `"101"` on an integer field and `= "true"` on a boolean field: `400 CONDITION_TYPE_MISMATCH` | quoted on its own type |
| `SearchQuotedNumberOnMixedField` — the corpus case over HTTP | quoted on `[INTEGER, STRING]` |
| `SearchCoarseDateOnMeta` — `creationDate < "2099-01-01"`, BETWEEN years | coarse temporal |
| `SearchEndsWithEmpty` | `ENDS_WITH ""` |
| `SearchLimitOnNumericCondition` — limit = matches: 200; matches − 1: `400 SEARCH_RESULT_LIMIT` | exact plan |
| `GroupedStats_NumericCondition` — group by state with `amount >= 10`, count, sum, avg, min, max, one stored `1e400`; same buckets and aggregates, with the tolerance the existing grouped scenarios use | grouped aggregate |

**`internal/e2e` (PostgreSQL):** `TestSearch_NumberBeyondFloat64`, `TestSearch_OperandBeyondStorableNumber`, `TestSearch_CoarseDateOnMeta`, `TestSearch_NumericCondition_BoundedOrFail`, `TestGroupedStats_NumericCondition`, and `TestQuotedNumber_RefusedOnEverySurface` (direct search, async submit, grouped statistics, conditional delete: `400 CONDITION_TYPE_MISMATCH` and, for delete, no entity removed; a workflow criterion: the save fails with `WORKFLOW_FAILED` and stores nothing). gRPC: `internal/grpc` `TestSearch_QuotedNumber_ConditionTypeMismatch` asserts `Success == false` and `Error.Code`; the rest is waived (spec §10).

- [ ] **Step 1: Write them.** These land after the fix, so prove each can fail: run the parity scenarios on a checkout of the release base (`git worktree` at 0ef63554 with the new scenario file copied in): SQLite fails every scenario except `SearchQuotedNumberOnMixedField`, `SearchLimitOnNumericCondition` and `GroupedStats_NumericCondition`; PostgreSQL fails `SearchNumberBeyondFloat64`, `SearchQuotedNumberRefused400`, `SearchQuotedNumberOnMixedField`, `SearchCoarseDateOnMeta`. A scenario that passes there on both and guards nothing new is dropped (the limit and grouped ones stay: they guard Task 5's new fast path). Remove that worktree.
- [ ] **Step 2: T2** on memory, sqlite, postgres with the nine names — PASS, each confirmed run. Then the six e2e tests — PASS.
- [ ] **Step 3: If `GroupedStats_NumericCondition` differs between backends**, the native path and the Go tally disagree on a value; fix the backend that departs from the unconditioned aggregate's documented behaviour (`cmd/cyoda/help/content/crud.md:542`), and say so in the report.
- [ ] **Step 4: Commit** `test: boundary searches on every backend and surface`.

---

### Task 8: Prove the suite catches the bugs

**Files:** none committed.

- [ ] **Step 1:** In a scratch worktree of the head, make each change below on its own, run `TestPushdownSoundness`, `TestLeafSQL` and the named conformance cases of that plugin, and confirm a failure; revert.

| plugin | change |
|---|---|
| both | bind a number operand beyond float64 as NULL |
| PostgreSQL | compare a quoted number on `[INTEGER, STRING]` as text only |
| both | bind a coarse temporal operand as 0 |
| both | push a UUID leaf as text equality, EXACT |
| both | drop the kind gate of the String family |
| SQLite | K = 0 |
| SQLite | remove the long-literal guard |
| SQLite | bind int64 instead of the REAL range |
| SQLite | `ENDS_WITH ""` through `substr(J, -length(?))` |
| SQLite | classify a numeric leaf EXACT |
| PostgreSQL | `cyoda_try_float8` instead of `cyoda_jsonb_numeric` |
| PostgreSQL | `>=` for `>` on a number, EXACT |
| PostgreSQL | `abs(v) <= max` for BIG_DECIMAL |
| SPI | push a NOT over a SUPERSET leaf |

- [ ] **Step 2:** A change nothing catches means a missing case: add it to the SPI corpus (Task 2) and repeat. Report the table with the test that failed for each row. Remove the worktree.

---

### Task 9: Documentation, gates, PR

**Files:**
- Modify: `docs/cloud-parity/operator-semantics.md` §7 (numbers and meta instants are exact on PostgreSQL, numbers a superset on SQLite; nothing about past behaviour), `cmd/cyoda/help/content/search.md:50` (last sentence: results are identical on every backend), `cmd/cyoda/help/content/crud.md:561-580` (SQLite: index `CAST(json_extract(data, '$.p') AS REAL)` for a number field), `CHANGELOG.md` (Breaking: the refusal of Task 6, with what a client changes; Fixed: the user-visible searches of Task 7), `COMPATIBILITY.md` (final SPI pin)
- Check and correct if they describe the old planner: `docs/ARCHITECTURE.md`, `docs/plugins.md`, `docs/CONSISTENCY.md` — `grep -niE 'superset|post-?filter|residual|try_float8|pushdown'`

- [ ] **Step 1: Edit the documents.** Read every changed sentence as a client would: rules and what to do, no storage internals beyond the index expression.
- [ ] **Step 2: Exit checks**, each printing nothing: `grep -rnE 'func (dissect|isFullyPushable|allPushedExact|leafExact|numericArg|bindArg|escapeLike)\b' plugins/`; `grep -rnE 'preparedPostFilter|postFilter\b' plugins/ --include='*.go'`; `grep -rn 'SourceData.*f\.Value' plugins/*/query_planner.go`; `git diff origin/release/v0.10.0 -- go.work`.
- [ ] **Step 3: `go vet ./...`** in the root and each touched plugin, `make check-gofmt`, `make todos` (no new entry), then **T3** — PASS.
- [ ] **Step 4: Fresh-context code review** (superpowers:requesting-code-review) over the whole branch and the SPI PR; fix; then the SPI PR merges, re-pin to the merge commit, `make repin-plugins`, `go mod tidy`.
- [ ] **Step 5: Cloud ticket** — a `[CaaS]` ticket for the refusal of Task 6, in the form of the earlier ones; Paul reads it before it is filed.
- [ ] **Step 6: PR** into `release/v0.10.0` (check the base first), milestone v0.10.0. Wait for CI green on the head, read from the printed check list.
- [ ] **Step 7: `cyoda-go-security-audit`** by a new reviewer over the whole PR range on the exact final head; repeat after any fix. Focus for this change: every operand is bound, only validated paths and SPI constants are interpolated, tenant predicates unchanged in every statement shape.
