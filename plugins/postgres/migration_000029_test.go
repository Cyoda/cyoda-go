package postgres_test

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// Migration 29 creates entity_periods in the "with" mode and nothing in the
// "without" mode.

const m29File = "migrations/000029_entity_periods.up.sql"

// m29Objects names the objects of the "with" mode that exist, sorted, and the
// recorded schema version.
func m29Objects(t *testing.T, pool *pgxpool.Pool) (objects []string, version int) {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT 'table' WHERE to_regclass('entity_periods') IS NOT NULL
		UNION ALL SELECT 'index' WHERE to_regclass('idx_entity_periods_model_period') IS NOT NULL
		UNION ALL SELECT 'function' WHERE to_regprocedure('cyoda_model_key(text, text, text)') IS NOT NULL
		UNION ALL SELECT 'policy' FROM pg_policies WHERE tablename = 'entity_periods'
		                    AND qual LIKE '%tenant_id = current_setting(''app.current_tenant''%'
		UNION ALL SELECT 'row security' FROM pg_class WHERE relname = 'entity_periods' AND relrowsecurity
		UNION ALL SELECT 'extension' FROM pg_extension WHERE extname = 'btree_gist'
		ORDER BY 1`)
	if err != nil {
		t.Fatalf("read objects: %v", err)
	}
	objects, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read objects: %v", err)
	}
	var dirty bool
	if err := pool.QueryRow(context.Background(), `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
		t.Fatalf("read the schema version: %v", err)
	}
	if dirty {
		t.Errorf("schema version %d is dirty", version)
	}
	return objects, version
}

// Up on a fresh database, then one step down.
func TestMigratePeriods_FreshDatabase(t *testing.T) {
	for _, tc := range []struct {
		name     string
		migrate  func(*pgxpool.Pool) error
		up, down []string
	}{
		{"with", postgres.Migrate,
			[]string{"extension", "function", "index", "policy", "row security", "table"}, []string{"extension"}},
		{"without", postgres.MigrateWithoutPeriodsForTest, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newCTPool(t, freshCTDatabase(t), 4, nil)
			if err := tc.migrate(pool); err != nil {
				t.Fatalf("migrate: %v", err)
			}
			if got, version := m29Objects(t, pool); !slices.Equal(got, tc.up) || version != 29 {
				t.Errorf("after the migration: %v at version %d, want %v at 29", got, version, tc.up)
			}
			if err := postgres.MigrateToVersionForTest(pool, 28); err != nil {
				t.Fatalf("migrate down to 28: %v", err)
			}
			if got, version := m29Objects(t, pool); !slices.Equal(got, tc.down) || version != 28 {
				t.Errorf("after the down migration: %v at version %d, want %v at 28", got, version, tc.down)
			}
		})
	}
}

// m29Version is one entity_versions row, as far as a period row depends on it.
type m29Version struct {
	tenant, id, model, modelVersion, state, changeType string
	version                                            int64
	at                                                 time.Time
}

// periodRow spells the entity_periods row of v, replaced at end.
func (v m29Version) periodRow(end time.Time) string {
	return m29Row(v.tenant, v.id, v.version, v.model, v.modelVersion, v.state,
		m29ModelKey(v.tenant, v.model, v.modelVersion), v.at, end, "[)")
}

// m29ModelKey is cyoda_model_key computed in Go. The lengths count characters.
func m29ModelKey(tenant, model, version string) int64 {
	h := md5.Sum(fmt.Appendf(nil, "%d:%s%d:%s%d:%s", utf8.RuneCountInString(tenant), tenant,
		utf8.RuneCountInString(model), model, utf8.RuneCountInString(version), version))
	return int64(binary.BigEndian.Uint64(h[:8]))
}

func m29Row(tenant, id string, version int64, model, modelVersion, state string, key int64, from, to time.Time, bounds string) string {
	return fmt.Sprintf("%s %s v%d %s/%s %s key %d %s to %s %s", tenant, id, version, model, modelVersion, state, key,
		from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano), bounds)
}

func TestMigratePeriods_FillsFromHistory(t *testing.T) {
	ctx := context.Background()
	pool := newCTPool(t, freshCTDatabase(t), 10, nil)
	if err := postgres.MigrateToVersionForTest(pool, 28); err != nil {
		t.Fatalf("migrate to 28: %v", err)
	}
	f := postgres.NewStoreFactoryForTest(t, pool)
	f.InitTransactionManager(newTestUUIDGenerator())
	t.Cleanup(func() { postgres.CloseModelPoolForTest(f) })
	randomHistory(t, f, pool, 753)
	if err := postgres.MigrateToVersionForTest(pool, 29); err != nil {
		t.Fatalf("migrate to 29: %v", err)
	}

	const tenant, model = "mandant-ü", "größe-日本"
	var key int64
	if err := pool.QueryRow(ctx, `SELECT cyoda_model_key($1::pg_catalog.text, $2::pg_catalog.text, $3::pg_catalog.text)`,
		tenant, model, "1").Scan(&key); err != nil {
		t.Fatalf("read the model key: %v", err)
	}
	if want := m29ModelKey(tenant, model, "1"); key != want {
		t.Errorf("model key of %s/%s = %d, want %d", tenant, model, key, want)
	}

	assertPeriodsMatchHistory(t, pool)
}

