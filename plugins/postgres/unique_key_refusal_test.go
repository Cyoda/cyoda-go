package postgres_test

import (
	"context"
	"strings"
	"testing"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// A unique key saved before v0.10.0 lacks the date types of its fields, and its
// stored claims compare dates as text. Such a database is refused before the
// first change, so that the earlier version can still run on it.
func TestMigrate_RefusesUniqueKeysOfEarlierVersions(t *testing.T) {
	const withKey = `{"uniqueKeys": [{"id": "uk", "fields": ["$.email"]}]}`
	for _, tc := range []struct {
		name    string
		version uint
		models  []string
		refused bool
	}{
		{"a key at the last earlier version", 18, []string{`{}`, withKey, withKey}, true},
		{"a key at an older version", 3, []string{withKey}, true},
		{"no key", 18, []string{`{}`, `{"uniqueKeys": []}`, `{"uniqueKeys": null}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pool := newCTPool(t, freshCTDatabase(t), 4, nil)
			migrateTo(t, pool, tc.version)
			for i, doc := range tc.models {
				if _, err := pool.Exec(ctx, `INSERT INTO models (tenant_id, model_name, model_version, doc)
					VALUES ($1, 'm', '1', $2)`, string(rune('a'+i)), doc); err != nil {
					t.Fatalf("seed model: %v", err)
				}
			}
			err := postgres.Migrate(pool)
			if !tc.refused {
				if err != nil {
					t.Fatalf("Migrate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "unique key from before v0.10.0") {
				t.Fatalf("Migrate error = %v, want the refusal of an old unique key", err)
			}
			if tc.version == 18 && !strings.Contains(err.Error(), "2 model(s)") {
				t.Errorf("Migrate error = %v, want it to count the 2 models", err)
			}
			var version uint
			var dirty, extension bool
			if err := pool.QueryRow(ctx, `SELECT version, dirty,
				EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'btree_gist') FROM schema_migrations`).
				Scan(&version, &dirty, &extension); err != nil {
				t.Fatalf("read the schema state: %v", err)
			}
			if version != tc.version || dirty || extension {
				t.Errorf("after the refusal: version %d, dirty %v, btree_gist %v; want version %d and nothing changed",
					version, dirty, extension, tc.version)
			}
		})
	}
}
