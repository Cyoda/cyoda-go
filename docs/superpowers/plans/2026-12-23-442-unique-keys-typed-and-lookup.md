# Unique Keys Compare Values, and the Key Lookup — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A unique key compares a value as a condition does (two spellings of one date are a duplicate), a key field gains no date or time type after its key is defined, every schema refusal of a write is decided on a fresh read, and an EQUALS search covering a whole unique key is served from `unique_claims`.

**Architecture:** The SPI owns the token rules once: typed claim tokens, the key's recorded date types, and the planning of a key lookup from a filter. cyoda-go computes the record from the schema, guards it at ingest, decides refusals on a fresh model read, and hands the keys to the search store. Each in-tree plugin renders only the lookup's access path.

**Tech Stack:** Go 1.27.5, cyoda-go-spi (`main`, pseudo-pinned), PostgreSQL 18 (pgx v5), SQLite 3.54.1 (ncruces/go-sqlite3), `spitest`, `e2e/parity`, `internal/e2e`, `internal/grpc`.

**Spec:** `docs/superpowers/specs/2026-12-08-442-exact-pushdown-design.md` — this plan covers D8, D11, D12, §1 item 6, §4.4, §4.5 (`spi.UniqueKey` line), the unique-key half of §4.6, §4.7, §6, and the unique-key rows of §10 and §11. Plan 3 (`2026-12-23-442-dates-sort-indexes.md`) covers dates in entity data, sorting and operator indexes.

## Global Constraints

- Claim tokens: number `n:{big.Rat}`, boolean `b:true`/`b:false`, other string `s{len}:{v}` — all unchanged; a string whose type on the key field is a date or time type T: `t:{T}:{s}.{n}` — `{T}` a literal name in the SPI (`YEAR`, `YEAR_MONTH`, `LOCAL_DATE`, `LOCAL_TIME`, `LOCAL_DATE_TIME`, `ZONED_DATE_TIME`), never `DataType.String()`; `{s}` seconds of `TemporalValue.At()` since 1970 rounded toward −∞; `{n}` nanoseconds, nine zero-padded digits.
- A string is typed for a token with `StringTypeOf` over the key's recorded date types for that field, never over the live schema.
- The record is persisted as type names in one canonical order; an empty record is `[]`, distinct from absent; no `omitempty` on it. A key without a record is an internal error.
- D12 refusal: 422 `INVALID_UNIQUE_KEY_DEFINITION`, naming the key, the field and the type, with the remedy: a model holding data cannot gain the type (unlocking needs an empty model); such a value is accepted as text once the field declares STRING.
- A schema refusal of a write is decided again on one fresh read (`modelcache.GetFresh`); only a refusal on the fresh schema stands. A failed fresh read: `spi.ErrStorageUnavailable` → 503 retryable; not found → 404 `MODEL_NOT_FOUND`; client timeout → 408; anything else → 500 with a ticket. Root-not-object and invalid field name refusals read nothing.
- D8: model unlock, key changes and imports happen on an idle system; no code, test or doc text handles them overlapping anything, beyond stating that rule once in `cyoda help models`.
- The key lookup never applies at a point in time, nor inside a transaction on SQLite or memory.
- No new error codes. No issue numbers, task numbers or bug history in code, comments, errors or help.
- SPI: no tag; PR into SPI `main`; cyoda-go pseudo-pins it; the `go.work` `use` line is never committed.

## Test-running policy

| Tier | Command | When |
|---|---|---|
| T0 — one test | `go test ./<pkg> -run '^TestName$' -v` (SPI: `go test . -run …`) | every RED and GREEN step |
| T1 — one module | `cd plugins/<p> && go test ./... > <scratchpad>/<task>-t1.log 2>&1` | once at the end of a task that changes that module |
| T2 — named parity scenarios | `go test -count=1 ./e2e/parity/<backend> -run '^TestParity$/^(A\|B)$' -v` | Task 7, each backend |
| `internal/e2e` | `go test -timeout 30m ./internal/e2e -run '^(TestA\|TestB)$' -v` | only the task's new tests |
| T3 — `make test` | `make test > <scratchpad>/<task>-t3.log 2>&1` | once, Task 8 |
| T4 — CI | push to the PR | full suite; never `make test-full` / `make race` locally |

