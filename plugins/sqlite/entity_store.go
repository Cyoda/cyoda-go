package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// entityStore implements spi.EntityStore backed by SQLite.
// Transactional reads use snapshot isolation against entity_versions;
// non-transactional reads query the entities table (current state).
type entityStore struct {
	db       *sql.DB
	readDB   *sql.DB
	tenantID spi.TenantID
	tm       *transactionManager
	cfg      config
}

// Verify interface compliance at compile time.
var _ spi.EntityStore = (*entityStore)(nil)

// microToTime converts Unix microseconds to time.Time.
func microToTime(us int64) time.Time {
	return time.UnixMicro(us)
}

// timeToMicro converts time.Time to Unix microseconds.
func timeToMicro(t time.Time) int64 {
	return t.UnixMicro()
}

// entityMetaDB is the serialized form of EntityMeta stored in the meta BLOB column.
//
// ChangeUserKind/ChangeExecutorID/ChangeExecutorKind carry the follow-on-action
// attribution fields (spi.EntityMeta.ChangeUserKind/ChangeExecutor). They are
// flat rather than a nested Principal struct so a tombstone-only meta blob
// (see marshalTombstoneMeta) stays a trivial subset of the same shape. Absent
// on legacy rows written before this field existed — omitempty means an old
// blob simply lacks the keys, and unmarshalEntityMeta's zero-value fallback
// (via json.Unmarshal leaving the struct fields at their zero value) makes
// that indistinguishable from an explicit zero Principal, which is the
// correct legacy semantics (empty AttributedKind, zero Executor).
type entityMetaDB struct {
	ID                      string `json:"id"`
	TenantID                string `json:"tenant_id"`
	ModelName               string `json:"model_name"`
	ModelVersion            string `json:"model_version"`
	State                   string `json:"state,omitempty"`
	Version                 int64  `json:"version"`
	CreationDate            int64  `json:"creation_date"`
	LastModifiedDate        int64  `json:"last_modified_date"`
	TransactionID           string `json:"transaction_id,omitempty"`
	ChangeType              string `json:"change_type,omitempty"`
	ChangeUser              string `json:"change_user,omitempty"`
	ChangeUserKind          string `json:"change_user_kind,omitempty"`
	ChangeExecutorID        string `json:"change_executor_id,omitempty"`
	ChangeExecutorKind      string `json:"change_executor_kind,omitempty"`
	TransitionForLatestSave string `json:"transition_for_latest_save,omitempty"`
}

func marshalEntityMeta(m *spi.EntityMeta) ([]byte, error) {
	db := entityMetaDB{
		ID:                      m.ID,
		TenantID:                string(m.TenantID),
		ModelName:               m.ModelRef.EntityName,
		ModelVersion:            m.ModelRef.ModelVersion,
		State:                   m.State,
		Version:                 m.Version,
		CreationDate:            timeToMicro(m.CreationDate),
		LastModifiedDate:        timeToMicro(m.LastModifiedDate),
		TransactionID:           m.TransactionID,
		ChangeType:              m.ChangeType,
		ChangeUser:              m.ChangeUser,
		ChangeUserKind:          string(m.ChangeUserKind),
		ChangeExecutorID:        m.ChangeExecutor.ID,
		ChangeExecutorKind:      string(m.ChangeExecutor.Kind),
		TransitionForLatestSave: m.TransitionForLatestSave,
	}
	return json.Marshal(db)
}

// marshalTombstoneMeta serializes just the attribution fields carried by a
// DELETED entity_versions row's meta BLOB: the attributed ChangeUser's kind
// (the ChangeUser ID itself already lives in the user_id COLUMN) and the
// full Executor principal. A tombstone has no other EntityMeta fields to
// carry, so this is a minimal entityMetaDB rather than a full marshalEntityMeta
// call — unmarshalEntityMeta reads it back with the same function used for
// full entity meta blobs, since it is a strict subset of the same shape.
func marshalTombstoneMeta(changeUserKind spi.PrincipalKind, executor spi.Principal) ([]byte, error) {
	db := entityMetaDB{
		ChangeUserKind:     string(changeUserKind),
		ChangeExecutorID:   executor.ID,
		ChangeExecutorKind: string(executor.Kind),
	}
	return json.Marshal(db)
}

func unmarshalEntityMeta(data []byte) (spi.EntityMeta, error) {
	var db entityMetaDB
	if err := json.Unmarshal(data, &db); err != nil {
		return spi.EntityMeta{}, fmt.Errorf("unmarshal entity meta: %w", err)
	}
	return spi.EntityMeta{
		ID:                      db.ID,
		TenantID:                spi.TenantID(db.TenantID),
		ModelRef:                spi.ModelRef{EntityName: db.ModelName, ModelVersion: db.ModelVersion},
		State:                   db.State,
		Version:                 db.Version,
		CreationDate:            microToTime(db.CreationDate),
		LastModifiedDate:        microToTime(db.LastModifiedDate),
		TransactionID:           db.TransactionID,
		ChangeType:              db.ChangeType,
		ChangeUser:              db.ChangeUser,
		ChangeUserKind:          spi.PrincipalKind(db.ChangeUserKind),
		ChangeExecutor:          spi.Principal{ID: db.ChangeExecutorID, Kind: spi.PrincipalKind(db.ChangeExecutorKind)},
		TransitionForLatestSave: db.TransitionForLatestSave,
	}, nil
}

// copyEntity creates a deep copy of an entity (ownership rule 4).
func copyEntity(e *spi.Entity) *spi.Entity {
	cp := &spi.Entity{Meta: e.Meta, Data: make([]byte, len(e.Data))}
	copy(cp.Data, e.Data)
	return cp
}

// unstageDelete removes a staged delete for id from BOTH maps the delete
// occupies. Deletes and DeleteAttribution always cover the same key set —
// the invariant Delete and DeleteAll already establish; clearing only one
// leaves an entry no reader expects.
func unstageDelete(tx *spi.TransactionState, id string) {
	delete(tx.Deletes, id)
	delete(tx.DeleteAttribution, id)
}

// parseStoredMeta parses a stored meta blob. Every writer stores one, so a
// NULL, empty or unparseable blob is a corrupt row and fails the read.
func parseStoredMeta(m sql.NullString) (spi.EntityMeta, error) {
	if !m.Valid || m.String == "" {
		return spi.EntityMeta{}, fmt.Errorf("failed to parse entity meta: stored meta is NULL or empty")
	}
	parsed, err := unmarshalEntityMeta([]byte(m.String))
	if err != nil {
		return spi.EntityMeta{}, fmt.Errorf("failed to parse entity meta: %w", err)
	}
	return parsed, nil
}

// scanEntityFromRow scans a single entity from a query result row.
// Expected columns: entity_id, model_name, model_version, version, json(data), json(meta), created_at, updated_at
func scanEntityFromRow(row interface{ Scan(...any) error }) (*spi.Entity, error) {
	var (
		entityID, modelName, modelVersion string
		version                           int64
		dataJSON                          []byte
		metaJSON                          sql.NullString
		createdAt, updatedAt              int64
	)
	if err := row.Scan(&entityID, &modelName, &modelVersion, &version,
		&dataJSON, &metaJSON, &createdAt, &updatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, spi.ErrNotFound
		}
		return nil, fmt.Errorf("scan entity: %w", err)
	}

	meta := spi.EntityMeta{
		ID:               entityID,
		ModelRef:         spi.ModelRef{EntityName: modelName, ModelVersion: modelVersion},
		Version:          version,
		CreationDate:     microToTime(createdAt),
		LastModifiedDate: microToTime(updatedAt),
	}

	// Populate additional meta from the stored meta BLOB.
	parsed, err := parseStoredMeta(metaJSON)
	if err != nil {
		return nil, err
	}
	meta.TenantID = parsed.TenantID
	meta.State = parsed.State
	meta.TransactionID = parsed.TransactionID
	meta.ChangeType = parsed.ChangeType
	meta.ChangeUser = parsed.ChangeUser
	meta.ChangeUserKind = parsed.ChangeUserKind
	meta.ChangeExecutor = parsed.ChangeExecutor
	meta.TransitionForLatestSave = parsed.TransitionForLatestSave

	return &spi.Entity{Meta: meta, Data: dataJSON}, nil
}

