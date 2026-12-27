package postgres_test

// tenant_index_plan_test.go — a statement that addresses one row of a tenant
// reads that row, not the tenant, for a tenant the planner has not sampled.
//
// Every tenant shares the tables. With up to about a hundred tenants, ANALYZE
// lists every tenant it sampled in tenant_id's most-common values, with
// frequencies summing to about 1, so a tenant missing from that list (new, or
// grown since the last sample) is estimated at one row. An index that leads
// with tenant_id then looks as cheap as the index that matches the whole key,
// and a plan that walks every row of the tenant to find one of them is chosen.
// A table is re-analysed only after about a tenth of its rows change, so such
// a tenant can write a great deal before it is sampled.
//
// The test builds that state — sampled tenants analysed, then a tenant written
// after the ANALYZE with autovacuum off — and runs the plugin's own operations
// for the unsampled tenant. auto_explain, loaded on every connection of the
// pool the plugin runs on, reports the plan of every statement the plugin
// executes (statements inside the plugin's functions and foreign-key checks
// included) with the rows each scan read; no SQL is copied here. A statement
// that reads many more rows than it returns or changes fails the test, named
// with its plan.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

const (
	// sampledTenants tenants of sampledRows entities each are written and
	// analysed; then newTenant writes newTenantRows entities and is not.
	sampledTenants = 3
	sampledRows    = 6000
	newTenant      = "unsampled"
	newTenantRows  = 6000

	// A statement may read readFactor rows per row it returns or changes,
	// plus readSlack: an entity's versions or events, a claim ranking's
	// tenants. A scan of the unsampled tenant reads thousands.
	readFactor = 4
	readSlack  = 64
)

// planTables are the tables the seed writes; autovacuum is off on them, so no
// background ANALYZE samples the unsampled tenant between seed and test.
var planTables = []string{"entities", "entity_versions", "sm_audit_events", "unique_claims",
	"scheduled_tasks", "scheduled_task_marks", "search_jobs", "search_job_results",
	"kv_store", "messages", "submit_times"}

var planModel = spi.ModelRef{EntityName: "tenant-plan", ModelVersion: "1"}

var planKey = spi.UniqueKey{ID: "k", Fields: []string{"$.code"}, DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet()}}

