package postgres_test

import (
	"testing"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// Migration 23 replaces the sort key of a date field, and the text of a number
// it used, with the date key and the sort keys of every class. Down restores
// the functions of version 22 as they were.
func TestMigration23_DateKeyNumberOrder(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.MigrateToVersionForTest(pool, 22); err != nil {
		t.Fatalf("migrate to 22: %v", err)
	}
	removed := []string{"cyoda_date_order", "cyoda_number_text"}
	added := []string{"cyoda_date_key", "cyoda_number_order", "cyoda_string_key", "cyoda_bool_key"}
	before := map[string]string{}
	for _, name := range removed {
		if before[name] = functionSource(t, pool, name); before[name] == "" {
			t.Fatalf("%s does not exist at version 22", name)
		}
	}

	if err := postgres.MigrateToVersionForTest(pool, 23); err != nil {
		t.Fatalf("migrate to 23: %v", err)
	}
	for _, name := range removed {
		if functionSource(t, pool, name) != "" {
			t.Errorf("%s still exists", name)
		}
	}
	for _, name := range added {
		if functionSource(t, pool, name) == "" {
			t.Errorf("%s does not exist", name)
		}
	}
	if functionSource(t, pool, "cyoda_try_float8") == "" {
		t.Error("cyoda_try_float8, which the grouped statistics read numbers with, does not exist")
	}

	if err := postgres.MigrateToVersionForTest(pool, 22); err != nil {
		t.Fatalf("migrate down to 22: %v", err)
	}
	for _, name := range added {
		if functionSource(t, pool, name) != "" {
			t.Errorf("%s still exists after down", name)
		}
	}
	for _, name := range removed {
		if after := functionSource(t, pool, name); after != before[name] {
			t.Errorf("%s after down:\n%s\nwant\n%s", name, after, before[name])
		}
	}
}
