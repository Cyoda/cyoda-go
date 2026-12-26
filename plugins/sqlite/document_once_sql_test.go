package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestGroupedAtInstantReadsBlob pins how the grouped-aggregate statement at
// an instant reads the data: its group, aggregate and filter expressions read
// the version's data as stored (the JSONB BLOB) and nothing renders it as text
// (json()). A version base that projected json(ev.data) would have every data
// expression above it render the document as text and parse it again. The
// point-in-time full-row statement is
// TestSnapshotRowsQuery_OrdersKeysThenReadsData's.
func TestGroupedAtInstantReadsBlob(t *testing.T) {
	s := &entityStore{tenantID: "t1"}
	model := spi.ModelRef{EntityName: "m", ModelVersion: "1"}
	at := time.UnixMicro(1_000_000)

	groupExpr, _, err := groupExprToSQL(spi.GroupExpr{Kind: spi.GroupExprDataPath, Path: "g"})
	if err != nil {
		t.Fatal(err)
	}
	agg, err := aggregateExprToSQL(spi.AggregateExpr{Op: spi.AggSum, Field: "x"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planFor(spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "k", Value: "v", Declared: []spi.DataType{spi.String}}, versionRows)
	if err != nil {
		t.Fatal(err)
	}
	q, _, _ := s.groupedAggregateQuery(model, []string{groupExpr},
		[]string{groupExpr + " AS gk_0", "COUNT(*) AS gs_count", agg + " AS agg_0"}, plan,
		spi.GroupedAggregationsOptions{PointInTime: &at, MaxBuckets: 10})
	if strings.Contains(q, "json(") {
		t.Fatalf("grouped point-in-time statement renders the data as text (json()); "+
			"its group, aggregate and filter expressions must read the BLOB:\n%s", q)
	}
	if !strings.Contains(q, "cyoda_group_key(data -> '$.g'") || !strings.Contains(q, "json_extract(data, '$.x')") {
		t.Fatalf("grouped point-in-time statement lost its data expressions:\n%s", q)
	}
}

// TestSnapshotRowsQuery_OrdersKeysThenReadsData pins late materialisation of
// the point-in-time and in-transaction full-row statement. The filter, the
// ORDER BY and the LIMIT/OFFSET run in a subquery that carries the metadata
// columns and the sort keys only; the outer query fetches each chosen row's
// data and renders it as JSON text (json(), once), so a sort orders keys,
// never documents, and a page reads the data of its own rows only.
func TestSnapshotRowsQuery_OrdersKeysThenReadsData(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "rows.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
	opts := spi.SearchOptions{ModelName: "M", ModelVersion: "1"}
	plan, err := planFor(spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "k", Value: "v", Declared: []spi.DataType{spi.String}}, versionRows)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name          string
		order         []spi.OrderSpec
		limit, offset int
	}{
		{"default order, one page", nil, 10, 5},
		{"data sort key, bounded", []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric, Desc: true}}, 11, 0},
		{"data sort key, unbounded", []spi.OrderSpec{{Path: "s", Source: spi.SourceData, Kind: spi.OrderText}}, -1, 0},
		{"metadata sort key, unbounded", []spi.OrderSpec{{Path: "creationDate", Source: spi.SourceMeta, Kind: spi.OrderTemporal}}, -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, args, err := s.snapshotRowsQuery(opts, 1000, plan, tc.order, tc.limit, tc.offset)
			if err != nil {
				t.Fatalf("snapshotRowsQuery: %v", err)
			}
			assertLateRows(t, f.db, q, args)
		})
	}
}

