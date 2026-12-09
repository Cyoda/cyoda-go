package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	sqlitemigrate "github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// m15Meta is the metadata BLOB as version 14 wrote it (the entityMetaDB
// shape): text keys tagged omitempty are absent when empty.
type m15Meta struct {
	ID                      string `json:"id"`
	TenantID                string `json:"tenant_id"`
	ModelName               string `json:"model_name"`
	ModelVersion            string `json:"model_version"`
	State                   string `json:"state,omitempty"`
	Version                 int64  `json:"version"`
	CreationDate            int64  `json:"creation_date"`
	LastModifiedDate        int64  `json:"last_modified_date"`
	TransactionID           string `json:"transaction_id,omitempty"`
	ChangeType              string `json:"change_type,omitempty"`
	ChangeUser              string `json:"change_user,omitempty"`
	ChangeUserKind          string `json:"change_user_kind,omitempty"`
	ChangeExecutorID        string `json:"change_executor_id,omitempty"`
	ChangeExecutorKind      string `json:"change_executor_kind,omitempty"`
	TransitionForLatestSave string `json:"transition_for_latest_save,omitempty"`
}

// m15Tombstone is a DELETED version's BLOB as version 14 wrote it: only the
// attribution kind and executor (marshalTombstoneMeta).
func m15Tombstone(kind, execID, execKind string) m15Meta {
	return m15Meta{ChangeUserKind: kind, ChangeExecutorID: execID, ChangeExecutorKind: execKind}
}

func m15Live(id, state string, version, created, modified int64, txID, changeType, user, kind, execID, execKind, transition string) m15Meta {
	return m15Meta{
		ID: id, TenantID: "t", ModelName: "M", ModelVersion: "1", State: state, Version: version,
		CreationDate: created, LastModifiedDate: modified, TransactionID: txID, ChangeType: changeType,
		ChangeUser: user, ChangeUserKind: kind, ChangeExecutorID: execID, ChangeExecutorKind: execKind,
		TransitionForLatestSave: transition,
	}
}

func m15JSON(t *testing.T, m m15Meta) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	return string(b)
}

// m15Seed holds the version-14 rows m15SeedAt14 writes, for the round trip.
type m15Seed struct {
	entityMeta  map[string]m15Meta // entity id -> entities.meta
	versionMeta map[[2]any]m15Meta // (entity id, version) -> entity_versions.meta
	entityData  map[string]string  // entity id -> entities.data
	versionData map[[2]any]sql.NullString
	deleted     map[string]bool // entities rows written with deleted = 1
}

