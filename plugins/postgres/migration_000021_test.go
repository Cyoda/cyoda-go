package postgres_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// Migration 21 replaces the function that read a date as a whole millisecond
// with the sort key of a date at full precision. Down restores the old one, as
// it answered before.
func TestMigration21_DateOrder(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.MigrateToVersionForTest(pool, 20); err != nil {
		t.Fatalf("migrate to 20: %v", err)
	}
	before := functionSource(t, pool, "cyoda_epoch_millis")
	if before == "" {
		t.Fatal("cyoda_epoch_millis does not exist at version 20")
	}

	if err := postgres.MigrateToVersionForTest(pool, 21); err != nil {
		t.Fatalf("migrate to 21: %v", err)
	}
	if functionSource(t, pool, "cyoda_epoch_millis") != "" {
		t.Error("cyoda_epoch_millis still exists")
	}
	for _, name := range []string{"cyoda_date_order", "cyoda_number_text"} {
		if functionSource(t, pool, name) == "" {
			t.Errorf("%s does not exist", name)
		}
	}

	if err := postgres.MigrateToVersionForTest(pool, 20); err != nil {
		t.Fatalf("migrate down to 20: %v", err)
	}
	for _, name := range []string{"cyoda_date_order", "cyoda_number_text"} {
		if functionSource(t, pool, name) != "" {
			t.Errorf("%s still exists after down", name)
		}
	}
	if after := functionSource(t, pool, "cyoda_epoch_millis"); after != before {
		t.Errorf("cyoda_epoch_millis after down:\n%s\nwant\n%s", after, before)
	}
}

// functionSource is the CREATE statement of a function, "" when there is none.
func functionSource(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var def string
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(max(pg_get_functiondef(oid)), '') FROM pg_proc WHERE proname = $1`, name).Scan(&def); err != nil {
		t.Fatalf("read function %s: %v", name, err)
	}
	return def
}
