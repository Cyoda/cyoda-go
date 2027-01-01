package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// A unique key saved before v0.10.0 lacks the date types of its fields, and its
// stored claims compare dates as text. Such a database is refused before the
// first change, so that the earlier version can still run on it.
func TestOpen_RefusesUniqueKeysOfEarlierVersions(t *testing.T) {
	const withKey = `{"uniqueKeys": [{"id": "uk", "fields": ["$.email"]}]}`
	for _, tc := range []struct {
		name    string
		version uint
		models  []string
		refused bool
	}{
		{"a key at the last earlier version", 14, []string{`{}`, withKey, withKey}, true},
		{"a key at an older version", 2, []string{withKey}, true},
		{"no key", 14, []string{`{}`, `{"uniqueKeys": []}`, `{"uniqueKeys": null}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "old.db")
			db, err := sql.Open("sqlite3", "file:"+path)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			db.SetMaxOpenConns(1)
			migrateTo(t, db, tc.version)
			for i, doc := range tc.models {
				if _, err := db.Exec(`INSERT INTO models (tenant_id, model_name, model_version, doc)
					VALUES (?, 'm', '1', ?)`, string(rune('a'+i)), []byte(doc)); err != nil {
					t.Fatalf("seed model: %v", err)
				}
			}
			f, err := NewStoreFactoryForTest(context.Background(), path)
			if f != nil {
				t.Cleanup(func() { _ = f.Close() })
			}
			if !tc.refused {
				if err != nil {
					t.Fatalf("open the store: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "unique key from before v0.10.0") {
				t.Fatalf("open error = %v, want the refusal of an old unique key", err)
			}
			if tc.version == 14 && !strings.Contains(err.Error(), "2 model(s)") {
				t.Errorf("open error = %v, want it to count the 2 models", err)
			}
			var version uint
			var dirty bool
			if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
				t.Fatalf("read the schema state: %v", err)
			}
			if version != tc.version || dirty {
				t.Errorf("after the refusal: version %d, dirty %v; want version %d, unchanged", version, dirty, tc.version)
			}
		})
	}
}