// seedTenant writes n entities of tenant in planModel, each with three
// versions (ten versions to a transaction), an audit event per version, a
// claim of planKey, a scheduled task not due for a year and a submit time per
// transaction; and a search job of ten results, a key-value entry, a message
// and a running scheduled task per ten entities. The rows are bulk SQL in the plugin's column shapes:
// they are there to be walked past, and the operations under test address
// entities the plugin writes itself.
func seedTenant(t *testing.T, pool *pgxpool.Pool, tenant string, n int) {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	notDue := time.Now().Add(365 * 24 * time.Hour).UnixMilli() // realtime: far beyond the claims the test makes
	for _, stmt := range []string{
		`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc,
		        creation_date, last_modified, state, transition, change_type, change_user, change_user_kind,
		        change_executor_id, change_executor_kind, transaction_id)
		 SELECT $1, $1 || '-e-' || g, $3, $4, 3, false, jsonb_build_object('code', $1 || '-c-' || g, 'i', g),
		        $5::timestamptz, $5::timestamptz, (ARRAY['NEW','OPEN','DONE'])[g % 3 + 1], 'loopback', 'UPDATED',
		        'seed', 'user', 'seed', 'user', $1 || '-tx-' || ((g * 3 + 3) / 10)
		   FROM generate_series(1, $2::int) g`,
		`INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, valid_time,
		        transaction_time, wall_clock_time, doc, transaction_id, creation_date, state, transition,
		        change_type, change_user, change_user_kind, change_executor_id, change_executor_kind)
		 SELECT $1, $1 || '-e-' || g, $3, $4, v, $5::timestamptz + v * interval '1 s',
		        $5::timestamptz + v * interval '1 s', $5::timestamptz, jsonb_build_object('code', $1 || '-c-' || g, 'i', g),
		        $1 || '-tx-' || ((g * 3 + v) / 10), $5::timestamptz, 'NEW', 'loopback', 'UPDATED',
		        'seed', 'user', 'seed', 'user'
		   FROM generate_series(1, $2::int) g, generate_series(1, 3) v`,
		`INSERT INTO sm_audit_events (tenant_id, entity_id, event_id, transaction_id, timestamp, doc)
		 SELECT $1, $1 || '-e-' || g, $1 || '-ev-' || g || '-' || v, $1 || '-tx-' || ((g * 3 + v) / 10),
		        $5::timestamptz, '{}'::jsonb
		   FROM generate_series(1, $2::int) g, generate_series(1, 3) v`,
		`INSERT INTO unique_claims (tenant_id, model_name, model_version, key_id, signature, entity_id)
		 SELECT $1, $3, $4, 'k', 's' || length($1 || '-c-' || g) || ':' || $1 || '-c-' || g, $1 || '-e-' || g
		   FROM generate_series(1, $2::int) g`,
		`INSERT INTO scheduled_tasks (id, tenant_id, type, scheduled_time, entity_id, model_name, model_version,
		        transition, source_state, armed_at, armed_by_id, armed_by_kind, arm_token, status, next_attempt_time)
		 SELECT $1 || '-task-' || g, $1, 'fire-transition', $6::bigint + g, $1 || '-e-' || g, $3, 1,
		        'T', 'NEW', 0, 'seed', 'user', gen_random_uuid(), 'WAITING', $6::bigint + g
		   FROM generate_series(1, $2::int) g`,
		// A live owner (its heartbeat is renewed by every seed, and the test
		// runs for seconds against a staleness of a minute) running one task
		// per ten entities: running tasks the claim does not take.
		`INSERT INTO scheduler_owners (owner, heartbeat_at) VALUES ('00000000-0000-0000-0000-0000000000a1', now())
		 ON CONFLICT (owner) DO UPDATE SET heartbeat_at = now()`, // realtime: liveness of the seeded owner
		`INSERT INTO scheduled_tasks (id, tenant_id, type, scheduled_time, entity_id, model_name, model_version,
		        transition, source_state, armed_at, armed_by_id, armed_by_kind, arm_token, status, next_attempt_time,
		        claim_token, claim_owner)
		 SELECT $1 || '-running-' || g, $1, 'fire-transition', $6::bigint + g, $1 || '-e-' || g, $3, 1,
		        'T', 'NEW', 0, 'seed', 'user', gen_random_uuid(), 'RUNNING', $6::bigint + g,
		        gen_random_uuid(), '00000000-0000-0000-0000-0000000000a1'
		   FROM generate_series(1, $2::int / 10) g`,
		`INSERT INTO scheduled_task_marks (tenant_id, task_id, arm_token, claim_token)
		 SELECT $1, $1 || '-task-' || g, gen_random_uuid(), gen_random_uuid()
		   FROM generate_series(1, $2::int / 10) g`,
		`INSERT INTO submit_times (tenant_id, tx_id, submit_time)
		 SELECT DISTINCT $1, $1 || '-tx-' || ((g * 3 + v) / 10), $5::timestamptz
		   FROM generate_series(1, $2::int) g, generate_series(1, 3) v`,
		`INSERT INTO search_jobs (id, tenant_id, status, model_name, model_ver, point_in_time, epoch,
		        created_at, heartbeat_time, result_count)
		 SELECT $1 || '-job-' || g, $1, 'SUCCESSFUL', $3, $4, $5::timestamptz, 1, $5::timestamptz,
		        $5::timestamptz, 10
		   FROM generate_series(1, $2::int / 10) g`,
		`INSERT INTO search_job_results (job_id, tenant_id, seq, entity_id)
		 SELECT $1 || '-job-' || g, $1, s, $1 || '-e-' || s
		   FROM generate_series(1, $2::int / 10) g, generate_series(1, 10) s`,
		`INSERT INTO kv_store (tenant_id, namespace, key, value)
		 SELECT $1, 'ns', 'key-' || g, '\x00'::bytea FROM generate_series(1, $2::int / 10) g`,
		`INSERT INTO messages (tenant_id, message_id, header, metadata, payload)
		 SELECT $1, $1 || '-msg-' || g, '{}'::jsonb, '{}'::jsonb, '\x00'::bytea FROM generate_series(1, $2::int / 10) g`,
	} {
		// The leading CTE types every argument, so a statement may leave some
		// of them unused.
		const params = `WITH params AS (SELECT $1::text, $2::int, $3::text, $4::text, $5::timestamptz, $6::bigint) `
		if _, err := pool.Exec(context.Background(), params+stmt,
			tenant, n, planModel.EntityName, planModel.ModelVersion, at, notDue); err != nil {
			t.Fatalf("seed tenant %s: %v\n%s", tenant, err, stmt)
		}
	}
}