// scanVersionEntity scans a versioned entity from entity_versions.
// Expected columns: entity_id, model_name, model_version, version, json(data), json(meta), submit_time
func scanVersionEntity(row interface{ Scan(...any) error }) (*spi.Entity, error) {
	var (
		entityID, modelName, modelVersion string
		version                           int64
		dataJSON                          sql.NullString
		metaJSON                          sql.NullString
		submitTimeMicro                   int64
	)
	if err := row.Scan(&entityID, &modelName, &modelVersion, &version,
		&dataJSON, &metaJSON, &submitTimeMicro); err != nil {
		if err == sql.ErrNoRows {
			return nil, spi.ErrNotFound
		}
		return nil, fmt.Errorf("scan version entity: %w", err)
	}

	meta := spi.EntityMeta{
		ID:               entityID,
		ModelRef:         spi.ModelRef{EntityName: modelName, ModelVersion: modelVersion},
		Version:          version,
		CreationDate:     microToTime(submitTimeMicro),
		LastModifiedDate: microToTime(submitTimeMicro),
	}

	// Populate additional meta from the stored meta BLOB.
	parsed, err := parseStoredMeta(metaJSON)
	if err != nil {
		return nil, err
	}
	meta.TenantID = parsed.TenantID
	meta.State = parsed.State
	meta.TransactionID = parsed.TransactionID
	meta.ChangeType = parsed.ChangeType
	meta.ChangeUser = parsed.ChangeUser
	meta.ChangeUserKind = parsed.ChangeUserKind
	meta.ChangeExecutor = parsed.ChangeExecutor
	meta.TransitionForLatestSave = parsed.TransitionForLatestSave
	meta.CreationDate = parsed.CreationDate
	meta.LastModifiedDate = parsed.LastModifiedDate

	var data []byte
	if dataJSON.Valid {
		data = []byte(dataJSON.String)
	}

	return &spi.Entity{Meta: meta, Data: data}, nil
}

// pendingBase is the part of a transactional write's pending version that
// the entity's state before the write decides: its version number, change
// type and creation date. checkModelImmutableInTx finds it on the reads the
// model check takes anyway, and pendingVersion applies it.
type pendingBase struct {
	version    int64
	changeType string
	// creationDate is zero for an entity this transaction creates with this
	// write: the pending version is then dated at the write.
	creationDate time.Time
}

// pendingVersion returns the version a transactional write buffers: a copy of
// entity carrying the store's metadata for the transaction's one pending
// version of it, as a read inside the transaction returns it and as the
// commit (flushToSQLite) records it — never the values the caller left on the
// entity (the metadata is the store's).
//
// The transaction id and tenant are the transaction's; the version number,
// change type and creation date are base's (see checkModelImmutableInTx).
// The dates are provisional until the commit stamps them with its instant:
// the last-modified date is the business clock's reading at this write.
func (s *entityStore) pendingVersion(tx *spi.TransactionState, entity *spi.Entity, base pendingBase) *spi.Entity {
	now := microToTime(s.tm.factory.bizClock.Now().UnixMicro())
	cp := copyEntity(entity)
	cp.Meta.TenantID = s.tenantID
	cp.Meta.TransactionID = tx.ID
	cp.Meta.Version = base.version
	cp.Meta.ChangeType = base.changeType
	cp.Meta.LastModifiedDate = now
	cp.Meta.CreationDate = base.creationDate
	if cp.Meta.CreationDate.IsZero() {
		cp.Meta.CreationDate = now
	}
	return cp
}

// modelMismatchErr wraps spi.ErrEntityModelMismatch for entity id.
func modelMismatchErr(id string) error {
	return fmt.Errorf("entity %s: %w", id, spi.ErrEntityModelMismatch)
}

// checkModelImmutableInTx enforces that a same-transaction Save/CompareAndSave
// does not change entity's model reference: against the transaction's own
// earlier buffered write for this id when one exists, then against the
// buffered entity this transaction deleted (a create-then-delete leaves no
// committed row to check), and against committed state otherwise. Mirrors
// plugins/memory's checkModelImmutable.
//
// It returns the base of the write's pending version from the same source,
// so a transactional write reads the entities row at most once. A write that
// replaces the pending version, or follows the delete of one, keeps that
// version's number, change type and creation date: they were derived from
// the committed state when the transaction first wrote the entity. A first
// write derives them from the committed entities row as the commit does: its
// version + 1 and its created_at, UPDATED; or version 1, CREATED, when there
// is no row. The row is read whether or not it is deleted — entities rows are
// never removed, only flagged, and a soft-deleted row still carries the
// entity's model, version and creation date.
func (s *entityStore) checkModelImmutableInTx(ctx context.Context, tx *spi.TransactionState, entity *spi.Entity) (pendingBase, error) {
	id := entity.Meta.ID
	pending, ok := tx.Buffer[id]
	if !ok {
		pending, ok = s.tm.deletedBufferedEntityFor(tx.ID, id)
	}
	if ok {
		if pending.Meta.ModelRef != entity.Meta.ModelRef {
			return pendingBase{}, modelMismatchErr(id)
		}
		return pendingBase{
			version:      pending.Meta.Version,
			changeType:   pending.Meta.ChangeType,
			creationDate: pending.Meta.CreationDate,
		}, nil
	}
	var name, modelVersion string
	var version, createdAt int64
	err := s.db.QueryRowContext(ctx,
		"SELECT model_name, model_version, version, created_at FROM entities WHERE tenant_id = ? AND entity_id = ?",
		string(s.tenantID), id).Scan(&name, &modelVersion, &version, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return pendingBase{version: 1, changeType: deriveChangeType(true)}, nil
	}
	if err != nil {
		return pendingBase{}, fmt.Errorf("check existing model for entity %s: %w", id, classifyError(err))
	}
	if (spi.ModelRef{EntityName: name, ModelVersion: modelVersion}) != entity.Meta.ModelRef {
		return pendingBase{}, modelMismatchErr(id)
	}
	return pendingBase{
		version:      version + 1,
		changeType:   deriveChangeType(false),
		creationDate: microToTime(createdAt),
	}, nil
}

func (s *entityStore) SaveAll(ctx context.Context, entities iter.Seq[*spi.Entity]) ([]int64, error) {
	return spi.DefaultSaveAll(s, ctx, entities)
}

func (s *entityStore) Save(ctx context.Context, entity *spi.Entity) (int64, error) {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return 0, fmt.Errorf("Save: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return 0, fmt.Errorf("Save: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// An entity's model reference is fixed at creation; reject a same-tx
		// buffered write that would change it BEFORE it is buffered — see
		// checkModelImmutableInTx.
		base, err := s.checkModelImmutableInTx(ctx, tx, entity)
		if err != nil {
			return 0, err
		}
		// Transaction mode: write to buffer, not main store.
		cp := s.pendingVersion(tx, entity, base)
		// The buffer holds the entity's one pending version; this write
		// replaces it.
		tx.Buffer[entity.Meta.ID] = cp
		tx.WriteSet[entity.Meta.ID] = true
		// If the entity was previously marked for deletion in this tx, unmark
		// it (last-write-wins: Save after Delete → present).
		unstageDelete(tx, entity.Meta.ID)
		// No claim or model work here: the commit checks both on the
		// transaction's final entities (commitClaims).
		return 0, nil // actual version assigned at commit
	}

	// Non-transaction mode: direct write (implicit auto-commit).
	return s.saveDirectly(ctx, entity)
}

