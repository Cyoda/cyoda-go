---
topic: grpc
title: "grpc — gRPC service contract"
stability: stable
see_also:
  - config.grpc
  - workflows
  - cloudevents
  - cluster
  - callout-endpoints
  - errors.COMPUTE_MEMBER_DISCONNECTED
  - errors.NO_COMPUTE_MEMBER_FOR_TAG
  - errors.DISPATCH_TIMEOUT
  - errors.SCHEDULE_FUNCTION_INVALID_RESULT
  - errors.DISPATCH_FORWARD_FAILED
  - errors.CALLOUT_FAILED
  - errors.CALLOUT_SUPERSEDED
  - errors.COMMIT_IN_JOINED_TRANSACTION
  - errors.MODEL_ADMIN_IN_JOINED_TRANSACTION
  - auth.integration
---

# grpc

## NAME

grpc — gRPC service contract for compute members and entity management.

## SYNOPSIS

```
grpcurl -plaintext -import-path ./proto -proto cyoda/cyoda-cloud-api.proto localhost:9090 list
grpcurl -plaintext -import-path ./proto -proto cyoda/cyoda-cloud-api.proto localhost:9090 org.cyoda.cloud.api.grpc.CloudEventsService/StartStreaming
```

## DESCRIPTION

cyoda-go exposes two gRPC services: `CloudEventsService` (package `org.cyoda.cloud.api.grpc`) and the standard health service `grpc.health.v1.Health`. All `CloudEventsService` methods use the CloudEvents Protobuf envelope (`io.cloudevents.v1.CloudEvent`) as both request and response types. A third service, `CalloutService`, is served by compute nodes, not by cyoda: see `cyoda help callout-endpoints`. The event type string in the CloudEvent envelope selects the operation; the JSON payload in `text_data` (or `binary_data`) carries the operation-specific body.

The primary use case is the compute member protocol: external workflow processors subscribe via `StartStreaming`, receive processor and criteria calculation requests, and respond over the same bidirectional stream. A compute node can also be one that cyoda calls at an address, so that it keeps no stream open: `cyoda help callout-endpoints`. The JSON of the requests and responses below is the same there.

The secondary use case is programmatic entity and model management: `entityManage`, `entityManageCollection`, `entityModelManage`, `entitySearch`, and `entitySearchCollection` allow gRPC clients to perform the same CRUD operations as the REST API.

## CONNECTION

**Endpoint**: `host:CYODA_GRPC_PORT` (default `localhost:9090`). The listener binds `CYODA_GRPC_BIND_ADDRESS`, loopback by default; a compute node on another host needs it set to `0.0.0.0` (see `cyoda help config grpc`). With `CYODA_HTTP_SERVE_GRPC=true` the HTTP port (`CYODA_HTTP_PORT`) answers the same methods too, over HTTP/2 without TLS (see `cyoda help config`, Server options).

