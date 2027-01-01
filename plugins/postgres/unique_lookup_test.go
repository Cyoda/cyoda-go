package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	spitest "github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

func keyEq(path string, value any, declared ...spi.DataType) spi.Filter {
	return spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: path, Value: value, Declared: declared}
}

func oneKey(path string, dates ...spi.DataType) spi.UniqueKey {
	return spi.UniqueKey{ID: "k", Fields: []string{"$." + path}, DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(dates...)}}
}

// TestKeyLookup_UsesClaimsIndex: a search whose EQUALS leaves cover a unique
// key reads the key's claims through unique_claims_uq and probes the entities
// they name by id, instead of scanning the model's entities, outside a
// transaction and inside one, where the ids it wrote are probed too.
func TestKeyLookup_UsesClaimsIndex(t *testing.T) {
	const n = 20000
	factory := setupEntityTest(t)
	tenant := spi.TenantID("key-plan-tenant")
	mref := spi.ModelRef{EntityName: "key-plan", ModelVersion: "1"}
	key := oneKey("code")
	ctx := ctxWithTenant(tenant)
	spitest.EnsureLockedModel(t, factory, ctx, mref, key)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	if _, err := store.Save(ctx, &spi.Entity{
		Meta: spi.EntityMeta{ID: "k-0", ModelRef: mref},
		Data: []byte(`{"code":"c-0"}`),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// The other entities and their claims are copies of the saved one's rows,
	// with the code and the claim's signature (spi.ClaimToken's text token) of
	// their own: a Save each would take minutes, and the plan depends only on
	// the rows.
	pool := postgres.PoolForTest(factory)
	bg := context.Background()
	var cols []string
	rows, err := pool.Query(bg, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'entities' AND is_generated = 'NEVER'
		ORDER BY ordinal_position`)
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	selects := make([]string, len(cols))
	for i, c := range cols {
		switch c {
		case "entity_id":
			selects[i] = `'k-' || i`
		case "doc":
			selects[i] = `jsonb_build_object('code', 'c-' || i)`
		default:
			selects[i] = c
		}
	}
	if _, err := pool.Exec(bg, fmt.Sprintf(
		`INSERT INTO entities (%s) SELECT %s FROM entities, generate_series(1, %d) i WHERE tenant_id = $1 AND entity_id = 'k-0'`,
		strings.Join(cols, ", "), strings.Join(selects, ", "), n-1), string(tenant)); err != nil {
		t.Fatalf("copy entities: %v", err)
	}
	if _, err := pool.Exec(bg, fmt.Sprintf(
		`INSERT INTO unique_claims (tenant_id, model_name, model_version, key_id, signature, entity_id)
		 SELECT tenant_id, model_name, model_version, key_id, 's' || length('c-' || i) || ':c-' || i, 'k-' || i
		 FROM unique_claims, generate_series(1, %d) i WHERE tenant_id = $1 AND entity_id = 'k-0'`, n-1),
		string(tenant)); err != nil {
		t.Fatalf("copy claims: %v", err)
	}
	if _, err := pool.Exec(bg, "ANALYZE entities, unique_claims"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	filter := keyEq("code", "c-777", spi.String)
	opts := spi.SearchOptions{ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, Limit: 10, UniqueKeys: []spi.UniqueKey{key}}

	got, err := store.Search(ctx, filter, opts)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || got[0].Meta.ID != "k-777" {
		t.Fatalf("Search found %v, want [k-777]", idsOf(got))
	}

	conn, err := pool.Acquire(bg)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	for name, written := range map[string][]string{
		"OutsideTransaction": nil,
		"InsideTransaction":  {"k-1", "k-2", "new-1"},
	} {
		t.Run(name, func(t *testing.T) {
			q, args, err := postgres.SearchQueryForTest(tenant, filter, opts, written)
			if err != nil {
				t.Fatalf("search query: %v", err)
			}
			plan := explainPlan(t, bg, conn, q, args...)
			t.Logf("plan:\n%s", plan)
			if !strings.Contains(plan, "unique_claims_uq") {
				t.Errorf("the search does not read unique_claims_uq; plan:\n%s", plan)
			}
			// The entities are probed by id, not walked over the model.
			if !strings.Contains(plan, "entities_pkey") || strings.Contains(plan, "idx_entities_model_entity_id") ||
				strings.Contains(plan, "entities_state_idx") || strings.Contains(plan, "Seq Scan on entities") {
				t.Errorf("the search does not probe entities by id; plan:\n%s", plan)
			}
		})
	}
}

// TestKeyLookup_StaleDefinitions: a node that missed a change of the model's
// unique keys gives the definitions it has cached. The claims are those of the
// stored definitions, so the search uses these and finds every match.
func TestKeyLookup_StaleDefinitions(t *testing.T) {
	stale := oneKey("a")
	for name, stored := range map[string][]spi.UniqueKey{
		"SameIDOtherField": {oneKey("b")},
		"KeyRemoved":       nil,
	} {
		t.Run(name, func(t *testing.T) {
			factory := setupEntityTest(t)
			ctx := ctxWithTenant("key-stale-tenant")
			mref := spi.ModelRef{EntityName: "key-stale", ModelVersion: "1"}
			spitest.EnsureLockedModel(t, factory, ctx, mref, stored...)
			store, err := factory.EntityStore(ctx)
			if err != nil {
				t.Fatalf("EntityStore: %v", err)
			}
			if _, err := store.Save(ctx, &spi.Entity{
				Meta: spi.EntityMeta{ID: "e", ModelRef: mref},
				Data: []byte(`{"a":"x","b":"y"}`),
			}); err != nil {
				t.Fatalf("Save: %v", err)
			}
			got, err := store.Search(ctx, keyEq("a", "x", spi.String), spi.SearchOptions{
				ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, Limit: 10, UniqueKeys: []spi.UniqueKey{stale}})
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if ids := orderedIDs(got); !reflect.DeepEqual(ids, []string{"e"}) {
				t.Errorf("Search found %v, want [e]", ids)
			}
		})
	}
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

// TestKeyLookup_SameRowsAsScan: a search answered through a key's claims
// returns the rows, in the order, the same search returns without the keys.
func TestKeyLookup_SameRowsAsScan(t *testing.T) {
	factory := setupEntityTest(t)
	tenant := spi.TenantID("key-rows-tenant")
	ctx := ctxWithTenant(tenant)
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
					continue
				}
				if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: mref}, Data: []byte(s.data)}); err != nil {
					t.Fatalf("Save %s: %v", id, err)
				}
			}
			limit := c.limit
			if limit == 0 {
				limit = 100
			}
			opts := spi.SearchOptions{ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, Limit: limit, OrderBy: c.order}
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
			q, _, err := postgres.SearchQueryForTest(tenant, c.filter, keyed, nil)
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

// TestKeyLookup_SavepointRollback: a transaction that saves a holder, moves
// its value after a savepoint and rolls back to it finds the holder again,
// whose claim it has not committed.
func TestKeyLookup_SavepointRollback(t *testing.T) {
	factory, tm := setupEntityTestWithTM(t)
	tenant := spi.TenantID("key-savepoint-tenant")
	mref := spi.ModelRef{EntityName: "key-savepoint", ModelVersion: "1"}
	key := oneKey("code")
	ctx := ctxWithTenant(tenant)
	spitest.EnsureLockedModel(t, factory, ctx, mref, key)

	txID, txCtx := postgres.BeginGuardedForTest(t, tm, ctx)
	store, err := factory.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	save := func(code string) {
		t.Helper()
		if _, err := store.Save(txCtx, &spi.Entity{
			Meta: spi.EntityMeta{ID: "holder", ModelRef: mref},
			Data: []byte(`{"code":"` + code + `"}`),
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	search := func(code string) []string {
		t.Helper()
		got, err := store.Search(txCtx, keyEq("code", code, spi.String), spi.SearchOptions{
			ModelName: mref.EntityName, ModelVersion: mref.ModelVersion, Limit: 10, UniqueKeys: []spi.UniqueKey{key},
		})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		return idsOf(got)
	}

	save("A")
	sp, err := tm.Savepoint(txCtx, txID)
	if err != nil {
		t.Fatalf("Savepoint: %v", err)
	}
	save("B")
	if got := search("B"); !reflect.DeepEqual(got, []string{"holder"}) {
		t.Fatalf("after the move, B finds %v, want [holder]", got)
	}
	if err := tm.RollbackToSavepoint(txCtx, txID, sp); err != nil {
		t.Fatalf("RollbackToSavepoint: %v", err)
	}
	if got := search("A"); !reflect.DeepEqual(got, []string{"holder"}) {
		t.Errorf("after the rollback, A finds %v, want [holder]", got)
	}
	if got := search("B"); len(got) != 0 {
		t.Errorf("after the rollback, B finds %v, want none", got)
	}
}