// TestCurrentRowsQuery_SortedRowsReadDataLate pins the current-state full-row
// statement. In entity_id order (the default) the model index serves the
// order: the statement reads each row's data once, for output, and sorts
// nothing. With any requested sort key the order is not index-served, so the
// statement is late-materialised as snapshotRowsQuery's is: a subquery filters,
// sorts and bounds over the metadata columns and the sort keys, and the outer
// query reads and renders the data of the chosen rows only.
func TestCurrentRowsQuery_SortedRowsReadDataLate(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "current.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
	opts := spi.SearchOptions{ModelName: "M", ModelVersion: "1"}
	plan, err := planFor(spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "k", Value: "v", Declared: []spi.DataType{spi.String}}, currentRows)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		order []spi.OrderSpec
	}{
		{"default order", nil},
		{"entity_id order", []spi.OrderSpec{{Path: "id", Source: spi.SourceMeta}}},
		{"entity_id order, descending", []spi.OrderSpec{{Path: "id", Source: spi.SourceMeta, Desc: true}}},
	} {
		t.Run(tc.name+" reads the data once, unsorted", func(t *testing.T) {
			q, args, err := s.currentRowsQuery(opts, plan, tc.order, 11)
			if err != nil {
				t.Fatalf("currentRowsQuery: %v", err)
			}
			if strings.Count(q, "json(") != 1 || regexp.MustCompile(`FROM\s*\(`).MatchString(q) {
				t.Errorf("want one statement over entities with json() once:\n%s", q)
			}
			for _, r := range queryPlan(t, f.db, q, args) {
				if strings.HasPrefix(r.detail, "USE TEMP B-TREE") {
					t.Errorf("entity_id order must be index-served, got %s:\n%s", r.detail, q)
				}
			}
		})
	}
	for _, tc := range []struct {
		name  string
		order []spi.OrderSpec
		limit int
	}{
		{"data sort key, bounded", []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric, Desc: true}}, 11},
		{"data sort key, unbounded", []spi.OrderSpec{{Path: "s", Source: spi.SourceData, Kind: spi.OrderText}}, -1},
		{"metadata sort key, unbounded", []spi.OrderSpec{{Path: "creationDate", Source: spi.SourceMeta, Kind: spi.OrderTemporal}}, -1},
		{"entity_id then a data sort key", []spi.OrderSpec{{Path: "id", Source: spi.SourceMeta}, {Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}}, 11},
		{"data field named id", []spi.OrderSpec{{Path: "id", Source: spi.SourceData}}, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, args, err := s.currentRowsQuery(opts, plan, tc.order, tc.limit)
			if err != nil {
				t.Fatalf("currentRowsQuery: %v", err)
			}
			assertLateRows(t, f.db, q, args)
		})
	}
}

// assertLateRows asserts a full-row statement is late-materialised: json()
// once, in the outer projection; the filter, ORDER BY and LIMIT/OFFSET in the
// FROM subquery; no filter or data expression in the outer query; and no sort
// at the outer level (the outer ORDER BY is served by the subquery's order).
func assertLateRows(t *testing.T, db *sql.DB, q string, args []any) {
	t.Helper()
	from := regexp.MustCompile(`FROM\s*\(`).FindStringIndex(q)
	if from == nil {
		t.Fatalf("no FROM subquery:\n%s", q)
	}
	projection := q[:from[0]]
	depth, end := 0, -1
	for i := from[1] - 1; i < len(q); i++ {
		if q[i] == '(' {
			depth++
		} else if q[i] == ')' {
			depth--
			if depth == 0 {
				end = i
				break
			}
		}
	}
	if end < 0 {
		t.Fatalf("unbalanced subquery:\n%s", q)
	}
	subquery, outer := q[from[1]:end], q[end+1:]

	if strings.Count(q, "json(") != 1 || !strings.Contains(projection, "json(") {
		t.Errorf("json() must appear once, in the outer projection:\n%s", q)
	}
	if !strings.Contains(subquery, "ORDER BY") || !strings.Contains(subquery, "LIMIT ? OFFSET ?") {
		t.Errorf("the filter, ORDER BY and LIMIT/OFFSET must run in the subquery:\n%s", q)
	}
	if strings.Contains(outer, "json_extract") || strings.Contains(outer, "WHERE") {
		t.Errorf("the outer query must neither filter nor evaluate a data expression:\n%s", q)
	}
	for _, r := range queryPlan(t, db, q, args) {
		if r.parent == 0 && strings.HasPrefix(r.detail, "USE TEMP B-TREE") {
			t.Errorf("the outer query sorts (%s): its rows carry the data:\n%s", r.detail, q)
		}
	}
}

// planRow is one row of EXPLAIN QUERY PLAN: its parent and its detail.
type planRow struct {
	parent int
	detail string
}

// queryPlan returns q's query plan.
func queryPlan(t *testing.T, db *sql.DB, q string, args []any) []planRow {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("explain: %v\n%s", err, q)
	}
	defer rows.Close()
	var out []planRow
	for rows.Next() {
		var id, notUsed int
		var r planRow
		if err := rows.Scan(&id, &r.parent, &notUsed, &r.detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return out
}