// m15SeedAt14 writes, in the version-14 layout and the way version-14 code
// wrote them: a live entity; an entity saved twice (the second save outside a
// transaction, so its BLOB has no transaction id, kind or executor); an
// ordinary delete (the entities row keeps the last save's BLOB); a
// same-transaction create→delete (a version-1 tombstone, the entities row
// holding the buffered create's BLOB with change type DELETED); and a
// delete followed by a re-create.
func m15SeedAt14(t *testing.T, db *sql.DB) m15Seed {
	t.Helper()
	s := m15Seed{
		entityMeta:  map[string]m15Meta{},
		versionMeta: map[[2]any]m15Meta{},
		entityData:  map[string]string{},
		versionData: map[[2]any]sql.NullString{},
		deleted:     map[string]bool{},
	}
	entity := func(id string, version int64, data string, meta m15Meta, deleted int, created, updated int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO entities
			(tenant_id, entity_id, model_name, model_version, version, data, meta, deleted, created_at, updated_at)
			VALUES ('t', ?, 'M', '1', ?, jsonb(?), jsonb(?), ?, ?, ?)`,
			id, version, data, m15JSON(t, meta), deleted, created, updated); err != nil {
			t.Fatalf("seed entities %s: %v", id, err)
		}
		s.entityMeta[id] = meta
		s.entityData[id] = data
		s.deleted[id] = deleted == 1
	}
	version := func(id string, v int64, data *string, meta m15Meta, changeType, txID string, submit int64, user string) {
		t.Helper()
		var d any
		if data != nil {
			d = *data
		}
		if _, err := db.Exec(`INSERT INTO entity_versions
			(tenant_id, entity_id, model_name, model_version, version, data, meta, change_type, transaction_id, submit_time, user_id)
			VALUES ('t', ?, 'M', '1', ?, jsonb(?), jsonb(?), ?, ?, ?, ?)`,
			id, v, d, m15JSON(t, meta), changeType, txID, submit, user); err != nil {
			t.Fatalf("seed entity_versions %s/%d: %v", id, v, err)
		}
		s.versionMeta[[2]any{id, v}] = meta
		if data != nil {
			s.versionData[[2]any{id, v}] = sql.NullString{String: *data, Valid: true}
		} else {
			s.versionData[[2]any{id, v}] = sql.NullString{}
		}
	}
	str := func(v string) *string { return &v }

	// A live entity.
	live := m15Live("e-live", "NEW", 1, 1000, 1000, "tx-1", "CREATED", "alice", "USER", "svc", "CLIENT", "create")
	version("e-live", 1, str(`{"a":1}`), live, "CREATED", "tx-1", 1000, "alice")
	entity("e-live", 1, `{"a":1}`, live, 0, 1000, 1000)

	// An entity saved twice.
	twice1 := m15Live("e-twice", "NEW", 1, 2000, 2000, "tx-2", "CREATED", "bob", "USER", "svc", "CLIENT", "create")
	twice2 := m15Live("e-twice", "DONE", 2, 2000, 2500, "", "UPDATED", "carol", "", "", "", "finish")
	version("e-twice", 1, str(`{"n":1}`), twice1, "CREATED", "tx-2", 2000, "bob")
	version("e-twice", 2, str(`{"n":2}`), twice2, "UPDATED", "", 2500, "carol")
	entity("e-twice", 2, `{"n":2}`, twice2, 0, 2000, 2500)

	// An ordinary delete: the entities row keeps the save's BLOB.
	del1 := m15Live("e-del", "NEW", 1, 3000, 3000, "tx-3", "CREATED", "dave", "USER", "svc", "CLIENT", "create")
	version("e-del", 1, str(`{"d":1}`), del1, "CREATED", "tx-3", 3000, "dave")
	version("e-del", 2, nil, m15Tombstone("CLIENT", "ops", "CLIENT"), "DELETED", "tx-del", 3500, "erin")
	entity("e-del", 2, `{"d":1}`, del1, 1, 3000, 3500)

	// A same-transaction create→delete: one version-1 tombstone.
	cd := m15Live("e-cd", "DRAFT", 1, 4000, 4000, "tx-4", "DELETED", "frank", "USER", "", "", "create")
	version("e-cd", 1, nil, m15Tombstone("USER", "w", "CLIENT"), "DELETED", "tx-4", 4000, "gina")
	entity("e-cd", 1, `{"b":2}`, cd, 1, 4000, 4000)

	// A delete, then a re-create in another state.
	re1 := m15Live("e-re", "A", 1, 5000, 5000, "tx-5", "CREATED", "ivan", "USER", "", "", "create")
	re3 := m15Live("e-re", "B", 3, 5000, 6000, "tx-6", "UPDATED", "judy", "USER", "", "", "recreate")
	version("e-re", 1, str(`{"r":1}`), re1, "CREATED", "tx-5", 5000, "ivan")
	version("e-re", 2, nil, m15Tombstone("USER", "", ""), "DELETED", "", 5500, "hank")
	version("e-re", 3, str(`{"r":3}`), re3, "UPDATED", "tx-6", 6000, "judy")
	entity("e-re", 3, `{"r":3}`, re3, 0, 5000, 6000)

	// Created, deleted, re-created in another state, deleted again: two
	// tombstones. The entities row keeps the re-created save's BLOB.
	dd1 := m15Live("e-dd", "A", 1, 7000, 7000, "tx-7", "CREATED", "kim", "USER", "", "", "create")
	dd3 := m15Live("e-dd", "C", 3, 8000, 8000, "tx-8", "CREATED", "lee", "USER", "", "", "recreate")
	version("e-dd", 1, str(`{"x":1}`), dd1, "CREATED", "tx-7", 7000, "kim")
	version("e-dd", 2, nil, m15Tombstone("USER", "", ""), "DELETED", "tx-dd1", 7500, "yan")
	version("e-dd", 3, str(`{"x":3}`), dd3, "CREATED", "tx-8", 8000, "lee")
	version("e-dd", 4, nil, m15Tombstone("CLIENT", "ops2", "CLIENT"), "DELETED", "tx-dd2", 8500, "zed")
	entity("e-dd", 4, `{"x":3}`, dd3, 1, 8000, 8500)
	return s
}

// m15EntityCols is the metadata of one entities row at version 15.
type m15EntityCols struct {
	State, Transition, ChangeType, ChangeUser, ChangeUserKind, ChangeExecutorID, ChangeExecutorKind, TransactionID string
	Deleted                                                                                                        bool
	CreatedAt, UpdatedAt                                                                                           int64
	Data                                                                                                           string
}

func m15ReadEntity(t *testing.T, db *sql.DB, id string) m15EntityCols {
	t.Helper()
	var c m15EntityCols
	if err := db.QueryRow(`SELECT state, transition, change_type, change_user, change_user_kind,
		change_executor_id, change_executor_kind, transaction_id, deleted, created_at, updated_at, json(data)
		FROM entities WHERE tenant_id = 't' AND entity_id = ?`, id).Scan(
		&c.State, &c.Transition, &c.ChangeType, &c.ChangeUser, &c.ChangeUserKind,
		&c.ChangeExecutorID, &c.ChangeExecutorKind, &c.TransactionID, &c.Deleted, &c.CreatedAt, &c.UpdatedAt, &c.Data); err != nil {
		t.Fatalf("read entities %s: %v", id, err)
	}
	return c
}

// m15VersionCols is the metadata of one entity_versions row at version 15.
type m15VersionCols struct {
	State, Transition, ChangeType, UserID, ChangeUserKind, ChangeExecutorID, ChangeExecutorKind, TransactionID string
	CreatedAt, SubmitTime                                                                                      int64
	Data                                                                                                       sql.NullString
}

func m15ReadVersion(t *testing.T, db *sql.DB, id string, v int64) m15VersionCols {
	t.Helper()
	var c m15VersionCols
	if err := db.QueryRow(`SELECT state, transition, change_type, user_id, change_user_kind,
		change_executor_id, change_executor_kind, transaction_id, created_at, submit_time, json(data)
		FROM entity_versions WHERE tenant_id = 't' AND entity_id = ? AND version = ?`, id, v).Scan(
		&c.State, &c.Transition, &c.ChangeType, &c.UserID, &c.ChangeUserKind,
		&c.ChangeExecutorID, &c.ChangeExecutorKind, &c.TransactionID, &c.CreatedAt, &c.SubmitTime, &c.Data); err != nil {
		t.Fatalf("read entity_versions %s/%d: %v", id, v, err)
	}
	return c
}

func m15HasColumn(t *testing.T, db *sql.DB, table, col string) bool {
	t.Helper()
	for _, c := range tableInfo(t, db, table) {
		if c.Name == col {
			return true
		}
	}
	return false
}

// m15MigrateErr migrates to version and returns the migrator's error instead
// of failing the test, for the refusal cases.
func m15MigrateErr(t *testing.T, db *sql.DB, version uint) error {
	t.Helper()
	driver, err := sqlitemigrate.WithInstance(db, &sqlitemigrate.Config{NoTxWrap: true})
	if err != nil {
		t.Fatalf("migration driver: %v", err)
	}
	src, err := iofs.New(migrationFS, "migrations")
	if err != nil {
		t.Fatalf("migration source: %v", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "sqlite", driver)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	if err := m.Migrate(version); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}

func m15Version(t *testing.T, db *sql.DB) (uint, bool) {
	t.Helper()
	var v uint
	var dirty bool
	if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&v, &dirty); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	return v, dirty
}

var m15NewEntityColumns = []string{"state", "transition", "change_type", "change_user", "change_user_kind", "change_executor_id", "change_executor_kind", "transaction_id"}
var m15NewVersionColumns = []string{"created_at", "state", "transition", "change_user_kind", "change_executor_id", "change_executor_kind"}

// m15Schema renders the schema of entities and entity_versions: each
// column in order (name, type, not-null, default, key position), the table
// options (STRICT, WITHOUT ROWID), and the SQL of every index and view on
// them, whitespace-normalised. Table SQL is not compared as text: a rebuild
// renames the table, and SQLite then stores the name quoted.
func m15Schema(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, table := range []string{"entities", "entity_versions"} {
		b.WriteString(table + ":\n")
		for _, c := range tableInfo(t, db, table) {
			fmt.Fprintf(&b, "  %d %s %s notnull=%d default=%v pk=%d\n", c.CID, c.Name, c.Type, c.NotNull, c.Default, c.PK)
		}
		var strict, wr int
		if err := db.QueryRow(`SELECT strict, wr FROM pragma_table_list WHERE name = ?`, table).Scan(&strict, &wr); err != nil {
			t.Fatalf("table_list %s: %v", table, err)
		}
		fmt.Fprintf(&b, "  strict=%d without_rowid=%d\n", strict, wr)
	}
	rows, err := db.Query(`SELECT type, name, coalesce(sql, '') FROM sqlite_master
		WHERE (type = 'index' AND tbl_name IN ('entities', 'entity_versions'))
		   OR (type IN ('view', 'trigger') AND (tbl_name IN ('entities', 'entity_versions')
		       OR name IN ('entities_readable', 'entity_versions_readable')))
		ORDER BY type, name`)
	if err != nil {
		t.Fatalf("sqlite_master: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var typ, name, text string
		if err := rows.Scan(&typ, &name, &text); err != nil {
			t.Fatalf("scan sqlite_master: %v", err)
		}
		fmt.Fprintf(&b, "%s %s: %s\n", typ, name, strings.Join(strings.Fields(text), " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("sqlite_master rows: %v", err)
	}
	return b.String()
}

// At version 15 the data BLOB is the last column of both tables: a reader
// of any metadata column stops before it, and never walks a large
// document's overflow pages to reach a column stored behind it.
func TestMigration15_DataIsTheLastColumn(t *testing.T) {
	db := openMigrationDB(t, "m15-order.db")
	migrateTo(t, db, 14)
	m15SeedAt14(t, db)
	migrateTo(t, db, 15)
	for _, table := range []string{"entities", "entity_versions"} {
		cols := tableInfo(t, db, table)
		if last := cols[len(cols)-1].Name; last != "data" {
			t.Errorf("%s: last column is %q, want data", table, last)
		}
	}
	var strict, wr int
	if err := db.QueryRow(`SELECT strict, wr FROM pragma_table_list WHERE name = 'entities'`).Scan(&strict, &wr); err != nil || strict != 1 || wr != 0 {
		t.Errorf("entities: strict=%d without_rowid=%d (err %v), want STRICT with rowid", strict, wr, err)
	}
	// No table references either one, so the rebuild needs no foreign-key
	// handling.
	var refs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master m, pragma_foreign_key_list(m.name) fk
		WHERE m.type = 'table' AND fk."table" IN ('entities', 'entity_versions')`).Scan(&refs); err != nil || refs != 0 {
		t.Errorf("foreign keys referencing entities/entity_versions = %d (err %v), want none", refs, err)
	}
}

