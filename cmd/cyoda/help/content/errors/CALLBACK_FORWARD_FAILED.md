---
topic: errors.CALLBACK_FORWARD_FAILED
title: "CALLBACK_FORWARD_FAILED — the sidecar could not pass a callback on to cyoda"
stability: stable
see_also:
  - errors
  - errors.CALLOUT_SUPERSEDED
  - errors.UNAUTHORIZED
  - grpc
---

# errors.CALLBACK_FORWARD_FAILED

## NAME

CALLBACK_FORWARD_FAILED — `cyoda sidecar` got no answer from cyoda for a request that the application sent through it.

## SYNOPSIS

HTTP: `502` `Bad Gateway`. Retryable: only when the request was not sent.

## DESCRIPTION

Only the sidecar answers with this code; a cyoda node does not. The application sends its requests to cyoda through the sidecar's callback port, and the sidecar passes on whatever cyoda answers. It answers itself when there is nothing to pass on:

- **Not connected.** No connection to cyoda could be made, or cyoda could not give the sidecar's client a token at the moment. `retryable` is `true`; the gRPC status is `Unavailable`.
- **No token.** Cyoda refused the sidecar's client a token. Not retryable; the gRPC status is `Unknown`.
- **Lost.** The connection was lost, or cyoda dropped the request, before cyoda answered. Not retryable; the gRPC status is `Unknown`.

In the first two cases the request was not sent, so nothing was done. When not connected, back off and send it again. The second case lasts until the client id, the client secret or the address in the sidecar's settings is corrected.

In the last case cyoda may have carried the request out. Do not send a write again unless a repeat does no harm: read the entity first to see whether the write is there.

The gRPC methods `entityManage`, `entityManageCollection`, `entitySearch` and `entitySearchCollection` answer with their error envelope, in which the code is the prefix of `message` and `retryable` is as above. The other methods end with the gRPC status given above.

When the connection is lost after a part of cyoda's answer was passed on, the answer breaks off instead: the HTTP connection is closed or the stream is reset. When the callout that a transaction token belongs to ends while its request is open, the answer is `CALLOUT_SUPERSEDED`.

The message does not give the cause. The sidecar logs it at ERROR.

## SEE ALSO

- errors
- errors.CALLOUT_SUPERSEDED
- errors.UNAUTHORIZED
- grpc
