---
topic: search
title: "search — entity search API"
stability: stable
see_also:
  - crud
  - models
  - analytics
  - errors.MODEL_NOT_FOUND
  - errors.SEARCH_JOB_NOT_FOUND
  - errors.SEARCH_JOB_ALREADY_TERMINAL
  - errors.SEARCH_RESULT_LIMIT
  - errors.SEARCH_QUEUE_FULL
  - errors.POINT_IN_TIME_AFTER_CONSISTENCY_TIME
  - errors.CONSISTENCY_TIME_UNAVAILABLE
  - errors.INVALID_FIELD_PATH
  - errors.CONDITION_TYPE_MISMATCH
  - errors.INVALID_CONDITION
  - predicates
  - workflows
  - openapi
---

# search

## NAME

search — entity search API: synchronous direct search and asynchronous snapshot search. Entity statistics endpoints (`/api/entity/stats/...`) are documented in the `crud` topic.

## SYNOPSIS

```
POST   /api/search/direct/{entityName}/{modelVersion}
POST   /api/search/async/{entityName}/{modelVersion}
GET    /api/search/async/{jobId}
GET    /api/search/async/{jobId}/status
PUT    /api/search/async/{jobId}/cancel
```

Context path prefix is `CYODA_CONTEXT_PATH` (default `/api`). All endpoints require `Authorization: Bearer <token>` except when `CYODA_IAM_MODE=mock`.

## DESCRIPTION

Search operates against a specific entity model `(entityName, modelVersion)`. Two modes are supported:

**Synchronous (direct) search**: `POST /search/direct/{entityName}/{modelVersion}`. Executes inline within the HTTP request. The response is an NDJSON stream (`application/x-ndjson`), one entity envelope per line. Search is bounded-or-fail: `limit` caps the matched set rather than paging it — a matched set larger than `limit` returns `400 SEARCH_RESULT_LIMIT`, never a truncated prefix. The default `limit` when omitted is 1000; the maximum is 10000; values below 1 are rejected with `400 BAD_REQUEST`.

**Asynchronous search**: `POST /search/async/{entityName}/{modelVersion}`. Submits a search job and returns a job UUID immediately. The search runs in the background, and the request does not wait for it. Results are retrieved by polling status and then fetching pages.

Both modes accept the same `Condition` DSL as the request body. The condition is translated to a plugin-level predicate and pushed down to the backend — including inside an active transaction, where the pushdown is read-your-own-writes correct against the transaction's own uncommitted writes (see `trackingRead` below and `docs/CONSISTENCY.md` §3c). There is no in-memory fallback: a condition that cannot be translated is rejected with `400 INVALID_CONDITION` (or `INVALID_FIELD_PATH` for a path-shaped failure), and every backend implements the pushdown. Results are identical on every backend: a search returns exactly the entities the rules in the `predicates` topic match, whatever part of the condition the backend answers in its own query.

**Bounding.** The server bounds search *results*, never search *time*. Direct search is
bounded-or-fail on `limit`; async search caps neither duration nor result count. No
backend meters examined rows or applies a scan budget, so a non-indexable condition
forcing a residual scan runs to completion however long it takes.

Time is the caller's to bound, and it has the levers: `timeoutMillis` on direct search
(`408 SEARCH_TIMEOUT`, nothing partial returned), and job cancellation on async, which
takes effect mid-flight. Omitting them means unbounded, by choice. The one server-side
exception is an operator-configured backend ceiling on the async scan
(`CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT`, see the `config.database` topic); a job that
hits it fails with a message naming both ways out.

Operator semantics (type-directed comparison, null handling, LIKE/regex grammar, validation) are documented in the `predicates` topic; workflow and transition criteria use the identical predicate semantics (see `workflows`).

## CONDITION DSL

All search requests accept a `Condition` JSON document as the POST body. Conditions are parsed recursively up to a maximum nesting depth of 50. Body size limit: 10 MiB.

**SimpleCondition** — match a single JSON path against a scalar value:

```json
{
  "type": "simple",
  "jsonPath": "$.category",
  "operatorType": "EQUALS",
  "value": "physics"
}
```

- `type`: `"simple"`
- `jsonPath`: JSON Path string, `$.` leader **required** (e.g., `"$.year"`, `"$.laureates[0].firstname"`) — see **JSONPath grammar** below
- `operatorType` (also accepted as `operator` or `operation`; a clause writes one of the three, and two are refused with `400 INVALID_CONDITION`): operator string (see valid values below)
- `value`: any JSON scalar

