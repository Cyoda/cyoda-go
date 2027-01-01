package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// The one-version rule — within one transaction an entity has at most one
// pending version, which a later write replaces in place — is pinned for
// every backend by the spitest OneVersionPerTx cases. The tests here cover
// what is specific to how postgres finds the pending version: by the
// entity_versions row's transaction_id column, which a write outside a
// transaction leaves empty.

func oneVersionEntity(id string, mref spi.ModelRef, data string) *spi.Entity {
	return &spi.Entity{
		Meta: spi.EntityMeta{ID: id, ModelRef: mref, State: "LIVE"},
		Data: []byte(data),
	}
}

func versionsOf(ctx context.Context, t *testing.T, store spi.EntityStore, id string) []spi.EntityVersionMeta {
	t.Helper()
	metas, err := store.GetVersionMetadata(ctx, id, spi.VersionMetadataOptions{})
	if err != nil {
		t.Fatalf("GetVersionMetadata: %v", err)
	}
	return metas
}

// TestSaveOn_NonTransactionalAddsVersionEachTime pins that a write outside a
// transaction is its own transaction and its own version. Such a write stores
// an empty transaction_id, so two of them in a row look alike by that column;
// the pending-version lookup must not take the first for the second's pending
// version.
func TestSaveOn_NonTransactionalAddsVersionEachTime(t *testing.T) {
	factory := setupEntityTest(t)
	ctx := ctxWithTenant("entity-tenant")
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	mref := spi.ModelRef{EntityName: "one-version-nontx", ModelVersion: "1"}
	lockModels(t, factory, ctx, mref)
	id := uuid.NewString()

	for i, data := range []string{`{"n":1}`, `{"n":2}`} {
		v, err := store.Save(ctx, oneVersionEntity(id, mref, data))
		if err != nil {
			t.Fatalf("Save %d: %v", i+1, err)
		}
		if v != int64(i+1) {
			t.Fatalf("Save %d returned version %d, want %d", i+1, v, i+1)
		}
	}

	metas := versionsOf(ctx, t, store, id)
	if len(metas) != 2 {
		t.Fatalf("two saves outside a transaction must record two versions, got %d", len(metas))
	}
	if metas[0].ChangeType != "UPDATED" || metas[1].ChangeType != "CREATED" {
		t.Fatalf("change types newest first: got %s, %s; want UPDATED, CREATED", metas[0].ChangeType, metas[1].ChangeType)
	}

	if err := store.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := len(versionsOf(ctx, t, store, id)); got != 3 {
		t.Fatalf("a delete outside a transaction must record its own tombstone version, got %d versions", got)
	}
}

// TestSaveOn_PendingVersionKeepsTheModelGuard pins that replacing a pending
// version in place still refuses a write under a different model: an entity's
// model is fixed at creation, also within the transaction that creates it.
func TestSaveOn_PendingVersionKeepsTheModelGuard(t *testing.T) {
	factory, tm := setupEntityTestWithTM(t)
	baseCtx := ctxWithTenant("entity-tenant")
	mref := spi.ModelRef{EntityName: "one-version-model", ModelVersion: "1"}
	other := spi.ModelRef{EntityName: "one-version-model", ModelVersion: "2"}
	id := uuid.NewString()

	txID, txCtx := postgres.BeginGuardedForTest(t, tm, baseCtx)
	txStore, err := factory.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore (tx): %v", err)
	}
	if _, err := txStore.Save(txCtx, oneVersionEntity(id, mref, `{"n":1}`)); err != nil {
		t.Fatalf("tx save: %v", err)
	}
	_, err = txStore.Save(txCtx, oneVersionEntity(id, other, `{"n":2}`))
	if !errors.Is(err, spi.ErrEntityModelMismatch) {
		t.Fatalf("a second save under a different model in the same transaction must wrap ErrEntityModelMismatch, got %v", err)
	}
	if err := tm.Rollback(txCtx, txID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
}

