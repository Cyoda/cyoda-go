---
topic: crud
title: "crud — entity lifecycle API"
stability: stable
see_also:
  - models
  - search
  - workflows
  - errors.ENTITY_NOT_FOUND
  - errors.ENTITY_MODIFIED
  - errors.MODEL_NOT_FOUND
  - errors.MODEL_NOT_LOCKED
  - errors.VALIDATION_FAILED
  - errors.INCOMPATIBLE_TYPE
  - errors.CONFLICT
  - errors.POINT_IN_TIME_AFTER_CONSISTENCY_TIME
  - errors.CONSISTENCY_TIME_UNAVAILABLE
  - errors.TRANSACTION_TIMEOUT
  - errors.TRANSITION_NOT_FOUND
  - errors.WORKFLOW_FAILED
  - errors.NO_COMPUTE_MEMBER_FOR_TAG
  - errors.UNIQUE_VIOLATION
  - errors.INVALID_UNIQUE_KEY
  - errors.INVALID_UNIQUE_KEY_DEFINITION
  - messages
  - openapi
  - cli.index
---

# crud

## NAME

crud — entity create, read, update, delete, and transition REST API.

## SYNOPSIS

```
POST   /api/entity/{format}/{entityName}/{modelVersion}
POST   /api/entity/{format}
GET    /api/entity/{entityId}
PUT    /api/entity/{format}/{entityId}
PUT    /api/entity/{format}/{entityId}/{transition}
PUT    /api/entity/{format}
PATCH  /api/entity/{format}/{entityId}
PATCH  /api/entity/{format}/{entityId}/{transition}
DELETE /api/entity/{entityId}
DELETE /api/entity/{entityName}/{modelVersion}
GET    /api/entity/{entityName}/{modelVersion}
GET    /api/entity/{entityId}/changes
GET    /api/entity/{entityId}/transitions
GET    /api/entity/consistency-time
GET    /api/entity/stats
GET    /api/entity/stats/states
GET    /api/entity/stats/{entityName}/{modelVersion}
GET    /api/entity/stats/states/{entityName}/{modelVersion}
POST   /api/entity/stats/{entityName}/{modelVersion}/query
GET    /api/platform-api/entity/fetch/transitions
```

Context path prefix is `CYODA_CONTEXT_PATH` (default `/api`). All endpoints require `Authorization: Bearer <token>` except when `CYODA_IAM_MODE=mock`.

## DESCRIPTION

Entities are instances of models. Each entity has a UUID, a model reference (`entityName`, `modelVersion`), and a lifecycle state managed by the workflow engine. Creating an entity requires the referenced model to be in `LOCKED` state. All write operations run within a Cyoda transaction and return a `transactionId` alongside the affected entity IDs.

Body size limit on all write endpoints: 10 MiB.

A response may carry `Cyoda-Warning` headers: one per warning the request raised, such as the default-workflow fallback or a compute member's warning. See `cyoda help errors` (WARNINGS) for the encoding and the bounds.

## ENDPOINTS

**POST /api/entity/{format}/{entityName}/{modelVersion}** — Create a single entity