// deriveChangeType returns the change type of a saved version, used by both
// the non-tx (saveDirectly) and tx-commit write paths: CREATED for the
// entity's first version, UPDATED otherwise. It is derived from row existence,
// never taken from the caller — the change type is the store's, like the rest
// of the entity's metadata. The entities row outlives a delete, so a re-create
// after a committed delete is UPDATED, as on memory and postgres. A delete
// records DELETED on its own path.
func deriveChangeType(isNew bool) string {
	if isNew {
		return "CREATED"
	}
	return "UPDATED"
}

func (s *entityStore) saveDirectly(ctx context.Context, entity *spi.Entity) (int64, error) {
	// A direct write stamps a submit_time and commits its own sqlTx. Begin
	// floors a new transaction's snapshot under the commit gate, so this
	// write must hold the gate from the stamp through the commit: otherwise
	// a Begin in between carries SnapshotTime > submit_time while the row is
	// not yet visible on readDB, and the in-transaction reads that run there
	// would miss it. The function returns as soon as the sqlTx commits, so
	// the hold covers exactly the stamp-to-visible window. The gate is taken
	// with a background context, not the caller's: a write that has begun
	// must finish. Lock order: tx.OpMu -> commitGate -> m.mu; a direct write
	// takes no OpMu.
	_ = s.tm.acquireCommitGate(context.Background())
	defer s.tm.releaseCommitGate()

	return s.saveDirectlyLocked(ctx, entity)
}

// saveDirectlyLocked is saveDirectly's body, with the commit gate already held
// by the caller. The gate is a one-slot channel and is NOT reentrant, so a
// caller that needs the gate to span more than the write itself — the
// non-transactional CompareAndSave, whose check must be indivisible from its
// write — takes the gate once and calls this instead of saveDirectly.
func (s *entityStore) saveDirectlyLocked(ctx context.Context, entity *spi.Entity) (int64, error) {
	cp := copyEntity(entity)
	cp.Meta.TenantID = s.tenantID
	// Stamp under the monotonic floor Commit uses (nextSubmitTime), not the
	// raw clock: lastSubmitTime can stand ahead of the clock, and Begin
	// floors an open transaction's snapshot to it. A raw-clock stamp could
	// therefore land below a snapshot already open, which that transaction's
	// snapshot read would then wrongly include.
	now := microToTime(s.tm.nextSubmitTime())
	tid := string(s.tenantID)

	var existingVersion sql.NullInt64
	var existingCreatedAt sql.NullInt64
	var existingModelName, existingModelVersion sql.NullString
	err := s.db.QueryRowContext(ctx,
		"SELECT version, created_at, model_name, model_version FROM entities WHERE tenant_id = ? AND entity_id = ?",
		tid, cp.Meta.ID).Scan(&existingVersion, &existingCreatedAt, &existingModelName, &existingModelVersion)
	isNew := err == sql.ErrNoRows
	if err != nil && !isNew {
		return 0, fmt.Errorf("check existing entity: %w", err)
	}
	// An entity's model reference is fixed at creation — see
	// spi.ErrEntityModelMismatch. The row persists across delete/recreate
	// (INSERT OR REPLACE below never removes it, only the `deleted` flag
	// changes), so this check does not exempt a soft-deleted row.
	if !isNew {
		// model_name/model_version are declared NOT NULL (see the STRICT
		// entities table), so .Valid is always true here in practice. Made
		// explicit rather than relying on that: a NULL sql.NullString reads
		// back as "" via .String, which would silently compare equal to an
		// (impossible, but not type-checked) empty ModelRef field instead
		// of failing loudly on a row the schema says cannot exist.
		if !existingModelName.Valid || !existingModelVersion.Valid {
			return 0, fmt.Errorf("entity %s: existing row has a NULL model_name/model_version, which the schema declares NOT NULL", cp.Meta.ID)
		}
		if existingModelName.String != cp.Meta.ModelRef.EntityName ||
			existingModelVersion.String != cp.Meta.ModelRef.ModelVersion {
			return 0, modelMismatchErr(cp.Meta.ID)
		}
	}

	// Version numbering starts at 1 (matches the memory and postgres
	// plugins — see postgres/entity_store.go's INSERT ... VALUES (..., 1, ...)
	// and memory/entity_store.go's `var nextVersion int64 = 1`). A version of
	// 0 would be indistinguishable from Go's zero value wherever a caller
	// checks "is Version populated" (e.g. spi.EntityVersionMeta.Version, per
	// GetVersionMetadata's doc comment), so 0 is never a valid stored version.
	nextVersion := int64(1)
	createdAtMicro := timeToMicro(now)
	if !isNew {
		nextVersion = existingVersion.Int64 + 1
		createdAtMicro = existingCreatedAt.Int64
	}

	cp.Meta.Version = nextVersion
	cp.Meta.LastModifiedDate = now
	cp.Meta.ChangeType = deriveChangeType(isNew)
	// A write outside a transaction is its own transaction and records no
	// transaction id (see spi.EntityStore.CompareAndSave) — in the meta
	// document as in the entity_versions column — whatever the caller left on
	// the entity.
	cp.Meta.TransactionID = ""
	if isNew {
		cp.Meta.CreationDate = now
	} else {
		cp.Meta.CreationDate = microToTime(createdAtMicro)
	}

	metaJSON, err := marshalEntityMeta(&cp.Meta)
	if err != nil {
		return 0, fmt.Errorf("marshal meta: %w", err)
	}

	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer sqlTx.Rollback()

	// A write outside a transaction is its own commit: the claims run in its
	// own sqlTx, as the transaction flush runs them.
	if err := commitClaims(ctx, sqlTx, tid, []*spi.Entity{cp}, []string{cp.Meta.ID}); err != nil {
		return 0, err
	}

	_, err = sqlTx.ExecContext(ctx,
		`INSERT OR REPLACE INTO entities
		 (tenant_id, entity_id, model_name, model_version, version, data, meta, deleted, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, jsonb(?), jsonb(?), 0, ?, ?)`,
		tid, cp.Meta.ID, cp.Meta.ModelRef.EntityName, cp.Meta.ModelRef.ModelVersion,
		nextVersion, string(cp.Data), string(metaJSON),
		createdAtMicro, timeToMicro(now))
	if err != nil {
		return 0, fmt.Errorf("upsert entity: %w", classifyError(err))
	}

	_, err = sqlTx.ExecContext(ctx,
		`INSERT INTO entity_versions
		 (tenant_id, entity_id, model_name, model_version, version, data, meta, change_type, transaction_id, submit_time, user_id)
		 VALUES (?, ?, ?, ?, ?, jsonb(?), jsonb(?), ?, '', ?, ?)`,
		tid, cp.Meta.ID, cp.Meta.ModelRef.EntityName, cp.Meta.ModelRef.ModelVersion,
		nextVersion, string(cp.Data), string(metaJSON), cp.Meta.ChangeType, timeToMicro(now),
		cp.Meta.ChangeUser)
	if err != nil {
		return 0, fmt.Errorf("insert version: %w", classifyError(err))
	}

	if err := sqlTx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", classifyError(err))
	}
	return nextVersion, nil
}