// explainedStmt is one statement auto_explain reported while an operation ran.
type explainedStmt struct {
	op    string
	query string
	plan  map[string]any
}

// explainLog collects auto_explain's reports, attributed to the operation the
// test is running. Reports outside an operation are dropped.
type explainLog struct {
	mu    sync.Mutex
	op    string
	stmts []explainedStmt
}

func (l *explainLog) begin(op string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.op = op
}

func (l *explainLog) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.op = ""
}

func (l *explainLog) list() []explainedStmt {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.stmts)
}

// onNotice is the pool's notice handler: auto_explain sends each report as a
// NOTICE of the form "duration: ... plan:\n<json>".
func (l *explainLog) onNotice(_ *pgconn.PgConn, n *pgconn.Notice) {
	i := strings.Index(n.Message, "plan:")
	if !strings.HasPrefix(n.Message, "duration:") || i < 0 {
		return
	}
	var out struct {
		Query string         `json:"Query Text"`
		Plan  map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(n.Message[i+len("plan:"):]), &out); err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.op == "" {
		return
	}
	l.stmts = append(l.stmts, explainedStmt{op: l.op, query: out.Query, plan: out.Plan})
}

// explainedPool is a pool on dsn whose every connection loads auto_explain
// and reports, as a NOTICE, the analysed plan of every statement it executes,
// with custom plans forced: the plan a tenant's statement gets for its own
// arguments, which is where the tenant's row estimate comes from. Under the
// default plan_cache_mode a prepared statement runs custom plans for its first
// five executions on a connection, and a client that does not prepare
// statements runs them always.
func explainedPool(t *testing.T, dsn string, log *explainLog) *pgxpool.Pool {
	t.Helper()
	return newCTPool(t, dsn, 10, func(cfg *pgxpool.Config) {
		cfg.ConnConfig.OnNotice = log.onNotice
		if cfg.ConnConfig.RuntimeParams == nil {
			cfg.ConnConfig.RuntimeParams = map[string]string{}
		}
		cfg.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			for _, s := range []string{
				`LOAD 'auto_explain'`,
				`SET auto_explain.log_min_duration = 0`,
				`SET auto_explain.log_analyze = on`,
				`SET auto_explain.log_timing = off`,
				`SET auto_explain.log_nested_statements = on`,
				`SET auto_explain.log_format = json`,
				`SET auto_explain.log_level = notice`,
			} {
				if _, err := conn.Exec(ctx, s); err != nil {
					return fmt.Errorf("%s: %w", s, err)
				}
			}
			return nil
		}
	})
}

// scanNodes are the plan nodes that read rows of a table.
var scanNodes = map[string]bool{"Seq Scan": true, "Index Scan": true, "Index Only Scan": true,
	"Bitmap Heap Scan": true, "Tid Scan": true, "Tid Range Scan": true}

func planNum(v any) float64 {
	f, _ := v.(float64)
	return f
}

// rowsRead sums, over the plan's scans of planTables, the rows each scan
// produced and the rows it read and discarded, over all its loops.
func rowsRead(n map[string]any) float64 {
	if n == nil {
		return 0
	}
	sum := 0.0
	if scanNodes[fmt.Sprint(n["Node Type"])] && slices.Contains(planTables, fmt.Sprint(n["Relation Name"])) {
		loops := max(planNum(n["Actual Loops"]), 1)
		sum += (planNum(n["Actual Rows"]) + planNum(n["Rows Removed by Filter"]) +
			planNum(n["Rows Removed by Index Recheck"])) * loops
	}
	if kids, ok := n["Plans"].([]any); ok {
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				sum += rowsRead(m)
			}
		}
	}
	return sum
}

// rowsOut is what the statement returns or changes: the root's rows, or for a
// data-modifying root the rows fed to it.
func rowsOut(n map[string]any) float64 {
	out := planNum(n["Actual Rows"]) * max(planNum(n["Actual Loops"]), 1)
	if n["Node Type"] == "ModifyTable" {
		if kids, ok := n["Plans"].([]any); ok && len(kids) > 0 {
			if m, ok := kids[0].(map[string]any); ok {
				out = max(out, planNum(m["Actual Rows"])*max(planNum(m["Actual Loops"]), 1))
			}
		}
	}
	return out
}

