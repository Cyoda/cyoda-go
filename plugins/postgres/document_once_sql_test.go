package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// A statement that evaluates the document (a data condition, a data sort key,
// a data group key or an aggregate) reads each row's stored document once
// where no index serves the read: it selects the stored column once, as
// stored_doc, decompresses it once with jsonb_concat(stored_doc, '{}'), and
// every such path read is on that decompressed value. PostgreSQL reads a
// compressed or out-of-line document again for every expression that names
// it, so a statement naming it N times reads it N times. Over the current
// state an expression an index can match reads the stored column instead,
// e.stored_doc, so that an index on the entities table can serve it.
var (
	storedDocColumn  = regexp.MustCompile(`\bdoc AS stored_doc\b`)
	decompressDoc    = regexp.MustCompile(`jsonb_concat\(\w+\.stored_doc, '\{\}'::jsonb\)`)
	decompressedName = regexp.MustCompile(`\bAS (d\()?doc\)?`)
	docWord          = regexp.MustCompile(`\bdoc\b`)
	docPathRead      = regexp.MustCompile(`^\s*->`)
	storedDocPath    = regexp.MustCompile(`\bstored_doc\s*->`)

	// indexedStoredRead is a read of the stored column in one of the
	// expressions an index can match: a numeric comparison, a date key, a sort
	// key, the text under COLLATE "C", or a boolean under EQUALS.
	indexedStoredRead = regexp.MustCompile(
		`(cyoda_jsonb_numeric|cyoda_date_key|cyoda_number_order|cyoda_string_key|cyoda_bool_key)\(e\.stored_doc(->('\w+'|\d+))+` +
			`|\(e\.stored_doc(->('\w+'|\d+))*->>('\w+'|\d+)\) COLLATE "C"` +
			`|e\.stored_doc(->('\w+'|\d+))+ = '(true|false)'::jsonb`)

	docPathReadAnywhere = regexp.MustCompile(`\bdoc\s*->`)
	storedDocOutput     = regexp.MustCompile(`(^|\.)(stored_)?doc$`)
)

