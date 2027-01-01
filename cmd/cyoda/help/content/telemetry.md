---
topic: telemetry
title: "telemetry — OpenTelemetry emission"
stability: evolving
see_also:
  - config
  - cli.serve
  - cli.health
  - config.auth
---

# telemetry

## NAME

telemetry — OpenTelemetry trace, metric, and log emission configuration.

## SYNOPSIS

```
CYODA_OTEL_ENABLED=true \
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 \
OTEL_SERVICE_NAME=cyoda \
cyoda
```

## DESCRIPTION

cyoda-go integrates the OpenTelemetry Go SDK (`go.opentelemetry.io/otel`). The
**metric scrape pipeline is always on**: at startup the binary creates a meter
provider with an OpenTelemetry → Prometheus exporter and serves it at
`:9091/metrics`, regardless of `CYODA_OTEL_ENABLED`. No collector is required to
scrape metrics.

`CYODA_OTEL_ENABLED` (default `false`) additionally enables **OTLP push** — the
OTLP metric and trace exporters and the tracer provider — for environments with
an OTel collector. When it is `false`, tracing is off and nothing is pushed, but
application metrics are still exposed at `/metrics`.

Which application metrics appear:
- **Auth metrics** (`cyoda.auth.secret_checks.refused`,
  `auth.signingkeys.reconcile_*`) — always exposed when IAM runs in `jwt` mode.
- **Transaction and dispatch metrics** (`cyoda_tx_*`, `cyoda_dispatch_*`) —
  exposed when `CYODA_OTEL_ENABLED=true` (their instrumentation decorators are
  enabled with full observability).
- Go runtime and process metrics are always present.

