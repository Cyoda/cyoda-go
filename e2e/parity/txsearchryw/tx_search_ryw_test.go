package txsearchryw

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	spitest "github.com/cyoda/cyoda-go-spi/spitest"
	"github.com/google/uuid"

	"github.com/cyoda/cyoda-go/plugins/memory"
	_ "github.com/cyoda/cyoda-go/plugins/postgres" // registers the postgres plugin
	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// personRef is the model every scenario operates on. Storage saves an entity
// only into a LOCKED model, so each backend's open() stores it LOCKED.
var personRef = spi.ModelRef{EntityName: "txperson", ModelVersion: "1"}

// cityBerlin is the canonical pushable predicate reused across scenarios.
var cityBerlin = spi.Filter{Op: spi.FilterEq, Path: "city", Source: spi.SourceData, Value: "Berlin", Declared: []spi.DataType{spi.String}}

// backend is one storage plugin under test. open() returns a FRESH, isolated
// factory plus a committed (non-tx) tenant context and a cleanup func that
// closes the factory. Each scenario opens its own harness so scenarios never
// share state, and registers cleanup with t.Cleanup: begin's rollbacks,
// registered after it, then run before the factory closes, which waits for
// the connections a transaction holds.
type backend struct {
	name string
	open func(t *testing.T) (spi.StoreFactory, context.Context, func())
}

// backends returns the list of in-tree backends to run the identical RYW
// scenario against. Postgres is included only when a container came up.
func backends(t *testing.T) []backend {
	t.Helper()
	bs := []backend{
		{
			name: "memory",
			open: func(t *testing.T) (spi.StoreFactory, context.Context, func()) {
				f := memory.NewStoreFactory()
				return f, tenantCtx(uuid.NewString()), func() { _ = f.Close() }
			},
		},
		{
			name: "sqlite",
			open: func(t *testing.T) (spi.StoreFactory, context.Context, func()) {
				dbPath := filepath.Join(t.TempDir(), "txryw.db")
				f, err := sqlite.NewStoreFactoryForTest(context.Background(), dbPath)
				if err != nil {
					t.Fatalf("sqlite factory: %v", err)
				}
				return f, tenantCtx(uuid.NewString()), func() { _ = f.Close() }
			},
		},
	}
	if pgURL != "" {
		bs = append(bs, backend{
			name: "postgres",
			open: func(t *testing.T) (spi.StoreFactory, context.Context, func()) {
				// Shared database; a unique tenant per open isolates scenarios.
				env := map[string]string{"CYODA_POSTGRES_URL": pgURL, "CYODA_POSTGRES_MIN_CONNS": "0"}
				p, ok := spi.GetPlugin("postgres")
				if !ok {
					t.Fatal("postgres plugin not registered")
				}
				f, err := p.NewFactory(context.Background(), func(k string) string { return env[k] })
				if err != nil {
					t.Fatalf("postgres factory: %v", err)
				}
				return f, tenantCtx(uuid.NewString()), func() { _ = f.Close() }
			},
		})
	}
	for i := range bs {
		open := bs[i].open
		bs[i].open = func(t *testing.T) (spi.StoreFactory, context.Context, func()) {
			f, ctx, cleanup := open(t)
			spitest.EnsureLockedModel(t, f, ctx, personRef)
			return f, ctx, cleanup
		}
	}
	return bs
}

// tenantCtx builds a committed (non-tx) context bound to the given tenant.
func tenantCtx(tenant string) context.Context {
	return spi.WithUserContext(context.Background(), &spi.UserContext{
		UserID:   "txryw-user",
		UserName: "txryw",
		Tenant:   spi.Tenant{ID: spi.TenantID(tenant), Name: "txryw-tenant"},
		Roles:    []string{"ROLE_USER"},
	})
}

// ent builds a person entity with an explicit id and raw JSON data. Explicit
// ids are what make invariant #5 (delete-then-save same id) and deterministic
// entity_id tiebreak ordering expressible — the whole reason this test is
// store-level rather than HTTP.
func ent(id, data string) *spi.Entity {
	return &spi.Entity{
		Meta: spi.EntityMeta{ID: id, ModelRef: personRef, State: "NEW"},
		Data: []byte(data),
	}
}