// assertDocumentReadOnce fails unless sql selects the stored document once,
// decompresses it once, and reads every path from the decompressed value but
// for the index-matchable reads of the stored column, which only a
// current-state statement (current) makes.
func assertDocumentReadOnce(t *testing.T, sql string, current bool) {
	t.Helper()
	if n := len(storedDocColumn.FindAllString(sql, -1)); n != 1 {
		t.Errorf("the stored document is selected %d times, want once (doc AS stored_doc):\n%s", n, sql)
	}
	if n := len(decompressDoc.FindAllString(sql, -1)); n != 1 {
		t.Errorf("the stored document is decompressed %d times, want once (jsonb_concat(stored_doc, '{}')):\n%s", n, sql)
	}
	if !current && indexedStoredRead.MatchString(sql) {
		t.Errorf("a point-in-time statement reads the stored column:\n%s", sql)
	}
	if storedDocPath.MatchString(indexedStoredRead.ReplaceAllString(sql, "")) {
		t.Errorf("a path no index serves is read from the stored document instead of the decompressed one:\n%s", sql)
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
// statement evaluates the document: Search and Iterate (one builder,
// current-state and at an instant), grouped statistics, and
// GetVersionByTransaction, which only returns the document and so names it
// once.
func TestDocumentReferencedOnce(t *testing.T) {
	at := time.Unix(0, 0)
	scan := func(filter spi.Filter, order []spi.OrderSpec, pit *time.Time) string {
		q, _, err := postgres.EntityScanQueryForTest("t", docOnceModel, pit, filter, order)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		return q
	}
	grouped := func(pit *time.Time) string {
		q, _, err := postgres.GroupedAggregateQueryForTest("t", docOnceModel, pit,
			[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}, {Kind: spi.GroupExprState}},
			[]spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}, {Op: spi.AggAvg, Field: "priority", Alias: "p"}},
			dataLeaf(spi.FilterNotNull, "amount", nil, spi.Double))
		if err != nil {
			t.Fatalf("grouped query: %v", err)
		}
		return q
	}
	for name, sql := range map[string]string{
		"Search/two data leaves, data sort/current":        scan(twoDataLeaves, byAmount, nil),
		"Search/two data leaves, data sort/asAt":           scan(twoDataLeaves, byAmount, &at),
		"Search/metadata and data leaf, meta sort/current": scan(stateAndAmount, byLastUpdate, nil),
		"Search/metadata and data leaf, meta sort/asAt":    scan(stateAndAmount, byLastUpdate, &at),
		"Iterate/data leaf, default order/current":         scan(dataLeaf(spi.FilterGte, "priority", json.Number("4"), spi.Integer), nil, nil),
		"Iterate/data sort only/asAt":                      scan(spi.Filter{}, byAmount, &at),
		"GroupedStats/data keys and aggregates/current":    grouped(nil),
		"GroupedStats/data keys and aggregates/asAt":       grouped(&at),
	} {
		t.Run(name, func(t *testing.T) { assertDocumentReadOnce(t, sql, strings.HasSuffix(name, "/current")) })
	}

	// At an instant the metadata conjuncts apply inside the version lateral,
	// before the decompression, and the data conjuncts after it: a row a
	// metadata conjunct rejects is never decompressed.
	t.Run("asAt/metadata conjuncts before the decompression", func(t *testing.T) {
		sql := scan(stateAndAmount, byLastUpdate, &at)
		fence := strings.Index(sql, "OFFSET 0")
		metaAt := regexp.MustCompile(`\bstate = \$\d+`).FindStringIndex(sql)
		dataAt := strings.Index(sql, "doc->'amount'")
		if fence < 0 || metaAt == nil || dataAt < 0 {
			t.Fatalf("statement shape not recognised (fence %d, meta %v, data %d):\n%s", fence, metaAt, dataAt, sql)
		}
		if metaAt[0] > fence || dataAt < fence {
			t.Errorf("want the metadata conjunct before the decompression's OFFSET 0 and the data conjunct after it:\n%s", sql)
		}
	})

	// A statement that only returns the document evaluates nothing on it and
	// decompresses nothing: the output is its one read. (The point-in-time base
	// names the column twice, in the lateral and in the outer projection, and
	// passes the stored value through.)
	for name, sql := range map[string]string{
		"GetVersionByTransaction":                  postgres.GetVersionByTransactionQueryForTest,
		"Search/metadata only/current":             scan(stateAndAmount.Children[0], byLastUpdate, nil),
		"Search/metadata only/asAt":                scan(stateAndAmount.Children[0], byLastUpdate, &at),
		"Search/match all, default order/asAt":     scan(spi.Filter{}, nil, &at),
		"Iterate/match all, default order/current": scan(spi.Filter{}, nil, nil),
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

// conditions are the node's filters and sort and group keys.
func (n planNode) conditions() []string {
	out := append([]string{n.Filter, n.JoinFilter}, n.SortKey...)
	return append(out, n.GroupKey...)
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

var (
	// decompressedDocOutput is an output column that is the decompressed
	// document itself: d.doc (current-state) or v.doc (at an instant).
	decompressedDocOutput = regexp.MustCompile(`^\(?(d|v)\.doc\)?$`)
	// storedPathRead is a path read on a stored document column: any
	// <alias>.doc or <alias>.stored_doc other than the decompressed d.doc and
	// v.doc.
	storedPathRead = regexp.MustCompile(`\b(\w+)\.(stored_doc|doc)\)*\s*->`)
)

// TestDocumentOnce_Plans checks the plans of the statements that evaluate the
// document, on seeded data:
//   - the document is decompressed in exactly one plan node;
//   - at a point in time no filter, sort key or group key reads a path from the
//     stored column (over the current state the index-matchable ones do, which
//     TestDocumentReferencedOnce pins);
//   - a sort above the decompression carries the stored document (a pointer
//     to the out-of-line value) and the computed keys, never the decompressed
//     document; a grouped statement's sort carries only its keys and
//     aggregate inputs.
//
// At an instant, OFFSET 0 in the version lateral (docOnceScanQuery) is what
// keeps the planner from memoizing the lateral on the stored document.
//
// TestPITBaseQuery_ProbesPerEntity checks the version probe of the
// point-in-time form on a larger fixture.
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
	}
	scan := func(filter spi.Filter, order []spi.OrderSpec, pit *time.Time) stmt {
		q, args, err := postgres.EntityScanQueryForTest(tenant, mref, pit, filter, order)
		if err != nil {
			t.Fatalf("entity scan query: %v", err)
		}
		return stmt{q, args, true}
	}
	grouped := func(pit *time.Time) stmt {
		q, args, err := postgres.GroupedAggregateQueryForTest(tenant, mref, pit,
			[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}},
			[]spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}}, spi.Filter{})
		if err != nil {
			t.Fatalf("grouped query: %v", err)
		}
		return stmt{q, args, false}
	}
	priorityLeaf := dataLeaf(spi.FilterGte, "priority", json.Number("2"), spi.Integer)
	for name, s := range map[string]stmt{
		"Search/current":        scan(twoDataLeaves, byAmount, nil),
		"Search/asAt":           scan(twoDataLeaves, byAmount, &at),
		"Search/meta+data/asAt": scan(stateAndAmount, byLastUpdate, &at),
		"Iterate/current":       scan(priorityLeaf, nil, nil),
		"Iterate/asAt":          scan(spi.Filter{}, byAmount, &at),
		"GroupedStats/current":  grouped(nil),
		"GroupedStats/asAt":     grouped(&at),
	} {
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

			if n := decompressions(root); n != 1 {
				t.Errorf("the plan evaluates jsonb_concat %d times, want once:\n%s", n, raw)
			}
			current := strings.HasSuffix(name, "/current")
			walkPlan(root, func(n planNode) {
				// Over the current state the index-matchable expressions read
				// the stored column, as TestDocumentReferencedOnce pins in the
				// SQL; the plan prints them with the SQL functions inlined.
				for _, c := range n.conditions() {
					for _, m := range storedPathRead.FindAllStringSubmatch(c, -1) {
						if !current && !(m[2] == "doc" && (m[1] == "d" || m[1] == "v")) {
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
		})
	}
}