T1/T3 logs go to a file and are read from the file. A selector that matches nothing prints `ok … [no tests to run]`: confirm `--- PASS: <name>`. Reviewers run no suites.

## Review Focus

1. **A unique key on a field declared `[LOCAL_DATE, STRING]`** — `"2024-06-01"` is a date token, `"hello"` text, and a zoned string written after STRING exists is text: two spellings of that zoned instant are not a duplicate. Task 1 (`TestComputeClaims_DateTokens` table row) and Task 7 parity.
2. **Processor output that adds a date type to a key field** — the client sees the processor-output rejection, not a stored entity, and nothing is extended. Task 4 (`TestProcOutput_KeyFieldGainsDateType`).
3. **A collection create where one item would add a date type to a key field** — the whole batch is refused with 422 and no item is stored. Task 4 (`TestUniqueKeys_CollectionKeyFieldGainsDateType`).
4. **A search by key value with a `LIMIT` and a sort** — same rows and order as without the lookup. Task 6 and Task 7 (`TestKeyLookup_SameRowsAsScan` with limit and orderBy cases).
5. **A model export after keys with date fields were set** — the export carries `ID` and `Fields` only; importing it back recomputes the record. Task 3 (`TestUniqueKeys_ExportOmitsRecord`).

## Streams

- **A (SPI):** Tasks 1, 2 — first, in a worktree of `../cyoda-go-spi` on branch `feat/typed-claims-key-lookup` from `main`. One SPI PR into `main` after Task 2; cyoda-go pseudo-pins it in Task 3's first step (one pin commit, `make repin-plugins`, `go mod tidy`).
- **B (engine):** Tasks 3, 4, 5. **C (plugins):** Task 6 (PostgreSQL), Task 7's plugin part (SQLite, memory). B and C touch disjoint directories after the pin and may run in parallel worktrees branched from the pin commit; merge both before Task 7's cross-backend steps.
- **D:** Task 8 after all others.

---

### Task 1: SPI — typed claim tokens and the key's date-type record

**Files:**
- Modify: `cyoda-go-spi/unique.go` (`UniqueKey`), `cyoda-go-spi/unique_signature.go` (`tokenize`, `computeOneClaim`)
- Create: `cyoda-go-spi/unique_datetypes.go`, `cyoda-go-spi/unique_datetypes_test.go`, `cyoda-go-spi/unique_signature_golden_test.go`, `cyoda-go-spi/testdata/claim_tokens.golden`
- Modify: `cyoda-go-spi/spitest/unique.go`, `cyoda-go-spi/doc.go` (contract text for `UniqueKey`)

**Interfaces:**
- Produces: `type DateTypeSet []DataType` with `MarshalJSON` (sorted names) / `UnmarshalJSON` (names via `ParseDataType`; unknown name or a non-date type → error); `func NewDateTypeSet(types ...DataType) DateTypeSet` (keeps date and time types only, sorted, deduplicated); `UniqueKey.DateTypes []DateTypeSet` (parallel to `Fields`); `func ClaimToken(v any, dates DateTypeSet) (string, error)` — the token of one resolved JSON scalar under a field's record (used by `tokenize` and by Task 2).

- [ ] **Step 1: Write the failing tests**

`TestDateTypeSet_JSON`: `NewDateTypeSet(ZonedDateTime, LocalDate, String)` marshals to `["LOCAL_DATE","ZONED_DATE_TIME"]`; `[]` round-trips to an empty, non-nil set; `["STRING"]` and `["NOPE"]` fail to unmarshal; a `UniqueKey{ID:"k", Fields:[]string{"$.d"}, DateTypes: []DateTypeSet{{}}}` marshals with `"DateTypes":[[]]`.