// testSearchLimit bounds every plugin Search call this suite makes directly
// (bypassing search.SearchService.Search, which normally resolves a
// caller-omitted limit before calling). EntityStore.Search's contract
// requires Limit >= 1 — Limit <= 0 is a contract violation the
// implementation MUST reject (see the Search doc comment) — so every
// scenario needs an explicit bound. Comfortably above the largest seeded
// set any scenario in this file uses (a handful of rows) without being
// close enough to the bounded-or-fail assertions (runTiebreakOrder's
// Limit: 3/4 over 4 matches) to interact with them.
const testSearchLimit = 1000

func opts() spi.SearchOptions {
	return spi.SearchOptions{ModelName: personRef.EntityName, ModelVersion: personRef.ModelVersion, Limit: testSearchLimit}
}

// idsSorted returns the entity ids of a result slice, sorted (for id-set
// comparison independent of return order).
func idsSorted(es []*spi.Entity) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Meta.ID)
	}
	sort.Strings(out)
	return out
}

// idsInOrder returns the entity ids of a result slice in the order returned
// (for ordered/pagination assertions).
func idsInOrder(es []*spi.Entity) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Meta.ID)
	}
	return out
}

// begin opens a transaction on the factory and returns the tx-scoped store,
// tx context, and a rollback cleanup.
func begin(t *testing.T, f spi.StoreFactory, baseCtx context.Context) (spi.EntityStore, context.Context) {
	t.Helper()
	tm, err := f.TransactionManager(baseCtx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	txID, txCtx, err := tm.Begin(baseCtx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	t.Cleanup(func() { _ = tm.Rollback(txCtx, txID) })
	store, err := f.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore(tx): %v", err)
	}
	return store, txCtx
}

// latestCommittedTime returns the newest server-stamped LastModifiedDate among
// the committed entities of personRef — a point-in-time boundary expressed on
// the backend's own clock rather than the test process's.
func latestCommittedTime(t *testing.T, f spi.StoreFactory, baseCtx context.Context) time.Time {
	t.Helper()
	store, err := f.EntityStore(baseCtx)
	if err != nil {
		t.Fatalf("EntityStore(latestCommittedTime): %v", err)
	}
	all := drainAll(t, store, baseCtx, nil)
	if len(all) == 0 {
		t.Fatal("latestCommittedTime: no committed entities")
	}
	latest := all[0].Meta.LastModifiedDate
	for _, e := range all[1:] {
		if e.Meta.LastModifiedDate.After(latest) {
			latest = e.Meta.LastModifiedDate
		}
	}
	if latest.IsZero() {
		t.Fatal("latestCommittedTime: LastModifiedDate not populated by the backend")
	}
	return latest
}

// drainAll reads every entity of personRef through Iterate with a zero-value
// filter. Parity suites cannot import cyoda-go internals, so this is the
// local twin of internal/common/commontest.DrainAll.
func drainAll(t *testing.T, store spi.EntityStore, ctx context.Context, asAt *time.Time) []*spi.Entity {
	t.Helper()
	it, err := store.Iterate(ctx, personRef, spi.Filter{}, spi.IterateOptions{PointInTime: asAt})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	var out []*spi.Entity
	for it.Next() {
		out = append(out, it.Entity())
	}
	if err := it.Close(); err != nil {
		t.Fatalf("Iterate Close: %v", err)
	}
	if err := it.Err(); err != nil {
		t.Fatalf("Iterate Err: %v", err)
	}
	return out
}

// seed saves the committed baseline through a fresh (non-tx) store.
func seed(t *testing.T, f spi.StoreFactory, baseCtx context.Context, rows ...*spi.Entity) {
	t.Helper()
	store, err := f.EntityStore(baseCtx)
	if err != nil {
		t.Fatalf("EntityStore(seed): %v", err)
	}
	for _, r := range rows {
		if _, err := store.Save(baseCtx, r); err != nil {
			t.Fatalf("seed Save %s: %v", r.Meta.ID, err)
		}
	}
}

// assertRYWOracle is the oracle: an in-tx Search must return exactly the
// id-set (and per-id data) that an unfiltered in-tx Iterate +
// spi.Prepare(filter).Match produces for the same tx state — computed
// through the SAME tx-scoped store, so the comparison is a real cross-check,
// not a tautology.
//
// It is a WEAKER cross-check than it was. The oracle read the model through
// GetAll, a structurally separate path from Search; with GetAll gone it reads
// through Iterate, which on memory shares the merge/snapshot machinery Search
// uses. A defect in that shared machinery can now move both sides of the
// comparison together. What still catches it is the hardcoded expectation
// each scenario carries — the wantPresent/wantAbsent id-sets below are the
// cross-backend contract, and they are written out, not derived. Read the two
// together: the oracle checks Search against the store's own view, the
// hardcoded sets check that view against the contract.
func assertRYWOracle(t *testing.T, store spi.EntityStore, txCtx context.Context, filter spi.Filter, o spi.SearchOptions) []*spi.Entity {
	t.Helper()
	all := drainAll(t, store, txCtx, nil)
	prepared, err := spi.Prepare(filter)
	if err != nil {
		t.Fatalf("spi.Prepare(filter): %v", err)
	}
	wantIDs := []string{}
	wantData := map[string]string{}
	for _, e := range all {
		if prepared.Match(e.Data, e.Meta) {
			wantIDs = append(wantIDs, e.Meta.ID)
			wantData[e.Meta.ID] = string(e.Data)
		}
	}
	sort.Strings(wantIDs)

	got, err := store.Search(txCtx, filter, o)
	if err != nil {
		t.Fatalf("Search(tx): %v", err)
	}
	gotIDs := idsSorted(got)
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("RYW oracle mismatch: Search=%v, Iterate+Prepare.Match=%v", gotIDs, wantIDs)
	}
	for _, e := range got {
		if wd, ok := wantData[e.Meta.ID]; ok && string(e.Data) != wd {
			t.Errorf("id %s data mismatch: Search=%s Iterate=%s", e.Meta.ID, e.Data, wd)
		}
	}
	return got
}