// TestSaveOn_RecreateAfterCommittedDeleteStaysUpdated pins where the change
// type of a replaced pending version comes from: whether the entity has a
// version from before this transaction. An entity deleted by an earlier
// transaction has one, so a transaction that saves it twice records one
// UPDATED version — not CREATED, although the entity was deleted when the
// transaction began.
func TestSaveOn_RecreateAfterCommittedDeleteStaysUpdated(t *testing.T) {
	factory, tm := setupEntityTestWithTM(t)
	baseCtx := ctxWithTenant("entity-tenant")
	store, err := factory.EntityStore(baseCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	mref := spi.ModelRef{EntityName: "one-version-recreate", ModelVersion: "1"}
	lockModels(t, factory, baseCtx, mref)
	id := uuid.NewString()

	if _, err := store.Save(baseCtx, oneVersionEntity(id, mref, `{"n":0}`)); err != nil {
		t.Fatalf("seed Save: %v", err)
	}
	if err := store.Delete(baseCtx, id); err != nil {
		t.Fatalf("seed Delete: %v", err)
	}

	txID, txCtx := postgres.BeginGuardedForTest(t, tm, baseCtx)
	txStore, err := factory.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore (tx): %v", err)
	}
	for _, data := range []string{`{"n":1}`, `{"n":2}`} {
		if _, err := txStore.Save(txCtx, oneVersionEntity(id, mref, data)); err != nil {
			t.Fatalf("tx save %s: %v", data, err)
		}
	}
	if err := tm.Commit(baseCtx, txID); err != nil {
		t.Fatalf("commit: %v", err)
	}

	metas := versionsOf(baseCtx, t, store, id)
	if len(metas) != 3 {
		t.Fatalf("seed, tombstone and the transaction's one version: want 3 versions, got %d", len(metas))
	}
	if metas[0].TransactionID != txID || metas[0].ChangeType != "UPDATED" || metas[0].Version != 3 {
		t.Fatalf("the transaction's version: got {version %d, %s, tx %q}; want {version 3, UPDATED, tx %q}",
			metas[0].Version, metas[0].ChangeType, metas[0].TransactionID, txID)
	}
	got, err := store.Get(baseCtx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(got.Data) != `{"n":2}` || got.Meta.Version != 3 {
		t.Fatalf("current entity: got version %d %s; want version 3 {\"n\":2}", got.Meta.Version, got.Data)
	}
}

// columnRow is one entities or entity_versions row's metadata columns, read
// with SQL. The document is read alongside and compared separately.
type columnRow struct {
	state, transition, changeType        string
	user, userKind, executorID, execKind string
	transactionID                        string
}

// readColumns reads the document and metadata columns of an entity_versions
// row (version > 0) or of the entities row (version 0, which also reports
// deleted).
func readColumns(t *testing.T, factory *postgres.StoreFactory, tenant spi.TenantID, id string, version int64) (doc *string, deleted bool, r columnRow) {
	t.Helper()
	const cols = `doc::text, state, transition, change_type, change_user, change_user_kind,
		change_executor_id, change_executor_kind, transaction_id`
	dest := []any{&doc, &r.state, &r.transition, &r.changeType,
		&r.user, &r.userKind, &r.executorID, &r.execKind, &r.transactionID}
	var err error
	if version == 0 {
		err = postgres.PoolForTest(factory).QueryRow(context.Background(),
			`SELECT `+cols+`, deleted FROM entities WHERE tenant_id = $1 AND entity_id = $2`,
			string(tenant), id).Scan(append(dest, &deleted)...)
	} else {
		err = postgres.PoolForTest(factory).QueryRow(context.Background(),
			`SELECT `+cols+` FROM entity_versions WHERE tenant_id = $1 AND entity_id = $2 AND version = $3`,
			string(tenant), id, version).Scan(dest...)
	}
	if err != nil {
		t.Fatalf("read %s v%d: %v", id, version, err)
	}
	return doc, deleted, r
}

// TestReplacePendingVersion_WritesAllColumns pins that a write replacing its
// transaction's pending version in place rewrites every column of that row:
// the document and all metadata. A column the replacement left out would keep
// the replaced write's value — a deleted version reading as live, or a save
// attributed to the deleter.
func TestReplacePendingVersion_WritesAllColumns(t *testing.T) {
	factory, tm := setupEntityTestWithTM(t)
	const tenant spi.TenantID = "entity-tenant"
	baseCtx := ctxWithTenant(tenant)
	store, err := factory.EntityStore(baseCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	mref := spi.ModelRef{EntityName: "pending-columns", ModelVersion: "1"}
	lockModels(t, factory, baseCtx, mref)

	saveThenDelete, deleteThenSave, createThenDelete := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, id := range []string{saveThenDelete, deleteThenSave} {
		if _, err := store.Save(baseCtx, oneVersionEntity(id, mref, `{"n":0}`)); err != nil {
			t.Fatalf("seed Save: %v", err)
		}
	}

	txID, txCtx := postgres.BeginGuardedForTest(t, tm, baseCtx)
	// The saver and the deleter are different principals, each with an
	// executor of its own, so every attribution column shows whose write it
	// holds. A save carries its attribution on the entity; a delete takes the
	// deleter's from the context.
	deleterCtx := spi.WithUserContext(txCtx, &spi.UserContext{
		UserID: "deleter", Kind: spi.PrincipalUser, Tenant: spi.Tenant{ID: tenant, Name: string(tenant)},
		Executor: &spi.Principal{ID: "deleter-client", Kind: spi.PrincipalService},
	})
	txStore, err := factory.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore (tx): %v", err)
	}
	save := func(id, state, transition, data string) {
		t.Helper()
		e := oneVersionEntity(id, mref, data)
		e.Meta.State = state
		e.Meta.TransitionForLatestSave = transition
		e.Meta.ChangeUser = "saver"
		e.Meta.ChangeUserKind = spi.PrincipalUser
		e.Meta.ChangeExecutor = spi.Principal{ID: "saver-client", Kind: spi.PrincipalService}
		if _, err := txStore.Save(txCtx, e); err != nil {
			t.Fatalf("tx save %s: %v", id, err)
		}
	}
	del := func(id string) {
		t.Helper()
		if err := txStore.Delete(deleterCtx, id); err != nil {
			t.Fatalf("tx delete %s: %v", id, err)
		}
	}

	save(saveThenDelete, "S1", "t1", `{"n":1}`)
	del(saveThenDelete)
	del(deleteThenSave)
	save(deleteThenSave, "S2", "t2", `{"n":2}`)
	save(createThenDelete, "S3", "t3", `{"n":3}`)
	del(createThenDelete)

	if err := tm.Commit(baseCtx, txID); err != nil {
		t.Fatalf("commit: %v", err)
	}

	tombstoneCols := func(state string) columnRow {
		return columnRow{state: state, transition: "", changeType: "DELETED",
			user: "deleter", userKind: string(spi.PrincipalUser),
			executorID: "deleter-client", execKind: string(spi.PrincipalService), transactionID: txID}
	}
	savedCols := func(state, transition, changeType string) columnRow {
		return columnRow{state: state, transition: transition, changeType: changeType,
			user: "saver", userKind: string(spi.PrincipalUser),
			executorID: "saver-client", execKind: string(spi.PrincipalService), transactionID: txID}
	}
	cases := []struct {
		name        string
		id          string
		version     int64 // 0 reads the entities row
		wantDoc     string
		wantDeleted bool
		want        columnRow
	}{
		// A deleted version stores no document.
		{"save then delete: version 2", saveThenDelete, 2, "", false, tombstoneCols("S1")},
		{"delete then save: version 2", deleteThenSave, 2, `{"n":2}`, false, savedCols("S2", "t2", "UPDATED")},
		{"create then delete: version 1", createThenDelete, 1, "", false, tombstoneCols("S3")},
		// A delete leaves the entities row's document as it was.
		{"save then delete: entities", saveThenDelete, 0, `{"n":1}`, true, tombstoneCols("S1")},
		{"delete then save: entities", deleteThenSave, 0, `{"n":2}`, false, savedCols("S2", "t2", "UPDATED")},
		{"create then delete: entities", createThenDelete, 0, `{"n":3}`, true, tombstoneCols("S3")},
	}
	for _, c := range cases {
		doc, deleted, got := readColumns(t, factory, tenant, c.id, c.version)
		switch {
		case c.wantDoc == "" && doc != nil:
			t.Errorf("%s: doc = %s, want NULL", c.name, *doc)
		case c.wantDoc != "" && (doc == nil || !jsonEqual([]byte(*doc), []byte(c.wantDoc))):
			t.Errorf("%s: doc = %v, want %s", c.name, doc, c.wantDoc)
		}
		if deleted != c.wantDeleted {
			t.Errorf("%s: deleted = %v, want %v", c.name, deleted, c.wantDeleted)
		}
		if got != c.want {
			t.Errorf("%s columns:\n  got  %+v\n  want %+v", c.name, got, c.want)
		}
	}
}
