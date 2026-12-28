package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	pgxmigrate "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric"

	spi "github.com/cyoda/cyoda-go-spi"
)

// ValidateInChunksForTest exposes validateInChunks for integration testing.
func ValidateInChunksForTest(
	tm *TransactionManager, ctx context.Context, tx pgx.Tx, tenantID spi.TenantID, sortedIDs []string, chunkSize int,
) (map[string]int64, error) {
	return tm.validateInChunks(ctx, tx, tenantID, sortedIDs, chunkSize)
}

// DropSchemaForTest exposes dropSchema (the unexported implementation) to
// _test.go files in this package and any external test packages that import
// "github.com/cyoda/cyoda-go/plugins/postgres". The export_test.go
// idiom keeps the symbol invisible to non-test compilation: the file is
// compiled only when `go test` is building the package, so production binaries
// never see DropSchemaForTest.
//
// Use this in test helpers and conformance fixtures. Never call it from
// production code.
var DropSchemaForTest = dropSchema

// MigrateDownForTest exposes migrateDown to test files via the export_test.go
// idiom, at the shipped lock-timeout default — a fixture rolls back a database
// nothing else is touching, so its lock waits are uncontended. Use only in
// tests; never in production code.
func MigrateDownForTest(pool *pgxpool.Pool) error {
	return migrateDown(pool, defaultMigrateLockTimeout)
}

// MigrateWithoutPeriodsForTest is Migrate for an installation without the
// period table.
func MigrateWithoutPeriodsForTest(pool *pgxpool.Pool) error {
	return runMigrations(context.Background(), pool, defaultMigrateLockTimeout, false)
}

// MigrateToVersionForTest applies migrations up to (or rolls back down to)
// exactly the given schema_migrations version. A backfill migration's
// behavior on pre-existing rows is only exercisable by stopping short of it,
// seeding data against the schema as it stood one version earlier, then
// migrating the one remaining step and inspecting the result — every other
// test in this package migrates an empty database, so a migration's own
// backfill logic runs against zero rows and is never actually exercised.
// It migrates in the "with" mode, and installs the extension as the production
// path does when the period table is among the steps.
// Use only in tests; never in production code.
func MigrateToVersionForTest(pool *pgxpool.Pool, version uint) error {
	db := openDB(pool, defaultMigrateLockTimeout, true)
	defer db.Close()

	driver, err := pgxmigrate.WithInstance(db, &pgxmigrate.Config{})
	if err != nil {
		return fmt.Errorf("create migration driver: %w", err)
	}
	src, err := iofs.New(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("open embedded migrations: %w", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "pgx5", driver)
	if err != nil {
		return fmt.Errorf("create migrator: %w", err)
	}
	if version >= entityPeriodsVersion {
		if err := prepareEntityPeriods(context.Background(), db, driver, m); err != nil {
			return err
		}
	}
	if err := m.Migrate(version); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("migrate to version %d: %w", version, err)
	}
	return nil
}

// BeginGuardedForTest exposes beginGuarded (tx_guard_test.go) to the external
// postgres_test package, so both test packages in this directory reach the same
// guard rather than each keeping a copy of it.
var BeginGuardedForTest = beginGuarded

// ClassifyErrorForTest exposes classifyError to allow unit-testing of the
// serialization/deadlock classification logic without requiring a live database.
var ClassifyErrorForTest = classifyError

// txResidue reports which pieces of per-transaction bookkeeping are still held
// for txID: the pgx handle in the registry, the tenant, the origin and the
// txState (which carries the read and write sets). All four must be gone once a
// transaction has ended, however it ended.
func (tm *TransactionManager) txResidue(txID string) (registry, tenant, origin, state bool) {
	_, registry = tm.registry.Lookup(txID)
	_, tenant = tm.lookupTenant(txID)
	_, origin = tm.lookupOrigin(txID)
	_, state = tm.lookupTxState(txID)
	return
}

// HasTxState reports whether the given txID has an active txState entry.
func HasTxState(tm *TransactionManager, txID string) bool {
	tm.txStatesMu.RLock()
	defer tm.txStatesMu.RUnlock()
	_, ok := tm.txStates[txID]
	return ok
}

