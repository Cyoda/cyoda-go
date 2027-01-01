//go:build perf

package perf

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestSearchEntriesCarryTheModelsUniqueKeys: the search service passes the
// model's unique keys with every search it runs, a point-in-time one included
// (the store then ignores them), and the store plans a key lookup from them. An
// entry that leaves them out measures a path production never takes.
func TestSearchEntriesCarryTheModelsUniqueKeys(t *testing.T) {
	a := &catalogArgs{
		Model:      spi.ModelRef{EntityName: "order", ModelVersion: "1"},
		UniqueKeys: uniqueKeys(modelSpec{Name: "order", Unique: true}),
	}
	if len(a.UniqueKeys) == 0 {
		t.Fatal("setup: the model has no unique key")
	}
	at := time.Unix(1_700_000_000, 0).UTC()
	for name, pit := range map[string]*time.Time{"current": nil, "point in time": &at} {
		o := searchOptions(a, 10, nil, pit)
		if !reflect.DeepEqual(o.UniqueKeys, a.UniqueKeys) {
			t.Errorf("%s: UniqueKeys = %#v, want the model's %#v", name, o.UniqueKeys, a.UniqueKeys)
		}
		if o.ModelName != "order" || o.ModelVersion != "1" || o.Limit != 10 || o.PointInTime != pit {
			t.Errorf("%s: options %+v lose the model, limit or instant", name, o)
		}
	}
	// A model with no key passes none, as the service does.
	if o := searchOptions(&catalogArgs{}, 10, nil, nil); len(o.UniqueKeys) != 0 {
		t.Errorf("a model without a key: UniqueKeys = %#v", o.UniqueKeys)
	}

	// Every search entry builds its options there: the builder is the one
	// place that names the type.
	src, err := os.ReadFile("catalog_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "spi.SearchOptions{"); n != 1 {
		t.Errorf("catalog_test.go builds spi.SearchOptions in %d places, want only searchOptions", n)
	}
}
