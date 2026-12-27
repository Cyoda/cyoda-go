package postgres_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

var (
	pitBuffersStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// pitBuffersRecent is after every change seedPITBuffers writes.
	pitBuffersRecent = pitBuffersStart.Add(24 * time.Hour)
)

const pitBuffersLive = 500

// pitBuffersDB is a database of its own with pitBuffersLive live entities of
// ctTenant in ctModel and the given number of deleted ones, analysed. A live
// entity was created and updated, a deleted one created and deleted, one
// second later each. The live ones are written together, so that they fill
// the same table pages whatever the number of deleted ones.
func pitBuffersDB(t *testing.T, deleted int) *pgxpool.Pool {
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
	}{{"live-", pitBuffersLive, false}, {"deleted-", deleted, true}} {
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

// pitBuffers runs a statement and returns the buffers it touched and its plan.
func pitBuffers(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) (float64, string) {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
		t.Fatalf("explain: %v\n%s", err, sql)
	}
	var out []struct{ Plan map[string]any }
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 1 {
		t.Fatalf("parse plan: %v\n%s", err, raw)
	}
	var plan strings.Builder
	renderPlan(out[0].Plan, 0, &plan)
	return planNum(out[0].Plan["Shared Hit Blocks"]) + planNum(out[0].Plan["Shared Read Blocks"]), plan.String()
}

// TestPITCount_BuffersFollowLiveEntities: what a count at a recent instant
// reads follows the entities that exist then, not those that ever existed.
func TestPITCount_BuffersFollowLiveEntities(t *testing.T) {
	few, many := pitBuffersDB(t, 500), pitBuffersDB(t, 20000)
	args := []any{string(ctTenant), ctModel.EntityName, ctModel.ModelVersion, pitBuffersRecent}
	for name, sql := range map[string]string{
		"Count":        postgres.CountPITQueryForTest,
		"CountByState": postgres.CountByStatePITQueryForTest(false),
	} {
		small, _ := pitBuffers(t, few, sql, args...)
		big, plan := pitBuffers(t, many, sql, args...)
		if small == 0 {
			t.Fatalf("%s: the plan reports no buffers; the check would be vacuous", name)
		}
		if big > 2*small {
			t.Errorf("%s at a recent instant reads %.0f buffers with 20,000 deleted entities, %.0f with 500; plan:\n%s", name, big, small, plan)
		}
	}
}
