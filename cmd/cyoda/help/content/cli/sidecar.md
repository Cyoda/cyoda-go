---
topic: cli.sidecar
title: "cyoda sidecar — let a plain web service be a compute node"
stability: stable
see_also:
  - cli
  - callout-endpoints
  - grpc
  - auth.clients
  - config
  - errors.CALLOUT_SUPERSEDED
  - errors.CALLBACK_FORWARD_FAILED
  - errors.FORBIDDEN
---

# cli.sidecar

## NAME

cli.sidecar — take callouts from cyoda and give them to an application as HTTP requests.

## SYNOPSIS

`cyoda sidecar`

## DESCRIPTION

`cyoda sidecar` runs beside an application that speaks only HTTP, on the same host or as a second container of the same instance. Together they are a compute node that cyoda calls at an address. The sidecar opens no store and is not a cyoda node. `cyoda help callout-endpoints` describes what the application must do, with a complete example.

It has two ports:

- **Callouts** — `CYODA_SIDECAR_BIND_ADDRESS:CYODA_SIDECAR_PORT` (default: `127.0.0.1:8090`). Cyoda calls the compute node here, by gRPC over cleartext HTTP/2. Let the platform or a proxy in front end TLS. Set the bind address to `0.0.0.0` when callers on other hosts, or the platform's own proxy, must reach it.
- **Callbacks** — `127.0.0.1:CYODA_SIDECAR_CALLBACK_PORT` (default: `127.0.0.1:8091`). The application sends its requests to cyoda here. This port is always on loopback, which no setting changes: whoever reaches it acts as the compute node.

**Callouts.** The sidecar posts each callout to `CYODA_SIDECAR_APP_URL` as a CloudEvent in the binary mode of the CloudEvents HTTP binding: the attributes are `ce-…` headers and the body is the event's JSON. The application answers `200` with `Content-Type: application/json` and the JSON that a compute node sends as its response, `requestId` included. `cyoda help callout-endpoints` lists the headers, the answers and what cyoda makes of each. A callout and its answer have at most 16 MiB each. Redirects are not followed.

**Callbacks.** The application calls the sidecar by `http://127.0.0.1:8091` in place of cyoda's address, with the same paths, over HTTP/1.1, HTTP/2 or gRPC. Write `127.0.0.1` and not `localhost`, which can mean `::1`, where the port is not open. The host of a request must be `localhost` or a loopback address, and the application must not copy the headers `Origin` and `Sec-Fetch-Site` of a request it received onto a callback. The sidecar refuses other hosts, and requests that these headers mark as sent by a browser, with `403 FORBIDDEN`. That includes an address typed into a browser: open cyoda's `/docs` at cyoda's own address. A request joins the callout's transaction when it carries the callout's transaction token, which is in the header `ce-cyodatxtoken`, as `X-Tx-Token` (HTTP) or `tx-token` metadata (gRPC). Without a transaction token the request goes to cyoda's public address. Once the callout has ended, a request with its transaction token is refused with `CALLOUT_SUPERSEDED`. When cyoda gives no answer the application gets `CALLBACK_FORWARD_FAILED`. The request line and the headers of a callback together may take 64 KiB; above that the application gets status `431` without an error code.

With a client id and secret, the sidecar adds its client's bearer token to a request that has no `Authorization` header. It leaves any other `Authorization` as it is, so an application can send an on-behalf-of token. Without a client it adds nothing.

Requests to cyoda do not go through a proxy: `HTTP_PROXY` and `HTTPS_PROXY` have no effect.

## START AND STOP

A missing or contradictory setting, or a port that cannot be opened, ends the process with exit code `1`. The log names the setting.

Both ports are open from the start. Callbacks are served at once, so the application can use cyoda while it starts. A callout waits until the application accepts connections, so a probe that only connects to the callout port does not show that the application is ready. Cyoda waits a limited time for a compute node to be ready: `CYODA_CALLOUT_READY_TIMEOUT_MS`, 20 seconds by default.

When the application refuses a connection for a callout, it is taken to be gone. The sidecar then takes no new callout, lets the open ones finish, and exits with code `1`, so that the platform starts a new instance. On SIGINT or SIGTERM it does the same and exits with code `0`. In both cases what is still open after 10 seconds is cut off. A second signal ends the process at once.

## OPTIONS

`cyoda sidecar` accepts no flags and no arguments; any argument is refused with exit code `2` before anything starts. The one exception is a lone `-h` or `--help`, which prints this topic and exits `0`.

## ENVIRONMENT VARIABLES

Read from the process environment and the env files, as the server reads them; see the profile loader in `cyoda help config`. An empty variable counts as one that is not set.

