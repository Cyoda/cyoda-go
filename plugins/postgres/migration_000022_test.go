package postgres_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// conditionColumnType is the type of search_jobs.condition.
func conditionColumnType(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var dt string
	if err := pool.QueryRow(context.Background(), `SELECT data_type FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'search_jobs' AND column_name = 'condition'`).Scan(&dt); err != nil {
		t.Fatalf("read search_jobs.condition type: %v", err)
	}
	return dt
}

func insertJobCondition(t *testing.T, pool *pgxpool.Pool, id, condition string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO search_jobs
		(id, tenant_id, status, model_name, model_ver, condition, point_in_time, created_at, heartbeat_time)
		VALUES ($1, 'tenant-A', 'RUNNING', 'M', '1', $2, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, id, condition); err != nil {
		t.Fatalf("insert job %s: %v", id, err)
	}
}

func jobConditionText(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var text string
	if err := pool.QueryRow(context.Background(),
		`SELECT condition::text FROM search_jobs WHERE tenant_id = 'tenant-A' AND id = $1`, id).Scan(&text); err != nil {
		t.Fatalf("read job %s condition: %v", id, err)
	}
	return text
}

// migrateTo moves the schema to version and drops the pool's connections, so
// no statement prepared against the old column type is reused.
func migrateTo(t *testing.T, pool *pgxpool.Pool, version uint) {
	t.Helper()
	if err := postgres.MigrateToVersionForTest(pool, version); err != nil {
		t.Fatalf("migrate to %d: %v", version, err)
	}
	pool.Reset()
}

// Migration 22 keeps a search job's condition as text (json), so a condition
// holding a number beyond numeric's range is stored and read back byte for
// byte. A row written at version 21 keeps its text across the change and back.
func TestMigration22_SearchJobConditionVerbatim(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	migrateTo(t, pool, 21)
	if got := conditionColumnType(t, pool); got != "jsonb" {
		t.Fatalf("search_jobs.condition at 21 = %s, want jsonb", got)
	}
	insertJobCondition(t, pool, "old", `{"type": "simple", "value": 7, "jsonPath": "$.n"}`)
	oldText := jobConditionText(t, pool, "old")

	migrateTo(t, pool, 22)
	if got := conditionColumnType(t, pool); got != "json" {
		t.Errorf("search_jobs.condition at 22 = %s, want json", got)
	}
	if got := jobConditionText(t, pool, "old"); got != oldText {
		t.Errorf("condition written at 21 reads %q at 22, want %q", got, oldText)
	}
	verbatim := `{"value": 1e2000000000, "operatorType":"LESS_THAN",  "jsonPath":"$.n", "type":"simple"}`
	insertJobCondition(t, pool, "new", verbatim)
	if got := jobConditionText(t, pool, "new"); got != verbatim {
		t.Errorf("condition reads %q at 22, want it byte for byte: %q", got, verbatim)
	}

	// Down needs every stored condition to fit jsonb (the down migration says
	// so): the job beyond numeric's range goes first.
	if _, err := pool.Exec(context.Background(), `DELETE FROM search_jobs WHERE id = 'new'`); err != nil {
		t.Fatalf("delete job new: %v", err)
	}
	migrateTo(t, pool, 21)
	if got := conditionColumnType(t, pool); got != "jsonb" {
		t.Errorf("search_jobs.condition after down = %s, want jsonb", got)
	}
	if got := jobConditionText(t, pool, "old"); got != oldText {
		t.Errorf("condition after down reads %q, want %q", got, oldText)
	}
}
