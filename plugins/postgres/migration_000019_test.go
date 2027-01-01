package postgres_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// Migration 19 moves entity metadata out of the document's "_meta" block into
// columns on entities and entity_versions. These tests seed rows in the layout
// version 18 writes and check the conversion, the refusal of a row it cannot
// convert, and the down migration.

// metaColumnNames are the metadata columns migration 19 adds, in the order the
// tests read them. entity_versions already had transaction_id.
var metaColumnNames = []string{
	"state", "transition", "change_type", "change_user", "change_user_kind",
	"change_executor_id", "change_executor_kind", "transaction_id",
}

// m19Row is one seeded row: its key, the document as version 18 stores it, and
// the metadata columns migration 19 must derive from it.
type m19Row struct {
	table   string // "entities" or "entity_versions"
	id      string
	version int64
	deleted bool   // entities.deleted; for a version, _meta.deleted
	doc     string // the version-18 document
	// wantCols holds the expected column values, keyed by column name.
	wantCols map[string]string
	// wantDoc is the document after migration 19; "" means NULL.
	wantDoc string
}

const m19Tenant = "t-m19"

// m19Meta renders a version-18 "_meta" block. omit names keys the block leaves
// out, as a version-18 writer did for empty attribution fields.
func m19Meta(id string, version int64, state, changeType, user, userKind, execID, execKind, txID, transition string, deleted bool, omit ...string) string {
	m := map[string]any{
		"id": id, "tenant_id": m19Tenant, "model_name": "m", "model_version": "1",
		"version": version, "state": state, "change_type": changeType,
		"change_user": user, "change_user_kind": userKind,
		"change_executor_id": execID, "change_executor_kind": execKind,
		"transaction_id": txID, "transition": transition, "deleted": deleted,
	}
	for _, k := range omit {
		delete(m, k)
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func cols(state, transition, changeType, user, userKind, execID, execKind, txID string) map[string]string {
	return map[string]string{
		"state": state, "transition": transition, "change_type": changeType,
		"change_user": user, "change_user_kind": userKind,
		"change_executor_id": execID, "change_executor_kind": execKind,
		"transaction_id": txID,
	}
}

// m19Seed is the version-18 data set: a live entity with two versions, the
// first written before attribution kinds existed; an entity with an empty
// payload; a deleted entity whose tombstone document, as version 18 writes it,
// still holds the data of the version before it; and a deleted entity whose
// tombstone block says deleted:true under another change_type and, as a
// v0.9.x delete wrote it, keeps the previous version's transition. "deleted"
// (the entities column, or the version's _meta.deleted) is what marks a
// version-18 tombstone, so the conversion takes it over change_type on both
// tables, and a tombstone records no transition.
func m19Seed() []m19Row {
	liveV1Meta := m19Meta("e-live", 1, "NEW", "CREATED", "alice", "", "", "", "tx-1", "create", false,
		"change_user_kind", "change_executor_id", "change_executor_kind")
	liveV2Meta := m19Meta("e-live", 2, "OPEN", "UPDATED", "bob", "USER", "svc", "CLIENT", "tx-2", "open", false)
	emptyMeta := m19Meta("e-empty", 1, "NEW", "CREATED", "carol", "USER", "svc", "CLIENT", "tx-3", "create", false)
	delV1Meta := m19Meta("e-del", 1, "NEW", "CREATED", "dave", "USER", "svc", "CLIENT", "tx-4", "create", false)
	delV2Meta := m19Meta("e-del", 2, "NEW", "DELETED", "erin", "USER", "svc2", "CLIENT", "tx-5", "", true)
	oddDelMeta := m19Meta("e-odd-del", 1, "NEW", "UPDATED", "fay", "USER", "svc3", "CLIENT", "tx-6", "open", true)

	return []m19Row{
		{table: "entities", id: "e-live", version: 2, doc: `{"a":1,"n":{"x":[1,2]},"_meta":` + liveV2Meta + `}`,
			wantCols: cols("OPEN", "open", "UPDATED", "bob", "USER", "svc", "CLIENT", "tx-2"),
			wantDoc:  `{"a":1,"n":{"x":[1,2]}}`},
		{table: "entity_versions", id: "e-live", version: 1, doc: `{"a":0,"_meta":` + liveV1Meta + `}`,
			wantCols: cols("NEW", "create", "CREATED", "alice", "", "", "", "tx-1"),
			wantDoc:  `{"a":0}`},
		{table: "entity_versions", id: "e-live", version: 2, doc: `{"a":1,"n":{"x":[1,2]},"_meta":` + liveV2Meta + `}`,
			wantCols: cols("OPEN", "open", "UPDATED", "bob", "USER", "svc", "CLIENT", "tx-2"),
			wantDoc:  `{"a":1,"n":{"x":[1,2]}}`},

		{table: "entities", id: "e-empty", version: 1, doc: `{"_meta":` + emptyMeta + `}`,
			wantCols: cols("NEW", "create", "CREATED", "carol", "USER", "svc", "CLIENT", "tx-3"),
			wantDoc:  `{}`},
		{table: "entity_versions", id: "e-empty", version: 1, doc: `{"_meta":` + emptyMeta + `}`,
			wantCols: cols("NEW", "create", "CREATED", "carol", "USER", "svc", "CLIENT", "tx-3"),
			wantDoc:  `{}`},

		{table: "entities", id: "e-del", version: 2, deleted: true, doc: `{"b":2,"_meta":` + delV2Meta + `}`,
			wantCols: cols("NEW", "", "DELETED", "erin", "USER", "svc2", "CLIENT", "tx-5"),
			wantDoc:  `{"b":2}`},
		{table: "entity_versions", id: "e-del", version: 1, doc: `{"b":2,"_meta":` + delV1Meta + `}`,
			wantCols: cols("NEW", "create", "CREATED", "dave", "USER", "svc", "CLIENT", "tx-4"),
			wantDoc:  `{"b":2}`},
		{table: "entity_versions", id: "e-del", version: 2, deleted: true, doc: `{"b":2,"_meta":` + delV2Meta + `}`,
			wantCols: cols("NEW", "", "DELETED", "erin", "USER", "svc2", "CLIENT", "tx-5"),
			wantDoc:  ""},

		{table: "entities", id: "e-odd-del", version: 1, deleted: true, doc: `{"c":3,"_meta":` + oddDelMeta + `}`,
			wantCols: cols("NEW", "", "DELETED", "fay", "USER", "svc3", "CLIENT", "tx-6"),
			wantDoc:  `{"c":3}`},
		{table: "entity_versions", id: "e-odd-del", version: 1, deleted: true, doc: `{"c":3,"_meta":` + oddDelMeta + `}`,
			wantCols: cols("NEW", "", "DELETED", "fay", "USER", "svc3", "CLIENT", "tx-6"),
			wantDoc:  ""},
	}
}

// seedM19 writes rows in the version-18 layout. entities rows go first: every
// version needs its entities row.
func seedM19(t *testing.T, pool *pgxpool.Pool, rows []m19Row) {
	t.Helper()
	ctx := context.Background()
	for _, r := range rows {
		var err error
		if r.table == "entities" {
			_, err = pool.Exec(ctx,
				`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc, creation_date, last_modified)
				 VALUES ($1, $2, 'm', '1', $3, $4, $5::jsonb, '2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z')`,
				m19Tenant, r.id, r.version, r.deleted, r.doc)
		}
		if err != nil {
			t.Fatalf("seed entities %s: %v", r.id, err)
		}
	}
	for _, r := range rows {
		if r.table != "entity_versions" {
			continue
		}
		var meta struct {
			TransactionID string `json:"transaction_id"`
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.doc), &doc); err != nil {
			t.Fatalf("seed doc: %v", err)
		}
		if err := json.Unmarshal(doc["_meta"], &meta); err != nil {
			t.Fatalf("seed _meta: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, valid_time, transaction_time, transaction_id, creation_date, doc)
			 VALUES ($1, $2, 'm', '1', $3, '2026-01-02T00:00:00Z', '2026-01-02T00:00:00Z', $4, '2026-01-01T00:00:00Z', $5::jsonb)`,
			m19Tenant, r.id, r.version, meta.TransactionID, r.doc); err != nil {
			t.Fatalf("seed entity_versions %s v%d: %v", r.id, r.version, err)
		}
	}
}

// m19Key is the WHERE clause and arguments that address r's row.
func m19Key(r m19Row) (string, []any) {
	if r.table == "entities" {
		return ` WHERE tenant_id = $1 AND entity_id = $2`, []any{m19Tenant, r.id}
	}
	return ` WHERE tenant_id = $1 AND entity_id = $2 AND version = $3`, []any{m19Tenant, r.id, r.version}
}

// readDoc returns r's stored document as text, and false when it is NULL.
func readDoc(t *testing.T, pool *pgxpool.Pool, r m19Row) (string, bool) {
	t.Helper()
	where, args := m19Key(r)
	var doc *string
	if err := pool.QueryRow(context.Background(), `SELECT doc::text FROM `+r.table+where, args...).Scan(&doc); err != nil {
		t.Fatalf("read %s %s v%d doc: %v", r.table, r.id, r.version, err)
	}
	if doc == nil {
		return "", false
	}
	return *doc, true
}

// stateIndexDef returns entities_state_idx's definition, or "" when there is
// no such index.
func stateIndexDef(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var def string
	err := pool.QueryRow(context.Background(),
		`SELECT coalesce((SELECT indexdef FROM pg_indexes
		                   WHERE schemaname = current_schema() AND indexname = 'entities_state_idx'), '')`).Scan(&def)
	if err != nil {
		t.Fatalf("read entities_state_idx: %v", err)
	}
	return def
}

func migrateM19DB(t *testing.T, to uint) *pgxpool.Pool {
	t.Helper()
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.MigrateToVersionForTest(pool, to); err != nil {
		t.Fatalf("migrate to %d: %v", to, err)
	}
	return pool
}

func TestMigration000019_ConvertsExistingRows(t *testing.T) {
	pool := migrateM19DB(t, 18)
	rows := m19Seed()
	seedM19(t, pool, rows)

	if err := postgres.MigrateToVersionForTest(pool, 19); err != nil {
		t.Fatalf("migrate to 19: %v", err)
	}

	ctx := context.Background()
	for _, r := range rows {
		where, args := m19Key(r)
		got := make([]string, len(metaColumnNames))
		dest := make([]any, len(got))
		for i := range got {
			dest[i] = &got[i]
		}
		if err := pool.QueryRow(ctx, `SELECT `+strings.Join(metaColumnNames, ", ")+` FROM `+r.table+where, args...).Scan(dest...); err != nil {
			t.Fatalf("read %s %s v%d columns: %v", r.table, r.id, r.version, err)
		}
		for i, c := range metaColumnNames {
			if got[i] != r.wantCols[c] {
				t.Errorf("%s %s v%d: %s = %q, want %q", r.table, r.id, r.version, c, got[i], r.wantCols[c])
			}
		}

		doc, present := readDoc(t, pool, r)
		switch {
		case r.wantDoc == "" && present:
			t.Errorf("%s %s v%d: doc = %s, want NULL (a deleted version has no data)", r.table, r.id, r.version, doc)
		case r.wantDoc != "" && !present:
			t.Errorf("%s %s v%d: doc is NULL, want %s", r.table, r.id, r.version, r.wantDoc)
		case r.wantDoc != "" && !jsonEqual(json.RawMessage(doc), json.RawMessage(r.wantDoc)):
			t.Errorf("%s %s v%d: doc = %s, want %s", r.table, r.id, r.version, doc, r.wantDoc)
		}
	}

	for _, table := range []string{"entities", "entity_versions"} {
		for _, c := range metaColumnNames {
			if table == "entity_versions" && c == "transaction_id" {
				continue // not new: added by 000012, with its own default
			}
			exists, def := columnDefault(t, pool, table, c)
			if !exists {
				t.Errorf("%s.%s does not exist", table, c)
				continue
			}
			if def != "" {
				t.Errorf("%s.%s has default %q, want none: every writer names every column", table, c, def)
			}
			if columnNullable(t, pool, table, c) {
				t.Errorf("%s.%s admits NULL", table, c)
			}
		}
	}
	if !columnNullable(t, pool, "entity_versions", "doc") {
		t.Error("entity_versions.doc is NOT NULL; a deleted version stores NULL")
	}

	def := stateIndexDef(t, pool)
	if strings.Contains(def, "doc") || !strings.Contains(def, "(tenant_id, model_name, model_version, state)") ||
		!strings.Contains(def, "WHERE (NOT deleted)") {
		t.Errorf("entities_state_idx = %q, want (tenant_id, model_name, model_version, state) WHERE NOT deleted", def)
	}
}

// TestMigration000019_RefusesDocWithoutMeta covers the guard's four arms: a
// document with no "_meta" key and one whose "_meta" is not an object, in
// entities and in entity_versions. The message counts the bad rows per table,
// so each case proves the arm for its own table fired.
func TestMigration000019_RefusesDocWithoutMeta(t *testing.T) {
	validDoc := `{"a":0,"_meta":` + m19Meta("e-corrupt", 1, "NEW", "CREATED", "u", "USER", "x", "CLIENT", "tx-1", "create", false) + `}`
	cases := []struct {
		name       string
		entityDoc  string
		versionDoc string // "" seeds no version row
		wantCounts string
	}{
		{"entities without _meta", `{"a": 1}`, "", "1 entities row(s) and 0 entity_versions row(s)"},
		{"entities with a non-object _meta", `{"a": 1, "_meta": "x"}`, "", "1 entities row(s) and 0 entity_versions row(s)"},
		{"entity_versions without _meta", validDoc, `{"a": 1}`, "0 entities row(s) and 1 entity_versions row(s)"},
		{"entity_versions with a non-object _meta", validDoc, `{"a": 1, "_meta": [1]}`, "0 entities row(s) and 1 entity_versions row(s)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := migrateM19DB(t, 18)
			ctx := context.Background()
			if _, err := pool.Exec(ctx,
				`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc, creation_date, last_modified)
				 VALUES ($1, 'e-corrupt', 'm', '1', 1, false, $2::jsonb, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
				m19Tenant, tc.entityDoc); err != nil {
				t.Fatalf("seed entities: %v", err)
			}
			if tc.versionDoc != "" {
				if _, err := pool.Exec(ctx,
					`INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, valid_time, transaction_time, transaction_id, creation_date, doc)
					 VALUES ($1, 'e-corrupt', 'm', '1', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'tx-1', '2026-01-01T00:00:00Z', $2::jsonb)`,
					m19Tenant, tc.versionDoc); err != nil {
					t.Fatalf("seed entity_versions: %v", err)
				}
			}

			err := postgres.MigrateToVersionForTest(pool, 19)
			if err == nil {
				t.Fatal("migration 19 converted a document with no _meta object; it must refuse")
			}
			// The refusal names the defect and the table, so it is the
			// migration's own check for this table that fired.
			if !strings.Contains(err.Error(), "without a _meta block") || !strings.Contains(err.Error(), tc.wantCounts) {
				t.Errorf("migration 19 failed with %v; want its refusal naming %s", err, tc.wantCounts)
			}

			// golang-migrate marks the version dirty before it runs the file,
			// and the refusal leaves it so: the next boot refuses until an
			// operator repairs the row and resets the version to 18.
			var version int64
			var dirty bool
			if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
				t.Fatalf("read schema_migrations: %v", err)
			}
			if version != 19 || !dirty {
				t.Errorf("schema_migrations = (%d, dirty=%v) after the refused migration, want (19, dirty=true)", version, dirty)
			}

			// The migration ran as one transaction: nothing it did remains.
			if exists, _ := columnDefault(t, pool, "entities", "state"); exists {
				t.Error("entities.state exists after the refused migration; the conversion was not rolled back")
			}
			if exists, _ := columnDefault(t, pool, "entity_versions", "state"); exists {
				t.Error("entity_versions.state exists after the refused migration; the conversion was not rolled back")
			}
			check := func(table, want string) {
				var got string
				if err := pool.QueryRow(ctx, `SELECT doc::text FROM `+table+` WHERE entity_id = 'e-corrupt'`).Scan(&got); err != nil {
					t.Fatalf("read %s row: %v", table, err)
				}
				if !jsonEqual(json.RawMessage(got), json.RawMessage(want)) {
					t.Errorf("%s.doc = %s after the refused migration, want %s", table, got, want)
				}
			}
			check("entities", tc.entityDoc)
			if tc.versionDoc != "" {
				check("entity_versions", tc.versionDoc)
			}
			if def := stateIndexDef(t, pool); !strings.Contains(def, "_meta") {
				t.Errorf("entities_state_idx = %q after the refused migration, want the version-18 expression index", def)
			}
		})
	}
}

