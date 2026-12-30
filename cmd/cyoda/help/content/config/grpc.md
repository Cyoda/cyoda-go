---
topic: config.grpc
title: "grpc configuration"
stability: stable
see_also:
  - config
  - grpc
  - callout-endpoints
  - run
---

# config.grpc

## NAME

config.grpc — gRPC listener settings and compute-node credentials.

## SYNOPSIS

cyoda exposes a gRPC endpoint for compute-node integration. The listener port is configured
via `CYODA_GRPC_PORT` and its address via `CYODA_GRPC_BIND_ADDRESS`, which is loopback by
default. The listener serves plaintext: TLS comes from the ingress,
gateway or service mesh in front of it. External compute nodes authenticate as an M2M
client of their own (see `cyoda help auth integration`). With `CYODA_HTTP_SERVE_GRPC=true`
the HTTP port answers gRPC too (see `cyoda help config`, Server options). The `CYODA_COMPUTE_*` variables
below are read by compute-node clients, not by the server.

## OPTIONS

### gRPC listener

- `CYODA_GRPC_PORT` — gRPC listen port (default: `9090`)
- `CYODA_GRPC_BIND_ADDRESS` — gRPC listener bind address: a bare host, IPv4
  or IPv6, without brackets (`::1`, not `[::1]`). The default is loopback, so
  only compute nodes on the same host can connect. Set `0.0.0.0` (or `::`)
  when compute nodes or cluster peers on other hosts, or a container's port
  mapping, must reach it. With `CYODA_IAM_MODE=mock`, a listener that is not
  on loopback logs a WARN at startup (default: `127.0.0.1`)
- `CYODA_KEEPALIVE_INTERVAL` — seconds between server keep-alive pings to each
  compute member; also the transport keepalive idle time (default: `10`)
- `CYODA_KEEPALIVE_TIMEOUT` — seconds of inbound silence or write stall before
  a compute member is evicted; also the transport keepalive ack timeout
  (default: `30`)

### Compute-node callouts

A callout is one processor, criterion or function request sent to a compute
member. These settings apply on a single node and in a cluster alike.

- `CYODA_RETRY_FIXED_NUM_RETRIES` — retries after the first try, for a callout
  whose `retryPolicy` is `FIXED` or unset; `retryPolicy: NONE` always means one
  try. The normal number of tries is this plus one. Must be `>= 0`; startup
  fails otherwise (default: `3`)
- `CYODA_CALLOUT_RESPONSE_TIMEOUT_MS` — how long a node waits for one compute
  member's answer when the callout sets no `responseTimeoutMs` of its own.
  Must be `>= 1` and no larger than `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`;
  startup fails otherwise (default: `30000`)
- `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS` — upper bound on `responseTimeoutMs`
  for processors, criterion functions and scheduled-transition functions.
  Workflow import refuses a larger value with `400 VALIDATION_FAILED`. The
  bound is a server setting, so a workflow exported from one deployment can be
  refused by another with a lower bound. A stored workflow whose value exceeds
  a bound lowered after it was imported is not clamped: its callout fails,
  naming this setting. Must be `>= 1`; startup fails otherwise
  (default: `60000`)
- `CYODA_CALLOUT_ENDPOINTS_FILE` — path of the YAML file that lists the
  compute nodes cyoda calls at an address, their *endpoints*
  (`cyoda help callout-endpoints`). It is read once, at startup; startup fails
  when it is missing, empty or wrong. Every node of a cluster needs the same
  file (default: unset, no endpoints)
- `CYODA_CALLOUT_READY_TIMEOUT_MS` — how long one callout waits, over all its
  tries of endpoints, for an endpoint to connect and say that it is ready. The
  answer limit starts after that. When this time is used up, no endpoint is
  tried again for the callout. Must be `>= 1`; startup fails otherwise
  (default: `20000`)
- `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES` — ceiling on the answer to a
  callback, a request a compute member makes under its transaction token. Such
  an answer is built in memory and sent only once the transaction has been let
  go of, so everything waiting on that transaction — the end of the callout
  included — waits behind those bytes. A larger answer fails the callback with
  `413 JOINED_RESPONSE_TOO_LARGE` and is never sent in part, on the HTTP door
  and on both gRPC doors — the unary one and the server-streaming one, where
  the frames of a chunked collection count together.
  The member's remedy is to page the read; raise this when a deployment's
  members legitimately read more in one callback, at the cost of memory held on
  the owning node. It does not govern ordinary, unjoined requests, nor the
  callback's own request body — that is a fixed 10 MiB, which no setting moves.
  Must be `> 0`; startup fails otherwise (default: `10485760`, 10 MiB)