**Valid `operatorType` values** (exhaustive): `EQUALS`, `NOT_EQUAL`, `GREATER_THAN`, `GREATER_OR_EQUAL`, `LESS_THAN`, `LESS_OR_EQUAL`, `CONTAINS`, `NOT_CONTAINS`, `STARTS_WITH`, `NOT_STARTS_WITH`, `ENDS_WITH`, `NOT_ENDS_WITH`, `LIKE`, `IS_NULL`, `NOT_NULL`, `BETWEEN`, `BETWEEN_INCLUSIVE`, `MATCHES_PATTERN`, `IEQUALS`, `INOT_EQUAL`, `ICONTAINS`, `INOT_CONTAINS`, `ISTARTS_WITH`, `INOT_STARTS_WITH`, `IENDS_WITH`, `INOT_ENDS_WITH`. `BETWEEN`/`BETWEEN_INCLUSIVE` require `value` to be a two-element array `[low, high]` of two non-null scalar bounds. An operand keeps its JSON type: it must have a type the field declares that the operator applies to, or the condition is refused with `400 CONDITION_TYPE_MISMATCH`, and a positive operator compares it only with stored values of that type (`"7"` is text, `7` is a number). A missing/null field never matches any binary operator, including the `NOT_*`/`INOT_*` negatives. Outside a transaction, a current-state search whose `EQUALS` conditions cover every field of a unique key finds its entities through the key (`cyoda help models`). Full per-operator semantics, LIKE grammar, and validation rules are in the `predicates` topic.

`IS_CHANGED`/`IS_UNCHANGED` are not supported.

**JSONPath grammar.** A condition's `jsonPath` is JSON Path nomenclature, checked at the API boundary before anything executes:

```
jsonPath  = "$." segment ( "." segment )*
segment   = name subscript*
name      = 1*( ALPHA / DIGIT / "_" / "-" )   ; ASCII only
subscript = "[" ( "*" / 1*DIGIT ) "]"          ; the digit run must fit a signed 32-bit integer
```

The `$.` leader is **required**. A bare `amount` is not a path and is rejected `400 errors.INVALID_FIELD_PATH` — it is not a tolerated alias for `$.amount`. So are an empty path, an empty or trailing segment (`$..a`, `$.a.`), bracket-quoted property access (`$['x']`, `$.['x']`, `$.a["b"]` — write `$.x`), and any character outside the segment set.

**Well-formed** array subscripts — the wildcard `[*]` or a non-negative index `[0]` — **are** valid and accepted (`$.tags[*].name`, `$.arr[0]`, `$.matrix[*][*]`, `$.orders[*].lines[*].sku`). A positional index pushes into the storage query on a backend that supports it. A wildcard cannot be pushed into a scalar comparison — it addresses a set, not one value — so it is always evaluated by re-checking the candidate rows; results are identical either way, only throughput differs.

`[*]` addresses **every** element, so a leaf on it holds when **some** element satisfies it: `$.tags[*] EQUALS "red"` selects the entities whose `tags` contains `"red"`. It is existential, so nothing matches an empty array — neither `IS_NULL` nor `NOT_NULL` holds on `{"tags": []}`. `[0]` addresses that one element. A trailing `[*]` on an array of **pure objects** is rejected `400 errors.INVALID_FIELD_PATH` under a scalar operator — the element has no scalar form, so navigate to the leaf (`$.items[*].sku`, not `$.items[*]`).

**Multi-branch fields and vacuity.** A field may be declared as more than one shape, and a path is accepted when it is a valid statement for **at least one** declared branch. Per entity the predicate then applies to whichever branch that entity's data actually is; where the path is not a valid statement for that branch the entity simply does not match — that is a non-match, not an error. So for a field declared as string *and* array-of-string, `$.a EQUALS "A"` selects the scalar-shaped entities and `$.a[*] EQUALS "A"` the array-shaped ones, and neither condition is rejected.

An empty array answers the three path forms differently, because each addresses something different. A bare `$.a` addresses the array itself, which exists when it is empty, so `NOT_NULL` is **true**. `$.a[*]` addresses the elements and never the array's own nullness, so over `[]` both `IS_NULL` and `NOT_NULL` are **false** — on a wildcard path the two are complements only where at least one element exists. `$.a[0]` addresses one position, which is absent and therefore null, so `IS_NULL` is **true**. Full addressing, branch and vacuity rules: `docs/cloud-parity/path-grammar.md`.

Every other bracket spelling is rejected `400 errors.INVALID_FIELD_PATH`: unclosed or unmatched (`$.a[`, `$.a[0`, `$.a]`), no field name before it (`$.[0]`), empty (`$.a[]`), negative or signed (`$.a[-1]`, `$.a[+1]`), a slice (`$.a[0:2]`), a union (`$.a[0,1]`), a filter expression (`$.a[?(@.x)]`), whitespace inside (`$.a[ 0]`), or a positional index too large to fit a signed 32-bit integer (`$.a[2147483648]`) — `2147483647` is the largest index accepted, and no entity array is long enough for a larger one to address a real position. The path is scanned to the end, so trailing junk after a valid subscript is caught too (`$.a[0]b`, `$.a[0];DROP`, `$.a[*]..b`).

Metadata is not addressed through `jsonPath` at all — a `lifecycle` condition names a meta field directly (see **LifecycleCondition**) and is not subject to this grammar. A *data* path that happens to spell `$._meta.state` is an ordinary dotted path.

The same grammar governs grouped statistics (`groupBy`, aggregation `field`), which additionally rejects array subscripts because a group key must be a single scalar — see the `crud` topic. It also governs workflow and transition `criterion` paths, rejected at workflow import with `400 errors.VALIDATION_FAILED` — see the `workflows` topic.

Operator strings outside this list are rejected with `errors.INVALID_CONDITION` at request time; the error detail includes the canonical list.

**LifecycleCondition** — match entity lifecycle metadata:

```json
{
  "type": "lifecycle",
  "field": "state",
  "operatorType": "EQUALS",
  "value": "APPROVED"
}
```

- `type`: `"lifecycle"`
- `field`: `state`, `creationDate`, `lastUpdateTime`, `transitionForLatestSave` (alias `previousTransition`), `transactionId`, `id`
- `operatorType` (also accepted as `operator` or `operation`; a clause writes one of the three, and two are refused with `400 INVALID_CONDITION`): operator string — same valid values as for `SimpleCondition`
- `value`: any JSON scalar

Each built-in field has one type, and its operand follows the rules of a data field of that type (see `predicates`):

- `state` and `transitionForLatestSave` (alias `previousTransition`) are `STRING`: `"APPROVED"`.
- `id` and `transactionId` are `UUID`: `"74807f00-ed0d-11ee-a357-ae468cd3ed16"`, in upper or lower case.
- `creationDate` and `lastUpdateTime` are `ZONED_DATE_TIME`: `"2024-01-01T00:00:00Z"` or `"2024-01-01T02:00:00+02:00"`.

So `state EQUALS 5`, `id STARTS_WITH "ab"`, any ordering or range on `id` and `creationDate LESS_THAN "2024"` are refused with `400 CONDITION_TYPE_MISMATCH`. A UUID compares by value, so the same id in upper case is equal. A date-time operand needs an offset (`Z` or `+02:00`); a date, a year or a date-time without an offset is refused. `creationDate` and `lastUpdateTime` compare chronologically, by instant, exactly as the entity's metadata reports them. An empty built-in value is absent: `IS_NULL` matches it, and no operator with an operand does. `IS_NULL`/`NOT_NULL` take no operand. An unknown meta filter field is rejected `400 INVALID_FIELD_PATH`.

**GroupCondition** — combine conditions with a logical operator:

```json
{
  "type": "group",
  "operator": "AND",
  "conditions": [
    { "type": "simple", "jsonPath": "$.year", "operatorType": "EQUALS", "value": "2024" },
    { "type": "lifecycle", "field": "state", "operatorType": "EQUALS", "value": "NEW" }
  ]
}
```

- `type`: `"group"`
- `operator`: `"AND"`, `"OR"`, or `"NOT"` — any other string is rejected `400 errors.INVALID_CONDITION` at validation time ("unknown group operator")
- `conditions`: array of `Condition` objects (recursive; maximum nesting depth 50) — for `"AND"`/`"OR"` any number of entries, including zero; for `"NOT"` **exactly one** entry

An `AND` group with an empty `conditions` array evaluates to `true` (vacuous conjunction). An `OR` group with an empty `conditions` array evaluates to `false` (vacuous disjunction).

**`NOT`** inverts its single child's two-valued answer: `NOT(c)` is true exactly when `c` is false. `conditions` with zero entries, or two or more, is rejected `400 errors.INVALID_CONDITION` — a bare list under `NOT` has two defensible readings ("not both" vs. "neither") that disagree on the same data, so the group is written by nesting: `NOT(A AND B)`, not `NOT[A, B]`. `NOT(NOT(x))` is legal and restores `x`'s own answer.

Over a wildcard path `NOT` is a **universal** quantifier, where the leaf underneath it is existential: `NOT($.tags[*] EQUALS "red")` matches when **no** element equals `"red"`, while `$.tags[*] NOT_EQUAL "red"` matches when **some** element differs from `"red"` — for `{"tags":["red","blue"]}` the first is false and the second is true. `NOT` is never rewritten by De Morgan into a leaf's negative twin (`NOT(EQUALS)` is not `NOT_EQUAL`; `NOT(IS_NULL)` is not `NOT_NULL` — see `predicates`), and a `NOT`ted group is never distributed over its children.

`NOT` over an empty list, an explicit `null`, or an absent field is **true**, because the inner leaf is false in all three states — `[*]` is existential and nothing matches an empty array (see above), and a missing/null value never matches any binary operator including the negatives (see `predicates`). On an absent field `NOT($.x EQUALS "A")` matches while both `$.x EQUALS "A"` and `$.x NOT_EQUAL "A"` do not — `NOT` sits outside the operator and inverts a result the operator itself never inverts.

There is no `ALL(P)` ("every element satisfies P") operator, and no sound way to build one from `NOT` over a list that may contain `null`: `NOT(some element satisfies ¬P)` reports "every element satisfies P" for `["red", null]`, which is wrong. Do not use that construction.

No backend pushes a `NOT` into its own query language. The other conditions of an enclosing `AND` still narrow the rows the backend reads, but every row read is checked against the whole condition, and no `LIMIT` is pushed: the search stops once enough matches accumulate to satisfy the request's own `limit`.

**EMPTY CONDITION**: Submitting an empty body (`{}`) or a body with no `type` field as the top-level search condition is rejected with `errors.INVALID_CONDITION` — the parser requires a valid `type` field. Submitting a valid `AND` group with an empty `conditions` array (`{"type":"group","operator":"AND","conditions":[]}`) is accepted and matches all entities — this is the correct way to retrieve all entities without filtering.

**ArrayCondition** — test the elements of one array by position:

