package sqlite_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	spitest "github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

func keyEq(path string, value any, declared ...spi.DataType) spi.Filter {
	return spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: path, Value: value, Declared: declared}
}

func oneKey(path string, dates ...spi.DataType) spi.UniqueKey {
	return spi.UniqueKey{ID: "k", Fields: []string{"$." + path}, DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(dates...)}}
}

// orderedIDs are the ids of es in their order.
func orderedIDs(es []*spi.Entity) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Meta.ID)
	}
	return out
}

// keyStep writes one entity outside a transaction: a save of data, or a
// delete when data is "".
type keyStep struct {
	id, data string
}

// newKeyFactory is a fresh store factory on a test clock.
func newKeyFactory(t *testing.T) (*sqlite.StoreFactory, *sqlite.TestClock) {
	t.Helper()
	clock := sqlite.NewTestClock()
	factory, err := sqlite.NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "keys.db"), sqlite.WithClock(clock))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	t.Cleanup(func() { _ = factory.Close() })
	return factory, clock
}

// TestKeyLookup_SameRowsAsScan: a search answered through a key's claims
// returns the rows, in the order, the same search returns without the keys.
func TestKeyLookup_SameRowsAsScan(t *testing.T) {
	factory, clock := newKeyFactory(t)
	tenant := spi.TenantID("key-rows-tenant")
	ctx := testCtx(string(tenant))
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	composite := spi.UniqueKey{ID: "ab", Fields: []string{"$.a", "$.b"}, DateTypes: []spi.DateTypeSet{{}, {}}}
	cases := []struct {
		name   string
		key    spi.UniqueKey
		steps  []keyStep
		filter spi.Filter
		limit  int
		order  []spi.OrderSpec
		pit    bool // the search is at the current time, given as a point in time
		want   []string
		err    error
		lookup bool // the search reads the key's claims
	}{
		{name: "Holder", lookup: true, key: oneKey("code"),
			steps:  []keyStep{{"a", `{"code":"A"}`}, {"b", `{"code":"B"}`}},
			filter: keyEq("code", "A", spi.String), want: []string{"a"}},
		{name: "HolderDeleted", lookup: true, key: oneKey("code"),
			steps:  []keyStep{{"a", `{"code":"A"}`}, {"b", `{"code":"B"}`}, {"a", ""}},
			filter: keyEq("code", "A", spi.String)},
		{name: "ValueMoved", lookup: true, key: oneKey("code"),
			steps:  []keyStep{{"a", `{"code":"A"}`}, {"b", `{"code":"B"}`}, {"a", `{"code":"C"}`}, {"b", `{"code":"A"}`}},
			filter: keyEq("code", "A", spi.String), want: []string{"b"}},
		{name: "PointInTime", key: oneKey("code"), pit: true,
			steps:  []keyStep{{"a", `{"code":"A"}`}, {"b", `{"code":"B"}`}},
			filter: keyEq("code", "A", spi.String), want: []string{"a"}},
		{name: "NumberSpelling", lookup: true, key: oneKey("n"),
			steps:  []keyStep{{"a", `{"n":42}`}, {"b", `{"n":43}`}},
			filter: keyEq("n", json.Number("4.2e1"), spi.Integer), want: []string{"a"}},
		{name: "NumberNotText", lookup: true, key: oneKey("v"),
			steps:  []keyStep{{"a", `{"v":42}`}, {"b", `{"v":"42"}`}},
			filter: keyEq("v", json.Number("42"), spi.Integer, spi.String), want: []string{"a"}},
		{name: "TextNotNumber", lookup: true, key: oneKey("v"),
			steps:  []keyStep{{"a", `{"v":42}`}, {"b", `{"v":"42"}`}},
			filter: keyEq("v", "42", spi.Integer, spi.String), want: []string{"b"}},
		{name: "ZonedSpelling", lookup: true, key: oneKey("d", spi.ZonedDateTime),
			steps:  []keyStep{{"a", `{"d":"2024-01-01T00:00:00Z"}`}, {"b", `{"d":"2024-01-02T00:00:00Z"}`}},
			filter: keyEq("d", "2024-01-01T01:00:00+01:00", spi.ZonedDateTime), want: []string{"a"}},
		{name: "LocalTimeSpelling", lookup: true, key: oneKey("d", spi.LocalTime),
			steps:  []keyStep{{"a", `{"d":"10:00"}`}, {"b", `{"d":"11:00"}`}},
			filter: keyEq("d", "10:00:00", spi.LocalTime), want: []string{"a"}},
		{name: "DateAsDate", lookup: true, key: oneKey("d", spi.LocalDate),
			steps:  []keyStep{{"a", `{"d":"2024-06-01"}`}, {"b", `{"d":"hello"}`}},
			filter: keyEq("d", "2024-06-01", spi.LocalDate, spi.String), want: []string{"a"}},
		{name: "TextAsText", lookup: true, key: oneKey("d", spi.LocalDate),
			steps:  []keyStep{{"a", `{"d":"2024-06-01"}`}, {"b", `{"d":"hello"}`}},
			filter: keyEq("d", "hello", spi.LocalDate, spi.String), want: []string{"b"}},
		{name: "WideExponent", lookup: true, key: oneKey("n"),
			steps:  []keyStep{{"a", `{"n":10e6144}`}, {"b", `{"n":1e6144}`}},
			filter: keyEq("n", json.Number("1e6145"), spi.UnboundInteger), want: []string{"a"}},
		{name: "SixtyFiveDigits", key: oneKey("n"),
			steps:  []keyStep{{"a", `{"n":1}`}},
			filter: keyEq("n", json.Number("1"+strings.Repeat("0", 63)+"1"), spi.UnboundInteger)},
		{name: "HugeExponent", key: oneKey("n"),
			steps:  []keyStep{{"a", `{"n":1}`}},
			filter: keyEq("n", json.Number("1e2000000000"), spi.UnboundInteger)},
		{name: "NulOperand", key: oneKey("code"),
			steps:  []keyStep{{"a", `{"code":"ab"}`}},
			filter: keyEq("code", "a\x00b", spi.String)},
		{name: "CompositeCovered", lookup: true, key: composite,
			steps: []keyStep{{"a", `{"a":"1","b":"x"}`}, {"b", `{"a":"1","b":"y"}`}, {"c", `{"a":"2","b":"x"}`}},
			filter: spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{
				keyEq("a", "1", spi.String), keyEq("b", "x", spi.String)}},
			want: []string{"a"}},
		{name: "CompositePartial", key: composite,
			steps:  []keyStep{{"a", `{"a":"1","b":"x"}`}, {"b", `{"a":"1","b":"y"}`}, {"c", `{"a":"2","b":"x"}`}},
			filter: spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{keyEq("a", "1", spi.String)}},
			order:  []spi.OrderSpec{{Path: "b", Source: spi.SourceData, Kind: spi.OrderText, Desc: true}},
			want:   []string{"b", "a"}},
		{name: "CompositePartialOverLimit", key: composite,
			steps:  []keyStep{{"a", `{"a":"1","b":"x"}`}, {"b", `{"a":"1","b":"y"}`}},
			filter: spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{keyEq("a", "1", spi.String)}},
			limit:  1, err: spi.ErrSearchResultLimitExceeded},
		{name: "LimitWithOrder", lookup: true, key: oneKey("code"),
			steps:  []keyStep{{"a", `{"code":"A","rank":2}`}, {"b", `{"code":"B","rank":1}`}},
			filter: keyEq("code", "A", spi.String), limit: 1,
			order: []spi.OrderSpec{{Path: "rank", Source: spi.SourceData, Kind: spi.OrderNumeric}},
			want:  []string{"a"}},
		{name: "KeyAndOtherLeaf", lookup: true, key: oneKey("code"),
			steps: []keyStep{{"a", `{"code":"A","rank":2}`}, {"b", `{"code":"B","rank":2}`}},
			filter: spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{
				keyEq("code", "A", spi.String), keyEq("rank", json.Number("3"), spi.Integer)}}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mref := spi.ModelRef{EntityName: fmt.Sprintf("key-rows-%d", i), ModelVersion: "1"}
			spitest.EnsureLockedModel(t, factory, ctx, mref, c.key)
			for _, s := range c.steps {
				id := mref.EntityName + "-" + s.id
				if s.data == "" {
					if err := store.Delete(ctx, id); err != nil {
						t.Fatalf("Delete %s: %v", id, err)
					}
				} else if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: mref}, Data: []byte(s.data)}); err != nil {
					t.Fatalf("Save %s: %v", id, err)
				}
				clock.Advance(time.Millisecond)
			}
			limit := c.limit
			if limit == 0 {
				limit = 100
			}
			opts := spi.SearchOptions{ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, Limit: limit, OrderBy: c.order}
			if c.pit {
				at := clock.Now()
				opts.PointInTime = &at
			}
			search := func(keys []spi.UniqueKey) []string {
				t.Helper()
				o := opts
				o.UniqueKeys = keys
				got, err := store.Search(ctx, c.filter, o)
				if c.err != nil {
					if !errors.Is(err, c.err) {
						t.Fatalf("Search (keys %v): err = %v, want %v", keys != nil, err, c.err)
					}
					return []string{}
				}
				if err != nil {
					t.Fatalf("Search (keys %v): %v", keys != nil, err)
				}
				return orderedIDs(got)
			}
			want := []string{}
			for _, w := range c.want {
				want = append(want, mref.EntityName+"-"+w)
			}
			// Whether the search with the keys reads the claims, so a case
			// cannot pass because the lookup was never used.
			keyed := opts
			keyed.UniqueKeys = []spi.UniqueKey{c.key}
			q, _, err := sqlite.CommittedSearchQueryForTest(factory, tenant, c.filter, keyed)
			if err != nil {
				t.Fatalf("search query: %v", err)
			}
			if got := strings.Contains(q, "unique_claims"); got != c.lookup {
				t.Errorf("the search reads the claims: %v, want %v", got, c.lookup)
			}
			scan := search(nil)
			lookup := search([]spi.UniqueKey{c.key})
			if !reflect.DeepEqual(scan, want) {
				t.Errorf("without the keys: %v, want %v", scan, want)
			}
			if !reflect.DeepEqual(lookup, scan) {
				t.Errorf("with the keys: %v, without: %v", lookup, scan)
			}
		})
	}
}

