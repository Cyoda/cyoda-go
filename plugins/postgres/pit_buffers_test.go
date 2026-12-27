package postgres_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

var (
	pitBuffersStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// pitBuffersRecent is after every change seedPITBuffers writes.
	pitBuffersRecent = pitBuffersStart.Add(24 * time.Hour)
)

const pitBuffersLive = 500

// pitBuffersDB is a database of its own with the given numbers of live and of
// deleted entities of ctTenant in ctModel, analysed. Entities are created one
// millisecond apart. A live
// entity was created and updated, a deleted one created and deleted, one
// second later each. The live ones are written together, so that they fill
// the same table pages whatever the number of deleted ones.
func pitBuffersDB(t *testing.T, live, deleted int) *pgxpool.Pool {
	t.Helper()
	pool := newCTPool(t, freshCTDatabase(t), 2, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	// $1 tenant, $2 model name, $3 model version, $4 the first creation,
	// $5 id prefix, $6 entities, $7 whether version 2 is a deletion.
	const entities = `
		INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc,
		        creation_date, last_modified, state, transition, change_type, change_user, change_user_kind,
		        change_executor_id, change_executor_kind, transaction_id)
		SELECT $1, $5::text || g, $2, $3, 2, $7::bool, '{"i":1}',
		       $4::timestamptz + g * interval '1 ms', $4::timestamptz + g * interval '1 ms' + interval '1 s',
		       (ARRAY['NEW','OPEN','DONE'])[g % 3 + 1], '', CASE WHEN $7::bool THEN 'DELETED' ELSE 'UPDATED' END,
		       'seed', 'user', 'seed', 'user', $5::text || g || '-2'
		  FROM generate_series(1, $6::int) g`
	const versions = `
		INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, valid_time,
		        transaction_time, wall_clock_time, doc, transaction_id, creation_date, state, transition,
		        change_type, change_user, change_user_kind, change_executor_id, change_executor_kind)
		SELECT $1, $5::text || g, $2, $3, v, at, at, at,
		       CASE WHEN v = 2 AND $7::bool THEN NULL ELSE '{"i":1}'::jsonb END, $5::text || g || '-' || v,
		       $4::timestamptz + g * interval '1 ms', (ARRAY['NEW','OPEN','DONE'])[g % 3 + 1], '',
		       CASE WHEN v = 1 THEN 'CREATED' WHEN $7::bool THEN 'DELETED' ELSE 'UPDATED' END,
		       'seed', 'user', 'seed', 'user'
		  FROM generate_series(1, $6::int) g, generate_series(1, 2) v,
		       LATERAL (SELECT $4::timestamptz + g * interval '1 ms' + (v - 1) * interval '1 s' AS at) x`
	for _, group := range []struct {
		prefix  string
		n       int
		deleted bool
	}{{"live-", live, false}, {"deleted-", deleted, true}} {
		for _, stmt := range []string{entities, versions} {
			if _, err := pool.Exec(ctx, stmt, string(ctTenant), ctModel.EntityName, ctModel.ModelVersion,
				pitBuffersStart, group.prefix, group.n, group.deleted); err != nil {
				t.Fatalf("seed: %v", err)
			}
			// Between the two, for the foreign-key check of the versions.
			if _, err := pool.Exec(ctx, "ANALYZE entities, entity_versions"); err != nil {
				t.Fatalf("analyze: %v", err)
			}
		}
	}
	return pool
}

// pitExplain runs a statement and returns the root of its plan.
func pitExplain(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) map[string]any {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
		t.Fatalf("explain: %v\n%s", err, sql)
	}
	var out []struct{ Plan map[string]any }
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 1 {
		t.Fatalf("parse plan: %v\n%s", err, raw)
	}
	return out[0].Plan
}

func planText(root map[string]any) string {
	var b strings.Builder
	renderPlan(root, 0, &b)
	return b.String()
}

// planBuffers is the number of buffers the plan touched.
func planBuffers(root map[string]any) float64 {
	return planNum(root["Shared Hit Blocks"]) + planNum(root["Shared Read Blocks"])
}

// planIndexLoops is the number of times the plan ran a scan of the index, 0
// also where it holds the scan and never ran it.
func planIndexLoops(n map[string]any, index string) float64 {
	var loops float64
	if n["Index Name"] == index {
		loops = planNum(n["Actual Loops"])
	}
	kids, _ := n["Plans"].([]any)
	for _, k := range kids {
		loops += planIndexLoops(k.(map[string]any), index)
	}
	return loops
}

