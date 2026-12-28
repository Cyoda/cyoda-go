package postgres_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// explainPlan runs "EXPLAIN (FORMAT TEXT) <query>" over conn and returns the
// full plan text (all rows joined with newlines) so callers can assert on
// the plan shape with strings.Contains checks.
func explainPlan(t *testing.T, ctx context.Context, conn *pgxpool.Conn, query string, args ...any) string {
	t.Helper()
	rows, err := conn.Query(ctx, "EXPLAIN (FORMAT TEXT) "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan line: %v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan row iteration: %v", err)
	}
	return strings.Join(lines, "\n")
}

// seedPagePlanEntities saves n entities under mref via the real EntityStore
// (so doc/version/timestamps are the plugin's own shapes, not hand-crafted
// rows), returning nothing — the plan tests only need populated tables, not
// specific IDs.
func seedPagePlanEntities(t *testing.T, factory *postgres.StoreFactory, tenant spi.TenantID, mref spi.ModelRef, n int) {
	t.Helper()
	ctx := ctxWithTenant(tenant)
	lockModels(t, factory, ctx, mref)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for i := 0; i < n; i++ {
		e := &spi.Entity{
			Meta: spi.EntityMeta{
				ID:       idForPlanTest(i),
				ModelRef: mref,
			},
			Data: []byte(`{"i":` + strconv.Itoa(i) + `}`),
		}
		if _, err := store.Save(ctx, e); err != nil {
			t.Fatalf("Save(%d): %v", i, err)
		}
	}
}

func idForPlanTest(i int) string { return "plan-entity-" + strconv.Itoa(i) }