// TestKeyLookup_NotInTx: inside a transaction a search does not read the
// claims. The transaction reads committed rows as of its snapshot, and the
// claims name the current holders: a value moved by a later commit would
// point at its new holder and miss the entity that held it at the snapshot.
func TestKeyLookup_NotInTx(t *testing.T) {
	factory, clock := newKeyFactory(t)
	tenant := spi.TenantID("key-tx-tenant")
	ctx := testCtx(string(tenant))
	mref := spi.ModelRef{EntityName: "key-tx", ModelVersion: "1"}
	key := oneKey("code")
	spitest.EnsureLockedModel(t, factory, ctx, mref, key)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	tm, err := factory.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	save := func(id, code string) {
		t.Helper()
		if _, err := store.Save(ctx, &spi.Entity{
			Meta: spi.EntityMeta{ID: id, ModelRef: mref},
			Data: []byte(`{"code":"` + code + `"}`),
		}); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
		clock.Advance(time.Millisecond)
	}
	save("a", "X")
	save("b", "Z")

	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tm.Rollback(ctx, txID) }()
	if _, err := store.Get(txCtx, "a"); err != nil { // pins the snapshot: a holds X
		t.Fatalf("Get: %v", err)
	}
	clock.Advance(time.Millisecond)
	save("a", "Y")
	save("b", "X")

	opts := spi.SearchOptions{ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, Limit: 10, UniqueKeys: []spi.UniqueKey{key}}
	got, err := store.Search(txCtx, keyEq("code", "X", spi.String), opts)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if ids := orderedIDs(got); !reflect.DeepEqual(ids, []string{"a"}) {
		t.Errorf("in the transaction, X finds %v, want [a] (the snapshot's holder)", ids)
	}
}