```json
{
  "type": "array",
  "jsonPath": "$.scores[*]",
  "operatorType": "GREATER_THAN",
  "values": [50, null, 70]
}
```

- `jsonPath`: the array's elements. It **must end in `[*]`** and contain no other `[*]`; otherwise `400 errors.INVALID_FIELD_PATH`. To test one inner array of an outer array, index the outer one: `$.orders[0].lines[*]`.
- `operatorType` (required): any operator a `simple` clause accepts (see `predicates`). It is applied at every tested position.
- `values`: one entry per position, from index 0. A `null` entry does not test that position. An entry is a scalar, or for `BETWEEN`/`BETWEEN_INCLUSIVE` a `[low, high]` pair of two non-null scalar bounds; an array entry under any other operator is `400 errors.INVALID_CONDITION`. For `IS_NULL`/`NOT_NULL` a non-null entry only selects the position.

The clause means an `AND` of one `simple` clause per tested position: the example is `$.scores[0] > 50` AND `$.scores[2] > 70`. Every rule of a `simple` clause applies to those positional clauses, including the type check (`CONDITION_TYPE_MISMATCH`). A clause must test at least one position: a missing, empty or all-`null` `values` is `400 errors.INVALID_CONDITION`. To match every entity, send an empty `AND` group. A whole condition tests at most 10,000 entries: each entry in an `array` clause's `values` counts one, `null` entries included, a `function` clause counts one plus the entries of its pre-check, and every other clause counts one. A condition over the limit is `400 errors.INVALID_CONDITION`, refused before any other check of the condition's structure. The limit bounds how far a condition expands; it does not bound the total cost of a request.

**FunctionCondition** — server-side function predicate dispatched to a compute member. **Criteria only — search requests reject it.** Documented here because criteria and search share the one `Condition` DSL; a search, async-search, grouped-stats or conditional-delete body carrying a `function` clause at any depth is rejected `400 INVALID_CONDITION`. Use it in a workflow or transition `criterion` (see `workflows`).

```json
{
  "type": "function",
  "function": {
    "name": "my-criteria-fn",
    "config": {
      "calculationNodesTags": "approval-service",
      "attachEntity": true,
      "responseTimeoutMs": 30000
    }
  }
}
```