// At version 15 entity_versions is a rowid table (STRICT, no WITHOUT ROWID)
// whose primary key is a unique index. A WITHOUT ROWID table keeps whole
// records in its b-tree's interior cells, so with a large document every key
// comparison of a primary-key seek reads the document's overflow pages, and
// every reference to data in a statement reads them again; SQLite caches a
// large column value for the current row only on a rowid table.
func TestMigration15_EntityVersionsIsARowidTable(t *testing.T) {
	db := openMigrationDB(t, "m15-rowid.db")
	migrateTo(t, db, 14)
	m15SeedAt14(t, db)
	migrateTo(t, db, 15)

	var strict, wr int
	if err := db.QueryRow(`SELECT strict, wr FROM pragma_table_list WHERE name = 'entity_versions'`).Scan(&strict, &wr); err != nil || strict != 1 || wr != 0 {
		t.Errorf("entity_versions: strict=%d without_rowid=%d (err %v), want STRICT with rowid", strict, wr, err)
	}
	var pkIndex string
	if err := db.QueryRow(`SELECT group_concat(ii.name, ',') FROM pragma_index_list('entity_versions') il, pragma_index_info(il.name) ii
		WHERE il.origin = 'pk' AND il."unique" = 1`).Scan(&pkIndex); err != nil || pkIndex != "tenant_id,entity_id,version" {
		t.Errorf("entity_versions primary-key index columns = %q (err %v), want tenant_id,entity_id,version", pkIndex, err)
	}
}

