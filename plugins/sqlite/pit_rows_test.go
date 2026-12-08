package sqlite_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// TestPointInTimeRows_OrderPageAndFilter pins what the point-in-time
// full-row reads return: each entity's version at the instant (a later update
// or delete does not show; an earlier delete hides the entity), filtered
// before ordering and paging, in the requested order with the entity_id
// tiebreak, and with that version's data.
func TestPointInTimeRows_OrderPageAndFilter(t *testing.T) {
	clock := sqlite.NewTestClock()
	factory, err := sqlite.NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "pit_rows.db"), sqlite.WithClock(clock))
	if err != nil {
		t.Fatalf("create factory: %v", err)
	}
	defer factory.Close()
	ctx := testCtx("tenant-1")
	ref := spi.ModelRef{EntityName: "item", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, factory, ctx, ref)
	store, _ := factory.EntityStore(ctx)
	save := func(id string, n int) {
		t.Helper()
		if _, err := store.Save(ctx, &spi.Entity{
			Meta: spi.EntityMeta{ID: id, ModelRef: ref, State: "NEW"},
			Data: []byte(fmt.Sprintf(`{"n":%d,"id":%q}`, n, id)),
		}); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
		clock.Advance(time.Millisecond)
	}
	// n at the instant: e1=3 e2=1 e3=3 e4=5 e5=0; e6 is deleted before it.
	save("e3", 3)
	save("e1", 3)
	save("e5", 0)
	save("e2", 1)
	save("e4", 5)
	save("e6", 9)
	if err := store.Delete(ctx, "e6"); err != nil {
		t.Fatalf("Delete e6: %v", err)
	}
	clock.Advance(time.Millisecond)
	at := clock.Now()
	clock.Advance(time.Millisecond)
	save("e2", 100) // after the instant
	if err := store.Delete(ctx, "e4"); err != nil {
		t.Fatalf("Delete e4: %v", err)
	}

	nAtLeast1 := spi.Filter{Op: spi.FilterGte, Source: spi.SourceData, Path: "n", Value: json.Number("1"), Declared: []spi.DataType{spi.Integer}}
	byNDesc := []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric, Desc: true}}
	wantData := map[string]string{
		"e1": `{"n":3,"id":"e1"}`, "e2": `{"n":1,"id":"e2"}`, "e3": `{"n":3,"id":"e3"}`,
		"e4": `{"n":5,"id":"e4"}`, "e5": `{"n":0,"id":"e5"}`,
	}
	checkData := func(what string, got []*spi.Entity) {
		t.Helper()
		for _, e := range got {
			if string(e.Data) != wantData[e.Meta.ID] {
				t.Errorf("%s %s data = %s, want %s", what, e.Meta.ID, e.Data, wantData[e.Meta.ID])
			}
		}
	}

	got, err := store.Search(ctx, nAtLeast1, spi.SearchOptions{ModelName: "item", ModelVersion: "1", Limit: 10, PointInTime: &at, OrderBy: byNDesc})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	assertIDOrder(t, got, []string{"e4", "e1", "e3", "e2"})
	checkData("Search", got)
	if _, err := store.Search(ctx, nAtLeast1, spi.SearchOptions{ModelName: "item", ModelVersion: "1", Limit: 3, PointInTime: &at, OrderBy: byNDesc}); !errors.Is(err, spi.ErrSearchResultLimitExceeded) {
		t.Errorf("Search over the limit: err = %v, want ErrSearchResultLimitExceeded", err)
	}

	page, err := store.GetPage(ctx, ref, 2, 1, &at)
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}
	assertIDOrder(t, page, []string{"e2", "e3"})
	checkData("GetPage", page)

	it, err := store.Iterate(ctx, ref, nAtLeast1, spi.IterateOptions{PointInTime: &at, OrderBy: []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}}})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	defer it.Close()
	var iterated []*spi.Entity
	for it.Next() {
		iterated = append(iterated, it.Entity())
	}
	if err := it.Err(); err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	assertIDOrder(t, iterated, []string{"e2", "e1", "e3", "e4"})
	checkData("Iterate", iterated)
}