// TestTxSearchRYW runs the identical in-transaction RYW search scenario against
// every in-tree backend. All backends must produce identical results; the
// hardcoded expected id-sets/sequences ARE the cross-backend contract.
func TestTxSearchRYW(t *testing.T) {
	for _, b := range backends(t) {
		b := b
		t.Run(b.name, func(t *testing.T) {
			t.Run("CoreMatrix", func(t *testing.T) { runCoreMatrix(t, b) })
			t.Run("TiebreakOrder", func(t *testing.T) { runTiebreakOrder(t, b) })
			t.Run("NullsLastOrder", func(t *testing.T) { runNullsLastOrder(t, b) })
			t.Run("InTxPITCommittedOnly", func(t *testing.T) { runInTxPIT(t, b) })
		})
	}
	if pgURL == "" {
		t.Log("postgres backend skipped (no container); memory+sqlite verified")
	}
}

// runCoreMatrix covers invariants 1-6: created-in-T present, committed updated
// out-of-match absent, committed match untouched present, deleted-in-T absent,
// delete-then-save same id present (buffered), positive supersession appears
// exactly once as the buffered version.
func runCoreMatrix(t *testing.T, b backend) {
	f, baseCtx, cleanup := b.open(t)
	t.Cleanup(cleanup)

	// Committed Berlin matches (+ one Munich non-match control).
	seed(t, f, baseCtx,
		ent("u1_untouched", `{"city":"Berlin","note":"committed"}`),
		ent("u2_updateout", `{"city":"Berlin","note":"committed"}`),
		ent("u3_delete", `{"city":"Berlin","note":"committed"}`),
		ent("u4_delsave", `{"city":"Berlin","note":"committed"}`),
		ent("u5_supersede", `{"city":"Berlin","note":"committed"}`),
		ent("u6_munich", `{"city":"Munich","note":"committed"}`),
	)

	store, txCtx := begin(t, f, baseCtx)

	// (1) create a new matching entity in T.
	if _, err := store.Save(txCtx, ent("u7_new", `{"city":"Berlin","note":"buffered-new"}`)); err != nil {
		t.Fatalf("create u7_new: %v", err)
	}
	// (2) update a committed match out of the predicate.
	if _, err := store.Save(txCtx, ent("u2_updateout", `{"city":"Munich","note":"buffered-out"}`)); err != nil {
		t.Fatalf("update-out u2: %v", err)
	}
	// (4) delete a committed match.
	if err := store.Delete(txCtx, "u3_delete"); err != nil {
		t.Fatalf("delete u3: %v", err)
	}
	// (5) delete-then-save the SAME id (still matching) — the Task-7 invariant.
	if err := store.Delete(txCtx, "u4_delsave"); err != nil {
		t.Fatalf("delete u4: %v", err)
	}
	if _, err := store.Save(txCtx, ent("u4_delsave", `{"city":"Berlin","note":"buffered-resurrected"}`)); err != nil {
		t.Fatalf("re-save u4: %v", err)
	}
	// (6) positive supersession: re-save a committed match, still matching.
	if _, err := store.Save(txCtx, ent("u5_supersede", `{"city":"Berlin","note":"buffered-superseded"}`)); err != nil {
		t.Fatalf("supersede u5: %v", err)
	}

	got := assertRYWOracle(t, store, txCtx, cityBerlin, opts())

	// Hardcoded RYW-semantics oracle (independent of the Search implementation).
	wantPresent := []string{"u1_untouched", "u4_delsave", "u5_supersede", "u7_new"}
	if gotIDs := idsSorted(got); !reflect.DeepEqual(gotIDs, wantPresent) {
		t.Fatalf("CoreMatrix present-set = %v, want %v", gotIDs, wantPresent)
	}

	// (5)/(6): resurrected + superseded appear exactly once, as the buffered version.
	byID := map[string][]*spi.Entity{}
	for _, e := range got {
		byID[e.Meta.ID] = append(byID[e.Meta.ID], e)
	}
	if hits := byID["u4_delsave"]; len(hits) != 1 {
		t.Fatalf("delete-then-save u4 must appear exactly once, got %d", len(hits))
	} else if string(hits[0].Data) != `{"city":"Berlin","note":"buffered-resurrected"}` {
		t.Errorf("delete-then-save u4 must be the buffered version, got %s", hits[0].Data)
	}
	if hits := byID["u5_supersede"]; len(hits) != 1 {
		t.Fatalf("supersession u5 must appear exactly once, got %d", len(hits))
	} else if string(hits[0].Data) != `{"city":"Berlin","note":"buffered-superseded"}` {
		t.Errorf("supersession u5 must be the buffered version, got %s", hits[0].Data)
	}
}