// renderPlan is the plan as one line per node: kind, index, table, rows
// produced and rows discarded, over all loops.
func renderPlan(n map[string]any, depth int, b *strings.Builder) {
	if n == nil {
		return
	}
	loops := max(planNum(n["Actual Loops"]), 1)
	fmt.Fprintf(b, "%s%v", strings.Repeat("  ", depth), n["Node Type"])
	if v, ok := n["Index Name"]; ok {
		fmt.Fprintf(b, " using %v", v)
	}
	if v, ok := n["Relation Name"]; ok {
		fmt.Fprintf(b, " on %v", v)
	}
	fmt.Fprintf(b, " rows=%.0f", planNum(n["Actual Rows"])*loops)
	if loops > 1 {
		fmt.Fprintf(b, " loops=%.0f", loops)
	}
	if v := planNum(n["Rows Removed by Filter"]); v > 0 {
		fmt.Fprintf(b, " removed=%.0f", v*loops)
	}
	for _, k := range []string{"Index Cond", "Filter", "Recheck Cond"} {
		if v, ok := n[k]; ok {
			fmt.Fprintf(b, " [%s: %v]", k, v)
		}
	}
	b.WriteString("\n")
	if kids, ok := n["Plans"].([]any); ok {
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				renderPlan(m, depth+1, b)
			}
		}
	}
}

// planFixture is the plugin, on a pool that reports plans, with the database
// seeded and the unsampled tenant written after the ANALYZE.
type planFixture struct {
	log     *explainLog
	factory *postgres.StoreFactory
	ctx     context.Context // the unsampled tenant's
}

func newPlanFixture(t *testing.T) *planFixture {
	t.Helper()
	dsn := freshCTDatabase(t)
	plain := newCTPool(t, dsn, 4, nil)
	if err := postgres.Migrate(plain); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	bg := context.Background()
	for _, tbl := range planTables {
		if _, err := plain.Exec(bg, `ALTER TABLE `+tbl+` SET (autovacuum_enabled = false)`); err != nil {
			t.Fatalf("disable autovacuum on %s: %v", tbl, err)
		}
	}
	// An index of the shape the documentation gives an operator for a data
	// field: another index that leads with tenant_id, which no point
	// statement of the plugin may be planned through (see
	// fkCheckThroughOperatorIndex for the one statement the plugin does not
	// write).
	if _, err := plain.Exec(bg, `CREATE INDEX `+operatorIndex+`
		ON entities (tenant_id, model_name, model_version, cyoda_string_key(doc->'code'))`); err != nil {
		t.Fatalf("create the operator index: %v", err)
	}
	for i := 1; i <= sampledTenants; i++ {
		seedTenant(t, plain, fmt.Sprintf("sampled-%d", i), sampledRows)
	}
	if _, err := plain.Exec(bg, `ANALYZE `+strings.Join(planTables, ", ")); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	seedTenant(t, plain, newTenant, newTenantRows)

	// The premise: the unsampled tenant is outside tenant_id's statistics.
	var listed bool
	if err := plain.QueryRow(bg, `SELECT $1 = ANY(most_common_vals::text::text[]) FROM pg_stats
		WHERE schemaname = current_schema() AND tablename = 'entities' AND attname = 'tenant_id'`,
		newTenant).Scan(&listed); err != nil {
		t.Fatalf("read tenant_id statistics: %v", err)
	}
	if listed {
		t.Fatalf("tenant %s is in tenant_id's statistics; the test would not test the unsampled case", newTenant)
	}

	log := &explainLog{}
	pool := explainedPool(t, dsn, log)
	f := postgres.NewStoreFactoryForTest(t, pool)
	f.InitTransactionManager(newTestUUIDGenerator())
	t.Cleanup(func() { postgres.CloseSchedulerPoolsForTest(f) })
	t.Cleanup(func() { postgres.CloseModelPoolForTest(f) })
	ctx := ctxWithTenant(newTenant)
	spitest.EnsureLockedModel(t, f, ctx, planModel, planKey)
	return &planFixture{log: log, factory: f, ctx: ctx}
}

