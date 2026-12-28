---
topic: errors.STORAGE_UNAVAILABLE
title: "STORAGE_UNAVAILABLE — storage could not serve the request"
stability: stable
see_also:
  - errors
  - errors.CONFLICT
  - config.database
---

# errors.STORAGE_UNAVAILABLE

## NAME

STORAGE_UNAVAILABLE — the storage layer could not supply a connection, or the transaction the request was running in is gone.

## SYNOPSIS

HTTP: `503` `Service Unavailable`. Retryable: `yes`.

## DESCRIPTION

Raised in four cases, all transient:

- A connection pool could not supply a connection within `CYODA_POSTGRES_ACQUIRE_TIMEOUT` (default `10s`). This applies to an operation that opens a transaction — every entity create, update, patch and delete, a schema extension, a model unlock, and an async search's scan and result writes — and to one that needs a second connection while your transaction already holds one (a point-in-time read, a model read, or an async-search submit issued inside a transaction). Such an operation fails fast here rather than queueing behind a saturated pool. A statement issued outside a transaction — an entity read, list, search or statistics read, an audit read, any other model, workflow or message read or write — is not bounded by this deadline: it waits for a free connection instead (see `cyoda help config database`).
- An operation found its transaction already aborted because the connection sat idle inside it for longer than `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` (default `5m`). The usual cause is a workflow processor whose `responseTimeoutMs` exceeds that ceiling.
- The database connection went away underneath the operation — the session was terminated, or the network dropped it.
- PostgreSQL could not be connected to: it is starting up, shutting down or in crash recovery, it has no connection slot left, or the network cannot reach it.

Each case applies to a schema extension too, including one for data a workflow processor returns: the write that extends answers this code.

Retryable. The same request may well succeed on a second attempt. Repeated occurrences mean the database is down, the pool is undersized for the offered load, a workflow holds transactions open across a callout longer than the ceiling allows, or the link to the database is unstable.

A statement cancelled by `CYODA_POSTGRES_STATEMENT_TIMEOUT` is **not** reported here. Re-running it would exceed the same ceiling again, so it is a `500` with a ticket rather than a retryable `503`; the server log names the setting that fired. A statement timeout while the store is producing a consistency time is reported as `CONSISTENCY_TIME_UNAVAILABLE`, not as a `500`.

A database that is out of disk space or memory is **not** reported here either: it stays so until an operator acts. The answer is a `500` with a ticket, and the server log names the cause.

When the connection ends while a write is being committed, the write may have been applied. If sending it again could apply it twice, the answer is a `500` with a ticket, not this code: check whether the write was applied before you send it again. A message or an async search job cannot be looked up without its id, so sending one again may create a second one. If the write cannot be applied twice, the answer is this code. A repeat can then be refused because the first one did its work: a `409` for a model that is already unlocked, a `404` for one that is already deleted.

See `cyoda help config database` for the pool and ceiling settings.

## SEE ALSO

- errors
- errors.CONFLICT
- config.database
