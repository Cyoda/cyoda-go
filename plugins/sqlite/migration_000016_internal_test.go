package sqlite

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// m16RowidTables are the tables whose rows hold a document: each becomes a
// rowid table at version 16, its primary key (these columns) a unique index,
// and its last column the BLOB expected to be largest.
var m16RowidTables = []struct{ name, pk, largest string }{
	{"models", "tenant_id,model_name,model_version", "doc"},
	{"kv_store", "tenant_id,namespace,key", "value"},
	{"messages", "tenant_id,message_id", "payload"},
	{"sm_audit_events", "tenant_id,entity_id,event_id", "doc"},
	{"search_jobs", "tenant_id,job_id", "condition"},
}

// m16SmallRowTables stay WITHOUT ROWID: their rows are a few short keys and
// integers.
var m16SmallRowTables = []string{"search_job_results", "submit_times", "scheduled_task_marks", "scheduler_owners"}

// m16Seed writes rows into every table the migration rebuilds, at version 15:
// small ones and ones far larger than a page, and NULLs where a column takes
// them.
func m16Seed(t *testing.T, db *sql.DB) {
	t.Helper()
	big := strings.Repeat("x", 9000)
	stmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO models (tenant_id, model_name, model_version, doc) VALUES ('t1', 'small', '1', jsonb('{"a":1}'))`, nil},
		{`INSERT INTO models (tenant_id, model_name, model_version, doc) VALUES ('t1', 'big', '1', jsonb(json_object('schema', ?)))`, []any{big}},
		{`INSERT INTO kv_store (tenant_id, namespace, key, value) VALUES ('t1', 'workflow', 'small.1', X'00')`, nil},
		{`INSERT INTO kv_store (tenant_id, namespace, key, value) VALUES ('t1', 'workflow', 'big.1', ?)`, []any{[]byte(big)}},
		{`INSERT INTO kv_store (tenant_id, namespace, key, value) VALUES ('t2', 'keys', 'empty', X'')`, nil},
		{`INSERT INTO messages (tenant_id, message_id, header, metadata, payload) VALUES ('t1', 'm1', jsonb('{"Subject":"s"}'), jsonb('{}'), X'0102')`, nil},
		{`INSERT INTO messages (tenant_id, message_id, header, metadata, payload) VALUES ('t1', 'm2', jsonb('{}'), jsonb('{}'), ?)`, []any{[]byte(big)}},
		{`INSERT INTO sm_audit_events (tenant_id, entity_id, event_id, transaction_id, timestamp, doc) VALUES ('t1', 'e1', 'ev1', 'tx1', 10, jsonb('{"eventType":"STATE_MACHINE_START"}'))`, nil},
		{`INSERT INTO sm_audit_events (tenant_id, entity_id, event_id, transaction_id, timestamp, doc) VALUES ('t1', 'e1', 'ev2', NULL, 11, jsonb(json_object('reason', ?)))`, []any{big}},
		{`INSERT INTO search_jobs (tenant_id, job_id, status, model_name, model_version, condition, point_in_time, search_opts, result_count, error, create_time, finish_time, calc_time_ms, heartbeat_time, epoch, released, stale_claims)
			VALUES ('t1', 'j1', 'SUCCESSFUL', 'M', '1', ?, 5, X'7B7D', 3, 'e', 6, 7, 8, 9, 2, 1, 4)`, []any{[]byte(big)}},
		{`INSERT INTO search_jobs (tenant_id, job_id, model_name, model_version, point_in_time, create_time) VALUES ('t1', 'j2', 'M', '1', 5, 6)`, nil},
	}
	for _, s := range stmts {
		if _, err := db.Exec(s.q, s.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, s.q)
		}
	}
}

// m16Rows renders every row of table, in primary-key order, each value with
// its column name and storage class, the columns in name order (the rebuild
// may move a column).
func m16Rows(t *testing.T, db *sql.DB, table, pk string) string {
	t.Helper()
	cols := tableInfo(t, db, table)
	sort.Slice(cols, func(i, j int) bool { return cols[i].Name < cols[j].Name })
	exprs := make([]string, len(cols))
	for i, c := range cols {
		exprs[i] = fmt.Sprintf("'%s=' || typeof(%q) || ':' || quote(%q)", c.Name, c.Name, c.Name)
	}
	rows, err := db.Query(`SELECT ` + strings.Join(exprs, ` || ' ' || `) + ` FROM ` + table + ` ORDER BY ` + pk)
	if err != nil {
		t.Fatalf("read %s: %v", table, err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan %s: %v", table, err)
		}
		b.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows %s: %v", table, err)
	}
	return b.String()
}

func m16TableOptions(t *testing.T, db *sql.DB, table string) (strict, withoutRowid int) {
	t.Helper()
	if err := db.QueryRow(`SELECT strict, wr FROM pragma_table_list WHERE name = ?`, table).Scan(&strict, &withoutRowid); err != nil {
		t.Fatalf("table_list %s: %v", table, err)
	}
	return strict, withoutRowid
}

// m16Schema renders the schema of the rebuilt tables: each column in order
// (name, type, not-null, default, key position), the table options (STRICT,
// WITHOUT ROWID), every index on them with its SQL, whitespace-normalised,
// and every trigger on and view over them. Table SQL is not compared as text: a rebuild
// renames the table, and SQLite then stores the name quoted.
func m16Schema(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, tb := range m16RowidTables {
		b.WriteString(tb.name + ":\n")
		for _, c := range tableInfo(t, db, tb.name) {
			fmt.Fprintf(&b, "  %d %s %s notnull=%d default=%v pk=%d\n", c.CID, c.Name, c.Type, c.NotNull, c.Default, c.PK)
		}
		strict, wr := m16TableOptions(t, db, tb.name)
		fmt.Fprintf(&b, "  strict=%d without_rowid=%d\n", strict, wr)
		rows, err := db.Query(`SELECT name, coalesce(sql, '') FROM sqlite_master WHERE type = 'index' AND tbl_name = ? ORDER BY name`, tb.name)
		if err != nil {
			t.Fatalf("sqlite_master %s: %v", tb.name, err)
		}
		for rows.Next() {
			var name, text string
			if err := rows.Scan(&name, &text); err != nil {
				t.Fatalf("scan sqlite_master: %v", err)
			}
			fmt.Fprintf(&b, "  index %s: %s\n", name, strings.Join(strings.Fields(text), " "))
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("sqlite_master rows: %v", err)
		}
		rows.Close()
	}
	b.WriteString(m16Dependents(t, db))
	return b.String()
}

// m16Dependents renders every trigger on, and every view that names, one of
// the rebuilt tables. A view's tbl_name in sqlite_master is its own name, so
// views are found by their SQL.
func m16Dependents(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, tb := range m16RowidTables {
		rows, err := db.Query(`SELECT type, name FROM sqlite_master
			WHERE (type = 'trigger' AND tbl_name = ?1)
			   OR (type = 'view' AND sql LIKE '%' || ?1 || '%')
			ORDER BY type, name`, tb.name)
		if err != nil {
			t.Fatalf("dependents of %s: %v", tb.name, err)
		}
		for rows.Next() {
			var typ, name string
			if err := rows.Scan(&typ, &name); err != nil {
				t.Fatalf("scan dependents: %v", err)
			}
			fmt.Fprintf(&b, "%s %s on %s\n", typ, name, tb.name)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("dependents rows: %v", err)
		}
		rows.Close()
	}
	return b.String()
}

// m16Indexes renders every index on table (name and whitespace-normalised
// SQL), in name order.
func m16Indexes(objects map[string]string) string {
	var lines []string
	for k, v := range objects {
		if strings.HasPrefix(k, "index:") {
			lines = append(lines, k+" "+strings.Join(strings.Fields(v), " "))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// m16ColumnsByName renders each column's definition (type, not-null,
// default, key position) in name order: the rebuild may move a column, never
// change it.
func m16ColumnsByName(cols []sqliteColumn) string {
	lines := make([]string, len(cols))
	for i, c := range cols {
		lines[i] = fmt.Sprintf("%s %s notnull=%d default=%v pk=%d", c.Name, c.Type, c.NotNull, c.Default, c.PK)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// At version 16 every BLOB column of a rebuilt table comes after every other
// column, and the BLOB expected to be largest is the last column. A reader of
// a column stored after a large BLOB walks the BLOB's overflow pages to reach
// it; with the BLOBs last, reading a key or a status column never reads a
// document.
func TestMigration16_BlobColumnsAreLast(t *testing.T) {
	db := openMigrationDB(t, "m16-blob-last.db")
	migrateTo(t, db, 16)
	for _, tb := range m16RowidTables {
		cols := tableInfo(t, db, tb.name)
		seenBlob := ""
		for _, c := range cols {
			if c.Type == "BLOB" {
				seenBlob = c.Name
			} else if seenBlob != "" {
				t.Errorf("%s: %s %s comes after the BLOB column %s", tb.name, c.Type, c.Name, seenBlob)
			}
		}
		if last := cols[len(cols)-1].Name; last != tb.largest {
			t.Errorf("%s: last column is %s, want %s", tb.name, last, tb.largest)
		}
	}
}

// At version 16 the tables whose rows hold a document are rowid tables
// (STRICT, no WITHOUT ROWID), each primary key a unique index, with their
// columns, indexes and rows as version 15 had them. A WITHOUT ROWID table is
// an index b-tree: a record larger than about a quarter of a page spills to
// overflow pages, interior cells hold whole records, and every key comparison
// of a seek or a range scan reads the record's overflow pages. The tables whose
// rows stay small keep WITHOUT ROWID.
func TestMigration16_DocumentTablesAreRowidTables(t *testing.T) {
	db := openMigrationDB(t, "m16-rowid.db")
	migrateTo(t, db, 15)
	m16Seed(t, db)
	before := map[string]string{}
	beforeCols := map[string][]sqliteColumn{}
	beforeObjects := map[string]map[string]string{}
	for _, tb := range m16RowidTables {
		before[tb.name] = m16Rows(t, db, tb.name, tb.pk)
		beforeCols[tb.name] = tableInfo(t, db, tb.name)
		beforeObjects[tb.name] = schemaObjects(t, db, tb.name)
	}

	migrateTo(t, db, 16)

	for _, tb := range m16RowidTables {
		if strict, wr := m16TableOptions(t, db, tb.name); strict != 1 || wr != 0 {
			t.Errorf("%s: strict=%d without_rowid=%d, want STRICT with rowid", tb.name, strict, wr)
		}
		var pk string
		if err := db.QueryRow(`SELECT group_concat(ii.name, ',' ORDER BY il.name, ii.seqno) FROM pragma_index_list(?) il, pragma_index_info(il.name) ii
			WHERE il.origin = 'pk' AND il."unique" = 1`, tb.name).Scan(&pk); err != nil || pk != tb.pk {
			t.Errorf("%s primary-key index columns = %q (err %v), want %s", tb.name, pk, err, tb.pk)
		}
		if got, want := m16ColumnsByName(tableInfo(t, db, tb.name)), m16ColumnsByName(beforeCols[tb.name]); got != want {
			t.Errorf("%s columns changed:\n got %s\nwant %s", tb.name, got, want)
		}
		// The indexes are version 15's plus the primary key's: a WITHOUT
		// ROWID table is its own primary-key b-tree and has no index row for
		// it; a rowid table's primary key is the implicit autoindex.
		wantObjects := map[string]string{"index:sqlite_autoindex_" + tb.name + "_1": ""}
		for k, v := range beforeObjects[tb.name] {
			wantObjects[k] = v
		}
		if got, want := m16Indexes(schemaObjects(t, db, tb.name)), m16Indexes(wantObjects); got != want {
			t.Errorf("%s indexes differ from version 15:\n got\n%s\nwant\n%s", tb.name, got, want)
		}
		if got := m16Rows(t, db, tb.name, tb.pk); got != before[tb.name] {
			t.Errorf("%s rows changed:\n got\n%s\nwant\n%s", tb.name, got, before[tb.name])
		}
	}
	// No trigger is on, and no view names, a rebuilt table: the rebuild has
	// none to carry over.
	if got := m16Dependents(t, db); got != "" {
		t.Errorf("triggers and views on the rebuilt tables:\n%s", got)
	}
	for _, name := range m16SmallRowTables {
		if strict, wr := m16TableOptions(t, db, name); strict != 1 || wr != 1 {
			t.Errorf("%s: strict=%d without_rowid=%d, want STRICT, WITHOUT ROWID (small rows)", name, strict, wr)
		}
	}
}

// The down migration restores the version-15 layout of the rebuilt tables:
// WITHOUT ROWID, the same columns, indexes and rows.
func TestMigration16_DownRestoresLayout(t *testing.T) {
	db := openMigrationDB(t, "m16-down.db")
	migrateTo(t, db, 15)
	m16Seed(t, db)
	before := map[string]string{}
	for _, tb := range m16RowidTables {
		before[tb.name] = m16Rows(t, db, tb.name, tb.pk)
	}
	migrateTo(t, db, 16)
	migrateTo(t, db, 15)

	fresh := openMigrationDB(t, "m16-fresh15.db")
	migrateTo(t, fresh, 15)
	if got, want := m16Schema(t, db), m16Schema(t, fresh); got != want {
		t.Errorf("schema after down differs from a fresh version 15:\n got\n%s\n want\n%s", got, want)
	}
	for _, tb := range m16RowidTables {
		if got := m16Rows(t, db, tb.name, tb.pk); got != before[tb.name] {
			t.Errorf("%s rows changed across up and down:\n got\n%s\nwant\n%s", tb.name, got, before[tb.name])
		}
	}
}