// run runs op under name, failing the test if it fails.
func (p *planFixture) run(t *testing.T, name string, op func(ctx context.Context) error) {
	t.Helper()
	p.log.begin(name)
	err := op(p.ctx)
	p.log.end()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// inTx runs f in one transaction of the plugin's manager and commits it,
// returning the transaction id.
func (p *planFixture) inTx(ctx context.Context, f func(ctx context.Context) error) (string, error) {
	tm, err := p.factory.TransactionManager(ctx)
	if err != nil {
		return "", err
	}
	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		return "", err
	}
	if err := f(txCtx); err != nil {
		_ = tm.Rollback(txCtx, txID)
		return txID, err
	}
	return txID, tm.Commit(txCtx, txID)
}

// planEntity is an entity the test writes through the plugin. Its id and code,
// like every key the test writes, start with "zz-", which sorts after the
// keys of the seeded rows: a statement that walks the tenant in key order and
// stops at the first match reads the seeded rows before it finds the test's.
func planEntity(id, code, state string) *spi.Entity {
	return &spi.Entity{
		Meta: spi.EntityMeta{ID: id, ModelRef: planModel, State: state, ChangeUser: "user-plan"},
		Data: []byte(fmt.Sprintf(`{"code":%q,"i":0}`, code)),
	}
}

