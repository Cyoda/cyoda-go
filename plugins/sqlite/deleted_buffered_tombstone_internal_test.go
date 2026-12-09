package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
)

// rowColumns are the metadata columns of an entities or entity_versions row.
type rowColumns struct {
	State, Transition, ChangeType, User, UserKind, ExecID, ExecKind, TxID string
	CreatedAt, Modified                                                   int64
	Data                                                                  sql.NullString
}

func readEntityRowColumns(t *testing.T, db *sql.DB, tenant, id string) (rowColumns, bool) {
	t.Helper()
	var c rowColumns
	var deleted bool
	if err := db.QueryRow(`SELECT state, transition, change_type, change_user, change_user_kind,
		change_executor_id, change_executor_kind, transaction_id, created_at, updated_at, json(data), deleted
		FROM entities WHERE tenant_id = ? AND entity_id = ?`, tenant, id).Scan(
		&c.State, &c.Transition, &c.ChangeType, &c.User, &c.UserKind, &c.ExecID, &c.ExecKind, &c.TxID,
		&c.CreatedAt, &c.Modified, &c.Data, &deleted); err != nil {
		t.Fatalf("read entities row %s: %v", id, err)
	}
	return c, deleted
}

func readVersionRowColumns(t *testing.T, db *sql.DB, tenant, id string, version int64) rowColumns {
	t.Helper()
	var c rowColumns
	if err := db.QueryRow(`SELECT state, transition, change_type, user_id, change_user_kind,
		change_executor_id, change_executor_kind, transaction_id, created_at, submit_time, json(data)
		FROM entity_versions WHERE tenant_id = ? AND entity_id = ? AND version = ?`, tenant, id, version).Scan(
		&c.State, &c.Transition, &c.ChangeType, &c.User, &c.UserKind, &c.ExecID, &c.ExecKind, &c.TxID,
		&c.CreatedAt, &c.Modified, &c.Data); err != nil {
		t.Fatalf("read entity_versions row %s/%d: %v", id, version, err)
	}
	return c
}

