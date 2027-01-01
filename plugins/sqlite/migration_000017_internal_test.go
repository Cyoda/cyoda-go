package sqlite

import (
	"database/sql"
	"testing"
)

// The down migration restores idx_entity_versions_model as version 16 has it.
func TestMigration17_DownRestoresIndex(t *testing.T) {
	db := openMigrationDB(t, "m17-down.db")
	migrateTo(t, db, 16)
	before := m17Index(t, db)
	migrateTo(t, db, 17)
	if got := m17Index(t, db); got == before {
		t.Fatalf("version 17 left the index as version 16 has it: %s", got)
	}
	migrateTo(t, db, 16)
	if got := m17Index(t, db); got != before {
		t.Errorf("index after down = %s; want %s", got, before)
	}
}

// m17Index returns the indexed columns of idx_entity_versions_model, in order.
func m17Index(t *testing.T, db *sql.DB) string {
	t.Helper()
	var cols string
	if err := db.QueryRow(`SELECT group_concat(name, ',') FROM
		(SELECT name FROM pragma_index_info('idx_entity_versions_model') ORDER BY seqno)`).Scan(&cols); err != nil {
		t.Fatalf("index columns: %v", err)
	}
	return cols
}