// TestKeyLookup_UsesClaimsIndex: the statement of a search whose EQUALS
// leaves cover a unique key reads the key's claims through unique_claims_uq
// and probes the entities they name by id, both when it is ordered by entity
// id (idx_entities_model_id serves the order) and when it is
// late-materialised for another order.
func TestKeyLookup_UsesClaimsIndex(t *testing.T) {
	factory, _ := newKeyFactory(t)
	tenant := spi.TenantID("key-plan-tenant")
	ctx := testCtx(string(tenant))
	mref := spi.ModelRef{EntityName: "key-plan", ModelVersion: "1"}
	key := oneKey("code")
	spitest.EnsureLockedModel(t, factory, ctx, mref, key)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for i := 0; i < 20; i++ {
		if _, err := store.Save(ctx, &spi.Entity{
			Meta: spi.EntityMeta{ID: fmt.Sprintf("k-%d", i), ModelRef: mref},
			Data: []byte(fmt.Sprintf(`{"code":"c-%d","rank":%d}`, i, i)),
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}

	filter := keyEq("code", "c-7", spi.String)
	db := sqlite.DBForTest(factory)
	for name, order := range map[string][]spi.OrderSpec{
		"EntityIDOrder":    nil,
		"LateMaterialised": {{Path: "rank", Source: spi.SourceData, Kind: spi.OrderNumeric}},
	} {
		t.Run(name, func(t *testing.T) {
			opts := spi.SearchOptions{ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, Limit: 10,
				OrderBy: order, UniqueKeys: []spi.UniqueKey{key}}
			got, err := store.Search(ctx, filter, opts)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if ids := orderedIDs(got); !reflect.DeepEqual(ids, []string{"k-7"}) {
				t.Fatalf("Search found %v, want [k-7]", ids)
			}
			q, args, err := sqlite.CommittedSearchQueryForTest(factory, tenant, filter, opts)
			if err != nil {
				t.Fatalf("search query: %v", err)
			}
			plan := explainQueryPlan(t, db, q, args...)
			t.Logf("plan: %s", plan)
			// Every column of the index, the signature included, is searched:
			// a search on a prefix of it would read every claim of the model.
			if !strings.Contains(plan, "SEARCH unique_claims USING INDEX unique_claims_uq (tenant_id=? AND model_name=? AND model_version=? AND key_id=? AND signature=?)") {
				t.Errorf("the search does not read unique_claims_uq on all its columns; plan: %s", plan)
			}
			// The entities are probed by the ids the claims name, not walked
			// over the model.
			if !strings.Contains(plan, "SEARCH entities USING INDEX idx_entities_model_id (tenant_id=? AND model_name=? AND model_version=? AND entity_id=?)") {
				t.Errorf("the search does not probe entities by id; plan: %s", plan)
			}
		})
	}
}
