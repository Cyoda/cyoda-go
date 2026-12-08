package sqlite

import (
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
// render the document as text and parse it again.
func TestSnapshotBaseProjectsBlob(t *testing.T) {
	s := &entityStore{tenantID: "t1"}
	model := spi.ModelRef{EntityName: "m", ModelVersion: "1"}
	at := time.UnixMicro(1_000_000)

	t.Run("search base renders the data once, for output", func(t *testing.T) {
		q, _ := s.searchSnapshotBase(spi.SearchOptions{ModelName: model.EntityName, ModelVersion: model.ModelVersion}, timeToMicro(at))
		if n := strings.Count(q, "json("); n != 1 || !strings.Contains(q, "json(ev.data) AS data") {
			t.Fatalf("search base has %d json() calls, want exactly the output column json(ev.data) AS data:\n%s", n, q)
		}
	})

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