- `type`: `"function"`
- `function.name`: string — identifies the function; becomes `criteriaId` / `criteriaName` in the dispatch request; required for routing
- `function.config.calculationNodesTags`: string — comma-separated tags used to select a registered compute member; follows the same tag-intersection rules as processor dispatch
- `function.config.attachEntity`: boolean (optional, default `true`) — when `true`, the full entity payload is included in the dispatch request
- `function.config.responseTimeoutMs`: int64 (optional; when absent or `0` the server's `CYODA_CALLOUT_RESPONSE_TIMEOUT_MS` applies, default `30000`; bounded by `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`) — how long to wait for the compute member's answer, in milliseconds
- `function.config.retryPolicy`: string (optional) — `NONE` or `FIXED`; omitted means `FIXED`. Validated at workflow import. A criterion is always treated as safe to repeat — see `cyoda help workflows`
- `function.criterion`: Condition (optional) — the pre-check: `simple`, `lifecycle`, `array` and `group` conditions only, never a function condition, at any depth. Validated at workflow import

In a workflow or transition criterion a function condition is valid at any depth — as the whole criterion or inside `AND`, `OR` and `NOT` groups — and each one evaluation reaches is dispatched as an `EntityCriteriaCalculationRequest` to the matching compute member (see the `grpc` topic for the request/response shape). Its optional `function.criterion` is a pre-check of local conditions only, evaluated first: when it does not match, the function is `false` and is not called (see `cyoda help workflows`, *Function conditions*). In a search condition a function condition is never valid, at any depth. Search has no dispatcher: `FunctionCondition` cannot be translated to a storage-plugin pushdown filter and the in-process kernel has no evaluator for it, which is why it is rejected up front rather than attempted.

## ENDPOINTS

**POST /api/search/direct/{entityName}/{modelVersion}** — Synchronous search

- `entityName` (path): string
- `modelVersion` (path): int32
- `pointInTime` (query, optional): RFC 3339 date-time — search against entity state at this instant.
  Point-in-time search uses the canonical inclusive (`<=`, no rounding) bound,
  and the instant must be at or before the consistency time — see
  `cyoda help crud` ("Point-in-time semantics").
- `limit` (query, optional): string-encoded integer, minimum 1, maximum 10000; default 1000
- `trackingRead` (query, optional): boolean, default `false`. Only meaningful inside an active transaction (see `crud` topic and `docs/CONSISTENCY.md` §3c for the transactional read-set): when `true`, the entities this search returns are recorded into the transaction's read-set, so a concurrent commit touching any of them aborts with `409 Conflict` at commit time. When `false` (default), the search is a plain snapshot read that records nothing — cheap, but it does not protect the returned rows from concurrent writes, and neither setting protects against phantoms (a new entity matching the predicate after the snapshot was taken). Ignored outside a transaction.
- `timeoutMillis` (query, optional): int64, no default — when absent, the search has no server-side deadline. When present, the search is aborted once it elapses and the request fails `408 errors.SEARCH_TIMEOUT` with no partial results returned. Rejected with `400 BAD_REQUEST` on a non-positive value or on a request that joins an open transaction (a routed compute-node callback cannot impose its own deadline on a transaction it does not own).

Request body: `Condition` JSON document.

Response: `200 OK`, `Content-Type: application/x-ndjson`.

Each line is a complete entity envelope JSON object:

```
{"type":"ENTITY","data":{"category":"physics","year":"2024"},"meta":{"id":"74807f00-ed0d-11ee-a357-ae468cd3ed16","modelKey":{"name":"nobel-prize","version":1},"state":"NEW","creationDate":"2025-08-01T10:00:00.000000000Z","lastUpdateTime":"2025-08-01T10:00:00.000000000Z"}}
{"type":"ENTITY","data":{"category":"chemistry","year":"2023"},"meta":{"id":"89abc100-ed0d-11ee-a357-ae468cd3ed16","modelKey":{"name":"nobel-prize","version":1},"state":"APPROVED","creationDate":"2025-07-15T09:00:00.000000000Z","lastUpdateTime":"2025-07-20T14:00:00.000000000Z"}}
```

The stream is truncated on encode failure after the header has been sent; the client detects truncation via a connection error or incomplete last line.

**POST /api/search/async/{entityName}/{modelVersion}** — Submit async search job

- `entityName` (path): string
- `modelVersion` (path): int32
- `pointInTime` (query, optional): RFC 3339 — if not provided, the consistency time at submission is used; a given instant must be at or before the consistency time. Either way the instant is recorded on the job, so every result page reads at it

Request body: `Condition` JSON document.

Response: `200 OK`, `application/json` — bare UUID string (job ID):

```
"a1b2c3d4-e5f6-11ee-9e63-ae468cd3ed16"
```

The job is stored with status `RUNNING`, and the search starts as soon as a worker is free (see below); on a backend that runs async searches itself, as a commercial backend can, it starts when that backend schedules it. It reads only the submitting tenant's data, and it keeps running if the client disconnects.

Submission is bounded by a fixed-size worker pool (`CYODA_SEARCH_ASYNC_WORKERS`, `CYODA_SEARCH_ASYNC_QUEUE`); once both the running workers and the queue are exhausted, submission fails `503 SEARCH_QUEUE_FULL` (retryable) instead of waiting. A backend that runs async searches itself does not use this pool, and a submission to it never fails `SEARCH_QUEUE_FULL`.

Results stream incrementally as the scan runs rather than being materialized in memory and saved all at once. A running job stamps its own liveness on a fixed cadence (`CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL`, default 15s) starting from the moment it is submitted — including while it is still queued, not only while it is scanning — and the same poll also picks up a cancellation or an externally-recorded terminal status.

If a job's owning node dies without ever reaching a terminal status, a background reaper claims it once its heartbeat has gone silent for `CYODA_SEARCH_JOB_STALE_AFTER` (default 5m, enforced to be at least 4x the heartbeat interval), clears any partial results the dead executor left, and re-runs it on a live node as-at its originally stored `pointInTime` — the job still completes `SUCCESSFUL`. It is `FAILED` only after `CYODA_SEARCH_JOB_MAX_ATTEMPTS` executor losses (default 3), with the `failureReason` `search abandoned: executor lost repeatedly`. A graceful node shutdown or restart releases its in-flight jobs immediately for reclaim rather than waiting for them to go stale, so a planned handoff is prompt. The reaper runs on `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL`'s ticker (default 15s) plus once at startup — not `CYODA_SEARCH_REAP_INTERVAL`, which drives only the unrelated snapshot-TTL cleanup — so actual detection latency for a crash is up to `CYODA_SEARCH_JOB_STALE_AFTER` + one heartbeat interval (~5m15s at the defaults). The liveness stamp, the reclaim and the attempt cap belong to the server's own workers: a backend that runs async searches itself recovers a lost job its own way, and these settings do not apply to its jobs.

**GET /api/search/async/{jobId}/status** — Get async job status

- `jobId` (path): UUID

Response: `200 OK`, `application/json`:

```json
{
  "searchJobStatus": "SUCCESSFUL",
  "createTime": "2025-08-01T10:00:00.000000000Z",
  "entitiesCount": 42,
  "calculationTimeMillis": 145,
  "finishTime": "2025-08-01T10:00:00.145000000Z",
  "expirationDate": "2025-08-01T11:00:00.145000000Z"
}
```

- `searchJobStatus`: `"RUNNING"`, `"SUCCESSFUL"`, `"FAILED"` or `"CANCELLED"`. cyoda-go never answers `"NOT_FOUND"`: a job that does not exist or has expired answers `404 SEARCH_JOB_NOT_FOUND`. The value is in the contract for Cyoda Cloud, which can answer it for a job deleted while its status is read; treat it as the `404`.
- `createTime`: RFC 3339 with nanoseconds
- `entitiesCount`: total matching entities (0 while running)
- `calculationTimeMillis`: elapsed search time in milliseconds
- `finishTime`: RFC 3339 with nanoseconds; absent when status is `RUNNING`
- `expirationDate`: when the job stops being readable — `finishTime` + `CYODA_SEARCH_SNAPSHOT_TTL` (default `1h`). From that instant on, the job's status, results and cancel answer `404 SEARCH_JOB_NOT_FOUND`, whether or not the background reap (every `CYODA_SEARCH_REAP_INTERVAL`) has deleted it yet. While the job is `RUNNING` it is a lower bound, `createTime` + the TTL: the job stays readable at least until then, and is never refused while it runs. The date is final once the job ends. Nodes stamp these times with their own clocks, so in a cluster the instant can differ by the clock skew between nodes. The gRPC answers to `SnapshotGetStatusRequest` and `SnapshotCancelRequest` (a refused cancel included) carry the same value in `status.expirationDate`.
- `failureReason`: why the job failed; present only when `searchJobStatus` is `FAILED`, absent for every other status (see below)

A job ends `FAILED` when the search itself failed, when the reaper's reclaim of a dead node's job exhausts `CYODA_SEARCH_JOB_MAX_ATTEMPTS`, or when the model's schema becomes unloadable between submit and execution — the executor re-reads the schema, and a job that cannot validate its condition against it fails rather than finishing `SUCCESSFUL` with a short page.

`failureReason` follows the same rule as an error response, on every storage backend. A failure the request itself caused carries the client error a direct search would answer, error code first — for example `INVALID_FIELD_PATH: condition or sort references an invalid field path`. The job checks its condition again when it runs, against the model as the node that runs it reads it; a condition refused then fails the job with that refusal, for example `CONDITION_TYPE_MISMATCH: field "$.amount", operator "GREATER_THAN": …`. Any other failure carries a text that names no internal detail, and the detail stays in the server log. Among them:

- `SERVER_ERROR: internal error [ticket: <uuid>]` — a server-side failure, its detail logged under the ticket, as an error response gives it
- `STORAGE_UNAVAILABLE: storage is temporarily unavailable — retry` — storage was unavailable, during the scan or anywhere else in the job
- `search abandoned: executor lost repeatedly` — the attempt cap above
- `SEARCH_RESULT_LIMIT: matched result count exceeds the configured limit` — on some backends: the job matched more entities than the backend's limit on the results of one job
- `search exceeded the async search ceiling — narrow the query, or have the operator raise or disable the ceiling` — the storage backend's time limit on an async search (on PostgreSQL `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT`, see the config.database help topic)

The leading error code, when there is one, is stable; the rest of the text is for people, not for parsing. The gRPC `SnapshotGetStatusRequest` answer carries the same text in `status.failureReason`, on the same rule.

**GET /api/search/async/{jobId}** — Retrieve async job results (paginated)

- `jobId` (path): UUID
- `pageSize` (query, optional): string-encoded integer, default `1000`
- `pageNumber` (query, optional): string-encoded integer, default `0`; offset = `pageNumber * pageSize`

The job must be in `SUCCESSFUL` status. Returns `400 BAD_REQUEST` if the job is not yet complete.

Response: `200 OK`, `application/json`:

```json
{
  "content": [
    {
      "type": "ENTITY",
      "data": { "category": "physics", "year": "2024" },
      "meta": {
        "id": "74807f00-ed0d-11ee-a357-ae468cd3ed16",
        "modelKey": {"name": "nobel-prize", "version": 1},
        "state": "NEW",
        "creationDate": "2025-08-01T10:00:00.000000000Z",
        "lastUpdateTime": "2025-08-01T10:00:00.000000000Z"
      }
    }
  ],
  "page": {
    "number": 0,
    "size": 1000,
    "totalElements": 42,
    "totalPages": 1
  }
}
```

Results are fetched from the stored entity snapshots at the job's `pointInTime`. Entities deleted or modified after submission are returned as they existed at submission time.

**PUT /api/search/async/{jobId}/cancel** — Cancel a running async job

- `jobId` (path): UUID

Cancellation succeeds only when the job status is `RUNNING`. If the job has already reached a terminal state (`SUCCESSFUL`, `FAILED`, or `CANCELLED`) — before the call, or while the cancel is landing — the server returns `400 Bad Request`:

```json
{
  "detail": "snapshot by id=<jobId> is not running. current status=SUCCESSFUL",
  "properties": {
    "currentStatus": "SUCCESSFUL",
    "snapshotId": "<jobId>"
  },
  "status": 400,
  "title": "Bad Request",
  "type": "about:blank"
}
```

On successful cancellation, response: `200 OK`, `application/json`:

```json
{
  "isCancelled": true,
  "cancelled": true,
  "currentSearchJobStatus": "CANCELLED"
}
```

## SORTING

Both sync and async search accept one or more `sort` query parameters. Repeat the parameter for multi-key sorting; precedence follows declaration order.

**Grammar:** `[@]path[:asc|desc]`

- Direction defaults to `asc` when omitted.
- A leading `$.` on a data path is tolerated and stripped: `$.year:desc` equals `year:desc`.
- Prefix `@` to sort by a meta field: `@creationDate:asc`.

**Meta field allowlist** (only these are accepted with `@`): `state`, `creationDate`, `lastUpdateTime`, `transitionForLatestSave`, `transactionId`, `id`.

**Order semantics** (the same order on every backend):
- Strings: byte (lexicographic) order.
- Numbers: by the nearest float64, a value halfway between two float64s by the one with an even last digit. A number of magnitude 2^1024 − 2^970 or more sorts as an infinity of its sign, and one of magnitude 2^-1075 or less sorts as 0. Numbers with one nearest float64 (`5` and `5.0`, `0` and `1e-400`) tie, and the tiebreaker orders them.
- Booleans: `false` before `true`.
- A data field whose types are of two kinds among number, boolean and string (for example `[LOCAL_DATE, INTEGER]` or `[INTEGER, STRING]`) has no order and is refused with `400 INVALID_FIELD_PATH`.
- A data field that declares one date or time type (and possibly null): chronological, at full precision; a `ZONED_DATE_TIME` by its instant.
- A data field that declares several string types (two date or time types, or a date and `STRING`): byte order of the stored text. Such a field has no single chronological order.
- Meta dates (`creationDate`, `lastUpdateTime`): chronological, at the precision the entity's metadata reports.
- The other meta fields (`state`, `transitionForLatestSave`, `transactionId`, `id`) sort as strings.
- A value of another kind than the order's own values (a string on a number field, a number or a string that is no date of the field's type on a date field) sorts after the own values, whatever the direction. A sort meets one only on a node whose copy of the model is not current (see `cyoda help models`, SCHEMA EXTENSION). Such values are grouped by kind, numbers first, then strings, then booleans, then objects and arrays; inside a group, numbers, strings and booleans sort as above, in the requested direction, and objects and arrays tie, so the tiebreaker orders them.
- Absent or null values sort last regardless of direction.

