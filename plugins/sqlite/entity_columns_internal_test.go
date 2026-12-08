package sqlite

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// Every meta name a filter or sort may use plans, on the current-state base
// and on the version base (point-in-time and in-transaction reads, grouped
// statistics at an instant), to a statement SQLite compiles against the
// migrated schema: each name resolves to an existing, unambiguous column.
func TestMetaFieldColumns_EveryNameEveryBase(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "cols.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
	opts := spi.SearchOptions{ModelName: "M", ModelVersion: "1"}

	model := spi.ModelRef{EntityName: opts.ModelName, ModelVersion: opts.ModelVersion}
	at := time.UnixMicro(1000)

	// search builds a base's full-row search statement.
	type base struct {
		name        string
		search      func(plan sqlPlan, order []spi.OrderSpec) (string, []any, error)
		pointInTime *time.Time
	}
	bases := []base{
		{"current", func(plan sqlPlan, order []spi.OrderSpec) (string, []any, error) {
			return s.currentRowsQuery(opts, plan, order, -1)
		}, nil},
		{"version", func(plan sqlPlan, order []spi.OrderSpec) (string, []any, error) {
			return s.snapshotRowsQuery(opts, timeToMicro(at), plan, order, -1, 0)
		}, &at},
	}

	if len(metaFieldColumn) != 6 {
		t.Fatalf("metaFieldColumn has %d names, want the six canonical ones", len(metaFieldColumn))
	}
	for name := range metaFieldColumn {
		for _, b := range bases {
			t.Run(b.name+"/"+name, func(t *testing.T) {
				plan, err := planFor(spi.Filter{Op: spi.FilterNotNull, Source: spi.SourceMeta, Path: name})
				if err != nil {
					t.Fatalf("planFor: %v", err)
				}
				search, searchArgs, err := b.search(plan, []spi.OrderSpec{{Source: spi.SourceMeta, Path: name}})
				if err != nil {
					t.Fatalf("search statement: %v", err)
				}
				grouped, groupedArgs, _ := s.groupedAggregateQuery(model, []string{"state"},
					[]string{"state AS gk_0", "COUNT(*) AS gs_count"}, plan,
					spi.GroupedAggregationsOptions{PointInTime: b.pointInTime, MaxBuckets: 10})
				stmts := []struct {
					q    string
					args []any
				}{
					{search, searchArgs},
					{grouped, groupedArgs},
				}
				for _, st := range stmts {
					rows, err := f.db.Query("EXPLAIN QUERY PLAN "+st.q, st.args...)
					if err != nil {
						t.Fatalf("statement does not compile: %v\n%s", err, st.q)
					}
					_ = rows.Close()
				}
				if !strings.Contains(plan.where, metaFieldColumn[name]) {
					t.Errorf("where %q does not name column %q", plan.where, metaFieldColumn[name])
				}
			})
		}
	}
}

// Count by state, unfiltered and filtered, reads idx_entities_state alone
// (a covering index): no entities row, and so no document, is read.
func TestCountByState_ReadsStateIndexOnly(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	for _, n := range []int{0, 1, 3} {
		q := countByStateSQL(n)
		args := []any{"t", "M", "1"}
		for i := 0; i < n; i++ {
			args = append(args, "S")
		}
		rows, err := f.db.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan: %v", err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		if !strings.Contains(strings.Join(plan, "\n"), "USING COVERING INDEX idx_entities_state") {
			t.Errorf("count by state with %d states does not read idx_entities_state alone:\n%s", n, strings.Join(plan, "\n"))
		}
	}
}

// Grouping current state by state alone, unfiltered and with a state filter,
// reads idx_entities_state alone, as count by state does.
func TestGroupedByState_ReadsStateIndexOnly(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
	model := spi.ModelRef{EntityName: "M", ModelVersion: "1"}
	for name, plan := range map[string]sqlPlan{
		"unfiltered":   {},
		"state filter": {where: "state = ?", args: []any{"S"}},
	} {
		q, args, db := s.groupedAggregateQuery(model, []string{"state"},
			[]string{"state AS gk_0", "COUNT(*) AS gs_count"}, plan,
			spi.GroupedAggregationsOptions{MaxBuckets: 10})
		rows, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("%s: explain: %v\n%s", name, err, q)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan: %v", err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		if !strings.Contains(strings.Join(plan, "\n"), "USING COVERING INDEX idx_entities_state") {
			t.Errorf("%s: grouping by state does not read idx_entities_state alone:\n%s\n%s", name, q, strings.Join(plan, "\n"))
		}
	}
}

// In-transaction Delete and Exists ask only whether the entity is live at
// the transaction's snapshot: their statement reads no document.
func TestLiveAtSnapshotQuery_ReadsNoDocument(t *testing.T) {
	if regexp.MustCompile(`\bdata\b`).MatchString(liveAtSnapshotQuery) {
		t.Errorf("liveAtSnapshotQuery names a data column:\n%s", liveAtSnapshotQuery)
	}
	if strings.Contains(liveAtSnapshotQuery, "json") {
		t.Errorf("liveAtSnapshotQuery calls a json function:\n%s", liveAtSnapshotQuery)
	}
}
