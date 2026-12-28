package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// A statement that evaluates the document (a data condition, a data sort key,
// a data group key or an aggregate) reads each row's stored document once
// where no index serves the read: it selects the stored column once, as
// stored_doc, decompresses it once with jsonb_concat(stored_doc, '{}'), and
// every such path read is on that decompressed value. PostgreSQL reads a
// compressed or out-of-line document again for every expression that names
// it, so a statement naming it N times reads it N times. Over entities an
// expression an index can match reads the stored column instead, e.stored_doc,
// so that an index on the table can serve it. At an instant each of the two
// parts reads the documents of its own rows, once, and only the unchanged part
// is over entities.
var (
	storedDocColumn  = regexp.MustCompile(`\bdoc AS stored_doc\b`)
	decompressDoc    = regexp.MustCompile(`jsonb_concat\(\w+\.stored_doc, '\{\}'::jsonb\)`)
	decompressedName = regexp.MustCompile(`\bAS (d\()?doc\)?`)
	docWord          = regexp.MustCompile(`\bdoc\b`)
	docPathRead      = regexp.MustCompile(`^\s*->`)
	storedDocPath    = regexp.MustCompile(`\bstored_doc\s*->`)
	jsonPath         = `(->('\w+'|\d+))+`

	// indexedStoredRead is a read of the stored column in one of the
	// index-matchable forms a condition renders: a number, a text or a date
	// compared with an operand, and a boolean under EQUALS. The number's
	// admission test is not one of them.
	indexedStoredRead = regexp.MustCompile(
		`cyoda_jsonb_numeric\(e\.stored_doc` + jsonPath + `\)( (=|<|>|<=|>=) \$\d+::numeric| IS NOT NULL)` +
			`|\(e\.stored_doc(` + jsonPath + `)?->>('\w+'|\d+)\) COLLATE "C" (=|<|>|<=|>=|\^@) \$\d+` +
			`|cyoda_date_key\(e\.stored_doc` + jsonPath + `, '\w+'\) (=|<|>|<=|>=) \$\d+` +
			`|e\.stored_doc` + jsonPath + ` = '(true|false)'::jsonb`)
	// indexedStoredSortKey is the key of a data sort over the stored column:
	// the term the stray tail's rank follows, which the replacement keeps.
	// A part at an instant projects the terms as sk_i.
	indexedStoredSortKey = regexp.MustCompile(
		`(cyoda_number_order\(e\.stored_doc` + jsonPath + `\)` +
			`|cyoda_string_key\(e\.stored_doc` + jsonPath + `\) COLLATE "C"` +
			`|cyoda_bool_key\(e\.stored_doc` + jsonPath + `\)` +
			`|cyoda_date_key\(e\.stored_doc` + jsonPath + `, '\w+'\))(( DESC)? NULLS LAST| AS sk_\d+), CASE jsonb_typeof\(`)
	// admissionRead is a number's admission test, and the document it reads.
	admissionRead = regexp.MustCompile(`(trunc|trim_scale|cyoda_numeric_digits)\(cyoda_jsonb_numeric\(((\w+)\.)?(\w+)->`)

	docPathReadAnywhere = regexp.MustCompile(`\bdoc\s*->`)
	storedDocOutput     = regexp.MustCompile(`(^|\.)(stored_)?doc$`)
)

// assertDocumentReadOnce fails unless sql selects the stored document once,
// decompresses it once, and reads every path from the decompressed value but
// for the index-matchable reads of the stored column, which only a statement or
// part over entities makes. sql is a statement, or one part of one at an
// instant.
func assertDocumentReadOnce(t *testing.T, sql string, overEntities bool) {
	t.Helper()
	if n := len(storedDocColumn.FindAllString(sql, -1)); n != 1 {
		t.Errorf("the stored document is selected %d times, want once (doc AS stored_doc):\n%s", n, sql)
	}
	if n := len(decompressDoc.FindAllString(sql, -1)); n != 1 {
		t.Errorf("the stored document is decompressed %d times, want once (jsonb_concat(stored_doc, '{}')):\n%s", n, sql)
	}
	if !overEntities && (indexedStoredRead.MatchString(sql) || indexedStoredSortKey.MatchString(sql)) {
		t.Errorf("the changed part reads a path from the stored column:\n%s", sql)
	}
	unindexed := indexedStoredSortKey.ReplaceAllString(indexedStoredRead.ReplaceAllString(sql, ""), ", CASE jsonb_typeof(")
	if storedDocPath.MatchString(unindexed) {
		t.Errorf("a path no index serves is read from the stored document instead of the decompressed one:\n%s", sql)
	}
	for _, m := range admissionRead.FindAllStringSubmatch(sql, -1) {
		if m[2] != "" || m[4] != "doc" {
			t.Errorf("a number's admission reads %s%s, want the decompressed doc:\n%s", m[2], m[4], sql)
		}
	}
	rest := decompressedName.ReplaceAllString(storedDocColumn.ReplaceAllString(sql, ""), "")
	for _, loc := range docWord.FindAllStringIndex(rest, -1) {
		if !docPathRead.MatchString(rest[loc[1]:]) {
			t.Errorf("the document is named other than as a path read on the decompressed value at %q:\n%s",
				rest[max(0, loc[0]-30):min(len(rest), loc[1]+30)], sql)
		}
	}
}