- `CYODA_CALLOUT_JOINED_MAX_WAITERS` — how many of a compute member's callbacks
  may queue for one transaction behind the one holding it. On the in-tree
  backends callbacks of one transaction are served one at a time; past the cap
  a callback is refused with `503 TOO_MANY_JOINED_REQUESTS`, retryable, having
  touched nothing. The count is deliberately conservative: it includes callers
  that are about to be admitted, and the wait that is never refused (a callback
  resuming after a callout of its own) takes a place in it too. Read the value as a floor on how many callbacks are served, not an
  exact admission count — at a small setting a callback can be refused while the
  transaction is in fact free a moment later. Firing many callbacks at one
  transaction at once buys a member no speed, so the cap enforces documented
  advice rather than introducing a rule. Must be `> 0`; startup fails otherwise
  — there is no "unlimited" value (default: `128`)

  This setting bounds how many callbacks may queue, not how many bytes they hold.
  The cap is read before a callback's body is, so that a refusal costs
  the node no buffer, but the reading reserves nothing: callbacks that arrive
  together can all pass it, and each then buffers its whole request — up to the
  fixed 10 MiB above — before taking its place in the queue. There is no
  setting for the request side, and no byte ceiling on the queue as a whole.
  Sizing a node means multiplying: the cap, times the request bodies a member
  actually sends, times the transactions under callout at once. At the default
  of `128` the arithmetic reaches a gigabyte of request bodies for a single
  transaction if its member sends 10 MiB callbacks in bursts. Lower the cap for
  a member that sends large bodies; raise it for one that legitimately submits
  small ones in bursts.

Tries multiply the answer limit. With the PostgreSQL backend a callout holds
its transaction's connection idle while it waits, and
`CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` (default `5m`) reclaims a connection idle
that long. The relation is documented, not enforced: keep
`(retries + 1) × the upper bound`, plus `CYODA_DISPATCH_WAIT_TIMEOUT` and
`CYODA_CALLOUT_HANDOVER_ALLOWANCE`, under that ceiling — 275 s at the upper
bound with every other default. For a callout that an endpoint matches, add
`CYODA_CALLOUT_READY_TIMEOUT_MS` and the pauses between its tries (250 ms,
500 ms, 1 s, then 2 s each; one fewer than the tries) — 296.75 s at the upper
bound with every other default, and 176.75 s with the default answer limit. The transaction token a compute member
receives outlives its try by `CYODA_CALLOUT_PASS_ALLOWANCE`, on a single node
too. The wait, the hand-over allowance and the token's allowance are described in `config cluster`.

### Compute-node client

These variables are the convention of cyoda's own test compute node
(`cmd/compute-test-client`, used by the parity test suites). The server does
not read them, and a compute node you write may take its endpoint and
credentials from any configuration. A compute node opens the stream with its
client's own `client_credentials` token, and sends that token as the bearer on
every callback, together with the callout's transaction token (`X-Tx-Token`
header or `tx-token` metadata) when the callback joins the callout's
transaction.

- `CYODA_COMPUTE_GRPC_ENDPOINT` — gRPC endpoint for the compute node to connect to,
  e.g. `localhost:9090` (required when running as a compute client)
- `CYODA_COMPUTE_CLIENT_ID` — id of the M2M client the compute node
  authenticates as (required when running as a compute client)
- `CYODA_COMPUTE_TENANT_ID` — tenant of that M2M client (required when
  running as a compute client)
- `CYODA_COMPUTE_CLIENT_SECRET` — secret of that M2M client (required when
  running as a compute client)
- `CYODA_COMPUTE_HTTP_BASE` — HTTP base URL of the cyoda instance (required when
  running as a compute client). The compute node gets its bearer from
  `/api/tenants/{tenant}/oauth/token` there with the client-credentials grant, and gets a new one
  before the old one expires. It also calls back into this URL (e.g. to join the
  originating transaction).

## EXAMPLES

**Server (default port, loopback only):**

```
CYODA_GRPC_PORT=9090
```

**Server reachable from other hosts:**

```
CYODA_GRPC_BIND_ADDRESS=0.0.0.0
CYODA_GRPC_PORT=9090
```

**Compute node client:**

```
CYODA_COMPUTE_GRPC_ENDPOINT=cyoda.internal:9090
CYODA_COMPUTE_HTTP_BASE=http://cyoda.internal:8080
CYODA_COMPUTE_TENANT_ID=<tenant>
CYODA_COMPUTE_CLIENT_ID=<client id>
CYODA_COMPUTE_CLIENT_SECRET=<client secret>
```

## SEE ALSO

- config
- grpc
- callout-endpoints
- run
