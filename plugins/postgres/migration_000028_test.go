package postgres_test

import (
	"cmp"
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// Migration 28 checks that the stored version history can answer a read at an
// instant, and indexes entities by change date. These tests seed rows in the
// layout version 27 writes.

const m28Tenant = "t-m28"

// m28Version is one entity_versions row; at is its valid_time in hours after
// m28Base.
type m28Version struct {
	version int64
	at      int
	deleted bool
}

// m28Entity is one entities row and its versions. created and modified are its
// creation_date and last_modified, in hours after m28Base.
type m28Entity struct {
	id                string
	tenant            string // m28Tenant when empty
	version           int64
	deleted           bool
	created, modified int
	versions          []m28Version
}

var m28Base = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func m28At(hours int) time.Time { return m28Base.Add(time.Duration(hours) * time.Hour) }

// m28Sound is an entity with versions 1, 2 (a deletion) and 3.
func m28Sound(id string) m28Entity {
	return m28Entity{id: id, version: 3, created: 1, modified: 3, versions: []m28Version{
		{version: 1, at: 1}, {version: 2, at: 2, deleted: true}, {version: 3, at: 3},
	}}
}

// m28SoundDeleted is a soft-deleted entity: its last_modified is its deletion
// version's valid_time.
func m28SoundDeleted(id string) m28Entity {
	return m28Entity{id: id, version: 2, deleted: true, created: 1, modified: 2, versions: []m28Version{
		{version: 1, at: 1}, {version: 2, at: 2, deleted: true},
	}}
}

func seedM28(t *testing.T, pool *pgxpool.Pool, entities ...m28Entity) {
	t.Helper()
	ctx := context.Background()
	changeType := func(version int64, deleted bool) string {
		switch {
		case deleted:
			return "DELETED"
		case version == 1:
			return "CREATED"
		}
		return "UPDATED"
	}
	for _, e := range entities {
		tenant := cmp.Or(e.tenant, m28Tenant)
		if _, err := pool.Exec(ctx,
			`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc, creation_date, last_modified,
			                       state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id)
			 VALUES ($1, $2, 'm', '1', $3, $4, '{}', $5, $6, 'NEW', '', $7, 'u', 'USER', 'x', 'CLIENT', 'tx')`,
			tenant, e.id, e.version, e.deleted, m28At(e.created), m28At(e.modified),
			changeType(e.version, e.deleted)); err != nil {
			t.Fatalf("seed entities %s: %v", e.id, err)
		}
		for _, v := range e.versions {
			if _, err := pool.Exec(ctx,
				`INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, valid_time, transaction_time, wall_clock_time,
				                              transaction_id, creation_date, doc,
				                              state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind)
				 VALUES ($1, $2, 'm', '1', $3, $4, $4, $4, 'tx', $5, CASE WHEN $6 THEN NULL ELSE '{}'::jsonb END,
				         'NEW', '', $7, 'u', 'USER', 'x', 'CLIENT')`,
				tenant, e.id, v.version, m28At(v.at), m28At(e.created), v.deleted,
				changeType(v.version, v.deleted)); err != nil {
				t.Fatalf("seed entity_versions %s v%d: %v", e.id, v.version, err)
			}
		}
	}
}

func migrateM28DB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.MigrateToVersionForTest(pool, 27); err != nil {
		t.Fatalf("migrate to 27: %v", err)
	}
	return pool
}

// m28IndexDef returns the definition of the index name, or "" when there is no
// such index.
func m28IndexDef(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var def string
	if err := pool.QueryRow(context.Background(),
		`SELECT coalesce(pg_get_indexdef(to_regclass($1)), '')`, name).Scan(&def); err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return def
}

