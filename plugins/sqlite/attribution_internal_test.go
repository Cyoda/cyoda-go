package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
)

func attrInternalCtx(tenant, userID string, kind spi.PrincipalKind) context.Context {
	return spi.WithUserContext(context.Background(), &spi.UserContext{
		UserID: userID,
		Kind:   kind,
		Tenant: spi.Tenant{ID: spi.TenantID(tenant), Name: tenant},
	})
}

// TestTombstone_RecordsDeleteInColumns verifies that a delete written
// through EntityStore.Delete (non-tx) records the delete in columns, on the
// tombstone version and on the entities row alike: change type DELETED, no
// transition, the deleter's attribution (kind and full executor), the state
// the entity had, and no data on the tombstone.
func TestTombstone_RecordsDeleteInColumns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tombstone-meta.db")
	f, err := NewStoreFactoryForTest(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()

	saveCtx := attrInternalCtx("tenant-A", "bob", spi.PrincipalUser)
	spitest.EnsureLockedModel(t, f, saveCtx, spi.ModelRef{EntityName: "Order", ModelVersion: "1"})
	store, err := f.EntityStore(saveCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	if _, err := store.Save(saveCtx, &spi.Entity{
		Meta: spi.EntityMeta{ID: "e-meta-1", TenantID: "tenant-A", State: "NEW", TransitionForLatestSave: "create",
			ChangeUser: "bob", ChangeUserKind: spi.PrincipalUser,
			ModelRef: spi.ModelRef{EntityName: "Order", ModelVersion: "1"}},
		Data: []byte(`{}`),
	}); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	ctx := attrInternalCtx("tenant-A", "alice", spi.PrincipalUser)
	if err := store.Delete(ctx, "e-meta-1"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	type cols struct {
		State, Transition, ChangeType, User, UserKind, ExecID, ExecKind, TxID string
	}
	want := cols{State: "NEW", ChangeType: "DELETED", User: "alice", UserKind: string(spi.PrincipalUser),
		ExecID: "alice", ExecKind: string(spi.PrincipalUser)}

	var tomb cols
	var data sql.NullString
	if err := f.db.QueryRowContext(context.Background(),
		`SELECT state, transition, change_type, user_id, change_user_kind, change_executor_id, change_executor_kind, transaction_id, data
		 FROM entity_versions WHERE tenant_id = ? AND entity_id = ? AND version = 2`,
		"tenant-A", "e-meta-1").Scan(&tomb.State, &tomb.Transition, &tomb.ChangeType, &tomb.User, &tomb.UserKind,
		&tomb.ExecID, &tomb.ExecKind, &tomb.TxID, &data); err != nil {
		t.Fatalf("query tombstone row: %v", err)
	}
	if tomb != want {
		t.Errorf("tombstone columns = %+v, want %+v", tomb, want)
	}
	if data.Valid {
		t.Errorf("tombstone data = %q, want NULL", data.String)
	}

	var row cols
	var deleted bool
	if err := f.db.QueryRowContext(context.Background(),
		`SELECT state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id, deleted
		 FROM entities WHERE tenant_id = ? AND entity_id = ?`,
		"tenant-A", "e-meta-1").Scan(&row.State, &row.Transition, &row.ChangeType, &row.User, &row.UserKind,
		&row.ExecID, &row.ExecKind, &row.TxID, &deleted); err != nil {
		t.Fatalf("query entities row: %v", err)
	}
	if row != want || !deleted {
		t.Errorf("entities row = %+v (deleted %v), want %+v (deleted)", row, deleted, want)
	}
}
