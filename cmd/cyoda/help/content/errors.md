---
topic: errors
title: "cyoda error reference"
stability: stable
see_also:
  - openapi
  - grpc
  - config
---

# errors

## NAME

errors — error model and code catalogue.

## SYNOPSIS

REST responses use RFC 9457 Problem Details:

```json
{
  "type": "about:blank",
  "title": "Not Found",
  "status": 404,
  "detail": "ENTITY_NOT_FOUND: entity id=abc not found",
  "instance": "/api/v1/entities/abc",
  "properties": {
    "errorCode": "ENTITY_NOT_FOUND",
    "retryable": false
  }
}
```

gRPC error envelope example (returned in the CloudEvent response payload):

```json
{
  "success": false,
  "error": {
    "code": "CLIENT_ERROR",
    "message": "ENTITY_NOT_FOUND: entity id=abc not found"
  }
}
```

The envelope's `code` is coarse — `CLIENT_ERROR` for a `4xx` and for a retryable `503`, `SERVER_ERROR` for a ticketed `5xx`. The error code of this index is the prefix of `message`, up to the first colon. `retryable` is present, and `true`, only when the operation may be run again as it is; it is omitted otherwise. Nothing is carried in gRPC metadata or trailers.

## DESCRIPTION

Every error response from the Cyoda REST API carries a structured `errorCode` in the `properties` object. Multiple codes may share the same HTTP status. Programmatic handling keys on `errorCode`, not HTTP status.

The `retryable` property is present and `true` only when the operation is safe to retry as-is (e.g., transient cluster conditions). When absent or `false`, the request or system state must change before retrying. For a failed processor, criterion or function callout, `retryable: true` speaks for Cyoda's own state only — see `errors.DISPATCH_TIMEOUT`.

A `500` from an unexpected server error includes a `ticket` UUID for server-side log correlation; other 5xx responses, such as `503`, carry none. Share this value when reporting issues.

`CYODA_ERROR_RESPONSE_MODE` controls the detail level of an unexpected server error. `sanitized` (default): generic message plus `ticket` UUID. `verbose`: internal error detail included in a problem response's body (an error inside a `200` body — a collection's chunk element, a delete's per-id entry — stays sanitized); intended for development environments only.

## WARNINGS

A warning is a condition that did not fail the operation but that the client should know about: an entity run by the default workflow because no imported workflow applies to it, or a compute member's own warnings, prefixed with the callout's kind and name (`processor <name>: `, `criteria <name>: `, `function <name>: `). A gRPC response carries them in its `warnings` array.

An HTTP response carries each warning in a `Cyoda-Warning` response header, one header field line per warning, in the order the warnings were raised. Success and error responses carry them alike. A response that raised no warning has no `Cyoda-Warning` header.

```
HTTP/1.1 200 OK
Content-Type: application/json
Cyoda-Warning: no workflows imported for model %E2%80%94 using default workflow
```

- **Encoding.** A value is visible ASCII and space only. It is the warning's UTF-8 text, with every byte of a non-ASCII character, every `%` and a space at either end percent-encoded in upper-case hex. Decode it with a standard percent-decoder; `+` is a plus sign, not a space. A control character (CR, LF, tab, any other C0 or C1 control, DEL) is sent as a space, and invalid UTF-8 as U+FFFD.
- **Bounds.** At most 16 warnings, at most 512 bytes in one value and at most 2048 bytes in all values together, so the header block fits a proxy's response-header buffer (nginx's `proxy_buffer_size` is 4 KiB on most platforms). A longer value is cut and ends with `%E2%80%A6` (`…`). When warnings were left out, one more value says `further warnings were omitted`. The gRPC `warnings` array is not cut to these bounds.
- **Timing.** The warnings are added when the response starts. A warning raised after that cannot be sent.
- **Cluster.** A request forwarded to the node that owns its transaction carries the owner's `Cyoda-Warning` headers unchanged.
- **Browsers.** With CORS on, `Access-Control-Expose-Headers: Cyoda-Warning` lets a script read the header (see `cyoda help config cors`).

## ERROR CODE INDEX

