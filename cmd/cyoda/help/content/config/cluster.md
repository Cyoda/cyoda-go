---
topic: config.cluster
title: "cyoda cluster & dispatch configuration"
stability: stable
see_also:
  - config
  - config.grpc
  - run
---

# config.cluster

## NAME

config.cluster — multi-node clustering, gossip, and cross-node dispatch env vars.

## DESCRIPTION

- `CYODA_CLUSTER_ENABLED` (bool, default: `false`) — enable multi-node clustering.
- `CYODA_NODE_ID` (string, default: unset) — unique node identifier; required when `CYODA_CLUSTER_ENABLED=true`; any non-empty string is accepted. It must be distinct on every node: a hand-over between nodes is sealed for the node it is sent to, by this id, so two nodes sharing one id can open each other's (see the `cluster` help topic, `DISPATCH REPLAY PROTECTION`). A node that finds its id already held by a live node of the cluster keeps trying for the whole of `CYODA_STARTUP_TIMEOUT` and refuses to start if the id is still held when that budget runs out, naming this setting, the address the id was found at and the seed it was learned from; the node already holding it keeps serving. The retrying is what a crash needs: a node that did not leave gracefully and comes back at another address finds its peers still holding the record of its previous life, and nothing distinguishes that record from another node's — so the first attempts are refused, and the node starts on the attempt made after its peers have reaped the record, usually a few seconds later. The check runs only while a node is starting, and it runs there twice over: on the join exchange with a seed, and on the membership gossip that follows it, which is what two nodes starting at the same instant have instead of an exchange. It does **not** run afterwards. Once a node is serving, an id claimed from a second address is logged at ERROR, once per address, and nothing else happens: both nodes keep serving under the one id, and each can open the other's hand-overs. Two clusters that each started healthily under overlapping ids and only later meet — a network policy opened, a namespace split joined up, a partition healed — are exactly that case, and so is a node started with no seeds that is later given some. Watch for the ERROR line, fix the id and restart the node that has the wrong one. Together with `CYODA_NODE_ADDR` and `CYODA_GRPC_NODE_ADDR` it must fit the 512-byte gossip metadata (406 bytes for the three values together; 106 bytes are framing, the longest list version and the longest node state); a node whose identity does not fit refuses to start.
- `CYODA_NODE_ADDR` (string, default: `http://localhost:8080`) — this node's HTTP base URL; must include scheme (`http://` or `https://`). Peers proxy requests to it, so `CYODA_HTTP_BIND_ADDRESS` must be an address they can reach (`0.0.0.0` on a multi-host cluster; the default `127.0.0.1` serves only nodes on the same host).
- `CYODA_GRPC_NODE_ADDR` (string, default: unset) — this node's gRPC endpoint advertised to peers (`host:port`, no scheme). When set, peers dial this address for cross-node gRPC callback forwarding. When unset, peers derive the gRPC address from this node's HTTP host plus their own `CYODA_GRPC_PORT` (uniform-deployment default). Either way, `CYODA_GRPC_BIND_ADDRESS` must be an address peers can reach.
- `CYODA_GOSSIP_ADDR` (string, default: `:7946`) — gossip protocol listen address; format `[host]:port` — parsed via `net.SplitHostPort`; invalid format causes startup failure.
- `CYODA_GOSSIP_STABILITY_WINDOW` (duration, default: `2s`) — gossip stability window.
- `CYODA_SEED_NODES` (string, default: empty) — comma-separated list of seed node addresses (e.g., `node1.example.com:7946,node2.example.com:7946`); empty means single-node or seed-discovery handled externally.
- `CYODA_HMAC_SECRET` (string, default: unset) — hex-encoded HMAC secret for inter-node dispatch authentication; required when `CYODA_CLUSTER_ENABLED=true`. Supports `_FILE` suffix. Single root secret for gossip encryption, dispatch AEAD, and tx-token signing; no versioned-key rotation — changing it requires a full-cluster stop/start (see the `cluster` help topic, `SECRET ROTATION`).
- `CYODA_PROXY_TIMEOUT` (duration, default: `30s`) — the bound on the wait for a transaction's owner to begin answering a request forwarded to it (HTTP: its response headers; gRPC: a unary call's response, or a streamed call's first message), past which the request answers `503 TRANSACTION_NODE_UNAVAILABLE`, not retryable once the request was sent, because the owner may have run it; also the bound on one platform clock confirmation round (every peer contacted in parallel), and the bound on each status ask of `GET /platform/cluster`; half of it bounds the database check of the node that answers the ask (see the `cluster` help topic, `CLUSTER STATUS`). Must be `> 0`; startup fails otherwise.
- `CYODA_DISPATCH_WAIT_TIMEOUT` (duration, default: `5s`) — the patience: how long one callout waits, in total, for a compute member with matching tags to exist. It applies on a single node as in a cluster and whatever the callout's `retryPolicy` — waiting for a member to exist is not a retry and costs no try. The wait ends the moment a member attaches or a peer announces one. `0` disables waiting: a callout with no member fails at once with `NO_COMPUTE_MEMBER_FOR_TAG`. A callout that a listed endpoint matches is tried there and does not use this wait (`cyoda help callout-endpoints`). Must not be negative; startup fails otherwise.
- `CYODA_DISPATCH_CONNECT_TIMEOUT` (duration, default: `2s`) — time allowed to open the connection when a callout is handed over to another node. A node that cannot be connected to costs no try; the next one is asked. Behind a sidecar or an ingress the connection always opens and a dead peer shows as a 502–504, which counts as one try. Must be `> 0`; startup fails otherwise.
- `CYODA_CALLOUT_HANDOVER_ALLOWANCE` (duration, default: `30s`) — what the owning node allows a hand-over on top of `tries left × answer limit`, and a part of a callout's overall deadline (`tries × answer limit + CYODA_DISPATCH_WAIT_TIMEOUT + this`; 155 s at the defaults). For a callout that a listed endpoint matches, the deadline also has `CYODA_CALLOUT_READY_TIMEOUT_MS` and the pauses between tries: 176.75 s (see `cyoda help config grpc`). Must be `> 0`; startup fails otherwise.
- `CYODA_CALLOUT_PASS_ALLOWANCE` (duration, default: `30s`) — how long the transaction token given to a compute member outlives its try's answer limit: the margin for routing a callback between nodes and for clocks that differ between them. It is also a part of the life of the callout token sent to an endpoint: `CYODA_CALLOUT_READY_TIMEOUT_MS` plus this. Must be `> 0`; startup fails otherwise.

The tries and answer-limit settings for a callout are in `config grpc`.

## SEE ALSO

- config
- config.grpc
- run
