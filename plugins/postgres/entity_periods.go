package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The installation mode. A database has the table entity_periods, which holds
// the period of every replaced version, or it does not. The mode is chosen when
// the schema is created, or upgraded to the migration that adds the table, and
// is fixed from then on. The table's existence is its only record:
// CYODA_POSTGRES_ENTITY_PERIODS chooses the mode and is afterwards only checked
// against the database.

// entityPeriodsVersion is the migration that creates entity_periods.
const entityPeriodsVersion = 29

// defaultEntityPeriods is the default of CYODA_POSTGRES_ENTITY_PERIODS.
const defaultEntityPeriods = true

// envEntityPeriods reads CYODA_POSTGRES_ENTITY_PERIODS. A value that is not a
// boolean is an error: the mode cannot be changed later, so a typing error must
// not choose it.
func envEntityPeriods(getenv func(string) string) (bool, error) {
	const key = "CYODA_POSTGRES_ENTITY_PERIODS"
	v := getenv(key)
	if v == "" {
		return defaultEntityPeriods, nil
	}
	periods, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s=%q is not a boolean", key, v)
	}
	return periods, nil
}

// entityPeriodsSetting is the value of the session setting
// cyoda.entity_periods, through which the migration learns the mode.
func entityPeriodsSetting(periods bool) string {
	if periods {
		return "on"
	}
	return "off"
}

// hasEntityPeriods reports whether the current schema has the table
// entity_periods.
func hasEntityPeriods(ctx context.Context, q Querier) (bool, error) {
	var exists bool
	if err := q.QueryRow(ctx,
		`SELECT to_regclass(quote_ident(current_schema()) || '.entity_periods') IS NOT NULL`).Scan(&exists); err != nil {
		return false, fmt.Errorf("look for the table entity_periods: %w", err)
	}
	return exists, nil
}

// checkEntityPeriodsMode returns an error when the database was not installed
// in the wanted mode.
func checkEntityPeriodsMode(ctx context.Context, pool *pgxpool.Pool, want bool) error {
	installed, err := hasEntityPeriods(ctx, pool)
	if err != nil {
		return err
	}
	if installed == want {
		return nil
	}
	with := "without"
	if installed {
		with = "with"
	}
	return fmt.Errorf("CYODA_POSTGRES_ENTITY_PERIODS=%t, but this database was installed %s the period table. "+
		"The mode is fixed at installation: set CYODA_POSTGRES_ENTITY_PERIODS=%t on every node.", want, with, installed)
}

// prepareEntityPeriods installs the extension the period table needs when the
// migration that creates the table is still pending. It runs before the
// migrator, so that a refusal leaves the schema version as it is and not dirty.
//
// The version is read under the migration lock, so a peer's step in progress is
// waited out. A schema that is really dirty is left to the migrator to report.
func prepareEntityPeriods(ctx context.Context, db *sql.DB, driver database.Driver, m *migrate.Migrate) error {
	version, dirty, err := versionUnderMigrationLock(driver, m)
	if err != nil && !errors.Is(err, migrate.ErrNilVersion) {
		return fmt.Errorf("read the schema version: %w", err)
	}
	if dirty || version >= entityPeriodsVersion {
		return nil
	}
	return installPeriodExtension(ctx, db)
}

// installPeriodExtension installs btree_gist unless the database has it, in any
// schema. When two nodes install it at once one of them fails; that node goes
// on if the extension is there.
func installPeriodExtension(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS btree_gist`)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("cancelled while installing the extension btree_gist: %w", ctx.Err())
	}
	var exists bool
	if checkErr := db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'btree_gist')`).Scan(&exists); checkErr != nil {
		return fmt.Errorf("install the extension btree_gist: %w", errors.Join(err, checkErr))
	}
	if exists {
		return nil
	}
	return fmt.Errorf("the period table needs the extension btree_gist, which could not be installed. "+
		"Have an administrator run CREATE EXTENSION btree_gist in this database, or set "+
		"CYODA_POSTGRES_ENTITY_PERIODS=false on every node, and start again: %w", err)
}

// periodSelector names the versions a commit stamped: those of the transaction
// txID, or, without one, the one version entityID and version give.
type periodSelector struct {
	tenant, txID, entityID string
	version                int64
}

// insertPeriodsSQL inserts the period of the version before each version the
// caller's condition on n selects, unless that version is a deletion, whose
// date it does not look at. It never passes over any other predecessor it
// cannot date: a missing one gives a row of NULLs, which NOT NULL refuses, and
// one that is not earlier gives an empty range, which the CHECK refuses, or an
// invalid one, which is an error.
const insertPeriodsSQL = `INSERT INTO entity_periods (entity_id, tenant_id, version, model_name, model_version, state, model_key, period)
	SELECT p.entity_id, p.tenant_id, p.version, p.model_name, p.model_version, p.state,
	       cyoda_model_key(p.tenant_id, p.model_name, p.model_version),
	       tstzrange(p.valid_time, n.valid_time, '[)')
	  FROM entity_versions n
	  LEFT JOIN entity_versions p
	    ON p.entity_id = n.entity_id AND p.tenant_id = n.tenant_id AND p.version = n.version - 1
	 WHERE n.version > 1 AND p.change_type IS DISTINCT FROM 'DELETED' AND n.tenant_id = $1 AND `

// insertPeriods writes the period rows of the versions a commit replaces. It
// runs after the commit instant is stamped on the new versions, which is where
// the periods end. An error must fail the commit.
func insertPeriods(ctx context.Context, q Querier, sel periodSelector) error {
	var err error
	if sel.txID != "" {
		_, err = q.Exec(ctx, insertPeriodsSQL+`n.transaction_id = $2`, sel.tenant, sel.txID)
	} else {
		_, err = q.Exec(ctx, insertPeriodsSQL+`n.entity_id = $2 AND n.version = $3`, sel.tenant, sel.entityID, sel.version)
	}
	if err != nil {
		return fmt.Errorf("insert entity periods: %w", err)
	}
	return nil
}