// CompareAndSave writes entity only if its stored transaction ID is still
// expectedTxID. expectedTxID must not be empty: it is compared literally, and
// the empty string is the transaction ID a missing or deleted entity reports
// — but also the one a write taken outside a transaction stores, so an empty
// expected ID cannot tell "no entity" from "an entity written outside a
// transaction" and would overwrite the latter. It is rejected as a caller
// error, before any read or write. CompareAndSave therefore never creates an
// entity and never resurrects a deleted one; Save does that.
func (s *entityStore) CompareAndSave(ctx context.Context, entity *spi.Entity, expectedTxID string) (int64, error) {
	if expectedTxID == "" {
		return 0, fmt.Errorf("CompareAndSave: expectedTxID must not be empty")
	}
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return 0, fmt.Errorf("CompareAndSave: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return 0, fmt.Errorf("CompareAndSave: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// A write compares against the transaction's own view, and a same-tx
		// delete means the transaction sees NO entity: the current
		// transaction ID is "". expectedTxID is non-empty here, so it names a
		// version the delete has already superseded and conflicts. Nothing
		// re-creates the entity through this method — Save does that, and it
		// unstages the delete. Same answer postgres gives, where the delete
		// is applied at once.
		if tx.Deletes[entity.Meta.ID] {
			return 0, fmt.Errorf("CompareAndSave %s: %w", entity.Meta.ID, spi.ErrConflict)
		}
		// Same enforcement as Save's tx branch — see checkModelImmutableInTx.
		base, err := s.checkModelImmutableInTx(ctx, tx, entity)
		if err != nil {
			return 0, err
		}
		// A buffered own-write IS the transaction's current version of this
		// entity, so the comparison is against it, not against the committed
		// row it supersedes. An expected ID naming the buffered version
		// matches — that is how a joined callback updates an entity created
		// earlier in the same transaction; only a stale expected ID (the
		// committed version's) conflicts. The buffered entity carries this
		// transaction's ID because every in-tx write is stamped with it at
		// write time — the same value postgres's own uncommitted row holds,
		// which is what its CAS reads off its own connection.
		if buffered, ok := tx.Buffer[entity.Meta.ID]; ok {
			if buffered.Meta.TransactionID != expectedTxID {
				return 0, fmt.Errorf("CompareAndSave %s: %w", entity.Meta.ID, spi.ErrConflict)
			}
			tx.Buffer[entity.Meta.ID] = s.pendingVersion(tx, entity, base)
			tx.WriteSet[entity.Meta.ID] = true
			return 0, nil
		}

		// Check CAS against committed store (not buffer).
		current, err := s.committedTxID(ctx, entity.Meta.ID)
		if err != nil {
			return 0, err
		}
		if current != expectedTxID {
			return 0, spi.ErrConflict
		}

		// Write to buffer, replacing any pending version.
		tx.Buffer[entity.Meta.ID] = s.pendingVersion(tx, entity, base)
		tx.WriteSet[entity.Meta.ID] = true
		return 0, nil
	}

	// Non-transaction: check CAS then save, both under the commit gate. The
	// check and the write must be indivisible — the writer connection
	// serialises the writes alone, so a check taken outside the gate leaves a
	// window in which every concurrent caller naming the same expected
	// transaction ID reads it, passes, and writes, each silently clobbering
	// the last. Holding the gate across both makes exactly one caller the
	// winner and every other one ErrConflict. The gate is not reentrant, so
	// the write goes through saveDirectlyLocked, not saveDirectly. Background
	// context, as in saveDirectly: a write that has begun must finish.
	_ = s.tm.acquireCommitGate(context.Background())
	defer s.tm.releaseCommitGate()

	current, err := s.committedTxID(ctx, entity.Meta.ID)
	if err != nil {
		return 0, err
	}
	if current != expectedTxID {
		return 0, spi.ErrConflict
	}

	return s.saveDirectlyLocked(ctx, entity)
}

// committedTxID returns the transaction ID a compare-and-save compares
// against: the committed row's, or "" when there is no entity — never
// written, or deleted. A deleted entity is no entity, exactly as Get reports
// it, so its tombstone does not offer up the superseded version's ID for a
// caller to match against. "" is also what an entity written outside a
// transaction stores; the two are indistinguishable here, which is why
// CompareAndSave rejects an empty expectedTxID rather than letting it match
// either.
func (s *entityStore) committedTxID(ctx context.Context, entityID string) (string, error) {
	var txID sql.NullString
	err := s.db.QueryRowContext(ctx,
		"SELECT json_extract(json(meta), '$.transaction_id') FROM entities WHERE tenant_id = ? AND entity_id = ? AND NOT deleted",
		string(s.tenantID), entityID).Scan(&txID)
	if err != nil && err != sql.ErrNoRows {
		return "", fmt.Errorf("check transaction ID: %w", classifyError(err))
	}
	if err != nil || !txID.Valid {
		return "", nil
	}
	return txID.String, nil
}

func (s *entityStore) Get(ctx context.Context, entityID string) (*spi.Entity, error) {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return nil, fmt.Errorf("Get: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return nil, fmt.Errorf("Get: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// Check if deleted in this transaction.
		if tx.Deletes[entityID] {
			return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
		}
		// Check buffer first (read-your-own-writes).
		if buffered, ok := tx.Buffer[entityID]; ok {
			tx.ReadSet[entityID] = true
			return copyEntity(buffered), nil
		}
		// Fall back to snapshot read from entity_versions.
		e, err := s.getSnapshot(ctx, entityID, tx.SnapshotTime)
		if err != nil {
			return nil, err
		}
		tx.ReadSet[entityID] = true
		return e, nil
	}

	// Non-transaction: latest committed state.
	return s.getDirect(ctx, entityID)
}