- `errors.BAD_REQUEST` — `400` — not retryable — request body, query parameter, or header is malformed or structurally invalid
- `errors.CALLBACK_FORWARD_FAILED` — `502` — retryable (see note) — `cyoda sidecar` got no answer from cyoda for the application's request; retryable only when the request was not sent
- `errors.CALLOUT_FAILED` — `503` — retryable — a processor, criterion or function callout was tried more than once and no try produced an answer; the message lists the tries
- `errors.CALLOUT_SUPERSEDED` — `410` — not retryable — request carrying a transaction token belongs to a compute node that was replaced, or to a callout that has ended; a request still in progress when that happened is discarded (a schema extension it made stays)
- `errors.CLOCK_BEFORE_RECORDED_TIME` — `409` — not retryable — a request to set the platform clock named a time earlier than the latest time the store has recorded; the clock is unchanged
- `errors.CLOCK_CONTROL_DISABLED` — `403` — not retryable — a request to change the platform clock reached a node not started with clock control enabled
- `errors.CLOCK_NOT_CONFIRMED` — `503` — not retryable — a node of the cluster did not confirm a platform clock change; nothing is rolled back
- `errors.COMMIT_IN_JOINED_TRANSACTION` — `409` — not retryable — a write made under a transaction token ran a workflow that reached a `COMMIT_BEFORE_DISPATCH` processor, which would commit the transaction the request joined; refused before that transaction is flushed or committed and before the processor is dispatched
- `errors.COMPOSITE_KEY_UNSUPPORTED` — `422` — not retryable — the storage backend does not enforce composite unique keys
- `errors.COMPUTE_MEMBER_DISCONNECTED` — `503` — retryable — the compute member tried for a callout could not be reached or was lost, before or after it was handed the work
- `errors.CONDITION_TYPE_MISMATCH` — `400` — not retryable — a condition's operand has no type among the field's declared data types that the operator applies to (`EQUALS "7"` on a number field)
- `errors.CONFLICT` — `409` — retryable, except on a request that joined a transaction which lost the race (its owner is retried) — generic 409 used by storage-level transaction serialization aborts; permanent business-logic conflicts use a specific code instead (e.g. `MODEL_ALREADY_LOCKED`, `ENTITY_MODIFIED`)
- `errors.CONSISTENCY_TIME_UNAVAILABLE` — `503` — retryable — the store could not certify a consistency time within its wait budget
- `errors.DELETE_NOT_CONVERGED` — `409` — retryable — batched delete (`transactionSize`) kept finding newly created matching entities and was stopped at its batch cap; earlier batches stay deleted
- `errors.DISPATCH_FORWARD_FAILED` — `503` — retryable — a callout was handed over to another cluster node and no usable answer came back; the work may have run
- `errors.DISPATCH_TIMEOUT` — `503` — retryable (see note) — a compute member was not ready, did not take a callout, or did not answer it in time; the work may have run
- `errors.DUPLICATE_AGGREGATION_ALIAS` — `400` — not retryable — two grouped-stats aggregations over different `(op, field)` pairs resolve to the same response key
- `errors.DUPLICATE_GROUP_BY` — `400` — not retryable — the same grouped-stats `groupBy` dimension was listed twice
- `errors.ENTITY_MODEL_MISMATCH` — `400` — not retryable — a save targeted an existing entity under a different model; an entity's model is fixed at creation
- `errors.ENTITY_MODIFIED` — `412` — not retryable — `If-Match`-guarded entity update rejected; supplied transaction ID does not match the entity's current version; or another transaction changed the entity while a `COMMIT_BEFORE_DISPATCH` processor's callout ran
- `errors.ENTITY_NOT_FOUND` — `404` — not retryable — entity UUID does not exist or is not accessible to the caller
- `errors.EPOCH_MISMATCH` — `409` — retryable — the storage backend refused the transaction because the shard it ran on changed owner while it ran
- `errors.FEATURE_DISABLED` — `404` — not retryable — Optional feature not enabled in this deployment.
- `errors.FORBIDDEN` — `403` — not retryable — authenticated caller lacks the required role or the tenant does not match
- `errors.GROUP_CARDINALITY_EXCEEDED` — `422` — not retryable — grouped-stats query produced more distinct buckets than `CYODA_STATS_GROUP_MAX` allows; no partial result is returned
- `errors.HELP_TOPIC_NOT_FOUND` — `404` — not retryable — help topic path does not resolve to any topic in the tree
- `errors.INCOMPATIBLE_TYPE` — `400` — not retryable — entity payload's leaf value type is not assignable to the schema's declared DataType for that path; carries `fieldPath`, `expectedType`, `actualType` in `properties` (Cloud's `FoundIncompatibleTypeWithEntityModelException` equivalent)
- `errors.INVALID_AGGREGATION_FIELD` — `400` — not retryable — grouped-stats aggregation `field` is outside the scalar JSONPath grammar (most often a missing `$.` leader)
- `errors.INVALID_AGGREGATION_OP` — `400` — not retryable — grouped-stats aggregation `op` is not one of `sum`, `avg`, `min`, `max`, `stdev`
- `errors.INVALID_CHANGE_LEVEL` — `400` — not retryable — `POST /model/{name}/{version}/changeLevel/{changeLevel}` supplied a value that is not one of `ARRAY_LENGTH`, `ARRAY_ELEMENTS`, `TYPE`, `STRUCTURAL`
- `errors.INVALID_CONDITION` — `400` — not retryable — a request condition is malformed, or is well formed but carries a leaf no backend can evaluate
- `errors.INVALID_FIELD_PATH` — `400` — not retryable — search condition references one or more JSONPath field paths absent from the target model's locked schema; bounded refresh did not surface the path
- `errors.INVALID_GROUP_BY_PATH` — `400` — not retryable — grouped-stats `groupBy` entry is neither the reserved `state` token nor a JSONPath denoting a single scalar
- `errors.INVALID_LIMIT` — `400` — not retryable — grouped-stats `limit` is non-positive or greater than `CYODA_STATS_GROUP_MAX`
- `errors.INVALID_UNIQUE_KEY` — `422` — not retryable — a complete composite unique key cannot be computed: a key field is null or of an unsupported type
- `errors.INVALID_UNIQUE_KEY_DEFINITION` — `422` — not retryable — a model's unique key definition is structurally invalid (model administration: unique-key declaration or sample-data import), or an entity write would add a date or time type to a key field that the key did not record when it was defined
- `errors.JOINED_RESPONSE_TOO_LARGE` — `413` — not retryable — the answer to a request made under a transaction token is larger than `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES`; nothing is sent, page the read
- `errors.KEYPAIR_NOT_FOUND` — `404` — not retryable — Referenced signing keypair does not exist, is owned by another bootstrap key (retired after `CYODA_JWT_SIGNING_KEY` was replaced), or is the bootstrap key after it was deleted.
- `errors.M2M_CLIENT_CAP_REACHED` — `400` — not retryable — `POST /clients`: the tenant already holds `CYODA_IAM_M2M_CLIENT_MAX_PER_TENANT` M2M clients
- `errors.M2M_CLIENT_EXISTS` — `409` — not retryable — `POST /clients?clientId=`: the tenant already holds a client with this id
- `errors.M2M_CLIENT_NOT_FOUND` — `404` — not retryable — `/clients` delete or reset: the `clientId` does not exist in the caller's tenant (another tenant's client included)
- `errors.MALFORMED_REQUEST` — `400` — not retryable — grouped-stats request body could not be read or decoded (invalid JSON, an undeclared, case-variant or duplicate member, non-RFC 3339 `pointInTime`; an undeclared or case-variant member inside `condition` is `errors.INVALID_CONDITION`)
- `errors.MISSING_GROUP_BY` — `400` — not retryable — grouped-stats request omitted `groupBy` or sent it empty
- `errors.MODEL_ADMIN_IN_JOINED_TRANSACTION` — `400` — not retryable — a request carrying a transaction token asked to change a model or its workflows (import, delete, change level, lock, unlock, unique keys, workflow import); model and workflow administration never runs inside a transaction, and the refusal precedes the token's verification
- `errors.MODEL_ALREADY_LOCKED` — `409` — not retryable — admin operation requires `UNLOCKED` state but the model is `LOCKED` (relock attempt or re-import on a locked model)
- `errors.MODEL_ALREADY_UNLOCKED` — `409` — not retryable — admin operation requires `LOCKED` state but the model is `UNLOCKED` (unlock-of-already-unlocked-model)
- `errors.MODEL_HAS_ENTITIES` — `409` — not retryable — unlock blocked because at least one entity of the model exists
- `errors.MODEL_NOT_FOUND` — `404` — not retryable — referenced entity model does not exist in the tenant's model registry
- `errors.MODEL_NOT_LOCKED` — `409` — not retryable — model exists but is not in `LOCKED` state; an entity is created only in a locked model
- `errors.NOT_IMPLEMENTED` — `501` — not retryable — endpoint is defined but has no functional implementation in this version
- `errors.NO_COMPUTE_MEMBER_FOR_TAG` — `503` — retryable — no compute member for the required tag appeared, on any cluster node, within `CYODA_DISPATCH_WAIT_TIMEOUT`; no try was made
- `errors.POINT_IN_TIME_AFTER_CONSISTENCY_TIME` — `400` — not retryable — the read's pointInTime is later than the consistency time
- `errors.PRECONDITION_REQUIRED` — `428` — not retryable — a PATCH request has no `If-Match` header, or an empty one
- `errors.SCHEDULE_FUNCTION_INVALID_RESULT` — `500` — not retryable — a scheduled transition's arm-time function answered, but its result cannot be read as a schedule
- `errors.SEARCH_JOB_ALREADY_TERMINAL` — `400` — not retryable — operation attempted on a search job that has already completed, failed, or been cancelled
- `errors.SEARCH_JOB_NOT_FOUND` — `404` — not retryable — referenced search job does not exist in the current tenant, or has expired
- `errors.SEARCH_QUEUE_FULL` — `503` — retryable — async-search worker pool has no free worker and its submit queue is at capacity
- `errors.SEARCH_RESULT_LIMIT` — `400` — not retryable — direct search's matched entity count exceeded the requested `limit` (a cap on the matched set, not a page size); on some backends also the `failureReason` of an async job that matched more entities than the backend allows one job
- `errors.SEARCH_TIMEOUT` — `408` — retryable — client-requested search timeout expired before the result set was collected
- `errors.SERVER_BUSY` — `503` — retryable — the node had no free client-secret (bcrypt) slot within 1 s for `POST /clients` or a secret reset; nothing was written; carries `Retry-After: 1`
- `errors.SERVER_ERROR` — `500` — retryable with caution — unclassified internal error; response includes `ticket` UUID for log correlation
- `errors.STORAGE_UNAVAILABLE` — `503` — retryable — storage layer could not supply a connection within its acquire deadline, the transaction was reclaimed by the idle-in-transaction ceiling, or the database is down or cannot be reached
- `errors.TOO_MANY_JOINED_REQUESTS` — `503` — retryable — `CYODA_CALLOUT_JOINED_MAX_WAITERS` requests made under a transaction token are already waiting for that transaction; back off and send the callback again
- `errors.TRANSACTION_BUSY` — `503` — retryable — another callback of the same transaction is paused in a callout of its own; the refused callback ran nothing, and the compute node should send the callbacks of one transaction in series
- `errors.TRANSACTION_EXPIRED` — `410` — not retryable — transaction token's `exp` claim is in the past
- `errors.TRANSACTION_NODE_UNAVAILABLE` — `503` — retryable only when the request was not sent to the owner — a request under a transaction token could not be completed on the node that owns the transaction (not alive, not reachable, or no answer within `CYODA_PROXY_TIMEOUT`); once it may have been sent, the outcome of a write is unknown and it is not retryable
- `errors.TRANSACTION_NOT_FOUND` — `404` — not retryable — transaction ID does not correspond to an active transaction on this node, or its storage session ended under a request that joined it
- `errors.TRANSACTION_TIMEOUT` — `408` — retryable — client-requested transaction timeout expired before commit
- `errors.TRANSITION_NOT_FOUND` — `400` — not retryable — requested workflow transition is not defined for the entity's current state
- `errors.TRUSTED_KEY_CAP_REACHED` — `400` — not retryable — Per-tenant trusted-key cap reached.
- `errors.TRUSTED_KEY_NOT_FOUND` — `404` — not retryable — referenced trusted-key KID is not present in the registry (delete / invalidate / reactivate target missing)
- `errors.UNAUTHORIZED` — `401` — not retryable — `Authorization` header is missing, token is expired, or the token is not one cyoda signed and accepts
- `errors.UNIQUE_VIOLATION` — `409` — not retryable — a write would duplicate a declared composite unique key
- `errors.UNSUPPORTED_ALGORITHM` — `400` — not retryable — Requested JWT algorithm not supported in this version.
- `errors.UNSUPPORTED_KEY_TYPE` — `400` — not retryable — JWK `kty` not supported in this version.
- `errors.UNSUPPORTED_MEDIA_TYPE` — `415` — not retryable — a PATCH request used a format or `Content-Type` that is not supported
- `errors.VALIDATION_FAILED` — `400` — not retryable — payload is structurally valid JSON but fails the model's schema or workflow validation rules
- `errors.WORKFLOW_FAILED` — `400` — retryable only when the compute member said so — a workflow processor, criterion or schedule function returned a failure, or the workflow configuration cannot be evaluated
- `errors.WORKFLOW_NOT_FOUND` — `404` — not retryable — workflow definition referenced by the entity model does not exist
- `errors.WORKFLOW_SCHEMA_VERSION_UNSUPPORTED` — `400` — not retryable — a workflow definition uses a schema version this server does not accept

## SEE ALSO

- openapi
- grpc
- config
