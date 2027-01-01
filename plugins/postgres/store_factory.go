package postgres

import (
	"context"
	"fmt"
	"sync"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/jackc/pgx/v5/pgxpool"
)

// StoreFactory implements spi.StoreFactory backed by PostgreSQL.
type StoreFactory struct {
	pool              *pgxpool.Pool
	cfg               config              // plugin config; threaded into stores that read config fields (e.g. modelStore)
	tm                *TransactionManager // may be nil if transactions not configured
	applyFunc         ApplyFunc           // set via SetApplyFunc; folds the schema extension log and checks each extension
	unregisterMetrics func()              // stops the pool-stat OTel callback; nil when NewStoreFactory/newStoreFactoryWithConfig built this factory outside Plugin.NewFactory
	// uuids is the id generator the transaction manager carries, mirrored
	// here whenever the manager is wired in (setTransactionManager) so that
	// StateMachineAuditStore.Record can read it without going through the
	// TransactionManager (see spi.StateMachineAuditStore).
	uuids spi.UUIDGenerator
	// sched holds the scheduler's own pools (scheduler_pool.go), opened on
	// first use and closed by Close.
	sched schedulerPools
	// models is the model store's own pool (model_pool.go), opened by
	// Plugin.NewFactory or on first use (modelPool), and closed by Close.
	// modelsMu guards it and modelsClosed.
	modelsMu     sync.Mutex
	models       *modelPool
	modelsClosed bool
	// keys caches each tenant's marker key; see tenantKeys. The factory owns
	// it from construction and never replaces it: its entity stores use it
	// for their non-transactional writes, and InitTransactionManager hands
	// the same cache to the manager it builds.
	keys *tenantKeys
	// indexes is the answer of which expressions the indexes on entities
	// serve (indexLookup), shared by the factory's entity stores.
	// stopIndexRefresh stops its refresh, which every factory runs from its
	// creation (newStoreFactoryWithKeys) until Close.
	indexes          *indexLookup
	stopIndexRefresh func()
	// periods is the database's installation mode: whether it has the table
	// entity_periods. Read from the database at construction, never from the
	// configuration; the entity stores and the transaction manager get it from
	// here.
	periods bool
	// clock is the business clock given by spi.WithClock: the time of commit
	// stamps, consistency times, placeholder dates and the retention and
	// reaping cutoffs. nil — production — leaves those on the database clock
	// (and the cutoffs on the process clock), as they were before the option
	// existed. Liveness never reads it.
	clock spi.Clock
}

// ApplyFunc replays opaque SchemaDeltas, in order, onto a base schema in
// one call and returns the new schema bytes; an empty list re-encodes base.
// The composition root (app/app.go) passes schema.ApplyMany, which decodes
// and encodes the schema once per call, so the fold makes one call for the
// whole log after the savepoint.
type ApplyFunc func(base []byte, deltas []spi.SchemaDelta) ([]byte, error)

// NewStoreFactory creates a new PostgreSQL-backed StoreFactory. The
// factory is configured with defaults equivalent to parseConfig on an
// empty environment — callers that need non-default config (e.g. a
// custom SchemaSavepointInterval) should use newStoreFactoryWithConfig.
// Like every constructor it reads which expressions the indexes on entities
// serve, so pool's schema must be migrated, and reads them again every 60
// seconds until Close (newStoreFactoryWithKeys). Close also closes pool.
func NewStoreFactory(ctx context.Context, pool *pgxpool.Pool) (*StoreFactory, error) {
	return newStoreFactoryWithKeys(ctx, pool, defaultStoreConfig(), newTenantKeys())
}

// newStoreFactoryWithConfig is the config-aware constructor used by
// Plugin.NewFactory (production) and internal test fixtures that need
// to override SchemaSavepointInterval or other config-driven behavior.
// It is unexported intentionally: the production entry point runs
// through parseConfig → plugin → here, and test packages import the
// same internal-test helpers; no external caller needs to synthesize
// a full config.
func newStoreFactoryWithConfig(ctx context.Context, pool *pgxpool.Pool, cfg config) (*StoreFactory, error) {
	return newStoreFactoryWithKeys(ctx, pool, cfg, newTenantKeys())
}

// newStoreFactoryWithKeys builds a factory around an existing tenant-key
// cache. Every constructor goes through it, so a factory has exactly one
// cache from the start. A test that pairs a factory with a transaction
// manager it built on its own passes the manager's cache here.
//
// It reads which expressions the indexes on entities serve (loadIndexLookup)
// and the installation mode (hasEntityPeriods) through pool, and fails when a
// read fails. Then it starts the refresh of the indexes, which Close stops.
func newStoreFactoryWithKeys(ctx context.Context, pool *pgxpool.Pool, cfg config, keys *tenantKeys) (*StoreFactory, error) {
	indexes, err := loadIndexLookup(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("create the store factory: %w", err)
	}
	periods, err := hasEntityPeriods(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("create the store factory: %w", err)
	}
	return &StoreFactory{
		pool: pool, cfg: cfg, keys: keys, periods: periods,
		indexes: indexes, stopIndexRefresh: indexes.refresh(pool),
	}, nil
}

