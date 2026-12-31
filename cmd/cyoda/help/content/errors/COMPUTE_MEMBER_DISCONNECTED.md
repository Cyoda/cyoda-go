---
topic: errors.COMPUTE_MEMBER_DISCONNECTED
title: "COMPUTE_MEMBER_DISCONNECTED — compute member could not be reached, or was lost"
stability: stable
see_also:
  - errors
  - errors.NO_COMPUTE_MEMBER_FOR_TAG
  - errors.DISPATCH_TIMEOUT
  - errors.CALLOUT_FAILED
  - grpc
  - callout-endpoints
---

# errors.COMPUTE_MEMBER_DISCONNECTED

## NAME

COMPUTE_MEMBER_DISCONNECTED — the compute member tried for a processor, criterion or function callout could not be reached, or was lost before it answered.

## SYNOPSIS

HTTP: `503` `Service Unavailable`. Retryable: `yes`.

## DESCRIPTION

The compute member chosen for a callout could not be reached, or was lost — before it was handed the work, or after it and before it answered. In the second case the work may or may not have been carried out.

For a compute member that holds a stream to cyoda, this means that its stream ended. For an endpoint, a compute node that cyoda calls (`callout-endpoints`), the message says what happened:

- **compute member could not be reached** — cyoda could not connect, or the compute node refused the stream or ended it before it said that it was ready.
- **the compute member's application could not be reached** — the compute node was ready, but could not connect to its application, or the stream was lost before any of the work was sent. The application did not get the work, unless it had already made a callback for this try.
- **the compute member's application answered with HTTP status 5xx**, or **closed the connection without an answer** — the application had the work and may have carried it out.
- **compute member disconnected during … dispatch** — the stream was lost after the work was sent.
- **… dispatch was broken off: the server is stopping** — the cyoda node shut down. No other compute member is tried.

The server's log names the cause, with the tenant and the name of the endpoint.

The server also raises this code when it evicts a member itself — after `CYODA_KEEPALIVE_TIMEOUT` seconds of inbound silence, or when one write to the member has stalled that long — and every callout in flight on that member fails with this code. It is also the outcome when a member leaves in the instant between being chosen and being handed the request.

Before the hand-off, another compute member is tried while tries are left. After it, another member is tried only for a criterion, a function, or a processor whose configuration declares `idempotent: true`. This code reaches the client when only one try was made, and also when several were made and the last one failed in a way that forbids another. Otherwise, when more than one try failed, the code is `errors.CALLOUT_FAILED`.

Retryable. `retryable: true` speaks for Cyoda's state only. With a `SYNC` or `ASYNC_SAME_TX` processor, a criterion, or a schedule function, the operation failed and its transaction was rolled back, so running it again starts clean — unless an earlier `COMMIT_BEFORE_DISPATCH` processor of the same request had already committed. With a `COMMIT_BEFORE_DISPATCH` processor the part of the operation before the callout stays committed. (An `ASYNC_NEW_TX` processor's failure never reaches the client: the operation continues.) A compute member that was handed the work may have carried it out; what it did outside Cyoda is the application's to reconcile. Persistent failures indicate insufficient compute capacity for the required tags.

## SEE ALSO

- errors
- errors.NO_COMPUTE_MEMBER_FOR_TAG
- errors.DISPATCH_TIMEOUT
- errors.CALLOUT_FAILED
- grpc
- callout-endpoints
