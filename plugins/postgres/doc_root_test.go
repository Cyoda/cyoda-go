package postgres

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// The document root a statement's fragments read, chosen per statement shape.
//
// Over entities an expression an index on the table serves
// reads the stored column, e.stored_doc: a String EQUALS, range or
// STARTS_WITH, a numeric comparison, a boolean EQUALS, a date key, and the key
// of a sort Iterate runs. The keys of a sort Search runs, every other read of the document, and every one of those no index
// serves, read the value decompressed once per row, doc. That holds for the
// current state and for the unchanged part of a read at an instant. In the
// changed part every read is of the decompressed value at the level of the
// derived table latest, where no entities index serves.

var (
	rootModel = spi.ModelRef{EntityName: "m", ModelVersion: "1"}

	rootFilter = spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{
		dataFilter(spi.FilterEq, "region", "r-07", spi.String),
		dataRange(spi.FilterBetweenInclusive, "priority", num("1"), num("5"), spi.Integer),
		dataRange(spi.FilterBetween, "when", "2024-01-01", "2024-12-31", spi.LocalDate),
		dataFilter(spi.FilterContains, "name", "ab", spi.String),
	}}
	rootOrder = []spi.OrderSpec{
		{Path: "amount", Source: spi.SourceData, Desc: true, Kind: spi.OrderNumeric},
		{Path: "when", Source: spi.SourceData, Kind: spi.OrderTemporal, Type: spi.LocalDate},
	}
	flagOnly = dataFilter(spi.FilterEq, "flag", true, spi.Boolean)
)

// filterFragments are the reads of rootFilter an index can match, over a root.
func filterFragments(root string) []*regexp.Regexp {
	q := regexp.QuoteMeta
	return []*regexp.Regexp{
		regexp.MustCompile(q(`(`+root+`->>'region') COLLATE "C" = `) + `\$\d+`),
		regexp.MustCompile(q(`cyoda_jsonb_numeric(`+root+`->'priority') >= `) + `\$\d+` + q(`::numeric AND cyoda_jsonb_numeric(`+root+`->'priority') <= `)),
		regexp.MustCompile(q(`cyoda_date_key(`+root+`->'when', 'LOCAL_DATE') > `) + `\$\d+` + q(` AND cyoda_date_key(`+root+`->'when', 'LOCAL_DATE') < `)),
	}
}

// rootFragments are the reads of rootFilter and of rootOrder, as an ORDER BY
// over the document, an index can match, over a root.
func rootFragments(root string) []*regexp.Regexp {
	q := regexp.QuoteMeta
	return append(filterFragments(root),
		regexp.MustCompile(q(` ORDER BY cyoda_number_order(`+root+`->'amount') DESC NULLS LAST, CASE jsonb_typeof(doc->'amount')`)),
		regexp.MustCompile(q(`, cyoda_date_key(`+root+`->'when', 'LOCAL_DATE') NULLS LAST, CASE jsonb_typeof(doc->'when')`)),
	)
}

// wholeFilterFragments are the reads of rootFilter no index serves: the test of
// the kind, the admission of the number and CONTAINS.
var wholeFilterFragments = []string{
	`jsonb_typeof(doc->'region') = 'string'`,
	`(cyoda_jsonb_numeric(doc->'priority')) = trunc(cyoda_jsonb_numeric(doc->'priority'))`,
	`jsonb_typeof(doc->'name') = 'string' AND strpos((doc->>'name') COLLATE "C", `,
}

// wholeFragments are the reads of rootFilter and rootOrder no index serves:
// those of the filter and the stray tail of a sort.
var wholeFragments = append(slices.Clone(wholeFilterFragments),
	`CASE WHEN cyoda_date_key(doc->'when', 'LOCAL_DATE') IS NULL THEN 2 END`,
	`cyoda_string_key(doc->'amount') COLLATE "C" DESC NULLS LAST, cyoda_bool_key(doc->'amount') DESC NULLS LAST`,
	`cyoda_number_order(doc->'when') NULLS LAST, CASE WHEN cyoda_date_key(doc->'when', 'LOCAL_DATE') IS NULL THEN cyoda_string_key(doc->'when') END COLLATE "C" NULLS LAST, cyoda_bool_key(doc->'when') NULLS LAST`,
)

// projectedKeys are the keys of rootOrder as a part of Search's statement
// projects them.
var projectedKeys = []string{
	`, cyoda_number_order(doc->'amount') AS sk_0, CASE jsonb_typeof(doc->'amount')`,
	`, cyoda_date_key(doc->'when', 'LOCAL_DATE') AS sk_4, CASE jsonb_typeof(doc->'when')`,
}

func assertFragments(t *testing.T, sql string, res []*regexp.Regexp, whole []string) {
	t.Helper()
	for _, re := range res {
		if !re.MatchString(sql) {
			t.Errorf("missing %s:\n%s", re, sql)
		}
	}
	for _, s := range whole {
		if !strings.Contains(sql, s) {
			t.Errorf("missing %s:\n%s", s, sql)
		}
	}
}