func TestMigration000019_DownRefusesUserMeta(t *testing.T) {
	pool := migrateM19DB(t, 19)
	ctx := context.Background()
	const doc = `{"_meta": {"state": "mine"}, "a": 1}`
	if _, err := pool.Exec(ctx,
		`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc, creation_date, last_modified,
		                       state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id)
		 VALUES ($1, 'e-user-meta', 'm', '1', 1, false, $2::jsonb, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z',
		         'NEW', 'create', 'CREATED', 'u', 'USER', 'x', 'CLIENT', 'tx-1')`,
		m19Tenant, doc); err != nil {
		t.Fatalf("seed: %v", err)
	}

	err := postgres.MigrateToVersionForTest(pool, 18)
	if err == nil {
		t.Fatal("down migration 19 merged metadata into a document with its own _meta field; it must refuse")
	}
	if !strings.Contains(err.Error(), "top-level _meta field") {
		t.Errorf("down migration 19 failed with %v; want its refusal of a document with a top-level _meta field", err)
	}

	// golang-migrate marks the target version dirty before it runs the down
	// file, and the refusal leaves it so.
	var version int64
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if version != 18 || !dirty {
		t.Errorf("schema_migrations = (%d, dirty=%v) after the refused down migration, want (18, dirty=true)", version, dirty)
	}

	if exists, _ := columnDefault(t, pool, "entities", "state"); !exists {
		t.Error("entities.state is gone after the refused down migration; it was not rolled back")
	}
	var got string
	if err := pool.QueryRow(ctx, `SELECT doc::text FROM entities WHERE entity_id = 'e-user-meta'`).Scan(&got); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if !jsonEqual(json.RawMessage(got), json.RawMessage(doc)) {
		t.Errorf("doc = %s after the refused down migration, want %s", got, doc)
	}
}

