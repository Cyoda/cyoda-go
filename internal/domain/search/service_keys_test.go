package search_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
	"github.com/cyoda/cyoda-go/internal/platformclock"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// A direct search hands the store the model's unique keys exactly as the
// model stores them, with their recorded date types; the store decides
// whether the filter is a lookup of one of them.
func TestSearch_PassesUniqueKeys(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	ctx := tenantCtx("tenant-keys")
	ref := spi.ModelRef{EntityName: "keyed", ModelVersion: "1"}

	node := schema.NewObjectNode()
	node.SetChild("name", schema.NewLeafNode(schema.String))
	node.SetChild("at", schema.NewLeafNode(schema.ZonedDateTime))
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	keys := []spi.UniqueKey{
		{ID: "byName", Fields: []string{"$.name"}, DateTypes: []spi.DateTypeSet{{}}},
		{ID: "byAt", Fields: []string{"$.at"}, DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(spi.ZonedDateTime)}},
	}
	ms, err := base.ModelStore(ctx)
	if err != nil {
		t.Fatalf("ModelStore: %v", err)
	}
	if err := ms.Save(ctx, &spi.ModelDescriptor{Ref: ref, Schema: raw, UniqueKeys: keys}); err != nil {
		t.Fatalf("Save model: %v", err)
	}
	if err := ms.Lock(ctx, ref); err != nil {
		t.Fatalf("Lock model: %v", err)
	}

	realStore, _ := base.EntityStore(ctx)
	ses := &searcherEntityStore{
		EntityStore: realStore,
		searchFn: func(context.Context, spi.Filter, spi.SearchOptions) ([]*spi.Entity, error) {
			return nil, nil
		},
	}
	factory := &searcherFactory{StoreFactory: base, entityStore: ses}
	searchStore, _ := base.AsyncSearchStore(context.Background())
	svc := search.NewSearchService(cachedFactory(factory), common.NewTestUUIDGenerator(), searchStore, newTestConsistency(t, factory), platformclock.Real())

	cond := &predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"}
	if _, err := svc.Search(ctx, ref, cond, search.SearchOptions{Limit: 10}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !reflect.DeepEqual(ses.capturedOpts.UniqueKeys, keys) {
		t.Errorf("UniqueKeys = %+v, want %+v", ses.capturedOpts.UniqueKeys, keys)
	}

	pit := time.Now().UTC().Add(-time.Minute)
	if _, err := svc.Search(ctx, ref, cond, search.SearchOptions{Limit: 10, PointInTime: &pit}); err != nil {
		t.Fatalf("Search at an instant: %v", err)
	}
	if !reflect.DeepEqual(ses.capturedOpts.UniqueKeys, keys) {
		t.Errorf("point-in-time UniqueKeys = %+v, want %+v", ses.capturedOpts.UniqueKeys, keys)
	}
}