// OriginMapLenForTest returns the number of entries currently tracked in
// tm.origins. Used by leak-detection tests to verify that Commit/Rollback's
// cleanupTx removes the per-tx origin entry — see TransactionManager.origins
// godoc for why this bookkeeping map exists (postgres rebuilds
// TransactionState at Join and cannot rely on a shared pointer).
func OriginMapLenForTest(tm *TransactionManager) int {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return len(tm.origins)
}

// TxStateForTest exposes the recording/savepoint methods needed by tests.
type TxStateForTest interface {
	RecordRead(id string, version int64)
	RecordWrite(id string, preWriteVersion int64)
	PushSavepoint(id string)
	RestoreSavepoint(id string) error
	ReleaseSavepoint(id string) error
}

// LookupTxStateForTest returns the TxStateForTest for the given txID.
func LookupTxStateForTest(tm *TransactionManager, txID string) (TxStateForTest, bool) {
	return tm.lookupTxState(txID)
}

// ReadSetVersionForTest returns the captured readSet version for the given entity, or 0 if not present.
func ReadSetVersionForTest(s TxStateForTest, entityID string) int64 {
	inner, ok := s.(*txState)
	if !ok {
		return 0
	}
	inner.mu.Lock()
	defer inner.mu.Unlock()
	return inner.readSet[entityID]
}

// WriteSetVersionForTest returns the captured writeSet version and whether it exists.
func WriteSetVersionForTest(s TxStateForTest, entityID string) (int64, bool) {
	inner, ok := s.(*txState)
	if !ok {
		return 0, false
	}
	inner.mu.Lock()
	defer inner.mu.Unlock()
	v, present := inner.writeSet[entityID]
	return v, present
}

// NewStoreFactoryForTest is NewStoreFactory for t, as newTestStoreFactory is
// newStoreFactoryWithKeys.
func NewStoreFactoryForTest(t testing.TB, pool *pgxpool.Pool) *StoreFactory {
	t.Helper()
	f, err := NewStoreFactory(context.Background(), pool)
	if err != nil {
		t.Fatalf("NewStoreFactory: %v", err)
	}
	t.Cleanup(f.stopIndexRefresh)
	return f
}

// newTestStoreFactory is newStoreFactoryWithKeys for t, which it fails when the
// factory cannot be built. The factory's refresh of the indexes stops when t
// ends. It is not closed: Close would close pool, which belongs to the test,
// and a test may build several factories over one pool.
func newTestStoreFactory(t testing.TB, pool *pgxpool.Pool, cfg config, keys *tenantKeys) *StoreFactory {
	t.Helper()
	f, err := newStoreFactoryWithKeys(context.Background(), pool, cfg, keys)
	if err != nil {
		t.Fatalf("newStoreFactoryWithKeys: %v", err)
	}
	t.Cleanup(f.stopIndexRefresh)
	return f
}

// NewStoreFactoryWithTMForTest creates a StoreFactory with the given pool and
// TransactionManager pre-wired. Use only in tests.
func NewStoreFactoryWithTMForTest(t testing.TB, pool *pgxpool.Pool, tm *TransactionManager) *StoreFactory {
	f := newTestStoreFactory(t, pool, defaultStoreConfig(), tm.keys)
	f.setTransactionManager(tm)
	return f
}

// ValidateJSONPathForTest exposes the unexported path validator so tests in
// _test packages can assert the accept/reject contract directly without
// reaching through GroupedAggregate.
var ValidateJSONPathForTest = validateJSONPath

// PoolForTest returns the underlying pgx pool for diagnostic queries (e.g.
// EXPLAIN) that don't fit any typed store method.
func PoolForTest(f *StoreFactory) *pgxpool.Pool {
	return f.pool
}