func TestDocRoot_CurrentStateIndexable(t *testing.T) {
	t.Run("no index: every read over the decompressed value", func(t *testing.T) {
		sql, _, err := EntityScanQueryForTest("t", false, rootModel, nil, rootFilter, rootOrder)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		assertFragments(t, sql, rootFragments("doc"), wholeFragments)
		if strings.Contains(sql, "e.stored_doc->") {
			t.Errorf("a statement no index serves reads the stored column:\n%s", sql)
		}
		if n := strings.Count(sql, "jsonb_concat(e.stored_doc, '{}'::jsonb) AS d(doc)"); n != 1 {
			t.Errorf("the document is decompressed %d times, want once:\n%s", n, sql)
		}
	})
	t.Run("served: index-matchable over the stored column, the rest over the decompressed value", func(t *testing.T) {
		sql, _, err := EntityScanQueryEveryIndexForTest("t", false, rootModel, nil, rootFilter, rootOrder)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		assertFragments(t, sql, rootFragments("e.stored_doc"), wholeFragments)
		// Every condition is in the one entities-level WHERE.
		where, order := strings.Index(sql, "AND NOT deleted"), strings.Index(sql, " ORDER BY ")
		stored := strings.Index(sql, "(e.stored_doc->>'region')")
		if strings.Count(sql, "WHERE") != 1 || where < 0 || stored < where || stored > order {
			t.Errorf("the conditions are not in the entities-level WHERE:\n%s", sql)
		}
		if n := strings.Count(sql, "jsonb_concat(e.stored_doc, '{}'::jsonb) AS d(doc)"); n != 1 {
			t.Errorf("the document is decompressed %d times, want once:\n%s", n, sql)
		}
	})
	t.Run("no index: a boolean EQUALS reads the decompressed value", func(t *testing.T) {
		sql, _, err := EntityScanQueryForTest("t", false, rootModel, nil, flagOnly, nil)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		if !strings.Contains(sql, `AND ((doc->'flag' = 'true'::jsonb))`) && !strings.Contains(sql, `AND (doc->'flag' = 'true'::jsonb)`) {
			t.Errorf("want the boolean EQUALS over the decompressed value:\n%s", sql)
		}
		if !strings.Contains(sql, "jsonb_concat(e.stored_doc, '{}'::jsonb) AS d(doc)") {
			t.Errorf("want the document decompressed:\n%s", sql)
		}
	})
	t.Run("served: only index-matchable reads decompress nothing", func(t *testing.T) {
		sql, _, err := EntityScanQueryEveryIndexForTest("t", false, rootModel, nil, flagOnly, nil)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		if !strings.Contains(sql, `e.stored_doc->'flag' = 'true'::jsonb`) || !strings.Contains(sql, "doc AS stored_doc") {
			t.Errorf("want the boolean EQUALS over the stored column:\n%s", sql)
		}
		if strings.Contains(sql, "jsonb_concat") {
			t.Errorf("a statement that reads only the stored column decompresses the document:\n%s", sql)
		}
	})
}

// TestDocRoot_PointInTimeParts: at an instant the unchanged part of a search
// reads the stored column where an index serves a condition, as a statement
// over the current state does, and the changed part never does. The keys of the
// sort read the decompressed document in both.
func TestDocRoot_PointInTimeParts(t *testing.T) {
	at := time.Unix(0, 0)
	s := &entityStore{tenantID: "t"}
	for name, c := range map[string]struct {
		root   docRoot
		stored string
	}{
		"no index": {statementRoot(false), "doc"},
		"served":   {everyIndex(), "e.stored_doc"},
	} {
		t.Run(name, func(t *testing.T) {
			sql, _, residual, err := s.searchQuery(c.root, rootFilter, spi.SearchOptions{
				ModelName: rootModel.EntityName, ModelVersion: rootModel.ModelVersion, PointInTime: &at, OrderBy: rootOrder, Limit: 10}, nil)
			if err != nil || residual != nil {
				t.Fatalf("search query: residual %t, %v", residual != nil, err)
			}
			unchanged, changed := PITPartsForTest(t, sql)
			whole := append(slices.Clone(wholeFilterFragments), projectedKeys...)
			assertFragments(t, unchanged, filterFragments(c.stored), whole)
			assertFragments(t, changed, filterFragments("doc"), whole)
			assertHistoryReads(t, changed)
		})
	}
}

// assertHistoryReads fails unless sql, the changed part of a statement at an
// instant, reads no path from the stored column, decompresses the document once
// in the version lateral, and reads no path inside that lateral: every path is
// read at the level of latest or above.
func assertHistoryReads(t *testing.T, sql string) {
	t.Helper()
	if strings.Contains(sql, "e.stored_doc") || regexp.MustCompile(`stored_doc\s*->`).MatchString(sql) {
		t.Errorf("the changed part reads a path from the stored column:\n%s", sql)
	}
	if n := strings.Count(sql, "jsonb_concat(y.stored_doc, '{}'::jsonb) AS doc"); n != 1 {
		t.Errorf("the document is decompressed %d times in the version lateral, want once:\n%s", n, sql)
	}
	lateral, fence := strings.Index(sql, "CROSS JOIN LATERAL ("), strings.Index(sql, "OFFSET 0")
	if lateral < 0 || fence < lateral || strings.Contains(sql[lateral:fence], "doc->") {
		t.Errorf("a path is read inside the version lateral:\n%s", sql)
	}
}

