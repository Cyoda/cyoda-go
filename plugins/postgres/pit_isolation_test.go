package postgres_test

import (
	"context"
	"testing"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// TestPITReads_ModelKeyCollision: model_key only narrows the search in the
// period table. With one key for every model of every tenant, whose entity ids
// are the same in both tenants, a read still returns its own model's entities.
func TestPITReads_ModelKeyCollision(t *testing.T) {
	f, pool := pitDatabase(t, postgres.Migrate)
	h := randomHistory(t, f, pool, 753)
	for _, stmt := range []string{
		`CREATE OR REPLACE FUNCTION cyoda_model_key(tenant text, name text, version text) RETURNS bigint
			LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE RETURN 1::bigint`,
		`UPDATE entity_periods SET model_key = 1`,
	} {
		if _, err := pool.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, d := range comparePITReads(t, f, pool, h) {
		t.Error(d)
	}
}