// GetPageCurrentQueryForTest and GetVersionByTransactionQueryForTest hand the
// EXPLAIN plan tests (entity_page_plan_test.go) the PRODUCTION SQL rather than
// a re-typed copy of it, so a plan assertion can only ever describe the query
// that actually runs. See getPageCurrentQuery's doc comment for why a copy is
// not good enough — those tests carry a sanctioned coverage waiver, and a
// waiver resting on a test that can silently rot is worse than no waiver.
const (
	GetPageCurrentQueryForTest          = getPageCurrentQuery
	GetVersionByTransactionQueryForTest = getVersionByTransactionQuery
)

// CountByStateCurrentFilteredQueryForTest is CountByState's filtered
// current-state statement, exported for the same reason: the index-use test
// (grouped_stats_test.go) plans the query that runs.
const CountByStateCurrentFilteredQueryForTest = countByStateCurrentFilteredQuery

// GetResultIDsQueryForTest is the exact SQL GetResultIDs executes, exported
// for the same reason as the two above: search_job_results_index_test.go's
// EXPLAIN assertion must plan the query that ACTUALLY runs, not a simplified
// re-typing of it — the real one is a CTE feeding a LEFT JOIN LATERAL, whose
// plan shape a hand-copied flat SELECT cannot stand in for.
const GetResultIDsQueryForTest = getResultIDsQuery

// GetPageAtQueryForTest is the statement of a page at an instant.
var GetPageAtQueryForTest = getPageAtQuery

// SearchCandidateIDsForTest returns the ids the pushed WHERE of filter selects,
// as of *at when at is set, before any re-check in Go, and whether the plan is
// exact. The plan and the statement are the ones Search runs, without its
// LIMIT.
func SearchCandidateIDsForTest(f *StoreFactory, ctx context.Context, tenant spi.TenantID, model spi.ModelRef, filter spi.Filter, at *time.Time) (ids []string, exact bool, err error) {
	s := &entityStore{tenantID: tenant, indexes: f.indexes, periods: f.periods}
	query, args, residual, err := s.iterateQuery(s.currentRoot(), model, filter, spi.IterateOptions{PointInTime: at})
	if err != nil {
		return nil, false, err
	}
	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEntity(rows)
		if err != nil {
			return nil, false, err
		}
		ids = append(ids, e.Meta.ID)
	}
	return ids, residual == nil, rows.Err()
}

// NewStoreFactoryWithAcquireTimeoutForTest builds a factory whose stores carry a
// custom connection-acquire deadline, so a test can observe pool saturation in
// milliseconds instead of waiting out the shipped 10s default. Test-only; the
// production path constructs its config through parseConfig.
func NewStoreFactoryWithAcquireTimeoutForTest(t testing.TB, pool *pgxpool.Pool, d time.Duration) *StoreFactory {
	cfg := defaultStoreConfig()
	cfg.AcquireTimeout = d
	return newTestStoreFactory(t, pool, cfg, newTenantKeys())
}

// NewStoreFactoryWithStatementTimeoutForTest builds a factory whose config
// carries statement timeout d, so InitTransactionManager wires d into the
// manager by the production path. A consistency-time test uses it to bound the
// wait budget in milliseconds instead of the shipped 10 s. Test-only.
func NewStoreFactoryWithStatementTimeoutForTest(t testing.TB, pool *pgxpool.Pool, d time.Duration) *StoreFactory {
	cfg := defaultStoreConfig()
	cfg.StatementTimeout = d
	return newTestStoreFactory(t, pool, cfg, newTenantKeys())
}

// RegisterPoolMetricsForTest exposes registerPoolMetrics for a factory's
// pools to the external postgres_test package. metrics_test.go must live in
// postgres_test to reuse newTestPool (migrate_test.go), which carries the pgx
// v5.9.1 HealthCheckPeriod-hang workaround around pool.Close — duplicating
// that workaround for an internal-package test is worse than reaching the
// unexported production symbol through this idiom. Test-only; never call
// from production code.
func RegisterPoolMetricsForTest(meter metric.Meter, f *StoreFactory) (func(), error) {
	return registerPoolMetrics(meter, f.pool, &f.sched, f.openModelPoolOrNil)
}

// MeterNameForTest exposes meterName for the same reason.
const MeterNameForTest = meterName

