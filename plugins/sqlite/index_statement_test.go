package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// indexStatementDB creates a database file through the store factory, with a
// locked model holding n entities whose data has a number at $.n, and closes
// it. It returns the file's path and the getenv that names it.
func indexStatementDB(t *testing.T, n int) (string, func(string) string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index-statement.db")
	f, err := sqlite.NewStoreFactoryForTest(context.Background(), path)
	if err != nil {
		t.Fatalf("create the database: %v", err)
	}
	ctx := testCtx("ixs")
	ref := spi.ModelRef{EntityName: "ixs", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, f, ctx, ref)
	store, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for i := range n {
		e := &spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("ixs-%d", i), ModelRef: ref}, Data: fmt.Appendf(nil, `{"n":%d}`, i)}
		if _, err := store.Save(ctx, e); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return path, func(k string) string {
		if k == "CYODA_SQLITE_PATH" {
			return path
		}
		return ""
	}
}

// schemaObjects returns the names of the file's indexes and tables, read
// without the plugin's functions (sqlite_schema needs none).
func schemaObjects(t *testing.T, path string) []string {
	t.Helper()
	db, err := driver.Open("file:" + path + "?mode=ro")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM sqlite_schema WHERE type IN ('index', 'table') ORDER BY name`)
	if err != nil {
		t.Fatalf("read sqlite_schema: %v", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return names
}

const numberSortIndex = `CREATE INDEX ixs_number_key ON entities (tenant_id, model_name, model_version, cyoda_number_order(data -> '$.n')) WHERE deleted = 0`

// TestRunIndexStatement_CreatesDocumentedIndex: the statement creates an index
// the help documents over one of the plugin's functions on a file cyoda-go
// wrote, and the store then writes the indexed table and reads a sort through
// the index. REINDEX, ANALYZE, VACUUM and PRAGMA integrity_check, which no
// connection without the functions can run on such a file, run through it, and
// DROP INDEX removes the index.
func TestRunIndexStatement_CreatesDocumentedIndex(t *testing.T) {
	path, getenv := indexStatementDB(t, 50)
	ctx := context.Background()

	res, err := sqlite.RunIndexStatement(ctx, getenv, numberSortIndex)
	if err != nil {
		t.Fatalf("RunIndexStatement(CREATE INDEX): %v", err)
	}
	if res.Kind != "CREATE INDEX" {
		t.Errorf("Kind = %q; want CREATE INDEX", res.Kind)
	}
	if !slices.Contains(schemaObjects(t, path), "ixs_number_key") {
		t.Fatalf("the index does not exist after the statement")
	}

	// The store opens the file: a write computes the index's key, and a
	// numeric sort reads the index.
	f, err := sqlite.NewStoreFactoryForTest(ctx, path)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	tctx := testCtx("ixs")
	ref := spi.ModelRef{EntityName: "ixs", ModelVersion: "1"}
	store, err := f.EntityStore(tctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	if _, err := store.Save(tctx, &spi.Entity{Meta: spi.EntityMeta{ID: "ixs-0", ModelRef: ref}, Data: []byte(`{"n":-1}`)}); err != nil {
		t.Fatalf("Save over an indexed row: %v", err)
	}
	opts := spi.SearchOptions{ModelName: ref.EntityName, ModelVersion: ref.ModelVersion, Limit: 10,
		OrderBy: []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}}}
	query, args, err := sqlite.CommittedSearchQueryForTest(f, "ixs", spi.Filter{}, opts)
	if err != nil {
		t.Fatalf("statement: %v", err)
	}
	if plan := explainQueryPlan(t, sqlite.ReadDBForTest(f), query, args...); !strings.Contains(plan, "INDEX ixs_number_key") {
		t.Errorf("the numeric sort does not read ixs_number_key:\n%s", plan)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	for _, c := range []struct{ statement, kind string }{
		{"REINDEX ixs_number_key", "REINDEX"},
		{"ANALYZE", "ANALYZE"},
		{"VACUUM", "VACUUM"},
		{"PRAGMA integrity_check", "PRAGMA integrity_check"},
		{"DROP INDEX ixs_number_key", "DROP INDEX"},
	} {
		res, err := sqlite.RunIndexStatement(ctx, getenv, c.statement)
		if err != nil {
			t.Fatalf("RunIndexStatement(%s): %v", c.statement, err)
		}
		if res.Kind != c.kind {
			t.Errorf("%s: Kind = %q; want %q", c.statement, res.Kind, c.kind)
		}
		if c.kind == "PRAGMA integrity_check" && !slices.Equal(res.Output, []string{"ok"}) {
			t.Errorf("integrity_check output = %q; want [ok]", res.Output)
		}
	}
	if slices.Contains(schemaObjects(t, path), "ixs_number_key") {
		t.Errorf("the index exists after DROP INDEX")
	}
}

// TestRunIndexStatement_AcceptedForms: each accepted kind is recognised in any
// letter case, after leading comments, with its optional words, and with a
// trailing semicolon or comment.
func TestRunIndexStatement_AcceptedForms(t *testing.T) {
	_, getenv := indexStatementDB(t, 3)
	ctx := context.Background()
	for _, c := range []struct{ statement, kind string }{
		{"create index ixs_a on entities (tenant_id, cyoda_number_order(data -> '$.n'))", "CREATE INDEX"},
		{"Create Index If Not Exists ixs_a ON entities (tenant_id, cyoda_number_order(data -> '$.n'));", "CREATE INDEX"},
		{"-- the sort key\n/* a block\n comment */ CREATE UNIQUE INDEX ixs_b ON entities (tenant_id, entity_id, cyoda_number_order(data -> '$.n'))", "CREATE INDEX"},
		{"CREATE /* inner */ unique INDEX IF NOT EXISTS ixs_b ON entities (tenant_id, entity_id) ; -- done\n", "CREATE INDEX"},
		{"  reindex ixs_a ;", "REINDEX"},
		{"ReIndex", "REINDEX"},
		{"analyze entities", "ANALYZE"},
		{"vacuum;", "VACUUM"},
		{"pragma INTEGRITY_CHECK", "PRAGMA integrity_check"},
		{"PRAGMA main.integrity_check(entities)", "PRAGMA integrity_check"},
		{"drop index ixs_a", "DROP INDEX"},
		{"DROP INDEX IF EXISTS ixs_a;", "DROP INDEX"},
		{"/* x */ Drop Index If Exists ixs_b", "DROP INDEX"},
		{"VACUUM main", "VACUUM"},
		// A schema name is a bare word or a quoted identifier, as SQLite reads it.
		{`VACUUM "main"`, "VACUUM"},
		{"VACUUM `main`;", "VACUUM"},
		{"vacuum /* c */ [main] -- d", "VACUUM"},
		{`PRAGMA "main".integrity_check`, "PRAGMA integrity_check"},
		// A ';' inside a string literal or a comment does not end the
		// statement: SQLite's tokenizer, not a split on ';', finds the end.
		{"CREATE INDEX ixs_semi ON entities (tenant_id) WHERE json_extract(data, '$.a') <> ';'", "CREATE INDEX"},
		{"REINDEX -- a; b", "REINDEX"},
		{"ANALYZE /* a; b */ ;", "ANALYZE"},
		{"VACUUM; -- a; b\n/* c; d */", "VACUUM"},
	} {
		t.Run(c.statement, func(t *testing.T) {
			res, err := sqlite.RunIndexStatement(ctx, getenv, c.statement)
			if err != nil {
				t.Fatalf("RunIndexStatement: %v", err)
			}
			if res.Kind != c.kind {
				t.Errorf("Kind = %q; want %q", res.Kind, c.kind)
			}
		})
	}
}

// TestRunIndexStatement_RefusesOtherStatements: any other statement, and a
// second statement after an accepted one, is refused with
// ErrStatementNotAccepted, and nothing runs: the file's tables and indexes
// are unchanged.
func TestRunIndexStatement_RefusesOtherStatements(t *testing.T) {
	path, getenv := indexStatementDB(t, 3)
	ctx := context.Background()
	before := schemaObjects(t, path)
	// VACUUM INTO writes a copy elsewhere; cyoda index maintains the file in
	// place, so it is refused and no copy is written.
	copyPath := filepath.Join(t.TempDir(), "copy.db")
	for _, statement := range []string{
		"",
		"   ",
		"-- only a comment",
		"/* only a comment */ ;",
		"SELECT 1",
		"DROP TABLE entities",
		"PRAGMA journal_mode=delete",
		"PRAGMA quick_check",
		"PRAGMA integrity_checks",
		"ATTACH 'other.db' AS other",
		"CREATE TABLE t (a)",
		"CREATE TEMP TABLE t (a)",
		"CREATE INDEXES ixs_c ON entities (tenant_id)",
		"CREATEINDEX ixs_c ON entities (tenant_id)",
		"EXPLAIN CREATE INDEX ixs_c ON entities (tenant_id)",
		"CREATE INDEX ixs_c ON entities (tenant_id); DROP TABLE entities",
		"CREATE INDEX ixs_c ON entities (tenant_id);; DROP TABLE entities;",
		"CREATE INDEX ixs_c ON entities (tenant_id); -- comment\n CREATE INDEX ixs_d ON entities (tenant_id)",
		"REINDEX; nonsense",
		"CREATE INDEX ixs_c ON entities (tenant_id) WHERE json_extract(data, '$.a') <> ';'; DROP TABLE entities",
		"VACUUM INTO '" + copyPath + "'",
		"vacuum main into '" + copyPath + "'",
		"VACUUM /* c */ Into '" + copyPath + "'",
		"VACUUM \"main\" INTO '" + copyPath + "'",
		"VACUUM `main` into '" + copyPath + "'",
		"VACUUM [main] INTO '" + copyPath + "'",
		"VACUUM \"ma\"\"in\" INTO '" + copyPath + "'",
		"VACUUM \"main INTO '" + copyPath + "'",
		"PRAGMA \"main\".quick_check",
		// SQLite folds letter case on ASCII only, and its whitespace is space,
		// \t, \n, \f and \r: U+212A KELVIN SIGN is not a K, and \v separates
		// nothing.
		"PRAGMA integrity_chec\u212a",
		"PRAGMA main.integrity_chec\u212a(entities)",
		"\vREINDEX",
		"CREATE\vINDEX ixs_c ON entities (tenant_id)",
		"PRAGMA\vintegrity_check",
	} {
		t.Run(statement, func(t *testing.T) {
			_, err := sqlite.RunIndexStatement(ctx, getenv, statement)
			if !errors.Is(err, sqlite.ErrStatementNotAccepted) {
				t.Fatalf("RunIndexStatement = %v; want ErrStatementNotAccepted", err)
			}
			if !strings.Contains(err.Error(), "CREATE [UNIQUE] INDEX") {
				t.Errorf("the refusal does not name the accepted kinds: %v", err)
			}
		})
	}
	if after := schemaObjects(t, path); !slices.Equal(before, after) {
		t.Errorf("a refused statement changed the schema:\nbefore %q\nafter  %q", before, after)
	}
	if _, err := os.Stat(copyPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused VACUUM INTO wrote %s (stat: %v)", copyPath, err)
	}
}

// TestRunIndexStatement_DatabaseInUse: while another process holds the file
// lock the statement is refused and does not run.
func TestRunIndexStatement_DatabaseInUse(t *testing.T) {
	path, getenv := indexStatementDB(t, 1)
	f, err := sqlite.NewStoreFactoryForTest(context.Background(), path)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	defer f.Close()
	_, err = sqlite.RunIndexStatement(context.Background(), getenv, numberSortIndex)
	want := "another cyoda-go instance is using " + path + "; stop it and run cyoda index again"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("RunIndexStatement = %v; want %q", err, want)
	}
	if slices.Contains(schemaObjects(t, path), "ixs_number_key") {
		t.Errorf("the index exists although the statement was refused")
	}
}

// TestRunIndexStatement_MissingDatabase: a path with no database file, in a
// directory that exists or one that does not, is an error, and no directory,
// database or lock file is created.
func TestRunIndexStatement_MissingDatabase(t *testing.T) {
	for _, rel := range []string{"cyoda.db", filepath.Join("missing", "cyoda.db")} {
		t.Run(rel, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, rel)
			getenv := func(k string) string {
				if k == "CYODA_SQLITE_PATH" {
					return path
				}
				return ""
			}
			_, err := sqlite.RunIndexStatement(context.Background(), getenv, numberSortIndex)
			if err == nil || !strings.Contains(err.Error(), "no database file at "+path) {
				t.Fatalf("RunIndexStatement = %v; want no database file at %s", err, path)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read dir: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("the command created %v", entries)
			}
		})
	}
}

// setSchemaVersion moves the file's migration version by delta, as a binary
// of another version would have left it.
func setSchemaVersion(t *testing.T, path string, delta int) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE schema_migrations SET version = version + ?`, delta); err != nil {
		t.Fatalf("set the schema version: %v", err)
	}
}

