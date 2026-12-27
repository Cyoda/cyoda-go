package postgres

import (
	"context"
	"fmt"

	spi "github.com/cyoda/cyoda-go-spi"
	"go.opentelemetry.io/otel"
)

func init() { spi.Register(&plugin{}) }

type plugin struct{}

func (p *plugin) Name() string { return "postgres" }

func (p *plugin) ConfigVars() []spi.ConfigVar {
	return []spi.ConfigVar{
		{Name: "CYODA_POSTGRES_URL", Description: "PostgreSQL connection string", Required: true},
		{Name: "CYODA_POSTGRES_MAX_CONNS", Description: "Max pool connections", Default: "25"},
		{Name: "CYODA_POSTGRES_MIN_CONNS", Description: "Min pool connections", Default: "5"},
		{Name: "CYODA_POSTGRES_MAX_CONN_IDLE_TIME", Description: "Max idle time before closing connection", Default: "5m"},
		{Name: "CYODA_POSTGRES_AUTO_MIGRATE", Description: "Run embedded SQL migrations on startup", Default: "true"},
		{Name: "CYODA_POSTGRES_STATEMENT_TIMEOUT", Description: "Maximum run time for a single SQL statement; 0 disables", Default: "5m"},
		{Name: "CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT", Description: "Maximum time a connection may sit idle inside an open transaction; 0 disables", Default: "5m"},
		{Name: "CYODA_POSTGRES_ACQUIRE_TIMEOUT", Description: "Maximum wait for a free pooled connection before failing with 503, for an operation that opens a transaction or needs a second connection inside one; a statement outside a transaction waits instead; 0 disables", Default: "10s"},
		{Name: "CYODA_POSTGRES_MIGRATE_LOCK_TIMEOUT", Description: "Maximum lock wait during schema migration; 0 disables", Default: "5m"},
		{Name: "CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT", Description: "Statement ceiling for async search scans; 0 disables", Default: "30m"},
		{Name: "CYODA_POSTGRES_SCHEDULER_CONNS", Description: "Connections in the scheduler's own pool (claims, run bookkeeping, async-search heartbeats); at least 2. The scheduler heartbeat has one more of its own", Default: "10"},
		{Name: "CYODA_POSTGRES_MODEL_CONNS", Description: "Connections in the model store's own pool (model reads, schema extensions, model administration); extensions use at most half; at least 2", Default: "8"},
		{Name: "CYODA_POSTGRES_ENTITY_PERIODS", Description: "Keep a table with the period of every replaced entity version, which makes counts and statistics at an old instant fast; needs the extension btree_gist. Fixed when the schema is created", Default: "true"},
		{Name: "CYODA_SCHEMA_SAVEPOINT_INTERVAL", Description: "A model's schema-extension deltas per savepoint; bounds how many deltas a read of the model folds", Default: "64"},
	}
}

func (p *plugin) NewFactory(
	ctx context.Context,
	getenv func(string) string,
	opts ...spi.FactoryOption,
) (spi.StoreFactory, error) {
	cfg, err := parseConfig(getenv)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}

	pool, err := newPool(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}

	if err := ensureSchema(ctx, pool, cfg.AutoMigrate, cfg.MigrateLockTimeout, cfg.EntityPeriods); err != nil {
		pool.Close()
		return nil, err
	}

	factory, err := newStoreFactory(ctx, pool, cfg, spi.ApplyFactoryOptions(opts).Clock())
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	// From here a failure closes the factory: Close stops the refresh of the
	// indexes the factory started, and closes whatever pools are open.
	if err := factory.openSchedulerPools(ctx); err != nil {
		_ = factory.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	factory.models, err = newModelPool(ctx, pool.Config(), cfg.ModelConns, cfg.AcquireTimeout)
	if err != nil {
		_ = factory.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	factory.initTransactionManager(&defaultUUIDGenerator{})
	unregister, err := registerPoolMetrics(otel.Meter(meterName), pool, &factory.sched, factory.openModelPoolOrNil)
	if err != nil {
		_ = factory.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	factory.unregisterMetrics = unregister
	return factory, nil
}