// NewStoreFactoryWithTMAndAcquireTimeoutForTest wires a TransactionManager AND a
// custom connection-acquire deadline onto one factory. The point-in-time acquire
// tests need both: a real transaction to hold a pooled connection (which is what
// makes an in-transaction committed-only read hold-and-wait), and a deadline
// short enough to observe in milliseconds rather than the shipped 10s default.
// Test-only.
func NewStoreFactoryWithTMAndAcquireTimeoutForTest(t testing.TB, pool *pgxpool.Pool, tm *TransactionManager, d time.Duration) *StoreFactory {
	cfg := defaultStoreConfig()
	cfg.AcquireTimeout = d
	f := newTestStoreFactory(t, pool, cfg, tm.keys)
	f.setTransactionManager(tm)
	return f
}

// SchedulerPoolForTest returns the factory's scheduler work pool, opening it
// if needed. Test-only.
func SchedulerPoolForTest(t testing.TB, f *StoreFactory) *pgxpool.Pool {
	t.Helper()
	work, _, err := f.schedulerPools()
	if err != nil {
		t.Fatalf("scheduler pools: %v", err)
	}
	return work
}

// CloseSchedulerPoolsForTest closes the scheduler pools a test factory
// opened. Fixtures that close only the main pool call it. Test-only.
func CloseSchedulerPoolsForTest(f *StoreFactory) { f.closeSchedulerPools() }

// ModelPoolForTest returns the factory's model pool, opening it if needed.
// Test-only.
func ModelPoolForTest(t testing.TB, f *StoreFactory) *pgxpool.Pool {
	t.Helper()
	m, err := f.modelPool()
	if err != nil {
		t.Fatalf("model pool: %v", err)
	}
	return m.pool
}

// CloseModelPoolForTest closes the model pool a test factory opened.
// Fixtures that close only the main pool call it. Test-only.
func CloseModelPoolForTest(f *StoreFactory) { f.closeModelPool() }

// EntityClaimLockSQLForTest takes, and waits for, the advisory lock a claim
// takes on the entity ($1 = tenant id, $2 = entity id), so a test can play a
// claimer that holds an entity without committing.
func EntityClaimLockSQLForTest() string {
	return `SELECT pg_advisory_xact_lock(` + entityLockKey("$1::text", "$2::text") + `)`
}

// CaptureSlogForTest exposes captureSlog (ceilings_test.go) to the external
// postgres_test package, so a test can assert a specific log line without a
// capturing hook in production code.
var CaptureSlogForTest = captureSlog

// RankClaimsSQLForTest is ClaimDue's ranking, for a test that explains its
// plan.
var RankClaimsSQLForTest = rankClaimsSQL

// ClaimTenantsSQLForTest is the claim's tenant list.
const ClaimTenantsSQLForTest = claimTenantsSQL

// PairKeyForTest is pairKey.
var PairKeyForTest = pairKey

// NewStoreFactoryWithClockForTest builds a factory with business clock c
// through the same internal constructor Plugin.NewFactory uses, on a pool the
// caller configured. Call InitTransactionManager on it before use. Test-only.
func NewStoreFactoryWithClockForTest(pool *pgxpool.Pool, c spi.Clock) (*StoreFactory, error) {
	return newStoreFactory(context.Background(), pool, defaultStoreConfig(), c)
}

// Metadata-only statements: the builders metadata_only_sql_test.go inspects,
// exported so the test reads the SQL that runs.
const (
	CountCurrentQueryForTest        = countCurrentQuery
	CountByStateCurrentQueryForTest = countByStateCurrentQuery
	PITLivenessFilterForTest        = pitLivenessFilter
)

// The statements at an instant depend on the installation mode, periods.

func CountPITQueryForTest(periods bool) string { return countPITQuery(periods) }

func PITMetaRowsForTest(periods bool) string { return pitMetaRows(periods, pitMeta, "") }

func CountByStatePITQueryForTest(periods, filtered bool) string {
	return countByStatePITQuery(periods, filtered)
}

func CompareTxIDQueryForTest(forUpdate bool) string { return compareTxIDQuery(forUpdate) }