// TestUnsampledTenant_PointStatementsReadOnlyTheirRows runs, for a tenant
// written after the last ANALYZE, the operations that address one entity, one
// transaction, one task, one job or one key, and fails every statement they
// execute that reads more than readFactor rows per row it returns or changes,
// plus readSlack.
func TestUnsampledTenant_PointStatementsReadOnlyTheirRows(t *testing.T) {
	p := newPlanFixture(t)
	f := p.factory
	es := func(ctx context.Context) spi.EntityStore {
		s, err := f.EntityStore(ctx)
		if err != nil {
			t.Fatalf("EntityStore: %v", err)
		}
		return s
	}
	tenant := spi.TenantID(newTenant)

	// Entities: written outside a transaction and inside one, read every way
	// that addresses one entity.
	p.run(t, "Save outside a transaction", func(ctx context.Context) error {
		_, err := es(ctx).Save(ctx, planEntity("zz-plain-1", "zz-code-plain-1", "NEW"))
		return err
	})
	p.run(t, "Save outside a transaction, update", func(ctx context.Context) error {
		_, err := es(ctx).Save(ctx, planEntity("zz-plain-1", "zz-code-plain-1b", "OPEN"))
		return err
	})
	createTx := ""
	p.run(t, "create in a transaction", func(ctx context.Context) error {
		var err error
		createTx, err = p.inTx(ctx, func(ctx context.Context) error {
			if _, err := es(ctx).Save(ctx, planEntity("zz-tx-1", "zz-code-tx-1", "NEW")); err != nil {
				return err
			}
			if _, err := es(ctx).Save(ctx, planEntity("zz-tx-2", "zz-code-tx-2", "NEW")); err != nil {
				return err
			}
			audit, err := f.StateMachineAuditStore(ctx)
			if err != nil {
				return err
			}
			return audit.Record(ctx, "zz-tx-1", spi.StateMachineEvent{EventType: spi.SMEventStarted,
				EntityID: "zz-tx-1", State: "NEW", Details: "started", Timestamp: time.Now()}) // realtime: event payload only
		})
		return err
	})
	updateTx := ""
	p.run(t, "update in a transaction", func(ctx context.Context) error {
		var err error
		updateTx, err = p.inTx(ctx, func(ctx context.Context) error {
			s := es(ctx)
			e, err := s.Get(ctx, "zz-tx-1")
			if err != nil {
				return err
			}
			e.Data = []byte(`{"code":"zz-code-tx-1b","i":1}`)
			e.Meta.State = "OPEN"
			if _, err := s.CompareAndSave(ctx, e, createTx); err != nil {
				return err
			}
			audit, err := f.StateMachineAuditStore(ctx)
			if err != nil {
				return err
			}
			return audit.Record(ctx, "zz-tx-1", spi.StateMachineEvent{EventType: spi.SMEventTransitionMade,
				EntityID: "zz-tx-1", State: "OPEN", Details: "moved", Timestamp: time.Now()}) // realtime: event payload only
		})
		return err
	})
	p.run(t, "delete in a transaction", func(ctx context.Context) error {
		_, err := p.inTx(ctx, func(ctx context.Context) error { return es(ctx).Delete(ctx, "zz-tx-2") })
		return err
	})
	p.run(t, "delete outside a transaction", func(ctx context.Context) error {
		if _, err := es(ctx).Save(ctx, planEntity("zz-plain-2", "zz-code-plain-2", "NEW")); err != nil {
			return err
		}
		return es(ctx).Delete(ctx, "zz-plain-2")
	})
	p.run(t, "Get", func(ctx context.Context) error {
		_, err := es(ctx).Get(ctx, "zz-tx-1")
		return err
	})
	p.run(t, "Exists", func(ctx context.Context) error {
		_, err := es(ctx).Exists(ctx, "zz-tx-1")
		return err
	})
	p.run(t, "GetAsAt", func(ctx context.Context) error {
		_, err := es(ctx).GetAsAt(ctx, "zz-tx-1", time.Now().Add(time.Hour)) // realtime: an instant after every write
		return err
	})
	p.run(t, "GetVersionMetadata", func(ctx context.Context) error {
		_, err := es(ctx).GetVersionMetadata(ctx, "zz-tx-1", spi.VersionMetadataOptions{})
		return err
	})
	p.run(t, "GetVersionByTransaction", func(ctx context.Context) error {
		_, err := es(ctx).GetVersionByTransaction(ctx, "zz-tx-1", updateTx)
		return err
	})
	p.run(t, "Get in a transaction", func(ctx context.Context) error {
		_, err := p.inTx(ctx, func(ctx context.Context) error {
			_, err := es(ctx).Get(ctx, "zz-plain-1")
			return err
		})
		return err
	})
	byKey := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "code", Value: "zz-code-tx-1b",
		Declared: []spi.DataType{spi.String}}
	keyOpts := spi.SearchOptions{ModelName: planModel.EntityName, ModelVersion: planModel.ModelVersion,
		Limit: 10, UniqueKeys: []spi.UniqueKey{planKey}}
	p.run(t, "Search by unique key", func(ctx context.Context) error {
		got, err := es(ctx).Search(ctx, byKey, keyOpts)
		if err == nil && len(got) != 1 {
			err = fmt.Errorf("found %d entities, want 1", len(got))
		}
		return err
	})
	p.run(t, "Search by unique key in a transaction", func(ctx context.Context) error {
		_, err := p.inTx(ctx, func(ctx context.Context) error {
			_, err := es(ctx).Search(ctx, byKey, keyOpts)
			return err
		})
		return err
	})

	// The transaction manager's lookups by transaction id.
	p.run(t, "GetSubmitTime", func(ctx context.Context) error {
		tm, err := f.TransactionManager(ctx)
		if err != nil {
			return err
		}
		_, err = tm.GetSubmitTime(ctx, updateTx)
		return err
	})

	// Audit events.
	p.run(t, "audit GetEvents", func(ctx context.Context) error {
		a, err := f.StateMachineAuditStore(ctx)
		if err != nil {
			return err
		}
		_, err = a.GetEvents(ctx, "zz-tx-1")
		return err
	})
	p.run(t, "audit GetEventsByTransaction", func(ctx context.Context) error {
		a, err := f.StateMachineAuditStore(ctx)
		if err != nil {
			return err
		}
		_, err = a.GetEventsByTransaction(ctx, "zz-tx-1", updateTx)
		return err
	})

	// Models, key-value entries, messages.
	p.run(t, "model Get", func(ctx context.Context) error {
		ms, err := f.ModelStore(ctx)
		if err != nil {
			return err
		}
		_, err = ms.Get(ctx, planModel)
		return err
	})
	p.run(t, "key-value Put, Get, Delete", func(ctx context.Context) error {
		kv, err := f.KeyValueStore(ctx)
		if err != nil {
			return err
		}
		if err := kv.Put(ctx, "ns", "zz-key", []byte("v")); err != nil {
			return err
		}
		if _, err := kv.Get(ctx, "ns", "zz-key"); err != nil {
			return err
		}
		return kv.Delete(ctx, "ns", "zz-key")
	})
	p.run(t, "message Save, Get, Delete", func(ctx context.Context) error {
		m, err := f.MessageStore(ctx)
		if err != nil {
			return err
		}
		if err := m.Save(ctx, "zz-msg", spi.MessageHeader{Subject: "s", ContentType: "text/plain"},
			spi.MessageMetaData{}, strings.NewReader("payload")); err != nil {
			return err
		}
		_, _, body, err := m.Get(ctx, "zz-msg")
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, body)
		_ = body.Close()
		return m.Delete(ctx, "zz-msg")
	})

	// Search jobs.
	p.run(t, "search job lifecycle", func(ctx context.Context) error {
		st, err := f.AsyncSearchStore(ctx)
		if err != nil {
			return err
		}
		now := time.Now() // realtime: job timestamps only
		if err := st.CreateJob(ctx, &spi.SearchJob{ID: "zz-job", TenantID: tenant, Status: "RUNNING",
			ModelRef: planModel, Condition: json.RawMessage(`{}`), PointInTime: now, CreateTime: now}); err != nil {
			return err
		}
		if err := st.Heartbeat(ctx, "zz-job", 1); err != nil {
			return err
		}
		ids := func(yield func(string) bool) {
			for i := range 30 {
				if !yield(fmt.Sprintf("zz-r-%d", i)) {
					return
				}
			}
		}
		if err := st.SaveResults(ctx, "zz-job", 1, ids); err != nil {
			return err
		}
		if err := st.UpdateJobStatus(ctx, "zz-job", 1, "SUCCESSFUL", 30, "", now, 1); err != nil {
			return err
		}
		if _, err := st.GetJob(ctx, "zz-job"); err != nil {
			return err
		}
		if _, _, err := st.GetResultIDs(ctx, "zz-job", 10, 10); err != nil {
			return err
		}
		return st.DeleteJob(ctx, "zz-job")
	})

	// Scheduled tasks: arm, read, claim, record, fail, remove.
	sts, err := f.ScheduledTaskStore(p.ctx)
	if err != nil {
		t.Fatalf("ScheduledTaskStore: %v", err)
	}
	nowMs := time.Now().UnixMilli() // realtime: the scheduler's clock argument
	task := func(id string, due int64) spi.ScheduledTask {
		return spi.ScheduledTask{ID: id, TenantID: tenant, Type: spi.ScheduledTaskFireTransition,
			ScheduledTime: due, EntityID: "zz-plain-1", ModelName: planModel.EntityName, ModelVersion: 1,
			SourceState: "OPEN", Transition: id}
	}
	p.run(t, "arm in a transaction", func(ctx context.Context) error {
		_, err := p.inTx(ctx, func(ctx context.Context) error {
			_, err := sts.ReconcileForEntity(ctx, spi.ReconcileRequest{TenantID: tenant, EntityID: "zz-plain-1",
				CurrentState: "OPEN", Arm: []spi.ScheduledTask{task("zz-due", nowMs-1000), task("zz-later", nowMs+3_600_000)}})
			return err
		})
		return err
	})
	p.run(t, "task Get and Query by entity", func(ctx context.Context) error {
		if _, _, err := sts.Get(ctx, tenant, "zz-due"); err != nil {
			return err
		}
		_, err := sts.Query(ctx, tenant, spi.ScheduledTaskQuery{EntityID: "zz-plain-1", Limit: 10})
		return err
	})
	owner := uuid.New()
	var claimed []spi.ScheduledTask
	claim := func(ctx context.Context, at int64) error {
		if err := sts.Heartbeat(ctx, owner); err != nil {
			return err
		}
		var err error
		claimed, err = sts.ClaimDue(ctx, spi.ClaimRequest{Owner: owner, NowMs: at, StaleAfter: time.Minute,
			Limit: 10, PerTenantLimit: 10})
		if err == nil && len(claimed) != 1 {
			err = fmt.Errorf("claimed %d tasks, want 1", len(claimed))
		}
		return err
	}
	p.run(t, "ClaimDue", func(ctx context.Context) error { return claim(ctx, nowMs) })
	ref := func() spi.TaskRef {
		return spi.TaskRef{TenantID: tenant, ID: claimed[0].ID, ArmToken: claimed[0].ArmToken,
			ClaimToken: claimed[0].Claim.Token}
	}
	p.run(t, "MarkUnsafe and RecordAttempt", func(ctx context.Context) error {
		if err := sts.MarkUnsafe(ctx, ref()); err != nil {
			return err
		}
		return sts.RecordAttempt(ctx, ref(), spi.Attempt{Error: "retry", AtMs: nowMs, NextAttemptTime: nowMs,
			ClearOwnMark: true})
	})
	p.run(t, "ClaimDue again", func(ctx context.Context) error { return claim(ctx, nowMs+1) })
	p.run(t, "StampSegment in a transaction", func(ctx context.Context) error {
		_, err := p.inTx(ctx, func(ctx context.Context) error { return sts.StampSegment(ctx, ref(), false) })
		return err
	})
	p.run(t, "Fail", func(ctx context.Context) error {
		return sts.Fail(ctx, ref(), spi.Failure{Reason: spi.FailureRunPanicked, AtMs: nowMs})
	})
	p.run(t, "GiveBackIdle and RetireOwner", func(ctx context.Context) error {
		if _, err := sts.GiveBackIdle(ctx, owner, nil); err != nil {
			return err
		}
		return sts.RetireOwner(ctx, owner)
	})
	p.run(t, "RemoveLife, reconcile cancel, DeleteForEntities", func(ctx context.Context) error {
		later, found, err := sts.Get(ctx, tenant, "zz-later")
		if err != nil || !found {
			return fmt.Errorf("task later: found=%v: %w", found, err)
		}
		if err := sts.RemoveLife(ctx, tenant, "zz-later", later.ArmToken); err != nil {
			return err
		}
		if _, err := sts.ReconcileForEntity(ctx, spi.ReconcileRequest{TenantID: tenant, EntityID: "zz-plain-1",
			CurrentState: "OPEN", Cancel: []string{"zz-due"}}); err != nil {
			return err
		}
		return sts.DeleteForEntities(ctx, tenant, []string{"zz-plain-1"})
	})

	stmts := p.log.list()
	ops := map[string]bool{}
	for _, s := range stmts {
		ops[s.op] = true
	}
	if len(ops) < 20 {
		t.Fatalf("auto_explain reported statements for %d operations; the check would be vacuous", len(ops))
	}
	reported := map[string]bool{}
	for _, s := range stmts {
		read, out := rowsRead(s.plan), rowsOut(s.plan)
		if read <= readFactor*out+readSlack || fkCheckThroughOperatorIndex(s) {
			continue
		}
		key := s.op + "\x00" + s.query
		if reported[key] {
			continue
		}
		reported[key] = true
		var b strings.Builder
		renderPlan(s.plan, 1, &b)
		t.Errorf("%s: a statement read %.0f rows to return or change %.0f:\n  %s\n%s",
			s.op, read, out, strings.Join(strings.Fields(s.query), " "), b.String())
	}
}