func dataLeaf(op spi.FilterOp, path string, value any, typ spi.DataType) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceData, Path: path, Value: value, Declared: []spi.DataType{typ}}
}

var (
	docOnceModel  = spi.ModelRef{EntityName: "m", ModelVersion: "1"}
	twoDataLeaves = spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{
		dataLeaf(spi.FilterEq, "region", "r-07", spi.String),
		dataLeaf(spi.FilterGte, "priority", json.Number("3"), spi.Integer),
	}}
	stateAndAmount = spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{
		{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "state", Value: "s", Declared: []spi.DataType{spi.String}},
		dataLeaf(spi.FilterGte, "amount", json.Number("9000"), spi.Double),
	}}
	byAmount     = []spi.OrderSpec{{Path: "amount", Source: spi.SourceData, Desc: true, Kind: spi.OrderNumeric}}
	byLastUpdate = []spi.OrderSpec{{Path: "lastUpdateTime", Source: spi.SourceMeta, Desc: true, Kind: spi.OrderTemporal}}
)

// TestDocumentReferencedOnce pins the statement shape of every builder whose
// statement evaluates the document: Search and Iterate (current-state and at
// an instant), grouped statistics, and
// GetVersionByTransaction, which only returns the document and so names it
// once.
func TestDocumentReferencedOnce(t *testing.T) {
	at := time.Unix(0, 0)
	// Every statement is built where an index serves every index-matchable
	// expression, which then reads the stored column, and ", no index" where
	// none does. periods is the installation mode, which matters only at an
	// instant.
	scan := func(periods bool, filter spi.Filter, order []spi.OrderSpec, pit *time.Time) string {
		q, _, err := postgres.EntityScanQueryEveryIndexForTest("t", periods, docOnceModel, pit, filter, order)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		return q
	}
	search := func(periods bool, filter spi.Filter, order []spi.OrderSpec, pit *time.Time) string {
		q, _, err := postgres.SearchQueryEveryIndexForTest("t", periods, filter, spi.SearchOptions{
			ModelName: docOnceModel.EntityName, ModelVersion: docOnceModel.ModelVersion, PointInTime: pit, OrderBy: order, Limit: 10})
		if err != nil {
			t.Fatalf("search query: %v", err)
		}
		return q
	}
	unserved := func(filter spi.Filter, order []spi.OrderSpec) string {
		q, _, err := postgres.EntityScanQueryForTest("t", false, docOnceModel, nil, filter, order)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		return q
	}
	grouped := func(periods bool, pit *time.Time) string {
		q, _, err := postgres.GroupedAggregateQueryEveryIndexForTest("t", periods, docOnceModel, pit,
			[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}, {Kind: spi.GroupExprState}},
			[]spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}, {Op: spi.AggAvg, Field: "priority", Alias: "p"}},
			dataLeaf(spi.FilterNotNull, "amount", nil, spi.Double))
		if err != nil {
			t.Fatalf("grouped query: %v", err)
		}
		return q
	}
	statements := func(periods bool) map[string]string {
		return map[string]string{
			"Iterate/two data leaves, data sort/current":           scan(periods, twoDataLeaves, byAmount, nil),
			"Iterate/two data leaves, data sort/current, no index": unserved(twoDataLeaves, byAmount),
			"Iterate/data leaf, default order/current, no index":   unserved(dataLeaf(spi.FilterGte, "priority", json.Number("4"), spi.Integer), nil),
			"Iterate/two data leaves, data sort/asAt":              scan(periods, twoDataLeaves, byAmount, &at),
			"Iterate/metadata and data leaf, meta sort/current":    scan(periods, stateAndAmount, byLastUpdate, nil),
			"Iterate/metadata and data leaf, meta sort/asAt":       scan(periods, stateAndAmount, byLastUpdate, &at),
			"Iterate/data leaf, default order/current":             scan(periods, dataLeaf(spi.FilterGte, "priority", json.Number("4"), spi.Integer), nil, nil),
			"Iterate/data sort only/asAt":                          scan(periods, spi.Filter{}, byAmount, &at),
			"Search/two data leaves, data sort/current":            search(periods, twoDataLeaves, byAmount, nil),
			"Search/two data leaves, data sort/asAt":               search(periods, twoDataLeaves, byAmount, &at),
			"GroupedStats/data keys and aggregates/current":        grouped(periods, nil),
			"GroupedStats/data keys and aggregates/asAt":           grouped(periods, &at),
		}
	}
	for name, sql := range statements(false) {
		t.Run(name, func(t *testing.T) {
			if !strings.HasSuffix(name, "/asAt") {
				assertDocumentReadOnce(t, sql, true)
				return
			}
			unchanged, changed := postgres.PITPartsForTest(t, sql)
			assertDocumentReadOnce(t, unchanged, true)
			assertDocumentReadOnce(t, changed, false)
		})
	}
	for name, sql := range statements(true) {
		if !strings.HasSuffix(name, "/asAt") {
			continue // the mode has no part in it
		}
		t.Run(name+", period table", func(t *testing.T) {
			_, changed := postgres.PITPartsForTest(t, sql)
			assertDocumentReadOnce(t, changed, false)
		})
	}

	// A number's admission test is a read no index serves: over the current
	// state too it reads the decompressed document.
	t.Run("current/admission reads the decompressed document", func(t *testing.T) {
		for _, c := range []struct {
			filter spi.Filter
			want   string
		}{
			{twoDataLeaves, `(cyoda_jsonb_numeric(doc->'priority')) = trunc(cyoda_jsonb_numeric(doc->'priority'))`},
			{stateAndAmount, `scale(trim_scale(cyoda_jsonb_numeric(doc->'amount')))`},
		} {
			sql := scan(false, c.filter, nil, nil)
			if !strings.Contains(sql, c.want) {
				t.Errorf("missing %s:\n%s", c.want, sql)
			}
		}
	})

	// In the changed part the metadata conjuncts apply before the
	// decompression, and the data conjuncts after it: a row a metadata conjunct
	// rejects is never decompressed.
	t.Run("asAt/metadata conjuncts before the decompression", func(t *testing.T) {
		for _, periods := range []bool{true, false} {
			_, sql := postgres.PITPartsForTest(t, scan(periods, stateAndAmount, byLastUpdate, &at))
			fence := strings.Index(sql, "OFFSET 0")
			metaAt := regexp.MustCompile(`\bstate = \$\d+`).FindStringIndex(sql)
			dataAt := strings.Index(sql, "doc->'amount'")
			if fence < 0 || metaAt == nil || dataAt < 0 {
				t.Fatalf("statement shape not recognised (fence %d, meta %v, data %d):\n%s", fence, metaAt, dataAt, sql)
			}
			if metaAt[0] > fence || dataAt < fence {
				t.Errorf("want the metadata conjunct before the decompression's OFFSET 0 and the data conjunct after it:\n%s", sql)
			}
		}
	})

	// A statement that only returns the document evaluates nothing on it and
	// decompresses nothing: the output is its one read.
	for name, sql := range map[string]string{
		"GetVersionByTransaction":                             postgres.GetVersionByTransactionQueryForTest,
		"Iterate/metadata only/current":                       scan(false, stateAndAmount.Children[0], byLastUpdate, nil),
		"Iterate/metadata only/asAt":                          scan(false, stateAndAmount.Children[0], byLastUpdate, &at),
		"Iterate/metadata only/asAt, period table":            scan(true, stateAndAmount.Children[0], byLastUpdate, &at),
		"Iterate/match all, default order/asAt":               scan(false, spi.Filter{}, nil, &at),
		"Iterate/match all, default order/asAt, period table": scan(true, spi.Filter{}, nil, &at),
		"Iterate/match all, default order/current":            scan(false, spi.Filter{}, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if docPathReadAnywhere.MatchString(sql) || strings.Contains(sql, "jsonb_typeof") {
				t.Errorf("a statement that only returns the document evaluates it:\n%s", sql)
			}
			if !docWord.MatchString(sql) {
				t.Errorf("the statement does not return the document:\n%s", sql)
			}
			if strings.Contains(sql, "jsonb_concat") {
				t.Errorf("a statement that does not evaluate the document decompresses it:\n%s", sql)
			}
		})
	}
}

