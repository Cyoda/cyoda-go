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

// TestCurrentRows_OrderLimitAndFilter pins what the current-state full-row
// reads return when a sort key is requested: the current version of each live
// entity, filtered before ordering and bounding, in the requested order with
// the entity_id tiebreak, and with the current data.
func TestCurrentRows_OrderLimitAndFilter(t *testing.T) {
	clock := sqlite.NewTestClock()
	factory, err := sqlite.NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "current_rows.db"), sqlite.WithClock(clock))
	if err != nil {
		t.Fatalf("create factory: %v", err)
	}
	defer factory.Close()
	ctx := testCtx("tenant-1")
	ref := spi.ModelRef{EntityName: "item", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, factory, ctx, ref)
	store, _ := factory.EntityStore(ctx)
	// doc is an entity's data: n, its id, and "m" when n >= 1.
	doc := func(id string, n int) string {
		if n >= 1 {
			return fmt.Sprintf(`{"n":%d,"id":%q,"m":1}`, n, id)
		}
		return fmt.Sprintf(`{"n":%d,"id":%q}`, n, id)
	}
	save := func(id string, n int) {
		t.Helper()
		if _, err := store.Save(ctx, &spi.Entity{
			Meta: spi.EntityMeta{ID: id, ModelRef: ref, State: "NEW"},
			Data: []byte(doc(id, n)),
		}); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
		clock.Advance(time.Millisecond)
	}
	// Current n: e1=3 e2=7 e3=3 e5=0 e6=-1; e4 is deleted. Created in the
	// order e3, e1, e5, e6, e2, e4. The filters n >= 1 and "m is not null"
	// drop e5 and e6, which sort first in ascending n: a bound applied before
	// the filter would return a short or wrong page. "m is not null" is an
	// exact filter, so the statement carries the bound (n >= 1 is re-checked
	// in Go and is never bounded in SQL).
	save("e3", 3)
	save("e1", 3)
	save("e5", 0)
	save("e6", -1)
	save("e2", 1)
	save("e4", 5)
	save("e2", 7)
	if err := store.Delete(ctx, "e4"); err != nil {
		t.Fatalf("Delete e4: %v", err)
	}

	nAtLeast1 := spi.Filter{Op: spi.FilterGte, Source: spi.SourceData, Path: "n", Value: json.Number("1"), Declared: []spi.DataType{spi.Integer}}
	byNDesc := []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric, Desc: true}}
	byNAsc := []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}}
	hasM := spi.Filter{Op: spi.FilterNotNull, Source: spi.SourceData, Path: "m"}
	wantData := map[string]string{
		"e1": doc("e1", 3), "e2": doc("e2", 7), "e3": doc("e3", 3), "e5": doc("e5", 0), "e6": doc("e6", -1),
	}
	checkData := func(what string, got []*spi.Entity) {
		t.Helper()
		for _, e := range got {
			if string(e.Data) != wantData[e.Meta.ID] {
				t.Errorf("%s %s data = %s, want %s", what, e.Meta.ID, e.Data, wantData[e.Meta.ID])
			}
		}
	}

	got, err := store.Search(ctx, nAtLeast1, spi.SearchOptions{ModelName: "item", ModelVersion: "1", Limit: 10, OrderBy: byNDesc})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	assertIDOrder(t, got, []string{"e2", "e1", "e3"})
	checkData("Search", got)
	exact, err := store.Search(ctx, hasM, spi.SearchOptions{ModelName: "item", ModelVersion: "1", Limit: 3, OrderBy: byNAsc})
	if err != nil {
		t.Fatalf("Search at the limit: %v", err)
	}
	assertIDOrder(t, exact, []string{"e1", "e3", "e2"})
	checkData("Search at the limit", exact)
	if _, err := store.Search(ctx, hasM, spi.SearchOptions{ModelName: "item", ModelVersion: "1", Limit: 2, OrderBy: byNAsc}); !errors.Is(err, spi.ErrSearchResultLimitExceeded) {
		t.Errorf("Search over the limit: err = %v, want ErrSearchResultLimitExceeded", err)
	}

	byCreation, err := store.Search(ctx, spi.Filter{}, spi.SearchOptions{ModelName: "item", ModelVersion: "1", Limit: 10,
		OrderBy: []spi.OrderSpec{{Path: "creationDate", Source: spi.SourceMeta, Kind: spi.OrderTemporal, Desc: true}}})
	if err != nil {
		t.Fatalf("Search by creationDate: %v", err)
	}
	assertIDOrder(t, byCreation, []string{"e2", "e6", "e5", "e1", "e3"})
	checkData("Search by creationDate", byCreation)

	it, err := store.Iterate(ctx, ref, nAtLeast1, spi.IterateOptions{OrderBy: []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}}})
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
	assertIDOrder(t, iterated, []string{"e1", "e3", "e2"})
	checkData("Iterate", iterated)
}
