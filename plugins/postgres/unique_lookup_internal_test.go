package postgres

import (
	"reflect"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestKeyLookupSQL is the rendering of a key lookup: the claims of the key
// with one of the signatures, in the request's tenant and model, and inside a
// transaction the entities it wrote too.
func TestKeyLookupSQL(t *testing.T) {
	ref := spi.ModelRef{EntityName: "orders", ModelVersion: "3"}
	l := spi.KeyLookup{KeyID: "byCode", Signatures: []string{"s:A", "s:B"}}
	claims := `SELECT entity_id FROM unique_claims` +
		` WHERE tenant_id = $5 AND model_name = $6 AND model_version = $7` +
		` AND key_id = $8 AND signature = ANY($9)`

	t.Run("OutsideTransaction", func(t *testing.T) {
		counter := 4
		b := &binder{counter: &counter}
		got := keyLookupSQL("t1", ref, l, nil, b)
		if want := "entity_id IN (" + claims + ")"; got != want {
			t.Errorf("sql:\n got %s\nwant %s", got, want)
		}
		want := []any{"t1", "orders", "3", "byCode", []string{"s:A", "s:B"}}
		if !reflect.DeepEqual(b.args, want) {
			t.Errorf("args = %#v, want %#v", b.args, want)
		}
	})

	t.Run("InsideTransaction", func(t *testing.T) {
		counter := 4
		b := &binder{counter: &counter}
		got := keyLookupSQL("t1", ref, l, []string{"e1", "e2"}, b)
		want := "entity_id IN (" + claims + " UNION ALL SELECT unnest($10::text[]))"
		if got != want {
			t.Errorf("sql:\n got %s\nwant %s", got, want)
		}
		wantArgs := []any{"t1", "orders", "3", "byCode", []string{"s:A", "s:B"}, []string{"e1", "e2"}}
		if !reflect.DeepEqual(b.args, wantArgs) {
			t.Errorf("args = %#v, want %#v", b.args, wantArgs)
		}
	})

	// The plan a search runs: the lookup is ANDed with the pushed filter at
	// the current state, and absent at a point in time.
	key := spi.UniqueKey{ID: "byCode", Fields: []string{"$.code"}, DateTypes: []spi.DateTypeSet{{}}}
	filter := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "code", Value: "A", Declared: []spi.DataType{spi.String}}
	s := &entityStore{tenantID: "t1"}
	opts := spi.SearchOptions{ModelName: "orders", ModelVersion: "3", UniqueKeys: []spi.UniqueKey{key}}

	t.Run("Current", func(t *testing.T) {
		plan, err := s.searchPlan(filter, opts, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan.where, "unique_claims") {
			t.Errorf("a current-state search covering a key does not read its claims: %s", plan.where)
		}
	})

	t.Run("PointInTime", func(t *testing.T) {
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		pit := opts
		pit.PointInTime = &at
		plan, err := s.searchPlan(filter, pit, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(plan.where, "unique_claims") {
			t.Errorf("a point-in-time search reads the claims: %s", plan.where)
		}
	})
}
