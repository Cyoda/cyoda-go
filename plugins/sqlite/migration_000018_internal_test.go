package sqlite

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// m18Seed writes, at version 17, an entity of two versions, a deleted one and
// one created and deleted in one transaction.
func m18Seed(t *testing.T, db *sql.DB) {
	t.Helper()
	const version = `INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, change_type,
		state, transition, transaction_id, change_user_kind, change_executor_id, change_executor_kind, created_at, submit_time)
		VALUES ('t', ?, 'm', '1', ?, ?, 's', '', '', '', '', '', ?, ?)`
	const entity = `INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, state, transition,
		change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id, created_at, updated_at, data)
		VALUES ('t', ?, 'm', '1', ?, ?, 's', '', ?, '', '', '', '', '', ?, ?, jsonb('{}'))`
	for _, st := range []struct {
		q    string
		args []any
	}{
		{version, []any{"kept", 1, "CREATED", 10, 10}},
		{version, []any{"kept", 2, "UPDATED", 10, 20}},
		{entity, []any{"kept", 2, 0, "UPDATED", 10, 20}},
		{version, []any{"gone", 1, "CREATED", 10, 10}},
		{version, []any{"gone", 2, "DELETED", 10, 30}},
		{entity, []any{"gone", 2, 1, "DELETED", 10, 30}},
		{version, []any{"brief", 1, "DELETED", 40, 40}},
		{entity, []any{"brief", 1, 1, "DELETED", 40, 40}},
	} {
		if _, err := db.Exec(st.q, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
}

// m18Indexes is the SQL of every index of the two entity tables.
func m18Indexes(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out string
	if err := db.QueryRow(`SELECT group_concat(name || ': ' || sql, char(10)) FROM (SELECT name, sql FROM sqlite_master
		WHERE type = 'index' AND tbl_name IN ('entities', 'entity_versions') AND sql IS NOT NULL ORDER BY name)`).Scan(&out); err != nil {
		t.Fatalf("indexes: %v", err)
	}
	return strings.Join(strings.Fields(out), " ")
}

// m18Rows is every row of the two entity tables.
func m18Rows(t *testing.T, db *sql.DB) string {
	t.Helper()
	return m16Rows(t, db, "entities", "tenant_id, entity_id") + m16Rows(t, db, "entity_versions", "tenant_id, entity_id, version")
}

// Migration 18 takes a history whose versions are numbered and dated in order,
// and its down migration restores the indexes of version 17.
func TestMigration18_UpAndDown(t *testing.T) {
	db := openMigrationDB(t, "m18.db")
	migrateTo(t, db, 17)
	m18Seed(t, db)
	before := m18Indexes(t, db)
	migrateTo(t, db, 18)
	after := m18Indexes(t, db)
	for _, want := range []string{
		"(tenant_id, model_name, model_version, updated_at + 0, created_at + 0, entity_id)",
		"(tenant_id, model_name, model_version, entity_id, deleted + 0, updated_at + 0, created_at + 0)",
		"(tenant_id, model_name, model_version, state, 0 + updated_at) WHERE deleted = 0",
	} {
		if !strings.Contains(after, want) {
			t.Errorf("no index on %s at version 18:\n%s", want, after)
		}
	}
	if strings.Contains(after, "idx_entity_versions_model") {
		t.Errorf("idx_entity_versions_model is still there at version 18:\n%s", after)
	}
	migrateTo(t, db, 17)
	if got := m18Indexes(t, db); got != before {
		t.Errorf("indexes after down:\n got  %s\n want %s", got, before)
	}
}

// Migration 18 refuses a history a read at an instant would misread, says so,
// and changes nothing but the recorded version, which is left dirty.
func TestMigration18_RefusesBrokenHistory(t *testing.T) {
	for i, tc := range []struct{ name, corrupt string }{
		{"a version is missing", `DELETE FROM entity_versions WHERE entity_id = 'kept' AND version = 1`},
		{"the current version is missing", `DELETE FROM entity_versions WHERE entity_id = 'kept' AND version = 2`},
		{"an entity has no version", `DELETE FROM entity_versions WHERE entity_id = 'kept'`},
		{"a version has no entity", `DELETE FROM entities WHERE entity_id = 'kept'`},
		{"a version is of another model", `UPDATE entity_versions SET model_name = 'other' WHERE entity_id = 'kept' AND version = 1`},
		{"two versions have one date", `UPDATE entity_versions SET submit_time = 20 WHERE entity_id = 'kept' AND version = 1;
			UPDATE entities SET created_at = 20 WHERE entity_id = 'kept'`},
		{"the dates decrease", `UPDATE entity_versions SET submit_time = 30 - submit_time WHERE entity_id = 'kept'`},
		{"created_at is not the first version's date", `UPDATE entities SET created_at = 9 WHERE entity_id = 'kept'`},
		{"a deletion is not marked", `UPDATE entities SET deleted = 0 WHERE entity_id = 'gone'`},
		{"a deletion is another change", `UPDATE entity_versions SET change_type = 'UPDATED' WHERE entity_id = 'gone' AND version = 2`},
		{"another change is a deletion", `UPDATE entity_versions SET change_type = 'DELETED' WHERE entity_id = 'kept' AND version = 2`},
		{"updated_at is not the current version's date", `UPDATE entities SET updated_at = 21 WHERE entity_id = 'gone'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), fmt.Sprintf("m18-%d.db", i))
			open := func() *sql.DB {
				t.Helper()
				db, err := sql.Open("sqlite3", "file:"+path)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				t.Cleanup(func() { _ = db.Close() })
				db.SetMaxOpenConns(1)
				return db
			}
			db := open()
			migrateTo(t, db, 17)
			m18Seed(t, db)
			if _, err := db.Exec(tc.corrupt); err != nil {
				t.Fatalf("corrupt: %v", err)
			}
			indexes, rows := m18Indexes(t, db), m18Rows(t, db)
			err := m15MigrateErr(t, db, 18)
			if err == nil {
				t.Fatal("migration 18 took the history")
			}
			if !strings.Contains(err.Error(), "before v0.9.0") {
				t.Errorf("the refusal does not say why: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			db = open()
			if v, dirty := m15Version(t, db); v != 18 || !dirty {
				t.Errorf("schema version = %d (dirty %v), want 18 dirty", v, dirty)
			}
			if got := m18Indexes(t, db); got != indexes {
				t.Errorf("indexes changed:\n got  %s\n want %s", got, indexes)
			}
			if got := m18Rows(t, db); got != rows {
				t.Errorf("rows changed:\n got  %s\n want %s", got, rows)
			}
		})
	}
}
