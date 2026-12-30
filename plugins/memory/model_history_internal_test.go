package memory

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// walkVersions finds the live entities of ref at an instant the plain way:
// from every version of every entity of the tenant.
func walkVersions(f *StoreFactory, tid spi.TenantID, ref spi.ModelRef, at time.Time) map[string]*spi.Entity {
	live := map[string]*spi.Entity{}
	for id, versions := range f.entityData[tid] {
		var found *spi.Entity
		for _, v := range versions {
			if !v.submitTime.After(at) {
				found = v.entity
			}
		}
		if found != nil && found.Meta.ModelRef == ref {
			live[id] = found
		}
	}
	return live
}

// TestModelReads_MatchTheVersionHistory writes random histories of two models
// in two tenants on every write path, and compares each model-wide read, at
// every instant of the history and just before it, with a plain walk over the
// versions.
func TestModelReads_MatchTheVersionHistory(t *testing.T) {
	refs := []spi.ModelRef{{EntityName: "Order", ModelVersion: "1"}, {EntityName: "Order", ModelVersion: "2"}}
	tenants := []spi.TenantID{"t-a", "t-b"}
	states := []string{"NEW", "OPEN", "DONE"}

	for seed := range uint64(8) {
		rnd := rand.New(rand.NewPCG(seed, 753))
		f := NewStoreFactory()
		t.Cleanup(func() { _ = f.Close() })
		tm := f.GetTransactionManager()

		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
		}
		// The id decides the model, which an entity keeps for its life.
		entity := func() *spi.Entity {
			i := rnd.IntN(30)
			return &spi.Entity{
				Meta: spi.EntityMeta{ID: fmt.Sprintf("e%02d", i), ModelRef: refs[i%2], State: states[rnd.IntN(3)]},
				Data: []byte(`{}`),
			}
		}
		write := func(ctx context.Context, store spi.EntityStore) {
			e := entity()
			switch rnd.IntN(12) {
			case 0:
				must(store.DeleteAll(ctx, refs[rnd.IntN(2)]))
			case 1, 2, 3:
				live, err := store.Exists(ctx, e.Meta.ID)
				must(err)
				if live {
					must(store.Delete(ctx, e.Meta.ID))
				}
			default:
				_, err := store.Save(ctx, e)
				must(err)
			}
		}

		for range 150 {
			tid := tenants[rnd.IntN(2)]
			ctx := spi.WithUserContext(context.Background(), &spi.UserContext{UserID: "u", Tenant: spi.Tenant{ID: tid}})
			store, err := f.EntityStore(ctx)
			must(err)
			if rnd.IntN(2) == 0 {
				write(ctx, store)
				continue
			}
			txID, txCtx, err := tm.Begin(ctx)
			must(err)
			for range 1 + rnd.IntN(8) {
				write(txCtx, store)
			}
			checkTxReads(t, f, store, txCtx, tid, refs)
			if rnd.IntN(4) == 0 {
				must(tm.Rollback(txCtx, txID))
			} else {
				must(tm.Commit(txCtx, txID))
			}
		}

		instants := []time.Time{{}, time.Now().Add(time.Hour)}
		for _, entities := range f.entityData {
			for _, versions := range entities {
				for _, v := range versions {
					instants = append(instants, v.submitTime, v.submitTime.Add(-time.Nanosecond))
				}
			}
		}
		for _, tid := range tenants {
			ctx := spi.WithUserContext(context.Background(), &spi.UserContext{UserID: "u", Tenant: spi.Tenant{ID: tid}})
			store, err := f.EntityStore(ctx)
			must(err)
			for _, ref := range refs {
				for _, at := range instants {
					checkReads(t, store, ctx, ref, &at, walkVersions(f, tid, ref, at))
				}
				checkReads(t, store, ctx, ref, nil, walkVersions(f, tid, ref, instants[1]))
			}
		}
	}
}