// TestGetPage_NonTx_UsesModelEntityIDIndex is query-shape evidence for
// GetPage's asAt==nil path (entity_store.go's getPageCurrent): idx_entities_
// model_entity_id (migrations/000028_entities_model_modified.up.sql)
// must serve BOTH the tenant/model/model-version equality filter AND the
// ORDER BY entity_id COLLATE "C", without a separate sort step.
//
// It EXPLAINs postgres.GetPageCurrentQueryForTest — the production statement
// itself, not a copy of it — so the plan asserted here is necessarily the plan
// of the query that runs. A re-typed copy kept passing after the production
// ORDER BY was changed underneath it, which is exactly the rot this guards.
func TestGetPage_NonTx_UsesModelEntityIDIndex(t *testing.T) {
	factory := setupEntityTest(t)
	tenant := spi.TenantID("plan-tenant")
	mref := spi.ModelRef{EntityName: "PlanOrder", ModelVersion: "1"}
	seedPagePlanEntities(t, factory, tenant, mref, 20)

	pool := postgres.PoolForTest(factory)
	if pool == nil {
		t.Skip("PoolForTest not available")
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "ANALYZE entities"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	// Force the planner to prefer the index over a seq scan — on a 20-row
	// table the cost crossover to a seq scan has not been reached, so
	// without this the plan would say nothing about whether the index is
	// actually usable for this query shape.
	if _, err := conn.Exec(ctx, "SET enable_seqscan = off"); err != nil {
		t.Fatalf("SET enable_seqscan: %v", err)
	}

	plan := explainPlan(t, ctx, conn, postgres.GetPageCurrentQueryForTest,
		string(tenant), mref.EntityName, mref.ModelVersion, 10, 0)

	if !strings.Contains(plan, "idx_entities_model_entity_id") {
		t.Errorf("GetPage non-tx query must use idx_entities_model_entity_id, got plan:\n%s", plan)
	}
	if strings.Contains(plan, "Sort") {
		t.Errorf("GetPage non-tx query must not need a separate sort step (the index already covers ORDER BY entity_id), got plan:\n%s", plan)
	}
}

// TestGetVersionByTransaction_UsesTransactionIndex is query-shape evidence
// that GetVersionByTransaction's lookup is a point lookup through
// idx_ev_transaction (transaction_id, tenant_id, entity_id, version), rather
// than a scan of the entity's history or of the whole table.
//
// Like the test above, it EXPLAINs the production constant
// (postgres.GetVersionByTransactionQueryForTest) rather than a re-typed copy.
func TestGetVersionByTransaction_UsesTransactionIndex(t *testing.T) {
	factory := setupEntityTest(t)
	tenant := spi.TenantID("plan-tenant-gvbt")
	mref := spi.ModelRef{EntityName: "PlanOrder", ModelVersion: "1"}
	seedPagePlanEntities(t, factory, tenant, mref, 20)

	pool := postgres.PoolForTest(factory)
	if pool == nil {
		t.Skip("PoolForTest not available")
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "ANALYZE entity_versions"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET enable_seqscan = off"); err != nil {
		t.Fatalf("SET enable_seqscan: %v", err)
	}

	plan := explainPlan(t, ctx, conn, postgres.GetVersionByTransactionQueryForTest,
		string(tenant), idForPlanTest(0), "tx-does-not-matter")

	if !strings.Contains(plan, "idx_ev_transaction") {
		t.Errorf("GetVersionByTransaction query must use idx_ev_transaction, got plan:\n%s", plan)
	}
	if strings.Contains(plan, "Seq Scan on entity_versions") {
		t.Errorf("GetVersionByTransaction query must not full-scan entity_versions, got plan:\n%s", plan)
	}
}

// TestGetPage_LargeTenantStopsAtThePage: the page of a large tenant beside many
// small ones reads about its own size and not the model. The planner takes the
// tenant for an average one, whose whole model would fit on the page. Every
// second entity is deleted, so a walk in id order reads two for
// one it returns and entities_state_idx, which has the live ones, looks cheaper.
func TestGetPage_LargeTenantStopsAtThePage(t *testing.T) {
	const entities, limit = 10000, 100
	pool := pitBuffersDB(t, entities, 0)
	ctx := context.Background()
	// Documents of 1 KB, so that a row of the heap costs the planner more than
	// an index entry.
	if _, err := pool.Exec(ctx, `UPDATE entities SET doc = jsonb_build_object('i', 1, 'text', repeat('x', 1000)),
		deleted = substr(entity_id, length('live-') + 1)::int % 2 = 0`); err != nil {
		t.Fatalf("delete every second entity: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc,
		        creation_date, last_modified, state, transition, change_type, change_user, change_user_kind,
		        change_executor_id, change_executor_kind, transaction_id)
		SELECT 'small-' || g, entity_id, model_name, model_version, version, deleted, doc,
		       creation_date, last_modified, state, transition, change_type, change_user, change_user_kind,
		       change_executor_id, change_executor_kind, transaction_id
		  FROM generate_series(1, 500) g, (SELECT * FROM entities LIMIT 50) e`); err != nil {
		t.Fatalf("seed the small tenants: %v", err)
	}
	if _, err := pool.Exec(ctx, "VACUUM ANALYZE entities"); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	model := []any{string(ctTenant), ctModel.EntityName, ctModel.ModelVersion}
	for _, page := range []struct {
		name, sql string
		args      []any
		rows      float64 // what the page may read
	}{
		{"the first page", postgres.GetPageCurrentQueryForTest, append(slices.Clone(model), limit, 0), 3 * limit},
		{"the eleventh page", postgres.GetPageCurrentQueryForTest, append(slices.Clone(model), limit, 10*limit), 25 * limit},
		{"the first page at an instant", postgres.GetPageAtQueryForTest, append(slices.Clone(model), pitBuffersRecent, limit, 0), 3 * limit},
	} {
		root := pitExplain(t, pool, page.sql, page.args...)
		if read := rowsRead(root); read < limit || read > page.rows {
			t.Errorf("%s read %.0f rows, want %d to %.0f; plan:\n%s", page.name, read, limit, page.rows, planText(root))
		}
	}
}
