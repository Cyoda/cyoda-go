//go:build perf

package perf

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// A session is the plugin as production builds it — postgres.NewStoreFactory
// over a pool, with a transaction manager — connected as the owner role. Its
// pool carries a pgx tracer, so a measurement can record every statement the
// plugin's own code sends, with its arguments and its client-side duration.
// That is how the catalog gets the REAL SQL: the plugin builds it, the tracer
// reads it off the wire, and nothing is copied by hand.

type capturedStmt struct {
	SQL  string
	Args []any
	Dur  time.Duration
	Err  string
}

// recorder collects the statements issued under one context.
type recorder struct {
	mu    sync.Mutex
	stmts []capturedStmt
}

func (r *recorder) add(s capturedStmt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stmts = append(r.stmts, s)
}

func (r *recorder) list() []capturedStmt {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]capturedStmt(nil), r.stmts...)
}

type recorderKey struct{}
type traceStartKey struct{}

type traceStart struct {
	sql   string
	args  []any
	start time.Time
}

// withRecorder returns a context whose statements r records.
func withRecorder(ctx context.Context, r *recorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, r)
}

// captureTracer is the pool's pgx.QueryTracer and pgx.BatchTracer. It records
// only statements issued under a context carrying a recorder.
type captureTracer struct{}

func (captureTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if ctx.Value(recorderKey{}) == nil {
		return ctx
	}
	args := append([]any(nil), data.Args...)
	return context.WithValue(ctx, traceStartKey{}, traceStart{sql: data.SQL, args: args,
		start: time.Now()}) // realtime: statement duration measurement
}

func (captureTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	r, ok := ctx.Value(recorderKey{}).(*recorder)
	if !ok {
		return
	}
	st, ok := ctx.Value(traceStartKey{}).(traceStart)
	if !ok {
		return
	}
	s := capturedStmt{SQL: st.sql, Args: st.args,
		Dur: time.Since(st.start)} // realtime: statement duration measurement
	if data.Err != nil {
		s.Err = data.Err.Error()
	}
	r.add(s)
}

// batchClockKey carries the time the result of a batch's previous statement was
// read, at first the time the batch was sent.
type batchClockKey struct{}

func (captureTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	last := time.Now() // realtime: statement duration measurement
	return context.WithValue(ctx, batchClockKey{}, &last)
}

// TraceBatchQuery records one statement of a batch. The statements share one
// round trip, which the first one's duration holds; their durations add up to
// the batch's.
func (captureTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	r, ok := ctx.Value(recorderKey{}).(*recorder)
	if !ok {
		return
	}
	last, ok := ctx.Value(batchClockKey{}).(*time.Time)
	if !ok {
		return
	}
	now := time.Now() // realtime: statement duration measurement
	s := capturedStmt{SQL: data.SQL, Args: append([]any(nil), data.Args...), Dur: now.Sub(*last)}
	*last = now
	if data.Err != nil {
		s.Err = data.Err.Error()
	}
	r.add(s)
}

func (captureTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// session is one connection set to the dataset.
type session struct {
	pool    *pgxpool.Pool
	factory *postgres.StoreFactory
}

// v1Generator is the plugin's production id generator: google/uuid v1.
type v1Generator struct{}

func (v1Generator) NewTimeUUID() [16]byte {
	id, _ := uuid.NewUUID()
	return [16]byte(id)
}

// openSession builds the plugin over a traced pool on dsn. The pool carries
// the shipped statement and idle-in-transaction ceilings (5 min), like a
// deployment's.
func openSession(ctx context.Context, dsn string, maxConns int32) (*session, error) {
	return openPlanSession(ctx, dsn, maxConns, "auto")
}

// openPlanSession is openSession with the given plan_cache_mode; auto is the
// server's default.
func openPlanSession(ctx context.Context, dsn string, maxConns int32, planCacheMode string) (*session, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse perf DSN: %s", scrubDSN(err.Error(), dsn))
	}
	cfg.MaxConns = maxConns
	cfg.MinConns = 0
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "300000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "300000"
	cfg.ConnConfig.RuntimeParams["plan_cache_mode"] = planCacheMode
	cfg.ConnConfig.Tracer = captureTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open perf pool: %s", scrubDSN(err.Error(), dsn))
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping perf pool: %s", scrubDSN(err.Error(), dsn))
	}
	f, err := postgres.NewStoreFactory(ctx, pool)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("perf store factory: %s", scrubDSN(err.Error(), dsn))
	}
	f.InitTransactionManager(v1Generator{})
	return &session{pool: pool, factory: f}, nil
}

