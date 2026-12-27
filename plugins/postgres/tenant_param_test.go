package postgres_test

// tenant_param_test.go — the rule tenantParam's documentation states, checked
// on the plugin's source and on the migrated schema.

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// tenantParamTables are the tables whose statements that address rows by a
// key below the tenant write the tenant with tenantParam.
var tenantParamTables = []string{"entities", "unique_claims", "scheduled_tasks", "models"}

// tenantParamMark stands for a tenantParam call in a folded string.
const tenantParamMark = "\x01"

var (
	handTenantParam = regexp.MustCompile(`\(SELECT (?:\$\d+|\x00)::text\)`)
	// bareTenant is a tenant predicate whose value is a placeholder or an
	// operand that is not a literal (a bound value): anything but tenantParam.
	bareTenant = regexp.MustCompile(`(?:\b(\w+)\.)?tenant_id\s*=\s*(?:\$\d+|\x00)`)
	tableRef   = regexp.MustCompile(`(?i)\b(?:FROM|JOIN|UPDATE|INTO)\s+(?:ONLY\s+)?(\w+)(?:\s+(?:AS\s+)?(\w+))?`)
	modelBind  = regexp.MustCompile(`model_name\s*=\s*(?:\$\d+|\x00)`)
	modelAny   = regexp.MustCompile(`model_name\s*=`)
	// keyBind binds a key below the tenant: an entity, a task, a unique key.
	keyBind = regexp.MustCompile(`\b(?:\w+\.)?(?:entity_id|id|task_id|key_id)\s*=\s*(?:ANY\s*\(\s*)?(?:\$\d+|\x00)`)
)

// sqlLiteral is a string the source builds: a literal, or a chain of literals
// joined by +, with a tenantParam call standing as tenantParamMark and every
// other operand that is not a literal as \x00.
type sqlLiteral struct {
	pos  token.Position
	text string
}

func foldString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			if s, err := strconv.Unquote(x.Value); err == nil {
				return s
			}
		}
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			return foldString(x.X) + foldString(x.Y)
		}
	case *ast.ParenExpr:
		return foldString(x.X)
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "tenantParam" {
			return tenantParamMark
		}
	}
	return "\x00"
}

// sourceSQL returns the strings the plugin's non-test Go files build.
func sourceSQL(t *testing.T) []sqlLiteral {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var out []sqlLiteral
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BinaryExpr:
				if x.Op != token.ADD {
					return true
				}
				out = append(out, sqlLiteral{pos: fset.Position(x.Pos()), text: foldString(x)})
				// The operands that are not literals may hold strings of
				// their own (a call's arguments): visit them.
				var visit func(e ast.Expr)
				visit = func(e ast.Expr) {
					switch y := e.(type) {
					case *ast.BinaryExpr:
						if y.Op == token.ADD {
							visit(y.X)
							visit(y.Y)
							return
						}
					case *ast.BasicLit, *ast.ParenExpr:
						return
					}
					ast.Inspect(e, func(m ast.Node) bool {
						if lit, ok := m.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							out = append(out, sqlLiteral{pos: fset.Position(lit.Pos()), text: foldString(lit)})
						}
						return true
					})
				}
				visit(x)
				return false
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					out = append(out, sqlLiteral{pos: fset.Position(x.Pos()), text: foldString(x)})
				}
			}
			return true
		})
	}
	return out
}

// tableOf is the table a tenant predicate at index i of sql filters: its
// alias's table, or, unqualified, the table named last before it.
func tableOf(sql string, alias string, i int) string {
	refs := tableRef.FindAllStringSubmatchIndex(sql, -1)
	if alias != "" {
		for _, r := range refs {
			table := sql[r[2]:r[3]]
			if table == alias || (r[4] >= 0 && sql[r[4]:r[5]] == alias) {
				return table
			}
		}
		return ""
	}
	table := ""
	for _, r := range refs {
		if r[0] > i {
			break
		}
		table = sql[r[2]:r[3]]
	}
	return table
}

