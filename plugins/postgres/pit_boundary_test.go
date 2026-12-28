package postgres_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
)

const (
	pitTenant = "entity-tenant"
	pitBaseTS = "2026-01-01 00:00:00+00"        // millisecond-aligned
	pitNextTS = "2026-01-01 00:00:00.000300+00" // +300µs, same millisecond
)

func pitParseBase(t *testing.T) time.Time {
	t.Helper()
	bt, err := time.Parse(time.RFC3339Nano, "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	return bt
}

// pinVersions moves the commit instants of an entity's versions, from version
// 1 up, to the given ones, everywhere a commit writes them: a version's
// valid_time and transaction_time, the creation date (version 1's) and the
// entity's last change (the current version's), and the periods.
func pinVersions(t *testing.T, pool *pgxpool.Pool, tenant, id string, at ...string) {
	t.Helper()
	pin := func(stmt string, args ...any) {
		tag, err := pool.Exec(context.Background(), stmt, args...)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("pin the versions of %s: %v, %d rows", id, err, tag.RowsAffected())
		}
	}
	for i, instant := range at {
		pin(`UPDATE entity_versions SET valid_time=$1, transaction_time=$1, creation_date=$2
		      WHERE tenant_id=$3 AND entity_id=$4 AND version=$5`, instant, at[0], tenant, id, i+1)
	}
	pin(`UPDATE entities SET creation_date=$1, last_modified=$2 WHERE tenant_id=$3 AND entity_id=$4 AND version=$5`,
		at[0], at[len(at)-1], tenant, id, len(at))
	redatePeriods(t, pool, tenant, id)
}

// redatePeriods gives the entity's period rows, where the database has the
// period table, the dates its versions now have.
func redatePeriods(t *testing.T, pool *pgxpool.Pool, tenant, id string) {
	t.Helper()
	if objects, _ := m29Objects(t, pool); !slices.Contains(objects, "table") {
		return
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE entity_periods p SET period = tstzrange(v.valid_time, n.valid_time, '[)')
		   FROM entity_versions v JOIN entity_versions n
		     ON n.tenant_id = v.tenant_id AND n.entity_id = v.entity_id AND n.version = v.version + 1
		  WHERE p.tenant_id = v.tenant_id AND p.entity_id = v.entity_id AND p.version = v.version
		    AND p.tenant_id = $1 AND p.entity_id = $2`, tenant, id); err != nil {
		t.Fatalf("redate the periods of %s: %v", id, err)
	}
}

// pitSetup saves v1 then v2 on one entity, then forces deterministic,
// same-millisecond valid_times (v1 at pitBaseTS, v2 300µs later).
func pitSetup(t *testing.T) (*spi.Entity, spi.EntityStore, func() time.Time) {
	t.Helper()
	factory := setupEntityTest(t)
	ctx := ctxWithTenant(pitTenant)
	lockModels(t, factory, ctx, orderModel)
	store, _ := factory.EntityStore(ctx)
	pool := factory.Pool()

	ent := makeEntity("ent-pit")
	ent.Data = []byte(`{"value":"v1"}`)
	if _, err := store.Save(ctx, ent); err != nil {
		t.Fatalf("Save v1: %v", err)
	}
	ent.Data = []byte(`{"value":"v2"}`)
	if _, err := store.Save(ctx, ent); err != nil {
		t.Fatalf("Save v2: %v", err)
	}

	pinVersions(t, pool, pitTenant, "ent-pit", pitBaseTS, pitNextTS)
	return ent, store, func() time.Time { return pitParseBase(t) }
}

func TestPostgresPIT_GetAsAt_InclusiveNoRoundUp(t *testing.T) {
	_, store, base := pitSetup(t)
	ctx := ctxWithTenant(pitTenant)

	got, err := store.GetAsAt(ctx, "ent-pit", base())
	if err != nil {
		t.Fatalf("GetAsAt(base): %v", err)
	}
	if string(got.Data) != `{"value":"v1"}` {
		t.Errorf("GetAsAt(base) = %s, want v1 (round-up over-included same-ms v2)", got.Data)
	}
}

func TestPostgresPIT_IterateAsAt_InclusiveNoRoundUp(t *testing.T) {
	_, store, base := pitSetup(t)
	ctx := ctxWithTenant(pitTenant)
	ref := spi.ModelRef{EntityName: "Order", ModelVersion: "1"}

	asAt := base()
	got := drainAll(t, ctx, store, ref, &asAt)
	if len(got) != 1 || string(got[0].Data) != `{"value":"v1"}` {
		var data string
		if len(got) > 0 {
			data = string(got[0].Data)
		}
		t.Errorf("Iterate(base) = %d entities (first data=%q), want 1 with {\"value\":\"v1\"}", len(got), data)
	}
}
