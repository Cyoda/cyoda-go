package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/golang-migrate/migrate/v4"
)

// lastOldUniqueKeyVersion is the last schema version of v0.9.x. A unique key
// saved up to it has no date types (spi.UniqueKey.DateTypes), which every write
// of its model needs, and its claims hold dates as text.
const lastOldUniqueKeyVersion = 14

// refuseOldUniqueKeys refuses, before the first change, to migrate a database
// with a model that has such a key. The database stays as it is, so the earlier
// version can still run on it.
func refuseOldUniqueKeys(ctx context.Context, db *sql.DB, m *migrate.Migrate) error {
	version, dirty, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	if dirty || version > lastOldUniqueKeyVersion {
		return nil
	}
	var models int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM models
		WHERE json_type(doc, '$.uniqueKeys') = 'array'
		  AND json_array_length(doc, '$.uniqueKeys') > 0`).Scan(&models); err != nil {
		return fmt.Errorf("look for unique keys from before v0.10.0: %w", err)
	}
	if models > 0 {
		return oldUniqueKeysError(models)
	}
	return nil
}

// oldUniqueKeysError is kept word for word in step with the postgres plugin's.
func oldUniqueKeysError(models int) error {
	return fmt.Errorf("%d model(s) have a unique key from before v0.10.0: this database cannot be upgraded and "+
		"was not changed — create a new one, or keep running the earlier version on it; "+
		"run `cyoda help cli migrate` for details", models)
}