// runTiebreakOrder covers invariant 7 (tiebreak arm): a buffered add ties
// three committed rows on the only explicit sort key (rank) and interleaves
// at the entity_id tiebreak boundary, identically across backends. Direct
// search is now bounded-or-fail (no Offset in spi.SearchOptions; Limit caps
// the matched set rather than paging it), so the old offset/limit page
// assertion is gone; Limit is instead exercised as a cap over these same
// four tied rows.
func runTiebreakOrder(t *testing.T, b backend) {
	f, baseCtx, cleanup := b.open(t)
	t.Cleanup(cleanup)

	// All rank=5 → the explicit key ties everything; entity_id breaks the tie.
	seed(t, f, baseCtx,
		ent("p1", `{"city":"Berlin","rank":5}`),
		ent("p3", `{"city":"Berlin","rank":5}`),
		ent("p5", `{"city":"Berlin","rank":5}`),
	)
	store, txCtx := begin(t, f, baseCtx)
	// Buffered add ties on rank; its id (p2) interleaves between p1 and p3.
	if _, err := store.Save(txCtx, ent("p2", `{"city":"Berlin","rank":5}`)); err != nil {
		t.Fatalf("buffered add p2: %v", err)
	}

	order := []spi.OrderSpec{{Path: "rank", Source: spi.SourceData, Kind: spi.OrderNumeric}}

	// Full ordered set: all rank=5 → pure entity_id-asc tiebreak.
	full, err := store.Search(txCtx, cityBerlin, spi.SearchOptions{
		ModelName: personRef.EntityName, ModelVersion: personRef.ModelVersion, OrderBy: order, Limit: testSearchLimit,
	})
	if err != nil {
		t.Fatalf("Search(full): %v", err)
	}
	if got := idsInOrder(full); !reflect.DeepEqual(got, []string{"p1", "p2", "p3", "p5"}) {
		t.Fatalf("tiebreak full order = %v, want [p1 p2 p3 p5]", got)
	}

	// Limit below the merged (committed + buffered) count → bounded-or-fail,
	// not a truncated page. This is the only cross-backend assertion that an
	// in-tx buffered add pushing the merged count over the cap fails
	// identically everywhere; per-plugin tests cover the same case but not
	// from this shared table.
	_, err = store.Search(txCtx, cityBerlin, spi.SearchOptions{
		ModelName: personRef.EntityName, ModelVersion: personRef.ModelVersion,
		OrderBy: order, Limit: 3,
	})
	if !errors.Is(err, spi.ErrSearchResultLimitExceeded) {
		t.Fatalf("Search(limit=3) over 4 matches: err = %v, want ErrSearchResultLimitExceeded", err)
	}

	// Limit exactly at the merged count → succeeds, same order as unbounded.
	atLimit, err := store.Search(txCtx, cityBerlin, spi.SearchOptions{
		ModelName: personRef.EntityName, ModelVersion: personRef.ModelVersion,
		OrderBy: order, Limit: 4,
	})
	if err != nil {
		t.Fatalf("Search(limit=4): %v", err)
	}
	if got := idsInOrder(atLimit); !reflect.DeepEqual(got, []string{"p1", "p2", "p3", "p5"}) {
		t.Fatalf("tiebreak limit=4 order = %v, want [p1 p2 p3 p5]", got)
	}
}