// operatorIndex is the data-field index the fixture creates on entities, of
// the shape the documentation gives an operator: it leads with tenant_id.
const operatorIndex = "entities_code_idx"

// fkCheckThroughOperatorIndex reports the one statement the test does not
// hold to the bound: PostgreSQL's own check of entity_versions_entity_fk,
// planned through the operator's data-field index. The check is
// SELECT 1 FROM ONLY entities WHERE tenant_id = $1 AND entity_id = $2, and the
// plugin cannot change its text. For a tenant ANALYZE has not sampled, the
// primary key and an index bound by the tenant alone are both estimated at
// one row, and PostgreSQL may take the second, which reads every entity of
// the tenant. Only a schema change avoids it (see the PostgreSQL plugin
// documentation). Under the default plan_cache_mode the check uses the
// generic plan from its sixth execution on a connection, which takes the
// primary key; this test forces custom plans throughout.
//
// A check planned through any other index is held to the bound like every
// statement.
func fkCheckThroughOperatorIndex(s explainedStmt) bool {
	return strings.Contains(s.query, `FROM ONLY "public"."entities" x`) && planUsesIndex(s.plan, operatorIndex)
}

// planUsesIndex reports whether a node of the plan scans the named index.
func planUsesIndex(n map[string]any, name string) bool {
	if n == nil {
		return false
	}
	if idx, _ := n["Index Name"].(string); idx == name {
		return true
	}
	kids, _ := n["Plans"].([]any)
	for _, k := range kids {
		if m, ok := k.(map[string]any); ok && planUsesIndex(m, name) {
			return true
		}
	}
	return false
}