// planNode is the part of an EXPLAIN (VERBOSE, FORMAT JSON) node the plan
// checks read.
type planNode struct {
	NodeType     string     `json:"Node Type"`
	IndexName    string     `json:"Index Name"`
	FunctionCall string     `json:"Function Call"`
	Output       []string   `json:"Output"`
	Filter       string     `json:"Filter"`
	JoinFilter   string     `json:"Join Filter"`
	SortKey      []string   `json:"Sort Key"`
	GroupKey     []string   `json:"Group Key"`
	Plans        []planNode `json:"Plans"`
}

// exprs are the node's expressions: function call, filters, keys and output.
func (n planNode) exprs() []string {
	out := append([]string{n.FunctionCall, n.Filter, n.JoinFilter}, n.SortKey...)
	out = append(out, n.GroupKey...)
	return append(out, n.Output...)
}

func (n planNode) mentions(s string) bool {
	for _, e := range n.exprs() {
		if strings.Contains(e, s) {
			return true
		}
	}
	return false
}

func walkPlan(n planNode, visit func(planNode)) {
	visit(n)
	for _, c := range n.Plans {
		walkPlan(c, visit)
	}
}

// decompressions counts the jsonb_concat calls the plan evaluates. EXPLAIN
// VERBOSE prints a reference to a child's computed column as the child's
// expression, so a node that names jsonb_concat while one of its children
// outputs it is reading that child's result, not evaluating it again; every
// call named by any other node is an evaluation.
func decompressions(root planNode) int {
	count := 0
	walkPlan(root, func(n planNode) {
		if !n.mentions("jsonb_concat(") {
			return
		}
		for _, c := range n.Plans {
			for _, o := range c.Output {
				if strings.Contains(o, "jsonb_concat(") {
					return
				}
			}
		}
		for _, e := range n.exprs() {
			count += strings.Count(e, "jsonb_concat(")
		}
	})
	return count
}