// VersionMetadataQueryForTest is GetVersionMetadata's statement with every
// option set.
func VersionMetadataQueryForTest() string {
	from, until := time.Unix(0, 0), time.Unix(1, 0)
	q, _ := versionMetadataQuery("t", "e", spi.VersionMetadataOptions{From: &from, Until: &until, Limit: 1})
	return q
}

// GroupedStateCountQueryForTest is GroupedAggregate's statement for a
// grouping by state with no aggregates, current or at an instant, with a
// meta filter fragment.
func GroupedStateCountQueryForTest(pit, periods bool) string {
	q, _, err := GroupedAggregateQueryForTest("t", periods, spi.ModelRef{EntityName: "m", ModelVersion: "1"}, testInstant(pit),
		[]spi.GroupExpr{{Kind: spi.GroupExprState}}, nil,
		spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "state", Value: "s", Declared: []spi.DataType{spi.String}})
	if err != nil {
		panic(err)
	}
	return q
}

// GroupedDataPathQueryForTest is the same statement grouped by a data path:
// it legitimately reads the document.
func GroupedDataPathQueryForTest(pit, periods bool) string {
	q, _, err := GroupedAggregateQueryForTest("t", periods, spi.ModelRef{EntityName: "m", ModelVersion: "1"}, testInstant(pit),
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "tag"}}, nil, spi.Filter{})
	if err != nil {
		panic(err)
	}
	return q
}

// EntityScanQueryForTest is the statement and arguments Iterate runs for
// filter and order, current-state (at == nil) or as of *at in the installation
// mode periods, built by the production builder, where no index on entities
// serves an expression.
func EntityScanQueryForTest(tenant spi.TenantID, periods bool, model spi.ModelRef, at *time.Time, filter spi.Filter, order []spi.OrderSpec) (string, []any, error) {
	return entityScanQueryOver(statementRoot(false), tenant, periods, model, at, filter, order)
}

// EntityScanQueryEveryIndexForTest is EntityScanQueryForTest's statement
// where an index on entities serves every index-matchable expression.
func EntityScanQueryEveryIndexForTest(tenant spi.TenantID, periods bool, model spi.ModelRef, at *time.Time, filter spi.Filter, order []spi.OrderSpec) (string, []any, error) {
	return entityScanQueryOver(everyIndex(), tenant, periods, model, at, filter, order)
}

// EntityScanQueryOnFactoryForTest is EntityScanQueryForTest's statement with
// f's answer of the indexes on entities, as Search reads it.
func EntityScanQueryOnFactoryForTest(f *StoreFactory, tenant spi.TenantID, model spi.ModelRef, at *time.Time, filter spi.Filter, order []spi.OrderSpec) (string, []any, error) {
	s := &entityStore{tenantID: tenant, indexes: f.indexes, periods: f.periods}
	return entityScanQueryOver(s.currentRoot(), tenant, f.periods, model, at, filter, order)
}

func entityScanQueryOver(root docRoot, tenant spi.TenantID, periods bool, model spi.ModelRef, at *time.Time, filter spi.Filter, order []spi.OrderSpec) (string, []any, error) {
	s := &entityStore{tenantID: tenant, periods: periods}
	q, args, _, err := s.iterateQuery(root, model, filter, spi.IterateOptions{PointInTime: at, OrderBy: order})
	return q, args, err
}

// everyIndex is the root of a statement over entities where an index serves
// every index-matchable expression.
func everyIndex() docRoot {
	root := statementRoot(false)
	root.served = func(indexable) bool { return true }
	return root
}

// PITPartsForTest splits a two-part statement at an instant between its parts.
func PITPartsForTest(t testing.TB, sql string) (unchanged, changed string) {
	t.Helper()
	unchanged, changed, ok := strings.Cut(sql, "UNION ALL")
	if !ok || strings.Contains(changed, "UNION ALL") {
		t.Fatalf("not a statement of two parts:\n%s", sql)
	}
	return unchanged, changed
}