// tenantRuleViolations applies tenantParam's rule to the strings a source
// builds.
func tenantRuleViolations(lits []sqlLiteral) []string {
	var out []string
	for _, l := range lits {
		if handTenantParam.MatchString(l.text) && filepath.Base(l.pos.Filename) != "tenant_param.go" {
			out = append(out, l.pos.String()+": writes the tenant subquery by hand; use tenantParam")
		}
		for _, m := range bareTenant.FindAllStringSubmatchIndex(l.text, -1) {
			alias := ""
			if m[2] >= 0 {
				alias = l.text[m[2]:m[3]]
			}
			table := tableOf(l.text, alias, m[0])
			if !slices.Contains(tenantParamTables, table) {
				continue
			}
			// A listing reads a whole model of the tenant (on models: the
			// whole tenant) and binds no key below the tenant.
			listing := modelBind.MatchString(l.text) && !keyBind.MatchString(l.text)
			if table == "models" {
				listing = !modelAny.MatchString(l.text)
			}
			if !listing {
				out = append(out, l.pos.String()+": "+table+" is filtered by a bare tenant placeholder in a statement "+
					"that addresses rows by a key below the tenant; use tenantParam")
			}
		}
	}
	return out
}

// TestTenantParam_SourceFollowsTheRule: no statement of the plugin writes the
// tenant subquery by hand, and none that addresses rows of a tenantParam
// table by a key below the tenant writes the tenant as a bare placeholder.
// The check reads the strings the source builds, so it sees a statement only
// as far as its literals and their concatenation spell it. A statement put
// together at run time from fragments that name no table (a search by unique
// key) is checked on the text the plugin's builder produces.
func TestTenantParam_SourceFollowsTheRule(t *testing.T) {
	lits := sourceSQL(t)
	if len(lits) < 100 {
		t.Fatalf("found %d strings in the plugin's source; the check would be vacuous", len(lits))
	}
	for _, v := range tenantRuleViolations(lits) {
		t.Error(v)
	}
	for name, q := range keySearchStatements(t) {
		if m := bareTenant.FindString(q); m != "" {
			t.Errorf("%s: a search by unique key filters by %q; use tenantParam:\n%s", name, m, q)
		}
	}
}

// keySearchStatements are the statements a search by unique key runs, as the
// plugin builds them: on the stored columns, on the document read once, and
// inside a transaction that wrote entities.
func keySearchStatements(t *testing.T) map[string]string {
	t.Helper()
	key := spi.UniqueKey{ID: "byCode", Fields: []string{"$.code"}, DateTypes: []spi.DateTypeSet{{}}}
	filter := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "code", Value: "A", Declared: []spi.DataType{spi.String}}
	opts := spi.SearchOptions{ModelName: "orders", ModelVersion: "3", Limit: 10, UniqueKeys: []spi.UniqueKey{key}}
	ordered := opts
	ordered.OrderBy = []spi.OrderSpec{{Path: "name"}}
	out := map[string]string{}
	for name, c := range map[string]struct {
		opts    spi.SearchOptions
		written []string
	}{
		"columns":       {opts: opts},
		"document once": {opts: ordered},
		"transaction":   {opts: opts, written: []string{"e1"}},
	} {
		q, _, err := postgres.SearchQueryForTest("t1", filter, c.opts, c.written)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(q, "unique_claims") {
			t.Fatalf("%s: the search does not use the key; the check would be vacuous:\n%s", name, q)
		}
		out[name] = q
	}
	if !strings.Contains(out["document once"], "stored_doc") {
		t.Fatalf("the ordered search does not read the document once; the check would be vacuous:\n%s", out["document once"])
	}
	return out
}