// defaultStoreConfig returns the config values produced by parseConfig
// when every env var is unset. It is the "no knobs touched" baseline
// used by NewStoreFactory and test fixtures that don't care about
// config-driven behavior.
func defaultStoreConfig() config {
	// Match parseConfig defaults (URL is unused at this layer; the pool
	// is constructed separately).
	return config{
		MaxConns:                25,
		MinConns:                5,
		SchemaSavepointInterval: defaultSchemaSavepointInterval,
		// A zero ceiling reads as "disabled" to every consumer of these fields,
		// so the baseline carries the shipped defaults rather than zero values.
		StatementTimeout:       defaultStatementTimeout,
		IdleInTxTimeout:        defaultIdleInTxTimeout,
		AcquireTimeout:         defaultAcquireTimeout,
		MigrateLockTimeout:     defaultMigrateLockTimeout,
		SearchStatementTimeout: defaultSearchStatementTimeout,
		SchedulerConns:         defaultSchedulerConns,
		ModelConns:             defaultModelConns,
		EntityPeriods:          defaultEntityPeriods,
	}
}

// SetApplyFunc installs the apply function the model store folds the
// extension log with and checks each extension against; ExtendSchema
// refuses to run without it. It may be called at most once —
// typically at factory-construction time in app/app.go.
// Calling it twice is a programmer error (panic).
//
// The parameter is the unnamed function type (not postgres.ApplyFunc)
// so that an interface type-assertion in app/app.go can satisfy the
// setter uniformly across plugins whose named ApplyFunc types differ.
// Values of postgres.ApplyFunc are assignable to this parameter because
// the underlying signatures are identical.
func (f *StoreFactory) SetApplyFunc(fn func(base []byte, deltas []spi.SchemaDelta) ([]byte, error)) {
	if f.applyFunc != nil {
		panic("postgres: SetApplyFunc called twice")
	}
	f.applyFunc = ApplyFunc(fn)
}

// setTransactionManager wires tm into the factory, setting both tm and
// uuids (mirrored from tm.uuids so StateMachineAuditStore.Record can read
// the generator without going through the TransactionManager), and gives tm
// the factory's installation mode. Called by
// InitTransactionManager at construction time, and by test helpers that wire
// a TM of their own (e.g. NewStoreFactoryWithTMForTest); each call fully
// replaces both fields. tm must use this factory's tenant-key cache:
// InitTransactionManager builds it with that cache, and the test helpers
// build the factory around the TM's cache (newStoreFactoryWithKeys). Keep
// this unexported: there is no legitimate external caller, and opening it
// would invite a race the factory isn't designed for.
func (f *StoreFactory) setTransactionManager(tm *TransactionManager) {
	f.tm = tm
	f.uuids = tm.uuids
	tm.periods = f.periods
}

// Pool returns the underlying connection pool.
func (f *StoreFactory) Pool() *pgxpool.Pool {
	return f.pool
}

func resolveTenant(ctx context.Context) (spi.TenantID, error) {
	uc := spi.GetUserContext(ctx)
	if uc == nil {
		return "", fmt.Errorf("no user context in request — tenant cannot be resolved")
	}
	if uc.Tenant.ID == "" {
		return "", fmt.Errorf("user context has no tenant")
	}
	return uc.Tenant.ID, nil
}

// resolveRaw returns the concrete pgx querier for the given context —
// the active pgx.Tx when one is in context, otherwise the pool. Stores
// never hold the result directly; they hold a ctxQuerier that re-resolves
// on every call, so the choice tracks the call-time context rather than
// the store-construction context.
//
// The acquire deadline is deliberately NOT applied to pool.Query / Exec /
// QueryRow / CopyFrom. For Query, pgxpool holds the connection for the returned
// pgx.Rows under the same context, so a deadline there would cap statement
// execution and row iteration too — breaking search_store.go's CopyFrom of a
// whole async-search result set and every non-transactional read routed through
// this fallback. (Exec/QueryRow/CopyFrom release before returning, so the
// objection is narrower for them, but splitting the rule by method would be a
// trap for the next reader.) Bounding these properly means an explicit
// Acquire/Release restructure that reimplements what pgxpool already does
// internally, with a connection-leak failure mode of its own — and it is
// unnecessary: these statements are bounded server-side by statement_timeout,
// so the connection returns within that ceiling regardless.
//
// A context that names a transaction the manager no longer holds gets a querier
// that fails every statement, NOT the pool. The pool would run the statement
// outside the transaction the caller believes it is in and commit it on its own
// — a partial write nobody asked for. This is reachable whenever a transaction
// ends under the caller: the idle ceiling reclaiming it, a failed commit, or
// the caller committing/rolling back and then reusing the same context —
// wasCommitted tells the two SPI-visible cases apart (see its doc comment).
func (f *StoreFactory) resolveRaw(ctx context.Context) Querier {
	if f.tm != nil {
		if tx := spi.GetTransaction(ctx); tx != nil {
			pgxTx, ok := f.tm.LookupTx(tx.ID)
			if !ok {
				if f.tm.wasCommitted(tx.ID) {
					return deadTxQuerier{txID: tx.ID, sentinel: spi.ErrTxAlreadyCommitted}
				}
				return deadTxQuerier{txID: tx.ID, sentinel: spi.ErrTxNotFound}
			}
			return pgxTx
		}
	}
	return f.pool
}