// runNullsLastOrder covers invariant 7 (NULLS-LAST arm): a committed row with
// no sort-key value sorts last in both directions, and a buffered add lands
// adjacent to it under an explicit OrderBy. Identical across backends.
func runNullsLastOrder(t *testing.T, b backend) {
	f, baseCtx, cleanup := b.open(t)
	t.Cleanup(cleanup)

	seed(t, f, baseCtx,
		ent("n1", `{"city":"Berlin","score":10}`),
		ent("n3_null", `{"city":"Berlin"}`), // no score → sorts last
	)
	store, txCtx := begin(t, f, baseCtx)
	// Buffered add with a score; sits adjacent to the NULL row under asc.
	if _, err := store.Save(txCtx, ent("n2", `{"city":"Berlin","score":20}`)); err != nil {
		t.Fatalf("buffered add n2: %v", err)
	}

	asc := []spi.OrderSpec{{Path: "score", Source: spi.SourceData, Kind: spi.OrderNumeric}}
	got, err := store.Search(txCtx, cityBerlin, spi.SearchOptions{
		ModelName: personRef.EntityName, ModelVersion: personRef.ModelVersion, OrderBy: asc, Limit: testSearchLimit,
	})
	if err != nil {
		t.Fatalf("Search(asc): %v", err)
	}
	if seq := idsInOrder(got); !reflect.DeepEqual(seq, []string{"n1", "n2", "n3_null"}) {
		t.Fatalf("nulls-last asc = %v, want [n1 n2 n3_null] (missing score sorts last)", seq)
	}

	desc := []spi.OrderSpec{{Path: "score", Source: spi.SourceData, Desc: true, Kind: spi.OrderNumeric}}
	gotDesc, err := store.Search(txCtx, cityBerlin, spi.SearchOptions{
		ModelName: personRef.EntityName, ModelVersion: personRef.ModelVersion, OrderBy: desc, Limit: testSearchLimit,
	})
	if err != nil {
		t.Fatalf("Search(desc): %v", err)
	}
	if seq := idsInOrder(gotDesc); !reflect.DeepEqual(seq, []string{"n2", "n1", "n3_null"}) {
		t.Fatalf("nulls-last desc = %v, want [n2 n1 n3_null] (missing score sorts last both ways)", seq)
	}
}

