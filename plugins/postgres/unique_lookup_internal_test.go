package postgres

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
	// the current state, and absent at a point in time, without keys, for a
	// filter that covers no key, and inside a transaction whose writes are not
	// known. The transaction's writes are read only when the lookup applies,
	// and the statement's root only when it does not.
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
			rootRead := false
			root := func() (docRoot, error) {
				rootRead = true
				return statementRoot(c.opts.PointInTime != nil), nil
			}
			plan, err := s.searchPlan(root, c.filter, c.opts, written)
			if err != nil {
				t.Fatal(err)
			}
			if rootRead == c.lookup {
				t.Errorf("the statement's root is read: %v, with the lookup: %v", rootRead, c.lookup)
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

// statementsQuerier records the statements it is given and fails each.
type statementsQuerier struct {
	errQuerier
	statements *[]string
}

func (q statementsQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	*q.statements = append(*q.statements, sql)
	return q.errQuerier.Query(ctx, sql, args...)
}

// TestSearch_KeyLookupReadsNoIndexCatalog: a search whose rows a unique key's
// claims find reads them by id, which no index on the document serves, so it
// does not read which indexes exist. A search over the same field that covers
// no key does.
func TestSearch_KeyLookupReadsNoIndexCatalog(t *testing.T) {
	key := spi.UniqueKey{ID: "byCode", Fields: []string{"$.code"}, DateTypes: []spi.DateTypeSet{{}}}
	opts := spi.SearchOptions{ModelName: "orders", ModelVersion: "3", UniqueKeys: []spi.UniqueKey{key}, Limit: 10}
	byCode := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "code", Value: "A", Declared: []spi.DataType{spi.String}}
	sorted := opts
	sorted.OrderBy = []spi.OrderSpec{{Source: spi.SourceData, Path: "amount", Kind: spi.OrderNumeric}}
	noKey := opts
	noKey.UniqueKeys = nil
	for _, c := range []struct {
		name    string
		opts    spi.SearchOptions
		catalog bool
	}{
		{name: "KeyLookup", opts: opts},
		{name: "KeyLookupSorted", opts: sorted},
		{name: "NoKey", opts: noKey, catalog: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var statements []string
			q := statementsQuerier{errQuerier: errQuerier{err: errors.New("stop")}, statements: &statements}
			s := &entityStore{tenantID: "t1", indexes: &indexLookup{}}
			if _, err := s.runSearch(context.Background(), q, byCode, c.opts); err == nil {
				t.Fatal("the search ran no statement")
			}
			if len(statements) != 1 {
				t.Fatalf("statements = %q, want one", statements)
			}
			if got := statements[0] == indexColumnsQuery; got != c.catalog {
				t.Errorf("the first statement reads the indexes: %v, want %v: %s", got, c.catalog, statements[0])
			}
			if !c.catalog && !strings.Contains(statements[0], "unique_claims") {
				t.Errorf("the statement is not the key lookup: %s", statements[0])
			}
		})
	}
}
