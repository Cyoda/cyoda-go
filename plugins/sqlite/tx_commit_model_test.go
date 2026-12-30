package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	spitest "github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// An entity that a write outside the transaction created under another model
// after the transaction buffered it keeps its model: the commit is refused
// and writes nothing, also when the transaction deleted its own write again
// or that write claims a unique value another entity holds.
func TestTxCommit_EntityCreatedMeanwhileUnderAnotherModel(t *testing.T) {
	t.Run("saved", func(t *testing.T) { testCommitUnderAnotherModel(t, false, false) })
	t.Run("saved, its unique value taken", func(t *testing.T) { testCommitUnderAnotherModel(t, false, true) })
	t.Run("saved and deleted", func(t *testing.T) { testCommitUnderAnotherModel(t, true, false) })
}

func testCommitUnderAnotherModel(t *testing.T, deleted, valueTaken bool) {
	f, err := sqlite.NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "commit_model.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	ctx := testCtx("tenant-cm")
	tm, err := f.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	refA := spi.ModelRef{EntityName: "m-a", ModelVersion: "1"}
	refB := spi.ModelRef{EntityName: "m-b", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, f, ctx, refA)
	spitest.EnsureLockedModel(t, f, ctx, refB)
	store, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	entity := func(ref spi.ModelRef, state string) *spi.Entity {
		return &spi.Entity{Meta: spi.EntityMeta{ID: "x", ModelRef: ref, State: state}, Data: []byte(`{"n":1}`)}
	}
	wantB := int64(0)
	if valueTaken {
		models, err := f.ModelStore(ctx)
		if err != nil {
			t.Fatalf("ModelStore: %v", err)
		}
		desc, err := models.Get(ctx, refB)
		if err != nil {
			t.Fatalf("Get model: %v", err)
		}
		desc.UniqueKeys = []spi.UniqueKey{{ID: "k", Fields: []string{"$.n"}, DateTypes: []spi.DateTypeSet{{}}}}
		if err := models.Save(ctx, desc); err != nil {
			t.Fatalf("Save model: %v", err)
		}
		holder := entity(refB, "SB")
		holder.Meta.ID = "holder"
		if _, err := store.Save(ctx, holder); err != nil {
			t.Fatalf("Save holder: %v", err)
		}
		wantB = 1
	}
	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := store.Save(txCtx, entity(refB, "SB")); err != nil {
		t.Fatalf("Save in the transaction: %v", err)
	}
	if deleted {
		if err := store.Delete(txCtx, "x"); err != nil {
			t.Fatalf("Delete in the transaction: %v", err)
		}
	}
	if _, err := store.Save(ctx, entity(refA, "SA")); err != nil {
		t.Fatalf("Save outside it: %v", err)
	}
	if err := tm.Commit(txCtx, txID); !errors.Is(err, spi.ErrEntityModelMismatch) {
		t.Fatalf("Commit = %v, want spi.ErrEntityModelMismatch", err)
	}
	for ref, want := range map[spi.ModelRef]int64{refA: 1, refB: wantB} {
		if n, err := store.Count(ctx, ref, nil); err != nil || n != want {
			t.Errorf("Count(%s) = %d, %v, want %d", ref.EntityName, n, err, want)
		}
	}
}