**Tiebreaker:** `entity_id` ascending is always appended as the final key.

**Key cap:** configurable via `CYODA_SEARCH_MAX_SORT_KEYS` (default 16); exceeding the cap returns `errors.INVALID_FIELD_PATH` (`400`), like any other malformed `sort` value.

**Invalid paths:** unsortable, unknown, array, or non-scalar paths return `errors.INVALID_FIELD_PATH` (`400`). A path segment is drawn from `A-Za-z0-9_-`, and an array subscript or projection (`items[*].name`, `items[0].name`) is rejected — an ordering needs a single scalar, and being a recorded field is not enough: a scalar leaf inside an array of objects is one. The gRPC `orderBy.path` is held to the same grammar in the same resolver, so both transports answer a given path identically.

## PAGINATION

Async search results use page-number pagination: `pageNumber=0` is the first page, `offset = pageNumber * pageSize`. `pageNumber` and `pageSize` are both string-encoded integers in query parameters.

Synchronous search neither paginates nor truncates: the matched set must fit within `limit` or the request fails `400 SEARCH_RESULT_LIMIT`. Any result set larger than that — including an ordered top-N over a large model (`sort` plus a small `limit`) — belongs on the async path, which snapshots the full result set and pages over it. An async search reads and stores every match, so its cost follows the number of matches, also when you read only the first page. On PostgreSQL an operator's index can serve its condition for the entities that have not changed since the search's point in time, but not its sort (see `cyoda help crud`, Index guidance).