cyoda's own instrumentation scope names are `github.com/cyoda/cyoda-go`
(the server's spans and metrics), `github.com/cyoda/cyoda-go/workflow` (the
workflow engine's spans) and `github.com/cyoda/cyoda-go/plugins/postgres`
(the postgres storage plugin's pool metrics); the HTTP and gRPC
instrumentation that `CYODA_OTEL_ENABLED=true` adds has scopes of its own.
The scope appears on OTLP-pushed traces and metrics only: the
`:9091/metrics` scrape carries no scope label.

## ENV VARS

**cyoda-specific:**

- `CYODA_OTEL_ENABLED` — `true` to enable OTLP push (the OTLP metric and trace exporters) and the otelhttp/gRPC tracing middleware; `false` (default) leaves tracing off and OTLP disabled, but the Prometheus scrape pipeline and `/metrics` remain active. All standard `OTEL_*` env vars are only read when this is `true`.
- `CYODA_METRICS_BEARER` — static Bearer token required on `GET :9091/metrics`. When empty (default), `/metrics` is unauthenticated. Supports `_FILE` suffix: `CYODA_METRICS_BEARER_FILE=<path>` takes precedence over the plain var.
- `CYODA_METRICS_REQUIRE_AUTH` — `true` to refuse startup when `CYODA_METRICS_BEARER` is unset. Default `false`. The Helm chart sets this to `true` for shared-cluster deployments.

**Standard OTel env vars read by cyoda-go when `CYODA_OTEL_ENABLED=true`:**

- `OTEL_EXPORTER_OTLP_ENDPOINT` — base URL of the OTLP HTTP collector (e.g. `http://localhost:4318`). Applies to both trace and metric exporters unless overridden by signal-specific vars. The scheme decides about TLS: `OTEL_EXPORTER_OTLP_INSECURE`, `OTEL_EXPORTER_OTLP_TRACES_INSECURE` and `OTEL_EXPORTER_OTLP_METRICS_INSECURE` do not change it for an `http` or `https` URL. An `http` URL with one of them set to anything but `true` is refused at startup, and so is a value that is not an `http` or `https` URL with a host, such as `collector:4318`.
- `OTEL_EXPORTER_OTLP_CERTIFICATE` — file with the CA certificate the collector's certificate is checked against. `OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE` and `OTEL_EXPORTER_OTLP_CLIENT_KEY` — files with the client certificate and its key. They need an `https` URL: with an `http` URL the node does not start, even if a file cannot be read. Each has a form for one signal, such as `OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE`.
- `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` — OTLP HTTP endpoint for traces. Overrides `OTEL_EXPORTER_OTLP_ENDPOINT` for the trace exporter.
- `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` — OTLP HTTP endpoint for metrics. Overrides `OTEL_EXPORTER_OTLP_ENDPOINT` for the metric exporter.
- `OTEL_EXPORTER_OTLP_HEADERS` — comma-separated `key=value` headers sent with OTLP requests (e.g. for API key authentication).
- `OTEL_EXPORTER_OTLP_TRACES_HEADERS` — per-signal override of `OTEL_EXPORTER_OTLP_HEADERS` for traces.
- `OTEL_EXPORTER_OTLP_METRICS_HEADERS` — per-signal override of `OTEL_EXPORTER_OTLP_HEADERS` for metrics.
- `OTEL_EXPORTER_OTLP_TIMEOUT` — the longest time one export may take, retries included, in milliseconds (default `10000`). An export that takes longer is dropped. `OTEL_EXPORTER_OTLP_TRACES_TIMEOUT` and `OTEL_EXPORTER_OTLP_METRICS_TIMEOUT` override it for one signal.
- `OTEL_SERVICE_NAME` — `service.name` resource attribute. Identifies the service in traces and metrics. Default value from the OTel SDK (`unknown_service`) when unset.
- `OTEL_TRACES_SAMPLER` — sampler selection. Supported values: (unset) → `ParentBased(AlwaysSample)` (default); `always_on` → `AlwaysSample` root; `always_off` → `NeverSample` root; `traceidratio` → `TraceIDRatioBased(OTEL_TRACES_SAMPLER_ARG)` root; `parentbased_always_on` → `ParentBased(AlwaysSample)`; `parentbased_always_off` → `ParentBased(NeverSample)`; `parentbased_traceidratio` → `ParentBased(TraceIDRatioBased(OTEL_TRACES_SAMPLER_ARG))`; unknown values → logged as WARN, fallback to `parentbased_always_on`.
- `OTEL_TRACES_SAMPLER_ARG` — ratio for `traceidratio` and `parentbased_traceidratio` samplers. Float in `(0, 1]`. Invalid or out-of-range values: logged as WARN, fallback to `1.0`.

## SIGNALS

**Traces**

Traces are exported via `otlptracehttp`. Spans are created by:

- `otelhttp.NewMiddleware("cyoda")` — wraps the whole HTTP handler when `CYODA_OTEL_ENABLED=true`; creates one span per inbound HTTP request, on every route. The span carries the path and never the query string.
- `otelgrpc.NewServerHandler()` — installed as a gRPC stats handler when `CYODA_OTEL_ENABLED=true`; creates one span per inbound gRPC RPC.
- `observability.TracingTransactionManager` — decorator around the storage `TransactionManager`; creates spans for `tx.begin`, `tx.commit`, `tx.rollback`, `tx.savepoint`, `tx.rollback_to_savepoint`, `tx.release_savepoint`.
- `observability.TracingExternalProcessingService` — decorator around the callout path; creates one span per callout, `dispatch.processor`, `dispatch.criteria` or `dispatch.function`, however many tries the callout takes. The span carries `callout.tries`, `callout.handover` and `callout.waited_ms`.

**Metrics**

Metrics are exported via `otlpmetrichttp` with a periodic reader. The following instruments are registered when `CYODA_OTEL_ENABLED=true` (their instrumentation decorators are active only when OTLP push is enabled):

- `cyoda.tx.duration` — `Float64Histogram`, unit `s` — transaction operation duration; labeled by `op` (`begin`, `commit`, `rollback`)
- `cyoda.tx.active` — `Int64UpDownCounter` — count of active (begun but not committed/rolled-back) transactions
- `cyoda.tx.conflicts` — `Int64Counter` — count of transaction serialization conflicts (commit returning `spi.ErrConflict`)
- `cyoda.dispatch.duration` — `Float64Histogram`, unit `s` — duration of one whole callout, all its tries, waits and hand-overs included; labeled by `type` (`processor`, `criteria`, `function`). Bucket boundaries run to 300 s: a callout may take `tries × answer limit + CYODA_DISPATCH_WAIT_TIMEOUT + CYODA_CALLOUT_HANDOVER_ALLOWANCE` — 155 s at the defaults
- `cyoda.dispatch.count` — `Int64Counter` — callouts, however many tries each took; labeled by `type`

The `cyoda.callout.*` instruments are one family, and they break down one callout
into tries, waits, hand-overs and callbacks the fence overtook. Where each is
registered differs, and so does what turns it on:

- `cyoda.callout.tries` — `Int64Counter` — tries made; labeled by `type` and `outcome` (`ok`, `no_handoff`, `no_answer`, `member_failed`, `terminal`, `abandoned` — the caller went away while the try was in progress). A rising share of `no_answer` or `no_handoff` means compute members that do not answer or do not read. On the tracing decorator above, so `CYODA_OTEL_ENABLED=true`
- `cyoda.callout.wait.duration` — `Float64Histogram`, unit `s` — how long a callout waited for a compute member to exist; recorded only for callouts that waited, so its count is the number of callouts that waited; labeled by `type`. On the same decorator
- `cyoda.callout.handovers` — `Int64Counter` — callouts handed over to another node; labeled by `outcome` (`ok`, `no_handoff`, `no_answer`, `member_failed`, `terminal`, `not_connected`). `not_connected` is a node the connection to which could not be opened — no try was used; `no_answer` includes every hand-over whose answer was lost (no reply, a non-2xx status, an answer that does not authenticate). A rising `no_answer` share with healthy compute nodes points at the network between nodes or at node clocks more than 30 s apart. On the peer router, so `CYODA_CLUSTER_ENABLED=true`, regardless of `CYODA_OTEL_ENABLED`
- `cyoda.callout.superseded` — `Int64Counter` — callbacks refused or overtaken because their compute member was replaced or its callout ended; labeled by `outcome`: `refused_on_entry` (the pass was stale when the callback joined its transaction, or by the time the callback took its turn on the transaction; the callback did not run), `superseded_in_progress` (the callback ran, but its pass had gone stale by the time it finished; its work in the transaction was discarded and it was answered `410 CALLOUT_SUPERSEDED`). On the join layer at startup, regardless of `CYODA_OTEL_ENABLED`

No `cyoda.callout.*` metric carries a tenant, a callout id, a member id, a node
id or a pass: every label is drawn from a closed vocabulary.

Postgres connection-pool metrics (`cyoda_storage_pool_*`) are Postgres-only — exposed
whenever the Postgres storage plugin is active — and always on, regardless of
`CYODA_OTEL_ENABLED`: pool saturation is the dominant outage mode this instrumentation
guards against, so it does not wait on OTLP push. Every data point carries a `backend`
attribute (`postgres`). Only `cyoda.storage.pool.connections` covers every pool,
labeled by `pool` (`main`, `scheduler`, `heartbeat`, `model`); every other instrument below covers the main pool only:

- `cyoda.storage.pool.connections` — `Int64ObservableGauge` — pool connections by state; labeled by `backend`, `pool` and `state` (`acquired`, `idle`, `constructing`)
- `cyoda.storage.pool.max_connections` — `Int64ObservableGauge` — configured maximum pool size; labeled by `backend`
- `cyoda.storage.pool.acquires` — `Int64ObservableCounter` — successful connection acquires; labeled by `backend`
- `cyoda.storage.pool.empty_acquires` — `Int64ObservableCounter` — acquires that found the pool empty and had to wait; labeled by `backend`
- `cyoda.storage.pool.canceled_acquires` — `Int64ObservableCounter` — acquires cancelled by their context before a connection was available; labeled by `backend`
- `cyoda.storage.pool.acquire_duration` — `Float64ObservableCounter`, unit `s` — cumulative time spent in acquire, all acquires; labeled by `backend`
- `cyoda.storage.pool.empty_acquire_wait` — `Float64ObservableCounter`, unit `s` — cumulative time callers waited because the pool was empty; labeled by `backend`

`cyoda.storage.pool.empty_acquire_wait` is the saturation signal to alarm on — it isolates the time callers spent waiting because the pool was empty; `cyoda.storage.pool.acquire_duration` includes instant acquires alongside it and so dilutes the signal.

Cluster membership metrics are exposed whenever `CYODA_CLUSTER_ENABLED=true`,
regardless of `CYODA_OTEL_ENABLED`:

- `cyoda.cluster.tags.send_failures` — `Int64Counter` — reliable tag-list messages to a peer that failed to send; labeled by `msg` (`list`, `request`). A failed send is repaired by the peer fetching the list; a steady rate points at a peer that gossip reaches and TCP does not.
- `cyoda.cluster.tags.lists_outstanding` — `Int64ObservableGauge` — alive peers whose announced tag list this node does not hold yet. Briefly non-zero after a join or a compute node attaching; alarm when it stays non-zero, because callouts are not handed to a peer whose tags are unknown.
- `cyoda.cluster.member.count` — `Int64ObservableGauge`, unit `{member}` — live cluster members, this node included, per lifecycle state; labeled by `cyoda.cluster.member.state` (`starting`, `normal`, `draining`, `unhealthy`). All four states are reported on every collection, `0` for a state no member holds. A member whose gossip metadata cannot be read is not counted.

Auth metrics are exposed whenever IAM runs in `jwt` mode, regardless of `CYODA_OTEL_ENABLED`:

- `cyoda.auth.secret_checks.refused` — `Int64Counter` — client-secret (bcrypt) operations refused because none of the node's `CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS` slots freed up within 1 second: token requests answered `503 temporarily_unavailable`, and `POST /clients` or secret resets answered `503 SERVER_BUSY`. A refusal is not logged, so this counter is the only signal; a steady rate means the node is saturated with token requests. No labels.
- `auth.signingkeys.reconcile_consecutive_failures` — `Int64Gauge` — failed re-reads of the signing-key store in a row on this node; `0` after a successful one. Each failure is also logged at WARN, and at ERROR once the failures persist.
- `auth.signingkeys.reconcile_staleness_seconds` — `Float64Gauge` — seconds since this node's copy of the signing keys was last refreshed, set when a re-read fails and reset to `0` when one succeeds. Alarm well before it reaches 10 × `CYODA_AUTH_CACHE_RECONCILE_INTERVAL`: a copy that old refuses every token (`401`) and answers JWKS with `503` (see `cyoda help config auth`).

Scheduler metrics are exposed on every node that runs the scheduler (`CYODA_SCHEDULER_ENABLED=true`), regardless of `CYODA_OTEL_ENABLED`:

- `cyoda.scheduler.runs` — `Int64Counter` — scheduled runs that ended; labeled by `outcome`: `fired`, `declined`, `expired`, `cancelled`, `attempt_failed` (a safe failure, to be retried), `failed` (the task ended `FAILED`), `superseded` (an entity write or another claim replaced the run), `self_cancelled` (the node's own heartbeats failed), `shutdown_cancelled`, `panicked`. Alarm on `failed` and `panicked`
- `cyoda.scheduler.run.duration` — `Float64Histogram`, unit `s` — duration of one run, from claim to recorded outcome; labeled by `outcome`
- `cyoda.scheduler.runs.in_progress` — `Int64UpDownCounter` — runs in progress on this node; at most `CYODA_SCHEDULER_MAX_RUNS`
- `cyoda.scheduler.claims` — `Int64Counter` — tasks claimed; labeled by `reason`: `due`, or `owner_lost` (taken over from a node whose heartbeats stopped). A steady `owner_lost` rate points at nodes that crash or lose the database
- `cyoda.scheduler.heartbeat.failures` — `Int64Counter` — heartbeats that failed. Failures that last make the node cancel its runs (`self_cancelled`)
- `cyoda.scheduler.bookkeeping.retries` — `Int64Counter` — retried writes of a run's outcome. A rising count means the database is refusing or blocking them; each retry is also logged at WARN

No `cyoda.scheduler.*` metric carries a tenant, a task, an entity or a node id. Each run has a `scheduler.run` span carrying its outcome. The tasks behind a `failed` count are listed by `GET /scheduled-tasks?status=FAILED` (see `cyoda help scheduled-tasks`).

**Logs**

cyoda-go uses `log/slog` for structured logging. OTel log emission (OTLP log exporter) is not currently wired. Logs are written to stderr only.

## ATTRIBUTE VOCABULARY

Cyoda-specific span attribute keys defined in `internal/observability/attrs.go`:

- `entity.id` — UUID of the entity being processed
- `entity.model` — model name of the entity
- `entity.state` — current workflow state of the entity
- `tx.id` — transaction UUID
- `op` — operation name within a transaction (`begin`, `commit`, `rollback`, etc.)
- `workflow.name` — name of the workflow definition
- `transition.name` — name of the transition being executed
- `state.from` — workflow state before a transition
- `state.to` — workflow state after a transition
- `cascade.depth` — current depth in the automated-transition cascade loop
- `processor.name` — name of the processor being dispatched
- `processor.execution_mode` — execution mode of the processor (`SYNC`, `ASYNC_SAME_TX`, `ASYNC_NEW_TX`, or `COMMIT_BEFORE_DISPATCH`)
- `processor.tags` — comma-separated `calculationNodesTags` used for member routing
- `criterion.target` — criteria target type (`TRANSITION`, `WORKFLOW`)
- `criteria.matches` — boolean result of a criteria evaluation
- `type` — callout kind label for the `cyoda.dispatch.*` and `cyoda.callout.*` metrics (`processor`, `criteria` or `function`)
- `outcome` — outcome label of `cyoda.callout.tries`, `cyoda.callout.handovers`, `cyoda.callout.superseded`, `cyoda.scheduler.runs` and `cyoda.scheduler.run.duration`; a closed set for each
- `cyoda.cluster.member.state` — lifecycle-state label of `cyoda.cluster.member.count` (`starting`, `normal`, `draining`, `unhealthy`)
- `reason` — claim label of `cyoda.scheduler.claims` (`due` or `owner_lost`)
- `pool` — PostgreSQL pool label of `cyoda.storage.pool.connections`: `main` (entity transactions and `GET /scheduled-tasks`), `scheduler` (the scheduler's claims and its retry writes (`RecordAttempt`), and the async-search heartbeat and claim; a FAILED outcome commits with its audit event on the main pool), `heartbeat` (the scheduler heartbeat's own connection) or `model` (the model store: model reads, administration and schema extensions)
- `callout.tries` — number of tries a callout made, on its span
- `callout.handover` — boolean; `true` when the callout was handed over to another cluster node at least once
- `callout.waited_ms` — milliseconds the callout waited for a compute member to exist
- `entity.count` — count of entities in a batch operation
- `cql.name` — CQL statement name (Cassandra plugin)
- `cql.op` — CQL operation type (Cassandra plugin)
- `batch.size` — size of a batch operation
- `batch.type` — type of batch
- `version_check.reason` — reason for a version check (cluster protocol)
- `tx.conflict` — boolean; set `true` on `tx.commit` spans when a serialization conflict is recorded
- `tx.savepoint_id` — savepoint identifier on savepoint-related spans

Standard OTel semantic convention attributes set on the resource:

- `service.name` — from `OTEL_SERVICE_NAME`
- `service.instance.id` — from `CYODA_NODE_ID` (set to the gossip node ID in cluster mode; empty string in single-node mode)

## TRACE CONTEXT PROPAGATION

cyoda-go uses **W3C Trace Context** (`traceparent`, `tracestate`) and **W3C Baggage** for context propagation, via `propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})` set as the global text map propagator.

**HTTP**: `otelhttp.NewMiddleware` extracts `traceparent` and `tracestate` from inbound HTTP request headers automatically. Outbound requests (inter-node cluster dispatch via `HTTPForwarder`) do not currently inject trace context.

**gRPC**: `otelgrpc.NewServerHandler()` extracts trace context from inbound gRPC metadata automatically.

## METRICS ENDPOINT

**GET :9091/metrics**

Serves Prometheus-format metrics (text exposition format). The handler is `promhttp.Handler()` from `github.com/prometheus/client_golang`. Port is `CYODA_ADMIN_PORT` (default `9091`); bind address is `CYODA_ADMIN_BIND_ADDRESS` (default `127.0.0.1`).

The handler is backed by a dedicated `prometheus.Registry` that collects from the
OTel SDK meter provider (via the OpenTelemetry → Prometheus bridge), so
application metrics registered through the OTel API appear here automatically.
Go runtime metrics (GC, goroutine count, memory) and process metrics (CPU, open
FDs) are always present. Auth metrics (`cyoda.auth.*`, `auth.signingkeys.*`)
appear whenever IAM runs in `jwt` mode. Transaction and dispatch metrics (`cyoda_tx_*`,
`cyoda_dispatch_*`) appear when `CYODA_OTEL_ENABLED=true`.

## AUTHENTICATION

When `CYODA_METRICS_BEARER` is non-empty, `GET :9091/metrics` requires:

```
Authorization: Bearer <CYODA_METRICS_BEARER value>
```

The comparison is constant-time to prevent timing attacks. `GET :9091/livez` and `GET :9091/readyz` remain unauthenticated regardless of `CYODA_METRICS_BEARER`.

When `CYODA_METRICS_BEARER` is empty (default), `/metrics` is unauthenticated. This is the expected posture when the admin listener is bound to loopback (`CYODA_ADMIN_BIND_ADDRESS=127.0.0.1`) and access is controlled at the network level.

### Bind-address modes

`CYODA_ADMIN_BIND_ADDRESS` is the outer boundary of the admin listener. Pair it with the bearer-token settings according to the deployment shape:

- **Desktop**: leave `CYODA_ADMIN_BIND_ADDRESS` at its default `127.0.0.1` (loopback only); no bearer needed.
- **Kubernetes**: bind to `0.0.0.0` so kubelet probes and Prometheus reach the pod-facing interface, and enable `CYODA_METRICS_BEARER` (+ `CYODA_METRICS_REQUIRE_AUTH=true`). The Helm chart does both, mounts the token via `_FILE`, and points the `ServiceMonitor` at it via `bearerTokenSecret`.
- **Docker Compose**: keep the default loopback bind inside the container and publish the port as `127.0.0.1:9091:9091` so it is only reachable from the host; no bearer needed.

The `/livez` and `/readyz` probe endpoints stay unauthenticated regardless of bind address, since kubelet probes carry no bearer.

## SAMPLER

The trace sampler is runtime-configurable via:

- `POST :8080/api/admin/trace-sampler` — replaces the sampler atomically; requires a platform operator (`ROLE_ADMIN` in the tenant `PLATFORM`)
- `GET :8080/api/admin/trace-sampler` — returns the current sampler config; also requires a platform operator

Request and response body:

```json
{
  "sampler": "ratio",
  "ratio": 0.1,
  "parent_based": true
}
```

- `sampler` — `"always"`, `"never"`, or `"ratio"`
- `ratio` — float in `(0, 1]`; required and only valid when `sampler="ratio"`
- `parent_based` — boolean; when `true`, the sampler is wrapped with `ParentBased()`

The sampler is backed by `atomic.Pointer[samplerState]`. Reads on the sampling hot path pay no mutex cost. The runtime-replaced sampler takes effect immediately for all new spans.

On startup, `SamplerConfigFromEnv()` is called to seed the sampler from `OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` before the `TracerProvider` is constructed.

## EXAMPLES

**Start with OTel enabled, exporting to a local OTLP collector:**

```
CYODA_OTEL_ENABLED=true \
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 \
OTEL_SERVICE_NAME=cyoda-dev \
OTEL_TRACES_SAMPLER=parentbased_traceidratio \
OTEL_TRACES_SAMPLER_ARG=0.1 \
cyoda
```

**Start with OTel enabled via Docker, exporting to Jaeger:**

```
docker run --rm \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -p 127.0.0.1:9091:9091 \
  -e CYODA_HTTP_BIND_ADDRESS=0.0.0.0 \
  -e CYODA_GRPC_BIND_ADDRESS=0.0.0.0 \
  -e CYODA_ADMIN_BIND_ADDRESS=0.0.0.0 \
  -e CYODA_STORAGE_BACKEND=memory \
  -e CYODA_OTEL_ENABLED=true \
  -e OTEL_EXPORTER_OTLP_ENDPOINT=http://host.docker.internal:4318 \
  -e OTEL_SERVICE_NAME=cyoda \
  ghcr.io/cyoda/cyoda:latest
```

**Scrape Prometheus metrics from the admin port:**

```
curl -s http://localhost:9091/metrics | grep "^go_"
```

**Scrape metrics with bearer auth:**

```
# -H @- reads the header from stdin: a command line is visible to other
# local users, stdin is not.
curl -s \
  -H @- <<<"Authorization: Bearer $CYODA_METRICS_BEARER" \
  http://localhost:9091/metrics
```

**Get current sampler configuration:**

```
curl -s \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  http://localhost:8080/api/admin/trace-sampler
```

**Set sampler to 10% ratio sampling:**

```
curl -s -X POST \
  -H @- <<<"Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"sampler":"ratio","ratio":0.1,"parent_based":true}' \
  http://localhost:8080/api/admin/trace-sampler
```

## SEE ALSO

- config
- cli.serve
- cli.health
- config.auth