// TestRunIndexStatement_SchemaVersion: a file whose schema is newer than the
// binary is refused as the store refuses it, and a file whose schema is older
// is refused with what to do: start cyoda-go once, which migrates it. Neither
// runs the statement.
func TestRunIndexStatement_SchemaVersion(t *testing.T) {
	for _, c := range []struct {
		name  string
		delta int
		want  string
	}{
		{"newer", 1000, "is newer than this binary's max migration version"},
		{"older", -1, "start cyoda-go once with CYODA_SQLITE_AUTO_MIGRATE=true (the default), which migrates it, then run cyoda index again"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, getenv := indexStatementDB(t, 1)
			setSchemaVersion(t, path, c.delta)
			_, err := sqlite.RunIndexStatement(context.Background(), getenv, numberSortIndex)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("RunIndexStatement = %v; want %q", err, c.want)
			}
			if slices.Contains(schemaObjects(t, path), "ixs_number_key") {
				t.Errorf("the index exists although the statement was refused")
			}
		})
	}
}

// TestRunIndexStatement_IntegrityCheckFindsProblems: an index whose entries
// were computed by another function than the plugin's no longer matches its
// table; PRAGMA integrity_check reports it, and the command fails with the
// report as its output.
func TestRunIndexStatement_IntegrityCheckFindsProblems(t *testing.T) {
	path, getenv := indexStatementDB(t, 5)
	ctx := context.Background()
	if _, err := sqlite.RunIndexStatement(ctx, getenv, numberSortIndex); err != nil {
		t.Fatalf("create the index: %v", err)
	}
	// A connection whose cyoda_number_order returns another key writes the
	// table: the index now holds keys the plugin's function does not compute.
	wrong, err := driver.Open("file:"+path, func(c *sqlite3.Conn) error {
		return c.CreateFunction("cyoda_number_order", 1, sqlite3.DETERMINISTIC|sqlite3.INNOCUOUS,
			func(ctx sqlite3.Context, _ ...sqlite3.Value) { ctx.ResultInt(42) })
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := wrong.Exec(`UPDATE entities SET data = jsonb_set(data, '$.n', 7) WHERE entity_id = 'ixs-1' AND deleted = 0`); err != nil {
		t.Fatalf("write with another function: %v", err)
	}
	wrong.Close()

	res, err := sqlite.RunIndexStatement(ctx, getenv, "PRAGMA integrity_check")
	if err == nil || !strings.Contains(err.Error(), "integrity check found problems") {
		t.Fatalf("RunIndexStatement = %v; want integrity check found problems", err)
	}
	if len(res.Output) == 0 || slices.Equal(res.Output, []string{"ok"}) {
		t.Errorf("Output = %q; want the problems", res.Output)
	}
}