// Migration 15 moves every metadata field out of the meta BLOB into
// columns, converting the rows already there, and drops the BLOB.
func TestMigration15_ConvertsExistingRows(t *testing.T) {
	db := openMigrationDB(t, "m15.db")
	migrateTo(t, db, 14)
	seed := m15SeedAt14(t, db)
	migrateTo(t, db, 15)

	for _, table := range []string{"entities", "entity_versions"} {
		if m15HasColumn(t, db, table, "meta") {
			t.Errorf("%s.meta still exists at version 15", table)
		}
	}
	for _, table := range []string{"entities", "entity_versions"} {
		cols := m15NewEntityColumns
		if table == "entity_versions" {
			cols = m15NewVersionColumns
		}
		info := map[string]sqliteColumn{}
		for _, c := range tableInfo(t, db, table) {
			info[c.Name] = c
		}
		for _, name := range cols {
			c, ok := info[name]
			if !ok {
				t.Errorf("%s.%s missing at version 15", table, name)
				continue
			}
			if c.NotNull != 1 {
				t.Errorf("%s.%s is nullable, want NOT NULL", table, name)
			}
			// No default: every writer names every column, so a write that
			// leaves one out fails instead of storing a stand-in value.
			if c.Default.Valid {
				t.Errorf("%s.%s has default %q, want none", table, name, c.Default.String)
			}
		}
	}

	wantEntities := map[string]m15EntityCols{
		"e-live":  {State: "NEW", Transition: "create", ChangeType: "CREATED", ChangeUser: "alice", ChangeUserKind: "USER", ChangeExecutorID: "svc", ChangeExecutorKind: "CLIENT", TransactionID: "tx-1", CreatedAt: 1000, UpdatedAt: 1000, Data: `{"a":1}`},
		"e-twice": {State: "DONE", Transition: "finish", ChangeType: "UPDATED", ChangeUser: "carol", CreatedAt: 2000, UpdatedAt: 2500, Data: `{"n":2}`},
		// Deleted rows: the delete's change type, transaction and
		// attribution (from the latest tombstone), no transition, the state
		// the entity had.
		"e-del": {State: "NEW", ChangeType: "DELETED", ChangeUser: "erin", ChangeUserKind: "CLIENT", ChangeExecutorID: "ops", ChangeExecutorKind: "CLIENT", TransactionID: "tx-del", Deleted: true, CreatedAt: 3000, UpdatedAt: 3500, Data: `{"d":1}`},
		"e-cd":  {State: "DRAFT", ChangeType: "DELETED", ChangeUser: "gina", ChangeUserKind: "USER", ChangeExecutorID: "w", ChangeExecutorKind: "CLIENT", TransactionID: "tx-4", Deleted: true, CreatedAt: 4000, UpdatedAt: 4000, Data: `{"b":2}`},
		"e-re":  {State: "B", Transition: "recreate", ChangeType: "UPDATED", ChangeUser: "judy", ChangeUserKind: "USER", TransactionID: "tx-6", CreatedAt: 5000, UpdatedAt: 6000, Data: `{"r":3}`},
		// Two tombstones: the delete is the latest one (version 4).
		"e-dd": {State: "C", ChangeType: "DELETED", ChangeUser: "zed", ChangeUserKind: "CLIENT", ChangeExecutorID: "ops2", ChangeExecutorKind: "CLIENT", TransactionID: "tx-dd2", Deleted: true, CreatedAt: 8000, UpdatedAt: 8500, Data: `{"x":3}`},
	}
	for id, want := range wantEntities {
		if got := m15ReadEntity(t, db, id); got != want {
			t.Errorf("entities %s at version 15:\n got  %+v\n want %+v", id, got, want)
		}
	}

	str := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	wantVersions := map[[2]any]m15VersionCols{
		{"e-live", int64(1)}:  {State: "NEW", Transition: "create", ChangeType: "CREATED", UserID: "alice", ChangeUserKind: "USER", ChangeExecutorID: "svc", ChangeExecutorKind: "CLIENT", TransactionID: "tx-1", CreatedAt: 1000, SubmitTime: 1000, Data: str(`{"a":1}`)},
		{"e-twice", int64(1)}: {State: "NEW", Transition: "create", ChangeType: "CREATED", UserID: "bob", ChangeUserKind: "USER", ChangeExecutorID: "svc", ChangeExecutorKind: "CLIENT", TransactionID: "tx-2", CreatedAt: 2000, SubmitTime: 2000, Data: str(`{"n":1}`)},
		{"e-twice", int64(2)}: {State: "DONE", Transition: "finish", ChangeType: "UPDATED", UserID: "carol", CreatedAt: 2000, SubmitTime: 2500, Data: str(`{"n":2}`)},
		{"e-del", int64(1)}:   {State: "NEW", Transition: "create", ChangeType: "CREATED", UserID: "dave", ChangeUserKind: "USER", ChangeExecutorID: "svc", ChangeExecutorKind: "CLIENT", TransactionID: "tx-3", CreatedAt: 3000, SubmitTime: 3000, Data: str(`{"d":1}`)},
		// Tombstones: attribution from their BLOB, state and creation
		// from the version before them.
		{"e-del", int64(2)}: {State: "NEW", ChangeType: "DELETED", UserID: "erin", ChangeUserKind: "CLIENT", ChangeExecutorID: "ops", ChangeExecutorKind: "CLIENT", TransactionID: "tx-del", CreatedAt: 3000, SubmitTime: 3500},
		// A version-1 tombstone has no version before it: the entities row.
		{"e-cd", int64(1)}: {State: "DRAFT", ChangeType: "DELETED", UserID: "gina", ChangeUserKind: "USER", ChangeExecutorID: "w", ChangeExecutorKind: "CLIENT", TransactionID: "tx-4", CreatedAt: 4000, SubmitTime: 4000},
		{"e-re", int64(1)}: {State: "A", Transition: "create", ChangeType: "CREATED", UserID: "ivan", ChangeUserKind: "USER", TransactionID: "tx-5", CreatedAt: 5000, SubmitTime: 5000, Data: str(`{"r":1}`)},
		// Deleted, then re-created in state B: the tombstone keeps state A,
		// the version before it, not the re-created row's.
		{"e-re", int64(2)}: {State: "A", ChangeType: "DELETED", UserID: "hank", ChangeUserKind: "USER", CreatedAt: 5000, SubmitTime: 5500},
		{"e-re", int64(3)}: {State: "B", Transition: "recreate", ChangeType: "UPDATED", UserID: "judy", ChangeUserKind: "USER", TransactionID: "tx-6", CreatedAt: 5000, SubmitTime: 6000, Data: str(`{"r":3}`)},
		{"e-dd", int64(1)}: {State: "A", Transition: "create", ChangeType: "CREATED", UserID: "kim", ChangeUserKind: "USER", TransactionID: "tx-7", CreatedAt: 7000, SubmitTime: 7000, Data: str(`{"x":1}`)},
		// Each tombstone takes the state and creation date of the live
		// version just before it: the first from version 1, the second from
		// the re-created version 3.
		{"e-dd", int64(2)}: {State: "A", ChangeType: "DELETED", UserID: "yan", ChangeUserKind: "USER", TransactionID: "tx-dd1", CreatedAt: 7000, SubmitTime: 7500},
		{"e-dd", int64(3)}: {State: "C", Transition: "recreate", ChangeType: "CREATED", UserID: "lee", ChangeUserKind: "USER", TransactionID: "tx-8", CreatedAt: 8000, SubmitTime: 8000, Data: str(`{"x":3}`)},
		{"e-dd", int64(4)}: {State: "C", ChangeType: "DELETED", UserID: "zed", ChangeUserKind: "CLIENT", ChangeExecutorID: "ops2", ChangeExecutorKind: "CLIENT", TransactionID: "tx-dd2", CreatedAt: 8000, SubmitTime: 8500},
	}
	if len(wantVersions) != len(seed.versionMeta) {
		t.Fatalf("test covers %d versions, seed wrote %d", len(wantVersions), len(seed.versionMeta))
	}
	for k, want := range wantVersions {
		if got := m15ReadVersion(t, db, k[0].(string), k[1].(int64)); got != want {
			t.Errorf("entity_versions %s/%d at version 15:\n got  %+v\n want %+v", k[0], k[1], got, want)
		}
	}

	for _, view := range []string{"entities_readable", "entity_versions_readable"} {
		if m15HasColumn(t, db, view, "meta") {
			t.Errorf("view %s still has a meta column", view)
		}
		if !m15HasColumn(t, db, view, "state") {
			t.Errorf("view %s has no state column", view)
		}
	}
	// The rebuild recreates every index the two tables had, with the partial
	// ones spelled deleted = 0, and adds the state index; nothing else.
	wantIndexes := map[string]string{
		"idx_entities_model":              "CREATE INDEX idx_entities_model ON entities (tenant_id, model_name, model_version) WHERE deleted = 0",
		"idx_entities_model_id":           "CREATE INDEX idx_entities_model_id ON entities (tenant_id, model_name, model_version, entity_id)",
		"idx_entities_state":              "CREATE INDEX idx_entities_state ON entities (tenant_id, model_name, model_version, state) WHERE deleted = 0",
		"idx_entity_versions_submit_time": "CREATE INDEX idx_entity_versions_submit_time ON entity_versions (tenant_id, entity_id, submit_time)",
		"idx_entity_versions_model":       "CREATE INDEX idx_entity_versions_model ON entity_versions (tenant_id, model_name, model_version)",
	}
	rows, err := db.Query(`SELECT name, sql FROM sqlite_master
		WHERE type = 'index' AND tbl_name IN ('entities', 'entity_versions') AND sql IS NOT NULL`)
	if err != nil {
		t.Fatalf("indexes: %v", err)
	}
	gotIndexes := map[string]string{}
	for rows.Next() {
		var name, text string
		if err := rows.Scan(&name, &text); err != nil {
			t.Fatalf("scan index: %v", err)
		}
		gotIndexes[name] = strings.Join(strings.Fields(text), " ")
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close indexes: %v", err)
	}
	for name, want := range wantIndexes {
		if got, ok := gotIndexes[name]; !ok {
			t.Errorf("index %s missing at version 15", name)
		} else if got != want {
			t.Errorf("index %s = %q, want %q", name, got, want)
		}
	}
	for name := range gotIndexes {
		if _, ok := wantIndexes[name]; !ok {
			t.Errorf("unexpected index %s at version 15", name)
		}
	}
}