- `CYODA_SIDECAR_APP_URL` (required) — where callouts are posted, path included. `http://` or `https://`, without a user.
- `CYODA_SIDECAR_CYODA_URL` (required) — cyoda's public address with its context path, for example `https://cyoda.example.com/api`. `http://` or `https://`, without a user, query or fragment. The keys that verify callers and the client's tokens come from here, and requests without a transaction token go to its host. Use `https://` when the way there is not trusted. Over `http://` everything sent there travels in clear, access tokens and the client's secret included, and someone on that way can replace the keys and so give the application work as if from cyoda. An `http://` address that is not loopback logs a WARN at startup, here and in `CYODA_SIDECAR_CYODA_GRPC_URL`.
- `CYODA_SIDECAR_CYODA_GRPC_URL` (default: scheme and host of `CYODA_SIDECAR_CYODA_URL`) — cyoda's public address for gRPC requests without a transaction token, for example `https://grpc.example.com` or `http://cyoda:9090`. It needs `http://` (cleartext HTTP/2) or `https://` and has no path. Set it when cyoda serves gRPC on a port of its own. Use `https://` when the way there is not trusted: over `http://` everything sent there travels in clear, access tokens included.
- `CYODA_SIDECAR_AUDIENCE` (required when the caller check is `token`) — the URL of this compute node, written exactly as `url` in the operator's list of endpoints (`CYODA_CALLOUT_ENDPOINTS_FILE` of the server): in lower case, without a path, a trailing slash or the scheme's default port. With an `http://` URL everything on the stream from cyoda travels in clear, access tokens included; if it is not loopback, a WARN is logged at startup.
- `CYODA_SIDECAR_TENANT_ID` (required) — the tenant of this compute node. With the caller check `token` the sidecar takes callouts of this tenant only. It is also the tenant of the client.
- `CYODA_SIDECAR_CLIENT_ID`, `CYODA_SIDECAR_CLIENT_SECRET` (default: unset) — the M2M client the application's requests are made with (see `cyoda help auth clients`). Set both or neither, and neither with the caller check `none`. The secret can come from a file named by `CYODA_SIDECAR_CLIENT_SECRET_FILE`, which wins over the plain variable.
- `CYODA_SIDECAR_BIND_ADDRESS` (default: `127.0.0.1`) — bind address of the callout port: a bare host, IPv4 or IPv6, without brackets (`::1`, not `[::1]`).
- `CYODA_SIDECAR_PORT` (default: `8090`) — the callout port.
- `CYODA_SIDECAR_CALLBACK_PORT` (default: `8091`) — the callback port. It must differ from the callout port. For `0`, either port is chosen by the system and named in the log.
- `CYODA_SIDECAR_CALLER_CHECK` (default: `token`) — `token` takes callouts only from the cyoda at `CYODA_SIDECAR_CYODA_URL`, which proves itself with a signed token. `none` takes them from every caller: use it with a server in mock IAM mode, which sends no token. It is refused together with a client: the application's callbacks carry the client's token, and every caller would get it. Whoever reaches the callout port can give the application work, and gets everything the application sends in its callbacks, access tokens included. When `none` is used and the callout port is not on loopback, a WARN is logged.
- `CYODA_LOG_LEVEL` (default: `info`) — `debug|info|warn|error`.

## EXIT CODES

- `0` — ended by SIGINT or SIGTERM, or a lone `-h` / `--help`.
- `1` — a missing or contradictory setting, a port that cannot be opened, an application that no longer accepts connections, a server that failed while running, or an internal error.
- `2` — an argument other than a lone `-h` / `--help`. Go's status for an unrecovered panic is also `2`.

## EXAMPLES

```
# Beside an application on port 8080, for an instance whose url in the list of
# endpoints is https://orders.example.com
CYODA_SIDECAR_APP_URL=http://127.0.0.1:8080/callouts \
  CYODA_SIDECAR_CYODA_URL=https://cyoda.example.com/api \
  CYODA_SIDECAR_AUDIENCE=https://orders.example.com \
  CYODA_SIDECAR_TENANT_ID=acme \
  CYODA_SIDECAR_CLIENT_ID=orders-node \
  CYODA_SIDECAR_CLIENT_SECRET_FILE=/run/secrets/orders-node \
  CYODA_SIDECAR_BIND_ADDRESS=0.0.0.0 \
  cyoda sidecar
```

## SEE ALSO

- cli
- callout-endpoints
- grpc
- auth.clients
- config
- errors.CALLOUT_SUPERSEDED
- errors.CALLBACK_FORWARD_FAILED
- errors.FORBIDDEN