// A create and a delete of one entity in one transaction commit a single
// tombstone. Its entities row and its version-1 tombstone record the delete:
// DELETED, no transition, the transaction and the deleter's attribution, the
// state the buffered create had, and the commit instant as both dates. The
// tombstone holds no data.
func TestDeletedBufferedTombstone_RecordsTheDelete(t *testing.T) {
	clock := NewTestClock()
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "tombstone.db"), WithClock(clock))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	ctx := attrInternalCtx("tenant-tomb", "alice", spi.PrincipalUser)
	ref := spi.ModelRef{EntityName: "m-tomb", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, f, ctx, ref)

	txID, txCtx, err := f.tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	store, err := f.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	if _, err := store.Save(txCtx, &spi.Entity{Meta: spi.EntityMeta{ID: "e-tomb", ModelRef: ref, State: "open",
		TransitionForLatestSave: "create", ChangeUser: "alice", ChangeUserKind: spi.PrincipalUser}, Data: []byte(`{"a":1}`)}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	clock.Advance(time.Second)
	delCtx := spi.WithUserContext(txCtx, &spi.UserContext{UserID: "bob", Kind: spi.PrincipalUser,
		Tenant: spi.Tenant{ID: "tenant-tomb", Name: "tenant-tomb"}})
	if err := store.Delete(delCtx, "e-tomb"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := f.tm.Commit(txCtx, txID); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	row, deleted := readEntityRowColumns(t, f.db, "tenant-tomb", "e-tomb")
	tomb := readVersionRowColumns(t, f.db, "tenant-tomb", "e-tomb", 1)
	if !deleted {
		t.Error("entities row is not deleted")
	}
	want := rowColumns{State: "open", ChangeType: "DELETED", User: "bob", UserKind: string(spi.PrincipalUser),
		ExecID: "bob", ExecKind: string(spi.PrincipalUser), TxID: txID, CreatedAt: tomb.Modified, Modified: tomb.Modified}
	wantRow := want
	wantRow.Data = sql.NullString{String: `{"a":1}`, Valid: true}
	if row != wantRow {
		t.Errorf("entities row:\n got  %+v\n want %+v", row, wantRow)
	}
	if tomb != want {
		t.Errorf("tombstone:\n got  %+v\n want %+v", tomb, want)
	}
}

// In one transaction, a save of a committed entity followed by its delete
// records the delete with the state the save gave it; a delete followed by a
// save records the save's metadata. Every column of the one version the
// transaction commits is the final write's.
func TestTxWriteSequences_RecordEveryColumn(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "seq.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	ctx := attrInternalCtx("tenant-seq", "alice", spi.PrincipalUser)
	ref := spi.ModelRef{EntityName: "m-seq", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, f, ctx, ref)
	direct, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	for _, id := range []string{"e-save-del", "e-del-save"} {
		if _, err := direct.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: ref, State: "A",
			TransitionForLatestSave: "create", ChangeUser: "alice", ChangeUserKind: spi.PrincipalUser}, Data: []byte(`{"v":1}`)}); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
	}
	createdSD := readVersionRowColumns(t, f.db, "tenant-seq", "e-save-del", 1).CreatedAt
	created := readVersionRowColumns(t, f.db, "tenant-seq", "e-del-save", 1).CreatedAt

	txID, txCtx, err := f.tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	store, err := f.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	bobCtx := spi.WithUserContext(txCtx, &spi.UserContext{UserID: "bob", Kind: spi.PrincipalUser,
		Tenant: spi.Tenant{ID: "tenant-seq", Name: "tenant-seq"}})
	if _, err := store.Save(txCtx, &spi.Entity{Meta: spi.EntityMeta{ID: "e-save-del", ModelRef: ref, State: "B",
		TransitionForLatestSave: "move", ChangeUser: "alice", ChangeUserKind: spi.PrincipalUser}, Data: []byte(`{"v":2}`)}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := store.Delete(bobCtx, "e-save-del"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.Delete(bobCtx, "e-del-save"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Save(txCtx, &spi.Entity{Meta: spi.EntityMeta{ID: "e-del-save", ModelRef: ref, State: "C",
		TransitionForLatestSave: "revive", ChangeUser: "carol", ChangeUserKind: spi.PrincipalUser,
		ChangeExecutor: spi.Principal{ID: "svc", Kind: spi.PrincipalKind("CLIENT")}}, Data: []byte(`{"v":3}`)}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := f.tm.Commit(txCtx, txID); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	tomb := readVersionRowColumns(t, f.db, "tenant-seq", "e-save-del", 2)
	wantTomb := rowColumns{State: "B", ChangeType: "DELETED", User: "bob", UserKind: string(spi.PrincipalUser),
		ExecID: "bob", ExecKind: string(spi.PrincipalUser), TxID: txID, CreatedAt: createdSD, Modified: tomb.Modified}
	if tomb != wantTomb {
		t.Errorf("save→delete tombstone:\n got  %+v\n want %+v", tomb, wantTomb)
	}
	row, deleted := readEntityRowColumns(t, f.db, "tenant-seq", "e-save-del")
	row.Data = sql.NullString{}
	if !deleted || row != wantTomb {
		t.Errorf("save→delete entities row (deleted %v):\n got  %+v\n want %+v", deleted, row, wantTomb)
	}

	saved := readVersionRowColumns(t, f.db, "tenant-seq", "e-del-save", 2)
	wantSaved := rowColumns{State: "C", Transition: "revive", ChangeType: "UPDATED", User: "carol", UserKind: string(spi.PrincipalUser),
		ExecID: "svc", ExecKind: "CLIENT", TxID: txID, CreatedAt: created, Modified: saved.Modified,
		Data: sql.NullString{String: `{"v":3}`, Valid: true}}
	if saved != wantSaved {
		t.Errorf("delete→save version:\n got  %+v\n want %+v", saved, wantSaved)
	}
	row, deleted = readEntityRowColumns(t, f.db, "tenant-seq", "e-del-save")
	if deleted || row != wantSaved {
		t.Errorf("delete→save entities row (deleted %v):\n got  %+v\n want %+v", deleted, row, wantSaved)
	}
}
