package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestPlans_FollowTheRowsNotTheTenantsHistory: on a database with history, the
// commit's audit stamp and every read of a latest version reach their rows by
// index columns that name them, never by tenant_id alone, which reads every row
// the tenant ever wrote. The plans hold without planner statistics, which
// nothing in the plugin gathers, and with those an operator's ANALYZE leaves.
//
// The statements are the ones production runs.
func TestPlans_FollowTheRowsNotTheTenantsHistory(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "plans.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	// 4 versions per entity; the model "small" beside "big" in one tenant.
	for _, m := range []struct {
		name string
		rows int
	}{{"small", 40}, {"big", 4000}} {
		exec(`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < ?2 - 1)
		      INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, change_type,
		          state, transition, transaction_id, change_user_kind, change_executor_id, change_executor_kind,
		          created_at, submit_time, data)
		      SELECT 't', ?1 || (i/4), ?1, '1', i%4 + 1, 'UPDATED', 's', '', 'x' || i, '', '', '', i, i, jsonb('{}') FROM c`,
			m.name, m.rows)
	}
	exec(`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < 3999)
	      INSERT INTO sm_audit_events (tenant_id, entity_id, event_id, transaction_id, timestamp, doc)
	      SELECT 't', 'e' || (i/4), 'v' || i, 'x' || (i/4), i, jsonb('{}') FROM c`)

	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
	opts := spi.SearchOptions{ModelName: "small", ModelVersion: "1"}
	const at = int64(1) << 50
	const entityID = "11111111-1111-4111-8111-111111111111"
	rowsQuery := func(filter spi.Filter) (string, []any) {
		t.Helper()
		plan, err := planFor(filter, versionRows)
		if err != nil {
			t.Fatalf("planFor: %v", err)
		}
		q, args, err := s.snapshotRowsQuery(opts, at, plan, nil, 50, 0)
		if err != nil {
			t.Fatalf("snapshotRowsQuery: %v", err)
		}
		return q, args
	}
	idStateQ, idStateArgs := s.snapshotIDStateBase(opts, at)
	pageQ, pageArgs := rowsQuery(spi.Filter{})
	byIDQ, byIDArgs := rowsQuery(spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "id",
		Value: entityID, Declared: []spi.DataType{spi.UUIDType}})

	// How a latest-version read finds the versions of its entity or model, and
	// how it then fetches each latest one.
	const (
		ofEntity = "(tenant_id=? AND entity_id=? AND submit_time<?)"
		ofModel  = "COVERING INDEX idx_entity_versions_model (tenant_id=? AND model_name=? AND model_version=?)"
		theRow   = "SEARCH ev USING INDEX sqlite_autoindex_entity_versions_1 (tenant_id=? AND entity_id=? AND version=?)"
	)
	entityArgs := []any{"t", "big7", at, "t"}
	check := func(t *testing.T) {
		for _, c := range []struct {
			name  string
			query string
			args  []any
			want  []string
		}{
			{"commit stamps audit events", stampAuditEventsSQL, []any{1, "t", "x7"},
				[]string{"idx_sm_events_tenant_tx (tenant_id=? AND transaction_id=?)"}},
			{"entity at a snapshot", getSnapshotQuery, entityArgs, []string{ofEntity, theRow}},
			{"entity live at a snapshot", liveAtSnapshotQuery, entityArgs, []string{ofEntity, theRow}},
			{"entity at an instant", getAsAtQuery, entityArgs, []string{ofEntity, theRow}},
			{"model's rows", pageQ, pageArgs, []string{ofModel, theRow}},
			{"model's ids and states", idStateQ, idStateArgs, []string{ofModel, theRow}},
			{"model's rows filtered by id", byIDQ, byIDArgs, []string{"entity_id=? AND submit_time<?)", theRow}},
		} {
			t.Run(c.name, func(t *testing.T) {
				rows, err := f.db.Query("EXPLAIN QUERY PLAN "+c.query, c.args...)
				if err != nil {
					t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
				}
				defer rows.Close()
				var steps []string
				for rows.Next() {
					var id, parent, unused int
					var detail string
					if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
						t.Fatalf("scan plan row: %v", err)
					}
					steps = append(steps, detail)
				}
				if err := rows.Err(); err != nil {
					t.Fatalf("plan rows: %v", err)
				}
				plan := strings.Join(steps, "\n")
				for _, want := range c.want {
					if !strings.Contains(plan, want) {
						t.Errorf("plan lacks %q:\n%s", want, plan)
					}
				}
				if strings.Contains(plan, "(tenant_id=?)") {
					t.Errorf("plan reads all the tenant's rows:\n%s", plan)
				}
			})
		}
	}
	t.Run("no statistics", check)
	exec("ANALYZE")
	t.Run("after ANALYZE", check)
}
