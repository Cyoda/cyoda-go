package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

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

	type base struct {
		name   string
		query  string
		args   []any
		prefix string
	}
	current, currentArgs := s.searchCurrentStateBase(opts)
	snapshot, snapshotArgs := s.searchSnapshotBase(opts, 1000)
	bases := []base{
		{"current", current, currentArgs, ""},
		{"version", snapshot, snapshotArgs, "ev"},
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
				order, err := orderByClause([]spi.OrderSpec{{Source: spi.SourceMeta, Path: name}}, b.prefix)
				if err != nil {
					t.Fatalf("orderByClause: %v", err)
				}
				stmts := []string{
					b.query + " AND (" + plan.where + ")" + order,
					"SELECT COUNT(*) FROM (" + b.query + ") pit WHERE 1 = 1 AND (" + plan.where + ") GROUP BY state",
				}
				for _, q := range stmts {
					rows, err := f.db.Query("EXPLAIN QUERY PLAN "+q, append(append([]any{}, b.args...), plan.args...)...)
					if err != nil {
						t.Fatalf("statement does not compile: %v\n%s", err, q)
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

// Count by state searches the state index.
func TestCountByState_UsesStateIndex(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	rows, err := f.db.Query("EXPLAIN QUERY PLAN "+countByStateQuery+" GROUP BY state", "t", "M", "1")
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan: %v", err)
		}
		plan = append(plan, detail)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "INDEX idx_entities_state") {
		t.Errorf("count by state plan does not use idx_entities_state:\n%s", strings.Join(plan, "\n"))
	}
}