func TestMigration000019_DownRestoresLayout(t *testing.T) {
	pool := migrateM19DB(t, 18)
	rows := m19Seed()
	seedM19(t, pool, rows)
	if err := postgres.MigrateToVersionForTest(pool, 19); err != nil {
		t.Fatalf("migrate to 19: %v", err)
	}
	if err := postgres.MigrateToVersionForTest(pool, 18); err != nil {
		t.Fatalf("migrate down to 18: %v", err)
	}

	for _, r := range rows {
		got, present := readDoc(t, pool, r)
		if !present {
			t.Errorf("%s %s v%d: doc is NULL after the down migration", r.table, r.id, r.version)
			continue
		}
		// A deleted row's metadata comes back with change_type DELETED and no
		// transition, the values the conversion gave it.
		var seedDoc map[string]json.RawMessage
		var seedMeta map[string]any
		if err := json.Unmarshal([]byte(r.doc), &seedDoc); err != nil {
			t.Fatalf("seed doc: %v", err)
		}
		if err := json.Unmarshal(seedDoc["_meta"], &seedMeta); err != nil {
			t.Fatalf("seed _meta: %v", err)
		}
		if r.deleted {
			seedMeta["change_type"] = "DELETED"
			seedMeta["transition"] = ""
		}
		wantMeta, err := json.Marshal(seedMeta)
		if err != nil {
			t.Fatalf("marshal _meta: %v", err)
		}
		if r.wantDoc == "" {
			// A deleted version's data is not kept by migration 19; only its
			// metadata comes back.
			var gotDoc map[string]json.RawMessage
			if err := json.Unmarshal([]byte(got), &gotDoc); err != nil {
				t.Fatalf("read doc: %v", err)
			}
			if !jsonEqual(gotDoc["_meta"], wantMeta) {
				t.Errorf("%s %s v%d: _meta = %s, want %s", r.table, r.id, r.version, gotDoc["_meta"], wantMeta)
			}
			continue
		}
		seedDoc["_meta"] = wantMeta
		want, err := json.Marshal(seedDoc)
		if err != nil {
			t.Fatalf("marshal doc: %v", err)
		}
		if !jsonEqual(json.RawMessage(got), json.RawMessage(want)) {
			t.Errorf("%s %s v%d: doc = %s, want %s", r.table, r.id, r.version, got, want)
		}
	}

	if exists, _ := columnDefault(t, pool, "entities", "state"); exists {
		t.Error("entities.state still exists after the down migration")
	}
	if columnNullable(t, pool, "entity_versions", "doc") {
		t.Error("entity_versions.doc admits NULL after the down migration")
	}
	if def := stateIndexDef(t, pool); !strings.Contains(def, "_meta") {
		t.Errorf("entities_state_idx = %q after the down migration, want the version-18 expression index", def)
	}
}
