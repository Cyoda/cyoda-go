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

// TestSnapshotBaseProjectsBlob pins how the point-in-time statements read
// the data. The version base exposes the data as stored (the JSONB BLOB);
// filter, sort, group and aggregate expressions read that BLOB directly, and
// json() turns it into text only where a statement outputs the data. A base
// that projected json(ev.data) would have every data expression above it
// render the document as text and parse it again. The full-row statement is
// TestSnapshotRowsQuery_OrdersKeysThenReadsData's.
func TestSnapshotBaseProjectsBlob(t *testing.T) {
	s := &entityStore{tenantID: "t1"}
	model := spi.ModelRef{EntityName: "m", ModelVersion: "1"}
	at := time.UnixMicro(1_000_000)

	t.Run("grouped aggregate at an instant reads the BLOB", func(t *testing.T) {
		groupExpr, _, err := groupExprToSQL(spi.GroupExpr{Kind: spi.GroupExprDataPath, Path: "g"})
		if err != nil {
			t.Fatal(err)
		}
		agg, err := aggregateExprToSQL(spi.AggregateExpr{Op: spi.AggSum, Field: "x"})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := planFor(spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "k", Value: "v", Declared: []spi.DataType{spi.String}})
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
		if !strings.Contains(q, "json_extract(data, '$.g')") || !strings.Contains(q, "json_extract(data, '$.x')") {
			t.Fatalf("grouped point-in-time statement lost its data expressions:\n%s", q)
		}
	})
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
	plan, err := planFor(spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "k", Value: "v", Declared: []spi.DataType{spi.String}})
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

			rows, err := f.db.Query("EXPLAIN QUERY PLAN "+q, args...)
			if err != nil {
				t.Fatalf("explain: %v\n%s", err, q)
			}
			defer rows.Close()
			for rows.Next() {
				var id, parent, notUsed int
				var detail string
				if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
					t.Fatalf("scan plan: %v", err)
				}
				if parent == 0 && strings.HasPrefix(detail, "USE TEMP B-TREE") {
					t.Errorf("the outer query sorts (%s): its rows carry the data:\n%s", detail, q)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("plan rows: %v", err)
			}
		})
	}
}