## ERRORS

A condition is checked in one fixed order, and the first failing step gives the code: the body must parse (`INVALID_CONDITION`), then the model must exist (`404 MODEL_NOT_FOUND`, before any check of a condition that parses), then structure (`INVALID_CONDITION`, or `INVALID_FIELD_PATH` for a malformed path), then patterns (`INVALID_CONDITION`), then the model's paths (`INVALID_FIELD_PATH`), then types (`CONDITION_TYPE_MISMATCH`; `INVALID_FIELD_PATH` for a `lifecycle` field that is not a meta field or an operand on a path that is only an object or an array; `INVALID_CONDITION` for a number operand too large to read) — the same on direct and async search, conditional delete and grouped stats.

- `errors.MODEL_NOT_FOUND` — `404` — model not registered for the calling tenant (search, async submit)
- `errors.SEARCH_JOB_NOT_FOUND` — `404` — async job UUID does not exist in the caller's tenant, or the job is past its `expirationDate` (status, results or cancel).
- `errors.SEARCH_JOB_ALREADY_TERMINAL` — `400` — cancel attempted on a job that is already `SUCCESSFUL`, `FAILED`, or `CANCELLED`; body carries `currentStatus` and `snapshotId`
- `errors.SEARCH_RESULT_LIMIT` — `400` — direct search's matched entity count exceeded the requested `limit`; enforced by the backend's bounded-or-fail `Search`. Async search never answers this code as an error response (on some backends a job's `failureReason` carries it, see above) — an oversized `pageSize`/`pageNumber` on result retrieval is `errors.BAD_REQUEST` instead
- `errors.SEARCH_TIMEOUT` — `408` — direct search's client-supplied `timeoutMillis` elapsed before the result set was collected; retryable, and nothing partial is returned
- `errors.SEARCH_QUEUE_FULL` — `503` — async submit refused for capacity: either the node's worker pool and submit queue are both exhausted, or the tenant is at its in-flight share of this node; retryable, tune via `CYODA_SEARCH_ASYNC_WORKERS`/`CYODA_SEARCH_ASYNC_QUEUE`/`CYODA_SEARCH_ASYNC_MAX_PER_TENANT`
- `errors.POINT_IN_TIME_AFTER_CONSISTENCY_TIME` — `400` — a `pointInTime` later than the consistency time (direct search, and async submit with a `pointInTime`); `properties.consistencyTime` carries the current one
- `errors.CONSISTENCY_TIME_UNAVAILABLE` — `503` — retryable — the store could not provide a consistency time in time (a direct search with a `pointInTime`, or an async submit)
- `errors.INVALID_FIELD_PATH` — `400` — a `jsonPath` is not valid JSON Path syntax (missing `$.` leader, bracket-quoted access, empty/trailing segment, disallowed character), or references field paths absent from the model's locked schema, or a `lifecycle` condition names an unknown meta filter field, or an `array` clause's path does not end in `[*]` or has another `[*]` before it; the response detail names each offending path and why
- `errors.CONDITION_TYPE_MISMATCH` — `400` — an operand has no type on its field that the operator applies to: a number on a text field or a quoted number on a number field, a date in the format of a type the field does not declare, a string or pattern operator on a field that does not declare `STRING` (`creationDate`/`lastUpdateTime` included), an ordering or range operator on a boolean or a UUID, range bounds of two types, or any operand on a field that declares no type but null; see `predicates`
- `errors.INVALID_CONDITION` — `400` — a body that does not parse as a condition, or a condition that fails a structural or shape check: an unknown or missing `operatorType`, an operator written twice (two of `operatorType`, `operator`, `operation`), a member name its clause does not declare (another letter case included) or written twice, a missing or `null` operand on an operator that takes one (every operator except `IS_NULL` and `NOT_NULL`), an object/complex operand, a `BETWEEN`/`BETWEEN_INCLUSIVE` value that is not a two-element array of two non-null scalar bounds, an array operand on an operator other than `BETWEEN`/`BETWEEN_INCLUSIVE`, a malformed `LIKE`/`MATCHES_PATTERN` operand, a number operand too large to read (refused at the type step), an `array` clause that has no `operatorType` or tests no position (`values` missing, empty or all `null`), an object entry in an `array` clause's `values`, a condition that tests more than 10,000 entries (an `array` clause counts one per entry in `values`, `null` entries included; a `function` clause counts one plus the entries of its pre-check; every other clause counts one), or a `function` clause at any depth (criteria only — see `predicates`)
- `errors.BAD_REQUEST` — `400` — an unreadable request body, invalid limit/pageSize/pageNumber (a body that does not parse as a condition is `errors.INVALID_CONDITION`, not this), result retrieval on a job that has not finished `SUCCESSFUL`
- `errors.SERVER_ERROR` — `500` — the target model's schema could not be loaded or parsed, so the condition could not be checked against it. The request fails with a ticket id and no result set: a condition on a data field is answered only against the field's declared types, and without them no answer is correct. HTTP and gRPC fail alike — over gRPC it is an envelope error, never an empty stream. A condition built only of `lifecycle` clauses needs no schema and is unaffected

## EXAMPLES

**Synchronous search — match by field value:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"type":"simple","jsonPath":"$.category","operatorType":"EQUALS","value":"physics"}' \
  "http://localhost:8080/api/search/direct/nobel-prize/1"
