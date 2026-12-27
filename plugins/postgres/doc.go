// Package postgres is the durable PostgreSQL storage plugin for cyoda-go.
//
// It ships in the stock binary alongside the memory plugin and serves
// as the reference example for the DescribablePlugin pattern
// (ConfigVars() drives --help output) and for the txID-to-physical-handle
// bridge (pgx.Tx lookup via the internal txRegistry).
//
// # Configuration
//
// Plugin-namespaced env vars, all read via the injected getenv:
//
//	CYODA_POSTGRES_URL                (required) PostgreSQL connection string
//	CYODA_POSTGRES_MAX_CONNS          default 25
//	CYODA_POSTGRES_MIN_CONNS          default 5
//	CYODA_POSTGRES_MAX_CONN_IDLE_TIME default 5m
//	CYODA_POSTGRES_AUTO_MIGRATE       default true  (runs embedded SQL migrations at startup)
//	CYODA_POSTGRES_SCHEDULER_CONNS    default 10    (scheduler's own pool; at least 2)
//	CYODA_POSTGRES_MODEL_CONNS        default 8     (model store's own pool; extensions use at most half; at least 2)
//
// Ceilings, each accepting 0 to disable. All but the acquire timeout are
// applied server-side; pgxpool.Config has no acquire-timeout field, so that
// one is a Go-side pool deadline:
//
//	CYODA_POSTGRES_STATEMENT_TIMEOUT        default 5m   max run time for one statement
//	CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT       default 5m   max idle time inside an open transaction
//	CYODA_POSTGRES_ACQUIRE_TIMEOUT          default 10s  max wait for a free pooled connection when
//	                                                     opening a transaction or a second one inside it
//	CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT default 30m  statement ceiling for async search scans
//	CYODA_POSTGRES_MIGRATE_LOCK_TIMEOUT     default 5m   max lock wait during schema migration
//
// Exceeding the acquire or idle-in-transaction ceiling is transient
// contention and surfaces as a retryable 503 STORAGE_UNAVAILABLE.
// Exceeding the statement ceiling is not: re-running the same work would
// exceed it again, so it surfaces as a 500 with a ticket.
//
// The search ceiling is neither. It applies only to async-search scans
// (see AsyncScanContext), which have no HTTP response to carry a status:
// classifyScanError wraps spi.ErrSearchCeilingExceeded, and the domain records
// the job FAILED with a fixed message that the status read serves as it is.
//
// In every case the server log names the setting that fired.
//
// Not plugin-namespaced, but read here and advertised via ConfigVars():
//
//	CYODA_SCHEMA_SAVEPOINT_INTERVAL   default 64  a model's deltas per savepoint; bounds the deltas a read folds
//
// # Migrations and context cancellation
//
// NewFactory receives a startup context with a deadline. The embedded
// SQL migrations run via golang-migrate/migrate/v4, whose m.Up() method
// does not accept a context. To honor the deadline, runMigrations runs
// m.Up() in a goroutine and signals m.GracefulStop on ctx.Done() to
// interrupt at the next migration-step boundary.
//
// # TransactionManager and RLS
//
// The plugin's TM is a lifecycle tracker over a thread-safe txRegistry
// mapping txID → pgx.Tx. TM.Begin starts a REPEATABLE READ transaction
// (snapshot isolation; first-committer-wins is layered on top in the TM),
// runs SELECT set_config('app.current_tenant', $1, true) for row-level
// security (the set_config function accepts bound parameters where
// SET LOCAL does not under pgx's extended-query protocol), and records
// the handle in the registry. Stores hold a ctxQuerier that re-resolves
// the underlying pgx.Tx on every call from the passed-in context — so
// the active tx, discovered via spi.GetTransaction(ctx), is always used
// when one is present, and the pool is used otherwise. The model store is
// the exception: it never joins a transaction on ctx (Model pool, below).
//
// # Model pool
//
// Model reads, schema extensions and model administration run on a pool of
// their own (CYODA_POSTGRES_MODEL_CONNS) with lock_timeout 0, so entity
// transactions cannot starve them, and never join a transaction on ctx: a
// read returns the latest committed model in one statement, and each
// extension commits in a short READ COMMITTED transaction of its own under
// the model row's FOR NO KEY UPDATE lock. Extensions hold at most half the
// pool's connections. See model_pool.go and modelStore.ExtendSchema.
//
// # Scheduler pool
//
// The scheduled-task store's never-joining methods, and the async-search
// heartbeat and claim, run on a pool of their own (CYODA_POSTGRES_SCHEDULER_CONNS)
// with fixed ceilings: READ COMMITTED, statement_timeout 30s,
// idle_in_transaction_session_timeout 10s, lock_timeout 2s, and a 5s acquire.
// The scheduler heartbeat has one more connection of its own. See
// scheduler_pool.go.
//
// # Tenant predicates and indexes
//
// All tenants share the tables, and PostgreSQL estimates a tenant's rows
// from the most-common-values list of tenant_id. When every tenant the last
// ANALYZE sampled is in that list, a tenant that is not (a new one, or one
// that has grown since) is estimated at one row, and every index that leads
// with tenant_id looks equally cheap for it. A statement that finds one row
// can then be planned through an index that reads all of the tenant's rows.
//
// Two forms keep a point statement on its own key:
//
//   - The point indexes of entity_versions and sm_audit_events lead with
//     entity_id or transaction_id, which the planner estimates without the
//     tenant (migration 000024).
//   - entities, unique_claims and scheduled_tasks keep tenant-first indexes
//     that serve a tenant's listings and scans, and operators add data-field
//     indexes of the same shape to entities. Their point statements state the
//     tenant as an uncorrelated subquery, tenant_id = (SELECT $1::text). The
//     planner estimates a subquery's value as it estimates any unknown
//     value, from the number of distinct tenants rather than the list, so an
//     index bound by the tenant alone is estimated at a tenant's share of the
//     table and the point index wins. With one tenant the estimate is the
//     same as for the literal. A search that finds its rows by a unique key
//     does the same (currentTenantTerm).
//
// tenant_index_plan_test.go runs the plugin's point operations for a tenant
// ANALYZE has not sampled and fails a statement that reads many more rows
// than it returns.
//
// Registration:
//
//	import _ "github.com/cyoda/cyoda-go/plugins/postgres"
package postgres