// m28Rows renders every seeded row, to compare the tables before and after.
func m28Rows(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT 'e ' || to_jsonb(e)::text FROM entities e
		 UNION ALL SELECT 'v ' || to_jsonb(v)::text FROM entity_versions v
		 ORDER BY 1`)
	if err != nil {
		t.Fatalf("read rows: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan row: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read rows: %v", err)
	}
	return out
}

func TestMigration000028_CreatesIndex(t *testing.T) {
	pool := migrateM28DB(t)
	if err := postgres.MigrateToVersionForTest(pool, 28); err != nil {
		t.Fatalf("migrate to 28: %v", err)
	}
	const cols = "(model_name, model_version, tenant_id, last_modified, creation_date)"
	if def := m28IndexDef(t, pool, "idx_entities_model_modified"); !strings.Contains(def, cols) {
		t.Errorf("idx_entities_model_modified = %q, want %s", def, cols)
	}
	if err := postgres.MigrateToVersionForTest(pool, 27); err != nil {
		t.Fatalf("migrate down to 27: %v", err)
	}
	if def := m28IndexDef(t, pool, "idx_entities_model_modified"); def != "" {
		t.Errorf("idx_entities_model_modified = %q after the down migration, want none", def)
	}
}

// TestMigration000028_IDIndexLeadsWithTheModel: the index a page walks in id
// order leads with the model, not with the tenant, and still covers deleted
// entities. The down migration restores its definition.
func TestMigration000028_IDIndexLeadsWithTheModel(t *testing.T) {
	const index = "idx_entities_model_entity_id"
	pool := migrateM28DB(t)
	before := m28IndexDef(t, pool, index)
	if err := postgres.MigrateToVersionForTest(pool, 28); err != nil {
		t.Fatalf("migrate to 28: %v", err)
	}
	const cols = `(model_name, model_version, tenant_id, entity_id COLLATE "C")`
	if def := m28IndexDef(t, pool, index); !strings.HasSuffix(def, cols) {
		t.Errorf("%s = %q, want %s and no WHERE", index, def, cols)
	}
	if err := postgres.MigrateToVersionForTest(pool, 27); err != nil {
		t.Fatalf("migrate down to 27: %v", err)
	}
	if def := m28IndexDef(t, pool, index); def == "" || def != before {
		t.Errorf("%s = %q after the down migration, want %q", index, def, before)
	}
}

func TestMigration000028_AcceptsSoundHistory(t *testing.T) {
	pool := migrateM28DB(t)
	seedM28(t, pool, m28Sound("e-sound"), m28SoundDeleted("e-deleted"))
	if err := postgres.MigrateToVersionForTest(pool, 28); err != nil {
		t.Fatalf("migrate to 28: %v", err)
	}
}

// Each history is sound on its own; taken together, the versions of the shared
// id would repeat numbers and run back in time.
func TestMigration000028_AcceptsOneIDInTwoTenants(t *testing.T) {
	pool := migrateM28DB(t)
	other := m28Entity{id: "e-shared", tenant: "t-m28-other", version: 2, created: 5, modified: 6,
		versions: []m28Version{{version: 1, at: 5}, {version: 2, at: 6}}}
	seedM28(t, pool, m28Sound("e-shared"), other)
	if err := postgres.MigrateToVersionForTest(pool, 28); err != nil {
		t.Fatalf("migrate to 28: %v", err)
	}
}

func TestMigration000028_RefusesBrokenHistory(t *testing.T) {
	broken := func(version int64, created, modified int, versions ...m28Version) m28Entity {
		return m28Entity{id: "e-broken", version: version, created: created, modified: modified, versions: versions}
	}
	deletedOffDate := m28SoundDeleted("e-broken")
	deletedOffDate.modified = 1
	cases := []struct {
		name   string
		entity m28Entity
	}{
		{"version missing", broken(3, 1, 3, m28Version{version: 1, at: 1}, m28Version{version: 3, at: 3})},
		{"first version missing", broken(2, 2, 2, m28Version{version: 2, at: 2})},
		{"equal instants", broken(2, 1, 1, m28Version{version: 1, at: 1}, m28Version{version: 2, at: 1})},
		{"decreasing instants", broken(3, 2, 3,
			m28Version{version: 1, at: 2}, m28Version{version: 2, at: 1}, m28Version{version: 3, at: 3})},
		{"last_modified differs from the current version", broken(2, 1, 3,
			m28Version{version: 1, at: 1}, m28Version{version: 2, at: 2})},
		{"deleted entity's last_modified differs from its deletion", deletedOffDate},
		{"creation_date differs from version 1", broken(2, 2, 2,
			m28Version{version: 1, at: 1}, m28Version{version: 2, at: 2})},
		{"current version has no row", broken(3, 1, 2,
			m28Version{version: 1, at: 1}, m28Version{version: 2, at: 2})},
		{"a version above the current one", broken(1, 1, 2,
			m28Version{version: 1, at: 1}, m28Version{version: 2, at: 2})},
		{"no version rows", broken(1, 1, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := migrateM28DB(t)
			seedM28(t, pool, m28Sound("e-sound"), tc.entity)
			before := m28Rows(t, pool)

			err := postgres.MigrateToVersionForTest(pool, 28)
			// The error also quotes the file, which holds the message's
			// template; only the raised message carries the count.
			const refusal = "1 entities hold history from before v0.9.0: " +
				"this database cannot answer a read at an instant and must be created anew"
			if err == nil || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("migrate = %v, want the refusal naming one entity", err)
			}
			if def := m28IndexDef(t, pool, "idx_entities_model_modified"); def != "" {
				t.Errorf("idx_entities_model_modified = %q after the refused migration, want none", def)
			}
			if after := m28Rows(t, pool); !reflect.DeepEqual(after, before) {
				t.Errorf("rows after the refused migration = %v, want %v", after, before)
			}
		})
	}
}