// checkTxReads compares the transaction's view with the versions at its
// snapshot under its own writes.
func checkTxReads(t *testing.T, f *StoreFactory, store spi.EntityStore, ctx context.Context, tid spi.TenantID, refs []spi.ModelRef) {
	t.Helper()
	tx := spi.GetTransaction(ctx)
	for _, ref := range refs {
		want := walkVersions(f, tid, ref, tx.SnapshotTime)
		for id := range tx.Deletes {
			delete(want, id)
		}
		for id, e := range tx.Buffer {
			if e.Meta.ModelRef == ref {
				want[id] = e
			}
		}
		checkReads(t, store, ctx, ref, nil, want)
	}
}

func checkReads(t *testing.T, store spi.EntityStore, ctx context.Context, ref spi.ModelRef, at *time.Time, want map[string]*spi.Entity) {
	t.Helper()
	key := func(e *spi.Entity) string {
		return fmt.Sprintf("%s/%d/%s/%s", e.Meta.ID, e.Meta.Version, e.Meta.State, e.Meta.TransactionID)
	}
	keys := func(rows []*spi.Entity) []string {
		out := make([]string, len(rows))
		for i, e := range rows {
			out[i] = key(e)
		}
		return out
	}
	wantRows := keys(modelRows(want))
	wantStates := map[string]int64{}
	for _, e := range want {
		wantStates[e.Meta.State]++
	}

	n, err := store.Count(ctx, ref, at)
	if err != nil || n != int64(len(want)) {
		t.Fatalf("Count(%v, %v) = %d, %v, want %d", ref, at, n, err, len(want))
	}
	byState, err := store.CountByState(ctx, ref, nil, at)
	if err != nil || !maps.Equal(byState, wantStates) {
		t.Fatalf("CountByState(%v, %v) = %v, %v, want %v", ref, at, byState, err, wantStates)
	}
	delete(wantStates, "NEW")
	delete(wantStates, "OPEN")
	byState, err = store.CountByState(ctx, ref, []string{"DONE", "NONE"}, at)
	if err != nil || !maps.Equal(byState, wantStates) {
		t.Fatalf("CountByState(%v, %v, DONE) = %v, %v, want %v", ref, at, byState, err, wantStates)
	}
	page, err := store.GetPage(ctx, ref, 1000, 0, at)
	if err != nil || !slices.Equal(keys(page), wantRows) {
		t.Fatalf("GetPage(%v, %v) = %v, %v, want %v", ref, at, keys(page), err, wantRows)
	}
	page, err = store.GetPage(ctx, ref, 4, 3, at)
	lo := min(3, len(wantRows))
	if err != nil || !slices.Equal(keys(page), wantRows[lo:min(7, len(wantRows))]) {
		t.Fatalf("GetPage(%v, %v, limit 4, offset 3) = %v, %v, want from %v", ref, at, keys(page), err, wantRows)
	}
	found, err := store.Search(ctx, spi.Filter{}, spi.SearchOptions{
		ModelName: ref.EntityName, ModelVersion: ref.ModelVersion, Limit: 1000, PointInTime: at,
	})
	if err != nil || !slices.Equal(keys(found), wantRows) {
		t.Fatalf("Search(%v, %v) = %v, %v, want %v", ref, at, keys(found), err, wantRows)
	}
	it, err := store.Iterate(ctx, ref, spi.Filter{}, spi.IterateOptions{PointInTime: at})
	if err != nil {
		t.Fatalf("Iterate: %v", err)
	}
	var got []string
	for it.Next() {
		got = append(got, key(it.Entity()))
	}
	slices.Sort(got)
	slices.Sort(wantRows)
	if it.Err() != nil || !slices.Equal(got, wantRows) {
		t.Fatalf("Iterate(%v, %v) = %v, %v, want %v", ref, at, got, it.Err(), wantRows)
	}
}

// modelRows returns the entities of m in id order.
func modelRows(m map[string]*spi.Entity) []*spi.Entity {
	rows := make([]*spi.Entity, 0, len(m))
	for _, e := range m {
		rows = append(rows, e)
	}
	slices.SortFunc(rows, func(a, b *spi.Entity) int {
		if a.Meta.ID < b.Meta.ID {
			return -1
		}
		return 1
	})
	return rows
}