// A stored meta BLOB that is NULL is a corrupt row (version-14 readers
// refuse it). Migration 15 refuses to convert it: the data and schema stay
// as they were, and the version is left dirty at 15.
func TestMigration15_RefusesNullMeta(t *testing.T) {
	for _, table := range []string{"entities", "entity_versions"} {
		t.Run(table, func(t *testing.T) {
			db := openMigrationDB(t, "m15-null-"+table+".db")
			migrateTo(t, db, 14)
			m15SeedAt14(t, db)
			key := `entity_id = 'e-live'`
			if table == "entity_versions" {
				key += ` AND version = 1`
			}
			if _, err := db.Exec(`UPDATE ` + table + ` SET meta = NULL WHERE ` + key); err != nil {
				t.Fatalf("corrupt the row: %v", err)
			}

			if err := m15MigrateErr(t, db, 15); err == nil {
				t.Fatal("migration 15 converted a row whose meta is NULL; it must refuse")
			} else if !strings.Contains(err.Error(), "malformed JSON") {
				t.Errorf("migration 15 failed with %v; want the meta check's malformed-JSON refusal", err)
			}

			// golang-migrate records the attempt as dirty, so a node refuses
			// to start on this file until an operator repairs the row and
			// forces version 14 (cyoda help cli migrate).
			if v, dirty := m15Version(t, db); v != 15 || !dirty {
				t.Errorf("schema version after the refusal = %d (dirty %v), want 15 dirty", v, dirty)
			}

			for _, tbl := range []string{"entities", "entity_versions"} {
				if !m15HasColumn(t, db, tbl, "meta") {
					t.Errorf("%s.meta is gone after the refused migration", tbl)
				}
				if m15HasColumn(t, db, tbl, "state") {
					t.Errorf("%s.state exists after the refused migration", tbl)
				}
			}
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE meta IS NULL`).Scan(&n); err != nil || n != 1 {
				t.Errorf("rows with NULL meta = %d (err %v), want the one corrupt row, unchanged", n, err)
			}
			var data string
			if err := db.QueryRow(`SELECT json(data) FROM entities WHERE entity_id = 'e-twice'`).Scan(&data); err != nil || data != `{"n":2}` {
				t.Errorf("e-twice data = %q (err %v), want unchanged", data, err)
			}
			for _, view := range []string{"entities_readable", "entity_versions_readable"} {
				if !m15HasColumn(t, db, view, "meta") {
					t.Errorf("view %s changed by the refused migration", view)
				}
			}
		})
	}
}

// m15Rows renders every row of entities and entity_versions with the bytes of
// its meta and data BLOBs, for comparing the stored data before and after a
// refused migration.
func m15Rows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT 'entities', entity_id, version, deleted, hex(meta), hex(data) FROM entities ORDER BY entity_id`,
		`SELECT 'entity_versions', entity_id, version, change_type, hex(meta), hex(data) FROM entity_versions ORDER BY entity_id, version`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("read rows: %v", err)
		}
		for rows.Next() {
			var table, id, extra, meta, data string
			var version int64
			if err := rows.Scan(&table, &id, &version, &extra, &meta, &data); err != nil {
				t.Fatalf("scan row: %v", err)
			}
			fmt.Fprintf(&b, "%s %s/%d %s meta=%s data=%s\n", table, id, version, extra, meta, data)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("close rows: %v", err)
		}
	}
	return b.String()
}

// A row the copy cannot fill fails migration 15 inside its transaction, after
// the views are dropped and the new tables are written. The transaction stays
// open on the migration's connection; the store closes that connection when a
// migration fails, and SQLite discards it. Reopened, the file holds the
// version-14 tables, indexes, views and rows exactly as before, with the
// version left dirty at 15.
func TestMigration15_RefusesUnfillableRowInsideTheTransaction(t *testing.T) {
	cases := []struct {
		name, corrupt, wantErr string
	}{
		{
			// A live version whose meta has no creation date.
			name:    "live version without creation date",
			corrupt: `UPDATE entity_versions SET meta = jsonb_remove(meta, '$.creation_date') WHERE entity_id = 'e-twice' AND version = 2`,
			wantErr: "NOT NULL constraint failed: entity_versions_new.created_at",
		},
		{
			// A deleted entity with no DELETED version: no delete to record.
			// The copy fails on entities_new, after entity_versions_new is full.
			name:    "deleted entity without a DELETED version",
			corrupt: `DELETE FROM entity_versions WHERE entity_id = 'e-del' AND version = 2`,
			wantErr: "NOT NULL constraint failed: entities_new.",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), fmt.Sprintf("m15-unfillable-%d.db", i))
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
			migrateTo(t, db, 14)
			m15SeedAt14(t, db)
			if _, err := db.Exec(tc.corrupt); err != nil {
				t.Fatalf("corrupt the row: %v", err)
			}
			wantSchema, wantRows := m15Schema(t, db), m15Rows(t, db)

			if err := m15MigrateErr(t, db, 15); err == nil {
				t.Fatal("migration 15 converted a row the copy cannot fill; it must refuse")
			} else if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("migration 15 failed with %v; want %q from the copy", err, tc.wantErr)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close after the refusal: %v", err)
			}

			db = open()
			if v, dirty := m15Version(t, db); v != 15 || !dirty {
				t.Errorf("schema version after the refusal = %d (dirty %v), want 15 dirty", v, dirty)
			}
			if got := m15Schema(t, db); got != wantSchema {
				t.Errorf("schema after the refused migration differs from version 14:\n got\n%s\n want\n%s", got, wantSchema)
			}
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('entities_new', 'entity_versions_new')`).Scan(&n); err != nil || n != 0 {
				t.Errorf("new tables left behind = %d (err %v), want none", n, err)
			}
			if got := m15Rows(t, db); got != wantRows {
				t.Errorf("rows after the refused migration differ:\n got\n%s\n want\n%s", got, wantRows)
			}
		})
	}
}

// The down migration restores the version-14 layout: the meta BLOB holds the
// metadata again, the columns and the state index are gone, the views show
// the BLOB.
func TestMigration15_DownRestoresLayout(t *testing.T) {
	db := openMigrationDB(t, "m15-down.db")
	migrateTo(t, db, 14)
	seed := m15SeedAt14(t, db)
	migrateTo(t, db, 15)
	migrateTo(t, db, 14)

	// The whole version-14 schema of both tables comes back: columns in
	// order with their types, constraints and defaults, the table options,
	// every index and both views.
	fresh := openMigrationDB(t, "m15-fresh14.db")
	migrateTo(t, fresh, 14)
	if got, want := m15Schema(t, db), m15Schema(t, fresh); got != want {
		t.Errorf("schema after down differs from a fresh version 14:\n got\n%s\n want\n%s", got, want)
	}

	for _, name := range m15NewEntityColumns {
		if m15HasColumn(t, db, "entities", name) {
			t.Errorf("entities.%s still exists after down", name)
		}
	}
	for _, name := range m15NewVersionColumns {
		if m15HasColumn(t, db, "entity_versions", name) {
			t.Errorf("entity_versions.%s still exists after down", name)
		}
	}
	for _, view := range []string{"entities_readable", "entity_versions_readable"} {
		if !m15HasColumn(t, db, view, "meta") {
			t.Errorf("view %s has no meta column after down", view)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_entities_state'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("idx_entities_state present after down (n=%d, err=%v)", n, err)
	}

	readMeta := func(query string, args ...any) m15Meta {
		t.Helper()
		var raw sql.NullString
		if err := db.QueryRow(query, args...).Scan(&raw); err != nil {
			t.Fatalf("read meta: %v", err)
		}
		if !raw.Valid {
			t.Fatalf("meta is NULL after down: %s %v", query, args)
		}
		var m m15Meta
		if err := json.Unmarshal([]byte(raw.String), &m); err != nil {
			t.Fatalf("decode meta %s: %v", raw.String, err)
		}
		return m
	}
	// Every live row's BLOB is the one version 14 wrote. A deleted entities
	// row now records its delete, which version 14 did not keep.
	for id, want := range seed.entityMeta {
		got := readMeta(`SELECT json(meta) FROM entities WHERE entity_id = ?`, id)
		if seed.deleted[id] {
			if got.ChangeType != "DELETED" || got.State != want.State || got.ID != id {
				t.Errorf("deleted entities %s meta after down = %+v", id, got)
			}
			continue
		}
		if got != want {
			t.Errorf("entities %s meta after down:\n got  %+v\n want %+v", id, got, want)
		}
	}
	for k, want := range seed.versionMeta {
		got := readMeta(`SELECT json(meta) FROM entity_versions WHERE entity_id = ? AND version = ?`, k[0], k[1])
		if got != want {
			t.Errorf("entity_versions %s/%d meta after down:\n got  %+v\n want %+v", k[0], k[1], got, want)
		}
	}
	for id, want := range seed.entityData {
		var got string
		if err := db.QueryRow(`SELECT json(data) FROM entities WHERE entity_id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("entities %s data after down = %q (err %v), want %q", id, got, err, want)
		}
	}
	for k, want := range seed.versionData {
		var got sql.NullString
		if err := db.QueryRow(`SELECT json(data) FROM entity_versions WHERE entity_id = ? AND version = ?`, k[0], k[1]).Scan(&got); err != nil || got != want {
			t.Errorf("entity_versions %s/%d data after down = %v (err %v), want %v", k[0], k[1], got, err, want)
		}
	}
}
