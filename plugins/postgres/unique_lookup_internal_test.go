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
		` WHERE tenant_id = (SELECT $5::text) AND model_name = $6 AND model_version = $7` +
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
	// the current state, and absent at a point in time, without keys, for a
	// filter that covers no key, and inside a transaction whose writes are not
	// known. The transaction's writes are read only when the lookup applies.
	key := spi.UniqueKey{ID: "byCode", Fields: []string{"$.code"}, DateTypes: []spi.DateTypeSet{{}}}
	filter := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "code", Value: "A", Declared: []spi.DataType{spi.String}}
	other := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "name", Value: "A", Declared: []spi.DataType{spi.String}}
	s := &entityStore{tenantID: "t1"}
	opts := spi.SearchOptions{ModelName: "orders", ModelVersion: "3", UniqueKeys: []spi.UniqueKey{key}}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pit := opts
	pit.PointInTime = &at
	noKeys := opts
	noKeys.UniqueKeys = nil

	for _, c := range []struct {
		name   string
		filter spi.Filter
		opts   spi.SearchOptions
		known  bool
		lookup bool
		reads  bool // the transaction's writes are read
	}{
		{name: "Current", filter: filter, opts: opts, known: true, lookup: true, reads: true},
		{name: "PointInTime", filter: filter, opts: pit, known: true},
		{name: "NoKeys", filter: filter, opts: noKeys, known: true},
		{name: "NoKeyCovered", filter: other, opts: opts, known: true},
		{name: "WritesUnknown", filter: filter, opts: opts, known: false, reads: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			reads := 0
			written := func() ([]string, bool) {
				reads++
				return []string{"e1"}, c.known
			}
			plan, err := s.searchPlan(statementRoot(c.opts.PointInTime != nil), c.filter, c.opts, written)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(plan.where, "unique_claims"); got != c.lookup {
				t.Errorf("the plan reads the claims: %v, want %v: %s", got, c.lookup, plan.where)
			}
			if got := reads > 0; got != c.reads {
				t.Errorf("the transaction's writes are read: %v, want %v", got, c.reads)
			}
		})
	}
}