// indexedPlanExpr is an index-matchable expression as EXPLAIN prints it over
// the stored column, with the number of reads of it the plan was exempted for.
type indexedPlanExpr struct {
	expr     string
	compared *regexp.Regexp
	sortKey  *regexp.Regexp
	seen     int
}

// stripComparisons removes the comparisons of the expression with an operand
// from a condition. Any other read of it, such as an admission test, stays.
func (e *indexedPlanExpr) stripComparisons(cond string) string {
	out := e.compared.ReplaceAllString(cond, "")
	if out != cond {
		e.seen++
	}
	return out
}

// isSortKey reports whether a sort key is the expression.
func (e *indexedPlanExpr) isSortKey(key string) bool {
	if e.sortKey.MatchString(key) {
		e.seen++
		return true
	}
	return false
}

// deparseIndexed is expr, written over doc, as EXPLAIN prints it over the
// stored column of entities in a plan that also has the decompression
// lateral: qualified, with the SQL functions inlined.
func deparseIndexed(t *testing.T, conn *pgxpool.Conn, expr string) indexedPlanExpr {
	t.Helper()
	q := `EXPLAIN (VERBOSE, FORMAT JSON) SELECT 1 FROM entities
	      CROSS JOIN LATERAL jsonb_concat(entities.doc, '{}'::jsonb) AS d(doc)
	      WHERE ` + strings.ReplaceAll(expr, "doc->", "entities.doc->") + ` IS NOT NULL`
	var raw []byte
	if err := conn.QueryRow(context.Background(), q).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN %s: %v", expr, err)
	}
	var plans []struct {
		Plan planNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("decode plan: %v", err)
	}
	var printed string
	walkPlan(plans[0].Plan, func(n planNode) {
		if strings.HasPrefix(n.Filter, "(") && strings.HasSuffix(n.Filter, " IS NOT NULL)") {
			printed = strings.TrimSuffix(strings.TrimPrefix(n.Filter, "("), " IS NOT NULL)")
		}
	})
	if !strings.Contains(printed, "entities.doc") {
		t.Fatalf("EXPLAIN printed no read of entities.doc for %s:\n%s", expr, raw)
	}
	quoted := regexp.QuoteMeta(printed)
	return indexedPlanExpr{
		expr:     expr,
		compared: regexp.MustCompile(quoted + ` (=|<>|<|>|<=|>=|~>=~|~<~|\^@) `),
		sortKey:  regexp.MustCompile(`^\(?` + quoted + `\)?( DESC)?( NULLS (FIRST|LAST))?$`),
	}
}