// TestTenantParam_GuardHasTeeth runs the same check over statements it must
// reject and statements it must accept.
func TestTenantParam_GuardHasTeeth(t *testing.T) {
	lit := func(s string) sqlLiteral { return sqlLiteral{text: s} }
	reject := []string{
		`SELECT doc FROM entities WHERE tenant_id = $1 AND entity_id = $2`,
		`DELETE FROM scheduled_tasks st WHERE st.tenant_id = $1 AND st.id = $2`,
		`DELETE FROM unique_claims WHERE tenant_id = $1 AND entity_id = ANY($2::text[])`,
		`SELECT m.doc FROM models m JOIN unnest($2::text[]) r(n) ON m.model_name = r.n WHERE m.tenant_id = $1`,
		`SELECT doc FROM models WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3`,
		`SELECT 1 FROM entities WHERE tenant_id = (SELECT $1::text) AND entity_id = $2`,
		// A point statement that also binds the model.
		`UPDATE entities SET doc = $1 WHERE tenant_id = $3 AND entity_id = $4 AND model_name = $5 AND model_version = $6`,
		// A statement that binds an entity only when the caller names one.
		`SELECT 1 FROM scheduled_tasks st WHERE st.tenant_id = $1 AND ($3::text = '' OR st.model_name = $3) AND ($5::text = '' OR st.entity_id = $5)`,
		// The tenant as a bound value, not a placeholder in the literal.
		"SELECT entity_id FROM unique_claims WHERE tenant_id = \x00 AND model_name = \x00 AND key_id = \x00",
	}
	for _, s := range reject {
		if len(tenantRuleViolations([]sqlLiteral{lit(s)})) == 0 {
			t.Errorf("guard accepted %q", s)
		}
	}
	accept := []string{
		`SELECT count(*) FROM entities WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3`,
		`SELECT model_name, model_version FROM models WHERE tenant_id = $1`,
		`SELECT value FROM kv_store WHERE tenant_id = $1 AND namespace = $2 AND key = $3`,
		"UPDATE entities e SET x = 1 WHERE e.tenant_id = " + tenantParamMark + " AND e.entity_id IN (" +
			"SELECT entity_id FROM entity_versions WHERE tenant_id = $2 AND transaction_id = $3)",
	}
	for _, s := range accept {
		if v := tenantRuleViolations([]sqlLiteral{lit(s)}); len(v) != 0 {
			t.Errorf("guard rejected %q: %v", s, v)
		}
	}
}

// TestTenantParam_OtherTablesHaveOneTenantPath: on a table outside
// tenantParamTables, every index that leads with tenant_id has the same second
// key column, so a statement that binds the tenant and that column has no
// other index of the tenant to be planned through. A new index that breaks
// this puts its table under tenantParam's rule.
func TestTenantParam_OtherTablesHaveOneTenantPath(t *testing.T) {
	factory := setupEntityTest(t)
	pool := postgres.PoolForTest(factory)
	rows, err := pool.Query(context.Background(), `
		SELECT c.relname, i.relname, coalesce(pg_get_indexdef(x.indexrelid, 2, true), '')
		  FROM pg_index x
		  JOIN pg_class i ON i.oid = x.indexrelid
		  JOIN pg_class c ON c.oid = x.indrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = current_schema()
		   AND pg_get_indexdef(x.indexrelid, 1, true) = 'tenant_id'`)
	if err != nil {
		t.Fatalf("list indexes: %v", err)
	}
	defer rows.Close()
	second := map[string]map[string][]string{}
	for rows.Next() {
		var table, index, col string
		if err := rows.Scan(&table, &index, &col); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if second[table] == nil {
			second[table] = map[string][]string{}
		}
		second[table][col] = append(second[table][col], index)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(second) < 5 {
		t.Fatalf("found tenant-first indexes on %d tables; the check would be vacuous", len(second))
	}
	tables := make([]string, 0, len(second))
	for table := range second {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	for _, table := range tables {
		if len(second[table]) > 1 && !slices.Contains(tenantParamTables, table) {
			t.Errorf("%s has indexes that lead with tenant_id and differ after it %v; "+
				"its point statements need tenantParam, and the table belongs in its rule", table, second[table])
		}
	}
}
