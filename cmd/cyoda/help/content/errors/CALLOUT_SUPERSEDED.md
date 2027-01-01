---
topic: errors.CALLOUT_SUPERSEDED
title: "CALLOUT_SUPERSEDED — this compute node was replaced, or its callout has ended"
stability: stable
see_also:
  - errors
  - errors.TRANSACTION_NOT_FOUND
  - errors.TRANSACTION_EXPIRED
  - errors.DISPATCH_TIMEOUT
  - errors.COMPUTE_MEMBER_DISCONNECTED
  - callout-endpoints
  - cli.sidecar
---

# errors.CALLOUT_SUPERSEDED

## NAME

CALLOUT_SUPERSEDED — a request carrying a transaction token was refused because the processor, criterion or function request it belongs to is no longer this compute node's.

## SYNOPSIS

HTTP: `410` `Gone`. Retryable: `no`.

## DESCRIPTION

A compute node receives a transaction token with each processor, criterion or function request, and presents it on the API requests it makes while it works. The token is valid for that one request on that one compute node. This error fires when the token is presented after cyoda gave the same work to another compute node — because this one did not answer within its answer limit, or its connection dropped — or after the request ended: answered, failed or abandoned. The transaction itself is still open; once it has ended the answer is `TRANSACTION_NOT_FOUND` instead.

The request is refused before it reads or writes anything. A request that was already reading or writing when the work moved on runs to its end, and is then discarded and answered with this error: none of its writes are kept, except a schema extension it made, which stays (`cyoda help models`, SCHEMA EXTENSION). On the in-tree backends (memory, SQLite, PostgreSQL) the work goes on only once that request has ended. On a backend with location-independent transactions nothing waits for it: the work goes on at once, and the request is refused completion when it ends.

A compute node that receives this error must stop working on that request: nothing further it sends under that token is accepted, and its answer is discarded. Whatever it did outside cyoda before it was replaced is the application's to reconcile; a processor declared `idempotent` promises that a repeat on another compute node is safe.

`cyoda sidecar` answers with this error itself when a transaction token belongs to no callout that is open there: the callout has ended, or its stream to cyoda broke, also while the request was under way. It then cannot tell whether the transaction is still open, so it gives this answer after the transaction's end too. What to do is the same: stop.

Not retryable. Over gRPC the code is the message prefix of the `CLIENT_ERROR` envelope. From the sidecar, a method other than `entityManage`, `entityManageCollection`, `entitySearch` and `entitySearchCollection` ends with the status `FailedPrecondition` instead.

## SEE ALSO

- errors
- errors.TRANSACTION_NOT_FOUND
- errors.TRANSACTION_EXPIRED
- errors.DISPATCH_TIMEOUT
- errors.COMPUTE_MEMBER_DISCONNECTED
- callout-endpoints
- cli.sidecar