// GroupedAggregateQueryForTest is GroupedAggregate's statement and arguments
// for the given grouping, aggregates and filter, current-state (at == nil) or
// as of *at in the installation mode periods, built by the production builder,
// where no index on entities serves an expression.
func GroupedAggregateQueryForTest(tenant spi.TenantID, periods bool, model spi.ModelRef, at *time.Time, groupBy []spi.GroupExpr, aggs []spi.AggregateExpr, filter spi.Filter) (string, []any, error) {
	return groupedAggregateQueryOver(statementRoot(false), tenant, periods, model, at, groupBy, aggs, filter)
}

// GroupedAggregateQueryEveryIndexForTest is GroupedAggregateQueryForTest's
// statement where an index on entities serves every index-matchable
// expression.
func GroupedAggregateQueryEveryIndexForTest(tenant spi.TenantID, periods bool, model spi.ModelRef, at *time.Time, groupBy []spi.GroupExpr, aggs []spi.AggregateExpr, filter spi.Filter) (string, []any, error) {
	return groupedAggregateQueryOver(everyIndex(), tenant, periods, model, at, groupBy, aggs, filter)
}

func groupedAggregateQueryOver(root docRoot, tenant spi.TenantID, periods bool, model spi.ModelRef, at *time.Time, groupBy []spi.GroupExpr, aggs []spi.AggregateExpr, filter spi.Filter) (string, []any, error) {
	opts := spi.GroupedAggregationsOptions{MaxBuckets: 10, Aggregations: aggs, PointInTime: at}
	q, args, _, err := groupedAggregateQuery(string(tenant), periods, root, model, groupBy, filter, opts)
	return q, args, err
}

// testInstant is an instant when pit is set, nil otherwise.
func testInstant(pit bool) *time.Time {
	if !pit {
		return nil
	}
	t := time.Unix(0, 0)
	return &t
}

// AdmissionSQLForTest is admissionSQL of the expression expr, for the external
// postgres_test package.
func AdmissionSQLForTest(expr string, t spi.DataType) string {
	return admissionSQL(func() string { return expr }, t)
}

// SearchQueryForTest is the statement and arguments Search runs for filter
// and opts in tenant, built by the production builder; written is the ids a
// transaction wrote, nil outside one.
func SearchQueryForTest(tenant spi.TenantID, filter spi.Filter, opts spi.SearchOptions, written []string) (string, []any, error) {
	s := &entityStore{tenantID: tenant}
	q, args, _, err := s.searchQuery(statementRoot(false), filter, opts, func() ([]string, bool) { return written, true })
	return q, args, err
}

// SearchQueryEveryIndexForTest is SearchQueryForTest's statement outside a
// transaction, in the installation mode periods, where an index on entities
// serves every index-matchable expression.
func SearchQueryEveryIndexForTest(tenant spi.TenantID, periods bool, filter spi.Filter, opts spi.SearchOptions) (string, []any, error) {
	s := &entityStore{tenantID: tenant, periods: periods}
	q, args, _, err := s.searchQuery(everyIndex(), filter, opts, func() ([]string, bool) { return nil, true })
	return q, args, err
}

// SearchQueryOnFactoryForTest is the statement and arguments Search runs
// outside a transaction for filter and opts in tenant, with f's answer of the
// indexes on entities, as Search reads it.
func SearchQueryOnFactoryForTest(f *StoreFactory, tenant spi.TenantID, filter spi.Filter, opts spi.SearchOptions) (string, []any, error) {
	s := &entityStore{tenantID: tenant, indexes: f.indexes, periods: f.periods}
	q, args, _, err := s.searchQuery(s.currentRoot(), filter, opts, func() ([]string, bool) { return nil, true })
	return q, args, err
}

// IndexKeyExpressionsForTest is the expression key columns of the indexes on
// entities as the catalog read through q prints them.
func IndexKeyExpressionsForTest(ctx context.Context, q Querier) ([]string, error) {
	cols, err := indexColumnsOn(ctx, q)
	if err != nil {
		return nil, err
	}
	printed := make([]string, len(cols))
	for i, c := range cols {
		printed[i] = c.printed
	}
	return printed, nil
}

// DateKeyOperandForTest exposes dateKeyOperand to the external postgres_test package.
var DateKeyOperandForTest = dateKeyOperand