// runInTxPIT covers invariant 8: an in-tx Search with PointInTime BEFORE the
// tx's writes returns the committed-as-at snapshot only — buffered creates and
// buffered updates are excluded — identical to Iterate(asAt=pit)+spi.Prepare(filter).Match and
// identical across backends. The boundary is read back from the store rather
// than taken from the test process's clock, so it works uniformly on all three
// backends without backend-specific time surgery.
func runInTxPIT(t *testing.T, b backend) {
	f, baseCtx, cleanup := b.open(t)
	t.Cleanup(cleanup)

	// Committed Berlin matches, stamped at wall-now.
	seed(t, f, baseCtx,
		ent("b1", `{"city":"Berlin","note":"committed"}`),
		ent("b2", `{"city":"Berlin","note":"committed"}`),
	)

	// pit covers the committed writes and excludes every later tx write. It is
	// the newest committed version's OWN timestamp (inclusive <= includes it),
	// read back from the store rather than taken from time.Now(): the postgres
	// backend stamps versions from the database clock, which on a testcontainer
	// is not the test process's clock. See e2e/parity/pit_time.go.
	pit := latestCommittedTime(t, f, baseCtx)

	// Separate the buffered tx writes below into a strictly later instant.
	time.Sleep(20 * time.Millisecond)

	store, txCtx := begin(t, f, baseCtx)
	// Buffered create postdating pit — must be excluded from the PIT snapshot.
	if _, err := store.Save(txCtx, ent("b3", `{"city":"Berlin","note":"buffered-new"}`)); err != nil {
		t.Fatalf("buffered create b3: %v", err)
	}
	// Buffered update to a committed match — PIT is committed-only, so this must
	// NOT move b1 out of the snapshot.
	if _, err := store.Save(txCtx, ent("b1", `{"city":"Munich","note":"buffered-out"}`)); err != nil {
		t.Fatalf("buffered update b1: %v", err)
	}

	o := opts()
	o.PointInTime = &pit
	o.TrackingRead = true // PIT must still record nothing (postgres readSet isn't exposed here; see per-plugin tests)

	got, err := store.Search(txCtx, cityBerlin, o)
	if err != nil {
		t.Fatalf("in-tx PIT Search: %v", err)
	}

	// Oracle: committed-as-at snapshot via Iterate(asAt) on the committed store.
	baseStore, err := f.EntityStore(baseCtx)
	if err != nil {
		t.Fatalf("EntityStore(base): %v", err)
	}
	all := drainAll(t, baseStore, baseCtx, &pit)
	prepared, err := spi.Prepare(cityBerlin)
	if err != nil {
		t.Fatalf("spi.Prepare(cityBerlin): %v", err)
	}
	wantIDs := []string{}
	for _, e := range all {
		if prepared.Match(e.Data, e.Meta) {
			wantIDs = append(wantIDs, e.Meta.ID)
		}
	}
	sort.Strings(wantIDs)

	gotIDs := idsSorted(got)
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("in-tx PIT oracle mismatch: Search=%v, Iterate(asAt)+Prepare.Match=%v", gotIDs, wantIDs)
	}
	// Hardcoded: only the committed Berlin rows as-at pit; buffered b3 excluded,
	// buffered Munich update to b1 ignored (committed-only).
	if !reflect.DeepEqual(gotIDs, []string{"b1", "b2"}) {
		t.Fatalf("in-tx PIT present-set = %v, want [b1 b2]", gotIDs)
	}
}