`TestComputeClaims_DateTokens` (table, key `$.d`): record `{ZONED_DATE_TIME}`: `"2024-01-01T00:00:00Z"` and `"2024-01-01T01:00:00+01:00"` → the same token `t:ZONED_DATE_TIME:1704067200.000000000`; `"1969-12-31T23:59:59.5Z"` → `t:ZONED_DATE_TIME:-1.500000000`; record `{LOCAL_TIME}`: `"10:00"` and `"10:00:00"` → one token; record `{LOCAL_DATE}` (field `[LOCAL_DATE, STRING]`): `"2024-06-01"` → `t:LOCAL_DATE:…`, `"hello"` → `s5:hello`, `"2024-01-01T00:00:00Z"` → `s20:2024-01-01T00:00:00Z`; record `{}`: every string → `s{len}:` form; numbers and booleans unchanged (`42`, `42.0`, `4.2e1` → `n:42`).

`TestComputeClaims_RecordRequired`: a key whose `len(DateTypes) != len(Fields)` → error not wrapping `ErrPartialUniqueKey`.

`TestClaimTokens_Golden`: tokens of a fixed corpus (the numbers of `spitest.PushdownStoredNumbers()`, texts incl. non-ASCII and empty, booleans, and one date per type in two spellings) compared line by line with `testdata/claim_tokens.golden`; `-update` flag rewrites it.

- [ ] **Step 2: Run them to verify they fail** — `go test . -run '^(TestDateTypeSet_JSON|TestComputeClaims_DateTokens|TestComputeClaims_RecordRequired|TestClaimTokens_Golden)$' -v` → FAIL: `DateTypeSet` undefined.

- [ ] **Step 3: Implement** `DateTypeSet`, `NewDateTypeSet`, `UniqueKey.DateTypes`, `ClaimToken`, and route `tokenize` through `ClaimToken` with the field's record. The date token uses a literal `claimTypeName map[DataType]string`; seconds are `At().Unix()` (already floor for negatives with `time.Time`) and nanoseconds `At().Nanosecond()` formatted `%09d`. Write the golden file with `-update`, read it, and check every date line by hand against the spec's grammar before committing it.

- [ ] **Step 4: Conformance.** In `spitest/unique.go` add to `runUniqueSuite`: `testUniqueDateSpellingsCollide` (key on `$.d` recorded `{ZONED_DATE_TIME}`; saving the second spelling of a held instant fails with `ErrUniqueViolation`), `testUniqueTextDatesDistinct` (record `{}`; both spellings save), and set `DateTypes` on every existing `UniqueKey` literal in the package (`{}` per field where the field holds text or numbers).

- [ ] **Step 5: Run** T0 for the four tests, then `go test ./...` in the SPI → PASS.

- [ ] **Step 6: Commit** — `feat(unique): claim tokens compare dates by value; keys record their date types`.

---

### Task 2: SPI — planning a key lookup from a filter

**Files:**
- Create: `cyoda-go-spi/unique_lookup.go`, `cyoda-go-spi/unique_lookup_test.go`, `cyoda-go-spi/spitest/unique_search.go`
- Modify: `cyoda-go-spi/searcher.go` (`SearchOptions`), `cyoda-go-spi/spitest/spitest.go` (register the suite), `cyoda-go-spi/doc.go`

