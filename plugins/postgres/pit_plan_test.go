package postgres_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// TestPITChangedPart_ProbesPerEntity: without the period table, a read at an
// instant reaches entity_versions through idx_ev_bitemporal, once for each
// entity changed since the instant and for no other, and never deduplicates
// versions. It says nothing about how the entities themselves are found: on a
// small table a sequential scan is the right choice.
func TestPITChangedPart_ProbesPerEntity(t *testing.T) {
	factory, _ := pitDatabase(t, postgres.MigrateWithoutPeriodsForTest)
	tenant := spi.TenantID("pit-plan-tenant")
	mref := spi.ModelRef{EntityName: "pit-plan", ModelVersion: "1"}
	const entities, changed = 200, 100
	seedPagePlanEntities(t, factory, tenant, mref, entities)

	pool := postgres.PoolForTest(factory)
	ctx := context.Background()
	var at time.Time
	if err := pool.QueryRow(ctx, `SELECT max(last_modified) FROM entities`).Scan(&at); err != nil {
		t.Fatalf("read the instant: %v", err)
	}
	store, err := factory.EntityStore(ctxWithTenant(tenant))
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for i := range changed {
		pitSave(t, ctxWithTenant(tenant), store, spi.EntityMeta{ID: idForPlanTest(i), ModelRef: mref}, `{}`)
	}
	// Without statistics a scan of entity_versions per entity looks cheapest.
	if _, err := pool.Exec(ctx, "ANALYZE entities, entity_versions"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	for _, c := range []struct {
		name   string
		filter spi.Filter
		order  []spi.OrderSpec
	}{
		{"Iterate, no document evaluated", spi.Filter{}, nil},
		{"Iterate, document once", twoDataLeaves, byAmount},
	} {
		sql, args, err := postgres.EntityScanQueryOnFactoryForTest(factory, tenant, mref, &at, c.filter, c.order)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		assertProbes(t, pool, c.name, changed, sql, args)
	}
	sql, args, err := postgres.GroupedAggregateQueryForTest(tenant, false, mref, &at,
		[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}},
		[]spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}}, spi.Filter{})
	if err != nil {
		t.Fatalf("grouped query: %v", err)
	}
	assertProbes(t, pool, "GroupedStats", changed, sql, args)
}

// assertProbes fails unless the statement probes idx_ev_bitemporal want times
// and deduplicates nothing.
func assertProbes(t *testing.T, pool *pgxpool.Pool, name string, want float64, sql string, args []any) {
	t.Helper()
	root := pitExplain(t, pool, sql, args...)
	plan := planText(root)
	if probes := planIndexLoops(root, "idx_ev_bitemporal"); probes != want {
		t.Errorf("%s: %.0f probes of idx_ev_bitemporal, want %.0f; plan:\n%s", name, probes, want, plan)
	}
	if strings.Contains(plan, "Unique") {
		t.Errorf("%s: the plan deduplicates versions:\n%s", name, plan)
	}
}

// TestEntitiesModelEntityIDIndex_HasNoPartialPredicate: a page at an instant
// walks this index (getPageAtQuery) and must see the entities deleted since the
// instant, whose rows now carry deleted = true. With a WHERE NOT deleted the
// index could not serve the walk. The test reads the index's definition, which,
// unlike a plan, does not depend on the size of the table or its statistics.
func TestEntitiesModelEntityIDIndex_HasNoPartialPredicate(t *testing.T) {
	factory := setupEntityTest(t)
	pool := postgres.PoolForTest(factory)
	ctx := context.Background()

	var indexdef string
	err := pool.QueryRow(ctx,
		"SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1",
		"idx_entities_model_entity_id").Scan(&indexdef)
	if err != nil {
		t.Fatalf("look up idx_entities_model_entity_id: %v", err)
	}

	if strings.Contains(strings.ToUpper(indexdef), "WHERE") {
		t.Errorf("idx_entities_model_entity_id must have no WHERE clause: a partial index here "+
			"cannot serve a point-in-time read, because such a read must enumerate entities that "+
			"have since been deleted; got definition:\n%s", indexdef)
	}
}