// querier returns the per-call-resolving Querier used by every store whose
// statements belong to the caller's transaction when there is one.
func (f *StoreFactory) querier() Querier {
	return &ctxQuerier{factory: f}
}

// poolQuerier returns the pool-pinned Querier — same classification, no
// transaction resolution. Used by the async-search job store alone; see
// classifiedQuerier's godoc for why that record must not join the
// caller's transaction.
//
// Not joining is exactly what makes a submit issued INSIDE a transaction hold
// two connections at once, so the acquire is bounded on that path — the shared
// mechanism in unjoinedQuerier, the same one every point-in-time read takes.
// Outside a transaction (the reaper, the job goroutine's own writes) it is the
// plain unbounded pool. The heartbeat and the claim are not here: they run on
// the scheduler pool.
func (f *StoreFactory) poolQuerier() Querier {
	return unjoinedQuerier{pool: f.pool, acquireTimeout: f.cfg.AcquireTimeout, what: "async search job"}
}

// classifyFor classifies a statement error against whichever transaction the
// call was made in. Statements issued on a live transaction go through the
// transaction-scoped classifier, so a session the server has reclaimed also
// reclaims the bookkeeping Commit/Rollback will now never reach; everything else
// — the non-transactional pool path — gets the plain classification.
func (f *StoreFactory) classifyFor(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if f.tm != nil {
		if tx := spi.GetTransaction(ctx); tx != nil {
			return f.tm.classifyTxError(tx.ID, err)
		}
	}
	return classifyError(err)
}

func (f *StoreFactory) EntityStore(ctx context.Context) (spi.EntityStore, error) {
	tid, err := resolveTenant(ctx)
	if err != nil {
		return nil, err
	}
	// pool and acquireTimeout are for the paths that need a connection of their
	// own rather than the context-resolving querier: point-in-time reads, the
	// async-search scan (which raises its ceiling with SET LOCAL, searcher.go)
	// and a non-transactional compare-and-save (which takes its row lock and
	// commits the write it guards in one transaction). See the entityStore.pool
	// field godoc.
	return &entityStore{
		q:              f.querier(),
		tenantID:       tid,
		tm:             f.tm,
		pool:           f.pool,
		acquireTimeout: f.cfg.AcquireTimeout,
		keys:           f.keys,
		indexes:        f.indexes,
		clock:          f.clock,
		periods:        f.periods,
	}, nil
}

func (f *StoreFactory) ModelStore(ctx context.Context) (spi.ModelStore, error) {
	tid, err := resolveTenant(ctx)
	if err != nil {
		return nil, err
	}
	models, err := f.modelPool()
	if err != nil {
		return nil, err
	}
	return newModelStore(models, tid, f.applyFunc, f.cfg), nil
}

// KeyValueStore never joins the caller's transaction (spi.KeyValueStore
// contract): each operation is applied when it returns. Inside a transaction
// the connection acquire is bounded, so a saturated pool fails the call with
// a retryable storage-unavailable error instead of waiting without end.
func (f *StoreFactory) KeyValueStore(ctx context.Context) (spi.KeyValueStore, error) {
	tid, err := resolveTenant(ctx)
	if err != nil {
		return nil, err
	}
	return &kvStore{q: unjoinedQuerier{pool: f.pool, acquireTimeout: f.cfg.AcquireTimeout, what: "key-value"}, tenantID: tid}, nil
}

// MessageStore never joins the caller's transaction (spi.MessageStore
// contract): a message is applied when Save returns and survives a rollback.
func (f *StoreFactory) MessageStore(ctx context.Context) (spi.MessageStore, error) {
	tid, err := resolveTenant(ctx)
	if err != nil {
		return nil, err
	}
	return &messageStore{q: unjoinedQuerier{pool: f.pool, acquireTimeout: f.cfg.AcquireTimeout, what: "message"}, tenantID: tid}, nil
}

