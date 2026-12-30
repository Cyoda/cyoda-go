package sqlite

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestPlans_FollowTheRowsNotTheTenantsHistory: on a database with history, the
// commit's audit stamp and every read of a latest version reach their rows by
// index columns that name them, never by tenant_id alone, which reads every row
// the tenant ever wrote. The plans hold without planner statistics, which
// nothing in the plugin gathers, and with those an operator's ANALYZE leaves,
// also for a tenant that has grown since: SQLite takes such a tenant for a few
// rows.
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
	// seed gives tenant 4 versions per entity, the model "small" beside "big",
	// and 4 audit events per transaction.
	seed := func(tenant string) {
		t.Helper()
		for _, m := range []struct {
			name string
			rows int
		}{{"small", 40}, {"big", 4000}} {
			exec(`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < ?2 - 1)
			      INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, change_type,
			          state, transition, transaction_id, change_user_kind, change_executor_id, change_executor_kind,
			          created_at, submit_time, data)
			      SELECT ?3, ?1 || (i/4), ?1, '1', i%4 + 1, 'UPDATED', 's', '', 'x' || i, '', '', '', i, i, jsonb('{}') FROM c`,
				m.name, m.rows, tenant)
		}
		// One entity in ten is deleted.
		exec(`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, state, transition,
		          change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id,
		          created_at, updated_at, data)
		      SELECT tenant_id, entity_id, model_name, model_version, version, (submit_time/4)%10 = 0, state, '', change_type, '',
		             '', '', '', '', submit_time-3, submit_time, data
		      FROM entity_versions WHERE tenant_id = ?1 AND version = 4`, tenant)
		exec(`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < 3999)
		      INSERT INTO sm_audit_events (tenant_id, entity_id, event_id, transaction_id, timestamp, doc)
		      SELECT ?1, 'e' || (i/4), 'v' || i, 'x' || (i/4), i, jsonb('{}') FROM c`, tenant)
	}

	// How a latest-version read finds the versions of its entity or model, and
	// how it then fetches each latest one.
	const (
		at       = int64(1) << 50
		entityID = "11111111-1111-4111-8111-111111111111"

		ofEntity = "(tenant_id=? AND entity_id=? AND submit_time<?)"
		// The entities changed since the instant, and the version of each.
		changed   = "SEARCH x USING COVERING INDEX idx_entities_model_changed (tenant_id=? AND model_name=? AND model_version=? AND <expr>>?)"
		itsLatest = "SEARCH v USING COVERING INDEX idx_entity_versions_submit_time (tenant_id=? AND entity_id=? AND submit_time<?)"
		byRowid   = "SEARCH ev USING INTEGER PRIMARY KEY (rowid=?)"
		// The entities unchanged since: the live rows, by a partial index, or in a
		// tenant grown since an ANALYZE by one whose entries say which are live.
		unchanged = "SEARCH entities USING INDEX idx_entities_(model|state|model_id) (tenant_id=? AND model_name=? AND model_version=?)"
		theRow    = "SEARCH ev USING INDEX sqlite_autoindex_entity_versions_1 (tenant_id=? AND entity_id=? AND version=?)"
	)
	check := func(t *testing.T, tenant string) {
		t.Helper()
		s := &entityStore{db: f.db, readDB: f.readDB, tenantID: spi.TenantID(tenant), tm: f.tm, cfg: f.cfg}
		opts := spi.SearchOptions{ModelName: "small", ModelVersion: "1"}
		rowsQuery := func(filter spi.Filter) (string, []any) {
			t.Helper()
			plan, err := planFor(filter)
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			q, args, err := s.snapshotRowsQuery(opts, at, plan, nil, 50)
			if err != nil {
				t.Fatalf("snapshotRowsQuery: %v", err)
			}
			return q, args
		}
		idStateQ, idStateArgs := s.snapshotIDStateQuery(opts, at)
		countQ, countArgs := s.snapshotCountByStateQuery(opts, at)
		rowsQ, rowsArgs := rowsQuery(spi.Filter{})
		byIDQ, byIDArgs := rowsQuery(spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "id",
			Value: entityID, Declared: []spi.DataType{spi.UUIDType}})
		entityArgs := []any{tenant, "big7", at, tenant}
		for _, c := range []struct {
			name  string
			query string
			args  []any
			want  []string
		}{
			{"commit stamps audit events", stampAuditEventsSQL, []any{1, tenant, "x7"},
				[]string{"idx_sm_events_tenant_tx (tenant_id=? AND transaction_id=?)"}},
			{"entity at a snapshot", getSnapshotQuery, entityArgs, []string{ofEntity, theRow}},
			{"entity live at a snapshot", liveAtSnapshotQuery, entityArgs, []string{ofEntity, theRow}},
			{"entity at an instant", getAsAtQuery, entityArgs, []string{ofEntity, theRow}},
			{"model's rows", rowsQ, rowsArgs, []string{unchanged, changed, itsLatest, byRowid}},
			{"model's ids and states", idStateQ, idStateArgs, []string{unchanged, changed, itsLatest, byRowid}},
			{"model's counts by state", countQ, countArgs, []string{
				"SEARCH entities USING COVERING INDEX idx_entities_state (tenant_id=? AND model_name=? AND model_version=?)",
				changed, itsLatest, byRowid}},
			{"model's rows filtered by id", byIDQ, byIDArgs, []string{
				"SEARCH entities USING INDEX sqlite_autoindex_entities_1 (tenant_id=? AND entity_id=?)",
				"AND entity_id=?)", itsLatest, byRowid}},
			{"page of the model", getPageAsAtQuery, []any{tenant, "small", "1", at, 10, 0}, []string{
				"SEARCH x USING COVERING INDEX idx_entities_model_id (tenant_id=? AND model_name=? AND model_version=?)", itsLatest, byRowid}},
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
					const choice = "(model|state|model_id)"
					pattern := strings.ReplaceAll(regexp.QuoteMeta(want), regexp.QuoteMeta(choice), choice)
					if !regexp.MustCompile(pattern).MatchString(plan) {
						t.Errorf("plan lacks %q:\n%s", want, plan)
					}
				}
				if c.name == "page of the model" && strings.Contains(plan, "TEMP B-TREE") {
					t.Errorf("a page sorts:\n%s", plan)
				}
				if strings.Contains(plan, "(tenant_id=?)") {
					t.Errorf("plan reads all the tenant's rows:\n%s", plan)
				}
			})
		}
	}
	seed("t")
	t.Run("no statistics", func(t *testing.T) { check(t, "t") })
	exec("ANALYZE")
	t.Run("after ANALYZE", func(t *testing.T) { check(t, "t") })
	seed("later")
	t.Run("tenant grown after ANALYZE", func(t *testing.T) { check(t, "later") })
}
