# Cyoda-Go Architecture

Technical architecture reference for Cyoda-Go, a Go implementation of the Cyoda platform with a pluggable storage layer. This document targets system architects familiar with distributed systems concepts (CAP theorem, Snapshot Isolation, SWIM gossip protocols, first-committer-wins validation).

For product-level context, see the [PRD](PRD.md).

---

## Table of Contents

1. [System Overview](#1-system-overview)
2. [Storage Architecture](#2-storage-architecture)
3. [Transaction Model](#3-transaction-model)
4. [Multi-Node Routing Architecture](#4-multi-node-routing-architecture)
5. [Workflow Engine](#5-workflow-engine)
6. [gRPC & Externalized Processing](#6-grpc--externalized-processing)
7. [Authentication & Authorization](#7-authentication--authorization)
   - 7.1 [Mock Mode](#71-mock-mode-default)
   - 7.2 [JWT Mode](#72-jwt-mode)
   - 7.3 [Principals and Attribution](#73-principals-and-attribution)
   - 7.4 [Authorization](#74-authorization)
   - 7.5 [Admin listener authentication](#75-admin-listener-authentication)
   - 7.6 [Platform operator](#76-platform-operator)
8. [Error Model](#8-error-model)
9. [Configuration Reference](#9-configuration-reference)
10. [Deployment Architecture](#10-deployment-architecture)
11. [Observability](#11-observability)
12. [Known Gaps](#12-known-gaps)
13. [Design Decisions Log](#13-design-decisions-log)
14. [Non-Functional Limits and Design Boundaries](#14-non-functional-limits-and-design-boundaries)

---

## 1. System Overview

Cyoda-Go is a **modular monolith with a ports-and-adapters architecture**. The stable external port is `cyoda-go-spi`, a small Go module with a minimal dependency set that defines the storage contract. Adapters are storage plugins in separately versioned Go modules — stock plugins (`plugins/memory`, `plugins/sqlite`, `plugins/postgres`) under this repository, proprietary and third-party plugins in their own repositories. The `cyoda-go` binary resolves its active plugin at startup via `spi.GetPlugin(cfg.StorageBackend)`. A custom binary that includes another plugin has its own `main` package: it blank-imports the plugins it ships and runs the server through the `app` package (`app.DefaultConfig`, `app.New`).

Non-storage cross-cutting concerns (authentication, processing dispatch, the cluster's node directory) are defined as internal-to-cyoda-go Go interfaces in `internal/contract/`. These are consumer-side ports between cyoda-go's own layers — not plugin concerns.

Domain concepts are grouped under `internal/domain/` by responsibility (`entity`, `workflow`, `model`, `search`, `messaging`, `audit`, `account`, `scheduledtask`, `consistency`, `pagination`, `txjoin`). The HTTP handlers sit in these packages; `entity`, `model` and `search` put a service between the handler and the stores, and `workflow` its engine.

### Repositories

| Module | Path | Purpose | License |
|--------|------|---------|---------|
| `cyoda-go` | github.com/cyoda/cyoda-go | Application core + stock plugins | Apache 2.0 |
| `cyoda-go-spi` | github.com/cyoda/cyoda-go-spi | Storage-plugin contract | Apache 2.0 |

### Package Layout (`cyoda-go`)

```
cmd/
  cyoda/main.go           Entrypoint; blank-imports stock plugins
  cyoda/help/             The help topic tree, its renderer and the `cyoda help config all`
                          registry (root variables plus every plugin's ConfigVars())
  compute-test-client/    Local compute harness for parity tests
  release-preflight/      Release-gate checks
app/                      Application wiring, Config, startup; resolves plugin via spi.GetPlugin
go.mod                    module github.com/cyoda/cyoda-go
go.work                   Lists ., plugins/memory, plugins/postgres, plugins/sqlite

plugins/                  Each plugin is its own Go module with its own go.mod
  memory/                 plugin.go (init() → spi.Register), store_factory.go,
                          txmanager.go (in-process SI+FCW), per-store files, doc.go
  sqlite/                 plugin.go (+ ConfigVars()), store_factory.go,
                          txmanager.go (application-layer SI+FCW), per-store files,
                          query_planner.go / searcher.go / post_filter.go (predicate
                          pushdown to SQL), migrate.go, migrations/
  postgres/               plugin.go (+ ConfigVars()), store_factory.go,
                          transaction_manager.go + txstate.go + tx_registry.go
                          (savepoint-capable TM), commit_validator.go (commit-time
                          read-set validation), config.go (pgx pool setup; reads
                          CYODA_POSTGRES_*), ceilings.go (statement / idle-in-tx
                          bounds), query_planner.go / searcher.go (predicate
                          pushdown to SQL), per-store files, migrate.go, querier.go,
                          migrations/ (golang-migrate), doc.go

internal/
  admin/                  Admin listener (/livez, /readyz, /metrics)
  adminroute/             The model and workflow administration routes; a request for
                          one that carries a transaction token is refused
  tenantroute/            The /tenants/{tenant}/ route group and its path check
  common/                 AppError formatting, error codes, diagnostics, tags, tenant-id
                          and user-id rules, bounded body decoding, concrete UUIDGenerator
  contract/               Consumer-side interfaces internal to cyoda-go:
                          AuthenticationService, ExternalProcessingService and the
                          callout types, NodeRegistry
  logging/                slog wrappers
  observability/          OpenTelemetry SDK init, tracing decorators
  auth/                   JWT (RS256, JWKS), M2M clients, OBO token exchange, trusted keys,
                          callout tokens, signing-key management, admin and
                          operator guards
  iam/mock/               Mock authentication for development
  httpmw/                 Transaction-join middleware and the class (write, read,
                          outside) of every route a joined request can reach
  txcoord/                Transaction coordination: callback and processor scopes,
                          the stack rule, the waits and Seal (§3.8)
  txgate/                 Per-transaction gate with selective admission; used by
                          txcoord only
  fence/                  Which compute member holds a callout's work; refuses
                          the rest; owned by txcoord
  scheduler/              Scheduled-transition claim loop, heartbeat and watchdog (§4.8)
  health/                 The health latch: one-way, trips on the first panic recovered
                          in engine or store work (§3.4)
  lifecycle/              The node's lifecycle state (STARTING, NORMAL, DRAINING,
                          UNHEALTHY) from its start, drain and latch (§4.1)
  clusterstatus/          GET /platform/cluster: a node's own status, the rounds over
                          the directory and the wait (§4.1)
  platformclock/          The platform's business clock: the real clock or the controllable
                          test clock, its peer push and join-time exchange, the move service and the HTTP
                          handler (§3.9)
  domain/
    entity/               Entity CRUD, state machine integration, transaction scope
    model/                Model descriptors, import/export, locking
    workflow/             FSM engine, cascade logic, criteria/processor dispatch
    search/               Sync + async search; condition validation and translation
                          to the store filter
    account/              Account management
    messaging/            Edge message store
    audit/                Audit trail
    scheduledtask/        Scheduled-task listing and its cursor
    consistency/          Fences point-in-time reads with the store's consistency time
    pagination/           Page-number and page-size bounds and the offset-overflow
                          check shared by paged endpoints
    txjoin/               Callback transaction-join: the pass, the tenant, and
                          the request's scope from entry to end
  callout/                The owner's loop: tries, hand-overs, patience, pauses,
                          the callout deadline
    endpoint/             The operator's list of endpoints and the client that opens
                          a callout's stream to one (§6.7)
  calloutstream/          What both ends of a callout stream share: the message limit
                          and the net.Conn made of its tunnel frames
  sidecar/                `cyoda sidecar`: callouts as HTTP requests for one
                          application, and its callbacks back over the stream (§6.8)
  grpc/                   CloudEventsService, streaming, the local procedure of
                          a callout, a try on an endpoint, the callback door, and
                          gRPC over the HTTP port
  api/                    HTTP server: composes the domain handlers into the generated
                          OpenAPI interface; route guard, health, help and admin routes;
                          middleware/
  cluster/
    token/                HMAC-signed transaction routing tokens
    proxy/                HTTP reverse proxy + gRPC routing helpers
    registry/             Gossip (memberlist) and local node registries; the Gossip
                          registry implements spi.ClusterBroadcaster and is passed to
                          plugins via spi.WithClusterBroadcaster; tag lists travel
                          beside the metadata (tags.go, tags_worker.go)
    modelcache/           Model-store caching decorator with gossip invalidation
    dispatch/             Cross-node callout hand-over (peer router, selector, forwarder,
                          handler) and the sealed peer routes: callout hand-over, clock
                          push, status ask
    peeraddr/             Peer-address SSRF validation
  oasdiffcheck/           Checks the premise of the OpenAPI breaking-change CI gate
  testing/localproc/      In-process processor for E2E tests
  e2e/                    Full-HTTP-stack E2E suite

api/                      Generated OpenAPI types, gRPC protobuf stubs
proto/                    Protobuf definitions
docs/cyoda/schema/        Embedded CloudEvent JSON Schemas
e2e/parity/               Backend-agnostic parity scenarios (importable by plugin authors)
e2e/externalapi/          HTTP driver and normalised error contract for the external-API
                          parity scenarios
deploy/                   Dockerfile, compose files, Helm chart
scripts/                  Dev and multi-node cluster scripts; testreport/ (go test -json
                          summary that fails a required suite that ran no tests)

Test-only helpers: internal/testpg, internal/testing/fakeclock,
internal/testing/taskconflict, internal/common/commontest, test/recon
```

### The `cyoda-go-spi` Module

`cyoda-go-spi` is the stable contract module, kept to a minimal dependency set: the root package imports `google/uuid` and `tidwall/gjson`, and `spitest` also imports `stretchr/testify`.

Four importable packages:

- **`spi`** (the module root) — storage-plugin interfaces and value types:
  - Store interfaces: `StoreFactory` (which also has `Ping`, whether the store answers: within `ctx`, and an error after `Close`), `EntityStore`, `ModelStore`, `KeyValueStore`, `MessageStore`, `WorkflowStore`, `StateMachineAuditStore`, `ScheduledTaskStore`, `AsyncSearchStore`
  - `EntityStore` includes `Search` (bounded-or-fail predicate pushdown) and `Iterate` (streamed predicate pushdown, yielding an `Iterator`); there is no whole-model read
  - Optional capability interfaces a store may also implement: `GroupedAggregator`, `CompositeUniqueKeyCapable`, `SelfExecutingSearchStore` (on an `AsyncSearchStore`)
  - The predicate kernel: `Filter`, `ConditionToFilter`, `Prepare`/`PreparedFilter`, the operator registry (`LookupOperator`, `OperatorNames`), path resolution, and the model-schema tree and data-type classification that type a filter's leaves
  - `TransactionManager` interface (Begin/Commit/Rollback/Join/GetSubmitTime/ConsistencyTime/LatestRecordedTime/Savepoint/RollbackToSavepoint/ReleaseSavepoint/LostRace)
  - `AsyncSearchRunner` interface (`PrepareJob`, `FailureReason`) and `PreparedJob` — the engine's preparation and failure wording of the jobs a `SelfExecutingSearchStore` runs. `WithAsyncSearchRunner` hands it to a plugin and `FactoryConfig.AsyncSearchRunner()` returns it (§4.6)
  - `Clock` interface (`Now() time.Time`) — the business clock a plugin stamps from. `WithClock` hands it to a plugin and `FactoryConfig.Clock()` returns it, nil when none was given. cyoda-go gives none in production: postgres then stamps from the database clock, memory and sqlite from their physical clock (§3.9)
  - Value types: `Entity`, `EntityMeta`, `EntityVersion`, `ModelRef`, `ModelDescriptor`, `WorkflowDefinition`, `StateDefinition`, `TransitionDefinition`, `TransitionSchedule`, `ScheduleFunction`, `ScheduledTask`, `StateMachineEvent`, `TransactionState`, `MessageHeader`, `MessageMetaData`, `ProcessorDefinition`, `SearchJob`, `Principal`, `WriteAttribution`
  - Context: `UserContext`, `Tenant`, `TenantID`, `WithUserContext`/`GetUserContext`, `WithTransaction`/`GetTransaction`
  - Sentinel errors, including `ErrNotFound`, `ErrConflict`, `ErrEpochMismatch`, the transaction-state family (`ErrTxNotFound`, `ErrTxRolledBack`, `ErrTxAlreadyCommitted`, `ErrTxTenantMismatch`, …) and `ErrSearchResultLimitExceeded`
  - `UUIDGenerator` interface — returns `[16]byte` so plugins are not bound to a particular UUID package (callers use the zero-cost `uuid.UUID(x)` conversion if they want the google/uuid type)
  - `ClusterBroadcaster` interface — fire-and-forget, best-effort topic broadcast
  - Plugin machinery: `Plugin`, `DescribablePlugin`, `Startable`, `ConfigVar`, `FactoryOption`, `FactoryConfig`, `WithClusterBroadcaster`, `WithClock`, `ApplyFactoryOptions`, `Register`, `GetPlugin`, `RegisteredPlugins`
  - Helper: `DefaultSaveAll` (sequential fallback for `EntityStore.SaveAll`, over an `iter.Seq[*Entity]`)
- **`predicate`** — search AST types and JSON parse/marshal:
  - `Condition` (interface), `GroupCondition`, `SimpleCondition`, `ArrayCondition`, `LifecycleCondition`, `FunctionCondition`
  - `ParseCondition(body []byte) (Condition, error)` + marshalers
- **`spitest`** — the behavioural conformance harness. A plugin runs it against its own `StoreFactory` to prove it satisfies the contract; all three stock plugins do.
- **`strictjson`** — decodes a client's typed JSON with exact, unique member names and unknown members refused (`Decode`, `Within`); used by `predicate` and by cyoda-go's request decoding.

The `predicate` package imports only the standard library and the SPI's own `strictjson`. A plugin that translates predicates to its own query dialect (SQL, CQL) can import it without pulling in a match engine. Workflow criteria evaluate in process with the SPI's filter kernel (`spi.ConditionToFilter`, `spi.Prepare`), the one that defines what a search condition matches.

### Plugin Contract (summary)

```go
// In github.com/cyoda/cyoda-go-spi

type Plugin interface {
    Name() string
    NewFactory(ctx context.Context, getenv func(string) string, opts ...FactoryOption) (StoreFactory, error)
}

type DescribablePlugin interface {   // optional — its variables appear in `cyoda help config all`
    Plugin
    ConfigVars() []ConfigVar
}

type Startable interface {            // optional — for plugins with background work
    Start(ctx context.Context) error
}

type ConfigVar struct {
    Name, Description, Default string
    Required                   bool
}

type FactoryOption func(*factoryConfig)

func WithClusterBroadcaster(b ClusterBroadcaster) FactoryOption
func WithClock(c Clock) FactoryOption   // the business clock; FactoryConfig.Clock() is nil without it
func ApplyFactoryOptions(opts []FactoryOption) FactoryConfig

func Register(p Plugin)               // panics on duplicate Name() — init-time error
func GetPlugin(name string) (Plugin, bool)
func RegisteredPlugins() []string
```

A plugin registers itself from `init()`. `cmd/cyoda/main.go` blank-imports the plugins it ships with:

```go
import (
    _ "github.com/cyoda/cyoda-go/plugins/memory"
    _ "github.com/cyoda/cyoda-go/plugins/postgres"
    _ "github.com/cyoda/cyoda-go/plugins/sqlite"
)
```

A plugin outside this repository needs no change to cyoda-go: the custom binary's own `main` blank-imports it.

### Non-Storage Internal Contracts (`internal/contract/`)

Interfaces between cyoda-go's own layers — HTTP middleware, services, cluster:

```go
// Auth — consumed by internal/api/middleware and the gRPC interceptors,
// implemented by internal/auth (DelegatingAuthenticator) and internal/iam/mock
type AuthenticationService interface { ... }

// Processing dispatch — consumed by the workflow engine, implemented by internal/callout (Coordinator)
type ExternalProcessingService interface {
    DispatchProcessor(ctx, entity, processor, workflowName, transitionName, txID) (*spi.Entity, error)
    DispatchCriteria(ctx, entity, criterion, target, workflowName, transitionName, processorName, txID) (matches bool, reason string, err error)
    DispatchFunction(ctx, entity, fn, workflowName, transitionName, txID) (FunctionResult, error)
}

// Node directory — consumed by cluster/proxy, cluster/dispatch and internal/grpc,
// implemented by cluster/registry (Gossip, Local)
type NodeRegistry interface { ... }
```

The package also holds the types that travel with a callout (`callout.go`, `callout_stats.go`, `criterion_function.go`) and `FunctionResult`.

Plugin authors never implement these — they are internal to the cyoda-go application.

Multi-tenancy is intrinsic. Every request context carries a resolved `UserContext` with `TenantID`. All stores, across all plugins, partition by tenant.

A tenant identifier matches `^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$` — 1 to 100 bytes, the first an ASCII letter or digit, case preserved and significant. `common.ValidateTenantID` is the one grammar definition; every door calls `common.ValidateAPITenantID`, which adds the refusal of `SYSTEM` in any letter case, at each of the three places a tenant identifier enters the binary from outside it: the `caas_org_id` claim on an inbound JWT (§7.2), which covers every authenticated HTTP request and every authenticated gRPC method; the `{tenant}` segment of the token URL (below); and `cyoda token --tenant`, which applies the check before it signs. A token minted offline is checked again at the claim door when it is used. Everything downstream — peer dispatch bodies, gossip envelopes, scheduled-task and search-job rows — carries a value already admitted at that door and does not re-check it. The M2M client store is the exception: a stored tenant id names the KV namespace of a client's record, so its decoder (`internal/auth/kv_m2m_codec.go`) checks the tenant id of every record again and treats one that fails as undecodable. The rule is a Cloud-facing contract: see `docs/cloud-parity/tenant-id-grammar.md`.

A user identifier is valid UTF-8, 1 to 255 characters, with no control character (U+0000–U+001F, U+007F–U+009F), no noncharacter and no U+FFFD, and is not `system` in any letter case; nothing is normalised. `common.ValidateUserID` is the one definition, applied at every place a principal's user id enters from outside: the `caas_user_id` claim (or `sub` when `caas_user_id` is absent) of an inbound token, and the `sub` of a user assertion presented to the token exchange; `cyoda token --user` applies the same check before it signs, and the M2M client decoder checks a stored client's user id again. The excluded characters are those the CloudEvents spec forbids in a string attribute, since the user id is sent to compute nodes as `authid`, plus U+FFFD, so that invalid input cannot alias a real id. `system` (`common.ReservedSystemUserID`) is the platform principal's own id — the executor of every scheduled firing — and is reserved so that no caller can be recorded as it. See `docs/cloud-parity/user-id-rule.md`.

---

## 2. Storage Architecture

A running cyoda-go binary hosts exactly one active storage plugin, resolved at startup:

```go
plugin, ok := spi.GetPlugin(cfg.StorageBackend)   // default: "memory"
if !ok {
    slog.Error("unknown storage backend", "backend", cfg.StorageBackend,
        "available", spi.RegisteredPlugins())
    os.Exit(1)
}

var opts []spi.FactoryOption
if gossipReg != nil {   // non-nil only when cluster mode is enabled
    opts = append(opts, spi.WithClusterBroadcaster(gossipReg))
}
if cfg.ClockControlEnabled {   // the controllable test clock (§3.9); production gives none
    opts = append(opts, spi.WithClock(testClock))
}

factory, err := plugin.NewFactory(startupCtx, os.Getenv, opts...)

// Start runs BEFORE TransactionManager: plugins whose TM depends on
// Start's side effects would otherwise init a half-ready TM. Plugins
// with no background lifecycle don't implement Startable and this is
// a no-op for them.
if s, ok := factory.(spi.Startable); ok {
    s.Start(startupCtx)
}

txMgr, _ := factory.TransactionManager(startupCtx)
```

`startupCtx` carries `CYODA_STARTUP_TIMEOUT`, so plugin init, migrations and cluster join share one deadline. Between `NewFactory` and `Start` the factory is given the schema-replay apply function (`SetApplyFunc`, which takes a list of deltas; a factory without it is refused at startup) and wrapped in the model-cache decorator (§4.1).

No per-store routing. No swap logic for transaction managers. Every store in the binary comes from the same plugin, and the plugin supplies its own `TransactionManager` whose semantics match its storage engine.

### 2.1 The `memory` plugin (`plugins/memory/`)

Ephemeral, in-process state with SI+FCW concurrency control. The
default backend; used for tests and local development. Full detail in
[docs/plugins/IN_MEMORY.md](plugins/IN_MEMORY.md).

### 2.2 The `sqlite` plugin (`plugins/sqlite/`)

Persistent, zero-ops single-node storage. Embedded in-process via a
pure-Go (WASM) SQLite driver, exclusive file lock, application-layer
SI+FCW concurrency control, search predicate pushdown to SQL. The
backend `cyoda init`, the packaged install and the Docker Compose file
configure. Full detail in [docs/plugins/SQLITE.md](plugins/SQLITE.md).

### 2.3 The `postgres` plugin (`plugins/postgres/`)

Durable multi-node storage. PostgreSQL `REPEATABLE READ` provides
snapshot isolation; an application-layer read-set validation at commit
time provides first-committer-wins on entity-level conflicts. CI runs
it against PostgreSQL 18. Full detail in
[docs/plugins/POSTGRES.md](plugins/POSTGRES.md).

Model storage splits into two tables: `models` carries stable
metadata (state, ChangeLevel, base schema) and `model_schema_extensions`
is an append-only log of typed-op deltas produced by
`ExtendSchema`. The model store runs on a pool of its own
(`CYODA_POSTGRES_MODEL_CONNS`, default 8), apart from the main pool, and
never joins the caller's transaction: a model read sees the latest
committed model in one statement, and each extension commits in a short
`READ COMMITTED` transaction that locks the model's `models` row
(`SELECT … FOR NO KEY UPDATE`, which writes no row version), checks the
model is LOCKED, folds, skips a delta the schema already holds, and
appends. That lock serialises the extenders of one model for the length
of one short transaction, never an entity transaction; extensions hold at
most half the pool's connections, so model reads always have the rest. A
savepoint row of the folded schema follows every
`CYODA_SCHEMA_SAVEPOINT_INTERVAL` deltas of a model (default 64), which
bounds the fold cost on read; `Lock` writes none. The `sqlite` plugin
uses the same split and the same knob, in a write transaction of its own
per extension. See
[docs/CONSISTENCY.md §3a](CONSISTENCY.md#3a-model--data-contract).

### 2.4 The `cassandra` plugin (commercial)

A Cassandra-backed storage plugin is available as a commercial offering
from Cyoda. It slots into cyoda-go through the same `spi.Plugin` contract
as the open-source plugins — operators select it with
`CYODA_STORAGE_BACKEND=cassandra` in the cyoda-go-cassandra binary,
which includes it.

**Design:**

- Horizontal write scalability across a Cassandra cluster
- Snapshot isolation with first-committer-wins semantics (same
  published contract as the open-source plugins — see
  [docs/CONSISTENCY.md](CONSISTENCY.md))
- Append-only point-in-time storage with full historical reads
- No single point of failure

**When it fits:** workloads whose write volume outgrows a
single-primary PostgreSQL deployment — while
keeping the same EDBMS semantics (entities, workflows, temporal
history, uniform isolation contract) that the open-source binary
provides on top of the in-memory / sqlite / postgres plugins.

**Interested?** Get in touch with Cyoda at
[cyoda.com](https://www.cyoda.com) and use its contact page.

---

## 3. Transaction Model

### 3.1 TransactionManager SPI

```go
type TransactionManager interface {
    Begin(ctx context.Context) (txID string, txCtx context.Context, err error)
    Commit(ctx context.Context, txID string) error
    Rollback(ctx context.Context, txID string) error
    Join(ctx context.Context, txID string) (txCtx context.Context, err error)
    GetSubmitTime(ctx context.Context, txID string) (time.Time, error)
    ConsistencyTime(ctx context.Context) (time.Time, error)
    LatestRecordedTime(ctx context.Context) (time.Time, error)
    Savepoint(ctx context.Context, txID string) (savepointID string, err error)
    RollbackToSavepoint(ctx context.Context, txID string, savepointID string) error
    ReleaseSavepoint(ctx context.Context, txID string, savepointID string) error
    LostRace(ctx context.Context, txID string) (bool, error)
}
```

- `Begin`: Resolves tenant from context, generates a UUID txID, creates a transaction, returns a new context carrying the `TransactionState`.
- `Join`: Attaches to an existing active transaction by txID. The join layer calls it for every request that carries a transaction pass (§3.8). Verifies tenant match.
- `Commit`: Validates, flushes, records. Returns an error wrapping `spi.ErrConflict` when first-committer-wins refuses the transaction (Snapshot Isolation with first-committer-wins (SI+FCW); see [docs/CONSISTENCY.md](CONSISTENCY.md) for the full contract and per-plugin implementation).
- `Rollback`: Discards the transaction's writes and forgets it. Memory and sqlite first wait for an in-flight operation on the transaction (`OpMu`); postgres rolls back its `pgx.Tx`. On every backend the owner seals the transaction before it rolls back (§3.8).
- `GetSubmitTime`: Returns the instant the transaction committed, the same instant stamped on every row it wrote, answerable by any node. The transitions read (`GET /entity/{entityId}/transitions?transactionId=`) reads the entity as at this instant. The store takes it from the business clock it is given, or from its own clock without one — the database clock on postgres (§3.9).
- `ConsistencyTime`: Returns the tenant's consistency time `C` (§4.7). It never returns a guessed instant: a store that cannot certify `C` returns an error wrapping `spi.ErrConsistencyTimeUnavailable`.
- `LatestRecordedTime`: Returns the store's floor, a time at or above the latest submit time, snapshot time or consistency time it has issued, or the zero time if it has issued none. It does not move the floor and does not wait. A node starting with clock control on reads it (§3.9).
- `Savepoint` / `RollbackToSavepoint` / `ReleaseSavepoint`: nested-savepoint support used by the scopes of §3.8 — one per joined request and one per `ASYNC_NEW_TX` processor. The plugin returns a savepoint ID that the caller passes back for rollback or release. Rolling back to a savepoint drops every savepoint taken after it and keeps the one rolled back to; releasing one releases every savepoint taken after it.
- `LostRace`: reports whether the transaction has already lost a write race — another transaction committed, after this one's snapshot, an entity or task row this one writes — so that Commit will refuse it. The answer is the same on every backend: PostgreSQL reads the 40001/40P01 it recorded when it refused the losing write; memory and sqlite run the write half of their commit-time check, plus a lost write a savepoint rollback discarded. Read-only and tenant-checked. The workflow engine asks it after a processor that could call back into the transaction fails, and the coordination asks it before it answers a failed joined request or reports a broken transaction (§3.8).

**TX boundary ownership.** For most cascades the request handler in `internal/domain/entity/service.go` opens the transaction, calls the engine, and commits when the engine returns — a single `Begin`/`Commit` pair, producing a single `EntityVersion` row per entity. Before each callout that carries the transaction token (other than a `COMMIT_BEFORE_DISPATCH` processor's, whose first segment has just committed the entity) the engine reads the entity in the transaction and writes it into the transaction (not committed) when a read of it in the transaction finds nothing (a create), or when the stored data bytes or state differ from the engine's copy so that a callback read under the token returns the entity as the workflow has it. On PostgreSQL the stored data is the JSONB rendering of what was written, so data the engine took from a request or a processor usually differs in its bytes and is written again. A later write of an entity the transaction already wrote replaces that transaction's pending version, so these writes add no version. When a transition carries a `COMMIT_BEFORE_DISPATCH` processor (see §5.4), the workflow engine segments the transaction: it flushes the pre-callout entity state via `EntityStore.Save` and commits `TX_pre`. By default it then dispatches the processor outside any transaction and opens `TX_post` on the same node afterwards. With `startNewTxOnDispatch` it opens `TX_post` first, requires the entity to be the version `TX_pre` committed, and dispatches with `TX_post`'s pass, so the processor's callbacks join `TX_post`. In both shapes it applies the result in `TX_post` via `CompareAndSave` against `TX_pre` and hands `TX_post` back; the handler makes the final `Save` and commits it. Every save made for a request writes the request's transition name in `TransitionForLatestSave`: the named transition, `loopback` for a request that names none, or the scheduled transition for a scheduled fire. The engine's saves — the save before a callout, the `TX_pre` flush, the `CompareAndSave` that opens `TX_post` and the scheduled fire's final `CompareAndSave` — take it from `stampedForSave` (`internal/domain/workflow/save_transition.go`); the handler sets it on its final save (`internal/domain/entity/service.go`). The entity the run evaluates keeps the `TransitionForLatestSave` of the version the request started from, as the transaction read it (empty on a create), so workflow selection and criteria see that value for the whole run, on every door, across a segment boundary too. The engine is built with the `TransactionManager`; the handler passes it the `If-Match` precondition, which the engine checks when the transition starts.

**Mid-cascade home-node crash with `COMMIT_BEFORE_DISPATCH`.** If the home node crashes after `TX_pre` commits and before `TX_post` opens (or before `TX_post` commits), the entity is durable in the pre-callout state but the in-flight orchestration is lost — there is no engine-side reaper for the stranded cascade. The client retries the original API call, which restarts the cascade from the beginning; the dispatched processor must be idempotent or detect prior completion via an external resource identifier. Recovery is the application's concern; the engine does not automatically resume mid-cascade. See [docs/CONSISTENCY.md](CONSISTENCY.md) §10 and `cmd/cyoda/help/content/workflows.md` for the workflow-author idempotency requirements.

### 3.2 In-Memory SI+FCW Conflict Detection

See [docs/plugins/IN_MEMORY.md](plugins/IN_MEMORY.md), and
[docs/CONSISTENCY.md](CONSISTENCY.md) for the cross-plugin contract.

### 3.3 Postgres SI+FCW via `REPEATABLE READ` + commit-time validation

See [docs/plugins/POSTGRES.md](plugins/POSTGRES.md), and
[docs/CONSISTENCY.md](CONSISTENCY.md) for the cross-plugin contract.

### 3.4 What Bounds a Transaction

**Release on every exit path.** An entity write flow opens its transaction through a deferred scope (`txScope`, `internal/domain/entity/txscope.go`) that rolls back the segment currently open unless the flow committed it. One deferred `Release` covers every return, every error branch, and a panic unwinding the stack, so a transaction is never abandoned open with its pooled connection unreturned. A joined callback never rolls back its owner's transaction, and never moves off it: the engine refuses a `COMMIT_BEFORE_DISPATCH` processor on a joined chain (`409 COMMIT_IN_JOINED_TRANSACTION`) before the transaction is flushed or committed, so a joined call opens no segment of its own. The workflow engine carries the same guard for the segments it opens itself, since those are its own until handed back.

**Panic containment.** Five recovery sites wrap code that runs the engine or the store on the application's behalf and latch the node unhealthy: the HTTP `Recovery` middleware (outermost on the API server), the gRPC server (unary and stream interceptors), the async-search executor, the search reaper (the snapshot-TTL sweep on `SearchReapInterval` and the stale-job reclaim sweep on the finer `SearchJobHeartbeatInterval` run on two separate tickers, and the reclaim sweep's second pass on a goroutine of its own, each independently panic-latching), and the scheduler's goroutines — the claim loop, each run, the heartbeat and the watchdog. All five log the value and stack, record a sanitized outcome (a ticket-carrying error on the request doors, a `FAILED` job for async search, a log line for the reaper and for the scheduler's claim loop, heartbeat and watchdog — which also cancel every scheduled run in progress — and a task ended FAILED with `RUN_PANICKED` for a scheduled run, which has no caller to answer), and mark the node unhealthy. The criterion is what the recovered code was doing, not where it entered from: a panic inside engine or store code leaves state nothing has verified. A scheduled run is engine work like any request, so its panic latches the node too, and its task is not given back: running it again on another node would spread the problem. It ends FAILED `RUN_PANICKED`; if that record has not landed when the process exits, or the panic was in recording the run's outcome, which records nothing, the task stays `RUNNING` under this owner, another node reclaims it after `CYODA_SCHEDULER_STALE_AFTER` as a lost owner, and `CYODA_SCHEDULER_MAX_LOST_OWNERS` bounds any repeat (§4.8).

Further recovery sites deliberately do **not** latch, because they wrap probes, notification callbacks or per-connection framing rather than domain work: the admin listener, which runs the same `Recovery` middleware with no health latch (`cmd/cyoda/adminserver.go`) so a panic in `/livez`, `/readyz` or a `/metrics` scrape still answers a ticket-carrying 500 without withdrawing the node; the member-registry `onChange` fan-out (`internal/grpc/members.go`); the signing-key copy's gossip-ping handler and its re-read (`handlePing` and `reconcileOnce` in `internal/auth/replica.go`, and the run loop in `internal/auth/coalesce.go`); and each per-member gRPC stream's four per-connection goroutines — the writer (`Member.writeLoop`), the receive goroutine (`receiveLoop`), the keep-alive loop (`keepAliveLoop`) and the client re-check loop (`clientRecheckLoop`), all in `internal/grpc/streaming.go` and `members.go` — which recover with a ticket-carrying status and evict just that member rather than latching the node, since each wraps only that member's own framing, liveness or credential bookkeeping, not domain work. None of these sites holds a transaction, and all self-heal: the admin surface on the next probe, the fan-out on the next event, the signing-key copy on the next ping or reconcile tick, the four per-member goroutines by the client reconnecting as a fresh member.

The latch is `health.Latch` (`internal/health/latch.go`). `Trip` marks it tripped for good; the first call starts every callback registered with `OnTrip` on a goroutine of its own, so a recovery path never blocks on a reader, and later calls do nothing. Its readers are `GET /health`, `App.ReadinessCheck` (`/readyz` and the gRPC health `Check`), the scheduler, which stops claiming, and the node's lifecycle (§4.1), which turns a trip into `UNHEALTHY`.

Nothing resets the latch: it trips on the first panic recovered in engine or store work, and `GET /health` on the API listener mirrors it directly — `200 {"status":"UP"}` while healthy, `503 {"status":"DOWN"}` once latched — while the admin listener's `/readyz` (§7.5) reads the same latch and reports `503` for the same reason, and also while the node drains, which `/health` does not. A node that has panicked has unverified state, so taking it out of service is the correct response rather than continuing to serve from a state nothing has checked. Read the ticket in the log, then replace the node — nothing re-arms the latch. `/health` and `/readyz` serve different audiences: `/readyz` (with `/livez`, unconditional) is the deployment probe on the admin listener; `/health` is a plain summary for humans and simple scripts.

What the latch actually stops, and what it does not:

- **Stops:** new client connections arriving through the Kubernetes Service. The chart's readiness probe (5s period, 3 failures) drops the pod from the Service endpoints in ~10-15s, and the Gateway routes (`HTTPRoute`, `GRPCRoute`) and the Ingresses (HTTP, gRPC) all route through that Service.
- **Does not stop:** peer-forwarded work. The chart always enables cluster mode, and peers address each other through the gossip registry, not the Service — tx-affinity proxying and callout hand-overs keep reaching the node. The node's own scheduler stops claiming when the latch trips, whichever site tripped it, but keeps heartbeating unless the heartbeat itself panicked, so the runs it has in progress are not taken over while they may still commit. Only a panic recovered inside the scheduler also cancels those runs (§4.8). Established connections — a compute node holding a gRPC stream, for instance — are not closed either.
- **Does not restart it.** `/livez` is unconditional and does not read the latch, deliberately: a deterministic panic (a poisoned entity, a bad workflow definition) would otherwise recur on the next request and turn a restart into a loop. Replacing a drained node is an operator action.

`/readyz` fails for three independent reasons — storage not initialised, a recovered panic, or shutdown having begun (the node is draining, from the start of the drain, so load balancers stop sending it requests) — and reports which in the server-side log while answering the probe generically; when the latch has tripped and the node also drains, the panic is the reason given. The gRPC health `Check` answers the same check (§6.6).

**Request deadlines.** The server imposes no deadline on handler execution: `CYODA_HTTP_WRITE_TIMEOUT` ships at `0`, which disables it. A client may bound its own request. `transactionTimeoutMillis` on the entity write routes and on message create (`transactionTimeoutMs` on the gRPC entity write events) bounds a write up to its first commit; `timeoutMillis` (HTTP and gRPC) bounds a synchronous search. When the deadline passes first, a write answers `408 TRANSACTION_TIMEOUT` and a search `408 SEARCH_TIMEOUT`, both retryable, and nothing is committed. The COMMIT itself runs on its own 30 s budget, detached from the request, and the deadline never interrupts it. A cascade that has passed a `COMMIT_BEFORE_DISPATCH` boundary continues without the deadline. A request that joins an open transaction and carries one of these parameters is refused `400 BAD_REQUEST`.

**Storage ceilings** (postgres plugin, §9):

| Ceiling | Default | Bounds |
|---|---|---|
| `CYODA_POSTGRES_STATEMENT_TIMEOUT` | `5m` | Any statement on the main pool and the model pool |
| `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` | `5m` | A connection sitting idle inside an open transaction |
| `CYODA_POSTGRES_ACQUIRE_TIMEOUT` | `10s` | The wait for a free pooled connection, for an operation that opens a transaction or needs a second connection while its transaction holds one (below); a schema extension's connection from the model pool included |
| `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` | `30m` | Async search scans, which get their own higher ceiling |
| `CYODA_POSTGRES_MIGRATE_LOCK_TIMEOUT` | `5m` | The lock wait during schema migration |

Four of the five are set on the server side, so PostgreSQL enforces them whether or not the application is still watching. `CYODA_POSTGRES_ACQUIRE_TIMEOUT` is the exception: `pgxpool.Config` has no acquire-timeout field, so that deadline is applied Go-side by the pool. The scheduler's own pool has fixed ceilings that no setting changes: statement 30s, idle in transaction 10s, lock wait 2s, connection acquire 5s (`plugins/postgres/scheduler_pool.go`). The model pool takes the main pool's statement and idle-in-transaction ceilings and sets no lock timeout: an extension that waits for another extension of the same model waits a few round trips, and a five-minute wait is a stuck system, answered as the statement ceiling is (`plugins/postgres/model_pool.go`). A schema extension first waits for an extension slot (half the model pool); that wait lasts until the request's context ends and is not bounded by the acquire timeout.

How an abort surfaces depends on whether retrying could plausibly work:

- **Transient contention → `503 STORAGE_UNAVAILABLE`, retryable.** An operation that cannot get a connection within `CYODA_POSTGRES_ACQUIRE_TIMEOUT` — one that opens a transaction (every entity write; a schema extension or a model unlock on the model pool; an async search's scan and result writes, whose job then records `STORAGE_UNAVAILABLE` as its failure reason), or one needing a second connection while the caller's transaction holds one (a point-in-time read, a model statement on the model pool, an async-search job record or a key-value statement in a transaction) — and an operation whose transaction PostgreSQL already aborted for exceeding `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT`. A second attempt may well succeed. A COMMIT that meets a closed connection has an unknown outcome. It answers `500` with a ticket; only PostgreSQL's own report of the idle abort, which proves nothing was applied, is retryable there. A few commits whose repeat applies nothing twice answer `503` instead (listed at `classifyCommitOutcome`, `plugins/postgres/transaction_manager.go`); a write that a repeat could apply twice never does.
- **Server down → `503 STORAGE_UNAVAILABLE`, retryable.** A connection PostgreSQL does not supply because it is starting up, shutting down or in recovery (`57P03`), has no connection slot left (`53300`) or cannot be reached; and a session it ends for a shutdown (`57P01`, `57P02`). At COMMIT a `57P01` or `57P02` is read as a closed connection is: PostgreSQL can commit and then act on the shutdown, so the outcome is unknown.
- **Resource exhausted → `500` with a ticket, not retryable.** The rest of SQLSTATE class 53, such as a full disk (`53100`) or no memory (`53200`): it lasts until an operator acts. The server log names the cause.
- **Statement ceiling exceeded → `500` with a ticket, not retryable.** A statement cancelled by `CYODA_POSTGRES_STATEMENT_TIMEOUT`. Re-running work that just exceeded its ceiling will exceed it again, so advertising a retry would be a lie. The exception is the store producing a consistency time: that wait answers a retryable `503 CONSISTENCY_TIME_UNAVAILABLE`.
- **Async scan ceiling exceeded → recorded on the job, never an HTTP status.** A scan cancelled by `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` fails the job it belongs to: the job goes `FAILED` and its record holds a fixed message, which every status read of the job serves as its `failureReason`. The message names the ceiling and no internal detail, so it carries no ticket.

The server log names the ceiling when PostgreSQL reports it — `statement_timeout`, `idle_in_transaction_session_timeout` when the server's report reaches the driver, and `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` for an async scan — which is what turns an otherwise unexplained failure into a diagnosable one. An acquire timeout is logged as a failure to get a connection within the limit that applied: `CYODA_POSTGRES_ACQUIRE_TIMEOUT` and its value on the main and model pools, the fixed 5s wait on the scheduler and heartbeat pools. See `cmd/cyoda/help/content/errors/STORAGE_UNAVAILABLE.md` for the caller-facing statement of the retryable/non-retryable split.

**Callout timeouts must fit under the idle ceiling.** Every callout made while a transaction is open holds that transaction's connection idle for its whole duration — a `SYNC`, `ASYNC_SAME_TX` or `ASYNC_NEW_TX` processor, a `function` criterion, and a `COMMIT_BEFORE_DISPATCH` processor with `startNewTxOnDispatch`, whose `TX_post` is open across the callout — and that duration is the callout's deadline, not one try's answer limit: the owner may try several compute members, and several nodes, under one deadline (§4.3). So the arithmetic that has to fit under `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` is `tries × answer limit + patience + hand-over allowance`, which is 155s at the defaults and 275s with the answer limit at its configured upper bound. A callout that an endpoint matches adds `ready timeout + pauses` (`callout.MaxDuration`): 176.75s and 296.75s, the second only just under the default ceiling of 5 minutes. `responseTimeoutMs` is bounded at import by `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS` but not against the idle ceiling, and the two are set independently: a deployment that raises the retry count or the allowances past the ceiling gets a transaction PostgreSQL aborts mid-callout, and the caller sees `503 STORAGE_UNAVAILABLE`. `COMMIT_BEFORE_DISPATCH` (§5.4) without `startNewTxOnDispatch` removes the constraint for a given processor by committing before the callout and holding no connection across it.

### 3.5 `pgx.Tx` Single-Owner Property

See [docs/plugins/POSTGRES.md](plugins/POSTGRES.md) (`pgx.Tx` single-owner property).

The property is load-bearing for the cluster design: see DD-2 in [Section 13](#13-design-decisions-log) — fencing a transaction's *ownership* is not required, because no two nodes can share a PostgreSQL transaction. It is also why a transaction admits one user at a time rather than relying on the store to arbitrate (§3.8).

### 3.6 Plugin-Specific Transaction Managers

Each plugin provides its own `TransactionManager` whose semantics match its storage engine — all delivering the same published Snapshot Isolation + first-committer-wins contract (see §3.7 and [docs/CONSISTENCY.md](CONSISTENCY.md)):

- **memory plugin** — in-process SI+FCW with entity-level read/write sets and a committed-transaction log ([docs/plugins/IN_MEMORY.md](plugins/IN_MEMORY.md)).
- **sqlite plugin** — application-layer SI+FCW over a SQLite file with an exclusive file lock ([docs/plugins/SQLITE.md](plugins/SQLITE.md)).
- **postgres plugin** — PostgreSQL `REPEATABLE READ` for the engine-level snapshot, plus application-layer read-set validation at commit time ([docs/plugins/POSTGRES.md](plugins/POSTGRES.md)). The TM assigns IDs, tracks active/committed sets with timestamps, and supports savepoints as a local stack.
- **Commercial plugins** (e.g. the Cassandra plugin from Cyoda)
  implement their own `TransactionManager` against their underlying
  store's primitives. See §2.4 for the capability envelope of the
  commercial Cassandra plugin.

The core `cyoda-go` never picks a TM. It asks the plugin via `factory.TransactionManager(ctx)` and wraps the result with its tracing decorator when OTel is enabled.

### 3.7 Cross-plugin isolation contract

All four storage plugins deliver the same semantic guarantee:
**Snapshot Isolation with First-Committer-Wins on entity-level
conflicts.** The implementation mechanism differs by plugin — the
guarantee does not.

| Plugin | Engine-level mechanism | Application-layer validation | Effective guarantee | Conflict granularity |
|---|---|---|---|---|
| `memory` | n/a — all in-process Go | committed-log + read/write-set tracking | SI+FCW | per-entity |
| `sqlite` | DB-level write lock | application-layer SI+FCW | SI+FCW | per-entity |
| `postgres` | `REPEATABLE READ` + tuple locks | entity-keyed read-set validation at commit; `40001`/`40P01` reported as a retryable conflict | SI+FCW | per-entity |
| `cassandra` (commercial) | *(proprietary)* | *(plugin-internal)* | SI+FCW | per-entity |

This contract catches dirty read, non-repeatable read, lost update,
and entity-level write-write / write-after-read conflicts. It does
NOT prevent predicate-based phantom anomalies. Workflow authors
observe an operational rule: do not branch on
`search(predicate).count()` inside a transactional workflow step.
See [docs/CONSISTENCY.md](CONSISTENCY.md) for the full contract,
worked scenarios, the operational rule with three robust
alternatives, and the isolation-level taxonomy.

For the in-process **concurrency model** — what locks gate access to
per-tx state, what's per-node-process vs durable, what cluster routing
covers and what it does not — see
[docs/CONCURRENCY.md](CONCURRENCY.md). It complements CONSISTENCY.md
(which covers the cross-plugin isolation contract) with the
in-process and per-node mechanics.

### 3.8 Transaction Coordination: Callback Scopes

An open transaction has more than one candidate user. The request chain that
opened it — the **owner** — runs the workflow engine; while a callout is out,
the compute member handling it makes callbacks that carry the transaction's
pass and join the same transaction. `internal/txcoord` coordinates them: the
owner's callouts, the callbacks that join under a callout's pass, and the
`ASYNC_NEW_TX` processors that run inside the transaction. `txcoord.Select`
picks one of two implementations at start-up: the in-process one
(`txcoord.New`), for memory, SQLite and PostgreSQL, or the durable one over a
storage plugin's own coordinator (`txcoord.NewDurable`; *Location-independent
transactions* below). The fence (`internal/fence`) and the gate
(`internal/txgate`) sit behind the in-process implementation; no other package
imports `txgate`, and only `txcoord` calls `fence.Check`. What follows
describes the in-process implementation unless it says otherwise.

**Scopes.** Every joined request runs in a **scope**, and a scope is
all-or-nothing: either all its writes become part of the scope above it, or
none do; a schema extension is not one of them (the stack rule, below). The scopes of a transaction form a tree:

- the **root** is the owner's own work; it takes no savepoint, and its end is
  the transaction's commit or rollback;
- a **callback scope** is one joined request; its parent is the scope that
  began the callout its pass names (a callout is registered with the scope on
  the context of `Coordination.BeginCallout`);
- a **processor scope** is one `ASYNC_NEW_TX` processor (`Coordination.OpenChild`),
  a child of the scope on the chain that runs it.

A completed scope's writes become part of its parent, so a later discard of an
ancestor removes them too. In the in-process implementation
(`txcoord.New`, used for memory, SQLite and PostgreSQL) each scope below the
root takes a savepoint: completing it is `ReleaseSavepoint`, discarding it is
`RollbackToSavepoint`. The savepoint semantics the scopes rely on are the SPI's
and are the same on every backend: rolling back to a savepoint drops every
savepoint taken after it and keeps the one rolled back to, and releasing one
releases every savepoint taken after it.

**Why the transaction is serialised.** The storage contract leaves serialising
concurrent operations on one transaction to the application (`cyoda-go-spi`
`transaction.go`, `Join`), and two users at once is not a degradation but a
process-wide failure: on memory and sqlite every in-transaction operation
mutates plain maps — a `Get` writes the transaction's read-set — so two users
end in the Go runtime's unrecoverable `concurrent map writes`; on postgres a
joined request runs on the operation's own `pgx.Tx`, which refuses a second
concurrent user with `conn busy` and synchronises neither its status field nor
its statement cache. This applies in single-node mode exactly as in a cluster.
The in-process implementation therefore admits one joined request at a time
per transaction through a **gate**: one slot and a FIFO queue
(`txgate.Registry`). The owner never takes the gate: while a callout of the
owner is out, the owner's chain is blocked in it, and before its own final
writes it seals the transaction (below).

**Entering a scope.** `txjoin.Joiner.RunVerified` — reached from the HTTP join
middleware and the gRPC routing interceptor, so both callback doors and a
callback proxied from another node — runs, in order: the pass is verified
(`Joiner.Verify`, before the request is read), `txMgr.Join` checks the tenant
(`403 FORBIDDEN`; an ended transaction is `404 TRANSACTION_NOT_FOUND`), an
on-behalf-of request must name a transaction its own user began
(`403 FORBIDDEN`), then `Coordination.Enter`:

1. `fence.Admit` admits the pass's pairs (below; `410 CALLOUT_SUPERSEDED`).
2. The request takes the gate, subject to an admission predicate (the stack
   rule, below) and to `CYODA_CALLOUT_JOINED_MAX_WAITERS` (default 128):
   past the cap the request is refused with a retryable
   `503 TOO_MANY_JOINED_REQUESTS`, checked before its body is read and again
   at the gate. A request whose client goes away while it queues takes
   nothing with it.
3. Under the gate the request is detached from its client's cancellation and
   placed in the scope tree, which refuses it when its callout has ended or its
   pass is no longer current (`410 CALLOUT_SUPERSEDED`), or when the
   transaction is broken (`404 TRANSACTION_NOT_FOUND`) or sealed (`410
   CALLOUT_SUPERSEDED`).
4. The scope takes its savepoint. A savepoint refused because the transaction
   lost a write race answers as the lost race (row 2 below); one refused
   because the session has ended answers `404 TRANSACTION_NOT_FOUND` and leaves
   the transaction broken; any other refusal is a `500`, not retryable.

A refused callback performs no store operation of any kind. The door decides
before the handler runs what the request does to the transaction: a **write**
(the entity writes: the HTTP create, collection create and update, update and
patch with or without a transition, and both deletes; gRPC `EntityManage` and
`EntityManageCollection`, whatever the CloudEvent), a **read**, or a request
**outside** the transaction (messages, async search jobs and their cancellation,
the key-value-backed administration routes, the platform clock). The HTTP table
is `internal/httpmw/routeclass.go`, and a route added without a class fails
`TestJoinedRequestClass_EveryRouteClassified`. An outside request takes no
savepoint, and its answer is never rewritten.

**How a scope ends.** The doors record what the request was answered with:
the shared error funnels (`common.WriteError`, the gRPC envelope builder) put
the status, the code, the retryable flag and the error itself on an outcome
holder, a buffered HTTP status of 400 or above or a raw gRPC handler error is
the backstop, and a panic ends the scope as a failed request before it goes on
to the recovery layer. `Scope.End` (`internal/txcoord/end.go`) then applies
the first matching row:

| # | Condition | Scope | Answer |
|---|---|---|---|
| 1 | the pass is no longer current (the callout advanced or ended) | discarded | `410 CALLOUT_SUPERSEDED` |
| 2 | the request failed and `TransactionManager.LostRace` says the transaction lost | discarded | `409 CONFLICT`, not retryable |
| 3 | the request failed with the session ended (`spi.ErrTxNotFound`) | discarded if possible; the transaction is broken | `404 TRANSACTION_NOT_FOUND` |
| 4 | success, and the savepoint is released | completed | the handler's |
| 5 | retryable failure | discarded | the handler's |
| 6 | non-retryable failure of a write | discarded | the handler's |
| 7 | non-retryable `4xx` of a read | completed | the handler's |
| 8 | non-retryable `5xx` of a read | discarded | the handler's |

A discarded scope's reads go with it: the scope's read set is rolled back with its writes, so the commit validates only what kept scopes and the owner read.

A scope whose discard fails did not end as its row answers: except in row 3,
which answers `404` whatever its own discard did, `End` replaces the answer
with `500 SERVER_ERROR`, not retryable (`endAnswer`,
`internal/txcoord/end.go`). Only the scope's own discard counts, not a failed
discard of another scope that the request's error carries. The in-process
coordination then records the transaction as broken (see **A broken
transaction**); the durable coordination does not (see **Location-independent
transactions**).

A release that fails after a success is judged again as a failed request, and
otherwise answers `500 SERVER_ERROR` — on PostgreSQL, a handler that swallowed
a statement error and answered `2xx` meets `25P02` there. Row 2 is not
retryable for the callback because a retry in a transaction that lost a race
cannot succeed; the owner reports the retryable conflict and is what is
retried. Row 7 keeps a read that answered, so its read-set entries are still
validated at commit. When End rewrites the answer, the door sends only the
rewritten error: the buffered HTTP body and the held gRPC frames are dropped.
The scope ends, savepoint included, while the gate is still held, and the
response is sent once the gate is released.

**A broken transaction.** In the in-process coordination, a session that
ended, a rollback to a savepoint that failed, or a discard that failed
(answered `500 SERVER_ERROR`, not retryable, except in row 3) leaves the
transaction **broken**: later joined requests are refused with
`404 TRANSACTION_NOT_FOUND`, and the owner fails with the broken cause,
classified as usual (a dead PostgreSQL session is the retryable
`503 STORAGE_UNAVAILABLE`). The broken cause is the store's error, never the
answer a joined request was given. Any other failed joined request ends its scope as
the table says and leaves the transaction as it was: later joined requests are
admitted as before, and the callout ends with what the compute member
answers. The failure is the member's to handle: its processor, function
criterion or schedule function decides whether to go on without that request
or to fail.

**The stack rule.** A scope's writes, with those of its descendants, must stay
contiguous, so that rolling back to its savepoint undoes exactly its own work.
That work is its entity and task writes: a schema extension one of its writes
made has already committed on its own and stays when the scope is discarded
([CONSISTENCY.md §3a](CONSISTENCY.md#3a-model--data-contract)).
A callback whose write runs a workflow with a callout of its own **pauses**
for the length of that callout (`txcoord.Pause`, at every dispatch site of the
engine): it gives the gate up and goes on the transaction's stack of paused
scopes. While a scope is paused, the gate admits only requests whose callout
was begun under the top paused scope — its descendants. Any other joined
request of the transaction is refused at once with `503 TRANSACTION_BUSY`,
retryable, and those already queued are refused when the pause begins: a
queued sibling would hold its request, and the compute node's connection, for
the whole nested callout. A paused scope resumes by taking the gate back
uncapped and never refused (`AcquireResume`), and is then checked again. A
chain has at most one paused scope at a time: the engine makes its callouts one
after another on the goroutine that serves the request.

**The fence.** Giving up on a compute member does not stop it. Its late
*answer* is discarded by request correlation (§6.4), but while it works it makes
callbacks — ordinary API requests carrying a pass. `internal/fence` decides
which passes are current: one `Fence` per process, owned by the coordination,
which decides in memory, for as long as a callout lasts. In-process, every
callback is routed to the node holding the transaction (§4.2), so that node's
fence is the only judge, and no database step is needed. On a
location-independent backend the backend holds the fencing numbers, and the
fence is not used.

- **The number.** Each callout has a fencing number, the pair `(major, minor)`,
  ordered lexicographically. `Coordination.BeginCallout` registers a callout
  with the fence and with the scope it is begun from, and returns the context
  the callout runs under and the func that ends it; the owner's loop defers
  that func, so a callout is ended on every exit path, a panic included. No pass
  is current until the first `Advance`. `Coordination.Advance` raises the
  number to `(major, 0)`, which shuts out every pass issued under a lower one.
  The owner raises it **before every try** — before each of its own and before
  each hand-over — so the pass of each try is minted under a number of its own.
  A node that received a hand-over numbers the tries it makes `minor = 1, 2, …`
  under the major it was given and touches no fence: the arbiter is the owner's.
- **Admission.** `Fence.Admit` checks, under one lock, the pass's own pair and
  the pair of every enclosing callout. A pair is current when its callout is
  registered, its `major` equals the registered one, and its `minor` is not
  lower than the highest seen under that `major`. A **higher minor is admitted
  and absorbed** — it becomes the current one, and passes carrying a lower one
  are refused from then on. That is how the owner learns, with no message
  between the two nodes, that the node it handed the callout to has moved on
  to its next try. `Advance` resets the highest minor to zero, and a higher
  minor is absorbed only after every pair on the pass has been verified, so a
  pass refused for an enclosing callout changes nothing. `minor` is covered by
  the pass's HMAC like every other claim. Until a callback with the higher
  minor arrives, or the callout ends, the earlier member of a hand-over is
  still admitted — which is why the `idempotent` declaration a workflow author
  makes says "possibly at the same time on two compute members".
- **Checks, not cancellation.** The fence cancels no callback's context:
  cancelling one in the middle of a statement makes pgx close the operation's
  connection, so a successful failover would turn into a failed operation. A
  scope is checked when it enters, each time it resumes after a callout of its
  own, after each processor returns (before its audit event and before any mode
  decides what its result means), in the engine's `recordEvent` (so a refused
  chain writes no audit row), and when it ends (row 1). The only contexts the
  fence cancels are callouts' own — a callout begun from inside a callback is
  cancelled with the fence's cause when an enclosing pair stops being current,
  which ends it with `410 CALLOUT_SUPERSEDED` and shuts its own compute member
  out in turn. The pairs travel as a context value, so an inner callout is
  begun under them even where the engine has detached the context from
  cancellation.
- **The waits.** `Advance` waits, after raising the number, until no open
  scope admitted under the callout at a lower major remains; the end of a
  callout waits until no open scope admitted under it remains. Neither takes
  the gate: a paused scope must take the gate to resume and end, so a wait that
  held it would deadlock. Each scope waited for ends by row 1 — discarded, and
  answered `410 CALLOUT_SUPERSEDED`. So when the work is given to the next
  compute member, nothing of the earlier one is in progress on the
  transaction, and nothing of it is kept unless it completed before the number
  rose; when a callout has ended, the same holds before the engine does anything
  else.

**Seal.** Every commit and every rollback of the owner seals the transaction
first (`Coordination.Seal`): the entity service's `txScope.Commit` and
`txScope.Release`, the `COMMIT_BEFORE_DISPATCH` segment commit
(`flushAndCommitSegment`), the scheduled fire's commit, the engine's own
rollbacks (`rollbackSealed`), and the transactions that make no callout (the
workflow import's task removal, `recordEventInOwnTx`, and the scheduler's
`failWithAudit`), one rule with no exceptions. In-process, Seal waits until no
callback scope is open — the wait does not end with the owner's context,
because a callback in progress still uses the transaction — then records the
transaction as sealed, so that a later joined request
is refused with `410 CALLOUT_SUPERSEDED`. A broken transaction fails the seal:
with the lost race when `LostRace` says so, otherwise with the broken cause.
The order is Seal → the final save → commit; a rollback seals and ignores the
answer. On a location-independent backend Seal does not wait: the backend's
`Seal` refuses every later scope, and a scope still in progress can no longer
complete.

**What the gate waits on is never the compute member.** The join layer has the
whole request in memory before it takes the gate: the HTTP middleware verifies
the pass, then reads the body under a fixed 10 MiB ceiling and hands the
handler a reader over the bytes (a body past the ceiling is `413`; a pass that
fails verification is refused before a byte is read), and the gRPC stream
interceptor receives the one request message — after the same verification,
which the routing decision has already made — and hands the handler a stream
that replays it; a gRPC unary message is already complete when the interceptor
runs. On the way out the handler writes into a buffering response writer
(HTTP) or a stream whose frames are held (gRPC server-streaming), and the
response is sent once the gate is released. What is held on the way out is
bounded by `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES` (default 10 MiB) — the
owner's next move waits behind those bytes — and an answer past it fails the
request with `413 JOINED_RESPONSE_TOO_LARGE`, not retryable, rather than being
sent in part; it is decided inside the handler, so on a write it discards the
scope (row 6). A compute member that sends its headers and stalls,
or never reads its response, holds nothing.

**A joined request is not interrupted by its compute member going away.** From
the moment it holds the gate it runs under `context.WithoutCancel`: a member
that disconnects in the middle of a statement would otherwise cancel the
context its statements run on, and pgx closes the operation's connection when
that happens. A joined request ends by finishing or by being refused at a
check. The one part that its client can still call off is the wait for the gate
itself: a request still queued has touched nothing, so a member that goes away
there takes nothing with it, its handler never runs and the handler goroutine
returns at once. What this gives up is deliberate: a deadline the member sets
on its own call, the engine's cascade check of the request context, the
per-item check of a gRPC collection, and the context checks that end a scan
early on memory and sqlite — a joined search by a member that has gone away
runs to the end of its data, which is finite, while postgres statements stay
bounded by the ceilings of §3.4. A **proxied** callback whose answer does not
begin within `CYODA_PROXY_TIMEOUT` — on either transport, as when it runs a
callout of its own for longer — is answered `503 TRANSACTION_NODE_UNAVAILABLE`,
not retryable, by the node it arrived at while it runs to completion on the
owner; one still *queued* for the gate when that timeout ends the proxied call
is dropped on the owner, having touched nothing. For a compute member either
way, a non-retryable 503 or a dropped connection on a joined write means the
outcome is unknown, so the member must fail the callout.

A `COMMIT_BEFORE_DISPATCH` processor reached inside a callback never
dispatches: it would commit the transaction the callback joined, so it is
refused before the transaction is flushed or committed, and its scope is
discarded as any failed write's is (row 6).

**Location-independent transactions.** A storage plugin may supply the
coordination itself through the SPI's optional
`TransactionCoordinationCapable` (`cyoda-go-spi` `coordination.go`).
`txcoord.Select` asks the store factory for it once, at start-up
(`app/app.go`): a factory that offers it with a non-nil coordinator gets the
durable coordination (`internal/txcoord/durable.go`), any other gets the
in-process one, and an error from the backend fails start-up. The choice is
logged at INFO (`transaction coordination selected`, `locationIndependent`).
`CachingStoreFactory` forwards the capability of the factory it wraps
(`internal/cluster/modelcache/factory.go`). A transaction of such a store is
location-independent: the pass names no owner (`mintPass`,
`internal/grpc/dispatch.go`), also on a node a callout was handed over to,
whose `mintPass` leaves out the owner the hand-over names; both proxies serve
a pass with no owner locally (`proxy.HTTPRouting`, `proxy.ResolveNodeInfo`),
so a callback is served by the node it reaches, and `Join` allows concurrent
operations from any number of goroutines and nodes. The backend holds the
scopes and the fencing numbers. The rules of the scope tree and the table of
how a scope ends are the same, except that nothing records a transaction as
broken: a scope whose `DiscardScope` failed is answered `500 SERVER_ERROR`
(row 3 excepted), cyoda-go never confirms its completion, and the
transaction cannot commit, because the backend's `Seal` must then fail
(below). There is no
gate and no stack rule, a pause only checks the scope again on resume, and
nothing waits: a scope in progress when its callout advances or ends, or when
the transaction is sealed, cannot complete, so it is discarded and answered
`410 CALLOUT_SUPERSEDED`. Nothing cancels a callout running on another node
when the scope it was begun from is superseded, so the owner's loop
checks that scope (`CheckScope`) after it begins the callout and at every
`Advance` — before each try and each hand-over — and stops the callout when
the scope can no longer complete. Of two callback scopes that wrote the same
entity from the same version, the second to complete is discarded and answered
the retryable `409 CONFLICT`. No in-tree backend implements the capability. A
coordinator must never let `Seal` succeed after a `DiscardScope` of the
transaction that returned an error: the scope's writes may still be part of
the transaction.

**Savepoints under `ASYNC_NEW_TX`.** The processor runs in a processor scope of
its own, which takes a savepoint of the parent transaction. Its own failure
is non-fatal: the scope is discarded and the pipeline continues. Discarding it
undoes its callbacks' entity writes, not the schema extensions they made. A
failed callback under it keeps nothing and leaves the processor to decide
whether to fail. A scope that cannot be **opened,
undone or released**, or whose transaction is broken, is not a processor
failure — it says the transaction is unusable — so its error carries
`txcoord.ErrScopeInfra` and **fails the operation** with a ticketed 5xx. Two
answers are classified first: an unavailable store keeps its
`503 STORAGE_UNAVAILABLE`, and a transaction that has already lost a race
answers its retryable `409 CONFLICT`. It is never reported as the processor's
own error. Undoing the savepoint does not undo a conflict: when a callback's
write inside it had already lost a race against another transaction, the
transaction lost that race, and its commit fails with a retryable
`409 CONFLICT` on every backend. PostgreSQL keeps the 40001/40P01 it recorded
at the write across `ROLLBACK TO SAVEPOINT` and refuses Commit. Memory and
sqlite record, at the rollback, that another transaction committed a discarded
write's entity or scheduled-task row after the snapshot, and refuse Commit with
`spi.ErrConflict`. A commit to that entity or task row after the rollback raced
no write of the transaction and does not conflict; discarded reads are dropped
on all three. A chain the fence refuses after its callout discards its
processor scope: by the stack rule only that processor's own callbacks wrote
since its savepoint.

**A processor that fails after its callback lost a race.** When a `SYNC`,
`ASYNC_SAME_TX` or `COMMIT_BEFORE_DISPATCH` (`startNewTxOnDispatch`) processor
fails, the engine asks `TransactionManager.LostRace` whether the transaction
the processor could call back into has already lost a write race. If it has,
the transaction cannot commit whatever the processor does, so its failure is a
consequence: the engine answers the conflict (`spi.ErrTxAborted`, a retryable
`409 CONFLICT` at every door) with the processor's failure attached. PostgreSQL
has already refused the losing write; memory and sqlite accepted it into the
buffer, and every read in the transaction still succeeds, so the question goes
to the transaction manager and not to the store. A dispatch that provably
reached no compute member made no callback and keeps its own error.

**What is not stopped, and why that is acceptable.** For tries made by another
node, the earlier compute member stays admitted until the first callback of the
later one arrives; its writes are repeats of an idempotent processor's own
writes, and the wait at the end of the callout still settles each of them —
kept or discarded — before anything the engine does next (on a
location-independent backend nothing waits, and the backend refuses the
completion of any still in progress). A joined request
already in progress when its member is replaced — a read as much as a write —
runs to its end and is then discarded. What a processor did outside cyoda is
outside every one of these mechanisms: a rollback does not undo it and a repeat
does it again, which is what the `idempotent` declaration is about.

---

### 3.9 Business Time and Real Time

Business time is the time cyoda records and compares as data: entity and
revision dates, submit times, audit event times, consistency times, model
update dates, search-job times, scheduled-transition due times and the point-in-time
"now". It comes from one `spi.Clock`. In production the engine, the scheduler,
the domain services and the owner's callout loop get the real clock, and the
storage plugin is given none and uses its own: postgres stamps from the database
clock and computes its retention and reap cutoffs on the process clock; memory
and sqlite use their physical clock. With `CYODA_CLOCK_CONTROL_ENABLED=true` cyoda builds the
controllable `platformclock.Test`, hands it to the storage plugin with
`spi.WithClock` and to every other reader of business time, and accepts
`POST /api/platform/clock`. `GET /api/platform/clock` and
`PlatformClockGetRequest` over gRPC answer on every node; without clock control
they report real time, rate 1, not controllable.
The test clock is a test feature, instance-wide across tenants: one setting
(start, anchor, rate) applies to every tenant.

Real time stays real: token and key validity, timeouts and deadlines, leases,
heartbeats, scheduler-owner liveness, metrics and throttling. A plugin given a
business clock keeps its own physical clock for the liveness stamps and
timeouts it applies.

A callout's platform time, the CloudEvents `time` attribute of each request
to a compute node, is read once by the owner when it takes the callout up
(`callout.Coordinator`). Every try and every hand-over carries that value, so a
peer that has not yet adopted a clock change sends the owner's time, not its
own clock's.

Outside the real-clock implementations themselves, a read of the wall clock or
of the database clock is either the injected clock or carries a
`// realtime: <reason>` marker (`-- realtime:` in `.sql`) on its
line or the line above. `internal/platformclock/time_reads_test.go` enforces
this on the root module, the three in-tree plugins and the postgres migrations
from 000017 on (up migrations).

Setting the clock to a time at or before its current reading applies the
setting locally and then reads `ConsistencyTime` as the PLATFORM tenant, which
the store answers from the new clock and its floor. An answer later than the new
reading means the store has recorded a later time: the previous setting is
restored and the change is refused (`CLOCK_BEFORE_RECORDED_TIME`). The read
raises the floor to the time set, so the check records the setting itself. A
move forward steps through scheduled due times (§4.8). A change is pushed to
every node over the peer channel and confirmed before it answers (§4.1).

A node that starts with clock control on and takes no setting from a peer runs
on real time. It reads `LatestRecordedTime`, which does not raise the floor,
and fails to start when that is more than 1 s later than real time.
`cyoda help clock` has the usage.

---

## 4. Multi-Node Routing Architecture

Multi-node cluster mode is **opt-in** via `CYODA_CLUSTER_ENABLED` (default: `false`). The `false` default is an onboarding affordance — it does not make cluster/HA features secondary. Multi-node correctness (proxy routing, tx-affinity, cross-node callback join, peer failover) is a primary design target. See `.claude/rules/multi-node-primary.md`. Gossip, routing by transaction token, hand-overs to peers and the internal dispatch routes are active only in cluster mode. The owner's callout loop (§4.3) and the cluster status read (§4.1) run in both modes.

Cyoda-Go supports multi-node deployment where any node can receive any request, with transactions pinned to their originating node.

### 4.1 Cluster Discovery

**Protocol:** SWIM gossip via HashiCorp `memberlist` (pure Go, embedded, no external infrastructure).

**Topics:** In addition to cluster membership, the gossip layer
carries application-level invalidation topics. The model-cache
decorator (`internal/cluster/modelcache`) publishes on
`model.invalidate` after every local model mutation and after every
schema extension call, whatever its outcome — every peer evicts the
matching cache entry and bumps its invalidation generation, so a fill
that read storage before the invalidation is dropped. The extending
node evicts its own entry the same way before the write returns, so it
never serves a schema older than an extension it returned; other nodes
follow the broadcast. The TTL lease (`CYODA_MODEL_CACHE_LEASE`, ±10%
jitter) is the bound when gossip drops a message. Concurrent misses of
one model at one generation share one storage read — those inside a
transaction apart from those outside one, because only a read inside a
transaction is bounded by the storage acquire timeout — and identical
concurrent extensions on one node share one storage call. The signing-key copy pings its peers on
`auth.signingkeys` (§7.2), and storage plugins receive the same
broadcaster (`spi.WithClusterBroadcaster`).

**Encryption:** AES-GCM encrypted gossip keyed by the shared secret `CYODA_HMAC_SECRET`. In cluster mode the secret must decode to exactly 32 bytes (AES-256): memberlist accepts 16, 24 or 32 bytes, and the token signer and the dispatch AEAD need at least 32. Gossip uses the secret as its key directly, transaction tokens are signed with it, and the dispatch AEAD key is derived from it (§4.2). A single node signs its tokens with a random per-process secret.

**Node lifecycle.** A node is in one of four states, which `lifecycle.Lifecycle` (`internal/lifecycle/lifecycle.go`) derives from three one-way facts, by the precedence `UNHEALTHY` > `DRAINING` > `STARTING` > `NORMAL`: the node is `STARTING` until `app.New` has finished building it (`MarkStarted`), `DRAINING` from the first of `DrainScheduler`, `Shutdown` and `Close` (`BeginDraining`), and `UNHEALTHY` once the health latch trips (§3.4). No fact is undone, so no transition is either. `OnChange` delivers each change, in order, under the lifecycle's lock; in cluster mode the app registers the gossip registry's `SetState` there, so the state rides in the node metadata below. The cluster status read and the `cyoda.cluster.member.count` metric read it; routing and hand-over do not. `ReadinessCheck` reads the draining fact, so `/readyz` fails from the start of shutdown.

**Node metadata** (JSON, serialized in memberlist node meta) is identity, a list version and the node's lifecycle state:

```go
type nodeMeta struct {
    ID       string          `json:"id"`                 // stable, operator-assigned
    Addr     string          `json:"addr"`               // HTTP address (e.g., "http://node-1:8123")
    GRPCAddr string          `json:"grpcAddr,omitempty"` // gRPC address, when advertised
    Tags     listVersion     `json:"tv"`                 // {epoch: process start, unix nanos; seq: change counter}
    State    lifecycle.State `json:"st"`                 // STARTING, NORMAL, DRAINING or UNHEALTHY
}
```

Its size depends only on operator settings. `NewGossip` measures it with the longest version there can be and the longest state (`UNHEALTHY`), and refuses to start past memberlist's `MetaMaxSize` (512 bytes): the framing, that version and that state take 106 bytes, which leaves 406 for `CYODA_NODE_ID`, `CYODA_NODE_ADDR` and `CYODA_GRPC_NODE_ADDR` together. One builder holds the list version and the state under one lock and marshals both, so a change to either never stores a stale copy of the other; the app feeds every lifecycle change into it through `Gossip.SetState`, which stores the metadata and asks the re-advertiser to gossip it without blocking. A re-advertise still pending when `Deregister` stops the re-advertiser runs before it returns, so a node's `DRAINING` reaches its peers before it leaves.

**Tag lists** (tenant → compute tags) do not ride in the metadata. Each node holds one list per peer. The version a node announces in its own metadata is the authority for which of its lists is current; versions are compared for equality and ordered only within one epoch, so a node restarted under the same id — with a clock that stepped backwards, even — is never taken for an older self. On a change a node bumps `seq`, re-advertises its metadata and sends `{nodeID, version, tags}` to every alive peer with `memberlist.SendReliable` (topic `cluster.tags`). A peer stores a list whose version equals the announced one, or is a later `seq` of the announced epoch. A peer that holds no list for a node, or another version than the announced one, sends `cluster.tags.request` and the node answers with its list: on `NotifyJoin`, on `NotifyUpdate`, and from a periodic scan of all members that is the floor under both. `NotifyLeave` drops the node's list. memberlist's event callbacks run under its node lock and are the only place a member can be read safely, so they do nothing but copy: the member (name, address, metadata) into the registry's own directory of alive members, and a nudge into a bounded queue. Everything else — `List`, `Lookup`, the fan-out, the scan — reads that directory and never `memberlist.Members()`, whose nodes memberlist rewrites under a lock no caller can take. One worker goroutine stores lists, and every send runs on a goroutine of its own. `NodeRegistry.Changed()` is closed when a list arrives with different tags, when a peer joins and when one leaves.

**Platform clock.** With clock control on, the handling node pushes each new setting to every member of its directory over `POST /internal/dispatch/clock`, sealed for the recipient and the path like a callout hand-over, all peers in parallel within `CYODA_PROXY_TIMEOUT`. A peer applies the setting if it is newer and echoes the setting it holds; only an exact echo confirms. `POST /platform/clock` answers 200 with the nodes (its own included) when every node confirmed; otherwise it answers 503 `CLOCK_NOT_CONFIRMED` naming the nodes that did not, and nothing is rolled back. Every step of a move is confirmed the same way. Memberlist's push/pull state exchange (`Gossip.SetStateExchange`, `LocalState`/`MergeRemoteState`) carries the setting on a join only (`join` true; memberlist passes the joiner's flag to the node that answers), so a joining node takes the cluster's setting and a periodic push/pull carries none; it is registered only when clock control is on (`platformclock.Attach`, before the node registers). Only a pushed or adopted setting is offered to a joining node (this is not what `GET /platform/clock` reads): a set-back still awaiting the store's answer is never served, because it may yet be undone (§3.9).

**Cluster status.** `GET /platform/cluster` (platform operator, §7.6; `internal/clusterstatus`) runs rounds over the directory. A round lists every member of the gossip directory, this node included, with the state its metadata names, and asks each one with an address for its status over `POST /internal/dispatch/status`, sealed for the recipient and the path like a callout hand-over and counted in the same replay cache, all in parallel, each ask bounded by `CYODA_PROXY_TIMEOUT`. The answering node reports its lifecycle state, its store's `Ping` (bounded by half of its own `CYODA_PROXY_TIMEOUT`, so the answer returns inside the asker's bound), its build version and its clock setting without its times; the asker validates the answer's state and bounds its text fields. A member that answers is `UP`; one that does not, or has no usable address, is `DOWN` with its metadata's state. Without clustering the directory is the one member `local`, read in process. With `waitForNodes` the read runs a new round on every directory change and at least once a second, until a round has that many `UP`/`NORMAL` members or `timeoutMs` passes; a round counts only when every ask it made returned before the deadline; asks still out at the deadline are called off, that round does not count, and the answer is the last counted round. `operational` (every member `UP`, `NORMAL` and with its database up, one version and one clock across them, and at least `waitForNodes` of them) decides `200` or `503`, with the same body. Addresses and error text go to the log only. The contract is `docs/cloud-parity/cluster-status.md`.

**Bootstrap algorithm:**

```
1. Filter self-address from seed list (string comparison with BindAddr:BindPort)
2. Each attempt: Join each seed in turn; the attempt joins if any seed answered
3. Poll member count every 200ms until it is stable for StabilityWindow
   (CYODA_GOSSIP_STABILITY_WINDOW, default 2s)
4. Refuse the attempt if another node holds this CYODA_NODE_ID
5. A failed attempt is retried with exponential backoff (500ms … 10s) until
   CYODA_STARTUP_TIMEOUT, whose budget starts before storage startup and is
   shared with it; then the node exits
6. app.New finishes (MarkStarted → NORMAL); the binary then binds the gRPC,
   HTTP and admin listeners
```

With no seeds the node proceeds as a cluster of one: steps 2, 3 and 5 do not run. The duplicate-id refusal names `CYODA_NODE_ID`, the address the id was found at and, when the node learned it from a seed, that seed; the commonest cause is the record of the node's own previous life after a crash, which its peers reap within seconds; an attempt made after that succeeds.

In Kubernetes deployments, `BindAddr` is `0.0.0.0` (all interfaces)
while seeds are pod DNS names (e.g.
`cyoda-0.cyoda-headless.cyoda.svc.cluster.local:7946`). Because the
string-level comparison `0.0.0.0:7946 != <dns-name>:7946` never
matches, no pod filters itself out. This is intentional: the Helm
chart's ConfigMap emits every pod's DNS name in the seed list so
every pod has real peers (at least N-1 non-self) to join. At
`replicas=1`, the single pod's seed list effectively reduces to
itself and it proceeds as a cluster of one.

**Failure detection:** Automatic via SWIM protocol. Dead nodes are evicted from the membership list within seconds. No manual intervention required.

**Graceful leave:** `Deregister()` first runs any re-advertise still pending, so the node's `DRAINING` state reaches its peers, then calls `list.Leave(5s)` and `list.Shutdown()`, giving peers time to update their membership views.

### 4.2 Transaction Routing

**Token structure (HMAC-SHA256 signed, base64url-encoded):**

```go
type Claims struct {
    NodeID    string `json:"n"`           // the owner: the node holding the transaction; empty on a location-independent backend
    TxRef     string `json:"t"`           // UUID, key into the owner's local tx map
    ExpiresAt int64  `json:"e"`           // Unix seconds: the try's answer limit + CYODA_CALLOUT_PASS_ALLOWANCE
    Callout   string `json:"c"`           // the callout's request id
    Major     uint32 `json:"j"`           // raised by the owner before every try
    Minor     uint32 `json:"i,omitempty"` // counted by a node that received a hand-over; 0 on the owner's own tries
    Outer     []Pair `json:"o,omitempty"` // the (callout, major, minor) of every enclosing callout
}
```

Token format: `base64url(json_payload).base64url(hmac_sha256(json_payload, secret))`

`CYODA_HMAC_SECRET` is hex-encoded bytes by convention (the Helm
chart's generated secret is a 64-char hex string decoded to 32 raw
bytes); the binary's `envHexFromSecret` decodes hex if valid,
falling back to raw bytes otherwise.

Inter-node dispatch authentication uses AEAD (AES-256-GCM) over an
HKDF-SHA256-derived key (info string `"cyoda-dispatch-v1"`), which separates
the dispatch key from the gossip key, which is `CYODA_HMAC_SECRET` itself.
Wire format is `[nonce(12) ||
ciphertext||tag]` with Content-Type `application/cyoda-dispatch-v1`, in both
directions. A request's associated data is the label `request`, the HTTP
method, the path, `X-Dispatch-Timestamp` and the node id the request is sealed
**for**; an answer's is the label `response`, the path, the timestamp, that same
recipient and the nonce of the request it answers, under a fresh nonce of its
own. That prevents cross-endpoint replay, reflection, an answer being moved onto
another request, and — the reason the recipient is bound in both — a captured
request being delivered to another node, which holds the same cluster key and
would otherwise accept it and seal an answer the owner could not tell from the
genuine one. The recipient is never on the wire: the sender names the node whose
address it looked up, the receiver names itself, and the envelope opens only
where the two agree. A bounded nonce cache (100 000 entries, each kept 60 s)
rejects replays of requests inside the ±30 s skew window; answers do not enter it, being bound to a
request nonce their receiver chose. The hand-over's request and answer bodies
are JSON encoded with HTML escaping off, and the entity's payload travels base64
so that it is neither compacted nor rewritten (§4.3, the internal dispatch
endpoint).

What the seal binds is a request to one recipient, one endpoint, one timestamp
and one nonce, and an answer to one request. What it does not bind is a node's
lifetime: the replay cache is in memory, so a node restarted inside the
30-second skew window accepts a replay of a request its previous life ran.

The token is a **pass**: it is minted per try, by the node that makes the
hand-off, and `NodeID` is the owner's — so a callback is routed to the node
holding the transaction whichever node handed the work out. On a
location-independent backend (§3.8) `NodeID` is empty, and every node serves
the callback where it lands. Which passes are current is the fence's decision,
or the backend's on a location-independent one (§3.8).

The token is opaque to the client. The router decodes it to extract `nodeID` without any network call -- the address is a local lookup in the registry's own directory of alive members (§4.1).

**HTTP reverse proxy middleware (`proxy.HTTPRouting`):**

```
1. Extract X-Tx-Token header from request
2. If absent → serve locally (next handler)
3. If the route is model or workflow administration
     → 400 MODEL_ADMIN_IN_JOINED_TRANSACTION (before verification, on every node)
4. Verify HMAC signature
5. If claims.NodeID == self, or empty (a location-independent transaction)
     → serve locally
6. Otherwise → lookup address in gossip registry
7. If node alive and its address passes SSRF validation
     → httputil.ReverseProxy to target node
8. If node dead/unknown/address rejected → 503 TRANSACTION_NODE_UNAVAILABLE, retryable
```

The middleware sits in front of authentication: a forwarded request is authenticated on the owner. The proxy is near-transparent: the target node receives the original request including the `X-Tx-Token`, with `Origin` and `Access-Control-Request-*` stripped so CORS is decided once, at the edge. The owner's response comes back with its headers, its `Cyoda-Warning` lines (§8.4) among them. Transport is a shared `http.Transport` with connection pooling (100 max idle, 10 per host, 90s idle timeout) and a response-header timeout of `CYODA_PROXY_TIMEOUT`.

**Token error handling (HTTP):**

| Error | HTTP Status | Code |
|-------|-------------|------|
| Token on a model or workflow administration route | 400 | `MODEL_ADMIN_IN_JOINED_TRANSACTION` |
| Token expired | 410 | `TRANSACTION_EXPIRED` |
| HMAC mismatch / invalid format | 401 | `UNAUTHORIZED` |
| Target node dead or unknown, address rejected, or the dial failed with no connection held for the request | 503 | `TRANSACTION_NODE_UNAVAILABLE`, retryable |
| Any later failure, or no response headers within `CYODA_PROXY_TIMEOUT` | 503 | `TRANSACTION_NODE_UNAVAILABLE`, not retryable |

`TRANSACTION_NODE_UNAVAILABLE` is retryable only with proof that nothing was sent. A dial error alone is not that proof: the transport sends a replayable request again on a new connection when a reused one breaks after the write, and that second dial can fail after the owner received the first, so the proxy also records whether it ever held a connection for the request (`httptrace` `GotConn`). Past that point the outcome is unknown and the answer is not retryable. A response the owner returns, error or not, is relayed as it came.

A pass that names no callout or no fencing number, or an enclosing pair without either, is invalid format, so `401 UNAUTHORIZED` covers it. Routing is only the first half of what a callback passes: once the request is on the owner, joining the transaction can still answer `404 TRANSACTION_NOT_FOUND`, `403 FORBIDDEN` for another tenant's transaction or, for an OBO request, a transaction not begun for the request's own user (§7.4), `410 CALLOUT_SUPERSEDED` for a pass the fence does not hold current or a request still in progress when its callout moved on (§3.8), `503 TOO_MANY_JOINED_REQUESTS` (retryable) when the transaction already has as many callbacks waiting as it may, `503 TRANSACTION_BUSY` (retryable) while another callback of the transaction is paused in a callout of its own, or `413 JOINED_RESPONSE_TOO_LARGE` for an answer past the joined-response ceiling.

gRPC applies the same mapping (`classifyRouteErr` in `internal/grpc/txroute_interceptor.go`): an expired pass answers `TRANSACTION_EXPIRED`, an invalid one `UNAUTHORIZED`, and an owner that is dead, unknown, unreachable or does not answer within `CYODA_PROXY_TIMEOUT` `TRANSACTION_NODE_UNAVAILABLE` (503) — retryable when the owner is not live, or when the pool refused or could not set up the connection, or the call failed before any of its headers reached a transport to the owner (a stats handler on every pooled connection records `OutHeader`), and not retryable otherwise. They are rendered into the RPC's error envelope: `Success` false, `Error.Code` `CLIENT_ERROR`, the code leading `Error.Message`. On a unary call the bound is the owner's response; on a server-streaming call, its first message. The refusals the owner's server chain answers with for the caller's own request (`InvalidArgument`, `Unauthenticated`, `PermissionDenied`, and `NotFound`, which the owner does not answer on these four RPCs) reach the caller unchanged. Any other status answers `SERVER_ERROR` with a ticket of the forwarding node's: the owner's own `Internal` cannot be told apart from one the forwarding node's gRPC client built (a stream reset), so both are treated alike — where HTTP, which can tell them apart, relays the owner's `500` and answers a reset with `503`. A stream that breaks after its first message, when no envelope can follow, ends with a generic `Unavailable` or `Internal` status; the transport's own text, which names cluster-internal addresses, is logged on the forwarding node and not sent. The forwarding client sets no receive limit of its own, so an answer up to the owner's joined-answer ceiling arrives whole.

**gRPC routing:**

```go
// ExtractGRPCToken reads tx-token from gRPC incoming metadata.
func ExtractGRPCToken(ctx context.Context) string

// ResolveNodeInfo determines whether a request should be proxied, and to whom.
func ResolveNodeInfo(ctx, signer, registry, selfNodeID, tok) (contract.NodeInfo, bool, error)
```

gRPC routing forwards rather than redirecting. A `txRouteInterceptor` — unary and stream — routes `EntityManage`, `EntityManageCollection`, `EntitySearch` and `EntitySearchCollection`; every other RPC passes through. It runs after the auth interceptor and the `ROLE_M2M` check, and a forwarded call carries the inbound metadata, so the owner authenticates it again. It extracts the token, resolves the owning node, and either joins the transaction locally or re-issues the call to that node over a pooled gRPC connection. For unary RPCs the peer's response is returned to the client as the interceptor's own; for server-streaming RPCs `proxyStream` copies every response frame back onto the inbound stream verbatim. The client is not told to retry elsewhere and does not learn which node served it.

**`COMMIT_BEFORE_DISPATCH` segments stay on the home node.** The engine begins `TX_post` with its own transaction manager, so `TX_post` opens on the node that committed `TX_pre`. With `startNewTxOnDispatch`, `TX_post` begins before the dispatch and the processor's pass names it and this node, so its callbacks are routed here and join `TX_post`. Without it, the dispatch carries no transaction and no pass, and `TX_post` begins after the answer. A home-node crash mid-cascade leaves the entity as `TX_pre` committed it and the in-flight orchestration lost; nothing resumes the cascade (§3.1).

**Response txID is the cascade-entry txID.** When a cascade is segmented by `COMMIT_BEFORE_DISPATCH`, the API response carries the txID that `Begin()` returned at cascade entry, **not** the txID that committed `TX_post` (the durable apply-result). This is the audit-correlation txID — `/audit/entity/{entityId}/workflow/{transactionId}/finished` looks up cascades by this entry txID. Implementation: `internal/domain/entity/service.go` returns `txID` (cascade-entry) regardless of how many segments the engine internally opened.

### 4.3 Compute Dispatch Routing

A **callout** is a call out to a compute member: an externalized processor, a
`function` criterion, or the `function` that times a scheduled transition. The
node that holds the operation's transaction — the owner — runs every callout, in
single-node and cluster mode alike. A compute member is one of two things: a
**dial-in member**, which holds a `startStreaming` stream to a node (§6.2), or an
**endpoint**, which the operator lists and the owner calls (§6.7). The parts:

| Component | Type | Purpose |
|-----------|------|---------|
| Owner's loop | `callout.Coordinator`, implementing `contract.ExternalProcessingService` | Tries, hand-overs, waiting, pauses, the callout deadline. Built in both modes; its peer router is nil on a single node |
| Local procedure | `grpc.ProcessorDispatcher.RunOwner`, `RunLocal` | One pass over this node's own matching compute members: the owner's includes the endpoints, a peer's (`RunLocal`) does not |
| Endpoint client | `endpoint.Client`, implementing `grpc.EndpointDialer` | Opens the stream of one try to an endpoint |
| Member selection | `grpc.MemberSelector` → `RoundRobinSelector` | Picks among the candidates not yet tried — never an evicted member (§6.3) |
| Peers | `dispatch.PeerRouter` | The alive peers advertising the tag, and the hand-over to one of them |
| Peer selection | `PeerSelector` → `RandomSelector` | The order in which peers are asked |
| Coordination | `txcoord.Coordination` | The callout's registration with its scope, which passes are current (`fence.Fence`), and the waits (§3.8) |

**A try** is one attempt to hand a callout's work to one compute member. **The
hand-off** is the point after which the member may be working on it. For a dial-in
member it is `Member.Send` returning nil. For an endpoint it is the first byte of
the work sent on its stream, unless the endpoint then says `not_delivered` and the
stream carried no callback: that proves that the application was not given the
work. Before the hand-off the work provably never reached anyone. Every failed try
carries a kind (`contract.CalloutFailureKind`), and the kind — together with
whether the callout is repeat-safe, which a criterion and a function are by rule
and a processor is only when its author declared it `idempotent` — decides
whether another compute member may be tried:

| Kind | What happened | Repeat-safe callout | Processor, `idempotent` false |
|---|---|---|---|
| `NoHandOff` | The member was gone, or not draining, before the hand-off; an endpoint could not be reached, was not ready in time, or did not deliver the work — or there was no matching member to try at all, in which case no try is used | another member is tried | another member is tried |
| `NoAnswer` | Hand-off made, then no answer within the answer limit, or the stream dropped; or an endpoint's application answered 5xx or closed its connection | another member is tried | **stop** |
| `MemberFailed` | The member answered `success: false` | stop | stop |
| `Terminal` | This node could not build the request, mint the try's pass, or read the answer — an answer of another callout's kind is one it cannot read; the work is larger than 16 MiB, or the application's answer was neither JSON nor a 5xx (endpoints); or this node is stopping and broke the stream to an endpoint off | stop | stop |

**The owner's loop (`internal/callout`).**

```
tries        = 1 for retryPolicy NONE, else 1 + CYODA_RETRY_FIXED_NUM_RETRIES
answer limit = the callout's responseTimeoutMs, else CYODA_CALLOUT_RESPONSE_TIMEOUT_MS
deadline     = now + tries × answer limit + CYODA_DISPATCH_WAIT_TIMEOUT
                   + CYODA_CALLOUT_HANDOVER_ALLOWANCE
                   + CYODA_CALLOUT_READY_TIMEOUT_MS + pauses, if an endpoint matches
one request id and one platform time for the whole callout; fence.Begin, ended on every exit path
loop (one pass):
  take MemberRegistry.Changed() and NodeRegistry.Changed()  # before looking, so no signal is lost
  RunOwner(call, tries left, ready budget): the node's own matching members and
    the matching endpoints, one after another, never the same one twice in a
    pass, chosen in one round robin. The fencing number rises before each try.
      answered → done
      a kind that forbids another member → stop
      tries used up → the attempts are reported
  with tries left, for each alive peer advertising the tag for the tenant,
  in peer-selector order, each at most once per pass:
      the fencing number rises; PeerRouter.HandOver(peer, call, tries left)
      could not connect, or the peer gave the work to nobody → no try used, next peer
      answered → done · a kind that forbids another member → stop
  an endpoint was tried in this pass → ready budget used up: the attempts are
    reported; else pause (0.25 s, 0.5 s, 1 s, then 2 s), then start a new pass
  otherwise → wait on either channel within the patience, then start a new pass
```

**The ready budget** is `CYODA_CALLOUT_READY_TIMEOUT_MS`: the time one callout
may spend, over all its tries, on connecting to endpoints and waiting for their
`ready` frame. The answer limit of a try starts after that, because starting a
compute node is not the application's work. With the budget used up no endpoint
is tried again.

**The pause.** An endpoint stands for any number of instances behind one
address, so trying it again can succeed without any change this node could see,
and a pass that tried one is followed by a pause instead of the wait for a
change. The pause is not a try, and it ends within two seconds of the endpoint
client's close, when the next try finds the client closed.

**The patience** is `CYODA_DISPATCH_WAIT_TIMEOUT`: one allowance for the whole
callout, counted in elapsed waiting time, `0` disables it. The wait is on the
two change channels — a compute member attaching or detaching here, a peer
joining or leaving or its tag list arriving — never a timer loop, so it costs
nothing while nothing changes and ends the moment something does. A pass that
made tries may still wait: a member that dropped and is coming back is the case
the patience exists for. A wait a change signal ends starts a new pass, in which
every peer may be asked again; a wait the patience ends does not, because
nothing changed and the same members would only be tried again. Waiting is not
a try.

**The deadline is the hard limit, the number of tries is not.** A hand-over
whose answer is lost counts as one try although the peer may have made more, so
the total can exceed the setting; the time cannot. The deadline is fixed when
the callout starts, no try or hand-over begins after it, and one in progress is
cut off at it. It is a context derived from the caller's with a cause of its own
(`context.WithDeadlineCause`, `contract.ErrCalloutDeadline`), which is how one
context tells the two apart: a try the callout's own deadline cuts off is
classified (`NoAnswer` after the hand-off, `NoHandOff` before it), while the
caller's own context ending — the client went away, or its
`transactionTimeoutMillis` fired — is returned as the caller's departure
(`common.ClientGone`, which keeps the context error matchable). A callout made
from inside a callback whose compute member was replaced is released by the
fence and ends with `CALLOUT_SUPERSEDED` (§3.8). At the defaults the limit is 4
× 30 s + 5 s + 30 s = 155 s; with the answer limit at its configured upper
bound, 275 s. A callout that an endpoint matches when it starts has 20 s for the
ready budget and 0.25 s + 0.5 s + 1 s for the pauses on top: 176.75 s, and
296.75 s at the upper bound. All four sit inside PostgreSQL's
idle-in-transaction ceiling (§3.4).

**Fencing.** The callout's number rises before every try, which refuses the
earlier compute member's callbacks, and the in-process coordination then
waits until no joined request of that member is still in progress; each one
that was is discarded. On a location-independent backend nothing waits: the
backend refuses the completion of such a request. The full account — the number, the pass, admission, the waits, and
the scopes the checks sit in — is §3.8.

**The hand-over** is a POST to `http://peer/internal/dispatch/callout` under the
AES-256-GCM AEAD envelope of §4.2; the peer verifies the envelope, decrypts it,
runs its own local procedure and seals the answer for that one request. That
procedure covers the peer's dial-in members only: every node has the same list
of endpoints, and the owner has called them itself. The peer runs with the tries
and the answer limit the owner sent, and never hands the callout on.

Every hand-over opens its own connection (`DisableKeepAlives`), so that a node
that cannot be connected to is told apart from one that took the work and then
died. Opening the connection is bounded by `CYODA_DISPATCH_CONNECT_TIMEOUT`
(TCP connect and TLS handshake); the wait for the answer is a deadline the owner
puts on the request's context — tries left × answer limit +
`CYODA_CALLOUT_HANDOVER_ALLOWANCE`, never past the callout's deadline — and the
transport has no timeout of its own beyond the connect. Opening the connection
includes resolving a node address that is a hostname, so the name lookup the
SSRF guard makes runs under the connect timeout too, inside the hand-over's own
context.

No client that talks to another node uses a proxy or follows a redirect — the
hand-over transport, the HTTP reverse proxy and the
pooled gRPC client alike. Both would send a request to an address the peer
address guard never validated, which is the pivot that guard exists to close.

**How the owner reads an answer.** Only a decoded, authenticated answer whose
outcome is `no_handoff` with no try used means nothing reached a compute member;
so does a connection that could not be opened, a peer address that fails
SSRF validation, and a hand-over whose time was spent before anything was
written to a connection. Everything else that is not `ok`, `member_failed` or `terminal`
is read as a lost answer: a transport error after the connection opened, any
non-2xx status, a truncated or unauthenticated body, an outcome this version
cannot read, an `ok` missing the result it promises, a `triesUsed` outside
`0…triesLeft`. So is an `ok`, `member_failed` or `no_answer` that claims *no*
try was used — only a `no_handoff` and a `terminal` may say that truthfully. A
lost answer counts at least one try — the tries the peer reports when its count
is in range, otherwise one; never zero, so the loop always makes progress — and
is recorded as an attempt with the member id `-`. A
peer that answers `no_handoff` having tried members costs the tries it made, and
the loop goes on to the next peer. A hand-over this node cannot build, marshal
or sign — or that does not fit the envelope — is `Terminal`: it would fail
identically for every peer, so the loop stops rather than trying the next one.

**Internal dispatch endpoint:**

```
POST /internal/dispatch/callout
POST /internal/dispatch/clock
POST /internal/dispatch/status
```

The bullets below describe the callout route. The clock route carries a platform clock setting, and the status route a node's own status, under the same peer seal (§4.1, Platform clock and Cluster status).

- All three routes take HTTP/1.1 only and answer `505` over HTTP/2 before they
  read the body: the envelope is the whole body, so it is read before the sender
  is known, and one HTTP/2 connection could have many read at a time
- Single route for every callout kind (processor, criteria, function); `Kind` in
  the request body discriminates
- Authenticated and encrypted with the AES-256-GCM AEAD envelope described in §4.2 — the answer too
- Max envelope, on both legs: `base64(10 MB) + 512 KB` ≈ 13.8 MB — derived from
  the 10 MB an entity write may carry, so that an entity the API stores can
  always be handed over. The payload travels base64 (see below), the headroom
  covers the meta, the definition, the roles and the envelope's 28
  bytes, and the JSON is encoded with HTML escaping off so that a payload holding
  HTML or XML text is not multiplied sixfold. An answer carries one compute
  member's entity, which arrived over gRPC under that server's receive limit
  (grpc-go's 4 MB default — nothing here sets `MaxRecvMsgSize`), so it is well
  under the ceiling. An envelope above the ceiling is refused by whichever end
  builds it: a hand-over that cannot fit is `Terminal` and uses no try (it would
  fail identically on every peer), and an answer that cannot fit is not written,
  so the owner reads the lost answer it is
- The entity's payload travels **base64, byte for byte**, in both directions. It
  is what the store holds and what the compute member is handed, and both must be
  the same bytes: inside a JSON envelope a raw payload would be compacted (its
  insignificant whitespace dropped) and, with escaping on, rewritten character by
  character. A processor that changes nothing answers with the entity it was
  given and the owner persists that answer, so a rewrite on either leg would
  rewrite a tenant's stored data
- Run the callout under a `UserContext` of the executor the request names (its id, kind and roles, in the request's tenant), and attach the callout's attributed and executor principals as received, never recomputing them (§7.3)
- A request carries two tenants — its own `TenantID`, which the reconstructed `UserContext` runs as, and `EntityMeta.TenantID`, which is handed to the local dispatcher as the entity's own. They must agree, or the callout would run as one tenant over another's entity; a mismatch is answered, under seal, as a `terminal` refusal with no try made — as is any authenticated request that cannot be run. The equality is unconditional and covers an absent `EntityMeta.TenantID`: every callout kind is built from a live stored entity whose `Meta.TenantID` is always set, so an empty one can only come from a hand-crafted peer body. The response names neither value — both are peer-supplied.
- Runs the local procedure (`RunLocal`) with the tries the owner allows, and never hands the callout on
- A request that does not authenticate is a bare `403`, and so is a replayed one; a request that authenticates but meets a full replay cache is answered, under seal, `no_handoff` with no try used, so that a saturated cache does not fail a callout that is not repeat-safe. Such a refusal records no nonce, so the node raises a "refuse at or before" watermark to the refused request's timestamp and answers every later request at or before it, whose nonce it does not hold, the same way — without it, the refused envelope is accepted as soon as the cache has room

**Dispatch request/response types** (`internal/cluster/dispatch/types.go`): the
request carries the callout kind, the entity payload and meta, the workflow/transition names,
the callout's txID, the tenant, the callout's attributed and executor principals and the executor's roles (all four principal fields required), a request id the
owner mints and uses for every try, the callout's platform time (`atUnixMicro`,
required), how many tries and how long an answer may
take, the owner's node id (required on every backend; on a
location-independent one the receiving node's passes leave it out) and the
fencing number the peer's tries are numbered under, the enclosing callouts (empty unless the callout was made from inside a
callback), whether the work may be given to a second compute member after a
hand-off, and one kind-specific member (`Processor`, `Criterion` + `Target` +
`ProcessorName`, or `Function`). The receiver takes the tags from the
definition. The response carries the outcome (`ok`, `no_handoff`,
`no_answer`, `member_failed`, `terminal`), the tries used, one entry per failed
try, the kind-specific result (`EntityData`, or `NoPayload` when the processor
answered with no entity, for a processor; `Matches` + `Reason` for a criterion;
`Result` + `ResultKind` for a function), the warnings the tries raised, and — on
failure — either the compute member's own message and verdict (`member_failed`)
or the peer's classified error code, HTTP status and retryable flag so the owner
re-mints the same `AppError` the peer would have returned. Text a peer wrote —
warnings, attempt causes, the member's own message, a criterion's reason, a
function's result kind — is bounded in count and length before it is relayed,
and an error code this build does not define is dropped rather than minted.

**What the client sees:**

| Scenario | Behavior | Status, error code |
|----------|----------|------------|
| No matching dial-in member anywhere within the patience and no matching endpoint, no try made | Fail once the patience is spent | 503 `NO_COMPUTE_MEMBER_FOR_TAG` |
| Exactly one attempt on record | That attempt's own error, not wrapped | 503 `DISPATCH_TIMEOUT`, `COMPUTE_MEMBER_DISCONNECTED` or `DISPATCH_FORWARD_FAILED` |
| More than one attempt on record — tries used up, or the patience, the ready budget or the deadline spent with tries left | The attempts are listed: `… got N failures: [member<id>: cause], …`, identical entries collapsed | 503 `CALLOUT_FAILED` |
| No answer after the hand-off, processor not `idempotent` | Stop after that try | 503, the try's own code, however many tries came before it |
| An endpoint's application answered with a status outside 200 and 500–599, with a body that is not JSON, or with too large a body | `Terminal`, saying so; an endpoint is a member in every other row | 400 `WORKFLOW_FAILED` |
| This node is stopping while a callout to an endpoint is open | `Terminal`; the callout and its transaction end | 503 `COMPUTE_MEMBER_DISCONNECTED` |
| A member answered `success: false` | Stop; its message reaches the client, retryable exactly when the member said so | 400 `WORKFLOW_FAILED` |
| A peer cannot be connected to, or gave the work to nobody | No try used; the next peer is asked | — |
| A hand-over's answer is lost | At least one try used, recorded as member `-`; the next peer only for a repeat-safe callout | 503 `DISPATCH_FORWARD_FAILED` when it is the only attempt |
| A callout's `responseTimeoutMs` exceeds `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS` | `Terminal`, naming the setting; the limit is never silently clamped | 400 `WORKFLOW_FAILED` |
| The client's `transactionTimeoutMillis` fires, or the client goes away | The callout ends at once, from a wait as from a try | `TRANSACTION_TIMEOUT` (408) / none |
| A callback from a compute member that was replaced, or whose callout has ended, while the transaction is open | Refused; no store operation (§3.8) | 410 `CALLOUT_SUPERSEDED` |

Member ids appear in client-visible text: they identify the tenant's own
connections and are already given to the compute member in its greet. An
endpoint's member id is the name the operator gave it in the list. Node ids, peer
addresses and the URLs of endpoints never do.

### 4.4 Transaction Flow -- Complete Swimlane

Participants:

| Participant | Role | Holds |
|-------------|------|-------|
| Client | External caller (REST API) | HTTP connection |
| Node A | Receives primary event, owns transaction | `pgx.Tx` for tx-123, flow chain state |
| Compute | External processor (gRPC member) | Business logic |
| Node B | Holds the compute member's stream; receives its callback CRUD | The member's gRPC stream and the handed-over callout's tries; no part of tx-123 -- callbacks are proxied to the tx owner |
| PostgreSQL | Source of truth | Transaction tx-123, all data |

**Happy path:**

```
t0   Client --> POST /entity create --> Node A
t1   Node A: BEGIN tx-123 --> PG: BEGIN REPEATABLE READ
t2   Node A: SM engine runs the cascade on the in-memory entity
             (its reads and audit rows go to PG in tx-123)
t3   Node A: SM engine dispatches to processor
t3a  Node A: Coordinator begins the callout; RunLocal finds no local member
t3b  Node A: PeerRouter.Peers --> Node B advertises the tag for this tenant
t3c  Node A: raises the callout's fencing number; hands the callout over to
             Node B with the tries left
t3d  Node B: RunLocal picks a member, mints that try's pass
             {NodeID=A, TxRef=tx-123, callout, number}
t3e  Node B: sends the request on the member's gRPC stream (the hand-off)
t4   Compute: Receives CloudEvent with cyodatxtoken (signed tx-token referencing Node A / tx-123)
t5   Compute: Executes business logic
t6   Compute: CRUD callback; echoes cyodatxtoken as X-Tx-Token (HTTP) or tx-token (gRPC metadata)
              --> Node B receives the request with the pass
t7   Node B: Decode txToken --> extract Node A from claims --> proxy to Node A
             (HTTP reverse proxy for an HTTP callback, gRPC forward for a gRPC one)
t8   Node A: Receive proxied CRUD, Join tx-123, admit the pass, take the
             transaction's gate, SAVEPOINT --> PG: INSERT/UPDATE (in tx-123)
t9   Node A: RELEASE SAVEPOINT, release the gate, CRUD OK --> respond to Node B
             --> Node B forwards to Compute
t10  Compute: Receive CRUD OK --> finish logic
t11  Compute: Respond OK on the stream to Node B, which seals the answer for Node A
t12  Node A: SM complete, all processors finished;
             Save entity --> PG: INSERT entity (in tx-123)
t13  Node A: COMMIT tx-123 --> PG: COMMIT
t14  Node A: 200 OK [{transactionId, entityIds}] --> Client
```

Key observations:
- Node A is the single transaction owner throughout. All writes go through Node A.
- The node that makes the hand-off mints the pass — here Node B — naming Node A as owner, and embeds it in the CloudEvent (`cyodatxtoken`). The compute member echoes it on callbacks — `X-Tx-Token` header (HTTP) or `tx-token` metadata (gRPC). Without the echo the callback runs in a standalone transaction rather than joining T.
- Node A admits the callback at t8 only under the callout's current fencing number, runs it in a scope of its own and holds the transaction's gate for the whole of it (§3.8). Its response leaves after the gate is released, so the gate never waits on the compute member.
- Node B acts as a transparent proxy for CRUD callbacks (an HTTP callback by its `X-Tx-Token` header, a gRPC callback by its `tx-token` metadata) and as a local dispatch host for its compute members.
- Callback acks are provisional: writes are not durable until Node A commits T at t13.
- The compute member receives the entity in the CloudEvent payload and returns its changes in the answer.
- The hand-over (t3c, L7) and the callback proxy (t7, L4) are separate connections, in opposite directions, between the same two nodes.

**Variant: `COMMIT_BEFORE_DISPATCH` (segment boundary at the dispatch).**

When the dispatched processor's `executionMode` is `COMMIT_BEFORE_DISPATCH`, the engine splits the swimlane at the dispatch boundary into two transactions on the same home node. With `startNewTxOnDispatch: false` (the default) the processor is dispatched outside any transaction:

```
t0   Client --> POST /entity create --> Node A
t1   Node A: BEGIN tx-123 (TX_pre) --> PG: BEGIN REPEATABLE READ
t2   Node A: engine flushes pre-callout entity state --> PG: INSERT/UPDATE in TX_pre
     (audit: SMEventProcessingPaused recorded in TX_pre)
t3   Node A: COMMIT TX_pre --> PG: COMMIT  ◀── segment boundary; entity durable in pre-callout state
                                              ◀── no transaction or connection held for the dispatch
t4   Node A: SM engine dispatches to processor (outside any transaction)
t4a  Node A: dispatch routing (local member or hand-over as in the happy path)
t5   Compute: receives a CloudEvent with no transaction and no pass;
              its callbacks run in transactions of their own
t6   Compute: executes business logic, makes external side effects
t7   Compute: answers on its stream (through the hand-over's answer when the member is on Node B)
t8   Node A: BEGIN tx-456 (TX_post) on the **same node** as TX_pre
              --> PG: BEGIN REPEATABLE READ
t9   Node A: CompareAndSave (expected = the version TX_pre committed) applies the processor
              result and runs any subsequent SYNC processors and cascade transitions inline
              in TX_post, then saves the entity in TX_post
              (audit: SMEventStateProcessResult recorded in TX_post; a processor that fails
               after the boundary has its record written in a transaction of its own — see §5.5)
t10  Node A: COMMIT TX_post --> PG: COMMIT
t11  Node A: 200 OK [{transactionId: tx-123 /* cascade-entry txID */, entityIds}] --> Client
```

With `startNewTxOnDispatch: true`, `TX_post` is begun before the dispatch and the processor's callbacks join it:

```
t0-t3  as above
t3a  Node A: BEGIN tx-456 (TX_post) --> PG: BEGIN REPEATABLE READ; reads the entity in TX_post
              and requires the version TX_pre committed (another transaction's write is a conflict)
t4   Node A: SM engine dispatches to processor with TX_post's pass
t5   Compute: callbacks echo the pass and join tx-456
t6   Compute: answers on its stream
t7   Node A: CompareAndSave applies the result in TX_post and continues the cascade there
t8   Node A: COMMIT TX_post --> PG: COMMIT
t9   Node A: 200 OK [{transactionId: tx-123, entityIds}] --> Client
```

Segment-boundary observations:
- With `startNewTxOnDispatch: false`, no transaction and no storage connection is held for the dispatch. With `true`, `TX_post` is open, and holds a connection, for the whole dispatch.
- The entity is **publicly observable** in the pre-callout state between `TX_pre`'s commit and `TX_post`'s. Other requests can read, update, delete or transition it. See [docs/CONSISTENCY.md](CONSISTENCY.md) §10 for the visibility caveat.
- The apply-result CompareAndSave expects the version `TX_pre` committed; a callback never writes the entity the processor runs for. A write by another transaction in between is a conflict; with `startNewTxOnDispatch: true` it is also detected before the dispatch (t3a). Every write route answers `412 ENTITY_MODIFIED` naming the entity — a create, an update, and an item of a collection create or update, which fails the collection request whole. A conflict at `TX_post`'s commit answers a retryable `409 CONFLICT`. The entity stays durable in the pre-callout state. No engine-side retry; no automatic compensation.
- `TX_post` is begun in-process by the same engine call, so it is always on `TX_pre`'s node (§4.2 segment pinning).
- The response txID is `tx-123` (cascade-entry), not `tx-456` (the durable apply-result). Audit lookups use the entry txID (§4.2).
- A home-node crash between `TX_pre`'s commit and `TX_post`'s (§3.1) leaves the entity durable in the pre-callout state with no engine-side reaper. Recovery is the client re-issuing the request — see §10 of CONSISTENCY.md and the workflows help topic for the idempotency requirement.

### 4.5 Network Partition Analysis

**Network links:**

| Link | Label | Protocol |
|------|-------|----------|
| L1 | Client <-> Node A | HTTP (REST) |
| L2 | Compute <-> the node holding its stream (Node B in this swimlane; Node A when the member is local) | gRPC bidirectional stream |
| L3 | Compute <-> Node B | gRPC / HTTP (CRUD callback) |
| L4 | Node B <-> Node A | Callback proxy: HTTP reverse proxy for an HTTP callback, gRPC forward for a gRPC callback |
| L5 | Node A <-> PostgreSQL | TCP (pgx connection) |
| L6 | Node B <-> PostgreSQL | TCP (pgx connection). Carries no part of this cascade: Node B holds none of tx-123, and it resolves the proxy target from its own local member directory (§4.1), not from PostgreSQL |
| L7 | Node A <-> Node B | HTTP POST /internal/dispatch/callout (callout hand-over); POST /internal/dispatch/clock (platform clock push); POST /internal/dispatch/status (cluster status ask) |

---

#### Phase 1: t0--t3 (Entity create, SM dispatches to processor)

**L1 partitions (Client <-> Node A):**

Client's HTTP request times out. Node A may have already begun tx-123 and dispatched to processor.

- *Before t1:* Request never arrived. Clean.
- *After t1:* Node A has an open transaction, flow chain running. Node A learns the client is gone only when it sees the connection closed; until then the request runs on and may commit. Once it sees it, the request's context ends: the callout in progress ends, no further statement runs, and tx-123 rolls back. A COMMIT already sent completes (it runs on a 30 s budget of its own). Past a `COMMIT_BEFORE_DISPATCH` boundary the cascade continues to its end (Phase 5).

ISSUE: When a commit lands, client retries create a duplicate entity. **Requires idempotency keys.**

**L5 partitions (Node A <-> PG):**

Node A cannot reach PG. The first statement in tx-123 fails — BEGIN at t1, or the cascade's first read or audit write. Node A detects error, aborts flow chain, rolls back.

If the partition is brief and the pgx TCP connection survives (keepalive has not fired): Node A may not notice until the next PG operation fails.

SAFE: PG operation fails -> Node A rolls back -> client gets error.

---

#### Phase 2: t4--t5 (Compute executing processor logic)

**L2 partitions (Compute <-> Node B):**

The hand-off was made, so the try is classified `NoAnswer`: the stream breaking, or the answer limit passing with no answer, both read the same way. For a repeat-safe callout — a criterion, a function, or a processor declared `idempotent` — Node B's local procedure gives the work to its next compute member with the tries it was handed, and Node A's loop then to other nodes' members with the tries left. Otherwise the callout ends there and the transaction rolls back.

Meanwhile: Compute may still be executing business logic, unaware the stream is dead. Its callbacks are refused from the moment the fencing number rises or the callout ends (§3.8) — `410 CALLOUT_SUPERSEDED` while tx-123 is open, `404 TRANSACTION_NOT_FOUND` once it has rolled back — and a callback already in progress ends, discarded, before the work is given to anyone else.

SAFE: either another member completes the callout, or Node A rolls back with the earlier member fenced. Compute's work inside cyoda is discarded, except a schema extension, which stays; what it did outside cyoda is the application's to reconcile.

**L5 partitions (Node A <-> PG):**

Node A is waiting for compute response. PG connection may drop. Two sub-cases:

1. *pgx connection killed by PG:* tx-123 is rolled back server-side. When compute responds and Node A tries to use the tx, pgx returns error. Node A detects and aborts.
2. *pgx connection survives (brief partition):* No PG operations happening during this phase. Transaction still alive. If partition heals before t8, everything proceeds normally.

SAFE: Either PG kills the tx, or partition heals and flow continues.

---

#### Phase 3: t6--t9 (CRUD callback through Node B, proxied to Node A)

**L3 partitions (Compute <-> Node B):**

Compute's CRUD callback cannot reach Node B. Compute gets connection error. If it then answers `success: false` on its stream (L2), Node B relays the answer to Node A in the sealed hand-over answer (L7). That is `MemberFailed`: no other compute member is tried, whatever the callout's retry policy, and the member's own message and verdict go to the client. Node A rolls back tx-123.

SAFE: Clean failure propagation up the chain.

**L4 partitions (Node B <-> Node A):**

The critical proxy link. Node B receives CRUD request with tx-123. Extracts Node A's ID from token claims. Tries to proxy to Node A. Cannot reach it.

The callback gets `503 TRANSACTION_NODE_UNAVAILABLE`, on HTTP and gRPC alike: retryable when the connection to Node A could not be opened, not retryable when it failed after the request may have been sent. A partition between Node A and Node B also cuts L7, so the hand-over's answer is lost too: one try is counted, and a callout not safe to repeat fails with `DISPATCH_FORWARD_FAILED`. Node A rolls back.

Whether or not L2 is also down, Node A's wait for the lost answer ends at the hand-over's deadline — the tries left × the answer limit + `CYODA_CALLOUT_HANDOVER_ALLOWANCE` — and at the latest at the callout's deadline (§4.3). Node A rolls back.

SAFE: Multiple failure modes, but all lead to rollback. May be slow (timeout-dependent).

**L5 partitions during t8 (Node A <-> PG):**

Node B proxied the CRUD to Node A. Node A tries to INSERT/UPDATE in tx-123. PG connection is dead. pgx returns error. Node A aborts the CRUD operation, responds error to Node B -> Node B -> Compute -> Node A (processor failure). Node A rolls back.

SAFE: PG error propagates back through entire chain.

**L1 partitions during Phase 3 (Client <-> Node A):**

Client's HTTP connection drops. As in Phase 1: until Node A sees the connection closed, the flow chain runs on and may commit without the client ever getting the response. Once Node A sees it, the callout ends and tx-123 rolls back; a joined callback already in progress finishes, and its writes roll back with the transaction.

ISSUE: Same as Phase 1 -- when a commit lands, client retries create duplicates. **Requires idempotency keys.**

---

#### Phase 4: t12--t14 (SM complete, commit, respond)

**L5 partitions at COMMIT (Node A <-> PG):**

The most dangerous moment. Node A sends COMMIT to PG. Three outcomes:

1. **COMMIT succeeds, ACK lost:** PG committed. Node A does not know. pgx returns error. Node A assumes failure, tells client error. But data IS committed.
2. **COMMIT never reaches PG:** PG never committed. Transaction is rolled back by PG when it sees the connection dead, at the latest once `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` elapses (§3.4). Node A tells client error. Correct.
3. **Partition before COMMIT sent:** Node A detects dead connection, rolls back locally, tells client error. Correct.

ISSUE: Case 1 is the classic **commit ambiguity**. Node A cannot distinguish cases 1 and 2. **Requires a commit marker/confirmation mechanism** (see [§12](#12-known-gaps)).

**L1 partitions at response (Node A <-> Client):**

Transaction committed successfully. HTTP response cannot reach client. Client retries, may create duplicate.

ISSUE: Committed but client does not know. **Idempotency key** would detect the retry and return the original result.

---

#### L7 partition analysis (dispatch forward: Node A <-> Node B)

**The connection cannot be opened:** no try is used. Node A asks the next peer advertising the tag, or waits out the patience and fails with `NO_COMPUTE_MEMBER_FOR_TAG`.

**The hand-over was sent and the answer never arrives, or arrives unreadable:** one try is counted. For a repeat-safe callout Node A carries on with the tries left; otherwise the operation fails with `DISPATCH_FORWARD_FAILED` and the transaction rolls back. Node B's compute member may still be working, and Node B's own local procedure may still be making further tries: those members' callbacks are refused from the moment Node A raises the fencing number or ends the callout (§3.8), and the result Node B eventually produces is discarded — nobody is listening.

SAFE: every case ends in a rollback, or in a further try of a callout declared safe to repeat, with the earlier compute member fenced. No data corruption is possible because the answer must reach Node A before the entity is updated.

---

#### Phase 5: `COMMIT_BEFORE_DISPATCH` segment-boundary partition

This phase covers the partition windows the segmented cascade described in §4.4 (variant) opens. The boundary sits at `TX_pre.Commit` (entity durable in pre-callout state). With `startNewTxOnDispatch: false`, `TX_post` begins after the dispatch returns; with `true`, before the dispatch.

**L5 partitions (Node A <-> PG) between segments:**

`TX_pre` already committed. With `startNewTxOnDispatch: false` the dispatch is in-flight outside any transaction, and PG holds no resources for this cascade; if L5 partitions during the dispatch window, the engine cannot open `TX_post` when the processor returns: `Begin()` fails. With `true`, `TX_post` is open during the dispatch, and its next statement fails. Either way Node A surfaces `5xx`, the cascade halts, and the entity is durable in the pre-callout state.

ISSUE: The processor may already have produced external side effects (created a TeamCity build, charged a payment, sent a notification). The engine does not roll those back — it cannot, the segment boundary is durable. Recovery is the client re-issuing the request, with the processor expected to be idempotent or detect prior completion via an external resource ID. **Stranded entity in pre-callout state with persistent external side effects.** Mitigation: workflow-author idempotency design (`docs/CONSISTENCY.md` §10, `cmd/cyoda/help/content/workflows.md`).

**Home-node crash between `TX_pre.Commit` and `TX_post.Commit`:**

PG already committed `TX_pre` (the entity is durable in pre-callout state). The home node crashes. PG drops `TX_post`'s connection, if one is open, and rolls `TX_post` back. The in-flight orchestration (the dispatch wait, the segment-pinning to that node) is lost. With `startNewTxOnDispatch: true`, the compute member holds `TX_post`'s pass: its callbacks through another node receive `503 TRANSACTION_NODE_UNAVAILABLE`.

ISSUE: Same shape as the L5 case above — entity durable in pre-callout state, external side effects may have fired, no engine-side reaper. The client re-issues the request to any node, which re-fires the cascade from the beginning. Same idempotency requirement.

**L1 partitions (Client <-> Node A) between segments:**

`TX_pre` committed. Node A is dispatching. Client connection drops; Node A's cascade is autonomous and continues — `TX_post` opens, applies the result, commits. Cascade may complete fully durable while the client never sees the response.

Same as Phase 1/3: client retries create duplicates without idempotency keys. Additionally, here the retry restarts the cascade from the beginning, so the dispatched processor fires twice. The processor must be idempotent.

**L2 partitions (Compute <-> its node) between segments:**

The dispatch is in-flight. The gRPC stream breaks, or the answer limit passes: the try is `NoAnswer`. A processor declared `idempotent` is given to another compute member, as in Phase 2. Otherwise the callout fails: with `startNewTxOnDispatch: false`, `TX_post` is never opened; with `true`, the open `TX_post` is rolled back. Cascade halts; entity durable in pre-callout state.

Same shape as L5 + home-node-crash above: stranded entity, possible external side effects, application-driven retry with idempotency.

**Summary:** segment-boundary partitions never violate atomicity within a single segment, but they break **cascade atomicity** — earlier segments are durable, later ones are not. This is the mode's defining trade-off and is documented as a property of `COMMIT_BEFORE_DISPATCH` (`docs/CONSISTENCY.md` §4 transactional umbrella; `docs/CONCURRENCY.md` §6 cluster routing).

---

#### Findings Summary

| Category | Finding | Needed Mechanism |
|----------|---------|-----------------|
| **Consistency** | All partition scenarios lead to rollback or clean commit, except a `COMMIT_BEFORE_DISPATCH` cascade, whose committed segments stay durable (Phase 5). No split-brain possible because `pgx.Tx` is single-owner. PG `REPEATABLE READ` + commit-time read-set validation (SI+FCW, see §3.7) catches conflicting concurrent writes. | None (inherently safe) |
| **Duplicate operations** | Client <-> Node A partition at any point can cause the client to retry, creating a second transaction for the same intent. Both may commit without conflicting. | Idempotency keys |
| **Commit ambiguity** | L5 partition at COMMIT time: Node A cannot tell if PG committed or not. | Commit marker (write marker row before COMMIT; check on reconnect) |
| **Timeout / liveness** | One try to a dead compute member is bounded by the callout's answer limit, and the callout as a whole by its deadline — tries × answer limit + the patience + the hand-over allowance, plus the ready budget and the pauses when an endpoint matches, fixed when it starts and 155 s (176.75 s) at the defaults (§4.3). Behind that sits `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT`: the connection is idle inside its transaction for the whole callout, not running a statement, so the statement ceiling does not apply (§3.4). No server-side deadline bounds an inbound request. A client may set one with `transactionTimeoutMillis` on the entity write routes: it bounds the request up to the commit, callouts included, and answers `408 TRANSACTION_TIMEOUT`. A COMMIT in flight is not interrupted (it runs on a 30 s budget of its own), and the deadline does not apply past a `COMMIT_BEFORE_DISPATCH` boundary. | None (no server-imposed request deadline, by design) |
| **Resource exhaustion** | A transaction holds one PG connection for its lifetime; the idle-in-transaction ceiling caps each idle stretch inside it and the statement ceiling each statement. On a saturated pool an operation that opens a transaction waits at most `CYODA_POSTGRES_ACQUIRE_TIMEOUT` (default 10s) for a connection, then fails with `503 STORAGE_UNAVAILABLE` (§3.4). A statement outside a transaction waits for a free connection instead. | Covered by the DB-side ceilings |
| **Observability** | No cluster-wide view of open transactions, their owners, or their age. Per-node transaction counts and durations are exported as `cyoda.tx.active` / `cyoda.tx.duration` when OTel is enabled (§11); PostgreSQL's `pg_stat_activity` is the cross-node view. | Cluster-wide transaction registry |

### 4.6 Async Search Execution

**`AsyncSearchStore` SPI** (`cyoda-go-spi/search_store.go`):

```go
type AsyncSearchStore interface {
    CreateJob(ctx, job *SearchJob) error
    GetJob(ctx, jobID string) (*SearchJob, error)
    UpdateJobStatus(ctx, jobID string, epoch int64, status string,
        resultCount int, errMsg string, finishTime time.Time, calcTimeMs int64) error
    SaveResults(ctx, jobID string, epoch int64, entityIDs iter.Seq[string]) error
    GetResultIDs(ctx, jobID string, offset, limit int) (entityIDs []string, total int, err error)
    DeleteJob(ctx, jobID string) error
    Cancel(ctx, jobID string, finishTime time.Time) error
    ReapExpired(ctx, ttl time.Duration) (int, error)
    Heartbeat(ctx, jobID string, epoch int64) error
    ClaimStale(ctx, staleAfter time.Duration, limit int) ([]*SearchJob, error)
    ClearResults(ctx, jobID string, epoch int64) error
    Release(ctx, jobID string, epoch int64) error
}
```

`SearchJob` additionally carries `HeartbeatTime *time.Time` (the last
liveness stamp, from the store's physical clock; `CreateJob` stamps it, so it
is never `nil` on a stored job, and `ClaimStale` measures staleness from it
alone) and `Epoch int64` (the claim/attempt counter —
`CreateJob` always persists `1`; `ClaimStale` increments it on every
successful claim).

**Streamed result save.** `SaveResults` streams entity IDs into the job's
persisted result set as the scan runs. Save order is preserved
as `GetResultIDs` page order. Implementations batch internally as they see
fit (sqlite chunks into short write transactions so its single-writer lock
is never held for the job's lifetime; postgres uses chunked `CopyFrom`), but
the result sequence position increases strictly across chunks. A `nil`
return from `SaveResults` means everything yielded was durably stored — it
is not a statement about job success, which is recorded separately via
`UpdateJobStatus` after the engine consults the producer's error state.

**Terminal statuses are write-once.** `SUCCESSFUL`, `FAILED`, and
`CANCELLED` refuse every executor-side write — `UpdateJobStatus`,
`Heartbeat`, `SaveResults`, `ClearResults` and `Release` — with the sentinel
`spi.ErrAlreadyTerminal`. `Cancel` is the sole idempotent-nil exception. This closes a zombie-executor race: without
it, an executor that stalls past the stale bound, gets reaped by another
node's claim, and then recovers could overwrite a `FAILED` job with
`SUCCESSFUL`.

**Failure reason.** A `FAILED` job's `errMsg` (`SearchJob.Error`) reaches the
client: the status read serves it as `failureReason` on HTTP
(`AsyncSearchStatusDto`) and as `status.failureReason` on the gRPC
`SnapshotGetStatusRequest` answer, as recorded, for every store, and serves
no reason for any other status. Every recorded reason passes one funnel
(`internal/domain/search.jobReason`), which writes only client-safe text and
logs each failure once, with the job id. An engine error is recorded as it
is: a failure the request caused records its client error's own message,
code first. A storage outage, a lost write race or a lost shard records its
own code (for example `STORAGE_UNAVAILABLE: …`), its cause in the log. Any
other failure records `SERVER_ERROR: internal error [ticket: <uuid>]`, its
message and detail logged under the ticket; a recovered panic and an
undecodable job are recorded the same way. Two fixed texts name a known
cause: the attempt cap and the async search ceiling, which a store reports
by wrapping `spi.ErrSearchCeilingExceeded` and which names no backend's
setting.

**A store that runs its own jobs.** A `SelfExecutingSearchStore` runs a job
itself, across shards of its own, and persists its results; the engine runs
no executor for it and the reclaim sweep skips it. The engine's rules still
hold for its jobs, through the `spi.AsyncSearchRunner` the engine gives the
store factory (`spi.WithAsyncSearchRunner`). The runner
(`internal/domain/search.AsyncSearchRunner`) is built before the factory and
bound to the caching store factory and the health latch before the factory's
`Start`. Each shard calls `PrepareJob` with the job's tenant, model and stored
condition and options. `PrepareJob` reads that tenant's model under a system
context for the tenant, and runs the core the engine's executor runs
(`prepareAsyncScan`): the condition held to the current model with one
refresh, translated, and the stored order. It returns the filter, its
prepared form and the order. The store re-checks every candidate row with the
prepared filter and orders by the returned specs. It records every failure's
reason from `FailureReason`, which passes the funnel above. There an engine
error is recorded as it is; the store's own conditions are recognised only by
SPI sentinels (`ErrSearchCeilingExceeded`, `ErrSearchResultLimitExceeded`,
`ErrStorageUnavailable`, and `ErrRecoveredPanic`, which trips the health
latch); anything else is a ticketed server error, so no plugin text reaches a
reason. A job's reason is the one of its failed shard with the lowest
shard id. A cancelled job or a revoked shard records no failure.

**Orphan handling: heartbeat, claim, and epoch fencing.** The owning node
heartbeats a running job on `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL`, starting
the moment it is submitted (including while queued, not only while
scanning) — on a dedicated per-job ticker goroutine, independent of scan
progress, so a long non-yielding scan stretch can never starve the
heartbeat and let the reaper seize a healthy job. A background reaper
(`internal/domain/search.SearchService.ReclaimStaleJobs`) claims any
`RUNNING` job that is either stale (heartbeat silent for
`CYODA_SEARCH_JOB_STALE_AFTER`) or `released` via `ClaimStale` — which
atomically bumps the job's `Epoch` so concurrent claimers obtain disjoint
jobs — starts the job's heartbeat, clears the prior epoch's partial results
(`ClearResults`) on the worker under that heartbeat, and re-executes the job
on this node at the claimed epoch, as-at its
originally stored `PointInTime`, so a crashed node's async job completes
`SUCCESSFUL` on a live node rather than staying `RUNNING` forever or being
failed outright. Every executor-side write (`Heartbeat`, `ClearResults`,
`SaveResults`, `Release`, the terminal `UpdateJobStatus`) carries the epoch
the executor was started or claimed with; a store refuses a write whose epoch
does not match the job's current epoch with `spi.ErrStaleClaim`, so a deposed
executor that later recovers cannot corrupt a result set another node has
since taken over — a late `ClearResults` from it deletes nothing.

Neither the heartbeat nor the claim loop waits on a statement that shares the
store's main pool with entity transactions. PostgreSQL runs `Heartbeat` and
`ClaimStale` on its scheduler pool, apart from the main pool.
The heartbeat sends only the fenced `Heartbeat` stamp, whose refusal also
carries a cancel from any node (the job is terminal). Only such a fencing
refusal — the job is terminal, claimed at a newer epoch, or gone — ends the
job. Any other heartbeat error is a missed tick: the job keeps running, its
later writes are still epoch-fenced, and if the stamps keep failing another
node claims it once it goes stale. The claim loop claims,
then starts every job it will run — heartbeat and enqueue — and sends no
main-pool statement. Three kinds of statement do wait on the main pool, and
none of them on the claim loop's goroutine:

- A re-run job's `ClearResults`, and the fenced `Release` when that clear
  fails, run on its worker. The clear runs under the job's heartbeat.
- The writes a sweep owes jobs it claimed but will not run — the attempt-cap
  `FAILED` write, the `FAILED` write for an undecodable job, and the
  queue-full `Release` — go to the second pass. This is one goroutine per
  node. A sweep that finds it in flight hands its writes over and returns.
  Every one of these writes is fenced by the claimed epoch. So a write that
  is never sent, because the node stops, or that fails, loses nothing: the
  job stays `RUNNING`, goes stale, and is claimed again.
- The snapshot-TTL `ReapExpired` runs on a goroutine of its own.

Re-execution is bounded: `SearchJob.StaleClaims` counts only staleness
claims (never a graceful `Release`), and once it reaches
`CYODA_SEARCH_JOB_MAX_ATTEMPTS` (default 3 — the initial run plus two
retries) the reaper fails the job instead of reclaiming it again, with the
failure reason `search abandoned: executor lost repeatedly`. A repeatedly
crash-looping executor therefore cannot re-execute a job forever, and a
healthy handoff chain (release, not staleness) never advances a job toward
that cap. The reclaim sweep runs on `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL`'s
ticker — finer than the snapshot-TTL cadence — plus once at process
startup, so a node that restarts picks up anything left `released` or gone
stale before its first ticker fire, rather than waiting a full interval.
`ClaimStale` and `ReapExpired` are cross-tenant, called with a tenant-less
context (as are `ScheduledTaskStore.ClaimDue` and the scheduler's owner
methods); the reaper's follow-up
writes reconstruct a per-job tenant context from the claimed job's own
`TenantID`. A claim the node cannot honour — no room in its worker pool's
queue, or a `ClearResults` failure — releases the job again (uncounted
against the attempt cap) rather than running over unknown residue. A refused
clear leaves the job to its current owner. A claim never silently drops the
job on the floor.

**Bounded worker pool.** `POST /api/search/async/{entityName}/{modelVersion}`
submits to a fixed-size worker pool (`internal/domain/search.WorkerPool`).
`CYODA_SEARCH_ASYNC_WORKERS`
(default 8) sizes the pool; `CYODA_SEARCH_ASYNC_QUEUE` (default 256) sizes
its submit queue. The default worker count is a documented number, not a
computed one — the engine cannot read the postgres plugin's own connection
budget through the SPI — sized so that 8 workers, each holding a scan
connection for the run's duration plus a save connection per chunk, stay
within the default 25-connection pool. Once both the running workers and
the queue are exhausted, submission fails fast with a retryable
**503 `SEARCH_QUEUE_FULL`** instead of queuing indefinitely.

**Per-tenant share.** The pool is per node and shared by all tenants, so a
single tenant submitting long scans could otherwise occupy every worker and
fill the queue, denying async search to every other tenant on that node.
`CYODA_SEARCH_ASYNC_MAX_PER_TENANT` (default 8, matching the worker count)
caps how many jobs one tenant may hold in flight — queued and running
together — and rejects the excess with the same retryable
**503 `SEARCH_QUEUE_FULL`**. `0` disables the cap. At the default a single
tenant can still saturate the running set, but its queue occupancy is bounded,
so the remaining queue capacity always belongs to other tenants.

**Cancellation and shutdown.** `CancelAsync` records `CANCELLED` in the store
(`Cancel(ctx, jobID, finishTime)`, idempotent on a job that has already
ended), then reads the job: only if its status is `CANCELLED` is the cancel
reported and the job cancelled in-process through `SearchService`'s per-job
registry, if this node runs or queues it. A job that ended first, or while the
cancel was landing, is refused with `SEARCH_JOB_ALREADY_TERMINAL` on both
doors.
On any other node the job's next heartbeat is refused as terminal, which ends
it. Node shutdown (`App.Shutdown`)
drains the worker pool up to a bounded budget, giving in-flight jobs a
chance to finish normally, then calls `ReleaseRegisteredJobs` for whatever
is still registered: each is cancelled in-process and `Release`d
(epoch-fenced) in the store — **released for reclaim, not failed**. A peer,
or this same node on its own restart-time startup sweep, claims and
re-executes it promptly rather than waiting for the stale-heartbeat
timeout, so a graceful shutdown or rolling restart hands work off within
one `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL` to a node with free capacity — a `Release` never counts
against `SearchJob.StaleClaims`, so a clean rolling restart chain never
pushes a job toward the attempt cap. A job whose executor is recording its
outcome is released too: `Release` keeps the epoch, so a recording that lands
afterwards still finishes it, and one that fails leaves it handed back. A job
already cancelled (on any node), finished by a node that took it over, or
taken over is not released; that end is reported once as a lost claim. A
shutdown neither leaves a job stuck `RUNNING` forever nor terminates it as
`FAILED`.

**TTL-based cleanup.** Independent of the stale-job reaper above, a
background reaper goroutine runs on `CYODA_SEARCH_REAP_INTERVAL` (default
5m) and deletes *terminal* jobs whose finish time lies more than
`CYODA_SEARCH_SNAPSHOT_TTL` (default 1h) before the store's business clock —
`DD-12`. The search service holds the TTL and runs the reap with it
(`SearchService.ReapExpiredSnapshots`), and every read of a job (status,
results, cancel) answers `SEARCH_JOB_NOT_FOUND` from the job's finish time
plus that TTL on, whether or not the reap has run. The status's
`expirationDate` is that instant. While the job runs it is a lower bound,
create time + TTL: the executor stamps the finish time before it writes the
terminal status, so now + TTL could be later than the date the job ends
with. A terminal job without a finish time fails the read. Up to the clock
skew between nodes, a client never finds a job gone before the date it was
given. The PostgreSQL implementation uses `CASCADE` on the
foreign key from `search_job_results` to `search_jobs`.

**PostgreSQL schema.** Two tables in
`plugins/postgres/migrations/`: `search_jobs` holds the job record (status,
model ref, condition, point-in-time, search options, result count, timings,
`epoch`, `heartbeat_time`, `released`, `stale_claims`) and
`search_job_results` holds the ordered entity IDs, keyed `(tenant_id, job_id, seq)`.
`released` marks a job handed back for reclaim by a graceful shutdown
(cleared on the next claim); `stale_claims` is the attempt-cap counter —
it is bumped by a genuine staleness claim and left untouched by a
`released` claim, so `ClaimStale` can tell a crash-recovery attempt from a
routine handoff. Both are tenant-scoped — `search_jobs` has the composite
primary key `(tenant_id, id)` and `search_job_results` carries `tenant_id`
with a composite foreign key back to it, `ON DELETE CASCADE` — and both
carry row-level security policies, which take no effect: row-level
security is not supported (§10.2), and each statement's `tenant_id`
predicate is the isolation.

**Design principles (DD-10, DD-11, DD-12):** results tables store entity
IDs only, never entity data (re-read from the entity store as at the job's
`pointInTime`, so every page answers for the same instant); `pointInTime` is always
populated on `SearchJob`, defaulting to the consistency time at submission
(§4.7), so repeated reads at the same point in time are deterministic; TTL-based cleanup is implemented
uniformly by every plugin.

### 4.7 Paged Entity Listing and History Reads

**Paged listing.** `GET /entity/{entityName}/{modelVersion}` is served by
`spi.EntityStore.GetPage(ctx, modelRef, limit, offset, asAt)`, which pages
at the store, with `limit` = `pageSize` and `offset` = `pageNumber` ×
`pageSize`; a `pageSize` of 0 answers an empty page without a store call. Order is the
engine's own canonical entity-ID order: one total, stable, deterministic
order each backend uses consistently everywhere it orders by ID (`GetPage`,
the tie-break under a user-field `OrderBy`, and an explicit entity-ID
`OrderBy`) — but **not** guaranteed identical across engines (memory,
sqlite, postgres all order byte-wise ascending as their native behaviour;
see each plugin's "Canonical entity-ID order" section in `docs/plugins/`).
Reachable inside a joined transaction via compute-node callbacks: with
`asAt` nil, the page overlays the transaction's own write-set on top of the
committed view and every returned entity is unconditionally recorded into
the transaction's read-set (the page, not the model). With `asAt` set,
the read is committed-only, ignoring any ambient transaction. Postgres
backs this with the `idx_entities_model_entity_id` index on
`(tenant_id, model_name, model_version, entity_id COLLATE "C")`, which covers
every entity of a model, live or deleted, in byte-wise order, so that a page,
now or at an instant, can walk it and stop at the page's end. sqlite walks an
index on the same columns, `idx_entities_model_id`, the same way.

**Model-wide reads at an instant (PostgreSQL).** Count, count by state,
grouped statistics, search, async search and the selection of a conditional
delete read two disjoint parts in one statement: the entities unchanged since
the instant, from `entities`, and those changed since, whose version at the
instant is found through the period table `entity_periods` or, on a database
installed without it, by one probe of `entity_versions` per entity. The
installation mode is `CYODA_POSTGRES_ENTITY_PERIODS`; it is fixed when the
schema is created or upgraded, and a node whose setting differs from the
database does not start. Every read gives the same result in both modes. See
[ADR 0006](adr/0006-postgres-point-in-time-reads.md) and
`docs/plugins/POSTGRES.md`.

**Model-wide reads at an instant (SQLite).** The same reads, and every read of
a model inside a transaction (at the transaction's snapshot), read the same
two parts. The entities changed since the instant are found through
`idx_entities_model_changed`, and the version of each by one index lookup in
`entity_versions`. See [ADR 0007](adr/0007-sqlite-point-in-time-reads.md) and
`docs/plugins/SQLITE.md`.

**History reads.** Two purpose-built reads serve history:

- `GetVersionByTransaction(ctx, entityID, txID)` returns the version an
  entity acquired under a given transaction — a transaction records at
  most one version of each entity, the last write's — backing
  `GET /entity/{entityId}?transactionId=`. It reads committed versions
  only, also inside a transaction, `txID` itself included. A DELETED
  tombstone never matches (it carries no entity payload); an empty `txID`
  never matches a stored-empty transaction ID and returns `ErrNotFound`.
- `GetVersionMetadata(ctx, entityID, opts)` returns metadata only (no
  entity payload) for one entity's version history, newest first, ties
  broken by version number descending — backing
  `GET /entity/{entityId}/changes` and the audit-event search's window. It
  reads committed data only, inside a transaction too, on every backend.
  `opts.Limit == 0` means "all", a deliberate divergence from `GetPage`'s
  `limit >= 1` requirement: this read is bounded by one entity's own
  history, never a model-wide scan. `Deleted` is canonical (derived from
  change type), and it is what `HasEntity` in the wire response derives from
  (`!Deleted`), so a tombstone's `hasEntity` reads uniformly across
  backends.

Both reads push their filtering into the store where possible: postgres and
sqlite match `GetVersionByTransaction` in SQL over the entity's own
versions; memory maintains a per-entity transaction index.

**Consistency time.** `spi.TransactionManager.ConsistencyTime` returns, for
the caller's tenant, an instant `C` such that every save confirmed before the
call is stamped at or before `C`, a read at or before `C` is final, and no
`C` is below an earlier one on any node (contract: `docs/CONSISTENCY.md`
§1a). `internal/domain/consistency` wraps it as `Fence(t)` and `Fresh()`:
every point-in-time read calls `Fence`, which passes `t <= C` and otherwise
refuses with `400 POINT_IN_TIME_AFTER_CONSISTENCY_TIME`; async submit without
a `pointInTime` calls `Fresh` and records the result on the job. A tenant's
highest `C` seen is cached per node, and concurrent callers share at most two
store calls in flight, so a commit held in its commit phase cannot drain the
connection pool; a store call that cannot certify `C` in its budget answers
`503 CONSISTENCY_TIME_UNAVAILABLE`. Other reads without a `pointInTime` read the
current state and do not involve `C`. `GET /entity/consistency-time` and
`EntityConsistencyTimeGetRequest` expose `C` over HTTP and gRPC.

### 4.8 Scheduled Transitions

A scheduled transition is stored as a task in `ScheduledTaskStore`
(`cyoda-go-spi`), whose `SchedulerActivity` reports, across all tenants, the
earliest due time of any `WAITING` task and whether any task is `RUNNING`. `internal/scheduler` runs one claim loop per node, with a
heartbeat goroutine and a watchdog. No node assigns work to another: every node
claims due tasks and runs them itself, so the node that decides is the node that
runs, and no node reads a cluster view to schedule.

**Terms.** Every write that arms a task draws a new random *arm token* and
starts a new *life*. Every claim draws a new random *claim token*. The *owner* is
the node incarnation — a UUID drawn when the process starts — that holds the
claim. A *fenced* store call is accepted only if the task's current arm token and
claim token are the ones given; otherwise it returns `spi.ErrStaleClaim`.

**Claiming.** Every `CYODA_SCHEDULER_SCAN_INTERVAL` the loop calls
`ClaimDue` with a limit of `CYODA_SCHEDULER_MAX_RUNS` minus the runs in
progress and a per-tenant limit of `CYODA_SCHEDULER_MAX_RUNS_PER_TENANT`; it
also claims at once when a run frees a slot after a claim that filled every
slot. It claims only while its last heartbeat succeeded in time, and never once
the node is latched, by any recovery site (§3.4), or has begun to drain. A
claimable task is `WAITING` and due, or — only once the node's own heartbeats
have run without a gap for `STALE_AFTER` — `RUNNING` under an owner whose
liveness record is missing or older than `STALE_AFTER` by the store clock (a
*lost owner*; `lostOwners` goes up by one). One task per entity is `RUNNING` at
a time. The per-tenant limit is per node: across a cluster a tenant holds up
to that many runs on each node. A claim never reads a tenant's backlog:
every store reads, per tenant, only the earliest claimable task of each of its
first *n* entities, *n* being the most turns the claim can give that tenant,
and chooses from those exactly what it would choose from every due task. Its
work grows with the number of tenants with a due task (or, for a lost-owner
claim, a `RUNNING` task), with *n*, with the `RUNNING` tasks, with the busy
rows and blocked entities it passes over on the way to each tenant's *n*-th
candidate, and with the later due tasks of the entities already met on that
way — at most *n* times the tasks one entity can hold, which is one per
scheduled transition of its current state — plus one index probe per tenant
that has any `WAITING` task. It never grows with the number of a tenant's due
entities. Each tick also calls `GiveBackIdle`, which returns to `WAITING`,
uncounted, any task this owner holds without a live run. Once a minute, while
its heartbeats succeed, the loop also removes the liveness records of owners
silent for 10 × `STALE_AFTER` that no `RUNNING` task references, and the marks
of ended lives.

**Before the run** the engine checks the claimed record. A mark (below), a
partial commit, or `CYODA_SCHEDULER_MAX_LOST_OWNERS` lost owners end the task
`FAILED`. With `timeoutMs` set, a first attempt past `scheduledTime +
timeoutMs` is expired and removed; a later attempt more than
`CYODA_SCHEDULER_RETRY_DELAY` past it ends `FAILED`.

**Platform clock.** Scheduled due times are business time. A platform clock move forward steps through the due times of the `WAITING` tasks (`SchedulerActivity`), waiting for none to be due or running before each step, so each scheduled transition fires at its own due time. The scheduler's owner liveness (heartbeats, stale-after, sweeps) stays on the store's physical clock (§3.9).

**Fencing.** A run re-reads its task at the start of every segment and ends
`superseded` if the life or the claim changed. Every commit of a run writes the
task row — the final removal or re-arm, or `StampSegment` before a
`COMMIT_BEFORE_DISPATCH` segment commit — and task rows are under
first-committer-wins on every backend (C1). A commit whose task was reclaimed,
re-armed or removed since it began therefore fails with `spi.ErrConflict`. No
claim check is needed inside the entity transaction. A segment committed after
the fired transition changed the state stamps the task as a partial commit; a
run that stops after one ends `FAILED` (`STOPPED_AFTER_PARTIAL_COMMIT`). A
compute member's callback that joins the run's transaction is not the run: it
is neither marked nor cancelled as the run, and a `COMMIT_BEFORE_DISPATCH`
processor it reaches is refused (§3.4, §3.8).

**Liveness and the watchdog.** `Heartbeat` upserts the owner's liveness record,
stamped by the store clock, every `CYODA_SCHEDULER_HEARTBEAT_INTERVAL`. The
watchdog arms a timer at `W = STALE_AFTER − CommitBudget (30 s) − 10 s slack`
from the moment before each successful heartbeat acquired its connection; a
heartbeat that returns after `W` counts as failed. When the timer fires the node
cancels every run and claims nothing until a heartbeat succeeds. Every commit of
a run checks that cancellation first, and a commit under way holds its task-row
lock, which a claim skips (C6); so no other node can reclaim a task while its
owner still commits. `STALE_AFTER ≥ CommitBudget (30 s) + 10 s slack + 10 s heartbeat budget
+ 3 × HEARTBEAT_INTERVAL`, that is `50 s + 3 × HEARTBEAT_INTERVAL`, keeps one
slow or failed heartbeat from self-cancelling. A node that heartbeats keeps its
tasks even when a run hangs; liveness is not progress. A latched node keeps
heartbeating unless the heartbeat itself panicked; a panic in the claim loop,
the heartbeat or the watchdog latches the node and cancels every run in
progress, and once the heartbeat has stopped other nodes reclaim its tasks
after `STALE_AFTER`.

**The unsafe mark.** Before every dispatch of a processor whose
`config.idempotent` is not true, the engine calls `MarkUnsafe`, which never
joins the run's transaction and so survives its rollback. The run also keeps in
memory whether unsafe work may have reached a compute member; only the callout
layer's no-hand-off proof (`contract.NoHandOffProof`) clears it. If the run does
not commit and unsafe work may have reached a member, or a later claim finds
the mark, the task ends `FAILED` (`UNSAFE_WORK_NOT_COMPLETED`). When
`MarkUnsafe` answers `spi.ErrTaskBusy` — another open transaction has written
the task row — the processor is not dispatched and the run is a safe failure,
recorded as `CONFLICT: the task is being written by another transaction`.
Criteria and functions are repeat-safe by rule and are not marked.

**Outcomes.** A committed run removes its task (fired, declined, expired,
cancelled) or re-arms it. Otherwise the scheduler records the outcome with a
fenced write on `context.WithoutCancel`, retried with backoff until it is
accepted or refused, or until shutdown stops waiting: `RecordAttempt` for a safe
failure (back to `WAITING`, next attempt after `RETRY_DELAY × 2^(attempts−1)`,
capped by `RETRY_DELAY_MAX` and the deadline; past the deadline the task ends
`FAILED` instead), or `Fail` with its reason and the `SCHEDULED_TRANSITION_FAIL`
audit event in one transaction. A run the shutdown drain cancels is recorded as
an uncounted attempt, due at once. The five `FAILED` reasons are
`UNSAFE_WORK_NOT_COMPLETED`, `OWNER_LOST_REPEATEDLY`,
`EXPIRED_AFTER_FAILED_ATTEMPTS`, `RUN_PANICKED` and
`STOPPED_AFTER_PARTIAL_COMMIT`. A `FAILED` task is kept, is never claimed, and
never moves the entity. A deterministic store rejection (`spi.ErrStoreRejected`)
of an outcome write latches the node without cancelling its other runs, and the
task stays `RUNNING` under this owner; every other error is retried. A run that
panics latches the node, cancels every run in progress, is never given back,
and ends `FAILED` (`RUN_PANICKED`). A panic while recording a run's outcome
latches the node the same way but records nothing. In that case, and when the
`RUN_PANICKED` record has not landed before the process exits, the task stays
`RUNNING` under this owner; another node reclaims it after `STALE_AFTER` as a
lost owner, and `MAX_LOST_OWNERS` bounds any repeat. `lastError` is visible to
tenant users (`GET /scheduled-tasks`) and passes an allow-list; anything outside
it is recorded as `internal error [ticket: …]`.

**Entity writes.** `ReconcileForEntity` arms the new arm set, each task as a new
life, and removes every other task of the entity in the write's transaction.
Entity deletes remove the entity's tasks in the same transaction; a workflow
import removes the model's tasks that no workflow schedules, after saving the
workflows. A client write that conflicts with the scheduler on a task row gets
a retryable `409`; a delete or an import that owns its transaction retries on
the server first, up to three more times. As in any transition, a processor of
a run changes the fired entity only through the data it returns, and never
writes it, with or without the transaction token (`cyoda help workflows`,
PROCESSORS, *Design rule*).

**Shutdown.** The node is `DRAINING` (§4.1) from the signal on, so `/readyz`
fails at once. Before the servers drain the scheduler stops claiming, waits
`CYODA_SCHEDULER_SHUTDOWN_DRAIN`, cancels the runs still going except one whose
unsafe callout is in flight, waits for outcomes, gives back what ended without
one, stops the heartbeat and, when no run still holds a claim, retires the
owner. From the signal on, no run starts a new unsafe dispatch. When a server
fails, the same sequence runs after the servers stop. The chart's
`terminationGracePeriodSeconds` (400) covers the worst case at the defaults,
with a list of endpoints and with gRPC on the HTTP port. See SHUTDOWN TIMING in
`cmd/cyoda/help/content/run.md` for the bound.

**Storage clauses** every backend meets: C1 first-committer-wins on task rows;
C2 a joining read sees the transaction's staged writes; C3 a mark and a claim
of one task serialise; C4 heartbeats and claims have connections entity
transactions cannot starve; C5 refusals are recognisable (`ErrConflict`,
`ErrStaleClaim`); C6 a task row written by an open transaction is not
claimable, and `MarkUnsafe` answers `ErrTaskBusy` for it. The `ScheduledTasks`
suite of `spitest` pins C1–C3, C5 and C6; the PostgreSQL plugin's tests pin C4.
PostgreSQL meets C1 and C6 through `REPEATABLE READ` and row locks, serialises
claimers per entity with a transaction-scoped advisory lock, and meets C4
through its scheduler pool (`CYODA_POSTGRES_SCHEDULER_CONNS`, shared with the
async-search heartbeat and claim of §4.6) and one more connection for the
heartbeat; memory and SQLite meet C1 and C6 through task-row keys in their
commit-time conflict check. Memory and SQLite serve a single node — memory
holds its state in the process, and SQLite holds an exclusive lock on a
`.lock` file beside its database — so their claims never meet another node's. SQLite keeps marks and owner
liveness in the database file: a restart with a mark set ends the task
`FAILED`, and it is never run again.
[docs/plugins/POSTGRES.md](plugins/POSTGRES.md) has the claim's statements.

The Cloud-facing contract is `docs/cloud-parity/scheduled-transitions.md`.

---

## 5. Workflow Engine

The workflow engine (`internal/domain/workflow/Engine`) implements a finite state machine (FSM) model for entity lifecycle management.

### 5.1 FSM Model

A `WorkflowDefinition` contains:
- **States:** Named states (e.g., `NEW`, `PROCESSING`, `DONE`), each carrying its outgoing transitions.
- **Transitions:** Named edges between states. `Manual: bool` (true means the
  edge fires only when a request names it), `Disabled: bool` (true removes the edge) and
  `Schedule: *TransitionSchedule` (non-nil means the edge fires on a timer, not
  on state entry). A transition is *automatic* when all three are absent —
  `!Manual && !Disabled && Schedule == nil` — and automatic transitions fire on
  state entry when their criterion matches. Each transition also carries:
  - `criterion`: An optional condition (predicate or function) that must be satisfied.
  - `processors`: Ordered list of processors executed when the transition fires.
- **Initial state:** The starting state for new entities.
- **Criterion:** Optional workflow-level criterion for workflow selection.

### 5.2 Execution Modes

Entry points into the engine, each taking a `context.Context` first. The first three return an `*EngineResult`:

1. **`Execute(ctx, entity)`** -- Entity creation. Selects the matching workflow, sets the initial state, cascades automated transitions.
2. **`ManualTransition(ctx, entity, transitionName, ifMatch)`** -- Fires a named transition on an existing entity, then cascades.
3. **`Loopback(ctx, entity, ifMatch)`** -- Re-evaluates automated transitions from the current state without firing a specific transition. Used for an update that names no transition.
4. **`FireScheduledTransition(ctx, task, maxLostOwners, retryDelay)`** -- Runs one claimed scheduled task (§4.8). Returns a `RunReport` rather than an `*EngineResult`: the caller is the scheduler, which records the outcome.

`ifMatch` is the caller's optimistic-concurrency precondition; a zero `IfMatch` means no precondition.

`GetAvailableTransitions` / `GetAvailableTransitionsForEntity` are read-only queries over the same model.

### 5.3 Cascade Logic

After any transition fires, the engine cascades: it scans the automatic transitions from the new state and fires the first whose criterion matches, then repeats from the resulting state. This continues until no automatic transition matches or a safety limit is hit.

**Loop protection:**

- `maxStateVisits` (default 10, configurable via `CYODA_MAX_STATE_VISITS`): Per-state visit counter. If the entity visits the same state more than `maxStateVisits` times during a single engine invocation, the limit is hit.
- `maxCascadeDepth` (absolute limit: 100): Total cascade steps across all states. Prevents runaway chains.

When either limit is hit, the engine records `CANCEL` and the operation fails with `400 WORKFLOW_FAILED`; nothing of it commits beyond a `COMMIT_BEFORE_DISPATCH` segment that already committed.

### 5.4 Processor Execution

Processors are dispatched via the `ExternalProcessingService` internal contract (`internal/contract`), implemented by the owner's loop, `callout.Coordinator` (see Section 4.3). Four execution modes are defined in the Cyoda model:

| Mode | Behavior |
|------|----------|
| `SYNC` | Processor executes within the current transaction. Entity data is updated in-place before the next transition. |
| `ASYNC_SAME_TX` | Executes inline in the caller's transaction, exactly as `SYNC` does. CRUD callbacks are routed back to the transaction owner. The mode name is Cyoda Cloud's; in cyoda-go the processor runs inline. |
| `ASYNC_NEW_TX` | Processor executes sequentially within a SAVEPOINT of the parent transaction. Fire-and-forget error semantics: the processor's own failure rolls back the SAVEPOINT only, the parent pipeline continues, and the failure and the member's `retryable` verdict do not reach the client; the member's warnings reach the client (gRPC `warnings`, HTTP `Cyoda-Warning` headers, §8.4). A failed callback under the processor keeps nothing, and the processor decides whether it fails (§3.8). The exception is a callback write inside the SAVEPOINT that had already lost a race: the rollback does not undo that, and the operation fails with a retryable `409 CONFLICT` (§3.8). A savepoint that cannot be created, undone or released is **not** a processor failure: the transaction is unusable, so the operation fails with a ticketed 5xx (§3.8). Entity mutations returned by the processor are discarded. Parent rollback discards all ASYNC_NEW_TX work but schema extensions. The mode name is Cyoda Cloud's; in cyoda-go the processor runs sequentially. |
| `COMMIT_BEFORE_DISPATCH` | Engine splits the cascade into two transactions around this processor. `TX_pre` flushes the pre-callout entity state and commits **before** the processor is dispatched, releasing the storage connection during the external compute window. The companion field `startNewTxOnDispatch: bool` (a sibling on the same processor object) chooses between two shapes. Without it (default `false`) the processor is dispatched with no transaction, and the engine begins `TX_post` on the same node when it returns. With `startNewTxOnDispatch: true` the engine begins `TX_post` before the dispatch and re-reads the entity there; if another transaction changed it since `TX_pre` committed, the processor is not dispatched. The processor's callbacks then join `TX_post` and may write other entities, except one whose cascade is running in the same transaction; they never write the entity the processor runs for, which a processor changes only through the data it returns. The engine applies the result in `TX_post` by `CompareAndSave` against the transaction id `TX_pre` committed. The engine then runs the remaining processors and the cascade inline and commits. A conflict after the boundary — another transaction changed the entity — answers `412 ENTITY_MODIFIED` naming the entity on every write route; a collection create or update fails whole. The entity stays durable in the pre-callout state; there is no engine-side retry and no compensation. The validator refuses `startNewTxOnDispatch: true` on any other mode. **Audit-trail placement**: `SMEventProcessingPaused` is recorded in `TX_pre` and durably committed at the segment boundary; the `SMEventStateProcessResult` of a processor that succeeds is recorded in `TX_post`, and that of a processor that fails after its boundary committed is recorded in a transaction of its own (§5.5). The mode has no event types of its own. See [docs/CONSISTENCY.md](CONSISTENCY.md) §10 for visibility caveats and idempotency requirements. |

### 5.5 Audit Trail

The engine records state machine events to `StateMachineAuditStore` throughout execution. Each event carries typed `data`: one constructor per event type (`internal/domain/workflow/audit_data.go`) builds it, and the audit writer (`internal/domain/audit/events.go`) adds the event's `eventType` to a copy on output, so the inner and outer types always agree. A field is present only when the engine knows its value. The schema of each event type's data is the member of `StateMachineEventDto` its `eventType` maps to in `api/openapi.yaml`. The constants are the SPI's, except `SMEventTransitionAborted`, which `internal/domain/workflow` declares; a spec test (`api/event_schemas_test.go`) asserts that the declared constants equal the keys of `StateMachineEventDto`'s mapping.

| Event Type | Constant | Meaning | Data fields (`?` = optional) |
|------------|----------|---------|------------------------------|
| `STATE_MACHINE_START` | `SMEventStarted` | Engine invocation begins | `state?` (absent on create) |
| `STATE_MACHINE_FINISH` | `SMEventFinished` | Engine invocation succeeded and settled; not recorded for a run that failed | `state`, `success` (always `true`), `stopReason` |
| `CANCEL` | `SMEventCancelled` | Cascade limit exceeded | `reason` |
| `FORCE_SUCCESS` | `SMEventForcedSuccess` | Loopback on a state the selected workflow does not declare | — |
| `WORKFLOW_FOUND` | `SMEventWorkflowFound` | Matching workflow selected | `workflowName`, `functions?` |
| `WORKFLOW_NOT_FOUND` | `SMEventWorkflowNotFound` | Never recorded: an entity no criterion selects runs under the default workflow | — |
| `WORKFLOW_SKIP` | `SMEventWorkflowSkipped` | Workflow criterion not matched | `workflowName`, `reason`, `functions?` |
| `TRANSITION_MAKE` | `SMEventTransitionMade` | Transition fired | `workflowName`, `transition`, `newState`, `functions?` |
| `TRANSITION_NOT_FOUND` | `SMEventTransitionNotFound` | Named transition not declared in the state, disabled, or scheduled | `workflowName`, `transition` |
| `TRANSITION_NOT_MATCH_CRITERION` | `SMEventTransitionCriterionNoMatch` | Transition criterion failed | `workflowName`, `transition`, `criterion`, `reason`, `functions?` |
| `TRANSITION_ABORTED` | `SMEventTransitionAborted` | Transition or loopback refused by the caller's `If-Match` | `reason`, `transition?` (absent on a loopback), `expectedTxId`, `actualTxId` |
| `PROCESS_NOT_MATCH_CRITERION` | `SMEventProcessCriterionNoMatch` | Never recorded: a processor has no criterion | — |
| `PAUSE_FOR_PROCESSING` | `SMEventProcessingPaused` | A transition's processor pipeline begins | `workflowName`, `transition`, `processNames` |
| `STATE_PROCESS_RESULT` | `SMEventStateProcessResult` | One processor's outcome; kept only when the transaction it is written in commits (below) | `processorName`, `executionMode`, `success`, `failReason?` (the member's own failure text) |
| `SCHEDULED_TRANSITION_ARM` | `SMEventScheduledTransitionArmed` | Scheduled transition armed on state entry | `transition`, `sourceState`, `scheduledTime` |
| `SCHEDULED_TRANSITION_FIRE` | `SMEventScheduledTransitionFired` | Scheduled transition fired at its due time; a fire records no START or FINISH | `transition`, `sourceState`, `workflowName` |
| `SCHEDULED_TRANSITION_EXPIRE` | `SMEventScheduledTransitionExpired` | Scheduled transition passed its expiry unfired | `transition`, `sourceState` |
| `SCHEDULED_TRANSITION_CANCEL` | `SMEventScheduledTransitionCancelled` | Scheduled task removed without firing: the entity left the state, the selected workflow no longer schedules the transition, or the entity has no transaction id to guard the fire | `transition`, `sourceState`, `workflowName?` (present when cancelled as the task comes due) |
| `SCHEDULED_TRANSITION_FAIL` | `SMEventScheduledTransitionFailed` | Scheduled task ended FAILED; kept, and never moves the entity | `transition`, `sourceState`, `reason`, `attempts`, `lostOwners` |

Audit events are written in the operation's transaction (or the current `COMMIT_BEFORE_DISPATCH` segment's) and are kept only when it commits; the one exception is the record of a `COMMIT_BEFORE_DISPATCH` processor that fails after its segment boundary committed (below). A failed processor's `STATE_PROCESS_RESULT` therefore survives for an `ASYNC_NEW_TX` processor whose failure the operation goes on past and whose operation commits, for a processor in a callback that joined another operation's transaction when that callback's scope is kept and that operation commits, and for a `COMMIT_BEFORE_DISPATCH` processor that fails after its boundary committed. A failed `SYNC` or `ASYNC_SAME_TX` processor fails the operation, and its record is rolled back with it. A `COMMIT_BEFORE_DISPATCH` processor whose segment boundary failed leaves no record: its record is written in `TX_pre`, which the failed operation does not commit, or whose commit outcome is in doubt. A `COMMIT_BEFORE_DISPATCH` processor that fails after its boundary committed `TX_pre` — at the dispatch, beginning `TX_post`, re-reading the entity, applying the result, or its `CompareAndSave` — has its record written in a transaction of its own (`executeCommitBeforeDispatch` reports whether the boundary committed; `Engine.recordEventInOwnTx` writes the record). That transaction is begun from the request's context values — tenant and principal — without its transaction or its cancellation; the event goes through `Engine.recordEvent`, and the transaction commits shielded, or is rolled back when nothing was recorded. It is best effort: a failure is logged at WARN, and the operation's error is unchanged. The record carries the cascade-entry transaction id, as every event of the cascade does. On a callback that joined another operation's transaction, a `COMMIT_BEFORE_DISPATCH` processor is refused before its boundary (`executeCommitBeforeDispatch`), and its record is discarded with the callback's failed write (§3.8).

No text a state-machine audit event carries holds U+0000: PostgreSQL refuses U+0000 in `jsonb` and the refused insert would abort the request's transaction, while memory and SQLite would store the event. Each such text is refused where it enters, with nothing recorded: a compute answer whose `reason` or `error` holds it is unreadable, so its callout fails as any unreadable answer does (`internal/grpc/answer.go`; a peer's relayed answer in `readAnswer`); workflow import and the collection update run `ingest.RejectUnstorable` on their raw bodies (`400 BAD_REQUEST`); and `refuseNULCallerText` refuses a transition name or If-Match value holding it at the start of `ManualTransition` and `Loopback` (`400 BAD_REQUEST`). A criterion's reason is copied into later events of the run (FINISH's stop reason, TRANSITION_MAKE's and WORKFLOW_FOUND's `functions`). Refusing each text at the entry gives every backend the same result: the request is refused, instead of PostgreSQL aborting the operation and memory and SQLite storing the event. The scheduler records `SCHEDULED_TRANSITION_FAIL` through the store directly (`scheduler.failWithAudit`); its text is the task's transition and state names, from a workflow import, and fixed values.

**Segment-boundary placement for `COMMIT_BEFORE_DISPATCH`** (§5.4): when the engine segments a cascade around a `COMMIT_BEFORE_DISPATCH` processor, `SMEventProcessingPaused` is recorded in `TX_pre` (and durably committed at the segment boundary, surviving an engine crash before the dispatch returns), the `SMEventStateProcessResult` of a processor that succeeds is recorded in `TX_post`, and that of a processor that fails after the boundary committed in a transaction of its own (above). **No event spans both transactions, and the mode has no event types of its own.** `SMEventProcessingPaused` without a matching `SMEventStateProcessResult` for the same dispatch has one of three causes. The result was not recorded: recording is best effort, so `recordEvent` logs a `Record` that fails, and `recordEventInOwnTx` logs a transaction it cannot begin or commit; the operation's outcome does not change. Or the commit of `TX_pre` at the boundary was interrupted and its outcome is in doubt (`common.ErrCommitInterrupted`): the processor was not dispatched, the client is answered with a 5xx, and when that commit did land `SMEventProcessingPaused` is kept with no result after it. Or the operation did not complete after the segment boundary: the engine crashed between segments; or the processor succeeded and the operation then failed in `TX_post` — at a later processor, a criterion, a cascade limit, the arming or cancelling of the settled state's scheduled tasks (`reconcileScheduledTasks`) or the final save, or because the scheduled run it belongs to was cancelled — and the engine or the handler rolled back `TX_post`, the result with it.

---

## 6. gRPC & Externalized Processing

### 6.1 CloudEventsService

The gRPC service is defined in `proto/cyoda/cyoda-cloud-api.proto`
and exposes six RPCs — one bidirectional stream, three unary, and two
server-streaming — all carrying `io.cloudevents.v1.CloudEvent` payloads:

```protobuf
service CloudEventsService {
    rpc startStreaming(stream io.cloudevents.v1.CloudEvent) returns (stream io.cloudevents.v1.CloudEvent);
    rpc entityModelManage(io.cloudevents.v1.CloudEvent) returns (io.cloudevents.v1.CloudEvent);
    rpc entityManage(io.cloudevents.v1.CloudEvent) returns (io.cloudevents.v1.CloudEvent);
    rpc entityManageCollection(io.cloudevents.v1.CloudEvent) returns (stream io.cloudevents.v1.CloudEvent);
    rpc entitySearch(io.cloudevents.v1.CloudEvent) returns (io.cloudevents.v1.CloudEvent);
    rpc entitySearchCollection(io.cloudevents.v1.CloudEvent) returns (stream io.cloudevents.v1.CloudEvent);
}
```

`startStreaming` is a bidirectional stream used for the full calculation-member
lifecycle of a compute node that dials in (join, greet, keep-alive, dispatch,
response, leave). The unary and server-streaming RPCs carry the entity
management, model management, and search CloudEvent types enumerated in §6.5. A
compute node that cyoda calls uses the other direction: there the compute node
is the server, of `CalloutService` (§6.7).

### 6.2 Member Lifecycle

This is the life of a dial-in member. An endpoint has none: it is a candidate from
startup to the end of the process, whether or not anything runs behind it.

```
join --> greet --> keep-alive --> dispatch/response --> leave
```

1. **Join:** Client sends `CalculationMemberJoinEvent` as first message, on a stream opened with its own client's token; a token of any other kind is refused. The member joins the token's tenant; a `joinedLegalEntityId` that names another tenant is refused. The server checks the client, registers the member with the payload's tags in `MemberRegistry`, and sends `CalculationMemberGreetEvent` with a new member ID as the first event. It re-checks the client every 60 s and closes the stream when the client is deleted or its secret is reset.

2. **Keep-alive:** Server sends `CalculationMemberKeepAliveEvent` at configurable interval (default 10s). A processor response, criteria response, function response, `EventAckResponse`, or inbound keep-alive all count as activity; if none is seen within the timeout (default 30s), or one outbound write stalls that long, the server evicts the member. The same interval/timeout also drive grpc-go's transport keepalive (HTTP/2 PING and ack deadline), which catches a peer whose TCP is alive but whose process is gone.

3. **Dispatch/Response:** Server sends `EntityProcessorCalculationRequest`, `EntityCriteriaCalculationRequest` or `EntityFunctionCalculationRequest`. Client processes and returns the corresponding `Response` type. Correlation is by the payload's `requestId`.

4. **Leave:** Stream closes (client disconnect or server eviction). `MemberRegistry.Unregister` drops the member and evicts it, which refuses new tracked requests and fails every pending one; the registry's change signal fires, waking any callout waiting for a member (§4.3).

### 6.3 Tag-Based Member Selection

`MemberRegistry.Candidates(tenantID, tagsCSV)` lists the tenant's members whose tags overlap the required tags (CSV comparison; every member of the tenant when `tagsCSV` is empty), ordered by `(ConnectedAt, ID)`. A `MemberSelector` picks one of them. `RoundRobinSelector` picks the member picked longest ago and stamps it from one counter on the registry; the stamp is a field on `Member`, so there is no per-tag state, and a member never picked goes before every member that has been picked. A member that has been evicted is not a candidate either, even before its registration is removed, and the tag lists the node publishes to its peers skip it too.

The owner adds the endpoints of the tenant whose tags overlap (the same comparison) to the candidates, and picks among both in one round robin with stamps from the same counter. Endpoints are not in the published tag lists: every node has the operator's list.

### 6.4 Response Correlation

This section is about dial-in members. The stream to an endpoint carries one try, so its answer needs no table; one that names another `requestId` cannot be read (`endpointAnswer`, `internal/grpc/run_owner.go`).

A callout gets one `requestID` (TimeUUID), minted by the owner and sent on **every** try of that callout — so a compute member that already holds the request can recognise a repeat by it, and it is the key an application uses to make an outside effect safe to repeat. The CloudEvent envelope's own id stays unique per event. For each try the local procedure:

1. Creates a buffered channel: `member.TrackRequest(requestID) -> chan *ProcessingResponse`
2. Sends the CloudEvent to the member's stream
3. Waits on the channel until the callout's answer limit passes

When the member responds, the streaming handler matches the response's `requestID` to the pending channel and delivers the result. Correlation is **per member**, so two tries of one callout in flight on different members cannot be confused; a try that ends without its answer abandons its tracking entry, so a late reply finds nothing and is discarded. If the member disconnects, `Member.Evict` fails every pending request with `Disconnected`, and the try is classified `NoAnswer` (`NoHandOff` if it was gone before the request was handed to its writer). One deadline — the answer limit — bounds the enqueue and the wait together, so a member that is attached but not draining costs up to one answer limit before the try is classified.

### 6.5 CloudEvent Types

**Streaming/calculation:** `CalculationMemberJoinEvent`, `CalculationMemberGreetEvent`, `CalculationMemberKeepAliveEvent`, `EntityProcessorCalculationRequest/Response`, `EntityCriteriaCalculationRequest/Response`, `EntityFunctionCalculationRequest/Response`, `EventAckResponse`

**Entity management:** `EntityCreateRequest`, `EntityCreateCollectionRequest`, `EntityUpdateRequest`, `EntityUpdateCollectionRequest`, `EntityPatchRequest`, `EntityTransactionResponse`, `EntityDeleteRequest/Response`, `EntityDeleteAllRequest/Response`, `EntityTransitionRequest/Response`

**Model management:** `EntityModelImportRequest/Response`, `EntityModelExportRequest/Response`, `EntityModelTransitionRequest/Response`, `EntityModelDeleteRequest/Response`, `EntityModelGetAllRequest/Response`, `EntityModelSetUniqueKeysRequest/Response`

**Search/query:** `EntityGetRequest`, `EntityGetAllRequest`, `EntityConsistencyTimeGetRequest/EntityConsistencyTimeResponse`, `EntitySnapshotSearchRequest/Response`, `EntityResponse`, `EntitySearchRequest`, `EntityStatsGetRequest/EntityStatsResponse`, `EntityStatsByStateGetRequest/EntityStatsByStateResponse`, `EntityChangesMetadataGetRequest/EntityChangesMetadataResponse`, `PlatformClockGetRequest/PlatformClockResponse`

**Snapshot lifecycle (no dedicated response CloudEvent type):**
`SnapshotGetStatusRequest` and `SnapshotCancelRequest` (`entitySearch`) are
answered with `EntitySnapshotSearchResponse`; `SnapshotGetRequest`
(`entitySearchCollection`) is answered with a stream of `EntityResponse`.
`EventAckResponse` is sent only by a compute member on `startStreaming`. See
`internal/grpc/cloudevent_types.go`.

### 6.6 gRPC Health

Beside `CloudEventsService`, the server registers the standard
`grpc.health.v1.Health` service (`internal/grpc/health.go`). Only `Check` is
served, and only for the empty service name; another name answers
`NotFound`. `Check` answers `SERVING` while `App.ReadinessCheck` returns nil
and `NOT_SERVING` otherwise — the check `/readyz` answers (§3.4) — with no
reason. It is the one method reached without a token: the auth and
`ROLE_M2M` interceptors pass `/grpc.health.v1.Health/Check` through by exact
full-method name (`isUnauthenticatedMethod`, `internal/grpc/interceptor.go`).
Recovery still wraps it. `Watch` and `List` stay unimplemented and are
authenticated and role-checked like every other method, then answer
`Unimplemented`.

### 6.7 Endpoints and CalloutService

An **endpoint** is a compute node that cyoda calls. The operator lists endpoints
in the file `CYODA_CALLOUT_ENDPOINTS_FILE` names (`endpoint.Load`): name, tenant,
tags, URL, and `login` (`google` or `none`). The list is read once, at startup, and
any fault in it fails the start. A list that sends work to a wrong address would
leak a tenant's data, which is why it is the operator's and has no API.

`CalloutService` (`proto/cyoda/callout-service.proto`) has one method, a
bidirectional stream that carries one try:

| Frame | Direction | Meaning |
|---|---|---|
| `ready` | compute node → cyoda | It can take work. Nothing of the callout is sent before |
| `work` | cyoda → compute node | The CloudEvent a dial-in member would get, `cyodatxtoken` included |
| `answer` | compute node → cyoda | The response CloudEvent |
| `not_delivered` | compute node → cyoda | The application was not given the work |
| `app_failed` | compute node → cyoda | The application had the work and gave no answer; with a reason |
| `tunnel` | both | Bytes of one HTTP/2 connection for callbacks, of which the compute node is the client |

A message has at most 16 MiB, in both directions. The client
(`internal/callout/endpoint/client.go`) keeps a connection for further tries as
long as the other end was heard on it in the last 10 s, and closes an idle one
after the same time, so that an instance that stops when idle can stop.

**Who is calling.** With `CYODA_IAM_MODE=jwt` every stream carries a callout
token (`internal/auth/callout_token.go`) in the metadata key
`cyoda-callout-token`: a JWT with `typ: callout+jwt`, signed with the node's
signing key, whose audience is the endpoint's URL and whose `tenant` is the
entry's. It names no user and has no `caas_org_id`, so the API refuses it as a
bearer token. With `login: google` the stream also carries a Google-signed ID
token for the endpoint's URL, which the node gets from the metadata server of the
Google Cloud machine it runs on. Mock IAM sends no callout token.

**The callback door** (`internal/grpc/callback_door.go`). The bytes of the
`tunnel` frames are a `net.Conn` (`internal/calloutstream`) on which the owner
serves HTTP/2 with the handlers of its public doors, REST and gRPC, so
authentication, the joined transaction, the limits and the error answers are
theirs. In front of them stands one check: a request must carry exactly this
try's pass, else it gets `403 FORBIDDEN`. A callback therefore reaches the owner
without a load balancer and without the routing of §4.2. When the try ends the
connection is closed; a request that has joined the transaction runs to its end,
and the callout's end waits for it (§3.8).

**Shutdown.** Callouts to endpoints go on while the servers drain. Then the
client is closed, which breaks off every stream still open (`App.Close`). The
callout fails as `Terminal`, so no other member is tried and its transaction is
rolled back.

### 6.8 The Sidecar

`cyoda sidecar` (`internal/sidecar`) is a process beside one application. It
opens no store and joins no cluster. On its callout port it serves
`CalloutService`, checks the callout token against the server's published keys
(its JWKS document), and gives each callout to the application as one HTTP
`POST`. On its callback port, bound to `127.0.0.1` only, it takes the
application's requests to cyoda. One that carries the transaction token of an
open callout goes into that callout's stream; one with any other token is
answered `410 CALLOUT_SUPERSEDED`; one without a token goes to cyoda's public
address as a request of its own. It adds the access token of the compute node's
M2M client when the request has no `Authorization`. Because anything on the
machine can reach the callback port, a request whose host is not `localhost` or
a loopback address, or that a browser sent, is refused. The contract is in
`cyoda help callout-endpoints`, the settings in `cyoda help cli sidecar`.

### 6.9 gRPC on the HTTP Port

With `CYODA_HTTP_SERVE_GRPC=true` the HTTP port also answers `CloudEventsService`
and the health check, for platforms that expose one port. The listener then takes
HTTP/2 without TLS (prior knowledge) and at most 64 KiB of headers a request. A
request with a gRPC content type is authenticated from its header, as the gRPC
server's interceptors do it; without a valid token it is answered
`Unauthenticated` and goes no further. The others are forwarded to the
`grpc.Server` that serves the gRPC port, each over an in-memory connection of its
own, so the interceptors are the same, the authentication included, and a graceful
stop drains them. The callbacks on a callout's stream take the same way. The gRPC
port stays open.

An authenticated gRPC request is free of the HTTP server's read and write
timeouts. The health `Check` needs no token, so its message must arrive within
5 s and be at most 4 KiB before the call is forwarded, and the write timeout
applies to it; a `Check` among a callout's callbacks has no such limits. `Watch`
needs a token as any other method does.

A client can leave the answers to all its requests on an HTTP/2 connection
unread, and each holds what its request brought. `common.LimitUnverified` wraps
the port's handler: over HTTP/2 the body of an answer must be taken within 5 s
of its start, or the request is reset, unless the caller was verified. The
authentication middleware and the gRPC bridge mark that, and so does cluster
routing when it forwards a request with a valid transaction token. The answer to
a `Check` is taken whole from the gRPC server before it is written to the
client. The help and OpenAPI documents are built once and shared by the requests
for them.

The HTTP server's shutdown deadline is 12 s instead of 10 s, because the gRPC
streams on it end when the gRPC server does.

---

## 7. Authentication & Authorization

Only M2M clients reach cyoda-go. An application authenticates its own users and decides what each may do; cyoda-go has no per-user permissions. A client that acts for a user exchanges a user assertion the application signed for an on-behalf-of (OBO) token: cyoda-go applies the client's roles and records the user, without verifying the user. The one other token source is the platform operator's offline `cyoda token`, signed with `CYODA_JWT_SIGNING_KEY`. The decision record is [docs/adr/0004-m2m-only-access-with-on-behalf-of-identity.md](adr/0004-m2m-only-access-with-on-behalf-of-identity.md).

Two modes, selected via `CYODA_IAM_MODE` (`mock` or `jwt`; any other value refuses to start):

### 7.1 Mock Mode (default)

`mockiam.NewAuthenticationService(defaultUser)` returns a fixed `UserContext` for every request. Used for development and testing.

Default mock user: `mock-user-001`, kind `service` (override via `CYODA_IAM_MOCK_KIND`), tenant `mock-tenant`, roles `[ROLE_ADMIN, ROLE_M2M]` (override via `CYODA_IAM_MOCK_ROLES`). The context carries a client-token marker (§7.3) for that principal. The defaults grant admin HTTP access and gRPC streaming. Mock mode has no client store, so an open stream is not re-checked, and all four `/clients` endpoints answer `501 NOT_IMPLEMENTED`.

### 7.2 JWT Mode

RS256 JWT authentication. cyoda-go signs every token it accepts with its own key pairs and publishes their public halves at `/.well-known/jwks.json`; verification is an in-process lookup with no network call.

**Components:**

| Component | Purpose |
|-----------|---------|
| `AuthService` | Wires all auth components, exposes HTTP handlers |
| `KVKeyStore` | Signing key pairs and the bootstrap key's revocation state: KV-backed, shared by the cluster (see below) |
| `KVTrustedKeyStore` | Trusted public keys for user assertions: KV-backed, one namespace per tenant, shared by the cluster, no node copy; a per-tenant cap |
| `KVM2MClientStore` | Machine-to-machine client credentials: KV-backed, shared by the cluster, no node copy; a per-tenant cap |
| `JWKSHandler` | `GET /.well-known/jwks.json` -- standard JWKS endpoint |
| `NewTokenHandler` | `POST /tenants/{tenant}/oauth/token` -- issues tokens (`client_credentials`, token exchange) for the addressed tenant's clients |
| `JWKSValidator` | Validates a JWT against a `KeySource` (`NewLocalKeySource`: the node's signing-key copy) and maps its claims to a principal (§7.3) |
| `DelegatingAuthenticator` | Implements `contract.AuthenticationService`: reads the bearer token, delegates to the validator, and puts the principal and, for a client's own token, the client-token marker on the request context |

`KVKeyStore` is built on a replicated-KV-store component (`internal/auth/replica.go`). Each node keeps an in-memory copy of the `signing-keys` KV namespace, refreshed by a payload-free gossip ping on write (`auth.signingkeys` topic, coalesced) and by a periodic reconcile (`CYODA_AUTH_CACHE_RECONCILE_INTERVAL`, default 60s, jittered ±10%, so a missed ping is picked up within up to 1.1× the interval — 66s by default — plus however long that re-read itself takes) that rebuilds the copy from KV as the backstop. An admin write (issue, invalidate, reactivate, delete) that changes one record reads it from KV directly, never the node copy, before deciding and writing (an `issue` with no rotation involved reads nothing — it just writes the new record). A write that changes several records at once (a rotation, decided from a KV `List`) tries to restore every record it already wrote if a later one fails; a restore that itself fails is logged at ERROR naming the records left changed, and a crash between writes — rather than a reported failure — can still leave the new record active alongside old siblings, for the admin to repeat. A successful admin write patches the records it touched into the node copy; when a re-read overlapped the write, it also schedules a re-read, so the copy converges to the store (`mutate` in `replica.go`). `Current`'s and `Published`'s (JWKS) reads, like verification, touch only the node's own copy and never call the store at all, so staleness is their only route to `503`: if reconciliation has not succeeded for 10× the interval, `KVKeyStore`'s verification lookup treats every KID as unknown (`401`, the uniform mapping), and `Current`/`Published` fail with a stale error that `common.Internal` reports as `503 STORAGE_UNAVAILABLE` (JWKS: with `Retry-After`). Token issuance (`Signer`) hits the same stale error over the same node-copy-only path, but the token endpoint always renders a signing failure as a plain `500 server_error`, never `503`. `issue`/`invalidate`/`reactivate`/`delete`, by contrast, write KV directly on every call — reading it first when the decision needs to, as above — and never check staleness at all; they answer `503` only when a KV call itself reports the backend unavailable.

`KVTrustedKeyStore` keeps no node copy. A tenant's trusted keys live in the KV namespace `trusted-keys:<tenant>`, keyed by kid, so key ids are unique within a tenant only. Every call — the token exchange's `GetForVerification` included — reads or writes KV, so a registration, invalidation, reactivation or delete is in force on every node when the call returns; a KV failure fails the call (`503` when the backend reports itself unavailable, `500` otherwise) and is never read as "no such key". An invalidated key stops verifying at once: trusted keys have no grace period. Changes to one tenant's keys are serialized on a node by a striped per-tenant mutex; across nodes they resolve by last write. A registration with `invalidatePrevious` writes the previous keys (ended) first and the new key last, so a failure leaves the new key absent.

Each issued signing key pair's private key is sealed at rest (AES-256-GCM under a key derived from the bootstrap key's RSA primes) — the KV store never holds an unwrapped private key. Loading a `signing-keys` record classifies it against this node's own bootstrap key: **owned** (this node can open and use it), **broken** (owned but does not open, or of an unrecognised vault kind — still a candidate in signer selection; if one wins the selection, signing fails rather than falling back to another key, and it never verifies), **retired** (sealed under a different, no-longer-configured bootstrap key — inert until that key is restored), **bootstrap state** (the stored active/window/deleted flags for this node's own bootstrap key), **foreign bootstrap state** (another node's bootstrap key — ignored), **undecodable** (blocks signing globally, and the bootstrap key too if it sits at the bootstrap KID), or **ignored** (a record at a KV key that is not a key id — logged at ERROR; it never signs, verifies, is published or blocks signing). Replacing `CYODA_JWT_SIGNING_KEY` therefore retires every key pair the old key owned; deleting the bootstrap key through the API is permanent for that key — replacing the PEM afterwards starts a fresh bootstrap key rather than undeleting the old one. See `cyoda help config auth` ("JWT signing keypair rotation") and `docs/cloud-parity/signing-key-pairs.md`.

**Signing, rotation and grace.** Key pairs have no audience: there is one set of them, and the signer is the newest active key pair inside its window (latest `validFrom`, then greater KID; `selectSigner` in `internal/auth/kv_key_store.go`). The bootstrap key takes part too, with a zero `validFrom` until a reactivation sets one (`Reactivate`; the HTTP default is now). Until then it signs only when no issued key pair is active and inside its window; after a reactivation it signs before every issued key pair with an earlier `validFrom`. A rotation (`invalidateCurrent`, `siblingWrites` in `kv_key_store_admin.go`) ends only the other issued key pairs whose window is open: the bootstrap key is never a sibling, and only an invalidate or delete that names its KID ends it. A key pair verifies when it is not deleted, is inside its window (`validFrom` ≤ now < `validTo`), and is active or has a `validTo` (`KeyPair.Verifies`). An invalidated key pair therefore keeps verifying until the end of its grace period — its `validTo` becomes now plus the grace, never later than its previous `validTo` (`graceExpiry`) — and never signs again unless reactivated, because signer selection requires `Active`. A grace of 0 (the HTTP default) ends verification at once; invalidating again with 0, or deleting, cuts a running grace short. JWKS publishes a key pair until its window ends, the grace period included, and not after (`publishable`). A node that has not yet applied an invalidation can still sign with the key pair until it does; with a grace period, those tokens verify on every node until the key pair's `validTo`. Invalidating or deleting the bootstrap key logs a WARN that tokens from `cyoda token` are refused once any grace period ends (`logRevokedBootstrap`).

**Deterministic KID derivation:**

```go
pubDER, _ := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
kidHash := sha256.Sum256(pubDER)
kid := hex.EncodeToString(kidHash[:16])  // first 16 bytes of SHA-256
```

All nodes holding the same RSA private key derive the same KID and public key with no synchronization, so a bootstrap-signed token's identity is recognized everywhere. The same key also unseals every issued key pair, so every node must hold the same `CYODA_JWT_SIGNING_KEY`: a node with a different key classifies the issued key pairs as retired, and neither signs with them nor verifies their tokens. Verification still depends on the store: a stale node copy refuses every KID, bootstrap key included (`VerificationKey`), and the bootstrap key's own stored active/window/deleted state is read from that same copy (`bootstrapView`). An issued key pair's KID is random (`newKID`), so verifying its tokens also depends on each node's copy of the `signing-keys` store holding it.

**M2M clients.** `KVM2MClientStore` (`internal/auth/kv_m2m_store.go`, codec in `kv_m2m_codec.go`) keeps clients in the SYSTEM-tenant KV store: one namespace per tenant, `m2m-clients:<tenantId>`, keyed by client id, holds the client records (id, tenant, user id, roles, bcrypt hash of the secret, secret generation, timestamps). A client id is unique within its tenant only; a client is found by (tenant, id), and the record is bound to its key and namespace on decode. Tenant ids cannot contain `:`, so the namespaces cannot alias. There is no node copy and no gossip: every call reads or writes the store, so a create, reset or delete is visible on every node when it returns, and clients persist wherever the backend does. No KV operation joins a transaction, whatever transaction the context carries. A client id matches the tenant grammar (`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`, case significant) and is not `system` in any letter case, because it is the client's user id on its tokens and in audit; `POST /clients` takes the id from `?clientId=` or generates one (16 upper-case base32-hex characters, retried once on a collision). `Authenticate(tenant, id, secret)` refuses an id outside that rule without a store read or a bcrypt comparison; otherwise it does one `Get`. An unknown tenant, an unknown client and a wrong secret each cost one bcrypt comparison (against a dummy hash when there is no record) and are the same `401 invalid_client`; a right secret skips the comparison when the node's verified-secret cache (`internal/auth/secret_check.go`, keyed by `{tenant, client id}`: the record's `HashedSecret` and the SHA-256 of the secret that matched it, compared in constant time, at most 65536 entries) matches the record just read, so a reset or delete takes effect on the next request on every node. A wrong secret leaves the cached entry in place: it can never hit, and dropping it would let anyone holding the client id evict it. Every bcrypt operation — each comparison, and the hash of a new secret in create and reset — runs in one of `CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS` slots (a `semaphore.Weighted`; default `runtime.GOMAXPROCS(0)`). An operation that gets none within 1 s writes nothing and is refused with `Retry-After: 1`: `503 temporarily_unavailable` on the token endpoint, `503 SERVER_BUSY` on `POST /clients` and the secret reset. Each refusal increments `cyoda.auth.secret_checks.refused`; none is logged. After authentication and the grant's client-kind check, the token handler takes one token from the client's per-node bucket (`internal/auth/client_bucket.go`, `x/time/rate`, keyed by `{tenant, client id}`, `CYODA_IAM_TOKEN_REQUESTS_PER_MINUTE` per minute with an equal burst, shared by both grants; full buckets are dropped once a minute); an empty bucket is `429 slow_down` with `Retry-After`. Every `401 invalid_client` decided after a store read is sent no earlier than 500 ms after the handler started (released after the secret-check slot, ended early by a client disconnect): a backend can take longer to read a present key than a missing one, and with the tenant in the URL and chosen ids that difference would show whether a tenant holds a client. Refusals decided without a store read, and successes, are not held. Writes use the conditional KV operations `PutIfAbsent`, `CompareAndPut` and `DeleteIfEqual`, atomic across nodes. Create hashes the secret, then under the tenant's per-node stripe lock reads the id (present, decodable or not: `409 M2M_CLIENT_EXISTS`), checks the per-tenant cap (`CYODA_IAM_M2M_CLIENT_MAX_PER_TENANT`) by listing the namespace (`400 M2M_CLIENT_CAP_REACHED`), and `PutIfAbsent`s the record; a lost `PutIfAbsent` is `409 M2M_CLIENT_EXISTS`. Creates on different nodes at the same moment can exceed the cap by one client per node. Reset hashes the new secret, reads the record bytes, and `CompareAndPut`s the new record (generation plus one) over them; a lost race is `ErrM2MClientChanged`, `409 CONFLICT` (retryable), and an absent record is `404`. A failed write is undone only conditionally, on this call's own bytes (`DeleteIfEqual` for create, `CompareAndPut` back for reset), so an undo never removes or reverts a concurrent winner; an undo that fails is logged at ERROR. A write whose error return hides a later commit leaves a created record whose secret nobody holds (listed, blocks its id, removed by `DELETE`) or a reset secret that was never returned (the client needs another reset). Delete reads the record (absent: `404`) and removes it unconditionally, so it wins over a racing reset. A new client's secret generation starts at a random integer in `[1, 2^52]`, never 1, so a token of a deleted client cannot open a compute stream of a client later created under the same id; the codec refuses a generation outside `[1, 2^53)`. An undecodable record is skipped by list (logged at ERROR) but counts toward the cap, is removed by delete, and is a `500` for reset and for the token endpoint. A store failure is never `401` on the token endpoint: it is `503 temporarily_unavailable` with `Retry-After` when the backend reports itself unavailable and `500 server_error` otherwise; on `/clients` it is `500` with a ticket or `503 STORAGE_UNAVAILABLE`.

**The tenant route group.** Every route under `/tenants/{tenant}/` is registered through one group helper. Before the handler runs it refuses a request whose `r.URL.RawPath` is not empty (a path spelled with any percent-encoding, which would otherwise pass a gateway rule written for the plain path), reads the `{tenant}` segment verbatim and refuses it unless it is an API tenant (the tenant grammar and not `SYSTEM` in any letter case), and stores the addressed tenant in the request context. A refusal is `400` in the route's own error format (`400 invalid_request`, description `invalid tenant`, on the token endpoint) and reads no stored state. A route that carries a bearer token must require the addressed tenant to equal the token's tenant and answer a mismatch with `404`; no such route exists, and a test fails when a route is registered under `/tenants/` without being listed as token-free. Data routes, `/.well-known/jwks.json` and `/admin/*` stay outside the group.

**`SYSTEM` is not an API tenant.** `SYSTEM` in any letter case is refused as a tenant wherever one enters: the `caas_org_id` claim of an inbound token (HTTP and gRPC: `401` / `Unauthenticated`), `cyoda token --tenant` and the `{tenant}` path segment. Stored records and internal contexts still carry it.

**Token exchange (on behalf of a user).** Only an on-behalf-of client may use the token exchange (grant `urn:ietf:params:oauth:grant-type:token-exchange`), and it may use no other grant: `client_credentials` refuses it, and the exchange refuses a plain or admin client (`400 unauthorized_client`) before its assertion is read. The handler (`internal/auth/token.go`) checks, in order: the client's bucket (`429`); none of `actor_token`, `actor_token_type`, `resource`, `audience`, `scope` or `requested_token_type` present in the body (any query parameter is refused earlier, on both grants); `subject_token_type` = `urn:ietf:params:oauth:token-type:jwt`; the assertion parses, is RS256 and names a `kid`; the trusted key `(client's tenant, kid)` read from the store is active and inside its window; the signature verifies and, if the key lists issuers, `iss` is one of them; `aud` contains `CYODA_JWT_ISSUER`, `exp` and `iat` are present with `exp − iat` at most 300 s, the assertion has not expired, `iat` is not in the future and `nbf` (if present) has passed, each with 30 s of skew; `caas_org_id` equals the client's tenant (`403 access_denied` otherwise); `sub` passes the user-identifier rule (§1). Every other refusal is `400 invalid_request`. A key registered by another tenant is not found: a key's tenant is the tenant that registered it, never a claim in the token it signs. The issued token carries the assertion's `sub` as `sub` and `caas_user_id`, the client's tenant, the client's roles in `scopes` (never the assertion's), and `act: {"sub": "<client id>"}`; it carries no `cgen`, so it cannot open a compute stream. It expires at the earlier of the assertion's `exp` and now + `CYODA_JWT_EXPIRY_SECONDS`; one that would expire at once is refused. A client-credentials token carries the client's id as `sub` and `caas_user_id`, its roles in `scopes`, and `cgen`, the client's secret generation (a random number in [1, 2^52] at creation, one more per reset; compared only for equality). `expires_in` is a token's remaining life on both grants. Every refusal is OAuth-shaped with a fixed description that never repeats the user, tenant or key id; a `401` carries `WWW-Authenticate: Basic realm="cyoda"`.

**First admin token: `cyoda token`.** No credential is defined by
configuration except the signing key. `cyoda token` (`cmd/cyoda/token.go`,
`internal/auth/operator_token.go`) signs a short-lived person token
(`user_roles`, default `ROLE_ADMIN`, tenant from `--tenant`) with
`CYODA_JWT_SIGNING_KEY` under its derived KID, offline: it opens no store
and makes no network call. It adds no capability, since whoever holds the
signing key can already sign any token the validator accepts. Its tokens
verify exactly as long as the bootstrap key does on the cluster; an operator
uses them for the first admin calls, such as creating M2M clients. The token
carries exactly the roles it is signed with, so it reaches data only when
signed with `ROLE_M2M` (§7.4). `--tenant PLATFORM` makes it a platform
operator, needed for the signing key-pair endpoints and the runtime controls
(§7.6).

### 7.3 Principals and Attribution

**Validator mapping.** `JWKSValidator.buildUserContext` (`internal/auth/validator.go`) maps a verified token to exactly one principal, by which claim keys it carries:

| Token | `Kind` | `UserID` | `Roles` | `Executor` |
|---|---|---|---|---|
| `act` and `scopes` (OBO token) | `user` | `caas_user_id` | `scopes` | `{act.sub, service}` |
| `scopes`, no `act` (a client's own token) | `service` | `caas_user_id` | `scopes` | nil |
| `user_roles` (`cyoda token`) | `user` | `caas_user_id` | `user_roles` | nil |
| none of the three | `user` | `caas_user_id` | none | nil |

`caas_user_id` falls back to `sub` only when it is absent. Refused, so that the mapping is total: `scopes` with `user_roles`; `act` without `scopes` (which also covers `act` with `user_roles`); an `act` that is not an object whose `sub` is a client id; a `scopes` or `user_roles` claim that is not an array of strings; a `cgen` that is not an integer in [0, 2^53); a client's own token with `cgen` whose `caas_user_id` is not a client id. For a client's own token with `cgen`, the authenticator also puts a client-token marker, `contract.ClientToken{ClientID, Gen}`, on the request context; compute streams require it (§7.4).

**Attributed principal and executor.** `spi.AttributionFor(ctx)` returns who a change is for and who made it. For an OBO principal (`Executor` set) the attributed principal is the user and the executor is the client, and a transaction's origin never applies. Otherwise the executor is the caller, and a `service` or `system` caller attributes to the origin with `spi.ResolveOrigin`'s precedence: the transaction's origin inside a transaction (each transaction manager's `Begin` stamps the origin that `spi.ResolveOrigin` returns), else the ambient origin a scheduled firing seeds from the task's `ArmedBy`, else itself. So: an OBO request is attributed to its user, executed by the OBO client; a client's own request to the client in both roles; a compute node's write-back joined to a transaction to the transaction's origin, executed by the compute client; a scheduled firing to the task's `ArmedBy`, executed by `system`; a `cyoda token` request to the operator's user in both roles.

**Where identity is recorded.**

- **Entity history:** each version's `User`, `AttributedKind` and `Executor` come from `AttributionFor`, and its `Transition` is the `TransitionForLatestSave` the version was saved with (empty on a `DELETED` tombstone); `GET /entity/{entityId}/changes` returns them as `user`, `attributedKind`, `executedBy` and `transition`, and the `EntityChange` audit event carries `transition` too.
- **Audit events:** an EntityChange event carries `actor` (the attributed principal, with `kind`) and `executedBy`; the engine stamps `spi.StateMachineEvent.Attributed` and `Executor` from `AttributionFor` when it records an event (`internal/domain/workflow/engine.go`), rendered as `actor` and `executedBy`. Events are stored as JSON documents in every backend.
- **Callouts:** the node that dispatches a callout computes `IdentityFrom(ctx)` once (`internal/grpc/callout.go`): `AttributionFor` and the caller's roles. Every try attaches `authtype`/`authid` (attributed), `authexectype`/`authexecid` (executor) and `authclaims` (the executor's roles); a hand-over carries the four principal fields and the roles, and the receiving node attaches them as received (§4.3). A callout whose principals lack an id or a recognised kind is not sent. `api/grpc/authctx.Require` gates on an executor of kind `service` holding the role.
- **Scheduled transitions:** arming stamps `ArmedBy` with the arming write's attributed principal (`internal/domain/workflow/arm.go`); a firing begins its transaction with `ArmedBy` as the origin, stamps each change with `ArmedBy` as the user and `system` as the executor, and its callouts carry the same pair (§4.8).
- **Messages:** `POST /message/new/{subject}` records the request's attributed principal and executor in the message header (`internal/domain/messaging/handler.go`); no request header names the sender. `GET /message/{messageId}` returns `userId`, `attributedKind` and `executedBy`.
- **Async search:** a job keeps the submitting request's `UserContext`, executor included.
- **Trusted-key changes:** register, invalidate, reactivate and delete write INFO lines with the tenant, the kid, and the attributed principal and executor.

### 7.4 Authorization

Authorization is done by route guards.

**`ROLE_M2M` on every data route.** Every authenticated route requires `ROLE_M2M` in the caller's roles, except an allow-list (`internal/api/route_guard.go`): `GET /account` and `GET /platform/clock`, the client and trusted-key operations (guarded by `RequireAdmin`), and the key-pair operations, `POST /platform/clock` and `GET /platform/cluster` (guarded by the operator guard). The generated router wraps every other operation in `RequireM2M` (`internal/api/chimux.go`); the hand-registered data route (grouped statistics) is wrapped too, and the `/admin/*` routes, which are not, carry the operator guard. A caller without the role gets `403 FORBIDDEN` ("this operation requires ROLE_M2M") before the transaction-join middleware runs, so it joins nothing. Over gRPC, `UnaryRequireM2M` and `StreamRequireM2M` refuse every method and stream with `PermissionDenied`, except the health `Check`, which needs no token at all (§6.6). Tests check every OpenAPI operation and hand-registered route against the rule (`app/route_classification_test.go`), and every gRPC method and stream (`internal/grpc/role_interceptor_test.go`).

**Admin and operator guards.** `RequireAdmin` (tenant admin: `ROLE_ADMIN`) and the operator guard (§7.6) refuse any principal with an `Executor` — an OBO token — with `403 FORBIDDEN` ("on-behalf-of tokens cannot administer"), whatever its roles. `POST /clients` refuses `onBehalfOf=true` together with `withAdminRole=true` — `400 BAD_REQUEST` when `CYODA_IAM_M2M_ADMIN_ROLE_ENABLED=true`, and `404 FEATURE_DISABLED` first when it is off — and `onBehalfOf=true` in the tenant `PLATFORM` (`400 BAD_REQUEST`), so no OBO client holds `ROLE_ADMIN` or exists in `PLATFORM`.

**Joining a transaction.** An OBO request may join only a transaction whose origin is its own user (`internal/domain/txjoin/txjoin.go`): otherwise `403 FORBIDDEN` ("an on-behalf-of request may join only its own user's transaction"), and over gRPC the RPC's error envelope with that message. A compute client's own write-back joins and is attributed to the transaction's origin.

**Compute streams.** `startStreaming` admits only a compute node's own client-credentials token: kind `service`, `ROLE_M2M`, no `Executor`, and the client-token marker; anything else is `PermissionDenied`. Every 60 s (a constant, `clientRecheckInterval`) an open stream reads its client through `M2MClientStore.Lookup` and closes with `Unauthenticated` when the client is gone, belongs to another tenant, or its `SecretGen` differs from the marker's `cgen`, and with `Unavailable` when the store cannot be read. The opening token's expiry does not end a stream. HTTP requests and unary gRPC calls are not checked against the client store: tokens of a deleted client, or issued before a secret reset, verify until their `exp`, at most `CYODA_JWT_EXPIRY_SECONDS` (default 300 s, at most 3600 s).

### 7.5 Admin listener authentication

The admin listener (`/livez`, `/readyz`, `/metrics` on
`CYODA_ADMIN_PORT`, default `9091`) is served separately from the
main API listener and has its own authentication policy. This is
where the deployment probes live. `/readyz` fails after a recovered
panic and from the start of shutdown; `GET /health` on the main API
listener (§3.4) reads the health latch alone and is a plain
summary for humans and simple scripts, not the orchestrator contract:

- **`/livez` and `/readyz`** are always unauthenticated. Kubelet
  probes carry no bearer token; authenticating these endpoints
  would break the standard readiness contract.
- **`/metrics`** is optionally bearer-gated and always exposes
  application metrics: scheduler metrics (`cyoda.scheduler.*`) and
  `cyoda.callout.superseded` on every node; cluster-membership
  metrics (`cyoda.cluster.*`) and `cyoda.callout.handovers` in
  cluster mode; auth metrics (`cyoda.auth.*`,
  `auth.signingkeys.*`) when IAM runs in `jwt` mode; transaction,
  dispatch and callout-try metrics (`cyoda.tx.*`,
  `cyoda.dispatch.*`, `cyoda.callout.tries`,
  `cyoda.callout.wait.duration`) when `CYODA_OTEL_ENABLED=true` —
  in addition to Go runtime/process metrics. When `CYODA_METRICS_BEARER` (or
  `CYODA_METRICS_BEARER_FILE`) is non-empty, a request must carry
  `Authorization: Bearer <token>` and the token must match
  (constant-time compare) or the request receives `401 Unauthorized`.
- **`CYODA_METRICS_REQUIRE_AUTH=true`** is a coupled-predicate
  safety: if set true but `CYODA_METRICS_BEARER` is empty, startup
  fails with a fatal error naming the missing variable. Protects
  against "I thought I turned auth on" misconfiguration.

The canonical Helm chart binds the admin listener to `0.0.0.0`
(kubelet probes and Prometheus scraping reach the pod-facing
interface) and sets `CYODA_METRICS_REQUIRE_AUTH=true` with a
chart-managed bearer secret projected into the pod via a
projected-volume `_FILE` mount. Defense in depth: bind-address +
bearer + NetworkPolicy restricting :9091 ingress to the monitoring
namespace.

### 7.6 Platform operator

Some endpoints change or read state every tenant shares: the signing
key-pair endpoints (`/oauth/keys/keypair*`), `POST /platform/clock`,
`GET /platform/cluster` and
`GET`/`POST /api/admin/log-level` and `/api/admin/trace-sampler` (main API
listener, §11 — distinct from the admin listener in §7.5). Only a **platform
operator** may call them: a caller whose `UserContext` carries `ROLE_ADMIN`
and whose tenant is exactly `PLATFORM` (bytewise, case-sensitive). `auth.OperatorGuard`
(`internal/auth`) implements the check: no `UserContext` is `401 UNAUTHORIZED`;
`ROLE_ADMIN` missing, or present in any tenant other than `PLATFORM`, is
`403 FORBIDDEN` with the detail "platform operator required"; an OBO token is
refused first, whatever its roles (§7.4). Its zero value applies this rule, so
a guard left at its zero value fails closed. In mock IAM mode the check is
`ROLE_ADMIN` alone, since mock mode has one fixed tenant.

The rule rests on tenant binding: the only token source other than the
signing key is `POST /tenants/{tenant}/oauth/token`, and both of its grants take the tenant from
the stored client — the tenant that created it. The token exchange reads the
trusted key in the client's tenant and requires the assertion's `caas_org_id`
to equal it, and the token it issues carries the client's roles, never the
assertion's. A tenant admin can grant their own clients any role, but cannot
mint a principal in another tenant. So a `PLATFORM` principal comes only from
`cyoda token --tenant PLATFORM` (§7.2) or an admin M2M client that a
`PLATFORM` admin creates in `PLATFORM`; no OBO client can exist there. A
role-based rule instead of a tenant-based one would need every token source to
filter a reserved role, and one missed source would let any tenant admin grant
it to themselves.

`PLATFORM` is not `SYSTEM`: `SYSTEM` is the internal machinery's tenant (the
system principal and the store holding the cluster's auth state) and gets no
rights from this rule.

Tenant-scoped admin endpoints — trusted keys and M2M clients — stay on
`auth.RequireAdmin`: any tenant's `ROLE_ADMIN`, never an OBO token.

---

## 8. Error Model

### 8.1 Three-Tier Classification

```go
type ErrorLevel int
const (
    LevelOperational ErrorLevel = iota  // client-visible errors: 4xx, 501, 503
    LevelInternal                       // 500 unexpected errors
    LevelFatal                          // unrecoverable
)
```

| Tier | HTTP Status | Client Detail | Logging |
|------|-------------|---------------|---------|
| Operational | 4xx, 501, 503 | Full domain error code + message | INFO |
| Internal | 500 | Generic message + ticket UUID | ERROR with ticket + full detail |
| Fatal | 500 | Generic message + ticket UUID | ERROR "FATAL" with ticket; the panic value and stack are on the `panic recovered` ERROR line under the same ticket |

A refused or failed request is logged by the door's funnel (`common.WriteError` on HTTP, `buildErrorFields` on gRPC, where the line also names the request's `rpc`, `type` and `ceId`; `common.ReportError` for an error element in a 2xx collection body, which it also gives the client text a problem response would; on the async search path, the job's failure record), not by the site that refused it. An operational error's `Detail` — the workflow engine's own text and the entity, the store's text behind a conflict — is logged with it and never answered. An Operational error is one line, at INFO unless the site set another level with `WithLogLevel` — a storage outage (`STORAGE_UNAVAILABLE`, `CONSISTENCY_TIME_UNAVAILABLE` when the store gave no answer, or a joined request's `TRANSACTION_NOT_FOUND` when an outage ended the transaction's session) and an unreachable transaction owner at ERROR; a tenant at its async cap, a node that is not live, a forbidden owner address, or a search condition a backend and the request boundary disagree on at WARN. A cause attached with `WithCause` is logged and never answered. An Internal error is one ERROR line with its ticket; a Fatal one is the two lines the table names, under one ticket.

Internal and Fatal are indistinguishable to the client — both yield a generic 500 and a ticket. They differ in the log line. An Internal error whose cause is the request's client having gone away is logged at DEBUG and carries no ticket. `InternalWithCode` sends a specific `errorCode` in place of `SERVER_ERROR` (for example `SCHEDULE_FUNCTION_INVALID_RESULT`, or the code a peer node reports for a callout hand-over). The HTTP panic-recovery middleware mints a Fatal `AppError`; the gRPC interceptors mark the node unhealthy the same way but return `codes.Internal` with a ticket-bearing message directly, without going through `AppError` (§3.4).

### 8.2 RFC 9457 Problem Details

Every error the API routes answer is `application/problem+json` (`common.WriteError`). The exceptions: the token endpoint answers in the OAuth error shape (RFC 6749 §5.2, §7.2); `/.well-known/jwks.json` answers a method other than `GET` with a plain-text `405`; the admin listener (§7.5) answers plain-text `401` and `503`; the inter-node `/internal/*` endpoints answer plain text. gRPC errors use the gRPC status or the CloudEvent error envelope. The problem shape:

```go
type ProblemDetail struct {
    Type     string         `json:"type"`
    Title    string         `json:"title"`
    Status   int            `json:"status"`
    Detail   string         `json:"detail,omitempty"`
    Instance string         `json:"instance"`
    Ticket   string         `json:"ticket,omitempty"`
    Props    map[string]any `json:"properties,omitempty"`
}
```

Props always include `errorCode`. The optional `retryable` boolean is `true` only when the same request can succeed on a fresh attempt as sent: transaction conflicts (serialization aborts 40001/40P01, a lost write race), a storage or compute dependency that is unavailable (for the node that owns a transaction, `TRANSACTION_NODE_UNAVAILABLE` is retryable only when the request was not sent to it: retryable then means safe to repeat, because nothing ran), a node or queue with no capacity left, and a compute node's failure that the compute node reports as retryable. Permanent business-logic conflicts (locked-state mismatches, ETag/If-Match preconditions, cardinality precondition failures) are non-retryable: replaying the same request without an external state change cannot succeed.

In `verbose` mode (`CYODA_ERROR_RESPONSE_MODE=verbose`, development only), an internal error's detail is the `detail` of its problem response. In `sanitized` mode (default), the problem response carries the generic text and the ticket UUID. An error answered inside a `200` body — a collection's chunk element, a delete's per-id entry, on either door — and every gRPC answer carry the sanitized text in both modes.

### 8.3 Error Code Taxonomy

Codes are grouped by surface area:

- **Domain** — model lifecycle, entity CRUD, workflow, validation, generic codes (`BAD_REQUEST`, `UNAUTHORIZED`, `FORBIDDEN`, `NOT_IMPLEMENTED`, `SERVER_ERROR`), and storage availability (`STORAGE_UNAVAILABLE`).
- **IAM** — key pairs, trusted keys, M2M clients, secret-check capacity (`SERVER_BUSY`), unsupported algorithms and key types.
- **Cluster / transaction** — transaction routing and joining (`TRANSACTION_NODE_UNAVAILABLE`, `TRANSACTION_NOT_FOUND`, `TRANSACTION_EXPIRED`, `TRANSACTION_TIMEOUT`), and a store that reports `spi.ErrEpochMismatch` during a transaction (`409 EPOCH_MISMATCH`, retryable).
- **Compute dispatch** — externalized processor / criteria / function invocation across cluster members.
- **Joined requests** — a request that carries a transaction token: a compute node's callback into its callout's transaction (`CALLOUT_SUPERSEDED`, `JOINED_RESPONSE_TOO_LARGE`, `TOO_MANY_JOINED_REQUESTS`, `TRANSACTION_BUSY`, `COMMIT_IN_JOINED_TRANSACTION`), and model or workflow administration, which never runs inside a transaction (`MODEL_ADMIN_IN_JOINED_TRANSACTION`).
- **Search** — async search-job lifecycle and capacity, condition validation, and result-size and time limits.
- **Grouped statistics** — request validation and the group-cardinality ceiling of `POST /entity/stats/{entityName}/{modelVersion}/query` (`MALFORMED_REQUEST` … `GROUP_CARDINALITY_EXCEEDED`).
- **Batched delete** — a conditional delete whose matching set never runs dry (`DELETE_NOT_CONVERGED`).
- **Consistency time and platform clock** — point-in-time reads past the consistency time, an uncertified consistency time, and clock control (`POINT_IN_TIME_AFTER_CONSISTENCY_TIME`, `CONSISTENCY_TIME_UNAVAILABLE`, `CLOCK_*`).
- **Composite unique keys** — uniqueness violations and unique-key definition errors.
- **Scheduled transitions** — Function-callout result validation.
- **Help subsystem** — topic lookup.

The authoritative code list is `internal/common/error_codes.go`. Per-code semantics, HTTP status, retryable hint, structured `properties`, and remediation guidance live in the help subsystem at `cmd/cyoda/help/content/errors/<CODE>.md`, rendered via `cyoda help errors` (catalogue) and `cyoda help errors <CODE>` (per-code page). The `TestErrCode_Parity` gate in `cmd/cyoda/help` enforces that every constant in `error_codes.go` has a corresponding help topic and every help topic a constant.

Programmatic clients key on `errorCode`, not HTTP status: multiple codes may share the same status, and the code expresses the failure mode the dictionary preserves. New failure modes get a specific code rather than overloading a generic one (e.g. the model-lifecycle preconditions surface as `MODEL_ALREADY_LOCKED` / `MODEL_ALREADY_UNLOCKED` / `MODEL_HAS_ENTITIES`, not generic `CONFLICT`).

### 8.4 Warning Accumulation

```go
common.AddWarning(ctx, "message")
```

Warnings are accumulated in the request context (the bag `common.WithDiagnostics` installs) and returned in the `warnings` array of gRPC responses. On HTTP, `httpmw.Warnings` installs the bag on every data route — the generated API routes (through the chi mux) and the grouped-statistics route — outside `TxJoin`, so a joined request's warnings and the join layer's refusals carry them too. It sends each warning as one `Cyoda-Warning` response header field line, added when the response starts (first `WriteHeader`, `Write` or `Flush`, or the handler returning without writing); a warning raised after that is not sent. A value is visible ASCII and space only: the UTF-8 text with every non-ASCII byte, `%` and an edge space percent-encoded, each control character sent as a space and invalid UTF-8 as U+FFFD, since a compute node's text must never end a header line. At most 16 warnings, 512 bytes per value and 2048 bytes in all, so the header block stays inside a proxy's response-header buffer (nginx's `proxy_buffer_size` is 4 KiB on most platforms); a longer value ends with an encoded `…`, and one more value, `further warnings were omitted`, says when warnings were left out. A request forwarded to its transaction's owner (§4.2) gets the owner's headers, relayed unchanged by the reverse proxy; CORS exposes the header (`Access-Control-Expose-Headers`). The peer hand-over handler keeps its own bag and returns the warnings in its answer, which the owner adds to the request's. A compute node's warnings are prefixed with the callout kind and name (`processor <name>: …`, `criteria <name>: …`, `function <name>: …`): at most 32 per answer; past that, one more warning says the rest were omitted.

---

## 9. Configuration Reference

All values are configurable via environment variables with the `CYODA_` prefix; the OpenTelemetry SDK's standard `OTEL_*` variables are honored as well. Plugin-specific variables use the plugin's name as a secondary namespace (`CYODA_POSTGRES_*`, `CYODA_SQLITE_*`). Plugin-scoped variables are documented in the per-plugin reference under `docs/plugins/`. `cyoda help config all` on any binary renders the variables for the plugins it ships with — the list is generated at runtime from the registered plugins' `ConfigVars()`.

The tables below cover the variables an operator sets to shape the architecture described in this document. `cyoda help config all` is the exhaustive, version-matched list; `cyoda help config <topic>` narrows it to one area.

### Credential loading (`_FILE` suffix)

Every credential-shaped environment variable accepts a `_FILE`
variant that reads the value from a file path. Precedence: `_FILE`
wins if both `<NAME>` and `<NAME>_FILE` are set. Trailing
whitespace (spaces, tabs, CR, LF) is stripped from file contents,
so multi-line PEM keys and DSN strings both round-trip cleanly. If
`<NAME>_FILE` is set to a path that cannot be read, the binary
fails at startup with the path and error.

Applies to: `CYODA_POSTGRES_URL`, `CYODA_JWT_SIGNING_KEY`, `CYODA_HMAC_SECRET`,
`CYODA_METRICS_BEARER`, and `CYODA_SIDECAR_CLIENT_SECRET` of `cyoda sidecar`.
Plugin-scoped credentials are documented in the per-plugin reference.

This is the canonical Docker / Kubernetes pattern for wiring credentials from
Secrets into the process without exposing them in `env` output. Reference
implementation: `internal/common/secret_env.go` `ResolveSecretEnv`.

### Profiles

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_PROFILES` | (none) | Comma-separated list of profile names. Loads the system config file, the user config file, `./.env`, then `./.env.<profile>` per profile in declaration order; later files win. Shell environment always wins over file values. Example: `CYODA_PROFILES=postgres,otel`. |

### Server

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_HTTP_PORT` | `8080` | HTTP server listen port |
| `CYODA_HTTP_BIND_ADDRESS` | `127.0.0.1` | HTTP listener bind address. Helm chart and bundled compose set `0.0.0.0`. With mock IAM, a bind that is not loopback logs a startup WARN. |
| `CYODA_HTTP_READ_HEADER_TIMEOUT` | `10s` | Time allowed to receive a request's headers on the API and admin servers. 0 falls back to `CYODA_HTTP_READ_TIMEOUT`. |
| `CYODA_HTTP_READ_TIMEOUT` | `5m` | Time allowed to receive a whole request, body included. Does not limit handler execution. 0 disables. |
| `CYODA_HTTP_WRITE_TIMEOUT` | `0s` | Time from the end of the request headers to the end of the response. Limits handler execution, so it ships disabled; set only if you want the server to cut off long-running requests. |
| `CYODA_HTTP_IDLE_TIMEOUT` | `2m` | How long an idle keep-alive connection is held open between requests. 0 falls back to `CYODA_HTTP_READ_TIMEOUT`. |
| `CYODA_HTTP_SERVE_GRPC` | `false` | The HTTP port answers gRPC requests as well (§6.9). The read and write timeouts above do not apply to them, except the write timeout to the health `Check`. |
| `CYODA_CONTEXT_PATH` | `/api` | URL prefix for all API routes |
| `CYODA_ERROR_RESPONSE_MODE` | `sanitized` | `sanitized` or `verbose` (dev only) |
| `CYODA_MAX_STATE_VISITS` | `10` | Per-state visit limit for cascade loop protection |
| `CYODA_LOG_LEVEL` | `info` | Log level (`debug`, `info`, `warn`, `error`) |
| `CYODA_STARTUP_TIMEOUT` | `30s` | Deadline for binary startup (plugin factory init, migrations, cluster join). Fatal on expiry. |
| `CYODA_SUPPRESS_BANNER` | `false` | `true` suppresses the ASCII banner at startup and the mock-auth warning banner (useful for structured-logging environments). |
| `CYODA_MODEL_CACHE_LEASE` | `5m` | Lease of a cached locked model descriptor; each expiry is jittered ±10%. The bound on a stale entry when a `model.invalidate` broadcast is lost (§4.1). |
| `CYODA_CORS_ENABLED` | `true` | Install the CORS middleware; `false` leaves CORS to an upstream ingress. |
| `CYODA_CORS_ALLOWED_ORIGINS` | (empty) | Empty: loopback origins only (`localhost`, `127.0.0.1`, `[::1]`, any port). `*`: any origin. Otherwise a comma-separated list of exact origins; `*` cannot be combined with origins. See `cyoda help config cors`. |

### Admin & metrics

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_ADMIN_PORT` | `9091` | Admin listener port (`/livez`, `/readyz`, `/metrics`). |
| `CYODA_ADMIN_BIND_ADDRESS` | `127.0.0.1` | Admin listener bind address. Helm chart sets `0.0.0.0` so kubelet probes and Prometheus can reach the pod. |
| `CYODA_METRICS_REQUIRE_AUTH` | `false` | Coupled predicate: if `true` and `CYODA_METRICS_BEARER` is empty, startup fails. |
| `CYODA_METRICS_BEARER` (with `_FILE` variant) | (none) | Bearer token required on `/metrics` when non-empty. Constant-time compare. |

See §7.5 for the authentication policy on admin endpoints.

### Observability

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_OTEL_ENABLED` | `false` | Enable OTLP push (metric + trace exporters), the `otelhttp` middleware, and the transaction, dispatch and callout-try metrics (§7.5). The Prometheus scrape endpoint (`/metrics`) is always on regardless of this flag. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | (OTel SDK default) | Standard OTel environment variable — honored directly, no cyoda-specific alias. |

The trace sampler is swappable at runtime via `POST /api/admin/trace-sampler`
(see §11), which needs a platform operator (`ROLE_ADMIN` in the tenant
`PLATFORM`). The initial sampler honors `OTEL_TRACES_SAMPLER` and
`OTEL_TRACES_SAMPLER_ARG` at startup.

### Storage — plugin selection

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_STORAGE_BACKEND` | `memory` | Name of the active plugin. Must match a registered plugin (one of those blank-imported by the binary's `main.go`). Unknown names fail fast at startup with a listing of available plugins. |

Per-store routing is **not supported** — a running binary uses one plugin for all stores. Mixing backends per store type is by design not part of the plugin contract.

### PostgreSQL plugin (`CYODA_STORAGE_BACKEND=postgres`)

Advertised via `DescribablePlugin.ConfigVars()`; rendered by `cyoda help config all`. Full reference: [docs/plugins/POSTGRES.md](plugins/POSTGRES.md).

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_POSTGRES_URL` (with `_FILE` variant) | (none, **required**) | PostgreSQL connection string |
| `CYODA_POSTGRES_MAX_CONNS` | `25` | Maximum pool connections |
| `CYODA_POSTGRES_MIN_CONNS` | `5` | Minimum pool connections |
| `CYODA_POSTGRES_SCHEDULER_CONNS` | `10` | Scheduler pool: scheduled-task claims, marks, give-backs and recorded attempts, and the async-search heartbeat and claim; at least `2`. The scheduler heartbeat has one more connection of its own (§4.8) |
| `CYODA_POSTGRES_MODEL_CONNS` | `8` | Model pool: model reads, schema extensions and model administration (§2.3); extensions hold at most half of it; at least `2`, a smaller or malformed value fails startup |
| `CYODA_POSTGRES_MAX_CONN_IDLE_TIME` | `5m` | Max idle time before connection is closed |
| `CYODA_POSTGRES_AUTO_MIGRATE` | `true` | Run embedded SQL migrations at startup |
| `CYODA_POSTGRES_ENTITY_PERIODS` | `true` | Whether the database is installed with the period table (§4.7), which needs the extension `btree_gist`; fixed at installation, a value that is not a boolean fails startup |
| `CYODA_POSTGRES_STATEMENT_TIMEOUT` | `5m` | Maximum run time for a single SQL statement; `0` disables |
| `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` | `5m` | Maximum time a connection may sit idle inside an open transaction; `0` disables |
| `CYODA_POSTGRES_ACQUIRE_TIMEOUT` | `10s` | Maximum wait for a free pooled connection before failing with `503 STORAGE_UNAVAILABLE`, for an operation that opens a transaction (a schema extension and a model unlock included) or needs a second connection while its transaction holds one (a model read included); a statement outside a transaction is not bounded by it; `0` disables |
| `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` | `30m` | Statement ceiling for async search scans; `0` disables |
| `CYODA_POSTGRES_MIGRATE_LOCK_TIMEOUT` | `5m` | Maximum lock wait during schema migration; `0` disables |
| `CYODA_SCHEMA_SAVEPOINT_INTERVAL` | `64` | A model's deltas per savepoint of its extension log; bounds how many deltas a read of the model folds. Shared with the sqlite plugin — not plugin-namespaced. |

See §3.4 for what the ceilings bound and how they surface to callers.

### SQLite plugin (`CYODA_STORAGE_BACKEND=sqlite`)

Advertised via `DescribablePlugin.ConfigVars()`; rendered by `cyoda help config all`. Full reference: [docs/plugins/SQLITE.md](plugins/SQLITE.md).

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_SQLITE_PATH` | Platform-specific (see below) | Database file path. |
| `CYODA_SQLITE_AUTO_MIGRATE` | `true` | Run embedded schema migrations at startup. |
| `CYODA_SQLITE_BUSY_TIMEOUT` | `5s` | SQLite `busy_timeout` pragma. |
| `CYODA_SQLITE_CACHE_SIZE` | `64000` | SQLite `cache_size` pragma (KiB), **per connection** — one writer plus the reader pool. |
| `CYODA_SQLITE_READER_POOL_SIZE` | `GOMAXPROCS` clamped to `4`..`8` | Max concurrent reader connections. Minimum 1; a value below it falls back to the default. Peak page-cache use is `(this + 1) × CYODA_SQLITE_CACHE_SIZE`. |
| `CYODA_SCHEMA_SAVEPOINT_INTERVAL` | `64` | A model's deltas per savepoint of its extension log; bounds how many deltas a read of the model folds. Shared with the postgres plugin — not plugin-namespaced. |

Default `CYODA_SQLITE_PATH`: on Linux / macOS, `$XDG_DATA_HOME/cyoda/cyoda.db` with fallback to `~/.local/share/cyoda/cyoda.db`; on Windows, `%LocalAppData%\cyoda\cyoda.db`.

### IAM

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_IAM_MODE` | `mock` | `mock` (dev) or `jwt` (production) |
| `CYODA_JWT_SIGNING_KEY` (with `_FILE` variant) | (none) | PEM-encoded RSA private key (or base64-encoded PEM); required when `CYODA_IAM_MODE=jwt`. The bootstrap key: its KID is derived from it, it signs `cyoda token`, and it seals every issued key pair (§7.2). Use the same key on every node. |
| `CYODA_JWT_ISSUER` | `cyoda` | JWT issuer claim |
| `CYODA_JWT_AUDIENCE` | (empty) | Required `aud` on inbound JWTs, and set as `aud` on every token cyoda-go issues (the token endpoint, both grants, and `cyoda token`); empty disables the check and issued tokens carry no `aud` |
| `CYODA_JWT_EXPIRY_SECONDS` | `300` | Token lifetime in seconds, `1`–`3600`; also caps `cyoda token --ttl`. An OBO token ends no later than its assertion's `exp` |
| `CYODA_REQUIRE_JWT` | `false` | Production safety floor: when `true`, the binary refuses to start unless `CYODA_IAM_MODE=jwt` AND `CYODA_JWT_SIGNING_KEY` is set. Protects against silently shipping a mock-auth deployment. |
| `CYODA_IAM_MOCK_ROLES` | `ROLE_ADMIN,ROLE_M2M` | Comma-separated roles attached to the default mock user (mock mode only). |
| `CYODA_IAM_MOCK_KIND` | `service` | Principal kind of the default mock user: `user`, `service` or `system` (mock mode only). |
| `CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED` | `false` | Enables the trusted-key endpoints; otherwise they answer `404 FEATURE_DISABLED` |
| `CYODA_IAM_M2M_ADMIN_ROLE_ENABLED` | `false` | Allows `POST /clients?withAdminRole=true`; otherwise it answers `404 FEATURE_DISABLED` |
| `CYODA_IAM_M2M_CLIENT_MAX_PER_TENANT` | `100` | Per-tenant cap on M2M clients; `400 M2M_CLIENT_CAP_REACHED` over it; `0` = unbounded; at least `0` |
| `CYODA_IAM_TRUSTED_KEY_MAX_PER_TENANT` | `10` | Per-tenant cap on trusted keys that can verify (active, `validTo` not passed); `400 TRUSTED_KEY_CAP_REACHED` over it, except for a registration with `invalidatePrevious`; an invalidated key frees its slot at once; `0` = unbounded; at least `0` |
| `CYODA_IAM_TRUSTED_KEY_MAX_VALIDITY_DAYS` | `365` | Validity of a trusted key whose registration omits `validTo`, counted from its `validFrom`; `> 0` |
| `CYODA_IAM_TRUSTED_KEY_MAX_JWK_PROPERTIES` | `20` | Most properties a registered JWK may carry; `> 0` |
| `CYODA_IAM_KEYPAIR_DEFAULT_VALIDITY_DAYS` | `365` | Validity of a key pair issued via `POST /oauth/keys/keypair` without `validTo`; `> 0` |
| `CYODA_AUTH_CACHE_RECONCILE_INTERVAL` | `60s` | Re-read interval of the signing-key node copy (jittered ±10%); the copy fails closed after 10× this without a successful re-read; at least `1s` |
| `CYODA_IAM_TOKEN_REQUESTS_PER_MINUTE` | `600` | Per-client, per-node limit on `POST /tenants/{tenant}/oauth/token` across both grants (burst of the same size); `429 slow_down` over it; `0` = unlimited |
| `CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS` | `runtime.GOMAXPROCS(0)` | Concurrent bcrypt operations per node (token-endpoint checks, client-secret hashing on create and reset); `503` when no slot frees up within 1 s; at least `1` |

### gRPC

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_GRPC_PORT` | `9090` | gRPC server listen port |
| `CYODA_GRPC_BIND_ADDRESS` | `127.0.0.1` | gRPC listener bind address. Helm chart and bundled compose set `0.0.0.0`. With mock IAM, a bind that is not loopback logs a startup WARN. |
| `CYODA_KEEPALIVE_INTERVAL` | `10` | Seconds between server keep-alive pings to each compute member; also the transport keepalive idle time |
| `CYODA_KEEPALIVE_TIMEOUT` | `30` | Seconds of inbound silence or write stall before a compute member is evicted; also the transport keepalive ack timeout |
| `CYODA_RETRY_FIXED_NUM_RETRIES` | `3` | Retries after the first try when `retryPolicy` is `FIXED` or unset. |
| `CYODA_CALLOUT_RESPONSE_TIMEOUT_MS` | `30000` | Answer limit when the callout sets no `responseTimeoutMs`. |
| `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS` | `60000` | Upper bound on `responseTimeoutMs`; workflow import refuses more. |
| `CYODA_CALLOUT_ENDPOINTS_FILE` | (none) | YAML file with the operator's list of endpoints (§6.7), read once at startup; startup fails when it is missing, empty or wrong. Every node of a cluster needs the same list. |
| `CYODA_CALLOUT_READY_TIMEOUT_MS` | `20000` | The ready budget: how long one callout waits, over all its tries, for endpoints to be ready (§4.3). Must be `>= 1`; startup fails otherwise. |
| `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES` | `10485760` | Ceiling on the answer to a compute member's callback, which is held in memory while the transaction is held. A larger answer fails the callback with `413 JOINED_RESPONSE_TOO_LARGE` and is never sent in part. Must be `> 0`; startup fails otherwise. |
| `CYODA_CALLOUT_JOINED_MAX_WAITERS` | `128` | How many of a compute member's callbacks may queue for one transaction's gate behind the one holding it; past it a callback is refused with a retryable `503 TOO_MANY_JOINED_REQUESTS`. A paused callback resuming takes a place in the queue and is never refused. Must be `> 0`; startup fails otherwise. |

### Cluster

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_CLUSTER_ENABLED` | `false` | Enable multi-node cluster mode |
| `CYODA_NODE_ID` | (none) | Stable unique node identifier (required if cluster enabled) |
| `CYODA_NODE_ADDR` | `http://localhost:8080` | This node's reachable HTTP address (must include scheme) |
| `CYODA_GRPC_NODE_ADDR` | (empty) | This node's gRPC endpoint advertised to peers (`host:port`, no scheme), used when a peer forwards a gRPC request to it. Empty: peers use the host of `CYODA_NODE_ADDR` with their own `CYODA_GRPC_PORT` |
| `CYODA_GOSSIP_ADDR` | `:7946` | Memberlist gossip bind address |
| `CYODA_SEED_NODES` | (none) | Comma-separated `host:port` for gossip seeds |
| `CYODA_GOSSIP_STABILITY_WINDOW` | `2s` | Wait for stable membership count after join |
| `CYODA_PROXY_TIMEOUT` | `30s` | How long a forwarded transaction request waits for the owner's answer to begin: HTTP's response headers, a unary gRPC call's response, a server-streaming gRPC call's first message; an owner that does not answer in time is `503 TRANSACTION_NODE_UNAVAILABLE`. Must be > 0 (startup fails otherwise). Also bounds one platform clock confirmation round (every peer contacted in parallel), and each status ask of `GET /platform/cluster`; half of it bounds the database check of the node that answers |
| `CYODA_HMAC_SECRET` (with `_FILE` variant) | (none) | Shared secret, hex-encoded (a value that is not valid hex is used as raw bytes), for transaction-token signing, gossip encryption and the sealed inter-node peer channel (callout hand-over, clock confirmation, cluster status). Required if cluster enabled. See §4.2 for encoding details. |
| `CYODA_DISPATCH_WAIT_TIMEOUT` | `5s` | The patience: how long one callout waits, in total, for a compute member with matching tags to exist, on a single node as in a cluster. `0` disables waiting. Must not be negative; startup fails otherwise. |
| `CYODA_DISPATCH_CONNECT_TIMEOUT` | `2s` | Time allowed to open the connection when a callout is handed over to another node; a node that cannot be connected to costs no try. Must be `> 0`; startup fails otherwise. |
| `CYODA_CALLOUT_HANDOVER_ALLOWANCE` | `30s` | What the owning node allows a callout hand-over on top of `tries left × answer limit`; also the last term of a callout's overall deadline. Must be `> 0`; startup fails otherwise. |
| `CYODA_CALLOUT_PASS_ALLOWANCE` | `30s` | How long the transaction token given to a compute member outlives its try's answer limit, and the callout token outlives the ready budget. Must be `> 0`; startup fails otherwise. |

### Platform clock

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_CLOCK_CONTROL_ENABLED` | `false` | Build a controllable clock, give it to the storage backend and to everything that reads business time, and accept `POST /platform/clock`. With `false`, `POST /platform/clock` answers `403 CLOCK_CONTROL_DISABLED` and `GET /platform/clock` answers real time at rate 1. A test feature, not for production: startup logs a WARN when it is on. The clock is instance-wide. Use the same value on every node; each change is confirmed by every node, and the nodes need synchronised real clocks. See `cyoda help config clock` |

### Scheduler

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_SCHEDULER_ENABLED` | `true` | Run the claim loop on this node |
| `CYODA_SCHEDULER_SCAN_INTERVAL` | `1s` | Claim cadence; `> 0` |
| `CYODA_SCHEDULER_MAX_RUNS` | `8` | Runs in progress per node; `>= 1` |
| `CYODA_SCHEDULER_MAX_RUNS_PER_TENANT` | `4` | Runs of one tenant per node; `1..MAX_RUNS` |
| `CYODA_SCHEDULER_HEARTBEAT_INTERVAL` | `15s` | Liveness write cadence; `> 0` |
| `CYODA_SCHEDULER_STALE_AFTER` | `2m` | Heartbeat silence before a lost-owner claim; `>= 50s + 3 × heartbeat`; the same on every node |
| `CYODA_SCHEDULER_MAX_LOST_OWNERS` | `3` | Lost owners before FAILED `OWNER_LOST_REPEATEDLY`; `>= 1` |
| `CYODA_SCHEDULER_RETRY_DELAY` | `30s` | First retry delay, doubling; `> 0` |
| `CYODA_SCHEDULER_RETRY_DELAY_MAX` | `15m` | Retry delay cap; `>= RETRY_DELAY` |
| `CYODA_SCHEDULER_SHUTDOWN_DRAIN` | `20s` | Shutdown wait for runs in progress; `>= 0` |

Startup fails on an invalid value.

### Search

| Variable | Default | Description |
|----------|---------|-------------|
| `CYODA_SEARCH_SNAPSHOT_TTL` | `1h` | How long a finished async search job stays readable; its `expirationDate` |
| `CYODA_SEARCH_REAP_INTERVAL` | `5m` | Frequency of the search **snapshot-TTL** reaper only (deletes terminal jobs past `CYODA_SEARCH_SNAPSHOT_TTL`); does not drive the stale/reclaim sweep |
| `CYODA_SEARCH_MAX_SORT_KEYS` | `16` | Max `sort`/`orderBy` keys per search request |
| `CYODA_STATS_GROUP_MAX` | `10000` | Cardinality ceiling of grouped statistics: more distinct groups is `422 GROUP_CARDINALITY_EXCEEDED`, and a request `limit` above it is `400 INVALID_LIMIT`. A value `<= 0` falls back to the default |
| `CYODA_SEARCH_ASYNC_WORKERS` | `8` | Async-search worker pool size; startup fails if `< 1` |
| `CYODA_SEARCH_ASYNC_QUEUE` | `256` | Async-search submit queue capacity beyond running workers; startup fails if `< 0` |
| `CYODA_SEARCH_ASYNC_MAX_PER_TENANT` | `CYODA_SEARCH_ASYNC_WORKERS` (`8`) | Max async-search jobs one tenant may hold in flight (queued + running) per node; `0` disables; startup fails if `< 0` |
| `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL` | `15s` | How often a running async-search executor stamps liveness and polls for cross-node cancel/terminal status; also the ticker cadence for the stale/reclaim sweep (plus a startup sweep) |
| `CYODA_SEARCH_JOB_STALE_AFTER` | `5m` | How long a `RUNNING` job may go without a heartbeat before the reaper claims it for reclaim; must be `>= 4x` the heartbeat interval |
| `CYODA_SEARCH_JOB_MAX_ATTEMPTS` | `3` | Executions an async-search job may consume (initial run + one per executor lost) before the reaper fails it instead of reclaiming it again; startup fails if `< 1` |

---

## 10. Deployment Architecture

### 10.1 Single-Node

```bash
# Direct
go build -o bin/cyoda ./cmd/cyoda
./bin/cyoda

# Docker
./scripts/dev/run-docker-dev.sh
```

The Docker script builds the binary from source, produces a local `:dev` image, and runs `deploy/docker/compose.yaml`.

### 10.2 Multi-Node Cluster

```bash
# Start a 3-node cluster with nginx load balancer
./scripts/multi-node-docker/start-cluster.sh --nodes 3
```

Architecture:

```
                    +-----------+
     Client ------->|  nginx LB |
                    +-----------+
                    /     |      \
              +------+ +------+ +------+
              |Node 1| |Node 2| |Node 3|
              +------+ +------+ +------+
                  \       |       /
                   +------+------+
                   | PostgreSQL  |
                   +-------------+
```

- **nginx:** Round-robin load balancer, with an HTTP upstream and a separate HTTP/2 upstream for gRPC. It forwards every path except `/health`, which nginx answers itself, to the node pool, including `/internal/*` — the dispatch endpoint's own AEAD authentication (§4.2) is what protects it, not the load balancer's path set. Restricting external exposure to `/api/*` is the deployment's responsibility.
- **Gossip:** Each node runs a memberlist listener (`CYODA_GOSSIP_ADDR`; port 7946 in every container). The first min(N, 3) nodes are the seeds (`CYODA_SEED_NODES`) every node joins through.
- **Shared PostgreSQL:** All nodes connect to the same PostgreSQL instance. `REPEATABLE READ` plus application-layer SI+FCW validation keep concurrent writes from different nodes consistent (see [docs/CONSISTENCY.md](CONSISTENCY.md)). Tenant isolation is each statement's `tenant_id` predicate. Row-level security is not supported: cyoda-go creates policies on the tenant tables, but does not force them, and cyoda connects as the tables' owner or as a role with `BYPASSRLS`, so they take no effect (see [docs/plugins/POSTGRES.md](plugins/POSTGRES.md)).
- **Shared secrets:** All nodes share the same HMAC secret, which signs transaction tokens, encrypts gossip and keys the dispatch AEAD (HKDF), and the same JWT signing key. That key is the bootstrap signing key: its KID, derived from its public key, is the same on every node, and it seals the issued signing key pairs held in the store.

**Scripts:**

| Script | Purpose |
|--------|---------|
| `scripts/multi-node-docker/start-cluster.sh` | Generate secrets, nginx config, docker-compose, start cluster |
| `scripts/multi-node-docker/stop-cluster.sh` | Stop and clean up cluster containers |

The start script:
1. Generates secrets once, persists to `.env` (reused on restart)
2. Builds the binary and a local image
3. Generates nginx config with upstream entries for N nodes
4. Generates `docker-compose.generated.yml` with N node services, nginx, a `grafana/otel-lgtm` backend and, for the default `postgres` profile, PostgreSQL (the `sqlite` and `memory` profiles are single-node only)
5. Runs `docker compose up`

---

## 11. Observability

OpenTelemetry is integrated end-to-end. The OTel SDK is initialised in `internal/observability/init.go`. The meter provider always carries an OpenTelemetry → Prometheus exporter (a dedicated `prometheus.Registry` served at `/metrics`); when `CYODA_OTEL_ENABLED=true` it additionally carries an OTLP `PeriodicReader` and the OTLP trace exporter. Thus `/metrics` exposes application metrics with no collector, while OTLP push remains opt-in. When `CYODA_OTEL_ENABLED=true`, W3C Trace Context and Baggage are installed as the global propagator; with OTel disabled no propagator is configured.

**HTTP middleware:** the whole HTTP handler is wrapped in `otelhttp.NewMiddleware` (enabled when `CYODA_OTEL_ENABLED=true`), producing a server span for every request — the generated API routes, the token, JWKS, admin, grouped-statistics, help and peer routes, and a request forwarded to its transaction's owner — and extracting upstream trace context from `traceparent` headers. The span carries no query string, which can hold a secret a client put there by mistake (`observability.HTTPMiddleware`).

**Auth metrics** are always exposed at `/metrics` when IAM runs in `jwt` mode, regardless of `CYODA_OTEL_ENABLED`: `cyoda.auth.secret_checks.refused` (`internal/auth/secret_check.go`) and the signing-key copy's `auth.signingkeys.reconcile_consecutive_failures` and `auth.signingkeys.reconcile_staleness_seconds` gauges (`internal/auth/reconcile_metrics.go`).

**Transaction manager decorator:** `TracingTransactionManager` wraps the underlying transaction manager and adds spans (`tx.begin`, `tx.commit`, `tx.rollback`, `tx.consistency_time`, `tx.savepoint`, `tx.rollback_to_savepoint`, `tx.release_savepoint`) plus metrics (`cyoda.tx.duration`, `cyoda.tx.active`, `cyoda.tx.conflicts`). This decorator is active when `CYODA_OTEL_ENABLED=true`.

**Workflow and dispatch:** spans for `workflow.execute`, `workflow.manual_transition`, `workflow.loopback`, `workflow.cascade`, `workflow.transition`; `dispatch.processor`, `dispatch.criteria` and `dispatch.function` with `cyoda.dispatch.duration`, `cyoda.dispatch.count`, `cyoda.callout.tries` and `cyoda.callout.wait.duration` metrics. These are active when `CYODA_OTEL_ENABLED=true`. Two more `cyoda.callout.*` counters are registered elsewhere and are exposed regardless of it: `cyoda.callout.handovers` on the peer router, in cluster mode, and `cyoda.callout.superseded` where a compute member's callback joins its transaction. The `cmd/cyoda/help/content/telemetry.md` help topic is the full reference.

**Scheduler:** `cyoda.scheduler.runs` and `cyoda.scheduler.run.duration` (by `outcome`), `cyoda.scheduler.runs.in_progress`, `cyoda.scheduler.claims` (by `reason`), `cyoda.scheduler.heartbeat.failures` and `cyoda.scheduler.bookkeeping.retries`, from `observability.Meter()` and so exposed at `/metrics` on every node that runs the scheduler, regardless of `CYODA_OTEL_ENABLED`; a `scheduler.run` span per run when `CYODA_OTEL_ENABLED=true`. No tenant attribute. The `cmd/cyoda/help/content/telemetry.md` help topic lists the `outcome` and `reason` values.

**Cluster membership:** `cyoda.cluster.tags.send_failures`, `cyoda.cluster.tags.lists_outstanding` and `cyoda.cluster.member.count` (live members, this node included, per lifecycle state, labelled `cyoda.cluster.member.state`; every state observed on each collection, `0` for one no member holds), registered by the gossip registry (`internal/cluster/registry/metrics.go`) from `observability.Meter()`, so exposed at `/metrics` in cluster mode regardless of `CYODA_OTEL_ENABLED`.

**Plugin-level instrumentation:** plugins are free to add their own
spans and metrics under a plugin-specific namespace. The `memory`
and `sqlite` plugins emit no plugin-level telemetry. The `postgres`
plugin registers seven `cyoda.storage.pool.*` instruments, all
labeled `backend="postgres"`: connections by state and by pool
(`main`, `scheduler`, `heartbeat`, `model`), and, for the main pool, max
connections, acquires, empty acquires, canceled acquires, acquire
duration and empty-acquire wait. It reads them from
`pgxpool.Stat()` and registers them unconditionally at `NewFactory` — pool saturation is
the dominant outage mode this instrumentation guards against, so
these are always on regardless of `CYODA_OTEL_ENABLED`, unlike the
core transaction/dispatch metrics above. Other plugins may add
detailed instrumentation scoped to their own namespace as their
hot-path semantics warrant.

**Exporter endpoint:** `OTEL_EXPORTER_OTLP_ENDPOINT` (standard OTel env var). `examples/compose-with-observability/` brings up a Grafana / Prometheus / Tempo stack via `grafana/otel-lgtm` with a dashboard provider registered for cyoda-go.

**Runtime sampler control.** The trace sampler is swappable at runtime via `POST /api/admin/trace-sampler` (requires a platform operator: `ROLE_ADMIN` in the tenant `PLATFORM`), mirroring `/api/admin/log-level`. A platform operator can toggle between 100% sampling, probabilistic sampling, and off without restarting the service. The initial sampler honors the standard OTel env vars `OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` at startup. The sampler has an effect only when `CYODA_OTEL_ENABLED=true`; with the default parent-based sampling, an upstream sampling decision is honored.

Trace context does not reach the search pipeline or outbound
external-processor calls — see §12.

---

## 12. Known Gaps

Capabilities this document's design implies but the system does not provide. Each is a known gap, not an oversight.

| Gap | What it would give |
|---------|---------|
| Commit markers (PostgreSQL plugin) | Resolve transaction commit ambiguity (L5 partition at COMMIT — see §4.5 Phase 4). A torn connection at the COMMIT of a write that a repeat could apply twice is always reported as a non-retryable `500` with a ticket: the outcome is in doubt and is never disambiguated. Only PostgreSQL answering 25P03, which proves nothing was applied, is reported as `503 STORAGE_UNAVAILABLE`. |
| Idempotency keys | Client-provided keys preventing duplicate operations on retry. No handler reads an `Idempotency-Key` header. |
| Trace propagation through the search pipeline | A unified search trace waterfall. The search packages emit no spans, and the async-search goroutine starts from a fresh context, severing the parent span. |
| Outbound trace propagation to external processors | End-to-end workflow tracing. Inbound gRPC trace context is extracted and dispatches are wrapped in spans, but no `traceparent` is injected into the dispatched CloudEvent or the peer-forward request. |
| Migration-runner retry tolerance for a deadlock-killed advisory lock | Being able to use `CREATE INDEX CONCURRENTLY` for an index added on an already-populated table without deadlocking the concurrent multi-node boot path. The migration runner holds one session-level advisory lock for a migrator's entire run with no retry on a `SQLSTATE 40P01` from a lock cycle against `CONCURRENTLY`'s own multi-phase wait, so `entities`' migration `000008` uses a plain `CREATE INDEX` (writer-blocking for the build's duration) instead — see `docs/plugins/POSTGRES.md`. Every later migration that builds an index on a populated table takes the same exception for the same reason; every index-on-populated-table migration hits this choice until the gap closes. |

---

## 13. Design Decisions Log

### DD-1: HMAC Token + Separate UUID

**Context:** How to route requests to the correct transaction-owning node.

**Decision:** HMAC-signed opaque token — a **pass** — containing `{nodeID, txRef, expiresAt}` plus the callout it was minted for and that try's fencing number. The `txRef` is a separate UUID used as a key into the owner's local transaction map. The `nodeID` is extracted locally (no network call) for routing.

**Rationale:** The token is opaque to clients. HMAC verification is a CPU-local operation. No distributed registry lookup is needed for routing decisions, and because the callout and the number ride under the same signature, the node that routes the callback is also the node that can judge whether it is still current (§3.8).

### DD-2: Fencing Tokens Not Required for Transaction Ownership

**Context:** Whether to use fencing tokens to prevent stale writes from zombie transactions — two *nodes* believing they hold the same one.

**Decision:** Not required. The `pgx.Tx` single-owner property guarantees that only one goroutine on one node holds a physical PostgreSQL transaction.

**Rationale:** Fencing tokens exist to stop a process that believes it still owns a resource from writing after ownership has moved. That situation is unreachable here: a transaction is a connection, a connection has exactly one holder, and there is no mechanism by which two nodes come to hold the same one. The decision rests on that property alone — not on any liveness or expiry mechanism. If the owning node dies its connection drops and PostgreSQL rolls the transaction back; the ceilings in §3.4 bound how long an abandoned one can occupy a connection, but they are resource hygiene, not the reason fencing is unnecessary. A **compute member** that was replaced is a different case: it can still send callbacks into a transaction that is open and correctly owned, so ownership of a *callout's work* is fenced — by a number in the pass, decided in memory by the owner (§3.8).

### DD-3: Transparent Proxy

**Context:** How to handle requests that arrive at the wrong node.

**Decision:** HTTP middleware (`proxy.HTTPRouting`) uses `httputil.ReverseProxy` to transparently forward a request carrying a transaction token to the node that owns the transaction. The target node sees the original request, less hop-by-hop headers and the CORS request headers (`Origin`, `Access-Control-Request-*`), which the receiving node's CORS middleware owns. A gRPC entity call carrying a token is forwarded the same way by the transaction-routing interceptor (`internal/grpc/txroute_interceptor.go`).

**Rationale:** Minimizes client complexity. The client does not need to know about cluster topology. The proxy is a standard reverse proxy pattern with connection pooling.

### DD-4: Gossip Over PostgreSQL for Registry

**Context:** How nodes discover each other.

**Decision:** HashiCorp memberlist (SWIM gossip) instead of a PostgreSQL-backed registry table.

**Rationale:** Gossip detects a failed node within seconds, requires no additional infrastructure, and scales to the target cluster size (2-20 nodes). A PostgreSQL registry would add polling latency and another failure mode on the critical path.

### DD-5: Operator-Assigned Node IDs

**Context:** How to identify nodes.

**Decision:** Node IDs are stable strings assigned by the operator via `CYODA_NODE_ID`, not auto-generated UUIDs.

**Rationale:** Stable IDs survive restarts, simplify log correlation, and make cluster configuration deterministic. Docker scripts generate them as `node-1`, `node-2`, etc.

### DD-6: Random Peer Selection

**Context:** How to pick among multiple peers with matching compute tags.

**Decision:** `RandomSelector` -- uniform random selection from the alive candidates, applied repeatedly to produce the order in which the owner's loop asks them. Each peer is asked at most once per pass.

**Rationale:** Simple, stateless, no coordination needed. Load balancing across peers is acceptable for the expected cluster size. More sophisticated strategies (round-robin, least-loaded) can be added by implementing the `PeerSelector` interface, which decides order only — whether a peer is asked at all, and what its answer costs, is the owner's loop's (§4.3).

### DD-7: Tag Lists Beside Gossip Metadata

**Context:** How to find which node has a compute member with the required tags.

**Decision:** Each node announces a tag-list version in its gossip metadata and sends the list itself, organized per tenant, to each peer over memberlist's reliable channel; a peer that is behind fetches it.

**Rationale:** Avoids a centralized registry. Tag lookups are local memory reads. memberlist caps node metadata at 512 bytes, which a handful of tenants exceeds; the reliable channel has no size limit, and the announced version makes a lost message detectable.

### DD-8: HTTP for Dispatch Forwarding

**Context:** What protocol to use for cross-node dispatch forwarding.

**Decision:** HTTP POST to `/internal/dispatch/callout` (single route for every callout kind, discriminated by `Kind` in the request body), authenticated and encrypted with AES-256-GCM AEAD (PeerAuth interface, AEADPeerAuth impl). The AEAD key is HKDF-derived from `CYODA_HMAC_SECRET`; the forwarder and handler share a `PeerAuth` seam, so peer authentication can change without changing the dispatch logic.

**Rationale:** Reuses the existing HTTP infrastructure. The dispatch payload is a single request-response pair (not a stream), making HTTP a natural fit. AEAD gives integrity, confidentiality and replay resistance (via timestamp skew + nonce cache) in one primitive. Identity is cluster-scoped rather than per-node; making it per-node is a change behind the `PeerAuth` seam, not a protocol change.

### DD-9: Event-Driven Wait for Missing Compute Members

**Context:** What to do when no compute member matches the required tags.

**Decision:** The owner's loop waits on change signals — the local member registry's and the cluster registry's `Changed()` channel, closed and replaced on every change — for up to `CYODA_DISPATCH_WAIT_TIMEOUT` (default 5s) in total per callout, in single-node and cluster mode alike. `0` disables waiting.

**Rationale:** Compute members may be joining or reconnecting; a brief wait avoids spurious failures. A signal wakes the callout the moment a member appears and costs nothing while nothing changes. The allowance is per callout, not per wait, so a callout's worst-case duration is known when it starts.

### DD-10: Store Entity IDs Only in Search Results

**Context:** What to store in async search result tables.

**Decision:** Only entity IDs are stored. Entity data is re-fetched from the entity store when results are read.

**Rationale:** Keeps the results table compact. Each page reads its entities at the job's `pointInTime` (`GetAsAt`), so every page shows them as they were at that instant, however long after the search it is read.

### DD-11: pointInTime Always Populated

**Context:** Whether `pointInTime` should be optional on search jobs.

**Decision:** Always populated. If the client does not supply one, the service takes a fresh consistency time (§4.7) from the store; a supplied one must be at or before it.

**Rationale:** Ensures search results are deterministic and final: a consistency time includes every save already confirmed, and no later save can be dated at or before it. Repeated reads at the same `pointInTime` return the same set. Eliminates an entire class of bugs around "what time was this search as of?"

### DD-12: TTL-Based Cleanup in Every Plugin

**Context:** How to clean up expired search jobs.

**Decision:** Background reaper goroutine with configurable interval and TTL. Every plugin implements `ReapExpired`.

**Rationale:** Consistent behavior regardless of storage backend. The postgres plugin deletes expired jobs and lets `ON DELETE CASCADE` on the results foreign key remove their results; the sqlite plugin deletes the results and then the jobs in one transaction; the in-memory plugin scans and deletes. All are driven by the same configuration variables.

---

## 14. Non-Functional Limits and Design Boundaries

This section describes where Cyoda-Go is expected to encounter limits. These are not bugs — they are the explicit trade-offs of the architecture. Understanding them is essential for sizing, capacity planning, and deciding when Cyoda-Go is the right tool vs. a horizontally scalable alternative like Cyoda Cloud.

### 14.1 Horizontal Scalability

**Design boundary:** Cyoda-Go targets small clusters — the design point DD-4 states is 2–20 nodes. It is not limitlessly horizontally scalable.

| Dimension | Scaling Behavior | Limit |
|-----------|-----------------|-------|
| **Node count** | No compute capacity of its own: compute capacity is the compute members connected, whichever nodes they connect to. No improvement in write throughput — all writes go through PostgreSQL. | No hard limit is enforced. The upper end of DD-4's range is a judgement, not a derived bound; what does rise with cluster size is the probability that a request lands on a node other than the transaction owner and has to be proxied. |
| **Write throughput** | Bounded by PostgreSQL `REPEATABLE READ` + application-layer SI+FCW validation (see §3.7). A transaction holds a `pgx.Tx` for its full duration, including external compute phases — except across a `COMMIT_BEFORE_DISPATCH` boundary without `startNewTxOnDispatch`, where no connection is held during the callout. | Single PG instance is the bottleneck. Main pool default is 25 per node (44 connections per node with the scheduler, heartbeat and model pools); with 10 nodes that's 250 concurrent transactions and 440 PG connections. Long-held transactions reduce effective throughput. |
| **Read throughput** | Scales with node count for non-transactional reads (entity queries, search). Each node can serve reads independently from PG. | Bounded by PG read capacity. A model-wide read at a point in time costs more, the more entities have changed since (§4.7). |
| **Compute throughput** | Scales with compute member count across the cluster. Each node can host multiple compute members. Cross-node dispatch adds one HTTP hop. | Bounded by compute member availability per tag. If only one node has a member for a given tag, that node is the bottleneck for that tag. |

**Contrast with Cyoda Cloud:** Cyoda Cloud stores its data in Cassandra, a distributed database with no single-node write bottleneck. The open-source cyoda-go binary trades unlimited write scalability for simpler operational requirements (a single primary PostgreSQL — or none at all, with the memory or sqlite plugins).

### 14.2 Transaction Timing and Duration

**Design boundary:** Transactions are held open for the full workflow execution, including external compute phases.

| Constraint | Value | Consequence |
|------------|-------|-------------|
| **PG statement timeout** | Default 5m (`CYODA_POSTGRES_STATEMENT_TIMEOUT`) | PostgreSQL aborts any single statement that exceeds it. The abort is **not** retryable — re-running the statement would exceed the same ceiling — so it surfaces as a `500` with a ticket, not a `503` (§3.4). Async-search scans run under their own `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` (default 30m) and fail the job instead. |
| **PG idle-in-transaction timeout** | Default 5m (`CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT`) | PostgreSQL aborts a transaction whose connection sits idle past it — which is what a transaction waiting on an external callout is doing. It bounds each idle gap inside a transaction, not the transaction's total lifetime; the callout deadline below must fit under it. |
| **Pool acquire timeout** | Default 10s (`CYODA_POSTGRES_ACQUIRE_TIMEOUT`) | An operation that cannot get a connection within it fails fast with `503 STORAGE_UNAVAILABLE` rather than queueing behind a saturated pool. Applies to an operation that opens a transaction — every entity create, update, patch and delete, a schema extension and a model unlock (on the model pool), and an async search's scan and result writes (whose job records `STORAGE_UNAVAILABLE`) — and to one needing a *second* connection while the caller's transaction holds one: a point-in-time read, a model read (on the model pool), an async-search job record or a key-value statement issued inside a transaction. A statement issued outside a transaction is not bounded — an entity read, list, search, statistics or change-history read, an audit read, and any other model, workflow, message or key-value read or write — so ordinary pool contention does not fail it; it waits until a connection is returned or the client disconnects. |
| **Connection hold time** | Duration of entire flow chain (BEGIN → workflow → compute dispatch → callbacks → COMMIT) | Each in-flight transaction consumes one PG connection for its full lifetime. With 25 connections per node and 10 nodes, the cluster supports ~250 concurrent transactions. |
| **Proxy timeout** | Default 30s (`CYODA_PROXY_TIMEOUT`) | A request forwarded to the transaction's owner fails with `503 TRANSACTION_NODE_UNAVAILABLE` when the owner's answer does not begin within it: the response headers on HTTP, the response of a unary gRPC call, the first message of a server-streaming gRPC call. Not retryable once the request may have been sent: the owner may have run it. |
| **Callout deadline** | tries × answer limit + patience + hand-over allowance, plus the ready budget and the pauses when an endpoint matches; 155s and 176.75s at the defaults | Fixed when the callout starts. No try or hand-over begins after it and one in progress is cut off at it, so the *time* a callout can take is bounded even though a lost hand-over answer can make the number of tries exceed the setting (§4.3). |
| **Hand-over answer wait** | tries left × answer limit + `CYODA_CALLOUT_HANDOVER_ALLOWANCE`, never past the callout deadline | The owner's wait for a peer's sealed answer. `CYODA_DISPATCH_CONNECT_TIMEOUT` (2s) bounds opening the connection only. |
| **Compute member response timeout** | Per-callout `responseTimeoutMs` (default `CYODA_CALLOUT_RESPONSE_TIMEOUT_MS`, 30s) | The answer limit of one try: a member that does not answer within it ends that try, and whether another member is tried depends on the failure kind (§4.3). Bounded at import by `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS` (60s), but not against the idle-in-transaction ceiling — a callout deadline above it means PostgreSQL aborts the transaction first (§3.4). |

**Expected bottleneck:** The dominant limit is long-running compute phases holding PG connections. A processor that runs for N seconds holds one connection for at least N seconds, so a node's concurrent-transaction ceiling is its pool size and its throughput is that ceiling divided by processor duration.

**Mitigation: `COMMIT_BEFORE_DISPATCH`.** This is the **primary connection-pool-pressure mitigation** for slow processors (§5.4). The engine splits the cascade into two transactions around the processor: `TX_pre` flushes the pre-callout entity state and commits **before** dispatch, releasing the PG connection for the duration of the external compute. By default the processor runs outside any transaction, and `TX_post` opens on the same node when the processor returns, reapplies the result via `CompareAndSave`, and commits. The PG connection hold time collapses from "full cascade duration" to "`TX_pre.Commit` time + `TX_post` apply-result time", which is independent of processor wall-clock — so throughput stops scaling inversely with processor duration. With `startNewTxOnDispatch`, `TX_post` opens before the dispatch so the processor can call back into it, and its connection is held for the processor's run. Trade-offs: cascade atomicity is broken at the segment boundary (entity becomes publicly observable in pre-callout state; engine cannot rollback if `TX_post` aborts); processor must be idempotent (retries re-dispatch); a CAS conflict at segment continuation answers `412 ENTITY_MODIFIED` naming the entity on every write route — a create, an update, a collection create or a collection update, which fails whole. See `docs/CONSISTENCY.md` §10 for the full author-facing contract. `ASYNC_NEW_TX` (savepoint mode) does **not** relieve connection-pool pressure — it still holds the parent connection through the processor; it only changes failure semantics (savepoint rollback vs. cascade abort). For slow external work, prefer `COMMIT_BEFORE_DISPATCH`.

### 14.3 Data Volume Limits

| Dimension | Limit | Reason |
|-----------|----------------|--------|
| **Entity size** | 10 MB per request body | Enforced by the entity handler. Entity data is stored as JSONB in PostgreSQL; large entities degrade query performance and increase replication lag. |
| **Entities per model** | Bounded by PostgreSQL | `entities` keeps one row per entity ever created, deleted ones included. A model-wide read reads every entity its condition selects; at a point in time it also reads the versions of the entities changed since (§4.7). |
| **Entity version history** | Unbounded (append-only) | The `entity_versions` table grows monotonically. No built-in compaction or archival. Long-lived entities with frequent updates accumulate large version histories. |
| **Search result sets** | Bounded by re-fetch cost | Async search stores entity IDs, not data, so the results table stays compact. Entity data is re-fetched on read, so page retrieval cost scales with page size × entity fetch cost. |
| **In-memory mode** | Process heap | Single-node standalone only (not multi-node compatible). All entities, versions, models and search results are held in process memory. Intended for rapid development and agentic application engineering, not production data volumes. |

### 14.4 Fault Tolerance and Reliability

| Scenario | Behavior | Recovery |
|----------|----------|----------|
| **Node crash** | PG rolls back all open transactions on that node. Gossip detects failure within seconds. Other nodes see `TRANSACTION_NODE_UNAVAILABLE` for in-flight tokens. | Automatic. Clients retry with new transactions on surviving nodes. No data loss (uncommitted work was never durable). |
| **Node crash with scheduled runs in progress** | Its tasks stay `RUNNING` under the dead owner. A task whose unsafe processor may have been dispatched carries a mark. | Automatic after `CYODA_SCHEDULER_STALE_AFTER`: another node claims the tasks as lost owners. A marked task ends FAILED `UNSAFE_WORK_NOT_COMPLETED`, and one that committed part of its cascade ends FAILED `STOPPED_AFTER_PARTIAL_COMMIT`; the others run again, until `CYODA_SCHEDULER_MAX_LOST_OWNERS` losses or their `timeoutMs` end them FAILED. |
| **Node network partition (from cluster)** | Partitioned node continues operating if it can reach PG. Other nodes cannot proxy to it. Transactions owned by the partitioned node continue normally if PG link is up. | Gossip re-merges when partition heals. Outstanding tokens for the partitioned node fail on other nodes. |
| **Node partition from PostgreSQL** | PG rolls the node's open transactions back once `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` elapses or TCP detects the dead connection. Node detects dead connection on next PG operation. | Node must reconnect to PG. All in-flight work is lost (rolled back). Clients get errors and retry. |
| **PostgreSQL failure** | All nodes lose write capability simultaneously. No new transactions can begin. Existing transactions cannot commit. | Requires PG recovery (HA failover, restart). Cyoda-Go nodes reconnect automatically via pgx pool. |
| **Compute member disconnect** | A callout in flight on the member is classified: given to another member when that is safe — the hand-off had not been made, or the callout is repeat-safe — and failed with `COMPUTE_MEMBER_DISCONNECTED` otherwise. The member's tag list is republished to peers within seconds, and the local change signal wakes any callout waiting for a member. | Automatic if other members exist. If no member for the tag, callouts fail once the patience is used up. |
| **nginx LB failure** | All external traffic stops. Nodes are healthy but unreachable. | LB must be restored. Nodes continue gossiping and can handle direct traffic if clients bypass the LB. |

**Single point of failure:** PostgreSQL. If PG is down, the cluster is effectively down for writes. This is by design — PG is the consistency authority. HA PostgreSQL (streaming replication with automatic failover) is the recommended mitigation.

**No split-brain:** The `pgx.Tx` single-owner property ensures that no two nodes can commit the same transaction. PostgreSQL `REPEATABLE READ` plus the application-layer SI+FCW validation (§3.7) catches conflicting concurrent writes from different transactions. There is no application-level consensus needed because PG is the sole arbiter.

### 14.5 Consistency Guarantees and Caveats

| Guarantee | Strength | Caveat |
|-----------|----------|--------|
| **Read-your-own-writes** | Strong (within a transaction) | Every plugin: a read in a transaction sees that transaction's own writes (PostgreSQL through its one `pgx.Tx`; memory and sqlite through the transaction's write buffer). Across transactions, reads are snapshot-isolated. |
| **Snapshot isolation** | Strong (SI+FCW across all plugins; see §3.7 and [docs/CONSISTENCY.md](CONSISTENCY.md)) | Commit-time conflict detection may abort with `ErrConflict` (40001 / 40P01 on PostgreSQL). The application retries. Under high contention, retry storms are possible. |
| **Cross-node consistency** | Strong (PG is the authority) | All nodes share the same PG instance. There is no eventual consistency between nodes — they all see the same data at the same isolation level. Cluster membership and the per-node compute-tag lists are eventually consistent; they converge within seconds. |
| **Temporal consistency** | Strong (point-in-time queries) | `GetAsAt` returns the entity as it was at a specific timestamp. A revision is dated at its transaction's commit instant, and a point-in-time read is refused unless its instant is at or before the consistency time, so every answer is final (§4.7, `docs/CONSISTENCY.md` §1a). Resolution is bounded by PG clock precision (microsecond). |
| **Commit ambiguity** | **Gap** (§12) | If the network partitions between Node A and PG at COMMIT time, Node A cannot determine whether PG committed or not. The client may see a false failure for a transaction that actually committed. |
| **Idempotency** | **Gap** (§12) | Client retries after timeout may create duplicate entities. There is no built-in idempotency key mechanism; clients must handle deduplication at the application level. |

### 14.6 Operational Limits

| Parameter | Default | Hard Limit | Notes |
|-----------|---------|------------|-------|
| PG connections per node | 44: 25 main + 10 scheduler + 1 heartbeat + 8 model | Configurable (`CYODA_POSTGRES_MAX_CONNS`, `CYODA_POSTGRES_SCHEDULER_CONNS`, `CYODA_POSTGRES_MODEL_CONNS`; the heartbeat pool is fixed at 1), bounded by PG `max_connections` | Each in-flight transaction holds one main-pool connection; a write that extends a model also holds a model-pool connection for one short transaction. |
| Gossip metadata size | Depends on `CYODA_NODE_ID`, `CYODA_NODE_ADDR`, `CYODA_GRPC_NODE_ADDR`; measured against the limit at startup | memberlist `MetaMaxSize` = 512 bytes | Identity, a list version and the lifecycle state only; tenants and tags travel by reliable message and are unbounded. A node whose identity does not fit refuses to start. Alert on `cyoda.cluster.tags.lists_outstanding` staying non-zero. |
| Search snapshot TTL | 1 hour | Configurable | Snapshots older than TTL are reaped. Increase for long-running batch workflows. |
| Idle gap in a transaction (PostgreSQL) | 5 minutes | Configurable | Enforced by PostgreSQL via `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT`; bounds each idle gap, not total lifetime. The callout deadline must fit under it (§4.3). |
| Max cascade depth | 100 | Hardcoded | Total cascade steps across all states in one engine invocation. |
| Max visits to one state per cascade | 10 | Configurable (`CYODA_MAX_STATE_VISITS`) | Prevents infinite loops in workflow cascading. Increase for deeply nested state machines. |
| Scheduled runs per node | 8 (4 per tenant) | Configurable | `CYODA_SCHEDULER_MAX_RUNS`, `CYODA_SCHEDULER_MAX_RUNS_PER_TENANT`. On PostgreSQL each run in progress may hold one main-pool connection for its entity transaction. |
| HTTP body limit | 10 MB | Hardcoded in entity handler | Increase requires code change. |
| gRPC keep-alive interval | 10 seconds | Configurable | Shorter intervals detect compute member failure faster but increase network overhead. |
| Dispatch wait timeout | 5 seconds | Configurable | One allowance in total per callout: how long a callout waits for a compute member with matching tags to exist, on a single node as in a cluster. Event-driven — a signal wakes the wait the moment a member appears, no polling. `0` disables waiting. |
