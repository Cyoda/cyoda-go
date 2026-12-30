package memory_test

import (
	"context"
	"errors"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// In-tx DeleteAll stages every committed id of the model and every buffered
// id, and after commit none of them exist. (Behavioural pin for the
// id-only rewrite; the rewrite itself is reviewed, not measured.)
func TestTxDeleteAll_StagesCommittedAndBuffered(t *testing.T) {
	f, tm := newTxManager(t)
	lockModels(t, f, ctxWithTenant("tenant-it"), spi.ModelRef{EntityName: "m-dall", ModelVersion: "1"}, spi.ModelRef{EntityName: "m-keep", ModelVersion: "1"})
	ctx := tenantCtx(spi.TenantID("tenant-it"))
	ref := spi.ModelRef{EntityName: "m-dall", ModelVersion: "1"}
	other := spi.ModelRef{EntityName: "m-keep", ModelVersion: "1"}
	store, _ := f.EntityStore(ctx)
	seedStates(t, store, ctx, ref, "open", "closed", "open")
	if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: "k00", TenantID: "tenant-it", ModelRef: other}, Data: []byte(`{}`)}); err != nil {
		t.Fatalf("seed other: %v", err)
	}

	txID, txCtx, _ := tm.Begin(ctx)
	_, _ = store.Save(txCtx, &spi.Entity{Meta: spi.EntityMeta{ID: "b00", TenantID: "tenant-it", ModelRef: ref}, Data: []byte(`{}`)})
	if err := store.DeleteAll(txCtx, ref); err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if n, _ := store.Count(txCtx, ref, nil); n != 0 {
		t.Fatalf("in-tx Count after DeleteAll = %d, want 0", n)
	}
	if err := tm.Commit(txCtx, txID); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	for _, id := range []string{"e00", "e01", "e02", "b00"} {
		if _, err := store.Get(ctx, id); !errors.Is(err, spi.ErrNotFound) {
			t.Fatalf("Get(%s) after commit: err = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := store.Get(ctx, "k00"); err != nil {
		t.Fatalf("other model's entity must survive: %v", err)
	}
}

// In-tx DeleteAll deletes the entities of the transaction's snapshot: one
// another transaction committed since stays.
func TestTxDeleteAll_KeepsEntitiesCommittedAfterItsSnapshot(t *testing.T) {
	f, tm := newTxManager(t)
	ref := spi.ModelRef{EntityName: "m-dall", ModelVersion: "1"}
	lockModels(t, f, ctxWithTenant("tenant-it"), ref)
	ctx := tenantCtx(spi.TenantID("tenant-it"))
	store, _ := f.EntityStore(ctx)
	seedStates(t, store, ctx, ref, "open", "open")

	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	saveCommitted(t, tm, store, ctx, &spi.Entity{Meta: spi.EntityMeta{ID: "late", ModelRef: ref}, Data: []byte(`{}`)})
	if err := store.DeleteAll(txCtx, ref); err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if err := tm.Commit(txCtx, txID); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	page, err := store.GetPage(ctx, ref, 10, 0, nil)
	if err != nil || len(page) != 1 || page[0].Meta.ID != "late" {
		t.Fatalf("GetPage after the commit = %v, %v, want only \"late\"", page, err)
	}
}

// The entities GetPage returns are the caller's: changing one changes neither
// the store nor the transaction's own writes.
func TestGetPage_ReturnsCopies(t *testing.T) {
	f, tm := newTxManager(t)
	ref := spi.ModelRef{EntityName: "m-copy", ModelVersion: "1"}
	lockModels(t, f, ctxWithTenant("tenant-it"), ref)
	ctx := tenantCtx(spi.TenantID("tenant-it"))
	store, _ := f.EntityStore(ctx)
	e := &spi.Entity{Meta: spi.EntityMeta{ID: "e", ModelRef: ref, State: "open"}, Data: []byte(`{"n":1}`)}
	saveCommitted(t, tm, store, ctx, e)
	_, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	e.Meta.ID = "own"
	if _, err := store.Save(txCtx, e); err != nil {
		t.Fatalf("Save: %v", err)
	}
	for name, c := range map[string]context.Context{"committed": ctx, "in the transaction": txCtx} {
		for range 2 {
			page, err := store.GetPage(c, ref, 10, 0, nil)
			if err != nil || len(page) == 0 {
				t.Fatalf("GetPage %s = %d rows, %v", name, len(page), err)
			}
			for _, got := range page {
				if string(got.Data) != `{"n":1}` || got.Meta.State != "open" {
					t.Fatalf("GetPage %s: %s is %s in state %s after a caller changed its copy", name, got.Meta.ID, got.Data, got.Meta.State)
				}
				got.Data[5] = '9'
				got.Meta.State = "changed"
			}
		}
	}
}

// A search at an instant reads committed state only and ignores the ambient
// transaction, as GetPage does and as SQLite does, also once it is closed.
func TestSearch_AtAnInstantIgnoresAClosedTransaction(t *testing.T) {
	f, tm := newTxManager(t)
	ref := spi.ModelRef{EntityName: "m-pit", ModelVersion: "1"}
	lockModels(t, f, ctxWithTenant("tenant-it"), ref)
	ctx := tenantCtx(spi.TenantID("tenant-it"))
	store, _ := f.EntityStore(ctx)
	seedStates(t, store, ctx, ref, "open")
	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	at := spi.GetTransaction(txCtx).SnapshotTime
	if err := tm.Rollback(txCtx, txID); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	got, err := store.Search(txCtx, spi.Filter{}, spi.SearchOptions{ModelName: ref.EntityName, ModelVersion: ref.ModelVersion, Limit: 10, PointInTime: &at})
	if err != nil || len(got) != 1 {
		t.Fatalf("Search = %d rows, %v, want 1", len(got), err)
	}
}