// TestPITReads_BuffersFollowLiveEntities: what a read at a recent instant
// reads follows the entities that exist then, not those that ever existed. The
// instant is after every change, so the changed part of the read is empty.
func TestPITReads_BuffersFollowLiveEntities(t *testing.T) {
	few, many := pitBuffersDB(t, pitBuffersLive, 500), pitBuffersDB(t, pitBuffersLive, 20000)
	at := pitBuffersRecent
	byI := []spi.OrderSpec{{Path: "i", Source: spi.SourceData, Kind: spi.OrderNumeric}}
	search, searchArgs, err := postgres.SearchQueryForTest(ctTenant, dataLeaf(spi.FilterEq, "i", json.Number("1"), spi.Integer),
		spi.SearchOptions{ModelName: ctModel.EntityName, ModelVersion: ctModel.ModelVersion, PointInTime: &at, OrderBy: byI, Limit: pitBuffersLive}, nil)
	if err != nil {
		t.Fatalf("search query: %v", err)
	}
	stats, statsArgs, err := postgres.GroupedAggregateQueryForTest(ctTenant, ctModel, &at,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "i"}}, nil, spi.Filter{})
	if err != nil {
		t.Fatalf("grouped query: %v", err)
	}
	model := []any{string(ctTenant), ctModel.EntityName, ctModel.ModelVersion, at}
	for _, c := range []struct {
		name, sql string
		args      []any
		entities  string // over the rows r, the entities the read counts or returns
	}{
		{"Count", postgres.CountPITQueryForTest, model, "sum(r.count)"},
		{"CountByState", postgres.CountByStatePITQueryForTest(false), model, "sum(r.count)"},
		{"Search with a limit", search, searchArgs, "count(*)"},
		{"GroupedStats by a data field", stats, statsArgs, "sum(r.gs_count)"},
	} {
		for _, pool := range []*pgxpool.Pool{few, many} {
			var n int64
			if err := pool.QueryRow(context.Background(), `SELECT `+c.entities+`::bigint FROM (`+c.sql+`) r`, c.args...).Scan(&n); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if n != pitBuffersLive {
				t.Errorf("%s: %d entities, want the %d live ones", c.name, n, pitBuffersLive)
			}
		}
		small := planBuffers(pitExplain(t, few, c.sql, c.args...))
		root := pitExplain(t, many, c.sql, c.args...)
		big, plan := planBuffers(root), planText(root)
		if small == 0 {
			t.Fatalf("%s: the plan reports no buffers; the check would be vacuous", c.name)
		}
		if big > 2*small {
			t.Errorf("%s at a recent instant reads %.0f buffers with 20,000 deleted entities, %.0f with 500; plan:\n%s", c.name, big, small, plan)
		}
	}
}

// TestGetPageAt_StopsAtThePage: a page at an instant walks the entities in id
// order and stops at the page's end, and only an entity changed since the
// instant costs a probe of the history.
func TestGetPageAt_StopsAtThePage(t *testing.T) {
	const live, limit, changedSince = 5000, 100, 1000
	pool := pitBuffersDB(t, live, 0)
	explain := func(at time.Time, limit int) map[string]any {
		return pitExplain(t, pool, postgres.GetPageAtQueryForTest,
			string(ctTenant), ctModel.EntityName, ctModel.ModelVersion, at, limit, 0)
	}

	page, whole := explain(pitBuffersRecent, limit), explain(pitBuffersRecent, live)
	if rows := planNum(page["Actual Rows"]); rows != limit {
		t.Errorf("the first page has %.0f rows, want %d", rows, limit)
	}
	if rows := planNum(whole["Actual Rows"]); rows != live {
		t.Errorf("the page of the whole model has %.0f rows, want %d", rows, live)
	}
	plan := planText(page)
	if small, big := planBuffers(page), planBuffers(whole); small == 0 || small > big/10 {
		t.Errorf("a page of %d reads %.0f buffers, one of %d reads %.0f", limit, small, live, big)
	}
	// A sort below the walk is the probe's, of one entity's versions.
	above, _, walks := strings.Cut(plan, "idx_entities_model_entity_id")
	if !walks || strings.Contains(above, "Sort") {
		t.Errorf("a page must walk idx_entities_model_entity_id and not sort the entities")
	}
	if probes := planIndexLoops(page, "idx_ev_bitemporal"); probes != 0 {
		t.Errorf("a page after every change probes the history %.0f times", probes)
	}

	// Every entity exists by then, and the last changedSince of them were
	// updated later.
	middle := explain(pitBuffersStart.Add(time.Second+(live-changedSince)*time.Millisecond), live)
	if rows := planNum(middle["Actual Rows"]); rows != live {
		t.Errorf("the page between the changes has %.0f rows, want %d", rows, live)
	}
	if probes := planIndexLoops(middle, "idx_ev_bitemporal"); probes != changedSince {
		t.Errorf("a page probes the history %.0f times for %d changed entities; plan:\n%s", probes, changedSince, planText(middle))
	}
	if t.Failed() {
		t.Logf("plan of the first page:\n%s\nof the whole model:\n%s", plan, planText(whole))
	}
}