**Interfaces:**
- Consumes: `ClaimToken`, `UniqueKey.DateTypes` (Task 1); `Prepare`, `LeafView` (existing).
- Produces: `SearchOptions.UniqueKeys []UniqueKey` (the model's keys, set by the engine; nil means no lookup); `type KeyLookup struct { KeyID string; Signatures []string }`; `func PlanKeyLookup(f Filter, keys []UniqueKey) (KeyLookup, bool)`.

`PlanKeyLookup` returns `ok` when the filter is one EQUALS leaf or a top-level AND whose EQUALS leaves on `SourceData` paths cover every field of one key (matched by parsed hops: `$.a.b` ↔ `a.b`), and every such leaf yields tokens. Per leaf: a string operand (String, Character or temporal condition) → `ClaimToken(operand, record)`; Boolean → `b:…`; each numeric EQUALS sub-condition → `n:{big.Rat}`. Not usable: a UUID condition; a token holding U+0000; a numeric operand whose stripped coefficient exceeds 64 digits or whose stripped exponent exceeds `maxNumExp + 64`. `Signatures` is the product of the fields' token sets, joined with `\x1f` in field order. The first covered key in `keys` order wins.

- [ ] **Step 1: Write the failing tests** — `TestPlanKeyLookup` (table): single leaf `code EQUALS "A"` on key `[$.code]` → `{k, ["s1:A"]}`; AND of `a EQUALS 1`, `b EQUALS true`, `c GT 5` on key `[$.a,$.b]` → `["n:1\x1fb:true"]`; key `[$.a,$.b]` with only `a` covered → not ok; OR at the top → not ok; `d EQUALS "2024-01-01T01:00:00+01:00"` on `[ZONED_DATE_TIME]` record → the token of `…00:00:00Z`; `n EQUALS 1e6145` → `["n:1" + 6145 zeros]` (ok); a 65-digit operand → not ok; `s EQUALS "a\x00b"` → not ok; a path with `[*]` → not ok; point-in-time is not this function's concern (no parameter).

- [ ] **Step 2: Run to verify it fails** — `go test . -run '^TestPlanKeyLookup$' -v` → FAIL: undefined.

- [ ] **Step 3: Implement** `PlanKeyLookup` and add `SearchOptions.UniqueKeys`.

- [ ] **Step 4: Conformance suite** `spitest/unique_search.go`, `runUniqueSearchSuite`, current state, outside a transaction, every backend, each case asserting `Search` returns exactly the entities the kernel matches over the stored set: holder found; nothing after the holder is deleted; after the value moves, the new holder only; numeric key `42` found by `42.0` and `4.2e1`; on `[INTEGER, STRING]` `EQUALS 42` finds the number only and `EQUALS "42"` the text only; zoned key found by another spelling; `LOCAL_TIME` `"10:00"` found by `"10:00:00"`; stored `10e6144` found by `1e6145`; 65-digit operand and `1e2000000000` (no error); composite key fully and partially covered; `Limit` 1 with an `OrderBy`. Inside a transaction (PostgreSQL only, gated by a harness capability `KeyLookupInTx() bool`): the transaction's own uncommitted holder is found; an entity it moved off the value or deleted is not.

- [ ] **Step 5: Run** T0, then `go test ./...` in the SPI → PASS (spitest compiles; it runs in the plugins).

- [ ] **Step 6: Commit** — `feat(search): plan a unique-key lookup from a filter`. Open the SPI PR into `main` with both commits; merge it before Task 3 (no tag).

---

### Task 3: Engine — the record from the schema; pin the SPI

**Files:**
- Modify: `go.mod`, `go.sum`, `plugins/*/go.mod`, `plugins/*/go.sum` (pin)
- Create: `internal/domain/model/schema/uniquekey_record.go`, `internal/domain/model/schema/uniquekey_record_test.go`
- Modify: `internal/domain/model/service.go` (`SetUniqueKeys` ≈:565-620, import ≈:180-221, export ≈:267), `plugins/postgres/model_store.go`, `plugins/sqlite/model_store.go` (nothing to change if `UniqueKey` marshals whole — the test proves it), `internal/e2e/unique_keys_test.go`

**Interfaces:**
- Consumes: `spi.DateTypeSet`, `spi.NewDateTypeSet`, `UniqueKey.DateTypes` (Task 1).
- Produces: `func FieldDateTypes(n *ModelNode, path string) spi.DateTypeSet`; `func RecordUniqueKeys(n *ModelNode, keys []spi.UniqueKey) []spi.UniqueKey` (copies, `DateTypes` filled from `n`).

- [ ] **Step 0: RED on the unpinned code.** Write e2e `TestUniqueKeys_DateSpellingDuplicate_409` (key on `$.d` `[ZONED_DATE_TIME]`; create `"2024-01-01T00:00:00Z"`, then `"2024-01-01T01:00:00+01:00"` → 409 `UNIQUE_VIOLATION`) and `TestUniqueKeys_TextDatesDistinct` (`$.s` `[STRING]`, the same two strings → both 200). Run both before the pin: the first FAILS (second create 200), the second passes and is a guard. Record the output.

- [ ] **Step 1: Pin** the merged SPI `main` (pseudo-version), `make repin-plugins`, `go mod tidy` in each module; `go build ./...` passes; commit `chore: pin cyoda-go-spi main`. Every `spi.UniqueKey` literal in cyoda-go tests that reaches `ComputeClaims` gets a `DateTypes` value; `go vet ./...` clean.

- [ ] **Step 2: Failing tests** — `TestFieldDateTypes` (`[LOCAL_DATE, STRING]` → `{LOCAL_DATE}`; `[INTEGER]` → `{}`; `[ZONED_DATE_TIME, LOCAL_DATE]` → both); `TestSetUniqueKeys_RecordsDateTypes` (service test: keys set on an unlocked model with `$.d` `[ZONED_DATE_TIME]` are saved with `DateTypes` `[{ZONED_DATE_TIME}]`; a client-supplied `DateTypes` is ignored); `TestImport_RecomputesRecord` (import that merges `LOCAL_DATE` into keyed `$.d` saves the new record); `TestModelStore_UniqueKeyRecordRoundTrip` in `plugins/postgres` and `plugins/sqlite` (`[[]]` and `[["LOCAL_DATE"]]` survive Save/Get distinctly from absent); e2e `TestUniqueKeys_ExportOmitsRecord` (export body's `uniqueKeys` items have exactly `ID`/`Fields` as today).

- [ ] **Step 3: Run to verify they fail** (T0 each) — FAIL: undefined / record empty.

- [ ] **Step 4: Implement** `FieldDateTypes`, `RecordUniqueKeys`; call it in `SetUniqueKeys` (after `ValidateUniqueKeys`) and in import (after the carried-forward keys are re-validated); export strips `DateTypes`.

- [ ] **Step 5: Run** T0, T1 for `plugins/postgres` and `plugins/sqlite`, the new e2e tests (Step 0's included) → PASS.

- [ ] **Step 6: Commit** — `feat(models): unique keys record their fields' date and time types`.

---

### Task 4: Engine — the D12 guard, and schema refusals decided on a fresh read

**Files:**
- Modify: `internal/domain/model/schema/uniquekey_record.go` (guard), `internal/domain/model/ingest/validate.go` (`ValidateOrExtend`, `ValidateStrict`), `internal/domain/entity/service.go` (`ValidateStrict` call ≈:2277), `internal/domain/workflow/processor_output.go` (≈:68-78)
- Test: `internal/domain/model/schema/uniquekey_record_test.go`, `internal/domain/model/ingest/validate_fresh_test.go`, `internal/e2e/unique_keys_test.go`, `internal/e2e/workflow_proc_output_test.go`, `internal/grpc/entity_unique_key_test.go` (create)

**Interfaces:**
- Consumes: `UniqueKey.DateTypes`, `FieldDateTypes` (Task 3); `modelcache.GetFresh`.
- Produces: `func CheckKeyDateTypes(extended *ModelNode, keys []spi.UniqueKey) error` (a `*UniqueKeyDefError` whose `Reason` names key, field, type and the remedy); `func ValidateStrict(ctx context.Context, modelStore spi.ModelStore, desc *spi.ModelDescriptor, parsedData any) error` (new signature); `ValidateOrExtend` unchanged in signature, now returning the fresh descriptor when it re-read.

- [ ] **Step 1: Failing unit tests** — `TestCheckKeyDateTypes`: record `{LOCAL_DATE}`, extended `$.d` `[LOCAL_DATE, ZONED_DATE_TIME]` → error naming `ZONED_DATE_TIME`; extended `[LOCAL_DATE, STRING]`, `[LOCAL_DATE, INTEGER]`, `[LOCAL_DATE, BOOLEAN]` → nil. `TestValidateOrExtend_FreshRead` (table, fake model store with a cached descriptor and a different fresh one): cached `[LOCAL_DATE]`, fresh `[LOCAL_DATE, STRING]`, key recorded `{LOCAL_DATE}`, value `"2024-01-01T00:00:00Z"` → accepted, returns the fresh descriptor, no extension; cached and fresh both `[LOCAL_DATE]` → 422 `INVALID_UNIQUE_KEY_DEFINITION`; change-level violation on cached but field present on fresh → accepted; fresh read returns `spi.ErrStorageUnavailable` → 503 retryable; not found → 404 `MODEL_NOT_FOUND`; `context.DeadlineExceeded` from the client's deadline → 408; other error → 500; a non-object root → 400 with no fresh read (the fake counts reads: 0). `TestValidateStrict_FreshRead`: PATCH field unknown to cached, known to fresh → accepted.

- [ ] **Step 2: Run to verify they fail** — T0 each → FAIL.

- [ ] **Step 3: Implement.** `CheckKeyDateTypes`: for each key field, `FieldDateTypes(extended, field)` ⊆ the record, else refuse. Call it in `ValidateOrExtend` beside the non-scalar guard (`validate.go:138-155`). Wrap both functions: a refusal from `schema.Validate`, `schema.Extend` (change level), the non-scalar guard or `CheckKeyDateTypes` triggers one `modelcache.GetFresh` and a second attempt on the fresh descriptor; the second attempt's answer stands. Classify a failed read as the Global Constraints say, with the processor-output path wrapping it in `ingest.ErrInternalSchema` so `processor_output.go:70-73` keeps the class.

- [ ] **Step 4: Run** T0 → PASS.

- [ ] **Step 5: Failing e2e and gRPC tests** — `TestUniqueKeys_KeyFieldGainsDateType_422` (create on a model with key `$.d` `[LOCAL_DATE]`, body `{"d":"2024-01-01T00:00:00Z"}` → 422 `INVALID_UNIQUE_KEY_DEFINITION`, message names `$.d` and `ZONED_DATE_TIME`; the model export shows `$.d` unchanged); `TestUniqueKeys_KeyFieldGainsString_OK` (`{"d":"hello"}` → 200); `TestUniqueKeys_CollectionKeyFieldGainsDateType` (batch of two, second item zoned → 422, `GET` finds neither); `TestUniqueKeys_UpdateKeyFieldGainsDateType` (update door → 422); `TestProcOutput_KeyFieldGainsDateType` in `workflow_proc_output_test.go` (processor returns a zoned value for `$.d` → the processor-output rejection the file's other cases assert, entity unchanged); `TestGRPC_CreateEntity_KeyFieldGainsDateType` (envelope `Success` false, `Error.Code` `INVALID_UNIQUE_KEY_DEFINITION`).

- [ ] **Step 6: Run** them (internal/e2e selector, `go test ./internal/grpc -run …`) → PASS.

- [ ] **Step 7: Commit** — `feat(ingest): key fields gain no date type; schema refusals decided on a fresh read`.

---

### Task 5: Engine — duplicates by value, and the keys reach the search store

**Files:**
- Modify: `internal/domain/search/service.go` (≈:928, `store.Search` options)
- Test: `internal/domain/search/service_keys_test.go` (create), `internal/e2e/unique_keys_test.go`, `internal/grpc/entity_unique_key_test.go`

**Interfaces:**
- Consumes: `SearchOptions.UniqueKeys` (Task 2).
- Produces: every direct search passes the model's `UniqueKeys` (from the descriptor the request-scoped model store returns for `modelRef`); async search and grouped statistics pass none.

- [ ] **Step 1: Failing tests** — `TestSearch_PassesUniqueKeys` (fake entity store records the options: keys equal the descriptor's, records included; a point-in-time search passes them too — the plugin decides); e2e `TestUniqueKeys_CollectionDateSpellingDuplicate` (both spellings in one batch → 409, neither stored); `TestGRPC_CreateEntity_DateSpellingDuplicate` (`Error.Code` `UNIQUE_VIOLATION`).

- [ ] **Step 2: Run to verify they fail** — `TestSearch_PassesUniqueKeys` FAILS (keys nil). The collection and gRPC duplicate tests already pass after Task 3's pin; prove their RED the way Task 3 Step 0 does, on the commit before the pin, and record it.

- [ ] **Step 3: Implement** the `UniqueKeys` field in the search call.

- [ ] **Step 4: Run** → PASS.

- [ ] **Step 5: Commit** — `feat(search): pass the model's unique keys to the search store`.

---

### Task 6: PostgreSQL — the key lookup

**Files:**
- Create: `plugins/postgres/unique_lookup.go`, `plugins/postgres/unique_lookup_test.go`
- Modify: `plugins/postgres/searcher.go` (`runSearch` ≈:211), `plugins/postgres/search_base.go` (`entityScanQuery` WHERE), `plugins/postgres/conformance_test.go` (register `runUniqueSearchSuite`; `KeyLookupInTx` → true)

**Interfaces:**
- Consumes: `spi.PlanKeyLookup`, `SearchOptions.UniqueKeys` (Task 2); `txState.WrittenEntities()` (`txstate.go:179`).
- Produces: `func keyLookupSQL(tenant spi.TenantID, ref spi.ModelRef, l spi.KeyLookup, written []string, b *binder) string`.

Rendering (current state only; `opts.PointInTime != nil` → no lookup):

    entity_id IN (SELECT entity_id FROM unique_claims
                  WHERE tenant_id = $t AND model_name = $m AND model_version = $v
                    AND key_id = $k AND signature = ANY($sigs))
    [OR entity_id = ANY($written)]      -- inside a transaction

ANDed with the existing WHERE; the EQUALS leaves stay.

- [ ] **Step 1: Failing tests** — `TestKeyLookupSQL` (outside a tx: the conjunct above with four binds; inside: with the `$written` arm; pit: none); `TestKeyLookup_UsesClaimsIndex` (EXPLAIN on a 20,000-entity model: the plan reads `unique_claims_uq` and not a Seq Scan on `entities`); `TestKeyLookup_SameRowsAsScan` (the §6.5 cases of Task 2 Step 4 plus limit and orderBy, compared with the same search with `UniqueKeys` nil); `TestKeyLookup_SavepointRollback` (inside a tx: save holder, savepoint, move the value, roll back to the savepoint → the holder is found).

- [ ] **Step 2: Run to verify they fail** — T0 → FAIL.

- [ ] **Step 3: Implement** `keyLookupSQL` and add it in `runSearch` when `spi.PlanKeyLookup(filter, opts.UniqueKeys)` is ok.

- [ ] **Step 4: Run** T0, then T1 for `plugins/postgres` (the conformance suite runs `runUniqueSearchSuite`) → PASS.

- [ ] **Step 5: Commit** — `feat(postgres): serve a search covering a unique key from its claims`.

---

### Task 7: SQLite and memory — the key lookup; cross-backend parity and e2e

**Files:**
- Create: `plugins/sqlite/unique_lookup.go`, `plugins/sqlite/unique_lookup_test.go`, `plugins/memory/unique_lookup.go`, `plugins/memory/unique_lookup_test.go`, `e2e/parity/unique_key_search.go`
- Modify: `plugins/sqlite/searcher.go` (`searchCommitted` ≈:66 only), `plugins/memory/searcher.go` (non-transaction branch ≈:63), both plugins' conformance registration (`KeyLookupInTx` → false), `e2e/parity/registry.go`, `internal/e2e/unique_keys_test.go`

**Interfaces:**
- Consumes: `spi.PlanKeyLookup`, `SearchOptions.UniqueKeys`.
- Produces: parity scenarios `UniqueKeySearch_ByValue`, `UniqueKeySearch_DateSpelling`, `UniqueKeySearch_Composite`.

SQLite: outside a transaction and at current state, the same `entity_id IN (SELECT … FROM unique_claims …)` conjunct over the plugin's claims table. Memory: outside a transaction and at current state, under one hold of the store's read lock, the candidate set is the holders of `Signatures` in the claim map, then the kernel decides as today.

- [ ] **Step 1: Failing tests** — per plugin `TestKeyLookup_SameRowsAsScan` (as Task 6) and `TestKeyLookup_NotInTx` (inside a tx the lookup is not used: a value moved by a later commit still finds the snapshot's holder); parity scenarios above (holder found by its value, by another date spelling, by a fully covered composite key; partially covered composite returns the same rows); e2e `TestUniqueKeys_SearchByKeyValue` (HTTP direct search `EQUALS` on the key returns the holder; after delete, nothing).

- [ ] **Step 2: Run to verify they fail** — T0; T2 for the three scenarios on memory, sqlite, postgres → FAIL (scenarios not registered / plugin path missing).

- [ ] **Step 3: Implement** both plugins' lookups and register the scenarios.

- [ ] **Step 4: Run** T0, T1 for both plugins, T2 on all three backends, the e2e test → PASS.

- [ ] **Step 5: Commit** — `feat(search): unique-key lookup on SQLite and memory; parity`.

---

### Task 8: Documentation, parity record, follow-ups, verification

**Files:**
- Modify: `cmd/cyoda/help/content/models.md`, `cmd/cyoda/help/content/search.md`, `CHANGELOG.md`
- Create: `docs/cloud-parity/unique-key-value-equality.md`

- [ ] **Step 1: Help.** `models.md` (unique keys): a key compares values as a condition does — a number by value, a date or time by value within its type, text by bytes; a key field's date and time types are fixed when the key is defined and a write that would add one is refused (422) with the remedy text of Global Constraints; LIFECYCLE and the unlock and unique-keys operations: unlocking a model and changing its unique keys are done only on an idle system, and operators ensure it. Correct every sentence in `models.md`, `crud.md` and `search.md` that says or implies keys compare text (`grep -n -i 'unique' cmd/cyoda/help/content/*.md` and read each hit). `search.md`: an EQUALS search covering a whole unique key is served by the key.
- [ ] **Step 2: Parity record** `docs/cloud-parity/unique-key-value-equality.md` (format of its neighbours): key values compare as conditions do; the D12 refusal and its code; the fresh-read rule for schema refusals of a write.
- [ ] **Step 3: CHANGELOG** under the v0.10.0 section: Fixed — two spellings of one date or time on a unique key are now a duplicate; a node with an out-of-date schema no longer refuses a write the current schema accepts. Changed — a write that would add a date or time type to a unique-key field is refused (422). Added — a search covering a whole unique key is served by the key.
- [ ] **Step 4: Follow-ups.** Comment on cyoda-go-cassandra (the open #442 issue there, or file one): persist `UniqueKey.DateTypes`; date claim tokens changed (`ComputeClaims`); Cassandra recomputes old claims from the old document to release them, so a token change needs a claim migration (none needed now: no users); adopt `PlanKeyLookup` and `runUniqueSearchSuite`. File the Cloud ticket ([CaaS] prefix, component CaaS, project CP) for key value equality and the D12 refusal. Comment on #442 with what landed.
- [ ] **Step 5: Verify** — `make preflight`, T3 `make test`, `go vet ./...`; read the log for failures and for required suites that ran nothing.
- [ ] **Step 6: Commit** the docs; push; open the PR into `release/v0.10.0`; CI green on the exact head; then the code review and `cyoda-go-security-audit` gates on that head.