- `format` (path): `JSON` or `XML`
- `entityName` (path): string — model name
- `modelVersion` (path): int32
- `transactionWindow` (query, optional): int32, default `100`, max `1000` — applies only when the request body is a JSON array. Maximum entities per transactional batch. Values outside (0, 1000] are rejected with `400 BAD_REQUEST`. Array bodies exceeding the window are split into multiple transactional batches committed sequentially; each chunk is one transaction. The response is then an array with one element per chunk in commit order; chunks committed before any later failure remain durable. On a request that joins an open transaction (a compute node's callback made with the transaction token) `transactionWindow` is rejected with `400`, whatever the body, and the collection is never split: it runs as one unit, so a failure in any item fails the request — the transaction's owner commits it or not.
- `transactionTimeoutMillis` (query, optional): int64 — maximum time the server may spend before the first commit. Exceeding it rolls back and fails with `408 errors.TRANSACTION_TIMEOUT`; nothing is committed. On a chunked write, only the first chunk is covered — expiry after that surfaces as a `TRANSACTION_TIMEOUT` element in the per-chunk response, not a 408. Rejected with `400` on a request that joins an open transaction. Absent means no server-side timeout.

If the request body is a JSON array, each element is treated as a separate entity of the same model and the collection-create chunking contract applies (see `transactionWindow` above and the `POST /api/entity/{format}` partial-success shape below).

Response: `200 OK`, `application/json`. Single-object body returns a one-element array; an array body returns one element per committed chunk in commit order:

```json
[{
  "transactionId": "cb91fa80-d4a8-11ee-a357-ae468cd3ed16",
  "entityIds": ["74807f00-ed0d-11ee-a357-ae468cd3ed16"]
}]
```

**POST /api/entity/{format}** — Create a collection (mixed models)

- `format` (path): `JSON` or `XML`
- `transactionWindow` (query, optional): int32, default `100`, max `1000` — maximum entities per transactional batch. Values outside (0, 1000] are rejected with `400 BAD_REQUEST`. Collections exceeding the window are split into multiple transactional batches committed sequentially; each chunk is one transaction. The response is an array with one element per chunk in commit order. On a request that joins an open transaction (a compute node's callback made with the transaction token) `transactionWindow` is rejected with `400`, whatever the body, and the collection is never split: it runs as one unit, so a failure in any item fails the request — the transaction's owner commits it or not.
- `transactionTimeoutMillis` (query, optional): int64 — maximum time the server may spend before the first commit. Exceeding it rolls back and fails with `408 errors.TRANSACTION_TIMEOUT`; nothing is committed. On a chunked write, only the first chunk is covered — expiry after that surfaces as a `TRANSACTION_TIMEOUT` element in the per-chunk response, not a 408. Rejected with `400` on a request that joins an open transaction. Absent means no server-side timeout.

**IMPORTANT — `payload` is a JSON-encoded string, not an object.**

The `payload` field must be a string containing the JSON-encoded entity body, not a nested JSON object. This is a deliberate API contract — it preserves the payload as an opaque blob through the pipeline.

Correct: `"payload": "{\"category\":\"physics\"}"`
Wrong:   `"payload": {"category":"physics"}`   (will be rejected with `errors.BAD_REQUEST`)

Request body: JSON array of `CreatePayload` objects:

```json
[
  {
    "model": { "name": "nobel-prize", "version": 1 },
    "payload": "{\"category\":\"physics\",\"year\":\"2024\"}"
  }
]
```

Each item may reference a different model. The collection is committed in transactional batches of at most `transactionWindow` items. Within a single chunk the create is all-or-nothing; chunks committed before any later failure remain durable.

Response: `200 OK`, `application/json`, `EntityTransactionResponse` array — one element per committed chunk in commit order:

```json
[{
  "transactionId": "cb91fa80-d4a8-11ee-a357-ae468cd3ed16",
  "entityIds": [
    "74807f00-ed0d-11ee-a357-ae468cd3ed16",
    "72428380-0704-11ef-a357-ae468cd3ed16"
  ]
}]
```

**Partial-success on chunk failure.** If a later chunk fails after earlier chunks have committed, the response is still HTTP 200 carrying the durable chunks plus an error element marking the failed chunk's index. Subsequent chunks are not attempted.

```json
[
  { "transactionId": "tx-0", "entityIds": ["..."] },
  { "transactionId": "tx-1", "entityIds": ["..."] },
  { "error": { "code": "MODEL_NOT_FOUND", "message": "...", "chunkIndex": 2 } }
]
```

When the very first chunk fails (no durable progress), the response is the standard `application/problem+json` error envelope instead (4xx, or 5xx for a server-side failure).

**GET /api/entity/{entityId}** — Read a single entity by UUID

- `entityId` (path): UUID string
- `pointInTime` (query, optional): RFC 3339 date-time — load entity state at this instant; must be at or before the consistency time (see POINT-IN-TIME SEMANTICS)
- `transactionId` (query, optional): UUID — load the entity as this transaction left it: the one version the transaction committed. Committed transactions only: a transaction that has not committed (also when the request joins it), never wrote the entity, or deleted it answers `404 ENTITY_NOT_FOUND`

`pointInTime` and `transactionId` are mutually exclusive; supplying both returns `400 BAD_REQUEST`.

Response: `200 OK`, `application/json`:

```json
{
  "type": "ENTITY",
  "data": { "category": "physics", "year": "2024" },
  "meta": {
    "id": "74807f00-ed0d-11ee-a357-ae468cd3ed16",
    "modelKey": { "name": "nobel-prize", "version": 1 },
    "state": "NEW",
    "creationDate": "2025-08-01T10:00:00Z",
    "lastUpdateTime": "2025-08-01T10:00:00Z",
    "transactionId": "cb91fa80-d4a8-11ee-a357-ae468cd3ed16",
    "transitionForLatestSave": "loopback"
  }
}
```

**PUT /api/entity/{format}/{entityId}** — Update a single entity (loopback transition)

- `format` (path): `JSON` or `XML`
- `entityId` (path): UUID
- `If-Match` (header, optional): transaction ID of last read — optimistic concurrency; if the entity was modified since, returns `412 Precondition Failed`
- `transactionTimeoutMillis` (query, optional): int64 — maximum time the server may spend before the first commit. Exceeding it rolls back and fails with `408 errors.TRANSACTION_TIMEOUT`; nothing is committed. On a chunked write, only the first chunk is covered — expiry after that surfaces as a `TRANSACTION_TIMEOUT` element in the per-chunk response, not a 408. Rejected with `400` on a request that joins an open transaction. Absent means no server-side timeout.

Request body: the entity's new JSON/XML payload, which replaces the stored data. The body is required: an empty body is refused with `400 BAD_REQUEST` and nothing is committed. To run the loopback, or fire a transition, without changing the data, send `PATCH` with the empty patch `{}`.

Response: `200 OK`, `application/json`:

```json
{
  "transactionId": "733e7180-c055-11ef-a357-ae468cd3ed16",
  "entityIds": ["cdcff600-bab1-11ee-a357-ae468cd3ed16"]
}
```

**PUT /api/entity/{format}/{entityId}/{transition}** — Update a single entity with a named transition

- `format` (path): `JSON` or `XML`
- `entityId` (path): UUID
- `transition` (path): string — the name of a transition of the entity's current state. Any transition that is not `disabled` and has no `schedule` can be named, whether its `manual` is `true` or `false`: `manual` decides only whether the engine fires the transition on its own (see `cyoda help workflows`, TRANSITIONS)
- `If-Match` (header, optional): transaction ID
- `transactionTimeoutMillis` (query, optional): int64 — maximum time the server may spend before the first commit. Exceeding it rolls back and fails with `408 errors.TRANSACTION_TIMEOUT`; nothing is committed. On a chunked write, only the first chunk is covered — expiry after that surfaces as a `TRANSACTION_TIMEOUT` element in the per-chunk response, not a 408. Rejected with `400` on a request that joins an open transaction. Absent means no server-side timeout.

Request body: the entity's new JSON/XML payload, required as on the loopback update above.

Response: `200 OK`, same shape as loopback update.

**PUT /api/entity/{format}** — Update a collection (mixed entities)

- `format` (path): `JSON` (only supported format today; single-item PUT endpoints still accept XML)
- `transactionWindow` (query, optional): int32, default `100`, max `1000` — maximum entities per transactional batch. Values outside (0, 1000] are rejected with `400 BAD_REQUEST`. Collections exceeding the window are split into multiple transactional batches committed sequentially; each chunk is one transaction. The response is an array with one element per chunk in commit order; chunks committed before any later failure remain durable. On a request that joins an open transaction (a compute node's callback made with the transaction token) `transactionWindow` is rejected with `400`, whatever the body, and the collection is never split: it runs as one unit, so a failure in any item fails the request — the transaction's owner commits it or not.
- `transactionTimeoutMillis` (query, optional): int64 — maximum time the server may spend before the first commit. Exceeding it rolls back and fails with `408 errors.TRANSACTION_TIMEOUT`; nothing is committed. On a chunked write, only the first chunk is covered — expiry after that surfaces as a `TRANSACTION_TIMEOUT` element in the per-chunk response, not a 408. Rejected with `400` on a request that joins an open transaction. Absent means no server-side timeout.

**IMPORTANT — `payload` is a JSON-encoded string, not an object.**

The `payload` field in each update item must be a string containing the JSON-encoded entity body, not a nested JSON object (same contract as collection create).

Correct: `"payload": "{\"category\":\"physics\"}"`
Wrong:   `"payload": {"category":"physics"}`   (will be rejected with `errors.BAD_REQUEST`)

Each item may also carry an optional `ifMatch` field — the entity's last-known `meta.transactionId` from a prior read. Items with `ifMatch` get a per-item cross-request optimistic-concurrency precondition: if the entity has been modified since, the item is rejected with `code=ENTITY_MODIFIED` and surfaces in the chunk's `failed` array, **without rolling the chunk back**. Items in the same chunk without `ifMatch` (or with a still-valid one) commit as usual. This mirrors the `If-Match` header on the single-item PUT endpoints, scoped per-item. A body holding text no storage backend can keep — U+0000, an unpaired surrogate, or bytes that are not valid UTF-8 — in an item's `id`, `transition` or `ifMatch` is refused whole with `400 BAD_REQUEST` before any item runs, as an item's payload holding it is: those fields reach the item's audit events, which cannot hold U+0000 on PostgreSQL.

Request body: JSON array of update items:

```json
[
  {
    "id": "8824c480-c166-11ee-9e63-ae468cd3ed16",
    "payload": "{\"category\":\"physics\",\"year\":\"2024\"}",
    "transition": "UPDATE",
    "ifMatch": "733e7180-c055-11ef-a357-ae468cd3ed16"
  }
]
```

Failure handling within a chunk:

- **Per-item `ENTITY_MODIFIED` (only when `ifMatch` is supplied):** the item surfaces in `failed[]`; siblings still commit; the chunk's `transactionId` is reported. Per-item ENTITY_MODIFIED conflicts surface inside the `200` response body via the `failed[]` array, **not** as a `4xx` envelope. Inspect `failed[]` to detect them. The `4xx` envelope is reserved for chunk-wide failures, conflicts among them: `409 CONFLICT` (retryable) when another transaction committed a change to an item's entity after the chunk read it, or a processor's joined callback lost a write race; `412 ENTITY_MODIFIED` when another transaction changed an item's entity while a `COMMIT_BEFORE_DISPATCH` processor's callout ran. A conflict is never isolated to its item.
- **Any other per-item failure** (missing entity, validation, non-conflict engine error): the entire chunk rolls back, matching the pre-existing contract. Earlier chunks remain durable; if the first chunk fails the response is a standard `application/problem+json` envelope (4xx, or 5xx for a server-side failure).

Each per-item `ENTITY_MODIFIED` is also reflected in the entity's state-machine audit log: the engine emits a paired `STATE_MACHINE_START` plus `TRANSITION_ABORTED` event (with `data.reason = "ENTITY_MODIFIED"`, `data.transition` — absent on a loopback, which has no transition — `data.expectedTxId`, and `data.actualTxId`) so consumers can correlate the failure cleanly without orphaned start events.

Response: `200 OK`, `application/json`, `EntityTransactionResponse` array — one element per committed chunk in commit order. The optional `failed` array is omitted on chunks with no per-item `ENTITY_MODIFIED` failures:

```json
[
  {
    "transactionId": "733e7180-c055-11ef-a357-ae468cd3ed16",
    "entityIds": ["8824c480-c166-11ee-9e63-ae468cd3ed16"],
    "failed": [
      {
        "entityId": "31134900-d9cb-11ee-9e63-ae468cd3ed16",
        "error": {
          "code": "ENTITY_MODIFIED",
          "message": "entity has been modified since last read",
          "itemIndex": 1
        }
      }
    ]
  }
]
```

`itemIndex` is the failing item's zero-based position within its chunk's request slice (per-chunk relative). When every item in a chunk fails its `ifMatch` precondition, the chunk still commits as a zero-write transaction — `entityIds` is empty, `failed[]` lists every item, and `transactionId` remains meaningful for audit correlation.

**PATCH /api/entity/{format}/{entityId}** — Partial update of a single entity (loopback transition)

- `format` (path): `JSON` only — Merge Patch is JSON-only by RFC 7386; `XML` ⇒ `415 Unsupported Media Type`
- `entityId` (path): UUID
- `Content-Type` (header, required): `application/merge-patch+json` (RFC 7386 merge patch, implemented) or `application/json-patch+json` (RFC 6902, returns `501 Not Implemented`); any other value ⇒ `415 Unsupported Media Type`
- `If-Match` (header, required in some form): see the three-state list below
- `transactionTimeoutMillis` (query, optional): int64 — maximum time the server may spend before the first commit. Exceeding it rolls back and fails with `408 errors.TRANSACTION_TIMEOUT`; nothing is committed. On a chunked write, only the first chunk is covered — expiry after that surfaces as a `TRANSACTION_TIMEOUT` element in the per-chunk response, not a 408. Rejected with `400` on a request that joins an open transaction. Absent means no server-side timeout.

Request body: a sparse JSON object (the patch document). The patch is applied to the **stored** entity payload using RFC 7386 merge semantics:

- A key present in the patch with a non-null value overwrites the target key.
- A key whose value is itself an object merges recursively.
- A key present in the patch with an explicit `null` value deletes that key from the stored payload.
- Arrays are replaced wholesale — there are no element-level operations.
- The empty patch `{}` is a valid no-op merge: the data is unchanged, but the request still commits a new transaction and runs the loopback. On the named-transition route it fires that transition. This is how to fire a transition without changing the data; `PUT` refuses an empty body.

**If-Match precondition (required).** Unlike `PUT`, where omitting `If-Match` means unconditional replace, PATCH requires `If-Match` to be present in some form, because the merge is applied relative to a base the caller read; silently patching a stale base risks lost updates. The token is the `meta.transactionId` from the caller's last `GET` of this entity — the same field the existing `PUT` `If-Match` uses.

Three states are accepted:

- `If-Match: "<transactionId>"` — Conditional: the stored entity's `transactionId` must still match; returns `412 Precondition Failed` if it has moved since the caller's read.
- `If-Match: *` — Unconditional opt-out: merge onto current state regardless of version (entity must exist); a concurrent-writer race can still surface as `409` (see below).
- Absent or empty — returns `428 Precondition Required`; the response body explains the two valid choices. An empty value names no version, so it is not a request for last-writer-wins; only `*` is.

Response: `200 OK`, same shape as the single-item PUT update.

**PATCH /api/entity/{format}/{entityId}/{transition}** — Partial update of a single entity with a named transition

- `format` (path): `JSON` only
- `entityId` (path): UUID
- `transition` (path): string — the name of a transition of the entity's current state, under the same rule as the named-transition `PUT`: any transition that is not `disabled` and has no `schedule`, whatever its `manual`
- `Content-Type` (header, required): same two-value list as the loopback form
- `If-Match` (header, required in some form): same three-state list as the loopback form
- `transactionTimeoutMillis` (query, optional): int64 — maximum time the server may spend before the first commit. Exceeding it rolls back and fails with `408 errors.TRANSACTION_TIMEOUT`; nothing is committed. On a chunked write, only the first chunk is covered — expiry after that surfaces as a `TRANSACTION_TIMEOUT` element in the per-chunk response, not a 408. Rejected with `400` on a request that joins an open transaction. Absent means no server-side timeout.

The merge patch is applied first; the named transition's processors then run on the merged state and may further mutate the entity. Response: `200 OK`, same shape as the loopback form.

**Two behaviours to be aware of:**

1. **Strict validation.** The merged result is validated strictly against the model schema — the model is never extended, regardless of its `ChangeLevel`. A PATCH cannot introduce a field that the schema does not already allow, even when the model is in an extend-permitting mode. To add a genuinely new field, use `PUT` (which may extend the schema), then PATCH thereafter.

2. **Processors run after the merge.** Under a named transition, the transition's processors run on the merged entity state and may overwrite fields the patch set. The observable result of a patch with a named transition is not guaranteed to retain the patched values when the transition has mutating processors. This is the same ordering as `PUT` plus a named transition.

**Partial-update error codes:**

- `404 Not Found` — entity does not exist
- `409 Conflict` (retryable) — a concurrent writer committed between the in-transaction base read and this save (read-set conflict at commit); may occur even with `If-Match: *`; caller may retry
- `412 Precondition Failed` — `If-Match: "<transactionId>"` supplied and the stored `transactionId` differs; see `errors.ENTITY_MODIFIED`
- `415 Unsupported Media Type` — `XML` format, or a `Content-Type` other than the two patch media types
- `428 Precondition Required` — no `If-Match` header present, or an empty one
- `501 Not Implemented` — `Content-Type: application/json-patch+json` (RFC 6902 is recognised but not yet implemented)
- Standard `4xx` domain errors — the **merged result** fails strict schema validation (full domain detail + error code)

**DELETE /api/entity/{entityId}** — Delete a single entity by UUID

- `entityId` (path): UUID

Response: `200 OK`, `application/json`:

```json
{
  "id": "a2242880-8d30-11ef-9e63-ae468cd3ed16",
  "modelKey": {
    "name": "nobel-prize",
    "version": 4
  },
  "transactionId": "9fe62d00-a727-11ef-9e63-ae468cd3ed16"
}
```

**DELETE /api/entity/{entityName}/{modelVersion}** — Delete entities for a model (conditional)

- `entityName` (path): string
- `modelVersion` (path): int32
- `transactionSize` (query, optional): int32 — when set, matched entities (including a delete-all with no condition) are deleted in version-guarded batches of this size instead of one transaction. Batches already committed stay durable if a later batch fails. A per-id version mismatch (the entity changed after selection) or a batch's failure — one entity's failure fails its whole batch, which deletes nothing — is reported per-id in `deleteResult.idToError`; only a batch that met a write conflict is run again. Rejected with `400` on a request that joins an open transaction. Absent means a single transaction. Without `pointInTime`, the batched delete re-selects before each batch; if matching entities keep being created it is stopped at its batch cap and fails `409 DELETE_NOT_CONVERGED` (retryable), with the batches already committed left deleted.
- `pointInTime` (query, optional): RFC 3339 — select the entities that existed at this instant (committed state; the ambient transaction is ignored) and delete their current rows. Absent means the current committed state. Must be at or before the consistency time. An entity selected at the instant but already gone is reported in `deleteResult.idToError`.
- `verbose` (query, optional): boolean, default `false` — when `true`, the response `ids` array lists every entity ID the delete attempted (an empty body lists them too); an ID whose delete failed also appears in `deleteResult.idToError`; on a large model this enumerates every entity of the model in one response.

Request body: optional `QueryConditionDto` (same condition DSL as `/search/*`). When the body is absent or empty, all entities of the model are deleted.

Response: `200 OK`, `application/json`:

```json
{
  "entityModelClassId": "022d9200-0cf0-11ef-9e63-ae468cd3ed16",
  "ids": ["ffef9680-26e6-11ef-9e63-ae468cd3ed16"],
  "deleteResult": {
    "numberOfEntitites": 4,
    "numberOfEntititesRemoved": 3,
    "idToError": {
      "cecbe400-7402-11ef-9e63-ae468cd3ed16": "Some error message"
    }
  }
}
```

`deleteResult.numberOfEntitites` is the count of entities matched by the condition (or total when no condition). `deleteResult.numberOfEntititesRemoved` is the count actually removed (lower when an entity was already gone, was changed since it was selected, or was in a failed batch). Without `transactionSize` the delete is one transaction and is atomic: an entity already gone (a `pointInTime` selection) is reported in `idToError`, and any other failure to delete one entity fails the whole request with its error, deleting nothing. With `transactionSize` each batch is atomic the same way: a failed batch deletes nothing and its error is reported in `idToError` for each of its other entities (an entity gone or changed keeps its own entry), and the other batches still run. In a request that joins another request's transaction (a compute node's callback), the delete commits and rolls back nothing itself: the owner's transaction commits or rolls back as a whole. A joined delete that fails keeps nothing, and does not fail the owner: the compute member's processor decides whether to fail. An entity reported in `idToError` does not fail the request. Returns `400 INVALID_CONDITION` on a malformed condition body, `400 INVALID_FIELD_PATH` for a condition path the model does not declare, and `400 CONDITION_TYPE_MISMATCH` when a condition's operand has no type on its field that the operator applies to, such as `EQUALS "7"` on a number field (see `predicates`), and `400 BAD_REQUEST` for a body over 10 MiB; nothing is deleted in each case.

**GET /api/entity/{entityName}/{modelVersion}** — List all entities for a model (paginated)

- `entityName` (path): string
- `modelVersion` (path): int32
- `pageSize` (query, optional): int32, default `20`
- `pageNumber` (query, optional): int32, default `0`
- `pointInTime` (query, optional): RFC 3339 — return entities as they existed at this instant (as-at, inclusive); must be at or before the consistency time. Pages taken without it are read at different moments — see POINT-IN-TIME SEMANTICS for consistent paging

Response: `200 OK`, `application/json`, array of entity envelopes (same shape as single-entity GET). Returns `404 MODEL_NOT_FOUND` when the model is not registered for the calling tenant. Order is stable and deterministic; the specific order is storage-engine-specific (entity-ID based) — see `docs/plugins/*.md` for each backend's canonical order.

**GET /api/entity/{entityId}/changes** — Get entity change history metadata

- `entityId` (path): UUID
- `pointInTime` (query, optional): RFC 3339 — view history as it existed at this time; must be at or before the consistency time. The history lists committed changes only, also when the request joins a transaction

Response: `200 OK`, `application/json`, array of change entries in reverse-chronological order (newest first). The array holds at most 1000 entries, the newest ones, so the newest entry is always the first. A transaction records one version of each entity it writes, however often it wrote the entity, so each transaction that changed the entity has one entry:

```json
[
  {
    "changeType": "UPDATE",
    "timeOfChange": "2025-08-02T09:00:00Z",
    "user": "alice",
    "attributedKind": "user",
    "executedBy": {"id": "GC2693985CC61NUU", "kind": "service"},
    "transition": "submit",
    "transactionId": "733e7180-c055-11ef-a357-ae468cd3ed16"
  },
  {
    "changeType": "CREATE",
    "timeOfChange": "2025-08-01T10:00:00Z",
    "user": "K3V0Q8B1D2E4F6G7",
    "attributedKind": "service",
    "executedBy": {"id": "K3V0Q8B1D2E4F6G7", "kind": "service"},
    "transition": "loopback",
    "transactionId": "cb91fa80-d4a8-11ee-a357-ae468cd3ed16"
  }
]
```

- `changeType`: `CREATE`, `UPDATE`, or `DELETE`
- `user`: the attributed principal's id — who the change is for; `attributedKind`: its kind (`user`, `service` or `system`)
- `executedBy`: `{id, kind}` — who made the change. The first entry above is an on-behalf-of write for the user `alice`, executed by the on-behalf-of client; the second is a client's own write. `attributedKind` and `executedBy` are absent on a change recorded without attribution. See `cyoda help auth integration` for every case.
- `transition`: the transition the version was saved by — the name of the transition the request named; `loopback` for a save that named none (a create, an update without a transition, a collection item without one); the name of the scheduled transition for a scheduled firing. Absent on a `DELETE` entry. It is the version's `meta.transitionForLatestSave` (see ENTITY ENVELOPE). When a transaction writes the entity more than once, it is the name its last write carries. It records only the transition the request named, not the automated transitions the run made after it (see `cyoda help audit`, *Recording*). The first entry above is an update that named `submit`; the second is a create.
- `transactionId`: the transaction that committed the version. Absent on a `DELETE` entry

Over gRPC, `EntityChangesMetadataGetRequest` returns the same fields — `user`, `attributedKind`, `executedBy` and `transition` — in each change's `changeMeta`, with the same 1000-entry limit.

**GET /api/entity/{entityId}/transitions** — List available transitions for an entity

- `entityId` (path): UUID
- `pointInTime` (query, optional): RFC 3339 — must be at or before the consistency time
- `transactionId` (query, optional): UUID — derive point-in-time from transaction submit time. The transaction must belong to the caller's tenant; an unknown or foreign transaction ID returns `400 BAD_REQUEST`.

`pointInTime` and `transactionId` are mutually exclusive; supplying both returns `400 BAD_REQUEST`. When neither is provided, the current state is used. A `transactionId` is fenced like a `pointInTime`, at the transaction's commit instant.

The submit time a `transactionId` resolves to is the transaction's commit instant, recorded durably: **any node** can resolve it, including after a restart, not only the node that ran the transaction. It is retained for one hour after the commit; an id older than that is no longer resolvable and answers `400 BAD_REQUEST`.

Response: `200 OK`, `application/json`, array of the names of the transitions a client can name on a save from the entity's current state: every transition of that state that is not `disabled` and has no `schedule`, whatever its `manual`, in declaration order. A state with none answers `[]`.

The names come from the workflow the entity's criterion selects — the same definition a subsequent transition will run (see `cyoda help workflows`, *Workflow-level selection*). Because selection is evaluated here, this read makes the callouts that the workflow criteria need — one per function condition evaluation reaches — and carries the same failure modes as a write: `400 WORKFLOW_FAILED` when a criterion cannot be evaluated or a compute member answers `success: false`, and the callout's own `503` when a callout fails (`NO_COMPUTE_MEMBER_FOR_TAG` when no compute member is connected for a function condition's tags). The request fails rather than answering from a different workflow. The read records no audit events.

**GET /api/platform-api/entity/fetch/transitions** — List available transitions (platform-api format)

- `entityClass` (query, required): string in `Name.Version` format, e.g., `Offer.1`
- `entityId` (query, required): UUID string

Response: `200 OK`, `application/json`, the same list as `GET /api/entity/{entityId}/transitions`: the names of the transitions a client can name on a save from the entity's current state.

**GET /api/entity/consistency-time** — The current consistency time

No parameters. Response: `200 OK`, `application/json`: `{"consistencyTime": "2026-10-05T14:03:07.123456Z"}`, at the store's full precision (microseconds on sqlite and postgres, nanoseconds on memory). Errors: `503 CONSISTENCY_TIME_UNAVAILABLE` (retryable), `503 STORAGE_UNAVAILABLE`. See POINT-IN-TIME SEMANTICS.

**GET /api/entity/stats** — Entity count statistics across all models

- `pointInTime` (query, optional): RFC 3339 — count entities, each in the state it had at this instant; must be at or before the consistency time. The three other `GET` stats endpoints accept it too

Response: `200 OK`, `application/json`:

```json
[
  { "modelName": "nobel-prize", "modelVersion": 1, "count": 42 },
  { "modelName": "family-member", "modelVersion": 3, "count": 7 }
]
```

**GET /api/entity/stats/states** — Entity count by state across all models

- `pointInTime` (query, optional): as above
- `states` (query, optional): comma-separated list of state names to filter by; maximum 1000 entries

Response: `200 OK`, `application/json`:

```json
[
  { "modelName": "nobel-prize", "modelVersion": 1, "state": "NEW", "count": 10 },
  { "modelName": "nobel-prize", "modelVersion": 1, "state": "APPROVED", "count": 32 }
]
```

**GET /api/entity/stats/{entityName}/{modelVersion}** — Entity count for a specific model

- `entityName` (path): string
- `modelVersion` (path): int32
- `pointInTime` (query, optional): as above

Response: `200 OK`, `application/json`, single `ModelStatsDto`. Returns `404 MODEL_NOT_FOUND` when the model is not registered for the calling tenant.

**GET /api/entity/stats/states/{entityName}/{modelVersion}** — Entity count by state for a specific model

- `entityName` (path): string
- `modelVersion` (path): int32
- `pointInTime` (query, optional): as above
- `states` (query, optional): list of state names to filter by; maximum 1000 entries

Response: `200 OK`, `application/json`, array of `ModelStateStatsDto`. Returns `404 MODEL_NOT_FOUND` when the model is not registered for the calling tenant.

**POST /api/entity/stats/{entityName}/{modelVersion}/query** — Grouped statistics with optional aggregations

Returns aggregate counts (and optional `sum`/`avg`/`min`/`max`/`stdev`) grouped by entity data fields and/or lifecycle state. Restricts the population by an optional `Condition` DSL predicate (same shape as `/search/*` — see the `search` topic). Supports `pointInTime` historical snapshots.

- `entityName` (path): string
- `modelVersion` (path): int32

Request body: `application/json`. Body size limit: 10 MiB (shared with `/search/*`).

```json
{
  "groupBy":      ["$.variantId", "state"],
  "condition":    { "type": "lifecycle", "field": "state", "operatorType": "NOT_EQUAL", "value": "shipped" },
  "aggregations": [
    { "op": "sum",   "field": "$.costPrice", "as": "totalCost" },
    { "op": "avg",   "field": "$.costPrice" },
    { "op": "stdev", "field": "$.costPrice" }
  ],
  "pointInTime":  "2026-06-14T12:00:00Z",
  "limit":        100
}
```

Request fields:

- `groupBy` (required, 1..N entries): each entry is the reserved token `"state"` or a scalar JSONPath (with the required `$.` leader). Order in the request determines order in the response's `groupKey` array. Duplicate entries → 400 `DUPLICATE_GROUP_BY`. A path outside the grammar below → 400 `INVALID_GROUP_BY_PATH`. A path the model does not declare → 400 `INVALID_FIELD_PATH`. A path the model declares only as an object or an array, or only as null, has no value to group by → 400 `INVALID_GROUP_BY_PATH`. A path that holds a scalar on some entities and an object or an array on others is accepted; an object or an array there is keyed `null`.
- `condition` (optional): the existing search `Condition` DSL (SimpleCondition, LifecycleCondition, GroupCondition with `AND`/`OR`/`NOT`, ArrayCondition). Omitted → match-all. A FunctionCondition at any depth → 400 `INVALID_CONDITION`; it is a criterion shape, not a search shape. See the `search` topic for the full DSL.
- `aggregations` (optional, 0..N): per entry, `op` ∈ {`sum`, `avg`, `min`, `max`, `stdev`}; `field` is a scalar JSONPath into the entity payload that declares a numeric type; optional `as` alias for the response key. When `as` is omitted the server synthesizes `<op>_<field>` with the leading `$.` stripped from the field (for example, `field: "$.costPrice"` → alias `sum_costPrice`). The server dedupes identical `(op, field)` pairs. Two aliases colliding on distinct `(op, field)` pairs → 400 `DUPLICATE_AGGREGATION_ALIAS`. A `field` the model does not declare → 400 `INVALID_FIELD_PATH`. A `field` that declares no numeric type (only text, dates, booleans, null, objects or arrays) has no number to aggregate → 400 `INVALID_AGGREGATION_FIELD`. A `field` that declares a numeric type and other types aggregates its stored numbers only.
- `pointInTime` (optional RFC 3339): historical snapshot, at or before the consistency time; absent = the current committed state.
- `limit` (optional positive int): top-N. Must be `≤ CYODA_STATS_GROUP_MAX` (default 10000); `> CYODA_STATS_GROUP_MAX` → 400 `INVALID_LIMIT`. Default = unlimited (up to the cardinality ceiling).

Response: `200 OK`, `application/json`, array of `GroupedStatsBucket`:

```json
[
  {
    "groupKey": [
      { "path": "$.variantId", "value": "1111" },
      { "path": "state",       "value": "available" }
    ],
    "count": 812,
    "aggregations": { "totalCost": 41200.00, "avg_costPrice": 50.74, "stdev_costPrice": 18.42 }
  },
  {
    "groupKey": [
      { "path": "$.variantId", "value": null },
      { "path": "state",       "value": "available" }
    ],
    "count": 3,
    "aggregations": { "totalCost": null, "avg_costPrice": null, "stdev_costPrice": null }
  }
]
```

Each bucket's `aggregations` map is keyed by either the explicit `as` alias or the synthesized `<op>_<field>` label. The `aggregations` map is omitted entirely when the request supplied no aggregations.

Sort order is backend-independent. The first key is `count`, descending. Buckets with the same count are ordered by `groupKey`, one dimension after the other, in this order: `null`, then `false`, `true`, then numbers by value, then strings. Strings are ordered first by their type on the dimension, in the order `YEAR`, `YEAR_MONTH`, `LOCAL_DATE`, `LOCAL_DATE_TIME`, `ZONED_DATE_TIME`, `LOCAL_TIME`, `STRING`. Inside one type they are ordered by meaning: a date or time chronologically, at full precision; text and the `state` token's keys by their bytes. So `9` comes before `10`, and `"2024-06-01T08:00:00Z"` comes before `"2024-06-01T08:00:00.5Z"`.

**JSONPath grammar.** Every JSONPath in `groupBy` and aggregation `field` is scalar-only, and is checked at the API boundary — before any storage backend runs — against:

```
path    = "$." segment ( "." segment )*
segment = 1*( ALPHA / DIGIT / "_" / "-" )      ; ASCII only
```

The `$.` leader is **required**: these are JSON Paths, and a bare `variantId` is not one. Everything outside the grammar is rejected with 400 `INVALID_GROUP_BY_PATH` (for `groupBy`) or 400 `INVALID_AGGREGATION_FIELD` (for aggregations): a missing leader, bracket-quoted property access (`$['country']`, `$.['country']` — write `$.country`), array subscripts of any form (`$.items[*]`, `$.items[0]`), recursive descent (`$..name`), filter expressions, leading/trailing/doubled dots, `$` on its own, whitespace, quotes, control bytes, and non-ASCII characters. There is no dotted spelling for an array position either: `$.items.0` is a valid path, but it names the field literally called `0` inside `items` — a field name may be entirely digits — not an array element. An array position is not addressable by `groupBy` or an aggregation `field` at all; group or aggregate on a scalar path instead.

This is the same grammar every storage backend enforces on its own query paths, so a request is accepted or rejected identically whichever execution path it takes. A `condition`'s `jsonPath` obeys a superset of this grammar: it additionally permits array subscripts (`$.items[*]`, `$.items[0]`), which a storage backend pushes down where it can and otherwise evaluates itself — see `cyoda help search`. A path is validated, never rewritten: the response's `groupKey` path echoes exactly what the request sent.

The reserved token `"state"` is accepted in `groupBy` only; it is a token, not a path, so it has no leading `$.` and refers to lifecycle state. There is no defined aggregate over lifecycle state, so `"state"` as an aggregation `field` is just an identifier missing its leader and is rejected.

**Aggregation operators.** Five operators: `sum`, `avg`, `min`, `max`, `stdev`. `stdev` is the sample standard deviation (divisor `n − 1`). Every operator, `min` and `max` included, aggregates JSON numbers only. A field value that is text — numeric-looking text such as `"7"` included — a boolean, an object, an array, `null` or absent is skipped, not read as zero; so is a number beyond the float64 range. A number is read as the nearest float64, so a number nearer to `0` than to the smallest float64, such as `1e-400`, is aggregated as `0`. An aggregate over no numbers is `null`, and so is `stdev` over fewer than two. The same values are aggregated on every backend, inside a transaction and at a point in time.

**Aggregate results.** An aggregate is answered whenever its true result is a finite number, also when a running value on the way to it is not (the average of `1e308` and `1e308` is `1e308`). A result beyond the float64 range, such as the sum of `1e308` and `1e308`, has no JSON form: the request fails with `500` and a ticket UUID, and no bucket is returned. An aggregate that is zero is answered as `0`, never `-0`. `sum`, `avg` and `stdev` are float64 results whose rounding depends on how the request is computed — in the store or by streaming — and on the order the entities are read in, so the same request can answer them with different rounding. Where values cancel, the difference can exceed the last digit: `1e16`, `1` and `-1e16` can sum to `1` or to `0`.

**Bucket keys.** A `groupBy` path's key is the stored value under its type, with its JSON type kept:

- A number is grouped by its value: `5`, `5.0` and `5e0` are one group, and so are `-0` and `0`. Its key is a JSON number, in one spelling per value. The spelling is exact and can have more digits than a `float64` holds: decode it without rounding to search with it.
- `true` and `false` are grouped by value. The key is `true` or `false`.
- Text (`STRING`) is grouped by its exact text. The key is the text.
- A `ZONED_DATE_TIME` is grouped by its instant, at full precision. The key is the instant in UTC with `Z`, with the seconds always written and a fraction only as far as it has digits: `"2024-06-01T08:00:00Z"`, `"2024-06-01T08:00:00.5Z"`. An instant whose year in UTC is before 0000 or after 9999 is written at the offset of the fewest whole hours that brings its year into 0000 to 9999.
- A value of another date or time type is grouped by its value, at full precision. The key is the type's ISO-8601 form, with the seconds always written where the type has them: `"2024-06-01"`, `"2024-06-01T10:00:00"`, `"10:00:00"`.
- `null`, an object, an array, or an absent value has the key `null`.

The type of a stored string is its type on the field (see `predicates`). So the number `5` and the string `"5"` are two buckets, and `"2024-06-01T10:00:00+02:00"` and `"2024-06-01T08:00:00Z"` are one bucket, with the key `"2024-06-01T08:00:00Z"`. The `"state"` token's key is the entity's lifecycle state. A key other than `null`, sent as the operand of `EQUALS` on the same path, selects exactly the entities of its bucket (on a node whose copy of the model is current; see `cyoda help models`, SCHEMA EXTENSION). For the `null` bucket, `IS_NULL` selects its null and absent members, not those that hold an object or an array.

**In-transaction behavior.** Calls made under an active transaction (the request carried a transaction context) route through the streaming-tally path via `EntityStore.Iterate`. The native `GroupedAggregator` pushdown is skipped in this case to preserve read-your-writes semantics. Per backend:

- **memory and sqlite** — Inside a transaction, sqlite streams one merged cursor (committed snapshot on the reader connection plus the transaction's own buffered writes, staged deletes suppressed); memory walks a pointer snapshot of the merged view. Neither copies entity payloads beyond the rows it yields, and `trackingRead` records only yielded rows. Non-tx, non-PIT sqlite queries the live `entities` table directly, with the pushed part of the condition as its WHERE clause (no snapshot involved); non-tx with `pointInTime` it reads the entities unchanged since the instant from `entities` and the others from `entity_versions`. A `pointInTime` read is committed-only: it ignores the ambient transaction and its buffer, by contract (see POINT-IN-TIME SEMANTICS). Outside a transaction, `GroupedAggregate` pushes a point-in-time read down: it counts in the store the entities as they were at the instant, without those deleted by then, so no entity document is streamed out. On sqlite, exceptions stream through `Iterate` at the instant, committed-only: a `stdev` aggregation, and a condition with a residual the SQL cannot apply. The pushdown is skipped in-tx, so the service streams the tally over `Iterate`, which honours RYW without a `pointInTime`.
- **postgres** — in-tx and non-PIT, `Iterate` selects from the live `entities` table on the transaction's own connection, so it sees that transaction's uncommitted writes on top of its `REPEATABLE READ` snapshot (RYW) and skips soft-deleted rows with `NOT deleted`. With `pointInTime` it is committed-only: it runs off any ambient transaction, and yields the entities as they were at the instant, without those deleted by then. Outside a transaction, `GroupedAggregate` pushes a point-in-time read down too, so the store counts and no entity document leaves the database; a condition with a residual the SQL cannot apply, and any in-tx request, stream through `Iterate` (committed-only at an instant).

On every backend, a store-computed result holding an aggregate that is not a finite number is computed again by streaming through `Iterate`, which answers it whenever its true value is finite (see Aggregate results).

**Cardinality ceiling.** `CYODA_STATS_GROUP_MAX` (default 10000) bounds the number of distinct group buckets the endpoint will produce. When the result would exceed the ceiling, the request fails with 422 `GROUP_CARDINALITY_EXCEEDED` (retry with a more selective `condition` or fewer `groupBy` dimensions). The same value caps the request `limit`: `limit > CYODA_STATS_GROUP_MAX` is rejected up-front with 400 `INVALID_LIMIT`.

**Index guidance — postgres.**

- **State grouping/filtering on the non-tx pushdown path is index-backed out of the box.** The shipped migration creates `entities_state_idx` on `(tenant_id, model_name, model_version, state) WHERE NOT deleted`. Queries grouping by or filtering on `state` use this index without operator action.
- **In-tx reads without `pointInTime` can use the same index.** They read the live `entities` table with `NOT deleted`, as the non-tx path does (see In-transaction behavior above).
- **With `pointInTime`, these indexes serve the entities that have not changed since the instant.** That holds for the state index and for an index you create. Entities changed since the instant are read without them. So an index helps most where few entities have changed since.
- **A `condition` on a data field can use an index you create.** cyoda-go creates no index on entity data; see Data-field indexes — postgres below.
- **No index speeds up a `sort` on a data field.** A direct search returns every match or is refused, and an async search stores every match, so PostgreSQL finds all the matches and then sorts them. To make a sorted search faster, narrow its `condition`, with an index that serves it.

**Data-field indexes — postgres.** A search, grouped statistics and the selection of a delete by condition, inside a transaction or not, can use an index on one of the expressions below for the uses listed for it. With `pointInTime`, and in an async search, which always reads at a point in time (see `cyoda help search`), the index serves the entities that have not changed since the instant. Write the expression as shown, with the field's path in place of `p` (a nested field is `doc->'order'->'p'`, as text `doc->'order'->>'p'`), after the shipped prefix `(tenant_id, model_name, model_version)` and with no `WHERE` clause: PostgreSQL keeps statistics on an index expression only for an index without one, and without them it does not use the index for a range with one bound.

- `STRING`: `((doc->>'p') COLLATE "C")` for `EQUALS`, ranges and `STARTS_WITH`.
- A numeric type: `cyoda_jsonb_numeric(doc->'p')` for `EQUALS` and ranges.
- `BOOLEAN`: `(doc->'p')` for `EQUALS`.
- A date or time type `T`: `cyoda_date_key(doc->'p', 'T')` for `EQUALS` and ranges.

`T` is the field's type: `YEAR`, `YEAR_MONTH`, `LOCAL_DATE`, `LOCAL_DATE_TIME`, `ZONED_DATE_TIME` or `LOCAL_TIME`. A condition uses the expression of its operand's type on the field. An index serves a condition in either direction of its column. For example:

```sql
CREATE INDEX entities_shipdate_idx
ON entities (tenant_id, model_name, model_version, cyoda_date_key(doc->'shipDate', 'LOCAL_DATE'));
```

cyoda-go uses an index on one of these expressions when it is a valid, ready btree index on `entities` that has the expression as a key column, with the type's default operator class and collation `"C"` where the list writes it, and with no predicate or exactly `WHERE NOT deleted`. An index of another form is not used. Each node reads which indexes exist when it starts and again every 60 seconds. An index you create or drop is used, or no longer used, by these reads on a node from that node's next successful read; while its reads fail, a node keeps the list it last read. PostgreSQL decides whether a read uses a matching index.

**Index guidance — sqlite.** The shipped schema indexes `(tenant_id, model_name, model_version)` covering the WHERE-clause prefix. cyoda-go creates no index on entity data. A search, grouped statistics and the selection of a delete by condition can use an index on one of the expressions below for the uses listed for it. With `pointInTime`, in an async search, which always reads at a point in time (see `cyoda help search`), and inside a transaction, which reads the entities as they were when it began, the index serves a condition on the entities that have not changed since the instant, and no sort. A delete by condition without `transactionSize` selects inside a transaction of its own. An index serves no `OR` of more than 800 conditions; a search by such an `OR` alone tests every entity of the model. Of an `AND` of more than 100 conditions, or one whose members hold more than 800 in all, an index can serve one of the first that stay within both numbers. Write the expression as shown, with the field's path in place of `p` (a nested field is `'$.order.p'`), after the shipped prefix `(tenant_id, model_name, model_version)` and with `WHERE deleted = 0`. Every read these indexes serve carries that term, and SQLite matches the index to the read through it: without it, on a file where one model holds every row and `ANALYZE` has run, SQLite reads the whole table and sorts it for a numeric sort instead of reading the index.

- `STRING`: `json_extract(data, '$.p')` for `EQUALS` and ranges; `cyoda_string_key(data -> '$.p') COLLATE BINARY` for a sort.
- `BOOLEAN`: `json_extract(data, '$.p')` for `EQUALS`; `cyoda_bool_key(data -> '$.p')` for a sort.
- A numeric type: two indexes, `CAST(json_extract(data, '$.p') AS REAL)` and `length(data -> '$.p')`, for `EQUALS` and ranges; `cyoda_number_order(data -> '$.p')` for a sort.
- A date or time type `T`: `cyoda_date_key(data -> '$.p', 'T')` for `EQUALS`, ranges and a sort.

`T` is as for postgres. A condition uses the expression of its operand's type on the field, and a sort the expression of the order the field sorts in (see `cyoda help search`, SORTING). A number condition reads both of its expressions, and an index serves it only when both are indexed. One index serves a sort in both directions. Create each index with `cyoda index <statement>`, one statement per run, while cyoda-go is stopped (see `cyoda help cli index`). For example, these statements:

```sql
CREATE INDEX entities_variantid_idx
ON entities (tenant_id, model_name, model_version, json_extract(data, '$.variantId'))
WHERE deleted = 0;
CREATE INDEX entities_amount_idx
ON entities (tenant_id, model_name, model_version, CAST(json_extract(data, '$.amount') AS REAL))
WHERE deleted = 0;
CREATE INDEX entities_amount_len_idx
ON entities (tenant_id, model_name, model_version, length(data -> '$.amount'))
WHERE deleted = 0;
```

In a POSIX shell the statement is one argument in double quotes, with each `$` written `\$`, so the first one runs as:

```
cyoda index "CREATE INDEX entities_variantid_idx
ON entities (tenant_id, model_name, model_version, json_extract(data, '\$.variantId'))
WHERE deleted = 0"
```

`cyoda_string_key`, `cyoda_bool_key`, `cyoda_number_order` and `cyoda_date_key` are cyoda-go's own functions: every connection cyoda-go opens has them, `cyoda index`'s included, and no other program's connection does. A connection without them cannot create an index over them: the `sqlite3` shell answers `no such function` or `unknown function`. Once such an index exists, a connection without them still reads the `entities` table, but cannot write it, and cannot `REINDEX`, `ANALYZE` or `VACUUM` the file or run `PRAGMA integrity_check` on it. So a database file with such an index is written only through cyoda-go, and those statements run on it through `cyoda index`.

**Memory backend cost.** The snapshot walk is `O(tenant entities)`, not `O(model entities)` — the underlying map is keyed `tenantID → entityID → versions` and is not partitioned by model. A tenant with many models pays a constant per-request walk cost proportional to all their entities, even when querying one model. Relevant for operators running memory-backed deployments with many models per tenant.

Error codes (response carries RFC 9457 problem+json with `properties.errorCode` set to the machine-readable code below):

- `MODEL_NOT_FOUND` — `404` — model not registered for the calling tenant
- `MALFORMED_REQUEST` — `400` — body unreadable, not valid JSON, carrying a member that is undeclared at any depth, in another letter case or written twice (decoding is strict; an undeclared or case-variant member inside `condition` is `INVALID_CONDITION` instead), or carrying a `pointInTime` that is not RFC 3339
- `MISSING_GROUP_BY` — `400` — `groupBy` empty or missing
- `INVALID_GROUP_BY_PATH` — `400` — `groupBy` JSONPath outside the grammar above (missing `$.` leader, bracket-quoted access, array projection, recursive descent, disallowed character), or a path the model declares only as an object or an array, or only as null
- `DUPLICATE_GROUP_BY` — `400` — duplicate `groupBy` entries
- `INVALID_AGGREGATION_OP` — `400` — `op` outside the set {`sum`, `avg`, `min`, `max`, `stdev`}
- `INVALID_AGGREGATION_FIELD` — `400` — aggregation `field` outside the same JSONPath grammar, or a `field` that declares no numeric type
- `DUPLICATE_AGGREGATION_ALIAS` — `400` — two aliases collide on distinct `(op, field)` pairs
- `INVALID_CONDITION` — `400` — `condition` malformed, an undeclared or case-variant member in it, unknown `type`, `operatorType` outside the canonical list, malformed `LIKE` or `MATCHES_PATTERN` operand, or bad `BETWEEN` arity (propagated from search validator)
- `INVALID_FIELD_PATH` — `400` — a `condition` `jsonPath` is not valid JSON Path, names an unknown meta field, or is absent from the locked schema (propagated from search validator), or a `groupBy` path or aggregation `field` is absent from the schema
- `CONDITION_TYPE_MISMATCH` — `400` — a `condition` operand has no type on its field that the operator applies to (propagated from search validator; see `predicates`)
- `INVALID_LIMIT` — `400` — `limit` non-positive or `> CYODA_STATS_GROUP_MAX`
- `GROUP_CARDINALITY_EXCEEDED` — `422` — result buckets would exceed `CYODA_STATS_GROUP_MAX`
- Standard `401` (missing/invalid Bearer), `403` (authenticated but not authorized), `413` (body exceeds 10 MiB), `500` (internal/driver error with ticket UUID; full detail logged server-side) apply as elsewhere.

## POINT-IN-TIME SEMANTICS

A `pointInTime` read returns entity state **as at exactly that instant,
inclusive**: a version whose write timestamp equals `pointInTime` is included
(`<=`), and no rounding is applied to the requested time. The bound is compared
against stored version timestamps at the storage engine's native precision.

Behaviour is identical across every read path — single-entity read, list,
search, statistics, grouped statistics, conditional delete, change history, and
available transitions — and
across storage backends. Because backends store timestamps at different
precisions (down to milliseconds on some deployments), cross-backend results are
guaranteed to agree at **millisecond granularity**; finer-grained ordering
within a single millisecond is backend-defined. Timestamps are accepted and
emitted as RFC 3339 with full fractional precision. An instant with an offset
(`2026-10-05T16:03:07+02:00`) is accepted and compared as the instant it names.

**The instant a version is dated at is its transaction's commit**, on every
backend — not the instant the transaction started, and not the instant the
individual write was issued. Every entity a transaction writes carries the
same instant, so a `pointInTime` read either sees all of a transaction's
writes or none of them.

**The consistency time.** A read at an instant is only trustworthy if no save
can still land at or before it. The **consistency time** is the instant up to
which that holds, for your tenant. It is normally the store's current time; it
waits only for saves still committing (milliseconds). It has four properties:

- **Complete** — every save already confirmed to any client, on any node, is
  at or before it.
- **Final** — a read at or before it sees every save of your tenant dated at
  or before the instant, and gives the same answer for ever. A save not yet
  dated when the consistency time is returned is dated after it.
- **Never goes back** — each consistency time is at or after every one
  returned earlier, on any node, also across a restart.
- **Exact** — it is never rounded up, and it covers the store's own read
  resolution.

With clock control on, the store takes its time from the platform clock, which a test can set (see `cyoda help clock`).

`GET /api/entity/consistency-time` returns it. To read the model "as of now"
with an answer that cannot change, fetch it and pass it as `pointInTime`; a
read at that value is never refused with
`POINT_IN_TIME_AFTER_CONSISTENCY_TIME` (a `503` is still possible) and includes
every save confirmed before you asked.

**The fence.** A read with a `pointInTime` later than the consistency time is
refused with `400 POINT_IN_TIME_AFTER_CONSISTENCY_TIME`; the problem's
`properties.consistencyTime` carries the current value. There is no waiting. An
instant at or before the store's clock is never refused: the store waits for the
tenant's saves still committing, or answers `503 CONSISTENCY_TIME_UNAVAILABLE`
past its budget. Only an instant later than the store's clock is refused — a
future instant, or one from a client clock running ahead of the store's. The
fence covers single-entity read, list, search, async search submit, conditional
delete, the four stats reads, grouped statistics, change history and
transitions. Request errors that do not involve the instant (malformed value,
unknown model, `pointInTime` together with `transactionId`) are reported first;
a `404` produced by the read itself comes after the fence. A
`503 CONSISTENCY_TIME_UNAVAILABLE` means the store could not certify the
consistency time within its wait budget; retry with back-off.

Over gRPC the fence applies to every read carrying a `pointInTime` (get,
get-all, search, snapshot search, delete-all, both stats, changes). The
envelope has no properties, so a refusal carries the consistency time in its
message text; or call `EntityConsistencyTimeGetRequest`. Payload fields:
`cyoda help cloudevents json`.

**Reads without `pointInTime` read the current state**: what is committed when
the store runs the query. Two such reads can differ, and so can the pages of a
list — **pages of a list without `pointInTime` are read at different moments.**
For consistent pages, take the consistency time once and pass it as
`pointInTime` on every page.

**Async search** with no `pointInTime` takes a fresh consistency time at
submission and records it on the job; status and result pages read at that
instant, so every page of the result agrees. The default includes every save
already confirmed when the submit is made; a save not yet confirmed at submit
may or may not appear. A `pointInTime` you pass is fenced
at submission and recorded the same way.

**Inside a transaction.** Without `pointInTime`, a read sees the transaction's
snapshot plus its own writes: the committed state as it was when the
transaction began. A commit that completes later is not visible to it, also
when it reads again. The timing per storage backend is in
`docs/submit-times-snapshots-consistency-time.html`. With `pointInTime`, it sees
committed data at that instant only, and is fenced like any other. The change
history (and the audit trail built on it) lists committed changes only, on every
backend.

Per backend, a point-in-time read resolves the requested instant like this:

- **memory** — walks the version list per entity and takes the newest whose
  submit time is `<=` the instant.
- **sqlite** — an entity that has not changed since the instant is read as
  it is; for any other, the newest version whose submit time is `<=` the
  instant is found in its history. A read of the whole model therefore costs
  more, the more entities have changed or were created since. A single-entity
  read is one lookup at any instant.
- **postgres** — an entity that has not changed since the instant is read as
  it is; for any other, the version committed last at or before the instant
  is found in its history. A read of the whole model therefore costs more,
  the more of the entities that existed at the instant have changed since; a
  page of a list looks up only those up to its end. On a database installed
  with the period table, counts, counts by state and, outside a transaction,
  count-only grouped statistics by state with no condition or a condition on
  state cost about the same at any instant (see `cyoda help config database`). A single-entity read is one lookup at any
  instant.

All three implement the same inclusive `<=` rule stated above; the
differences are in how the version is located, never in which version is
returned.

## ENTITY ENVELOPE

All entity read operations return entities in the standard envelope:

```json
{
  "type": "ENTITY",
  "data": { ... },
  "meta": {
    "id": "74807f00-ed0d-11ee-a357-ae468cd3ed16",
    "modelKey": { "name": "nobel-prize", "version": 1 },
    "state": "NEW",
    "creationDate": "2025-08-01T10:00:00.000000000Z",
    "lastUpdateTime": "2025-08-01T10:00:00.000000000Z",
    "pointInTime": "2025-08-01T10:00:00Z",
    "transactionId": "cb91fa80-d4a8-11ee-a357-ae468cd3ed16",
    "transitionForLatestSave": "loopback"
  }
}
```

- `type` — always `"ENTITY"`
- `data` — the entity's JSON payload (decoded with `json.Number` for numeric precision)
- `meta.id` — UUID string
- `meta.modelKey` — object with `name` (string) and `version` (int32) identifying the model; present on all entity reads (single-get, list, search).
- `meta.state` — current workflow state string
- `meta.creationDate` — RFC 3339 with nanoseconds; the instant the transaction that **created** the entity committed, carried unchanged through every later update
- `meta.lastUpdateTime` — RFC 3339 with nanoseconds; the instant the transaction that wrote this revision committed. Equals `creationDate` if never updated. Both dates are assigned by the server at commit — a value sent on a write is ignored — so entities written by one transaction report the same instant. The instant is taken immediately before the commit, so a value read back is at or **before** the moment the write response was returned — and never as early as the moment the transaction opened
- `meta.pointInTime` — the as-at point-in-time for which the entity was retrieved, when supplied
- `meta.transactionId` — present when a transaction ID exists
- `meta.transitionForLatestSave` — the transition this revision was saved by: the name of the transition the request named; `"loopback"` for a save that named none (a create, an update without a transition, a collection item without one); the name of the scheduled transition for a scheduled firing. A transition that a workflow itself names `loopback` cannot be told apart from a save that named none. The value names the transition the request named, not the automated transitions its run made after it. `GET /entity/{entityId}/changes` gives the same value for each version, as `transition`. What a running workflow sees in this field is in `cyoda help workflows`, CRITERIA

## OPTIMISTIC CONCURRENCY

Entity writes are protected by two independent guards:

1. **Transaction-level (always on):** every write runs under Snapshot Isolation with first-committer-wins (SI+FCW) read-set validation at commit time. A concurrent committer who changes an entity this transaction read will cause this transaction to abort at commit with `409 CONFLICT, retryable: true` (see `errors.CONFLICT`). On the postgres backend, PostgreSQL's own SQLSTATE 40001 detection (under `REPEATABLE READ`) covers write-write races equivalently. Callers do not opt in to this; it cannot be disabled.
2. **Cross-request precondition (opt-in via `If-Match`):** the `If-Match` header carries the `meta.transactionId` from the caller's earlier read in a separate HTTP request. If the entity's current `meta.transactionId` does not match, the server returns `412 Precondition Failed` (see `errors.ENTITY_MODIFIED`). This catches the race window between the caller's GET and PUT — a window the transaction-level guard cannot see, because the GET and PUT happen in different transactions.

To use the cross-request precondition: read the entity (`GET /entity/{id}`), note `meta.transactionId`, include it in `If-Match` on the subsequent update. Omitting `If-Match` does not turn off transaction-level conflict detection, but it does mean the PUT will reconcile against whatever state the entity has at PUT-time — including any concurrent commits that happened between the caller's GET and PUT.

See `cyoda help errors ENTITY_MODIFIED` for the recovery flow on a `412`.

## ERRORS

- `errors.ENTITY_NOT_FOUND` — `404` — entity UUID does not exist
- `errors.ENTITY_MODIFIED` — `412` — `If-Match`-guarded update rejected; supplied transaction ID does not match the entity's current version. Also on every write route when another transaction changed the entity while a `COMMIT_BEFORE_DISPATCH` processor's callout ran
- `errors.MODEL_NOT_FOUND` — `404` — model referenced during create does not exist
- `errors.MODEL_NOT_LOCKED` — `409` — model exists but is not in `LOCKED` state; entities cannot be created until the model is locked
- `errors.VALIDATION_FAILED` — `400` — payload fails schema validation against the model
- `errors.INCOMPATIBLE_TYPE` — `400` — entity payload's leaf value type is not assignable to the schema's declared DataType for that field; carries `fieldPath`, `expectedType`, `actualType` in `properties`
- `errors.CONFLICT` — `409` — storage-level transaction serialization conflict (retryable); never caused by a schema extension, which commits on its own
- `errors.UNIQUE_VIOLATION` — `409` — a declared composite unique key already holds this field-value combination
- `errors.INVALID_UNIQUE_KEY` — `422` — a unique-key field is null, missing, or has an out-of-range value
- `errors.INVALID_UNIQUE_KEY_DEFINITION` — `422` — the write's schema extension would add a date or time type to a unique-key field that the key did not record when it was defined (`cyoda help models`)
- `errors.TRANSITION_NOT_FOUND` — `400` — named transition does not exist in the workflow
- `errors.WORKFLOW_FAILED` — `400` — the workflow engine rejected the operation: a transition criterion did not match, a processor failed, the workflow selected for the entity does not declare its current state, or a workflow selection criterion could not be evaluated. Reachable on create, a named transition, a transition-less (loopback) update, and both transitions reads — selection runs on every door
- `errors.NO_COMPUTE_MEMBER_FOR_TAG` — `503` — retryable — a function condition in a criterion, or a processor, needs a compute member for its tags and none is connected. Reachable on the transitions reads too, since they evaluate workflow selection criteria and make the callouts those need
- `errors.BAD_REQUEST` — `400` — malformed request, invalid UUID, conflicting query parameters, states filter exceeds 1000 entries
- `errors.POINT_IN_TIME_AFTER_CONSISTENCY_TIME` — `400` — a `pointInTime` later than the consistency time; `properties.consistencyTime` carries the current one
- `errors.CONSISTENCY_TIME_UNAVAILABLE` — `503` — retryable — the store could not provide a consistency time in time
- Grouped-stats query (`POST /api/entity/stats/{entityName}/{modelVersion}/query`) — `404 MODEL_NOT_FOUND` when the model is not registered for the calling tenant; `400` for validation failures (`MALFORMED_REQUEST`, `MISSING_GROUP_BY`, `INVALID_GROUP_BY_PATH`, `DUPLICATE_GROUP_BY`, `INVALID_AGGREGATION_OP`, `INVALID_AGGREGATION_FIELD`, `DUPLICATE_AGGREGATION_ALIAS`, `INVALID_LIMIT`); `400` propagated from the search-condition validator (`INVALID_CONDITION`, `INVALID_FIELD_PATH`, `CONDITION_TYPE_MISMATCH`); `422 GROUP_CARDINALITY_EXCEEDED` when distinct buckets would exceed `CYODA_STATS_GROUP_MAX`. The full enumeration with descriptions is in the grouped-stats endpoint section above.

## EXAMPLES

**Create a single entity:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"category":"physics","year":"2024"}' \
  "http://localhost:8080/api/entity/JSON/nobel-prize/1"
```

**Read an entity:**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/74807f00-ed0d-11ee-a357-ae468cd3ed16"
```

**Read an entity at a point in time:**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/74807f00-ed0d-11ee-a357-ae468cd3ed16?pointInTime=2025-08-01T10:00:00Z"
```

**Update an entity with loopback transition:**

```
curl -s -X PUT \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -H "If-Match: cb91fa80-d4a8-11ee-a357-ae468cd3ed16" \
  -d '{"category":"chemistry","year":"2024"}' \
  "http://localhost:8080/api/entity/JSON/74807f00-ed0d-11ee-a357-ae468cd3ed16"
```

**Update an entity with a named transition:**

```
curl -s -X PUT \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"category":"chemistry","year":"2024"}' \
  "http://localhost:8080/api/entity/JSON/74807f00-ed0d-11ee-a357-ae468cd3ed16/APPROVE"
```

**Delete a single entity:**

```
curl -s -X DELETE \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/74807f00-ed0d-11ee-a357-ae468cd3ed16"
```

**Delete entities for a model (all, or filtered by condition):**

```
# Delete all entities for the model:
curl -s -X DELETE \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/nobel-prize/1"

# Delete only VALIDATED entities and list the attempted IDs:
curl -s -X DELETE \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"type":"lifecycle","field":"state","operatorType":"EQUALS","value":"VALIDATED"}' \
  "http://localhost:8080/api/entity/nobel-prize/1?verbose=true"
```

**List all entities for a model (page 0, size 20):**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/nobel-prize/1?pageSize=20&pageNumber=0"
```

**Get entity change history:**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/74807f00-ed0d-11ee-a357-ae468cd3ed16/changes"
```

**Get available transitions:**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/74807f00-ed0d-11ee-a357-ae468cd3ed16/transitions"
```

**Create a multi-model collection:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '[{"model":{"name":"nobel-prize","version":1},"payload":"{\"category\":\"physics\",\"year\":\"2024\"}"}]' \
  "http://localhost:8080/api/entity/JSON"
```

**Get statistics by state for a model:**

```
curl -s -H @- <<<"Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/entity/stats/states/nobel-prize/1"
```

**Grouped statistics — count by state and country, with sum/avg aggregations, top 5000:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "groupBy": ["state", "$.country"],
    "condition": {"type":"simple","jsonPath":"$.year","operatorType":"GREATER_OR_EQUAL","value":2000},
    "aggregations": [
      {"op":"sum","field":"$.amount","as":"totalAmount"},
      {"op":"avg","field":"$.amount"}
    ],
    "limit": 5000
  }' \
  "http://localhost:8080/api/entity/stats/nobel-prize/1/query"
```

**Grouped statistics — count-only (no aggregations), at a historical point in time:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "groupBy": ["$.variantId"],
    "pointInTime": "2026-01-01T00:00:00Z"
  }' \
  "http://localhost:8080/api/entity/stats/nobel-prize/1/query"
```

## SEE ALSO

- models
- search
- workflows
- errors.ENTITY_NOT_FOUND
- errors.ENTITY_MODIFIED
- errors.MODEL_NOT_FOUND
- errors.MODEL_NOT_LOCKED
- errors.VALIDATION_FAILED
- errors.INCOMPATIBLE_TYPE
- errors.CONFLICT
- errors.UNIQUE_VIOLATION
- errors.INVALID_UNIQUE_KEY
- errors.INVALID_UNIQUE_KEY_DEFINITION
- errors.TRANSITION_NOT_FOUND
- messages
- openapi
- cli.index