func (f *StoreFactory) WorkflowStore(ctx context.Context) (spi.WorkflowStore, error) {
	tid, err := resolveTenant(ctx)
	if err != nil {
		return nil, err
	}
	kv := &kvStore{q: f.querier(), tenantID: tid}
	return &workflowStore{kv: kv}, nil
}

func (f *StoreFactory) StateMachineAuditStore(ctx context.Context) (spi.StateMachineAuditStore, error) {
	tid, err := resolveTenant(ctx)
	if err != nil {
		return nil, err
	}
	return &smAuditStore{q: f.querier(), tenantID: tid, uuids: f.uuids}, nil
}

func (f *StoreFactory) AsyncSearchStore(_ context.Context) (spi.AsyncSearchStore, error) {
	// AsyncSearchStore is a long-lived singleton — tenant is resolved per method call,
	// not at construction. This allows app.go to obtain the store at startup with
	// context.Background() (no tenant). ReapExpired also runs without tenant context.
	return &asyncSearchStore{
		q:                      f.poolQuerier(),
		sched:                  f.schedulerQuerier("async search liveness"),
		pool:                   f.pool,
		acquireTimeout:         f.cfg.AcquireTimeout,
		searchStatementTimeout: f.cfg.SearchStatementTimeout,
		clock:                  f.clock,
	}, nil
}

// ScheduledTaskStore returns the scheduled-task store. It resolves no tenant:
// tenant-facing methods take the tenant as an argument, and ClaimDue,
// GiveBackIdle, the owner methods and the sweeps are cross-tenant. See
// scheduledTaskStore for which methods join the transaction on ctx.
func (f *StoreFactory) ScheduledTaskStore(_ context.Context) (spi.ScheduledTaskStore, error) {
	return &scheduledTaskStore{
		q:     f.querier(),
		query: unjoinedQuerier{pool: f.pool, acquireTimeout: f.cfg.AcquireTimeout, what: "scheduled task query"},
		pool:  f.pool,
		txOpen: func(txID string) bool {
			if f.tm == nil {
				return false
			}
			_, ok := f.tm.LookupTx(txID)
			return ok
		},
		sched:     f.schedulerQuerier("scheduled task"),
		heartbeat: f.heartbeatQuerier(),
	}, nil
}

// Ping implements spi.StoreFactory. It checks the main pool only; the
// scheduler pools are not consulted. After Close the pool is closed and the
// ping fails.
func (f *StoreFactory) Ping(ctx context.Context) error {
	return f.pool.Ping(ctx)
}

func (f *StoreFactory) Close() error {
	f.stopIndexRefresh()
	if f.unregisterMetrics != nil {
		f.unregisterMetrics()
	}
	f.closeSchedulerPools()
	f.closeModelPool()
	f.pool.Close()
	return nil
}

// TransactionManager implements spi.StoreFactory.
// Returns the TM configured on the factory. Errors if none was set.
func (f *StoreFactory) TransactionManager(ctx context.Context) (spi.TransactionManager, error) {
	if f.tm == nil {
		return nil, fmt.Errorf("postgres: TransactionManager not configured on StoreFactory")
	}
	return f.tm, nil
}

// newStoreFactory is the unexported constructor called by Plugin.NewFactory.
// clock is the business clock from spi.WithClock, nil when none was given; set
// before InitTransactionManager, which hands it to the manager.
func newStoreFactory(ctx context.Context, pool *pgxpool.Pool, cfg config, clock spi.Clock) (*StoreFactory, error) {
	f, err := newStoreFactoryWithConfig(ctx, pool, cfg)
	if err != nil {
		return nil, err
	}
	f.clock = clock
	return f, nil
}

// InitTransactionManager installs a TransactionManager on the factory using
// the given UUID generator. It must be called before the factory is used to
// manage transactions; until it is called, TransactionManager() returns an
// error. Calling it more than once overwrites the previous manager.
//
// The internal alias initTransactionManager (same body, unexported) remains
// for use within the package; external callers — including test packages —
// should call this exported form.
func (f *StoreFactory) InitTransactionManager(uuids spi.UUIDGenerator) {
	tm := NewTransactionManager(f.pool, uuids,
		WithAcquireTimeout(f.cfg.AcquireTimeout), withStatementTimeout(f.cfg.StatementTimeout),
		withTenantKeys(f.keys), withBusinessClock(f.clock))
	f.setTransactionManager(tm)
}

// SupportsCompositeUniqueKeys advertises composite-unique-key enforcement.
func (f *StoreFactory) SupportsCompositeUniqueKeys() bool { return true }

// initTransactionManager is the in-package alias used by Plugin.NewFactory.
func (f *StoreFactory) initTransactionManager(uuids spi.UUIDGenerator) {
	f.InitTransactionManager(uuids)
}