func (s *session) close() {
	if s != nil && s.factory != nil {
		_ = s.factory.Close()
	}
}

// planCount is how often a prepared statement ran with a plan made for its
// arguments, and how often with its generic plan.
type planCount struct{ custom, generic int64 }

// warmSessions are the sessions the entries are timed on, one after another.
type warmSessions interface {
	// fresh replaces the current session by one with new connections and the
	// given plan_cache_mode.
	fresh(ctx context.Context, planCacheMode string) error
	// plans returns the counts of every statement prepared on the current
	// session's connections, by its text.
	plans(ctx context.Context) (map[string]planCount, error)
}

// dsnSessions are warmSessions on the database at dsn.
type dsnSessions struct {
	dsn string
	cur *session
}

func (d *dsnSessions) close() { d.cur.close() }

func (d *dsnSessions) fresh(ctx context.Context, planCacheMode string) error {
	d.cur.close()
	var err error
	d.cur, err = openPlanSession(ctx, d.dsn, 16, planCacheMode)
	return err
}

func (d *dsnSessions) plans(ctx context.Context) (map[string]planCount, error) {
	out := map[string]planCount{}
	conns := d.cur.pool.AcquireAllIdle(ctx)
	defer func() {
		for _, c := range conns {
			c.Release()
		}
	}()
	for _, c := range conns {
		rows, err := c.Query(ctx, `SELECT statement, custom_plans, generic_plans FROM pg_prepared_statements`,
			pgx.QueryExecModeSimpleProtocol) // it leaves no prepared statement of its own
		if err != nil {
			return nil, fmt.Errorf("count plans: %w", err)
		}
		var sql string
		var n planCount
		if _, err := pgx.ForEachRow(rows, []any{&sql, &n.custom, &n.generic}, func() error {
			sum := out[sql]
			out[sql] = planCount{custom: sum.custom + n.custom, generic: sum.generic + n.generic}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("count plans: %w", err)
		}
	}
	return out, nil
}

// tenantCtx returns ctx carrying the principal of a harness call in tenant:
// user acting through the M2M client client (on behalf of the user), the
// only access model cyoda-go serves.
func tenantCtx(ctx context.Context, tenant, user, client string) context.Context {
	return spi.WithUserContext(ctx, &spi.UserContext{
		UserID: user, UserName: user, Kind: spi.PrincipalUser,
		Tenant:   spi.Tenant{ID: spi.TenantID(tenant), Name: tenant},
		Roles:    []string{"ROLE_ADMIN"},
		Executor: &spi.Principal{ID: client, Kind: spi.PrincipalService},
	})
}

// migrateDatabase runs the plugin's own migrations (postgres.RunMigrateWithDSN,
// what cyoda migrate runs) on the database at dsn, as the role dsn names (the
// owner), in the installation mode periods names. It fails on a database
// installed in the other mode. It runs
// before openSession on a database the harness migrates: the store factory
// reads the indexes on entities when it is created, so the schema must exist
// by then. A session on a prepared dataset (the measurement, the new tenant)
// never migrates it.
func migrateDatabase(ctx context.Context, dsn string, periods bool) error {
	// The variable is the plugin's own way to be told the mode.
	if err := os.Setenv("CYODA_POSTGRES_ENTITY_PERIODS", strconv.FormatBool(periods)); err != nil {
		return err
	}
	if err := postgres.RunMigrateWithDSN(ctx, dsn); err != nil {
		return fmt.Errorf("migrate: %s", scrubDSN(err.Error(), dsn))
	}
	return nil
}

// isTxControl reports transaction control statements: a write's replay runs
// inside the harness's own transaction, so they are left out of it.
func isTxControl(sql string) bool {
	t := strings.ToLower(strings.TrimSpace(sql))
	for _, p := range []string{"begin", "commit", "rollback", "savepoint", "release", "start transaction", "end"} {
		if t == p || strings.HasPrefix(t, p+" ") || strings.HasPrefix(t, p+";") {
			return true
		}
	}
	return false
}

// isControlStmt reports statements that are transaction control or session
// setup rather than work: they are not explained.
func isControlStmt(sql string) bool {
	t := strings.ToLower(strings.TrimSpace(sql))
	for _, p := range []string{"begin", "commit", "rollback", "savepoint", "release", "set ", "select set_config("} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}