// assertPeriodsMatchHistory compares entity_periods with the rows its history
// gives: one per replaced version that is not a deletion.
func assertPeriodsMatchHistory(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx, `SELECT tenant_id, entity_id, model_name, model_version, state, change_type, version, valid_time
		FROM entity_versions ORDER BY tenant_id, entity_id, version`)
	if err != nil {
		t.Fatalf("read versions: %v", err)
	}
	versions, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (v m29Version, err error) {
		err = r.Scan(&v.tenant, &v.id, &v.model, &v.modelVersion, &v.state, &v.changeType, &v.version, &v.at)
		return v, err
	})
	if err != nil {
		t.Fatalf("read versions: %v", err)
	}
	var want []string
	replacedDeletions := 0
	for i, v := range versions[:len(versions)-1] {
		next := versions[i+1]
		switch {
		case next.tenant != v.tenant || next.id != v.id:
		case v.changeType == "DELETED":
			replacedDeletions++
		default:
			want = append(want, v.periodRow(next.at))
		}
	}
	if len(want) == 0 || replacedDeletions == 0 {
		t.Fatalf("the history has %d replaced versions and %d replaced deletions: it proves nothing", len(want), replacedDeletions)
	}

	rows, err = pool.Query(ctx, `SELECT tenant_id, entity_id, version, model_name, model_version, state, model_key,
		       lower(period), upper(period),
		       CASE WHEN lower_inc(period) THEN '[' ELSE '(' END || CASE WHEN upper_inc(period) THEN ']' ELSE ')' END
		  FROM entity_periods`)
	if err != nil {
		t.Fatalf("read periods: %v", err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		var tenant, id, model, modelVersion, state, bounds string
		var version, key int64
		var from, to time.Time
		err := r.Scan(&tenant, &id, &version, &model, &modelVersion, &state, &key, &from, &to, &bounds)
		return m29Row(tenant, id, version, model, modelVersion, state, key, from, to, bounds), err
	})
	if err != nil {
		t.Fatalf("read periods: %v", err)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("entity_periods has %d rows:\n%s\nwant %d:\n%s",
			len(got), strings.Join(got, "\n"), len(want), strings.Join(want, "\n"))
	}
}

// The file refuses a connection that does not say which mode it wants.
func TestMigratePeriods_MissingSetting(t *testing.T) {
	sql, err := os.ReadFile(m29File)
	if err != nil {
		t.Fatalf("read the migration: %v", err)
	}
	for _, tc := range []struct {
		name  string
		value *string
	}{
		{"unset", nil}, {"empty", new("")}, {"maybe", new("maybe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newCTPool(t, testDBURL(t), 1, func(c *pgxpool.Config) {
				if tc.value != nil {
					c.ConnConfig.RuntimeParams["cyoda.entity_periods"] = *tc.value
				}
			})
			shown := ""
			if tc.value != nil {
				shown = *tc.value
			}
			want := fmt.Sprintf(`the setting cyoda.entity_periods must be on or off, not "%s"`, shown)
			if _, err := pool.Exec(context.Background(), string(sql)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want %s", err, want)
			}
		})
	}
}

func TestMigratePeriods_ExtensionInAnotherSchema(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if _, err := pool.Exec(context.Background(), `CREATE SCHEMA ext; CREATE EXTENSION btree_gist SCHEMA ext`); err != nil {
		t.Fatalf("install the extension: %v", err)
	}
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	f := postgres.NewStoreFactoryForTest(t, pool)
	f.InitTransactionManager(newTestUUIDGenerator())
	t.Cleanup(func() { postgres.CloseModelPoolForTest(f) })
	// The update writes a period row.
	ctx := ctxWithTenant(ctTenant)
	lockModels(t, f, ctx, ctModel)
	p := periodsFixture{t: t, ctx: ctx, f: f, pool: pool, model: ctModel}
	for range 2 {
		if err := p.write(true, func(ctx context.Context) error { return p.save(ctx, "e") }); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	p.wantPeriods("e v1")
}

// A role that may not install the extension gets an error that says what to do,
// on a schema that is not dirty, so that following it works.
func TestMigratePeriods_ExtensionRefused(t *testing.T) {
	ctx := context.Background()
	dsn := freshCTDatabase(t)
	owner := newCTPool(t, dsn, 4, nil)
	name := "cyoda_noext_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	ident := pgx.Identifier{name}.Sanitize()
	if _, err := owner.Exec(ctx, `CREATE ROLE `+ident+` LOGIN PASSWORD 'probe' NOSUPERUSER;
		GRANT USAGE, CREATE ON SCHEMA public TO `+ident); err != nil {
		t.Fatalf("provision role: %v", err)
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(ctx, `DROP OWNED BY `+ident+` CASCADE`)
		_, _ = owner.Exec(ctx, `DROP ROLE IF EXISTS `+ident)
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("parse the database's DSN")
	}
	u.User = url.UserPassword(name, "probe")

	t.Setenv("CYODA_POSTGRES_ENTITY_PERIODS", "true")
	err = postgres.RunMigrateWithDSN(ctx, u.String())
	if err == nil {
		t.Fatal("the role installed the extension")
	}
	for _, want := range []string{"CREATE EXTENSION btree_gist", "CYODA_POSTGRES_ENTITY_PERIODS=false"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %q: %v", want, err)
		}
	}
	var recorded int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&recorded); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if recorded != 0 {
		t.Errorf("schema_migrations has %d rows after the refusal, want none", recorded)
	}

	t.Setenv("CYODA_POSTGRES_ENTITY_PERIODS", "false")
	if err := postgres.RunMigrateWithDSN(ctx, u.String()); err != nil {
		t.Fatalf("migrate without the period table: %v", err)
	}
	if got, version := m29Objects(t, owner); len(got) != 0 || version != 29 {
		t.Errorf("without the period table: %v at version %d, want nothing at 29", got, version)
	}
}