func TestDocRoot_GroupedShapes(t *testing.T) {
	at := time.Unix(0, 0)
	byRegion := []spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}}
	byState := []spi.GroupExpr{{Kind: spi.GroupExprState}}
	total := []spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}}
	regionAndFlag := spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{dataFilter(spi.FilterEq, "region", "r-07", spi.String), flagOnly}}
	grouped := func(t *testing.T, pit *time.Time, groupBy []spi.GroupExpr, aggs []spi.AggregateExpr, filter spi.Filter) string {
		t.Helper()
		sql, _, err := GroupedAggregateQueryEveryIndexForTest("t", false, rootModel, pit, groupBy, aggs, filter)
		if err != nil {
			t.Fatalf("grouped query: %v", err)
		}
		return sql
	}

	t.Run("current/data keys and aggregates", func(t *testing.T) {
		sql := grouped(t, nil, byRegion, total, regionAndFlag)
		assertFragments(t, sql, []*regexp.Regexp{
			regexp.MustCompile(regexp.QuoteMeta(`(e.stored_doc->>'region') COLLATE "C" = `) + `\$\d+`),
		}, []string{
			`e.stored_doc->'flag' = 'true'::jsonb`,
			`jsonb_typeof(doc->'region') = 'string'`,
			`CASE WHEN jsonb_typeof(doc->'region') IN ('string','number','boolean') THEN doc->'region' END AS gk_0`,
			`CASE WHEN jsonb_typeof(doc->'amount') = 'number'`,
		})
		if n := strings.Count(sql, "jsonb_concat(e.stored_doc, '{}'::jsonb) AS d(doc)"); n != 1 {
			t.Errorf("the document is decompressed %d times, want once:\n%s", n, sql)
		}
	})
	t.Run("current/state key, stored reads only", func(t *testing.T) {
		sql := grouped(t, nil, byState, nil, flagOnly)
		if !strings.Contains(sql, `e.stored_doc->'flag' = 'true'::jsonb`) {
			t.Errorf("want the boolean EQUALS over the stored column:\n%s", sql)
		}
		if strings.Contains(sql, "jsonb_concat") {
			t.Errorf("a statement that reads only the stored column decompresses the document:\n%s", sql)
		}
	})
	t.Run("current/state key, boolean EQUALS no index serves", func(t *testing.T) {
		sql, _, err := GroupedAggregateQueryForTest("t", false, rootModel, nil, byState, nil, flagOnly)
		if err != nil {
			t.Fatalf("grouped query: %v", err)
		}
		if strings.Contains(sql, "e.stored_doc->") || !strings.Contains(sql, `doc->'flag' = 'true'::jsonb`) ||
			!strings.Contains(sql, "jsonb_concat(e.stored_doc, '{}'::jsonb) AS d(doc)") {
			t.Errorf("want the boolean EQUALS over the decompressed value:\n%s", sql)
		}
	})
	t.Run("current/state key, metadata filter", func(t *testing.T) {
		sql := grouped(t, nil, byState, nil, metaFilter(spi.FilterEq, "state", "s"))
		if strings.Contains(sql, "doc") {
			t.Errorf("a statement that reads no document names it:\n%s", sql)
		}
	})
	t.Run("asAt/data keys and aggregates", func(t *testing.T) {
		unchanged, changed := PITPartsForTest(t, grouped(t, &at, byRegion, total, regionAndFlag))
		assertFragments(t, unchanged, nil, []string{`(e.stored_doc->>'region') COLLATE "C" = $`, `e.stored_doc->'flag' = 'true'::jsonb`})
		assertFragments(t, changed, []*regexp.Regexp{
			regexp.MustCompile(regexp.QuoteMeta(`(doc->>'region') COLLATE "C" = `) + `\$\d+`),
		}, []string{`doc->'flag' = 'true'::jsonb`})
		assertHistoryReads(t, changed)
	})
	t.Run("asAt/state key, boolean EQUALS", func(t *testing.T) {
		unchanged, changed := PITPartsForTest(t, grouped(t, &at, byState, nil, flagOnly))
		if !strings.Contains(unchanged, `e.stored_doc->'flag' = 'true'::jsonb`) || strings.Contains(unchanged, "jsonb_concat") {
			t.Errorf("want the unchanged part to read only the stored column:\n%s", unchanged)
		}
		assertFragments(t, changed, nil, []string{`doc->'flag' = 'true'::jsonb`})
		assertHistoryReads(t, changed)
	})
}

// TestNoReadsDocumentRegex: no fragment is classified by matching its text;
// which document a fragment reads is known when it is rendered.
func TestNoReadsDocumentRegex(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"docColumnRE", "readsDocument"} {
			if strings.Contains(string(src), name) {
				t.Errorf("%s names %s", f, name)
			}
		}
	}
}