```

**Synchronous search — match by lifecycle state:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"type":"lifecycle","field":"state","operatorType":"EQUALS","value":"APPROVED"}' \
  "http://localhost:8080/api/search/direct/nobel-prize/1"
```

**Synchronous search — AND group:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "type": "group",
    "operator": "AND",
    "conditions": [
      {"type":"simple","jsonPath":"$.year","operatorType":"EQUALS","value":"2024"},
      {"type":"lifecycle","field":"state","operatorType":"EQUALS","value":"NEW"}
    ]
  }' \
  "http://localhost:8080/api/search/direct/nobel-prize/1"
```

**Synchronous search at point in time with limit:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"type":"group","operator":"AND","conditions":[]}' \
  "http://localhost:8080/api/search/direct/nobel-prize/1?pointInTime=2025-08-01T00:00:00Z&limit=100"
```

**Submit async search:**

```
JOB_ID=$(curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"type":"simple","jsonPath":"$.year","operatorType":"EQUALS","value":"2024"}' \
  "http://localhost:8080/api/search/async/nobel-prize/1" | tr -d '"')
```

**Poll async job status:**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/search/async/$JOB_ID/status"
```

**Retrieve async results (page 0):**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/search/async/$JOB_ID?pageNumber=0&pageSize=500"
```

**Cancel an async job:**

```
curl -s -X PUT \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/search/async/$JOB_ID/cancel"
```

## SEE ALSO

- crud
- models
- analytics
- predicates
- workflows
- errors.MODEL_NOT_FOUND
- errors.SEARCH_JOB_NOT_FOUND
- errors.SEARCH_JOB_ALREADY_TERMINAL
- errors.SEARCH_RESULT_LIMIT
- errors.SEARCH_QUEUE_FULL
- errors.POINT_IN_TIME_AFTER_CONSISTENCY_TIME
- errors.CONSISTENCY_TIME_UNAVAILABLE
- errors.INVALID_FIELD_PATH
- errors.CONDITION_TYPE_MISMATCH
- errors.INVALID_CONDITION
- openapi
