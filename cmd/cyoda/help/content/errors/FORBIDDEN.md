---
topic: errors.FORBIDDEN
title: "FORBIDDEN — caller lacks required role or permission"
stability: stable
see_also:
  - errors
  - errors.UNAUTHORIZED
  - auth
  - callout-endpoints
---

# errors.FORBIDDEN

## NAME

FORBIDDEN — the authenticated caller does not have the role or permission required to perform the operation.

## SYNOPSIS

HTTP: `403` `Forbidden`. Retryable: `no`.

## DESCRIPTION

The request was authenticated successfully but the caller does not have the role or tenant required by the endpoint. Joining a transaction owned by another tenant also produces this error.

One cause: the token lacks `ROLE_M2M`, which every operation requires except `GET /account`, `GET /platform/clock` and the client, trusted-key, key-pair, `POST /platform/clock`, `GET /platform/cluster` and `/admin/*` operations. The detail is "this operation requires ROLE_M2M"; over gRPC the call fails with `PermissionDenied` and the same text. See `auth`.

Another cause: the endpoint needs a platform operator: `ROLE_ADMIN` in the tenant `PLATFORM` (signing key pairs, `POST /platform/clock`, `GET /platform/cluster`, `/admin/*`). An admin of any other tenant gets this error with the detail "platform operator required".

An on-behalf-of token — one the token exchange issued for a user — never administers: the client, trusted-key, key-pair, `POST /platform/clock`, `GET /platform/cluster` and `/admin/*` operations refuse it with the detail "on-behalf-of tokens cannot administer", whatever its roles. It also joins only a transaction begun for its own user: a request that presents another user's transaction token gets the detail "an on-behalf-of request may join only its own user's transaction". Over gRPC that refusal comes in the RPC's error envelope (`Success: false`) with the same text.

`cyoda sidecar` answers with this error itself when a request on its callback port does not come from the application: its `Host` (`:authority` over HTTP/2 and gRPC) is neither `localhost` nor a loopback address, or a browser sent it: it has a `Sec-Fetch-Site` header, whatever the value, or an `Origin` header that names another origin. Call the sidecar by `127.0.0.1`, and do not pass on these two headers of the requests that the application itself receives.

A callback that a compute node sends on the stream of a callout (`callout-endpoints`, WITHOUT THE SIDECAR) must carry the transaction token of that callout. With another token, or none, it gets this error with the detail "a callback on a callout's stream must carry that callout's transaction token".

Not retryable with the same token. Access depends on the token's role claims and, for some endpoints, its tenant.

## SEE ALSO

- errors
- errors.UNAUTHORIZED
- auth
- callout-endpoints