**Transport**: plaintext TCP. The listener has no TLS of its own. In production, TLS is terminated by the ingress, gateway or service mesh in front of it (the Helm chart's `ingress.grpc.tls`); compute nodes connect through it and verify the server certificate, and only then may they rely on the identity attributes of a callout. Plaintext is for localhost or a private Docker network during development.

**Authentication**: Bearer token passed as gRPC metadata key `authorization`. The value is the same `Bearer <token>` string as used in the HTTP API, and it is checked exactly as an HTTP request's `Authorization` header is, in mock and JWT mode alike: the same tokens are accepted, a missing or invalid one answers `codes.Unauthenticated`, and every method and stream then requires `ROLE_M2M` (`codes.PermissionDenied` otherwise). `/grpc.health.v1.Health/Check` is the one method without a token: it needs neither a token nor `ROLE_M2M`, because probes cannot authenticate. See `cyoda help auth`.

**OTel tracing**: when `CYODA_OTEL_ENABLED=true`, the gRPC server installs an `otelgrpc.NewServerHandler()` stats handler that creates spans for every inbound RPC.

## SERVICES

The proto package is `org.cyoda.cloud.api.grpc`. The Go package is `github.com/cyoda/cyoda-go/api/grpc/cyoda`.

```proto
syntax = "proto3";

package org.cyoda.cloud.api.grpc;

import "cloudevents/cloudevents.proto";

service CloudEventsService {
  rpc startStreaming(stream io.cloudevents.v1.CloudEvent)
      returns (stream io.cloudevents.v1.CloudEvent);

  rpc entityModelManage(io.cloudevents.v1.CloudEvent)
      returns (io.cloudevents.v1.CloudEvent);

  rpc entityManage(io.cloudevents.v1.CloudEvent)
      returns (io.cloudevents.v1.CloudEvent);

  rpc entityManageCollection(io.cloudevents.v1.CloudEvent)
      returns (stream io.cloudevents.v1.CloudEvent);

  rpc entitySearch(io.cloudevents.v1.CloudEvent)
      returns (io.cloudevents.v1.CloudEvent);

  rpc entitySearchCollection(io.cloudevents.v1.CloudEvent)
      returns (stream io.cloudevents.v1.CloudEvent);
}
```

**startStreaming** — bidirectional streaming RPC for compute member lifecycle. Requires the compute node's own M2M client token (see COMPUTE MEMBER PROTOCOL). First message must be `CalculationMemberJoinEvent`. Server sends processor and criteria requests; client sends responses and keep-alive acknowledgments.

**entityModelManage** — unary RPC for entity model operations. Accepts: `EntityModelImportRequest`, `EntityModelExportRequest`, `EntityModelTransitionRequest`, `EntityModelDeleteRequest`, `EntityModelGetAllRequest`, `EntityModelSetUniqueKeysRequest`. It is not a transaction-routed RPC: a `tx-token` metadata value joins nothing here. A request that changes a model — import, transition, delete, set unique keys — and carries one is refused in its own response envelope with `errors.MODEL_ADMIN_IN_JOINED_TRANSACTION`, before anything is read or written; the read-only export and get-all pass.

**entityManage** — unary RPC for single-entity operations. Accepts: `EntityCreateRequest`, `EntityUpdateRequest`, `EntityPatchRequest`, `EntityDeleteRequest`, `EntityTransitionRequest`.

**entityManageCollection** — server-streaming RPC for batch entity operations. Accepts: `EntityCreateCollectionRequest`, `EntityUpdateCollectionRequest`, `EntityDeleteAllRequest`. Streams one response CloudEvent per entity.

**entitySearch** — unary RPC for single-answer retrieval. Accepts: `EntityGetRequest`, `EntityConsistencyTimeGetRequest`, `PlatformClockGetRequest`, `EntitySnapshotSearchRequest`, `SnapshotGetStatusRequest`, `SnapshotCancelRequest`.

**entitySearchCollection** — server-streaming RPC for collection retrieval. Accepts: `EntityGetAllRequest`, `EntitySearchRequest`, `SnapshotGetRequest`, `EntityStatsGetRequest`, `EntityStatsByStateGetRequest`, `EntityChangesMetadataGetRequest`. Streams results.

**grpc.health.v1.Health** — the standard gRPC health service, for probes such as `grpc_health_probe` and Kubernetes `grpc` probes. Only `Check` is served, and only for the empty service name `""`; any other name answers `codes.NotFound`. `Check` answers `SERVING` while the node is ready, healthy and not draining, and `NOT_SERVING` otherwise: after a recovered panic, and from the start of shutdown. It is the same check as `GET /readyz` on the admin port, and the answer carries no reason. `Check` needs no token. `Watch` and `List` are not implemented: they require a token and `ROLE_M2M` like every other method, and then answer `codes.Unimplemented`.

## MESSAGE TYPES

All CloudEvents are encoded in the Protobuf CloudEvent format. The `type` field selects the operation. The `text_data` field carries the JSON-encoded payload.

**CloudEvent envelope** (`io.cloudevents.v1.CloudEvent`):

```proto
message CloudEvent {
  string id = 1;          // UUID
  string source = 2;      // "cyoda"
  string spec_version = 3; // "1.0"
  string type = 4;         // event type constant

  map<string, CloudEventAttributeValue> attributes = 5;

  oneof data {
    bytes  binary_data = 6;
    string text_data   = 7;   // JSON payload
    google.protobuf.Any proto_data = 8;
  }
}
```

**Streaming event types** (compute member protocol):

- `CalculationMemberJoinEvent` — first message from client; registers the member
- `CalculationMemberGreetEvent` — server response to join; includes assigned member ID
- `CalculationMemberKeepAliveEvent` — bidirectional; server sends on interval, client echoes
- `EntityProcessorCalculationRequest` — server → client; processor dispatch request
- `EntityProcessorCalculationResponse` — client → server; processor result
- `EntityCriteriaCalculationRequest` — server → client; criteria dispatch request
- `EntityCriteriaCalculationResponse` — client → server; criteria result
- `EntityFunctionCalculationRequest` — server → client; function dispatch request
- `EntityFunctionCalculationResponse` — client → server; function result
- `EventAckResponse` — client → server; acknowledges any server event

**EventAckResponse `text_data` JSON shape:**

```json
{
  "id": "<uuid for this ack message>",
  "sourceEventId": "<id of the server event being acknowledged>",
  "success": true,
  "warnings": []
}
```

Fields:
- `id` (string, required) — unique identifier for this ack message; any UUID
- `sourceEventId` (string, required) — the `id` field from the server CloudEvent being acknowledged
- `success` (boolean, optional, default `true`) — set to `true` for a normal ack; `false` if the client is reporting a processing error
- `warnings` (string array, optional) — diagnostic messages; may be omitted
- `error` (object, optional) — present only when `success=false`; shape: `{"code":"<code>","message":"<msg>","retryable":<bool|null>}`

The full CloudEvent envelope for an ack:

```json
{
  "id": "<ack-uuid>",
  "source": "client",
  "spec_version": "1.0",
  "type": "EventAckResponse",
  "text_data": "{\"id\":\"<ack-uuid>\",\"sourceEventId\":\"<server-event-id>\",\"success\":true}"
}
```

`EventAckResponse` updates the member's last-seen timestamp, preventing keep-alive timeout. It is used to acknowledge any server event for which the client has no substantive response (e.g. a keep-alive or a greet event).

**Entity management event types**:

- `EntityCreateRequest` / `EntityTransactionResponse`
- `EntityCreateCollectionRequest` / `EntityTransactionResponse` (streamed)
- `EntityUpdateRequest` / `EntityTransactionResponse`
- `EntityUpdateCollectionRequest` / `EntityTransactionResponse` (streamed)
- `EntityDeleteRequest` / `EntityDeleteResponse`
- `EntityDeleteAllRequest` / `EntityDeleteAllResponse`
- `EntityTransitionRequest` / `EntityTransitionResponse` — fires the named transition on the entity's stored data, as stored, without re-encoding it; the transition's processors may still change it. The data is read inside the transition's transaction, so the transition never writes an older copy over a write another request commits after that read: the transition fails instead, with a retryable `errors.CONFLICT`, or with `errors.ENTITY_MODIFIED` when the write lands after a `COMMIT_BEFORE_DISPATCH` segment of the transition has committed.
- `EntityPatchRequest` / `EntityTransactionResponse` — partial update; `PatchFormat` selects the dialect (`MERGE_PATCH`, RFC 7386 `application/merge-patch+json`, or `JSON_PATCH` `application/json-patch+json`). Requires `ifMatch` (the `transactionId` from the last read, or `"*"` for last-writer-wins); an optional `transition` names the transition to fire.

**Model management event types**:

- `EntityModelImportRequest` / `EntityModelImportResponse`
- `EntityModelExportRequest` / `EntityModelExportResponse`
- `EntityModelTransitionRequest` / `EntityModelTransitionResponse`
- `EntityModelDeleteRequest` / `EntityModelDeleteResponse`
- `EntityModelGetAllRequest` / `EntityModelGetAllResponse`
- `EntityModelSetUniqueKeysRequest` / `EntityModelSetUniqueKeysResponse`

**Search / query event types**:

- `EntityGetRequest` / `EntityResponse`
- `EntityConsistencyTimeGetRequest` / `EntityConsistencyTimeResponse` — the tenant's consistency time, in `consistencyTime` (set when `success` is true). A read with a `pointInTime` at or before it is never refused with `POINT_IN_TIME_AFTER_CONSISTENCY_TIME`; a refusal's message text carries the current one. Payload fields: `cyoda help cloudevents json`. Failure carries `CLIENT_ERROR`, a `CONSISTENCY_TIME_UNAVAILABLE:` message prefix and `retryable`.
- `PlatformClockGetRequest` / `PlatformClockResponse` — this node's platform time (`now`), `rate` (platform seconds per real second) and `controllable`, the same values `GET /platform/clock` answers; read only, changing the clock is HTTP-only; like every `CloudEventsService` operation the read requires `ROLE_M2M`, which HTTP `GET /platform/clock` does not; `controllable` is true only on a node started with clock control (`cyoda help config clock`). Payload fields: `cyoda help cloudevents json`.
- `EntityGetAllRequest` / `EntityResponse` (streamed via entitySearchCollection)
- `EntitySnapshotSearchRequest` / `EntitySnapshotSearchResponse`
- `EntitySearchRequest` / `EntityResponse` (streamed via entitySearchCollection)
- `SnapshotCancelRequest` / `EntitySnapshotSearchResponse` — a snapshot that has already ended, before the call or while the cancel is landing, is refused: `success` false, `error.code` `CLIENT_ERROR` with message prefix `SEARCH_JOB_ALREADY_TERMINAL:`, and `status` the snapshot's full status (`failureReason` for a `FAILED` one); see `cyoda help errors SEARCH_JOB_ALREADY_TERMINAL`
- `SnapshotGetRequest` / `EntityResponse` (streamed via entitySearchCollection) — results of a snapshot that has not finished `SUCCESSFUL` are refused with `CLIENT_ERROR` and a `BAD_REQUEST:` message prefix
- `SnapshotGetStatusRequest` / `EntitySnapshotSearchResponse` — `status.failureReason` says why a `FAILED` snapshot failed, and is absent for every other status; `status.expirationDate` is when the snapshot stops being readable (`cyoda help search`)
- A snapshot request for a snapshot the caller does not have (unknown, expired, or another tenant's) is refused with `CLIENT_ERROR` and a `SEARCH_JOB_NOT_FOUND:` message prefix; see `cyoda help errors SEARCH_JOB_NOT_FOUND`
- `EntityStatsGetRequest` / `EntityStatsResponse` (streamed via entitySearchCollection)
- `EntityStatsByStateGetRequest` / `EntityStatsByStateResponse` (streamed via entitySearchCollection)
- `EntityChangesMetadataGetRequest` / `EntityChangesMetadataResponse` (streamed via entitySearchCollection)

## COMPUTE MEMBER PROTOCOL

The compute member protocol allows external processes to serve as workflow processor and criteria nodes.

**Join sequence:**

1. Client opens `startStreaming` with `Authorization: Bearer <token>` metadata. The token must be the compute node's own M2M client token from the `client_credentials` grant (`POST /api/tenants/{tenant}/oauth/token`, see `cyoda help auth tokens`): a service principal holding `ROLE_M2M`. An on-behalf-of token from the token exchange states a user, not a compute node, and is refused with `codes.PermissionDenied`, as is a token from `cyoda token` or any other token that is not a client's own. In mock IAM mode the mock principal opens a stream when `CYODA_IAM_MOCK_KIND` is `service` (the default) and `CYODA_IAM_MOCK_ROLES` holds `ROLE_M2M`.
2. Client sends `CalculationMemberJoinEvent` as the first message:

```json
{
  "id": "<uuid>",
  "tags": ["approval-service", "notification"],
  "joinedLegalEntityId": "acme-corp"
}
```

`joinedLegalEntityId` is optional. The member always joins the tenant of its bearer token. When the field is present and not empty it must equal that tenant id exactly, or the server returns `codes.PermissionDenied` and registers nothing; when it is absent or empty, nothing is checked. Sending it makes a misconfigured tenant fail loudly at join time instead of leaving the member waiting for callouts that never come.

3. Server registers the member and responds with `CalculationMemberGreetEvent`:

```json
{
  "id": "<server-assigned-member-uuid>",
  "memberId": "<server-assigned-member-uuid>",
  "joinedLegalEntityId": "<tenantId>",
  "success": true
}
```

**What a compute member must do:**

- The greet is always the first event on the stream, before any request.
- Read the stream continuously — a member that stops reading is treated as frozen and evicted after `CYODA_KEEPALIVE_TIMEOUT` seconds, and every callout in flight on it fails with `COMPUTE_MEMBER_DISCONNECTED`.
- Write to the stream from one goroutine at a time — the gRPC streaming API forbids concurrent sends on one stream.
- Answer requests, acknowledge events, or echo the server's keep-alive at least once per `CYODA_KEEPALIVE_TIMEOUT` seconds.
- Authenticate every callback with the compute node's own client token (a current `client_credentials` token of its client), and echo the transaction token (`cyodatxtoken`) on every callback that must run in the callout's transaction — see `cyoda help cluster` for how the HTTP (`X-Tx-Token`) and gRPC (`tx-token`) doors carry it. A token belongs to one try of one callout. Once the server has given the callout to another member, or the callout has ended, a callback bearing the token is refused with `errors.CALLOUT_SUPERSEDED` (`410`) for as long as the transaction is open, and with `errors.TRANSACTION_NOT_FOUND` (`404`) once it has closed; a token naming no callout and try number at all is refused with `errors.UNAUTHORIZED` (`401`), the same as any malformed token; a token past its own expiry is refused with `errors.TRANSACTION_EXPIRED` (`410`). None of the four is retryable: stop working on that request.
- Send the callbacks of one transaction **in series**. On the in-tree backends (memory, SQLite, PostgreSQL) every callback — a read or a search as much as a write — holds its transaction for the time the server works on it, so two callbacks sent in parallel are served in turn, not at once. A callback whose write runs a workflow with a callout of its own pauses while that callout is out, and any other callback of the transaction that arrives then is refused with `503` `errors.TRANSACTION_BUSY`: retryable, send it again once the paused one has been answered. Only the callbacks of that inner callout are admitted. The server reads the whole request before it takes the transaction and sends the response after it has let go, so a slow upload or a slow reader holds nothing up; a callback body over 10 MiB is refused with `413` before that happens (HTTP only).
- Each callback is **all-or-nothing**: a `2xx` answer means all its writes were kept in the transaction, and any error answer means none were; a schema extension one of its writes made is not part of the transaction and stays either way (`cyoda help models`, SCHEMA EXTENSION). A read answered with a `4xx` that is not retryable, such as a `404`, keeps what it read. A failed callback leaves the operation's outcome to the member, unless the transaction itself can no longer commit: it lost a write race (`409` `errors.CONFLICT`, not retryable), its session ended (`404` `errors.TRANSACTION_NOT_FOUND`), or the server could not undo the work of a failed callback. A callback answered `500` `errors.SERVER_ERROR` may be that last case: the operation then fails whatever the member answers. After a retryable error, send the callback again under the same token. After an error that is not retryable, the processor (criterion, schedule function) decides whether to go on without that callback or to fail. When the outcome of a write is unknown — a `503` `errors.TRANSACTION_NODE_UNAVAILABLE` that is not retryable (the request may have reached the node that holds the transaction), or no answer at all — the member cannot tell whether the write was kept, so it must fail the callout. A kept callback is still undone with its transaction: callback answers are provisional until the operation that owns the transaction commits.
- Do not queue callbacks without limit on one transaction. Because the in-tree backends serve them one at a time, firing many at once buys no speed, and each one waiting holds its whole request in memory until its turn comes. At most `CYODA_CALLOUT_JOINED_MAX_WAITERS` (default 128) may wait; past that a callback is refused with `503` `errors.TOO_MANY_JOINED_REQUESTS`, having touched nothing. It is retryable: back off briefly and send the callback again. A processor that lets the refusal escape fails its callout, and the operation is rolled back.
- Keep a callback's **answer** under `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES` (default 10 MiB). The answer is held in memory for the same reason the request is: an answer that would pass the ceiling fails the callback with `413` `errors.JOINED_RESPONSE_TOO_LARGE`, naming the ceiling, rather than being cut short — on either door, and on the gRPC one the frames of a chunked collection count together. Not retryable: page a large read — `pageSize` and `pageNumber` on a get-all or a search — instead of asking for everything in one callback.
- A callback never commits the transaction it joined — only the operation that began it does. A callback write whose workflow reaches a `COMMIT_BEFORE_DISPATCH` processor is refused with `409` `errors.COMMIT_IN_JOINED_TRANSACTION` at that processor: it is not dispatched, and the joined transaction is neither flushed nor committed. Nothing the refused write did is kept but a schema extension it made, and the joined transaction goes on. Not retryable: make that write as an independent request, without the token, and handle its outcome in the processor.
- A processor, a function criterion and a schedule function never write or delete the entity they run for, with or without the token; a processor changes that entity only through the data it returns, also a change a nested processor (of another entity a callback creates or updates) works out for it, which is passed back up and returned by the processor the entity's transition called, never written to the entity. Callbacks under the token may read it and write other entities, but never an entity whose cascade is running in the same transaction, at any depth: the entity is passing from one state to the next, so the write moves it out from under the transition the processor belongs to, and it starts that entity's workflow again inside its own cascade, which can loop without end (`cyoda help workflows`, PROCESSORS, *Design rule*). On PostgreSQL, once the operation's transaction has written the entity — the engine writes it before a callout that carries the token, other than a `COMMIT_BEFORE_DISPATCH` processor's, when a read of it in the transaction finds nothing (a create) or its stored data or state differ — the entity stays locked until that transaction ends, or until a rollback to a savepoint undoes that write. A transaction of the member's own, without the token, that reads the entity and then commits waits for that end, which cannot come while the callout waits for the member: the callout times out, or, if `CYODA_POSTGRES_STATEMENT_TIMEOUT` is set and shorter than the callout's response timeout, the member's waiting statement is cancelled first. Read the entity under the token, or from the request. See `cyoda help workflows` (PROCESSORS).
- A callback never administers a model or its workflows. A request carrying the token that would import, delete, lock, unlock, change the level of or set the unique keys of a model, or import a workflow — on either door — is refused with `400` `errors.MODEL_ADMIN_IN_JOINED_TRANSACTION` before the token is verified and before anything is read or written; the transaction is untouched. Not retryable: make that request as an independent request, without the token.
- A callback is not abandoned by its member's connection dropping, nor by a deadline the member sets on its own callback call — see "API requests made under a transaction token" below for what continues, and what does not.

**Processor dispatch (server → client):**

Server sends `EntityProcessorCalculationRequest` when a workflow transition invokes an `externalized` processor whose `calculationNodesTags` matches one of the member's declared tags:

```json
{
  "id": "<requestId>",
  "requestId": "<requestId>",
  "entityId": "<entityUUID>",
  "processorId": "notify-approval",
  "processorName": "notify-approval",
  "workflow": {"id": "prize-lifecycle", "name": "prize-lifecycle"},
  "transition": {"id": "APPROVE", "name": "APPROVE"},
  "transactionId": "<txUUID>",
  "success": true,
  "payload": {
    "type": "JSON",
    "data": {<entity JSON body>},
    "meta": {
      "id": "<entityUUID>",
      "modelKey": {"name": "nobel-prize", "version": 1},
      "state": "NEW",
      "creationDate": "2025-08-02T13:31:48.141053Z",
      "lastUpdateTime": "2025-08-02T13:31:48.141053Z",
      "transactionId": "<txUUID>"
    }
  }
}
```

`payload` is omitted when `attachEntity=false` in the processor config.

A callout request that carries a `transactionId` carries the same id in `payload.meta.transactionId`: the entity in the payload is the version that transaction is making, whether or not the transaction has written it yet. A callout request without a `transactionId` carries the `transactionId` of the stored version it describes: for a `COMMIT_BEFORE_DISPATCH` processor with `startNewTxOnDispatch: false`, the version committed before its callout; for a function criterion evaluated for a read such as `GET /entity/{entityId}/transitions`, the version that read returned. A callback read under the token returns the stored entity, so before the transaction has written the entity its `meta.transactionId` is the last committed version's.

Client responds with `EntityProcessorCalculationResponse`:

```json
{
  "id": "<a new event id>",
  "requestId": "<same requestId>",
  "entityId": "<entityUUID>",
  "success": true,
  "payload": {
    "type": "JSON",
    "data": {<optionally updated entity JSON body>}
  },
  "warnings": []
}
```

Every calculation response carries three identifying fields, all three required
by the published schema: its own `id` — the response event's identity, not the
request's, and what `BaseEvent` requires of every event — plus the `requestId`
that correlates it with the request and the `entityId` it answers about.
`error` is sent only on a failure: it is declared an object, so an explicit
`"error": null` is not a valid response. The server is more forgiving than the
schema on all four counts, but an answer built to the published tree validates
against it.

`success` is optional and defaults to `true`, as the published schema says: a
response that leaves the key out has reported success. A member reporting a
failure must therefore send `success: false` explicitly — an empty or partial
response is not read as a failure. **An `error` object on its own does not
report one either**: `success` is what says the work failed, and `error` only
says what went wrong once it has. A response carrying an `error` and no
`success: false` is a success, and its message reaches nobody — not the client,
not the warnings, not the audit trail. (An `error` holding U+0000 makes the
answer unreadable instead, below.)

The default belongs to an absent key alone. An explicit `"success": null` is
not a boolean, so it is neither the default nor a flag: the answer cannot be
read at all and is refused (`400 WORKFLOW_FAILED`, not retryable). A member
that means success must omit the key or send `true`.

An answer whose fields do not have the types the schema declares — `"success":
"yes"`, a `matches` that is not a boolean — is refused the same way, and as
promptly. The callout ends when the answer arrives, not when its answer limit
runs out: an answer that came and could not be read is not silence, so it does
not spend the callout's remaining tries and is never reported as a retryable
failure of the server. (A reply that is not JSON at all names no `requestId`,
so nothing matches it to the callout waiting for it and the answer limit ends
that one.)

An answer is of the callout's own kind: `EntityProcessorCalculationResponse` to
a processor, `EntityCriteriaCalculationResponse` to a criterion,
`EntityFunctionCalculationResponse` to a function. One of these types that names
the `requestId` of a callout of another kind is refused the same way, whether it
reports success or failure, and nothing in it is read.

A `reason` or an `error` that holds the character U+0000 makes the answer
unreadable too, whether it reports success or failure (`400 WORKFLOW_FAILED`,
not retryable, the message naming the character, none of the member's text).
A criterion's reason and a failure text reach the state-machine audit trail,
and a criterion's reason is copied into later events of the same run.
PostgreSQL refuses U+0000 in `jsonb`, so the operation's transaction would
abort there, while memory and SQLite would store the text; refusing the answer
gives every backend the same result. The rule covers every answer alike, an
`error` on a success answer included, so a member has one rule to follow.

One rule covers every answer the server cannot read — this one, a `payload`
that is not an object, a criterion with no `matches`: **nothing in such an
answer is read.** Not its `payload`, not its `matches`, not its `result`, and
not its `warnings`, which reach the client only from an answer that could be
read. What was wrong reaches the client in the refusal's own message instead.
A member that reports a failure has been read perfectly well, and its warnings
are passed on with its message.

The smallest successful answer is
`{"id": "<a new event id>", "requestId": "<same requestId>", "entityId": "<entityUUID>"}`
— the three identifying fields and nothing else: it says the processor ran,
changed nothing, and the workflow should carry on. There is no shape that means
"I did nothing and something is wrong" — that is `success: false`.

When `success=false`, no other member is tried. The client's operation fails with `400 WORKFLOW_FAILED` carrying `error.message`, and `error.retryable: true` is passed on as the client's `retryable: true` — it tells the client that running the whole operation again may succeed; it does not make the server try another member. (An `ASYNC_NEW_TX` processor is the exception: its failure is logged and the operation continues — unless its savepoint cannot be created, undone or released, or a scheduled run refuses to dispatch it.) The processor's `STATE_PROCESS_RESULT` audit event records `error.message`, shortened as the client's message is, as `data.failReason`. A failure with no `error.message` records no `failReason`, and the client's message is then `processor returned failure`, whichever node the member is connected to. The record is written in the operation's transaction and kept only when that transaction commits: for a failed `ASYNC_NEW_TX` processor whose failure the operation goes on past, when the operation commits; and for a processor in a callback that joined another operation's transaction, when that callback's work is kept and that operation commits. A failed `SYNC` or `ASYNC_SAME_TX` processor fails the operation, and its record is rolled back with it. A `COMMIT_BEFORE_DISPATCH` processor that fails after its segment boundary committed has its record written in a transaction of its own, so it is kept although the operation fails. (On a callback that joined another transaction, such a processor is refused before the boundary, and its record is discarded with the callback's failed write; when the boundary itself fails, the record is rolled back with the failed operation, or is not kept when the boundary's commit was interrupted and its outcome is in doubt.) When `payload.data` is non-null, the engine replaces the entity's data with the returned value before continuing the workflow; when `payload` is absent, or its `data` is null, the entity is left as it is and the transition continues.

Returned data is subject to the same checks as an HTTP client write: it must be storable, and it must satisfy the model's schema. A processor may introduce a field the model does not declare only where the model's `changeLevel` would allow a client to — otherwise the transition fails with `WORKFLOW_FAILED` and rolls back. Where it is allowed, the extension behaves as for a client write: it commits on its own and stays even if the transition fails (`cyoda help models`, SCHEMA EXTENSION). The engine holds no privilege here: whatever it stores, the API must be able to accept back.

**Criteria dispatch (server → client):**

Server sends one `EntityCriteriaCalculationRequest` for each function condition that a criterion's evaluation reaches — in workflow selection (`target` `WORKFLOW`) and in a transition (`target` `TRANSITION`) — and none for a function condition whose pre-check did not match, or that evaluation did not reach (see `cyoda help workflows`, *Function conditions*):

```json
{
  "id": "<requestId>",
  "requestId": "<requestId>",
  "entityId": "<entityUUID>",
  "criteriaId": "my-criteria-fn",
  "criteriaName": "my-criteria-fn",
  "target": "TRANSITION",
  "workflow": {"id": "prize-lifecycle", "name": "prize-lifecycle"},
  "transition": {"id": "APPROVE", "name": "APPROVE"},
  "transactionId": "<txUUID>",
  "success": true,
  "payload": { ...same shape as processor payload... }
}
```

Client responds with `EntityCriteriaCalculationResponse`:

```json
{
  "id": "<a new event id>",
  "requestId": "<same requestId>",
  "entityId": "<entityUUID>",
  "success": true,
  "matches": true,
  "warnings": []
}
```

`success` is optional here too and defaults to `true`, so a response that
leaves the key out has reported success; a member reporting a failure must send
`success: false` explicitly, an `error` object on its own being no more a
failure report here than it is for a processor. An explicit `"success": null`
is refused here too, and the `matches` beside it is not read: a member whose
answer says nothing about success decides no transition.

`matches` is required on a successful criteria response — which is any response
but an explicit `success: false` one. A response that omits it is not read as
`false` — a missing verdict would be an invented answer to the criterion, and
the criterion decides a transition — so the callout ends as an answer that
could not be read (`400 WORKFLOW_FAILED`, not retryable), its `warnings` go
unread with the rest of it, and no other compute member is tried. Omitting
`success` therefore does not excuse omitting `matches`: the default fills in
the flag, never the verdict.

On `matches: false`, the response may also carry a `reason` string explaining
why the criterion blocked the passage. The reason is the criterion's own
business explanation, not a diagnostic, so it keeps a wider allowance than the
rest of a member's free text: it is kept to its first 2048 characters, marked
with `…` when it was cut, and the stored or reflected reason is capped well
above that so this second cap is never what bites. It surfaces in two
places: the `400 WORKFLOW_FAILED` body of a transition the client named
(`detail: transition "<name>" criterion not matched: <reason>` — the
guaranteed, backend-independent delivery for such a refusal), and the
`TRANSITION_NOT_MATCH_CRITERION` / `WORKFLOW_SKIP` state-machine audit events'
`data.reason` — durable there only for the automated-cascade and
workflow-selection paths, since a refused named transition rolls its transaction back.
An omitted `reason` defaults to `"criterion did not match"` in the audit and
is left out of the 400 detail (bare `criterion not matched`). This is the rule
for a function condition that is the whole criterion. When a function condition
sits in a group, or has a pre-check that did not match, the reason in both places
lists every function condition the evaluation reached and what happened to it:
not called, or its answer with the member's `reason` (see `cyoda help workflows`,
*Function conditions*).

**Function callout wire shape:**

`EntityFunctionCalculationRequest`/`EntityFunctionCalculationResponse` are the wire types for the Function callout — a third callout shape alongside processor and criteria that returns a declared typed value instead of a boolean or entity payload (e.g. computing a scheduled state transition's fire time). Request shape mirrors the processor request, naming the callout target `functionId`/`functionName`:

```json
{
  "id": "<requestId>",
  "requestId": "<requestId>",
  "entityId": "<entityUUID>",
  "functionId": "compute-fire-at",
  "functionName": "compute-fire-at",
  "workflow": {"id": "prize-lifecycle", "name": "prize-lifecycle"},
  "transition": {"id": "APPROVE", "name": "APPROVE"},
  "transactionId": "<txUUID>",
  "success": true
}
```

Response replaces criteria's `matches`/`reason` with `result` (an arbitrary JSON object) plus a `resultKind` discriminator string identifying its shape:

```json
{
  "id": "<a new event id>",
  "requestId": "<same requestId>",
  "entityId": "<entityUUID>",
  "success": true,
  "result": {"fireAt": 1},
  "resultKind": "Schedule",
  "warnings": []
}
```

`resultKind: "Schedule"` is the only shape currently defined — it drives a
scheduled transition's `schedule.function` (see `cyoda help workflows`).
`success` defaults to `true` here as everywhere, so a response that omits it
has reported success, and an `error` object on its own is not a failure report;
an explicit `"success": null` is refused here as everywhere, and the `result`
beside it is not relayed. `success: false` — which a member reporting a failure
must send explicitly — fails the callout as it does for a processor: no other
member is tried, and the message and `retryable` verdict reach the client;
a `result` that doesn't parse against the
declared `resultKind` is rejected by the caller (a scheduled transition's
`SCHEDULE_FUNCTION_INVALID_RESULT`), not by this wire contract. Full JSON
Schemas for both messages: `docs/cyoda/schema/processing/EntityFunctionCalculationRequest.json`
and `EntityFunctionCalculationResponse.json` (see `cyoda help cloudevents`).

**API requests made under a transaction token:**

An API request made under a transaction token is not cancelled when its client
goes away: once it has its turn on the transaction it runs to completion on the
node that serves it. Until then — while it waits its turn behind
another request under the same token — it has touched nothing, and a client that
goes away is simply dropped. If the connection drops, or the node the request
arrived at answers a `503 TRANSACTION_NODE_UNAVAILABLE` that is not retryable —
forwarding it failed after it was sent, or took longer than
`CYODA_PROXY_TIMEOUT` — the outcome of a write is **unknown**: it may have been
kept in the transaction. Do not assume it failed. A `503
TRANSACTION_NODE_UNAVAILABLE` marked retryable means the request was never
sent to the node that holds the transaction: nothing ran, and sending it again
is safe. A deadline the compute member sets on its own gRPC call does not stop
the request on the server either.

The token is issued for one request on one compute node. If cyoda gives the
same work to another compute node — this one did not answer within its answer
limit, or its connection dropped — or once the request has ended, every further
API request under that token is refused with `410 CALLOUT_SUPERSEDED`. A
request already in progress at that moment runs to its end, and is then
discarded and answered `410 CALLOUT_SUPERSEDED`: none of its writes are kept,
except a schema extension it made (`cyoda help models`, SCHEMA EXTENSION). A
compute node that receives `CALLOUT_SUPERSEDED` must stop working on that
request. On the in-tree backends the API requests under one token run one at a
time, and cyoda does not interrupt one because its client went away.

**Platform time on dispatched events:**

Every processor, criterion and schedule-function request carries the platform
clock's time at the moment it was built, as the standard CloudEvents `time`
attribute (a timestamp). A compute node that computes an absolute time for a
schedule reads it from there, not from its own clock, so the result agrees with
the platform clock when that clock has been set.

**Auth context on dispatched events:**

The server attaches identity attributes to every dispatched request. They name
two principals: the **attributed** principal — who the work is for — and the
**executor** — who does it.

- `authtype` / `authid` — the attributed principal's kind and id.
- `authexectype` / `authexecid` — the executor's kind and id.
- `authclaims` — the executor's roles, comma separated, never the user's: for
  an on-behalf-of request they are the on-behalf-of client's roles. Absent when
  the executor has no roles (the `system` executor of a scheduled fire).

`authtype`, `authid` and `authclaims` are attributes of the CloudEvents Auth
Context extension, with one difference in values: cyoda's kinds are `"user"`,
`"service"` and `"system"`, where that extension's list uses
`service_account` for a service. `authexectype` and `authexecid` are cyoda's
own attributes, outside the extension. Each is an entry of the CloudEvent's
`attributes` map whose `CloudEventAttributeValue` holds a string
(`ce_string`); an absent attribute has no entry.

Two terms the list below uses. A **pass** is the transaction token
(`cyodatxtoken`) a callout carries; a callback that echoes it joins the
callout's transaction. A transaction's **origin** is the principal recorded
when the transaction began: the attributed principal of the request that
began it — the user for an on-behalf-of request, the client for a client's own
request, the arming principal for a scheduled fire.

Per path, the attributed principal / the executor are:

- an on-behalf-of request for a user, and every callout of its cascade: the
  user (`user`) / the on-behalf-of client (`service`);
- a client's own request, and its cascade: the client (`service`) / the same;
- a callback that presents a pass with the compute node's own client token
  (a write-back joined to the transaction), and its cascade: the
  transaction's origin / the compute node's client (`service`);
- a callback without a pass — an independent request, such as the callback of
  a commit-before-dispatch processor with `startNewTxOnDispatch: false` — and
  its cascade: the compute node's client (`service`) / the same;
- a request with an on-behalf-of token, from a compute node that holds an
  on-behalf-of client of its own: the asserted user (`user`) / that client
  (`service`); with a pass it may join only a transaction whose origin is that
  user (the origin's id equal to the token's user id, and its kind `user`;
  the on-behalf-of client is not compared);
- a commit-before-dispatch processor with `startNewTxOnDispatch: true`: the
  new transaction keeps the origin of the one committed before the dispatch,
  so the callout carries the principals of the request that reached it, and a
  callback that presents its pass is attributed to that origin, executed by
  the compute node's client;
- a request with a `cyoda token` (the platform operator's): the token's user
  (`user`) / the same (`user`), with the token's roles in `authclaims`;
- a scheduled fire, and every callout of its cascade: the principal that
  armed the timer / `system` (`system`). This includes the callout of a
  commit-before-dispatch processor with `startNewTxOnDispatch: false`, which
  is dispatched outside a transaction;
- a callout handed over to another node: the principals the dispatching node
  computed.

The kinds are the principals' explicit kinds, never sniffed from roles. The
node that dispatches a callout computes both principals once; a callout handed
over to another node carries them, and that node attaches them as received.
Dispatch fails closed — no callout is sent — when either principal has no id
or a kind that is unset or unrecognized, so a bogus or absent principal never
reaches a compute node. A segregation-of-duties check built on these
attributes is set out in `cyoda help auth integration` (*READING IDENTITY IN A
COMPUTE NODE*).

The public Go package `github.com/cyoda/cyoda-go/api/grpc/authctx`
reads these attributes for a compute node. Every function takes a
`*cloudevents.CloudEvent` from `github.com/cyoda/cyoda-go/api/grpc/cloudevents`
(the protobuf `io.cloudevents.v1.CloudEvent`): `Type(ce) string` and
`ID(ce) string` (the attributed principal), `ExecutorType(ce) string` and
`ExecutorID(ce) string` (the executor), each `""` when absent, and
`Roles(ce) []string` (nil when absent). `Require(ce, role string) bool` is a
fail-closed role gate: it reports `true` only when the
executor is a `service` and `role` is in `authclaims`. The attributed principal
plays no part in it, so a scheduled fire (executor `system`) never passes.

`EntityChangesMetadataGetRequest` returns, in each change's `changeMeta`, the
same fields as `GET /api/entity/{entityId}/changes` (see `cyoda help crud`):
`user` (the attributed id), `attributedKind` (its kind), `executedBy`
`{id, kind}` (the executor) and `transition` (the transition the version was
saved by: the name of the transition the request named, `loopback` for a save
that named none, the name of the scheduled transition for a scheduled firing).
`attributedKind` and `executedBy` are absent on a change recorded without
attribution; `transition` is absent on a `DELETE` change. It returns at most
the 1000 newest changes, newest first. The schema is
`common/EntityChangeMeta.json` (`cyoda help cloudevents json`).

## KEEPALIVE

The server sends `CalculationMemberKeepAliveEvent` to each connected member
every `CYODA_KEEPALIVE_INTERVAL` seconds, and evicts a member when either of
two things happens within `CYODA_KEEPALIVE_TIMEOUT` seconds: no inbound
activity has been seen from it, or one outbound write to it has stalled that
long. Processor responses, criteria responses, function responses, and
`EventAckResponse` all count as inbound activity, the same as a keep-alive
echo — any of them resets the eviction clock.

The same two values also drive grpc-go's HTTP/2 transport keepalive: a PING
is sent after `CYODA_KEEPALIVE_INTERVAL` seconds of transport idleness, and
the connection is closed if it goes unacknowledged for
`CYODA_KEEPALIVE_TIMEOUT` seconds — a second, independent layer that catches
a peer whose TCP connection is alive but whose process is gone. The
enforcement policy the server advertises to clients is deliberately
permissive — pings from a client are accepted no more often than every 5
seconds, well below grpc-go's default 5-minute floor, so a compute node
pinging on a normal cadence is never disconnected for it.

- `CYODA_KEEPALIVE_INTERVAL` — seconds between server-sent keep-alive events and the transport keepalive idle time (default: `10`)
- `CYODA_KEEPALIVE_TIMEOUT` — seconds of inactivity (or write stall) before the server evicts the member, and the transport keepalive ack timeout (default: `30`)

Both variables are applied to the gRPC server at construction. A value that
parses to zero or a negative number is a startup error; an unparseable value
falls back to the default.

## TAG ROUTING

A compute member declares its tags in `CalculationMemberJoinEvent.tags` as a string slice. The server routes a processor or criteria request to a member whose tags overlap with `calculationNodesTags` (comma-separated) from the processor or criteria config.

An endpoint, a compute node that cyoda calls, has its tags in the operator's list and takes part as one more member (`cyoda help callout-endpoints`).

Among the members of the authenticated tenant whose tags match, the server picks **round robin**: the member that was picked longest ago goes next, and a member that has just joined has never been picked and goes first. Tag matching uses intersection: the member must declare at least one tag that appears in the callout's `calculationNodesTags`. A member of another tenant is never chosen, whatever its tags. Clients that need one particular member to receive a callout must give that member a tag of its own.

A callout may be tried on more than one member. **Every try carries the same `requestId`** (and the same `id`) in its payload, and the same `transactionId`. A member that de-duplicates on `requestId` will therefore treat a second delivery of the same callout — to itself after a reconnect, or seen by a shared de-duplication store behind several members — as a repeat, which is the intent. A new callout carries a new `requestId`, even when it does the same work again: the client repeating the operation, the scheduler retrying a scheduled run, or a `COMMIT_BEFORE_DISPATCH` processor dispatched again after its operation was repeated (see `cyoda help workflows`, PROCESSORS). Criteria and functions must have no effects: they may be given to another member whenever one does not answer. A processor is given to another member after it was handed the work only if its configuration declares it `idempotent`.

When `calculationNodesTags` is empty, every member of the authenticated tenant matches, and the same round robin applies.

**Client re-check.** A stream outlives the token that opened it: the token's expiry does not end the stream, and a compute node does not reconnect when it fetches a new token. Instead, the stream reads its client from the store once when it opens, before the member joins, and then every 60 seconds. It is refused, or closed, with `codes.Unauthenticated` when the client was deleted, belongs to another tenant, or had its secret reset since the token was issued: a token issued before `DELETE /clients/{clientId}` or `PUT /clients/{clientId}/secret` cannot open a stream, and an open stream ends within a minute of either. A compute node whose secret was reset reconnects with a token fetched with the new secret; if a freshly fetched token is refused again, its client is gone, and it stops rather than reconnecting in a loop. When the store cannot be read, or a read does not answer within 60 seconds, the stream is refused or closed with `codes.Unavailable`. Mock IAM mode has no client store and no re-check. An endpoint opens no such stream, so nothing here ends the callouts to it: the operator removes it from the list (`cyoda help auth clients`).

In cluster mode each node tells its peers which tags its members serve, per tenant. A node tries its own matching members first and then hands the callout, with the tries that are left, to a peer that advertises the tag — see `cyoda help cluster`.

## ERRORS

gRPC error codes returned by the service:

- `codes.Unauthenticated` — missing or invalid `authorization` metadata
- `codes.PermissionDenied` — `startStreaming` opened with a token that is not a compute node's own M2M client token (an on-behalf-of token, no `ROLE_M2M`, not a service principal); tenant mismatch on join
- `codes.Unauthenticated` when a stream opens, or on an open stream — the client check found the stream's client deleted, in another tenant, or its secret reset (see *Client re-check*)
- `codes.Unavailable` when a stream opens, or on an open stream — the client check could not read the client store, or the read did not answer within 60 seconds; the compute node reconnects
- `codes.InvalidArgument` — first message is not `CalculationMemberJoinEvent`; malformed CloudEvent; invalid join payload
- `codes.DeadlineExceeded` — member timed out (keep-alive timeout exceeded)
- `codes.Internal` — server-side error constructing a response CloudEvent
- `codes.Unavailable` — the node is shutting down: on SIGTERM it stops accepting streams and closes the open ones within 10 seconds; also when a send to the member failed

What a compute node does on each: on `Unauthenticated`, read its current credentials, fetch a new token and reconnect, and stop (alert, no loop) if a fresh token is refused again; on `Unavailable` and `Internal`, reconnect with backoff, through the load balancer, to any node; on `DeadlineExceeded`, reconnect at once and fix the cause (read the stream continuously, answer keep-alives); on `PermissionDenied` and `InvalidArgument`, fix the configuration or the client and do not reconnect in a loop.

Within `text_data` payloads, errors are reported as:

```json
{
  "success": false,
  "error": {
    "code": "SERVER_ERROR",
    "message": "SERVER_ERROR: internal error [ticket: <uuid>]",
    "retryable": null
  }
}
```

Operational 4xx errors carry the domain code (e.g. `CLIENT_ERROR`) and a human-readable message. Internal errors use `SERVER_ERROR` with a ticket UUID for server-side log correlation.

Callout errors the client of the failed operation sees (all `503`, retryable; none of them is an answer to a callback):

- `errors.NO_COMPUTE_MEMBER_FOR_TAG` — no matching member appeared within `CYODA_DISPATCH_WAIT_TIMEOUT`
- `errors.COMPUTE_MEMBER_DISCONNECTED` — the member could not be reached, or its connection was lost before it answered
- `errors.DISPATCH_TIMEOUT` — no answer within `responseTimeoutMs`, or the member did not take the work in time
- `errors.DISPATCH_FORWARD_FAILED` — the answer of the node a callout was handed to was lost
- `errors.CALLOUT_FAILED` — more than one try failed; the message lists them

Errors a compute member sees on a callback:

- `errors.CALLOUT_SUPERSEDED` — `410` — the member was replaced, or its callout has ended; also a callback still in progress when that happened, whose writes are discarded (a schema extension it made stays)
- `errors.TRANSACTION_NOT_FOUND` — `404` — the transaction has ended, or its storage session ended under the callback
- `errors.CONFLICT` — `409` — not retryable when the transaction lost a write race and cannot commit: the operation that owns it is retried, not the callback. On a backend with location-independent transactions a callback can also get a retryable `409 CONFLICT`, when another callback of the transaction wrote the same entity from the same version first; see `errors.CONFLICT`
- `errors.TRANSACTION_BUSY` — `503` — retryable — another callback of the transaction is paused in a callout of its own
- `errors.TRANSACTION_EXPIRED` — `410` — the token is past its expiry
- `errors.UNAUTHORIZED` — `401` — the token does not name a callout and a try number at all (detail "invalid transaction token"); a callback whose bearer token fails gets the same code with the detail "authentication failed"
- `errors.FORBIDDEN` — `403` — the transaction belongs to another tenant, or an on-behalf-of callback names a transaction whose origin is not its user
- `errors.TRANSACTION_NODE_UNAVAILABLE` — `503` — the node that holds the transaction could not be reached. Retryable only when the request was not sent to that node: nothing ran, and sending it again is safe. Otherwise not retryable, and the outcome of a write is unknown. When the node is gone, the transaction is gone with it: stop working on that callout (the operation that began it fails, and its own client may run it again)
- `errors.TOO_MANY_JOINED_REQUESTS` — `503` — more than `CYODA_CALLOUT_JOINED_MAX_WAITERS` callbacks wait on the transaction; retryable after a short back-off
- `errors.JOINED_RESPONSE_TOO_LARGE` — `413` — the callback's answer would pass `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES`; page the read instead
- `errors.COMMIT_IN_JOINED_TRANSACTION` — `409` — the callback's write reached a `COMMIT_BEFORE_DISPATCH` processor
- `errors.MODEL_ADMIN_IN_JOINED_TRANSACTION` — `400` — the callback asked to change a model or its workflows

These are the HTTP statuses. Over gRPC, an error about the transaction or the callback comes in the RPC's error envelope (`success: false`, `error.code` `CLIENT_ERROR`, `error.message` starting with the code above), not as a gRPC status; a failing bearer token is the gRPC status `codes.Unauthenticated`, and a missing `ROLE_M2M` `codes.PermissionDenied`.

## EXAMPLES

**List services (plaintext, no auth):**

```
grpcurl -plaintext -import-path ./proto -proto cyoda/cyoda-cloud-api.proto localhost:9090 list
```

**List methods on CloudEventsService:**

```
grpcurl -plaintext -import-path ./proto -proto cyoda/cyoda-cloud-api.proto localhost:9090 list org.cyoda.cloud.api.grpc.CloudEventsService
```

The `-import-path ./proto` examples below need two proto files on disk: `cyoda help grpc proto` prints `cyoda-cloud-api.proto`, `callout-service.proto` and `cloudevents.proto`, separated by comments. Save the first and the last as `./proto/cyoda/cyoda-cloud-api.proto` and `./proto/cloudevents/cloudevents.proto`. The server does not serve gRPC reflection, so every `grpcurl` call, `list` included, needs the proto files.

**Describe the CloudEventsService:**

```
grpcurl -plaintext \
  -import-path ./proto \
  -proto cyoda/cyoda-cloud-api.proto \
  localhost:9090 \
  describe org.cyoda.cloud.api.grpc.CloudEventsService
```

**Connect as a compute member (mock auth — no token required):**

```
grpcurl -plaintext \
  -import-path ./proto \
  -proto cyoda/cyoda-cloud-api.proto \
  -d '{"id":"join-1","source":"client","spec_version":"1.0","type":"CalculationMemberJoinEvent","text_data":"{\"id\":\"join-1\",\"tags\":[\"my-service\"],\"joinedLegalEntityId\":\"mock-tenant\"}"}' \
  localhost:9090 \
  org.cyoda.cloud.api.grpc.CloudEventsService/StartStreaming
```

**Connect as a compute member (JWT auth):**

```
# With TOKEN exported, -expand-headers fills in ${TOKEN} from the
# environment, so the token stays off the command line.
grpcurl -plaintext \
  -H 'authorization: Bearer ${TOKEN}' -expand-headers \
  -import-path ./proto \
  -proto cyoda/cyoda-cloud-api.proto \
  -d '{"id":"join-1","source":"client","spec_version":"1.0","type":"CalculationMemberJoinEvent","text_data":"{\"id\":\"join-1\",\"tags\":[\"my-service\"],\"joinedLegalEntityId\":\"acme-corp\"}"}' \
  localhost:9090 \
  org.cyoda.cloud.api.grpc.CloudEventsService/StartStreaming
```

## ACTION DETAILS

- `cyoda help grpc proto` — emit raw `.proto` source for `cyoda-cloud-api.proto`, `callout-service.proto` and `cloudevents.proto` (concatenated with separator comments)
- `cyoda help grpc json` — emit the gRPC service `FileDescriptorSet` as JSON (standard protobuf descriptor form)

## SEE ALSO

- config.grpc
- workflows
- cloudevents
- cluster
- callout-endpoints
- errors.COMPUTE_MEMBER_DISCONNECTED
- errors.NO_COMPUTE_MEMBER_FOR_TAG
- errors.DISPATCH_TIMEOUT
- errors.SCHEDULE_FUNCTION_INVALID_RESULT
- errors.DISPATCH_FORWARD_FAILED
- errors.CALLOUT_FAILED
- errors.CALLOUT_SUPERSEDED
- errors.COMMIT_IN_JOINED_TRANSACTION
- errors.MODEL_ADMIN_IN_JOINED_TRANSACTION