func (s *entityStore) getDirect(ctx context.Context, entityID string) (*spi.Entity, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT entity_id, model_name, model_version, version,
		        json(data), json(meta), created_at, updated_at
		 FROM entities
		 WHERE tenant_id = ? AND entity_id = ? AND NOT deleted`,
		string(s.tenantID), entityID)
	e, err := scanEntityFromRow(row)
	if err != nil {
		if err == spi.ErrNotFound {
			return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
		}
		return nil, classifyError(err)
	}
	return e, nil
}

// getSnapshot reads the entity from entity_versions at the given snapshot time.
//
// Snapshot-time convention: submit_time <= snapshotTime (non-strict).
// This matches the memory plugin's !v.submitTime.After(snapshotTime) and is
// used consistently across getSnapshot, the tx overlay (tx_overlay.go),
// DeleteAll tx, searchPointInTimeBase, GetAsAt, and getPageAsAt.
func (s *entityStore) getSnapshot(ctx context.Context, entityID string, snapshotTime time.Time) (*spi.Entity, error) {
	snapshotMicro := timeToMicro(snapshotTime)
	row := s.db.QueryRowContext(ctx,
		`SELECT ev.entity_id, ev.model_name, ev.model_version, ev.version,
		        json(ev.data), json(ev.meta), ev.submit_time
		 FROM entity_versions ev
		 INNER JOIN (
		     SELECT entity_id, MAX(version) AS max_ver
		     FROM entity_versions
		     WHERE tenant_id = ? AND entity_id = ? AND submit_time <= ?
		     GROUP BY entity_id
		 ) latest ON ev.entity_id = latest.entity_id AND ev.version = latest.max_ver
		 WHERE ev.tenant_id = ? AND ev.change_type != 'DELETED'`,
		string(s.tenantID), entityID, snapshotMicro,
		string(s.tenantID))
	e, err := scanVersionEntity(row)
	if err != nil {
		if err == spi.ErrNotFound {
			return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
		}
		return nil, err
	}
	return e, nil
}

// trailingScan scans a row whose select list is a scanner's columns followed
// by extra columns, into the scanner's destinations and then extra.
type trailingScan struct {
	row   interface{ Scan(...any) error }
	extra []any
}

func (t trailingScan) Scan(dest ...any) error {
	return t.row.Scan(append(dest, t.extra...)...)
}

func (s *entityStore) GetAsAt(ctx context.Context, entityID string, asAt time.Time) (*spi.Entity, error) {
	// Track in read set if in tx.
	if tx := spi.GetTransaction(ctx); tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return nil, fmt.Errorf("GetAsAt: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return nil, fmt.Errorf("GetAsAt: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		tx.ReadSet[entityID] = true
	}

	// The latest version at asAt decides. A DELETED version (its change_type
	// column) means the entity did not exist then: not found. The change
	// type is read in the same statement as the version, so the decision and
	// the returned entity come from one row.
	asAtMicro := timeToMicro(asAt)
	row := s.db.QueryRowContext(ctx,
		`SELECT ev.entity_id, ev.model_name, ev.model_version, ev.version,
		        json(ev.data), json(ev.meta), ev.submit_time, ev.change_type
		 FROM entity_versions ev
		 INNER JOIN (
		     SELECT entity_id, MAX(version) AS max_ver
		     FROM entity_versions
		     WHERE tenant_id = ? AND entity_id = ? AND submit_time <= ?
		     GROUP BY entity_id
		 ) latest ON ev.entity_id = latest.entity_id AND ev.version = latest.max_ver
		 WHERE ev.tenant_id = ?`,
		string(s.tenantID), entityID, asAtMicro,
		string(s.tenantID))
	var changeType string
	e, err := scanVersionEntity(trailingScan{row: row, extra: []any{&changeType}})
	if err != nil {
		if err == spi.ErrNotFound {
			return nil, fmt.Errorf("no version of entity %s exists at %v: %w", entityID, asAt, spi.ErrNotFound)
		}
		return nil, err
	}
	if changeType == "DELETED" {
		return nil, fmt.Errorf("entity %s was deleted at requested time: %w", entityID, spi.ErrNotFound)
	}
	return e, nil
}
func (s *entityStore) Delete(ctx context.Context, entityID string) error {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return fmt.Errorf("Delete: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return fmt.Errorf("Delete: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// An entity this transaction already deleted is gone to it, as Get
		// sees.
		if tx.Deletes[entityID] {
			return fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
		}
		// Check existence: buffer first, then the transaction's snapshot.
		if buffered, inBuffer := tx.Buffer[entityID]; !inBuffer {
			// Check snapshot visibility. Only an absent entity is "not
			// found"; any other read failure is reported as it is.
			if _, err := s.getSnapshot(ctx, entityID, tx.SnapshotTime); err != nil {
				return fmt.Errorf("Delete %s: %w", entityID, err)
			}
		} else {
			// entityID is a write this transaction buffered. Delete
			// evicts it from tx.Buffer below, so flushToSQLite's delete
			// loop never flushes it separately; when the entity has no
			// committed row, without staging it here that flush would
			// find no `entities` row to soft-delete and skip writing
			// anything at all — see deletedBufferedEntities's field doc.
			s.tm.stageDeletedBufferedEntity(tx.ID, entityID, buffered)
		}
		tx.Deletes[entityID] = true
		delete(tx.Buffer, entityID)
		tx.WriteSet[entityID] = true
		// Capture attribution at STAGE time (this caller), not at commit
		// time (the eventual committer, possibly a different actor);
		// transactionManager.flushToSQLite records this entry.
		a, e := spi.AttributionFor(ctx)
		tx.DeleteAttribution[entityID] = spi.WriteAttribution{Attributed: a, Executor: e}
		return nil
	}

	// Non-transaction: begin SQLite transaction first, then check existence
	// and delete atomically (no race window between check and delete).
	//
	// The commit gate is held from the submit_time stamp through the sqlTx
	// commit, for the reason spelled out in saveDirectly: Begin floors a
	// snapshot under the same gate, so a direct write must not leave a window
	// where submit_time <= SnapshotTime but the tombstone is invisible on
	// readDB. The function returns as soon as the sqlTx commits. The gate is
	// taken with a background context, not the caller's: a write that has
	// begun must finish. Lock order: tx.OpMu -> commitGate -> m.mu; a direct
	// write takes no OpMu.
	_ = s.tm.acquireCommitGate(context.Background())
	defer s.tm.releaseCommitGate()

	tid := string(s.tenantID)
	// Stamp under the shared monotonic floor, for the reason spelled out in
	// saveDirectly: a raw-clock stamp could land below a snapshot already
	// open, which that transaction would then read as still-present.
	nowMicro := s.tm.nextSubmitTime()

	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer sqlTx.Rollback()

	var curVersion int64
	var modelName, modelVersion string
	err = sqlTx.QueryRowContext(ctx,
		"SELECT version, model_name, model_version FROM entities WHERE tenant_id = ? AND entity_id = ? AND NOT deleted",
		tid, entityID).Scan(&curVersion, &modelName, &modelVersion)
	if err == sql.ErrNoRows {
		return fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("get entity for delete: %w", err)
	}

	nextVersion := curVersion + 1

	_, err = sqlTx.ExecContext(ctx,
		"UPDATE entities SET deleted = 1, updated_at = ?, version = ? WHERE tenant_id = ? AND entity_id = ?",
		nowMicro, nextVersion, tid, entityID)
	if err != nil {
		return fmt.Errorf("soft delete entity: %w", err)
	}

	attributed, executor := spi.AttributionFor(ctx)
	tombstoneMeta, err := marshalTombstoneMeta(attributed.Kind, executor)
	if err != nil {
		return fmt.Errorf("marshal tombstone meta: %w", err)
	}

	_, err = sqlTx.ExecContext(ctx,
		`INSERT INTO entity_versions
		 (tenant_id, entity_id, model_name, model_version, version, data, meta, change_type, transaction_id, submit_time, user_id)
		 VALUES (?, ?, ?, ?, ?, NULL, jsonb(?), 'DELETED', '', ?, ?)`,
		tid, entityID, modelName, modelVersion,
		nextVersion, string(tombstoneMeta), nowMicro, attributed.ID)
	if err != nil {
		return fmt.Errorf("insert delete version: %w", classifyError(err))
	}

	// Release unique-key claims so the freed value can be claimed immediately.
	if err := releaseClaims(ctx, sqlTx, tid, entityID); err != nil {
		return fmt.Errorf("release claims on delete: %w", err)
	}

	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("commit delete: %w", classifyError(err))
	}
	return nil
}

func (s *entityStore) DeleteAll(ctx context.Context, modelRef spi.ModelRef) error {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return fmt.Errorf("DeleteAll: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return fmt.Errorf("DeleteAll: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// Stage every committed id of the model visible at the snapshot —
		// ids only, no payload bytes. Reads on readDB (see tx_overlay.go
		// for why an in-tx snapshot read on readDB is correct).
		snapshotMicro := timeToMicro(tx.SnapshotTime)
		rows, err := s.readDB.QueryContext(ctx,
			`SELECT ev.entity_id
			 FROM entity_versions ev
			 INNER JOIN (
			     SELECT entity_id, MAX(version) AS max_ver
			     FROM entity_versions
			     WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND submit_time <= ?
			     GROUP BY entity_id
			 ) latest ON ev.entity_id = latest.entity_id AND ev.version = latest.max_ver
			 WHERE ev.tenant_id = ? AND ev.change_type != 'DELETED'`,
			string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion, snapshotMicro,
			string(s.tenantID))
		if err != nil {
			return fmt.Errorf("query snapshot ids for deleteAll: %w", err)
		}
		defer rows.Close()

		// Attribution captured once for this call (this caller, this ctx)
		// and applied to every entity ID this DeleteAll stages — same
		// stage-time-not-commit-time posture as single-entity Delete.
		a, e := spi.AttributionFor(ctx)
		attribution := spi.WriteAttribution{Attributed: a, Executor: e}

		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("scan id for deleteAll: %w", err)
			}
			// An entity this transaction already deleted keeps that delete
			// and its attribution, as PostgreSQL's DeleteAll skips it.
			if tx.Deletes[id] {
				continue
			}
			tx.Deletes[id] = true
			delete(tx.Buffer, id)
			tx.WriteSet[id] = true
			tx.DeleteAttribution[id] = attribution
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("row iteration: %w", err)
		}

		// Also delete any buffered entities for this model. Same same-tx
		// create-then-delete gap as single-entity Delete — stage each
		// evicted buffered entity before evicting it, so a same-tx-created-
		// then-DeleteAll'd id whose create never separately flushed still
		// leaves a row for flushToSQLite's delete loop to soft-delete
		// instead of skipping (see deletedBufferedEntities's field doc).
		toDelete := make([]string, 0)
		for id, ent := range tx.Buffer {
			if ent.Meta.ModelRef == modelRef {
				toDelete = append(toDelete, id)
			}
		}
		for _, id := range toDelete {
			s.tm.stageDeletedBufferedEntity(tx.ID, id, tx.Buffer[id])
			delete(tx.Buffer, id)
			tx.Deletes[id] = true
			tx.WriteSet[id] = true
			tx.DeleteAttribution[id] = attribution
		}
		return nil
	}

	// Non-transaction: query all entity IDs for this model and delete each.
	//
	// The id cursor is drained fully into a slice BEFORE the delete loop, and
	// that ordering is load-bearing for two independent reasons. The writer
	// pool holds a single connection and an open cursor pins it, so Delete's
	// own BeginTx would block on the connection the cursor still holds. And
	// Delete takes the commit gate, which a concurrent commit or direct write
	// may hold while itself waiting for that same connection.
	//
	// Each Delete takes the gate for itself, so every tombstone this loop
	// writes is gated; a single outer hold would deadlock on the
	// non-reentrant gate and would gate nothing extra.
	tid := string(s.tenantID)
	rows, err := s.db.QueryContext(ctx,
		"SELECT entity_id FROM entities WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND NOT deleted",
		tid, modelRef.EntityName, modelRef.ModelVersion)
	if err != nil {
		return fmt.Errorf("query entities for deleteAll: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scan entity ID: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("row iteration: %w", err)
	}

	for _, id := range ids {
		if err := s.Delete(ctx, id); err != nil {
			return fmt.Errorf("delete entity %s: %w", id, err)
		}
	}
	return nil
}

func (s *entityStore) Exists(ctx context.Context, entityID string) (bool, error) {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return false, fmt.Errorf("Exists: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return false, fmt.Errorf("Exists: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// Check deletes first.
		if tx.Deletes[entityID] {
			return false, nil
		}
		// Check buffer.
		if _, ok := tx.Buffer[entityID]; ok {
			return true, nil
		}
		// Fall back to snapshot. Only an absent entity does not exist; any
		// other read failure is reported as it is.
		_, err := s.getSnapshot(ctx, entityID, tx.SnapshotTime)
		if errors.Is(err, spi.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("Exists %s: %w", entityID, err)
		}
		return true, nil
	}

	// Non-transaction.
	var exists bool
	err := s.db.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM entities WHERE tenant_id = ? AND entity_id = ? AND NOT deleted)",
		string(s.tenantID), entityID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check existence: %w", err)
	}
	return exists, nil
}

func (s *entityStore) Count(ctx context.Context, modelRef spi.ModelRef, asAt *time.Time) (int64, error) {
	if asAt != nil {
		// An instant reads committed history only and ignores any ambient
		// transaction, on the committed read pool.
		var count int64
		base, args := s.snapshotIDStateBase(
			spi.SearchOptions{ModelName: modelRef.EntityName, ModelVersion: modelRef.ModelVersion}, timeToMicro(*asAt))
		err := s.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+base+")", args...).Scan(&count)
		if err != nil {
			return 0, fmt.Errorf("count entities as at: %w", err)
		}
		return count, nil
	}
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return 0, fmt.Errorf("Count: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return 0, fmt.Errorf("Count: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		var n int64
		if err := s.countTx(ctx, tx, modelRef, func(string) { n++ }); err != nil {
			return 0, fmt.Errorf("Count: %w", err)
		}
		return n, nil
	}

	// Non-transaction.
	var count int64
	err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM entities WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND NOT deleted",
		string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count entities: %w", err)
	}
	return count, nil
}

// sqliteMaxVariableNumber matches the conservative default for
// SQLITE_MAX_VARIABLE_NUMBER. SQLite ≥3.32 raised the compiled-in default
// to 32766, but builds that haven't been recompiled (and embedded
// distributions older callers may load) still use 999. We pick the lower
// bound so the cap holds across all reachable SQLite builds without
// requiring runtime PRAGMA inspection.
const sqliteMaxVariableNumber = 999

// countByStateBaseParams is the number of bound parameters in the
// CountByState query that are NOT state values: tenant_id, model_name,
// model_version. Each consumed slot reduces what's left for the IN list.
const countByStateBaseParams = 3

// MaxStateFilterSize caps the number of state names accepted in a
// CountByState filter. The cap is derived from SQLite's bound-variable
// limit minus the count of other parameters bound in the same query, so
// the IN-clause `?`-list combined with the base params can never exceed
// SQLITE_MAX_VARIABLE_NUMBER. State values are already bound as
// parameters (no interpolation), but the bounded-input contract closes
// the door on a caller accidentally passing a huge list and triggering a
// driver-level "too many SQL variables" error rather than a clean
// helper-boundary rejection.
const MaxStateFilterSize = sqliteMaxVariableNumber - countByStateBaseParams

// ErrStateFilterTooLarge is returned by CountByState when the caller
// supplies more state names than MaxStateFilterSize allows. Callers can
// detect it via errors.Is — wrapped with the actual and max sizes to aid
// diagnostics without leaking SQL driver internals.
var ErrStateFilterTooLarge = errors.New("state filter exceeds maximum size")

// inPlaceholders returns `?,?,?,...` with n markers. n must be > 0 —
// callers check for the empty case. The returned string is composed
// entirely of `?` and `,` characters; no caller-supplied data is ever
// interpolated.
func inPlaceholders(n int) string {
	buf := make([]byte, 0, 2*n)
	for i := 0; i < n; i++ {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '?')
	}
	return string(buf)
}

// CountByState returns counts of non-deleted entities grouped by state for the
// given model. See SPI godoc on EntityStore.CountByState for filter semantics.
//
// The state value is stored inside the meta BLOB as JSON; we extract it via
// json_extract(json(meta), '$.state'). An indexed expression on this extraction is
// a future optimization (out of scope for this issue).
//
// In-tx callers tally the overlay cursor with an id/state projection
// (tx_overlay.go).
func (s *entityStore) CountByState(ctx context.Context, modelRef spi.ModelRef, states []string, asAt *time.Time) (map[string]int64, error) {
	if states != nil && len(states) == 0 {
		return map[string]int64{}, nil
	}
	if len(states) > MaxStateFilterSize {
		return nil, fmt.Errorf("%w: got %d, max %d", ErrStateFilterTooLarge, len(states), MaxStateFilterSize)
	}
	if asAt != nil {
		return s.countByStateAsAt(ctx, modelRef, states, *asAt)
	}

	tx := spi.GetTransaction(ctx)
	if tx != nil {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return nil, fmt.Errorf("CountByState: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return nil, fmt.Errorf("CountByState: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		var filter map[string]struct{}
		if states != nil {
			filter = make(map[string]struct{}, len(states))
			for _, st := range states {
				filter[st] = struct{}{}
			}
		}
		result := make(map[string]int64)
		err := s.countTx(ctx, tx, modelRef, func(st string) {
			if filter != nil {
				if _, ok := filter[st]; !ok {
					return
				}
			}
			result[st]++
		})
		if err != nil {
			return nil, fmt.Errorf("CountByState: %w", err)
		}
		return result, nil
	}

	// Non-transaction: aggregate at the database.
	// The base parameters bound here MUST match countByStateBaseParams —
	// MaxStateFilterSize is derived as sqliteMaxVariableNumber minus that
	// constant, so any drift here would silently let the IN-list-plus-base
	// total exceed the SQLite variable limit.
	args := make([]any, 0, countByStateBaseParams+len(states))
	args = append(args, string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion)
	if len(args) != countByStateBaseParams {
		// Defensive: if a future edit adds/removes a base bind, this trips
		// before the query reaches the driver.
		return nil, fmt.Errorf("count by state: base param count drift (got %d, want %d)",
			len(args), countByStateBaseParams)
	}
	// Entities with no $._meta.state are bucketed under "" rather than dropped,
	// preserving them for diagnostic visibility. This matches the in-tx Go path
	// which reads e.Meta.State (also "" if unset).
	q := `SELECT COALESCE(json_extract(json(meta), '$.state'), '') AS state, COUNT(*)
	      FROM entities
	      WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND NOT deleted`

	if states != nil {
		// Build IN (?, ?, ...) placeholder list. The string is built from
		// `?` markers only — no state value ever enters the query text.
		// State values are bound as SQL parameters below. Size is bounded
		// by MaxStateFilterSize above (derived from sqliteMaxVariableNumber
		// minus countByStateBaseParams).
		q += ` AND COALESCE(json_extract(json(meta), '$.state'), '') IN (` + inPlaceholders(len(states)) + `)`
		for _, st := range states {
			args = append(args, st)
		}
	}
	q += ` GROUP BY state`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("count entities by state: %w", err)
	}
	defer rows.Close()

	result := make(map[string]int64)
	for rows.Next() {
		var st string
		var n int64
		if err := rows.Scan(&st, &n); err != nil {
			return nil, fmt.Errorf("scan count by state: %w", err)
		}
		result[st] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate count by state: %w", err)
	}
	return result, nil
}

// countByStateAsAt counts the entities live at asAt by state, on the
// committed read pool, ignoring any ambient transaction. The state filter is
// applied to the grouped result rather than bound into the query, so the
// larger base parameter list cannot push a full-size filter past the
// bound-variable cap.
func (s *entityStore) countByStateAsAt(ctx context.Context, modelRef spi.ModelRef, states []string, asAt time.Time) (map[string]int64, error) {
	base, args := s.snapshotIDStateBase(
		spi.SearchOptions{ModelName: modelRef.EntityName, ModelVersion: modelRef.ModelVersion}, timeToMicro(asAt))
	rows, err := s.readDB.QueryContext(ctx,
		"SELECT COALESCE(state, '') AS st, COUNT(*) FROM ("+base+") GROUP BY st", args...)
	if err != nil {
		return nil, fmt.Errorf("count entities by state as at: %w", err)
	}
	defer rows.Close()
	var filter map[string]struct{}
	if states != nil {
		filter = make(map[string]struct{}, len(states))
		for _, st := range states {
			filter[st] = struct{}{}
		}
	}
	result := make(map[string]int64)
	for rows.Next() {
		var st string
		var n int64
		if err := rows.Scan(&st, &n); err != nil {
			return nil, fmt.Errorf("scan count by state as at: %w", err)
		}
		if filter != nil {
			if _, ok := filter[st]; !ok {
				continue
			}
		}
		result[st] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate count by state as at: %w", err)
	}
	return result, nil
}

// GetPage returns a page of modelRef's entities in canonical (byte-wise)
// entity-ID order. See spi.EntityStore.GetPage's doc comment for the full
// contract: limit>=1 && offset>=0 is required; asAt==nil reads the live
// (in-tx overlay, when a transaction is ambient) view and, in-tx,
// unconditionally records every returned entity in the transaction's
// read-set; asAt!=nil ignores any ambient transaction and reads
// committed-only state as of that instant.
//
// Non-tx reads (both asAt==nil and asAt!=nil) stream from the dedicated
// reader connection (readDB), not the writer db — consistent with the
// non-tx Iterate pathway (see grouped_stats.go), since GetPage's page can
// be as large as the caller's limit and pinning that to the writer's
// single-connection pool would starve concurrent writes.
func (s *entityStore) GetPage(ctx context.Context, modelRef spi.ModelRef, limit, offset int, asAt *time.Time) ([]*spi.Entity, error) {
	if limit < 1 {
		return nil, fmt.Errorf("GetPage: limit must be >= 1")
	}
	if offset < 0 {
		return nil, fmt.Errorf("GetPage: offset must be >= 0")
	}

	if asAt != nil {
		return s.getPageAsAt(ctx, modelRef, limit, offset, *asAt)
	}

	tx := spi.GetTransaction(ctx)
	if tx == nil {
		return s.getPageDirect(ctx, modelRef, limit, offset)
	}
	return s.getPageTx(ctx, tx, modelRef, limit, offset)
}

// getPageDirectQuery is the SQL getPageDirect executes. Declared as a const
// so the EXPLAIN QUERY PLAN coverage in entity_page_plan_test.go asserts the
// plan of THIS query — a hand-copied transcription there would keep passing
// against a stale plan after the production query drifted.
const getPageDirectQuery = `SELECT entity_id, model_name, model_version, version,
		        json(data), json(meta), created_at, updated_at
		 FROM entities
		 WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND NOT deleted
		 ORDER BY entity_id
		 LIMIT ? OFFSET ?`

// getPageDirect is the non-tx, asAt==nil path: the entities table's current
// state, paged in SQL via ORDER BY entity_id LIMIT/OFFSET (idx_entities_model_id
// serves both the WHERE equality and the ORDER BY without a separate sort —
// see migrations/000006_search_epoch.up.sql).
func (s *entityStore) getPageDirect(ctx context.Context, modelRef spi.ModelRef, limit, offset int) ([]*spi.Entity, error) {
	rows, err := s.readDB.QueryContext(ctx, getPageDirectQuery,
		string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("GetPage: query: %w", err)
	}
	defer rows.Close()

	page := []*spi.Entity{}
	for rows.Next() {
		e, err := scanEntityFromRow(rows)
		if err != nil {
			return nil, err
		}
		page = append(page, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetPage: row iteration: %w", err)
	}
	return page, nil
}

// getPageAsAt is the asAt!=nil path: a committed-only snapshot join
// (searchSnapshotBase — the same base query getSnapshot/the tx overlay
// (tx_overlay.go) use), paged via ORDER BY ev.entity_id
// LIMIT/OFFSET. Ignores any ambient transaction, reading committed-only state.
func (s *entityStore) getPageAsAt(ctx context.Context, modelRef spi.ModelRef, limit, offset int, asAt time.Time) ([]*spi.Entity, error) {
	searchOpts := spi.SearchOptions{ModelName: modelRef.EntityName, ModelVersion: modelRef.ModelVersion}
	query, args := s.searchSnapshotBase(searchOpts, timeToMicro(asAt))
	query += " ORDER BY ev.entity_id LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("GetPage: asAt query: %w", err)
	}
	defer rows.Close()

	page := []*spi.Entity{}
	for rows.Next() {
		e, err := scanVersionEntity(rows)
		if err != nil {
			return nil, err
		}
		page = append(page, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetPage: asAt row iteration: %w", err)
	}
	return page, nil
}

// getPageTx is the in-tx, asAt==nil path: the same overlay cursor Iterate
// uses (tx_overlay.go), pulled offset+limit times. The first offset merged
// rows are discarded as they are pulled, so peak memory is one page plus the
// buffered adds — never the committed prefix. Every entity on the returned
// page is recorded into the read-set unconditionally (GetPage's SPI
// contract; it has no TrackingRead knob).
func (s *entityStore) getPageTx(ctx context.Context, tx *spi.TransactionState, modelRef spi.ModelRef, limit, offset int) ([]*spi.Entity, error) {
	tx.OpMu.RLock()
	defer tx.OpMu.RUnlock()
	if tx.RolledBack {
		return nil, fmt.Errorf("GetPage: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
	}
	if tx.Closed {
		return nil, fmt.Errorf("GetPage: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
	}
	overlay, err := s.openTxOverlay(ctx, tx, modelRef, spi.Filter{}, projectFull)
	if err != nil {
		return nil, fmt.Errorf("GetPage: %w", err)
	}
	defer overlay.Close()

	for skipped := 0; skipped < offset; skipped++ {
		_, ok, err := overlay.pull()
		if err != nil {
			return nil, fmt.Errorf("GetPage: %w", err)
		}
		if !ok {
			return []*spi.Entity{}, nil
		}
	}
	page := make([]*spi.Entity, 0, limit)
	for len(page) < limit {
		e, ok, err := overlay.pull()
		if err != nil {
			return nil, fmt.Errorf("GetPage: %w", err)
		}
		if !ok {
			break
		}
		page = append(page, e)
	}
	for _, e := range page {
		tx.ReadSet[e.Meta.ID] = true
	}
	return page, nil
}

// getVersionByTransactionQuery is the SQL GetVersionByTransaction executes.
// Declared as a const for the same reason as getPageDirectQuery: the EXPLAIN
// QUERY PLAN coverage asserts the plan of THIS query, not a copy of it.
const getVersionByTransactionQuery = `SELECT ev.entity_id, ev.model_name, ev.model_version, ev.version,
		        json(ev.data), json(ev.meta), ev.submit_time,
		        ev.change_type, ev.user_id, ev.transaction_id
		 FROM entity_versions ev
		 WHERE ev.tenant_id = ? AND ev.entity_id = ? AND ev.transaction_id = ?
		   AND ev.change_type != 'DELETED'
		 LIMIT 1`

// GetVersionByTransaction returns the version of entityID that transaction
// txID wrote (a transaction records at most one version per entity). DELETED
// tombstones never match — see spi.EntityStore.GetVersionByTransaction's doc
// comment — and an empty txID never matches, even a stored-empty one from a
// non-transactional write, so it is rejected pre-query rather than reaching
// SQL at all.
//
// Reads on the dedicated reader connection (readDB), not the writer db, for
// the reason GetPage states: entity_versions rows only become visible on
// commit (the transaction manager buffers writes in memory and flushes them
// in one sqlTx — see txmanager.go), so there is no ambient SQL transaction
// for this read to join, and holding the writer's single connection for an
// audit read starves concurrent writes.
func (s *entityStore) GetVersionByTransaction(ctx context.Context, entityID, txID string) (*spi.EntityVersion, error) {
	if txID == "" {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}

	row := s.readDB.QueryRowContext(ctx, getVersionByTransactionQuery,
		string(s.tenantID), entityID, txID)

	var (
		eid, modelName, modelVersion    string
		version                         int64
		dataJSON                        sql.NullString
		metaJSON                        sql.NullString
		submitTimeMicro                 int64
		changeType, userID, transaction string
	)
	if err := row.Scan(&eid, &modelName, &modelVersion, &version,
		&dataJSON, &metaJSON, &submitTimeMicro,
		&changeType, &userID, &transaction); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
		}
		return nil, fmt.Errorf("GetVersionByTransaction: scan: %w", classifyError(err))
	}

	ev := &spi.EntityVersion{
		ChangeType: changeType,
		User:       userID,
		Timestamp:  microToTime(submitTimeMicro),
		Version:    version,
	}

	parsedMeta, err := parseStoredMeta(metaJSON)
	if err != nil {
		return nil, fmt.Errorf("GetVersionByTransaction: %w", err)
	}
	ev.AttributedKind = parsedMeta.ChangeUserKind
	ev.Executor = parsedMeta.ChangeExecutor

	meta := spi.EntityMeta{
		ID:               eid,
		ModelRef:         spi.ModelRef{EntityName: modelName, ModelVersion: modelVersion},
		Version:          version,
		CreationDate:     microToTime(submitTimeMicro),
		LastModifiedDate: microToTime(submitTimeMicro),
		TransactionID:    transaction,
		ChangeType:       changeType,
		ChangeUser:       userID,
	}
	meta.TenantID = parsedMeta.TenantID
	meta.State = parsedMeta.State
	meta.CreationDate = parsedMeta.CreationDate
	meta.LastModifiedDate = parsedMeta.LastModifiedDate
	meta.TransitionForLatestSave = parsedMeta.TransitionForLatestSave
	meta.ChangeUserKind = parsedMeta.ChangeUserKind
	meta.ChangeExecutor = parsedMeta.ChangeExecutor
	var data []byte
	if dataJSON.Valid {
		data = []byte(dataJSON.String)
	}
	ev.Entity = &spi.Entity{Meta: meta, Data: data}

	return ev, nil
}

// GetVersionMetadata returns entityID's version metadata — no entity
// payload, just the audit trail — newest first, ties broken by Version
// DESC. Version is strictly monotonic per entity and submit_time is
// non-decreasing across sequential writes (the writer connection serializes
// all commits), so ORDER BY version DESC alone yields the same order as
// "Timestamp DESC, Version DESC" would. opts.From/opts.Until bound the
// window inclusively; opts.Limit caps the row count (0 means all). The
// query never selects the data column — see spi.EntityStore.GetVersionMetadata's
// doc comment; this method surfaces audit metadata only.
//
// Existence is checked independently of the From/Until window (matching
// the memory plugin's GetVersionMetadata, which checks "no versions at
// all" before filtering): an entity with versions, none of which fall
// inside the requested window, returns an empty slice with a nil error —
// ErrNotFound is reserved for an entity with no version rows whatsoever.
//
// Reads on the dedicated reader connection (readDB) — see
// GetVersionByTransaction for why an audit read never needs the writer's
// single connection.
func (s *entityStore) GetVersionMetadata(ctx context.Context, entityID string, opts spi.VersionMetadataOptions) ([]spi.EntityVersionMeta, error) {
	query := `SELECT version, change_type, submit_time, json(meta), user_id, transaction_id
	          FROM entity_versions
	          WHERE tenant_id = ? AND entity_id = ?`
	args := []any{string(s.tenantID), entityID}

	if opts.From != nil {
		query += " AND submit_time >= ?"
		args = append(args, timeToMicro(*opts.From))
	}
	if opts.Until != nil {
		query += " AND submit_time <= ?"
		args = append(args, timeToMicro(*opts.Until))
	}
	query += " ORDER BY version DESC"
	if opts.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, opts.Limit)
	}

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("GetVersionMetadata: query: %w", err)
	}
	defer rows.Close()

	var result []spi.EntityVersionMeta
	for rows.Next() {
		var (
			version         int64
			changeType      string
			submitTimeMicro int64
			metaJSON        sql.NullString
			userID          string
			transactionID   string
		)
		if err := rows.Scan(&version, &changeType, &submitTimeMicro, &metaJSON, &userID, &transactionID); err != nil {
			return nil, fmt.Errorf("GetVersionMetadata: scan: %w", err)
		}

		m := spi.EntityVersionMeta{
			Version:       version,
			ChangeType:    changeType,
			Timestamp:     microToTime(submitTimeMicro),
			User:          userID,
			TransactionID: transactionID,
			Deleted:       changeType == "DELETED",
		}
		parsed, err := parseStoredMeta(metaJSON)
		if err != nil {
			return nil, fmt.Errorf("GetVersionMetadata: %w", err)
		}
		m.AttributedKind = parsed.ChangeUserKind
		m.Executor = parsed.ChangeExecutor
		m.Transition = parsed.TransitionForLatestSave
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetVersionMetadata: row iteration: %w", err)
	}

	if len(result) == 0 {
		// Disambiguate "no versions at all" (ErrNotFound) from "has
		// versions, none inside the requested window" (empty slice, nil
		// error) with a second, window-less existence probe — paid only on
		// this already-empty path, never on the common non-empty one.
		var exists bool
		if err := s.readDB.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM entity_versions WHERE tenant_id = ? AND entity_id = ?)",
			string(s.tenantID), entityID).Scan(&exists); err != nil {
			return nil, fmt.Errorf("GetVersionMetadata: existence check: %w", err)
		}
		if !exists {
			return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
		}
		return []spi.EntityVersionMeta{}, nil
	}
	return result, nil
}