var (
	// decompressedDocOutput is an output column that is the decompressed
	// document itself: d.doc (over entities), or in the changed part of a read
	// at an instant v.doc, and latest.doc with the period table.
	decompressedDocOutput = regexp.MustCompile(`^\(?(d|v|latest)\.doc\)?$`)
	// storedPathRead is a path read on a stored document column: any
	// <alias>.doc or <alias>.stored_doc other than the decompressed ones.
	storedPathRead = regexp.MustCompile(`\b(\w+)\.(stored_doc|doc)\)*\s*->`)
)

// TestDocumentOnce_Plans checks the plans of the statements that evaluate the
// document, on seeded data:
//   - the document is decompressed in exactly one plan node, at an instant in
//     one per part;
//   - no filter, sort key or group key reads a path from the stored column but
//     the index-matchable ones over entities (TestDocumentReferencedOnce pins
//     that the changed part has none);
//   - a sort above the decompression carries the stored document (a pointer
//     to the out-of-line value) and the computed keys, never the decompressed
//     document; a grouped statement's sort carries only its keys and
//     aggregate inputs.
//
// In the changed part, OFFSET 0 (pitDecompressed) is what keeps the planner
// from memoizing the lateral on the stored document.
//
// TestPITChangedPart_ProbesPerEntity checks the version probe on a larger
// fixture.
func TestDocumentOnce_Plans(t *testing.T) {
	factory := setupEntityTest(t)
	tenant := spi.TenantID("doc-once-plan")
	mref := spi.ModelRef{EntityName: "doc-once", ModelVersion: "1"}
	ctx := ctxWithTenant(tenant)
	lockModels(t, factory, ctx, mref)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for i := 0; i < 50; i++ {
		data := fmt.Sprintf(`{"region":"r-%02d","priority":%d,"amount":%d}`, i%5, i%5+1, i*100)
		if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("doc-once-%02d", i), ModelRef: mref}, Data: []byte(data)}); err != nil {
			t.Fatalf("Save(%d): %v", i, err)
		}
	}
	pool := postgres.PoolForTest(factory)
	bg := context.Background()
	if _, err := pool.Exec(bg, "ANALYZE entities, entity_versions"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	conn, err := pool.Acquire(bg)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	// Force sort-based grouping so the grouped statement has a sort to check.
	if _, err := conn.Exec(bg, "SET enable_hashagg = off"); err != nil {
		t.Fatalf("SET: %v", err)
	}
	defer func() { _, _ = conn.Exec(bg, "RESET enable_hashagg") }()

	at := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC) // after every seeded commit
	type stmt struct {
		sql      string
		args     []any
		document bool // the statement returns the document
		parts    int  // the parts that read the documents of their rows
		// indexed are the index-matchable expressions the statement renders
		// over the stored column, written over doc.
		indexed []string
	}
	parts := func(pit *time.Time) int {
		if pit == nil {
			return 1
		}
		return 2
	}
	// The statements are built where an index serves every index-matchable
	// expression: the plan check is of the shape, not of index use.
	// The changed part is planned in both installation modes: the database has
	// the period table, and the statements of the other mode do not name it.
	periods := false
	scan := func(filter spi.Filter, order []spi.OrderSpec, pit *time.Time) stmt {
		q, args, err := postgres.EntityScanQueryEveryIndexForTest(tenant, periods, mref, pit, filter, order)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		return stmt{q, args, true, parts(pit), nil}
	}
	search := func(filter spi.Filter, order []spi.OrderSpec, pit *time.Time) stmt {
		q, args, err := postgres.SearchQueryEveryIndexForTest(tenant, periods, filter, spi.SearchOptions{
			ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, PointInTime: pit, OrderBy: order, Limit: 10})
		if err != nil {
			t.Fatalf("search query: %v", err)
		}
		return stmt{q, args, true, parts(pit), nil}
	}
	grouped := func(pit *time.Time) stmt {
		q, args, err := postgres.GroupedAggregateQueryEveryIndexForTest(tenant, periods, mref, pit,
			[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}},
			[]spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}}, spi.Filter{})
		if err != nil {
			t.Fatalf("grouped query: %v", err)
		}
		return stmt{q, args, false, parts(pit), nil}
	}
	priorityLeaf := dataLeaf(spi.FilterGte, "priority", json.Number("2"), spi.Integer)
	indexed := func(s stmt, exprs ...string) stmt { s.indexed = exprs; return s }
	statements := func() map[string]stmt {
		return map[string]stmt{
			"Iterate/filter and sort/current": indexed(scan(twoDataLeaves, byAmount, nil),
				`(doc->>'region') COLLATE "C"`, `cyoda_jsonb_numeric(doc->'priority')`, `cyoda_number_order(doc->'amount')`),
			// At an instant the sort is above the parts, on the keys they compute,
			// and EXPLAIN prints such a key as the unchanged part's expression.
			"Iterate/filter and sort/asAt": indexed(scan(twoDataLeaves, byAmount, &at),
				`(doc->>'region') COLLATE "C"`, `cyoda_jsonb_numeric(doc->'priority')`, `cyoda_number_order(doc->'amount')`),
			"Iterate/meta+data/asAt": indexed(scan(stateAndAmount, byLastUpdate, &at), `cyoda_jsonb_numeric(doc->'amount')`),
			// A search reads its sort keys from the decompressed document.
			"Search/current": indexed(search(twoDataLeaves, byAmount, nil),
				`(doc->>'region') COLLATE "C"`, `cyoda_jsonb_numeric(doc->'priority')`),
			"Search/asAt": indexed(search(twoDataLeaves, byAmount, &at),
				`(doc->>'region') COLLATE "C"`, `cyoda_jsonb_numeric(doc->'priority')`),
			"Iterate/current":      indexed(scan(priorityLeaf, nil, nil), `cyoda_jsonb_numeric(doc->'priority')`),
			"Iterate/asAt":         indexed(scan(spi.Filter{}, byAmount, &at), `cyoda_number_order(doc->'amount')`),
			"GroupedStats/current": grouped(nil),
			"GroupedStats/asAt":    grouped(&at),
		}
	}
	all := statements()
	periods = true
	for name, s := range statements() {
		if strings.HasSuffix(name, "/asAt") {
			all[name+", period table"] = s
		}
	}
	for name, s := range all {
		t.Run(name, func(t *testing.T) {
			var raw []byte
			if err := conn.QueryRow(bg, "EXPLAIN (VERBOSE, FORMAT JSON) "+s.sql, s.args...).Scan(&raw); err != nil {
				t.Fatalf("EXPLAIN: %v", err)
			}
			var plans []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("decode plan: %v", err)
			}
			root := plans[0].Plan

			if n := decompressions(root); n != s.parts {
				t.Errorf("the plan evaluates jsonb_concat %d times, want %d:\n%s", n, s.parts, raw)
			}
			// Over entities the index-matchable expressions read the
			// stored column: compared with an operand in a filter, or as a
			// sort key. Those reads, and no other, are exempt.
			exempt := make([]indexedPlanExpr, len(s.indexed))
			for i, e := range s.indexed {
				exempt[i] = deparseIndexed(t, conn, e)
			}
			walkPlan(root, func(n planNode) {
				conds := append([]string{n.Filter, n.JoinFilter}, n.GroupKey...)
				for i := range conds {
					for j := range exempt {
						conds[i] = exempt[j].stripComparisons(conds[i])
					}
				}
			sortKeys:
				for _, k := range n.SortKey {
					for j := range exempt {
						if exempt[j].isSortKey(k) {
							continue sortKeys
						}
					}
					conds = append(conds, k)
				}
				for _, c := range conds {
					for _, m := range storedPathRead.FindAllStringSubmatch(c, -1) {
						if !decompressedDocOutput.MatchString(m[1] + "." + m[2]) {
							t.Errorf("%s reads a path from the stored document (%s.%s): %s", n.NodeType, m[1], m[2], c)
						}
					}
				}
				if n.NodeType != "Sort" && n.NodeType != "Incremental Sort" {
					return
				}
				carriesStored := false
				for _, col := range n.Output {
					if decompressedDocOutput.MatchString(col) {
						t.Errorf("a sort carries the decompressed document %q; output %v", col, n.Output)
					}
					if storedDocOutput.MatchString(col) && !decompressedDocOutput.MatchString(col) {
						carriesStored = true
					}
				}
				if s.document && !carriesStored {
					t.Errorf("a sort below a statement that returns the document does not carry the stored document; output %v", n.Output)
				}
			})
			for _, e := range exempt {
				if e.seen == 0 {
					t.Errorf("the plan reads %s nowhere as an index can serve it:\n%s", e.expr, raw)
				}
			}
		})
	}
}
