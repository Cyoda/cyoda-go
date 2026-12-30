# Compute nodes that cyoda calls

cyoda-go is the authoritative implementation. This file is the contract Cyoda
Cloud follows if it offers the same.

A **compute node** runs the tenant's code. A **dial-in member** opens the
`startStreaming` stream to cyoda. An **endpoint** is a compute node that cyoda
calls at an address an operator listed. A **callout** is one processor,
criterion or function request, a **try** one attempt to give it to one compute
node, and a **callback** an API request the compute node makes meanwhile with the
transaction token it was given.

## What does not change

- Workflow definitions, their schema version, and the API. No field depends on
  how a compute node is connected.
- The JSON of the calculation requests and responses, the CloudEvent types and
  attributes, and the rules of `callout-failover.md`.
- Dial-in members.

## The protocol

`proto/cyoda/callout-service.proto`, service `CalloutService`, method `callout`,
a bidirectional stream. The platform is the client. One stream is one try. The
proto file is the shared contract: a compute node written for one tier must work
with the other.

1. The compute node sends `ready`. Before that the platform sends nothing of the
   callout.
2. The platform sends `work`: the CloudEvent a dial-in member would get. The
   answer limit starts here, not when the stream is opened.
3. The compute node ends the try with `answer`, `not_delivered` or `app_failed`.
4. `tunnel` frames in both directions are the bytes of one HTTP/2 connection. The
   compute node is its client. Its requests are callbacks to the platform's public
   API, REST and gRPC, and each must carry the transaction token of this try, else
   it is answered `403 FORBIDDEN`. Only a callout with a transaction token has it.

A message has at most 16 MiB. Larger work is not sent: `400 WORKFLOW_FAILED`.

## What a failed try means

| What happened | Another try | Code when it was the only try |
|---|---|---|
| Not reached, or refused the stream; `not_delivered` with no callback seen | always allowed | 503 `COMPUTE_MEMBER_DISCONNECTED` |
| No `ready` in time | always allowed, but no endpoint again | 503 `DISPATCH_TIMEOUT` |
| Stream lost after `work`; `not_delivered` after a callback; `app_failed` with status 500 to 599 or a lost connection | criterion, function, or `idempotent: true` | 503 `COMPUTE_MEMBER_DISCONNECTED` |
| No answer within the answer limit | criterion, function, or `idempotent: true` | 503 `DISPATCH_TIMEOUT` |
| `app_failed` with any other status, not JSON, or too large; an answer that cannot be read, of another kind, or with another `requestId` | no | 400 `WORKFLOW_FAILED` |
| `success: false` | no | 400 `WORKFLOW_FAILED`, the member's `retryable` |

The member id in client text is the endpoint's name in the operator's list, never
its URL.

## Choice, waiting and time

- An endpoint is a candidate at all times for its tenant and tags, in one round
  robin with dial-in members. It is tried at most once per pass over the
  candidates.
- After a pass that tried an endpoint, with tries left, the platform pauses
  (250 ms, 500 ms, 1 s, then 2 s) and starts a new pass. It does not wait for a
  member to attach.
- `CYODA_CALLOUT_READY_TIMEOUT_MS` (default 20 s) bounds the wait for `ready` over
  all tries of one callout.
- The callout's hard limit on time grows by that and by the pauses: 176.75 s at
  the defaults, 296.75 s with the answer limit at its upper bound.

## Who is calling

With JWT the platform sends a callout token in the metadata key
`cyoda-callout-token`: RS256, `typ: callout+jwt`, `iss`, `aud` (the endpoint's URL,
a string), `tenant`, `iat`, `exp`, `jti`. It has no `caas_org_id`, and no door of
the API accepts it. The compute node verifies it with the platform's published
keys. Cloud must refuse such a token at its own API doors too, if it issues them.

## The sidecar

`cyoda sidecar` implements the compute node's side and gives each callout to an
application as an HTTP `POST` (CloudEvents HTTP binding, binary mode). It uses
nothing of a cyoda-go server but `CalloutService`, the published keys, the token
endpoint and the public API. It would work with Cloud if Cloud offers the protocol
above. It adds one error code, `502 CALLBACK_FORWARD_FAILED`, which no server
answers with.

## For Cloud to decide

1. Whether Cloud calls compute nodes at all, and who maintains the list: here it is
   an operator's file, with no API.
2. How callbacks behave there, where they are transactions of their own. The
   connection in the stream still brings them to the platform.

An answer of the wrong kind is refused for dial-in members too; that is in
`callout-failover.md`, section 1, and applies whatever is decided here.
