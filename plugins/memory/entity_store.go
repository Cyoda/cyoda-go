package memory

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sort"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// entityVersion is one version of an entity in the per-entity history.
//
// Invariant: once an entityVersion is appended to the per-entity []entityVersion
// slice and the write lock is released, its fields are NEVER mutated. Iterators
// and snapshots may hold *entityVersion or *spi.Entity (via the .entity field)
// pointers and read them lock-free after releasing the read lock. This invariant
// is load-bearing for the snapshot-then-iterate pattern in Iterate / GroupedAggregator.
//
// If you add a code path that mutates a published entityVersion, fix the
// invariant doc here AND audit the memory plugin's Iterate/GroupedAggregator
// implementations.
type entityVersion struct {
	entity *spi.Entity
	// version is this row's version number, populated for EVERY row
	// including DELETED tombstones (entity is nil there, so Meta.Version
	// is unavailable — this field is the single source of truth GetVersionMetadata
	// and GetVersionByTransaction read, fixing a prior zero-Version tombstone
	// bug where a deleted row's version was unrecoverable).
	version       int64
	transactionID string
	submitTime    time.Time // set at save time (or at transaction commit time later)
	deleted       bool
	changeType    string
	user          string
	// changeUserKind and executor carry the follow-on-action attribution
	// (see docs/superpowers/plans/2026-07-23-attribute-followon-actions.md).
	// Populated independently of entity — entity is nil for DELETED
	// versions, but attribution must not be (see GetVersionMetadata).
	changeUserKind spi.PrincipalKind
	executor       spi.Principal
	// modelRef records the entity's model reference for a DELETED tombstone
	// only (entity is nil there, so it carries no ModelRef of its own).
	// Needed because a transaction that creates and deletes the same id
	// before committing never separately flushes the create — the buffered
	// create is evicted from tx.Buffer by Delete, so the tombstone this
	// commit appends is the ONLY committed version, and it is the sole
	// place left to record the model an entity-immutability check (see
	// modelRefOfLocked) can read once that create is gone. txmanager.Commit's
	// delete flush is the ONLY site that populates it, from the transaction's
	// own buffered-then-evicted create (see stageDeletedBufferEntity), and only
	// when the entity has no prior committed version at all. Left zero-value
	// on every other tombstone, because modelRefOfLocked never needs it there:
	// a live version elsewhere in the history already carries the model.
	//
	// The non-transactional Delete path (see Delete) deliberately sets nothing
	// here and needs nothing: it refuses to delete an entity whose latest
	// version is absent or already a tombstone, so a live version — the one it
	// just read — always remains ahead of the tombstone it appends, and
	// firstNonTombstone finds the model there.
	modelRef spi.ModelRef
}

// firstNonTombstone returns the first version in versions with a non-nil
// entity — i.e. the entity's earliest still-recoverable snapshot. A
// version's entity is nil only for a DELETED tombstone (see entityVersion's
// doc comment above); versions[0] is NOT guaranteed to be one, because a
// transaction that creates and deletes the same id before committing never
// separately flushes the create (see modelRef's doc comment) — the
// committed history in that case begins with a tombstone. A caller that
// needs the entity's model and finds no non-nil entity here falls back to a
// tombstone's own modelRef (see modelRefOfLocked); the creation date comes
// from creationDateOf.
func firstNonTombstone(versions []entityVersion) (*spi.Entity, bool) {
	for _, v := range versions {
		if v.entity != nil {
			return v.entity, true
		}
	}
	return nil, false
}

// creationDateOf returns the creation date of an entity with committed
// history versions: the instant the transaction that created it committed,
// which every later version carries forward. That is versions[0]'s creation
// date, or, when the history begins with the tombstone a create and a delete
// in one transaction commit (see modelRef's doc comment), that tombstone's
// commit instant. false for an entity with no committed version.
func creationDateOf(versions []entityVersion) (time.Time, bool) {
	if len(versions) == 0 {
		return time.Time{}, false
	}
	if first := versions[0]; first.entity != nil {
		return first.entity.Meta.CreationDate, true
	}
	return versions[0].submitTime, true
}

// lastVersion is the number of the entity's newest row of any kind,
// tombstones included, or 0 when it has none. A new row takes
// lastVersion+1, so a number is never reused after a delete.
func lastVersion(versions []entityVersion) int64 {
	if len(versions) == 0 {
		return 0
	}
	return versions[len(versions)-1].version
}

type EntityStore struct {
	tenant  spi.TenantID
	factory *StoreFactory
}

// unstageDelete removes a staged delete for id from BOTH maps the delete
// occupies (Deletes and DeleteAttribution always cover the same key set).
func unstageDelete(tx *spi.TransactionState, id string) {
	delete(tx.Deletes, id)
	delete(tx.DeleteAttribution, id)
}

func copyEntity(e *spi.Entity) *spi.Entity {
	cp := &spi.Entity{Meta: e.Meta, Data: make([]byte, len(e.Data))}
	copy(cp.Data, e.Data)
	return cp
}

// deriveChangeType returns the change type of a saved version: CREATED for the
// entity's first version, UPDATED otherwise. It is derived from the store's
// own history, never taken from the caller — the change type is the store's,
// like the rest of the entity's metadata, and the engine builds an entity with
// a value read before its transaction began. hasPriorVersion is true whenever
// the entity has any earlier version, live or a tombstone, so a re-create after
// a committed delete is UPDATED, as on sqlite and postgres. A delete records
// DELETED on its own path.
func deriveChangeType(hasPriorVersion bool) string {
	if !hasPriorVersion {
		return "CREATED"
	}
	return "UPDATED"
}

// pendingBase is the part of a transactional write's pending version that
// the entity's state before the write decides: its version number, change
// type and creation date. checkModelImmutable finds it on the reads the model
// check takes anyway, and pendingVersion applies it.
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
// commit records it — never the values the caller left on the entity (the
// metadata is the store's).
//
// The transaction id and tenant are the transaction's; the version number,
// change type and creation date are base's (see checkModelImmutable). The
// dates are provisional until the commit stamps them with its instant: the
// last-modified date is the business clock's reading at this write.
func (s *EntityStore) pendingVersion(tx *spi.TransactionState, entity *spi.Entity, base pendingBase) *spi.Entity {
	now := s.factory.bizClock.Now().Round(0)
	cp := copyEntity(entity)
	cp.Meta.TenantID = s.tenant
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

// getSnapshotVersion returns a copy of entityID's latest version whose
// submitTime <= snapshotTime. Submit times increase from version to version,
// so it is found by binary search. Caller must hold at least
// s.factory.entityMu.RLock().
func (s *EntityStore) getSnapshotVersion(entityID string, snapshotTime time.Time) (*spi.Entity, error) {
	versions := s.factory.entityData[s.tenant][entityID]
	v := lastFrom(versions, func(v entityVersion) time.Time { return v.submitTime }, &snapshotTime)
	if v.deleted {
		return nil, fmt.Errorf("entity %s was deleted at requested time: %w", entityID, spi.ErrNotFound)
	}
	if v.entity == nil {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}
	return copyEntity(v.entity), nil
}

// modelRefOfLocked returns the model reference id was first saved under, and
// whether id has any known history at all. An entity's model reference never
// changes after creation (see spi.ErrEntityModelMismatch), so this is the
// entity's model for its whole lifetime, including through delete/recreate.
//
// versions[0].entity is NOT always non-nil: a transaction that creates and
// deletes the same id before committing never separately flushes the
// create — only the tombstone txmanager.Commit's delete flush appends is
// committed, at index 0, with a nil entity (see entityVersion's doc
// comment and firstNonTombstone). This function therefore prefers the
// first version with a live entity, and falls back to a tombstone's own
// stamped modelRef when every version is a tombstone (that stamp is what
// makes the model recoverable even though the create itself never
// materialized as a live version — see modelRef's field doc). A tombstone
// with a zero modelRef reports "unknown" (false) rather than a false
// positive/negative on an empty ModelRef.
//
// Caller must hold f.entityMu (read or write).
func (f *StoreFactory) modelRefOfLocked(tid spi.TenantID, id string) (spi.ModelRef, bool) {
	versions := f.entityData[tid][id]
	if e, ok := firstNonTombstone(versions); ok {
		return e.Meta.ModelRef, true
	}
	for _, v := range versions {
		if v.deleted && v.modelRef != (spi.ModelRef{}) {
			return v.modelRef, true
		}
	}
	return spi.ModelRef{}, false
}

// modelMismatchErr wraps spi.ErrEntityModelMismatch for entity id.
func modelMismatchErr(id string) error {
	return fmt.Errorf("entity %s: %w", id, spi.ErrEntityModelMismatch)
}

// checkModelImmutable enforces that a same-transaction Save/CompareAndSave
// does not change entity's model reference, comparing against the
// transaction's own earlier buffered write for this id when one exists
// (last-write-wins to a mismatched model is still a mismatch), then against
// a buffered write this transaction deleted, and against committed state
// otherwise — a same-tx staged delete does not exempt this check, since the
// entity's model is fixed for the entity ID regardless of delete/recreate.
//
// It returns the base of the write's pending version from the same source.
// A write that replaces the pending version, or follows the delete of one,
// keeps that version's number, change type and creation date: they were
// derived from the committed history when the transaction first wrote the
// entity. A first write derives them from the committed history as the
// commit does: the previous version's number + 1, CREATED for the entity's
// first version, else UPDATED, and the entity's creation date
// (creationDateOf).
func (s *EntityStore) checkModelImmutable(tx *spi.TransactionState, entity *spi.Entity) (pendingBase, error) {
	id := entity.Meta.ID
	pending, ok := tx.Buffer[id]
	if !ok {
		pending, ok = s.factory.txManager.deletedBufferEntity(tx.ID, id)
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
	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()
	if ref, ok := s.factory.modelRefOfLocked(s.tenant, id); ok && ref != entity.Meta.ModelRef {
		return pendingBase{}, modelMismatchErr(id)
	}
	versions := s.factory.entityData[s.tenant][id]
	base := pendingBase{version: lastVersion(versions) + 1, changeType: deriveChangeType(len(versions) > 0)}
	base.creationDate, _ = creationDateOf(versions)
	return base, nil
}

func (s *EntityStore) SaveAll(ctx context.Context, entities iter.Seq[*spi.Entity]) ([]int64, error) {
	return spi.DefaultSaveAll(s, ctx, entities)
}

func (s *EntityStore) Save(ctx context.Context, entity *spi.Entity) (int64, error) {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		// Hold tx.OpMu.RLock for the duration of the buffer mutation so
		// that Commit/Rollback (which take tx.OpMu.Lock) cannot race with
		// writes to tx.Buffer / tx.WriteSet. Lock order matches
		// txmanager.Commit: tx.OpMu before factory.entityMu.
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return 0, fmt.Errorf("Save: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return 0, fmt.Errorf("Save: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// An entity's model reference is fixed at creation (see
		// spi.EntityMeta.ModelRef's doc comment); reject a same-tx buffered
		// write that would change it BEFORE it is buffered — a buffered
		// write already looks committed to every subsequent read this
		// transaction takes, so deferring the check to flush time would let
		// the caller believe a rejected write had succeeded.
		base, err := s.checkModelImmutable(tx, entity)
		if err != nil {
			return 0, err
		}
		// Transaction mode: write to buffer, not main store. A later write
		// of the same entity replaces the buffered one: the transaction
		// records one version per entity.
		tx.Buffer[entity.Meta.ID] = s.pendingVersion(tx, entity, base)
		tx.WriteSet[entity.Meta.ID] = true
		// If the entity was previously marked for deletion in this tx, unmark it
		// (last-write-wins: Save-after-Delete → present). Keeps tx.Buffer and
		// tx.Deletes/DeleteAttribution mutually exclusive, the invariant
		// txmanager.Commit assumes and that Search / Iterate / commit all rely
		// on to agree. Mirrors plugins/sqlite/entity_store.go Save.
		unstageDelete(tx, entity.Meta.ID)
		// No claim and no model work here: the commit computes the claims
		// from the transaction's final entities and their stored models.
		return 0, nil // actual version assigned at commit
	}

	// Non-transaction mode: direct write (implicit auto-commit).
	s.factory.entityMu.Lock()
	defer s.factory.entityMu.Unlock()
	return s.saveUnlocked(entity)
}

// CompareAndSave writes entity only if its stored transaction ID is still
// expectedTxID. expectedTxID must not be empty: it is compared literally, and
// the empty string is the transaction ID a missing or deleted entity reports
// — but also the one a write taken outside a transaction stores, so an empty
// expected ID cannot tell "no entity" from "an entity written outside a
// transaction" and would overwrite the latter. It is rejected as a caller
// error, before any read or write. CompareAndSave therefore never creates an
// entity and never resurrects a deleted one; Save does that.
func (s *EntityStore) CompareAndSave(ctx context.Context, entity *spi.Entity, expectedTxID string) (int64, error) {
	if expectedTxID == "" {
		return 0, fmt.Errorf("CompareAndSave: expectedTxID must not be empty")
	}
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		// Hold tx.OpMu.RLock for the duration of the CAS+buffer mutation
		// so that Commit/Rollback (which take tx.OpMu.Lock) cannot race
		// with writes to tx.Buffer / tx.WriteSet. Lock order matches
		// txmanager.Commit: tx.OpMu before factory.entityMu.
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
		// unstages the delete. Same answer postgres gives.
		if tx.Deletes[entity.Meta.ID] {
			return 0, fmt.Errorf("CompareAndSave %s: %w", entity.Meta.ID, spi.ErrConflict)
		}
		// Same enforcement as Save's tx branch — see checkModelImmutable.
		base, err := s.checkModelImmutable(tx, entity)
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
		// Check CAS against main store (committed data), not buffer.
		// Hold entityMu.RLock through both version check AND buffer write
		// to prevent TOCTOU. Wrap in an IIFE so the unlock runs via defer
		// (per .claude/rules/go-mutex-discipline.md).
		var conflict bool
		func() {
			s.factory.entityMu.RLock()
			defer s.factory.entityMu.RUnlock()
			if currentTxIDLocked(s.factory.entityData[s.tenant][entity.Meta.ID]) != expectedTxID {
				conflict = true
				return
			}
			// Write to buffer under the same lock hold.
			tx.Buffer[entity.Meta.ID] = s.pendingVersion(tx, entity, base)
			tx.WriteSet[entity.Meta.ID] = true
		}()
		if conflict {
			return 0, spi.ErrConflict
		}
		return 0, nil
	}

	// Non-transaction: the same literal comparison, against committed data.
	s.factory.entityMu.Lock()
	defer s.factory.entityMu.Unlock()

	if currentTxIDLocked(s.factory.entityData[s.tenant][entity.Meta.ID]) != expectedTxID {
		return 0, spi.ErrConflict
	}

	return s.saveUnlocked(entity)
}

// currentTxIDLocked returns the transaction ID a compare-and-save compares
// against: the latest committed version's, or "" when there is no entity —
// never written, or deleted. A deleted entity is no entity, exactly as Get
// reports it, so its tombstone does not expose the superseded version's ID.
// "" is also what an entity written outside a transaction stores; the two
// are indistinguishable here, which is why CompareAndSave rejects an empty
// expectedTxID rather than letting it match either.
// The caller must hold factory.entityMu (read or write).
func currentTxIDLocked(versions []entityVersion) string {
	if len(versions) == 0 {
		return ""
	}
	latest := versions[len(versions)-1]
	if latest.deleted || latest.entity == nil {
		return ""
	}
	return latest.entity.Meta.TransactionID
}

// saveUnlocked performs a write outside a transaction without acquiring the
// lock. The caller must hold s.factory.entityMu (write lock). The write is its
// own transaction: it reads the unique keys of the entity's stored model and
// enforces them in the caller's critical section, so the check and the write
// are atomic with every commit and every other save.
func (s *EntityStore) saveUnlocked(entity *spi.Entity) (int64, error) {
	tid := s.tenant
	eid := entity.Meta.ID

	// An entity's model is fixed at creation: a write under another model is
	// refused before its unique keys are computed or checked, as on postgres
	// and sqlite.
	if ref, ok := s.factory.modelRefOfLocked(tid, eid); ok && ref != entity.Meta.ModelRef {
		return 0, modelMismatchErr(eid)
	}

	modelKeys := s.factory.modelKeys(tid, []spi.ModelRef{entity.Meta.ModelRef})
	newClaims, err := spi.ComputeClaims(modelKeys[entity.Meta.ModelRef], entity.Data)
	if err != nil {
		return 0, err // ErrPartialUniqueKey family
	}
	model := entity.Meta.ModelRef.EntityName
	version := entity.Meta.ModelRef.ModelVersion
	for _, c := range newClaims {
		k := claimKey{tenant: string(tid), model: model, version: version, keyID: c.KeyID, signature: c.Signature}
		if holder, exists := s.factory.uniqueClaims[k]; exists && holder != eid {
			return 0, spi.ErrUniqueViolation
		}
	}

	versions := s.factory.entityData[tid][eid]
	nextVersion := lastVersion(versions) + 1

	// Stamped under the non-decreasing floor a commit uses (nextSubmitTime), not
	// the raw clock: the floor can stand ahead of the clock, and Begin floors
	// a new transaction's SnapshotTime to it, so a raw-clock stamp could land
	// at or below a snapshot already open.
	now := s.factory.txManager.nextSubmitTime()
	changeType := deriveChangeType(len(versions) > 0)

	// The entity's creation date if it has committed history (see
	// creationDateOf), else this write's instant.
	//
	// A caller-supplied CreationDate is IGNORED, not used as a fallback: the
	// creation date is the store's, not the caller's (see
	// spi.EntityMeta.CreationDate). The engine builds an entity with its own
	// clock BEFORE it opens a transaction, so honouring that value dated a
	// created entity at the moment the write started rather than the moment
	// it was published — a gap as long as the transaction, processor
	// callouts included. Pinned by spitest's Save/CallerCreationDateIgnored.
	creationDate := now
	if d, ok := creationDateOf(versions); ok {
		creationDate = d
	}

	// No TransactionID: a write outside a transaction is its own transaction
	// and records none (see spi.EntityStore.CompareAndSave), whatever the
	// caller left on the entity.
	saved := &spi.Entity{
		Meta: spi.EntityMeta{
			ID:                      eid,
			TenantID:                tid,
			ModelRef:                entity.Meta.ModelRef,
			State:                   entity.Meta.State,
			Version:                 nextVersion,
			CreationDate:            creationDate,
			LastModifiedDate:        now,
			ChangeType:              changeType,
			ChangeUser:              entity.Meta.ChangeUser,
			ChangeUserKind:          entity.Meta.ChangeUserKind,
			ChangeExecutor:          entity.Meta.ChangeExecutor,
			TransitionForLatestSave: entity.Meta.TransitionForLatestSave,
		},
		Data: make([]byte, len(entity.Data)),
	}
	copy(saved.Data, entity.Data)

	s.factory.appendVersion(tid, eid, entityVersion{
		entity:         saved,
		version:        nextVersion,
		transactionID:  "",
		submitTime:     now,
		changeType:     changeType,
		user:           entity.Meta.ChangeUser,
		changeUserKind: entity.Meta.ChangeUserKind,
		executor:       entity.Meta.ChangeExecutor,
	})

	// Apply unique-key claims: release old (handles update-moves-key) then insert new.
	s.factory.releaseClaims(string(tid), eid)
	s.factory.insertClaims(eid, string(tid), model, version, newClaims)

	return nextVersion, nil
}

func (s *EntityStore) Get(ctx context.Context, entityID string) (*spi.Entity, error) {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		// Hold tx.OpMu.RLock for the duration of the tx-state reads and
		// the ReadSet write so Commit/Rollback (which take tx.OpMu.Lock)
		// cannot race with us. Lock order matches txmanager.Commit:
		// tx.OpMu before factory.entityMu.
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
		// Fall back to main store with snapshot read.
		s.factory.entityMu.RLock()
		defer s.factory.entityMu.RUnlock()
		tx.ReadSet[entityID] = true
		return s.getSnapshotVersion(entityID, tx.SnapshotTime)
	}

	// Non-transaction: existing behavior (latest committed).
	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()

	versions, ok := s.factory.entityData[s.tenant][entityID]
	if !ok || len(versions) == 0 {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}
	latest := versions[len(versions)-1]
	if latest.deleted {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}
	return copyEntity(latest.entity), nil
}

func (s *EntityStore) GetAsAt(ctx context.Context, entityID string, asAt time.Time) (*spi.Entity, error) {
	// Take tx.OpMu BEFORE factory.entityMu to preserve the lock order
	// established by Save/CompareAndSave and txmanager.Commit. Historical
	// queries always read committed data, but the in-tx tx.RolledBack
	// read and tx.ReadSet write must be serialised against Commit/Rollback
	// (which take tx.OpMu.Lock).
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

	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()
	return s.getSnapshotVersion(entityID, asAt)
}

func (s *EntityStore) Delete(ctx context.Context, entityID string) error {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		// Hold tx.OpMu.RLock for the duration of the existence check and
		// the tx.Deletes / tx.Buffer / tx.WriteSet mutations so Commit/
		// Rollback (which take tx.OpMu.Lock) cannot race with us. Lock
		// order: tx.OpMu before factory.entityMu.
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
		// Check existence: buffer first, then the transaction's snapshot, as
		// every backend does. An entity the snapshot sees, deleted and
		// committed by another transaction since, is staged: the commit
		// then loses the write race (spi.ErrConflict), not this call. Wrap
		// the entityMu hold in an IIFE so the unlock runs via defer.
		if buffered, inBuffer := tx.Buffer[entityID]; !inBuffer {
			var snapErr error
			func() {
				s.factory.entityMu.RLock()
				defer s.factory.entityMu.RUnlock()
				_, snapErr = s.getSnapshotVersion(entityID, tx.SnapshotTime)
			}()
			if snapErr != nil {
				return snapErr
			}
		} else {
			// entityID is a write this transaction buffered. Delete
			// evicts it from tx.Buffer below, so Commit's delete flush
			// never flushes it separately; when the entity has no
			// committed version the tombstone that flush appends is its
			// ONLY one — stage the evicted pending version now so that
			// flush can stamp its model on the tombstone, and a later
			// same-tx Save takes its pending base from it (see
			// deletedBufferEntities's field doc); otherwise a later
			// Save/CompareAndSave against this id could never tell what
			// model it was created under.
			s.factory.txManager.stageDeletedBufferEntity(tx.ID, entityID, buffered)
		}
		tx.Deletes[entityID] = true
		delete(tx.Buffer, entityID) // remove from buffer if present
		tx.WriteSet[entityID] = true
		// Capture attribution at STAGE time (this caller), not at commit
		// time (the eventual committer, possibly a different actor);
		// txmanager.Commit's flush records this entry.
		a, e := spi.AttributionFor(ctx)
		tx.DeleteAttribution[entityID] = spi.WriteAttribution{Attributed: a, Executor: e}
		return nil
	}

	// Non-transaction: existing behavior.
	s.factory.entityMu.Lock()
	defer s.factory.entityMu.Unlock()

	versions, ok := s.factory.entityData[s.tenant][entityID]
	if !ok || len(versions) == 0 {
		return fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}
	latest := versions[len(versions)-1]
	if latest.deleted {
		return fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}
	attributed, executor := spi.AttributionFor(ctx)
	// latest.deleted was already checked false above, so latest.entity is
	// guaranteed non-nil here.
	// Stamped under the non-decreasing floor — see saveUnlocked.
	deletedAt := s.factory.txManager.nextSubmitTime()
	s.factory.appendVersion(s.tenant, entityID, entityVersion{
		entity:         nil,
		version:        lastVersion(versions) + 1,
		transactionID:  "",
		submitTime:     deletedAt,
		deleted:        true,
		changeType:     "DELETED",
		user:           attributed.ID,
		changeUserKind: attributed.Kind,
		executor:       executor,
	})
	// Release unique-key claims so the freed values can be claimed immediately.
	s.factory.releaseClaims(string(s.tenant), entityID)
	return nil
}

func (s *EntityStore) DeleteAll(ctx context.Context, modelRef spi.ModelRef) error {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		// Hold tx.OpMu.RLock for the duration of the snapshot read and
		// the iteration/mutation of tx.Buffer / tx.Deletes / tx.WriteSet
		// so Commit/Rollback (which take tx.OpMu.Lock) cannot race with
		// us. Lock order: tx.OpMu before factory.entityMu.
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return fmt.Errorf("DeleteAll: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return fmt.Errorf("DeleteAll: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}
		// Get all entities for the model (snapshot), mark each as deleted
		// in tx.
		live, err := s.liveAt(ctx, modelRef, &tx.SnapshotTime)
		if err != nil {
			return fmt.Errorf("DeleteAll: %w", err)
		}
		mainEntities, err := live.rows(ctx)
		if err != nil {
			return fmt.Errorf("DeleteAll: %w", err)
		}

		// Attribution captured once for this call (this caller, this ctx)
		// and applied to every entity ID this DeleteAll stages — same
		// stage-time-not-commit-time posture as single-entity Delete.
		a, e := spi.AttributionFor(ctx)
		attribution := spi.WriteAttribution{Attributed: a, Executor: e}

		for _, ent := range mainEntities {
			// An entity this transaction already deleted keeps that delete
			// and its attribution, as PostgreSQL's DeleteAll skips it.
			if tx.Deletes[ent.Meta.ID] {
				continue
			}
			tx.Deletes[ent.Meta.ID] = true
			delete(tx.Buffer, ent.Meta.ID)
			tx.WriteSet[ent.Meta.ID] = true
			tx.DeleteAttribution[ent.Meta.ID] = attribution
		}
		// Also delete any buffered entities for this model.
		// First pass: collect IDs to delete (avoid iterate-during-mutation).
		toDelete := make([]string, 0)
		for id, ent := range tx.Buffer {
			if ent.Meta.ModelRef == modelRef {
				toDelete = append(toDelete, id)
			}
		}
		// Second pass: delete. Same same-tx create-then-delete gap as
		// single-entity Delete — stage each evicted pending version before
		// evicting it, so a same-tx-created-then-DeleteAll'd id whose create
		// never separately flushed still leaves its model recoverable on the
		// tombstone Commit's delete flush appends, and a later same-tx Save
		// takes its pending base from it (see deletedBufferEntities's field
		// doc).
		for _, id := range toDelete {
			s.factory.txManager.stageDeletedBufferEntity(tx.ID, id, tx.Buffer[id])
			delete(tx.Buffer, id)
			tx.Deletes[id] = true
			tx.WriteSet[id] = true
			tx.DeleteAttribution[id] = attribution
		}
		return nil
	}

	// Non-transaction: existing behavior.
	s.factory.entityMu.Lock()
	defer s.factory.entityMu.Unlock()

	// Stamped under the non-decreasing floor — see saveUnlocked. One stamp for the
	// whole sweep: a non-transactional DeleteAll is a single write.
	now := s.factory.txManager.nextSubmitTime()
	attributed, executor := spi.AttributionFor(ctx)
	// The tree is the one before the sweep: the versions appended below make
	// new ones.
	s.factory.modelHistories[s.tenant][modelRef].liveAt(nil).walk(func(e *spi.Entity) bool {
		eid := e.Meta.ID
		s.factory.appendVersion(s.tenant, eid, entityVersion{
			entity:         nil,
			version:        e.Meta.Version + 1,
			transactionID:  "",
			submitTime:     now,
			deleted:        true,
			changeType:     "DELETED",
			user:           attributed.ID,
			changeUserKind: attributed.Kind,
			executor:       executor,
		})
		// Release unique-key claims so freed values can be claimed immediately.
		s.factory.releaseClaims(string(s.tenant), eid)
		return true
	})
	return nil
}

func (s *EntityStore) Exists(ctx context.Context, entityID string) (bool, error) {
	tx := spi.GetTransaction(ctx)
	if tx != nil {
		// Hold tx.OpMu.RLock for the duration of the tx-state reads so
		// Commit/Rollback (which take tx.OpMu.Lock) cannot race with us.
		// Lock order: tx.OpMu before factory.entityMu.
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
		// Fall back to snapshot.
		s.factory.entityMu.RLock()
		defer s.factory.entityMu.RUnlock()
		_, err := s.getSnapshotVersion(entityID, tx.SnapshotTime)
		return err == nil, nil
	}

	// Non-transaction: existing behavior.
	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()
	versions, ok := s.factory.entityData[s.tenant][entityID]
	if !ok || len(versions) == 0 {
		return false, nil
	}
	return !versions[len(versions)-1].deleted, nil
}

func (s *EntityStore) Count(ctx context.Context, modelRef spi.ModelRef, asAt *time.Time) (int64, error) {
	counts, err := s.allStateCounts(ctx, modelRef, asAt)
	if err != nil {
		return 0, fmt.Errorf("Count: %w", err)
	}
	var total int64
	for _, n := range counts {
		total += n
	}
	return total, nil
}

// CountByState returns counts of non-deleted entities grouped by state for the
// given model. See SPI godoc on EntityStore.CountByState for filter semantics.
func (s *EntityStore) CountByState(ctx context.Context, modelRef spi.ModelRef, states []string, asAt *time.Time) (map[string]int64, error) {
	if states != nil && len(states) == 0 {
		return map[string]int64{}, nil
	}
	counts, err := s.allStateCounts(ctx, modelRef, asAt)
	if err != nil {
		return nil, fmt.Errorf("CountByState: %w", err)
	}
	maps.DeleteFunc(counts, func(state string, n int64) bool {
		return n == 0 || states != nil && !slices.Contains(states, state)
	})
	return counts, nil
}

// allStateCounts returns the number of modelRef's entities by state, in the
// view a count reads: the committed one at asAt, else the transaction's, else
// the current one. A state may be there with a count of 0.
func (s *EntityStore) allStateCounts(ctx context.Context, modelRef spi.ModelRef, asAt *time.Time) (map[string]int64, error) {
	tx := spi.GetTransaction(ctx)
	if asAt != nil || tx == nil {
		return s.stateCountsAt(ctx, modelRef, asAt)
	}
	tx.OpMu.RLock()
	defer tx.OpMu.RUnlock()
	if tx.RolledBack {
		return nil, fmt.Errorf("%w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
	}
	if tx.Closed {
		return nil, fmt.Errorf("%w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
	}
	return s.stateCountsInTx(ctx, tx, modelRef)
}

// copyEntities replaces each entity of rows by a copy the caller of the store
// may change, and returns rows.
func copyEntities(rows []*spi.Entity) []*spi.Entity {
	for i, e := range rows {
		rows[i] = copyEntity(e)
	}
	return rows
}

// GetPage returns a page of modelRef's entities in memory's canonical
// byte-wise entity-ID order. See the spi.EntityStore.GetPage doc comment
// for the full contract: limit>=1 && offset>=0 is required; asAt==nil
// reads the live (in-tx overlay when a transaction is ambient) view and,
// in-tx, unconditionally records every returned entity in the
// transaction's read-set (unlike Search/Iterate's opt-in TrackingRead);
// asAt!=nil ignores any ambient transaction and reads committed-only
// state as of that instant.
func (s *EntityStore) GetPage(ctx context.Context, modelRef spi.ModelRef, limit, offset int, asAt *time.Time) ([]*spi.Entity, error) {
	if limit < 1 {
		return nil, fmt.Errorf("GetPage: limit must be >= 1")
	}
	if offset < 0 {
		return nil, fmt.Errorf("GetPage: offset must be >= 0")
	}

	tx := spi.GetTransaction(ctx)
	if asAt != nil || tx == nil {
		// Committed-only: an instant ignores any ambient transaction's
		// overlay, mirroring Search/Iterate's PointInTime branch.
		live, err := s.liveAt(ctx, modelRef, asAt)
		if err != nil {
			return nil, fmt.Errorf("GetPage: %w", err)
		}
		return copyEntities(live.page(limit, offset)), nil
	}

	// In-tx: merged committed ∪ write-set view. Hold tx.OpMu.RLock for the
	// duration so Commit/Rollback (tx.OpMu.Lock) cannot race with our reads
	// of tx.Buffer/tx.Deletes and our write to tx.ReadSet. Lock order:
	// tx.OpMu before factory.entityMu (matches Save/Search).
	tx.OpMu.RLock()
	defer tx.OpMu.RUnlock()
	if tx.RolledBack {
		return nil, fmt.Errorf("GetPage: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
	}
	if tx.Closed {
		return nil, fmt.Errorf("GetPage: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
	}
	live, err := s.liveInTx(ctx, tx, modelRef)
	if err != nil {
		return nil, fmt.Errorf("GetPage: %w", err)
	}
	page := copyEntities(live.page(limit, offset))
	// Unconditional: every entity on the returned page enters the
	// transaction's read-set — no TrackingRead knob, per GetPage's SPI doc
	// comment (unlike Search/Iterate's opt-in TrackingRead).
	for _, e := range page {
		tx.ReadSet[e.Meta.ID] = true
	}
	return page, nil
}

// GetVersionByTransaction returns the version of entityID that
// transaction txID wrote (a transaction writes at most one). DELETED tombstones never match
// (they carry no entity payload — see the SPI doc comment) and an empty
// txID never matches, even a stored-empty one from a non-transactional
// write.
func (s *EntityStore) GetVersionByTransaction(ctx context.Context, entityID, txID string) (*spi.EntityVersion, error) {
	if txID == "" {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}

	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()

	version, ok := s.factory.txIndex[s.tenant][entityID][txID]
	if !ok {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}
	versions := s.factory.entityData[s.tenant][entityID]
	i, ok := slices.BinarySearchFunc(versions, version, func(v entityVersion, n int64) int { return cmp.Compare(v.version, n) })
	if ok && !versions[i].deleted {
		v := versions[i]
		return &spi.EntityVersion{
			Entity:         copyEntity(v.entity),
			ChangeType:     v.changeType,
			User:           v.user,
			Timestamp:      v.submitTime,
			Version:        v.version,
			AttributedKind: v.changeUserKind,
			Executor:       v.executor,
		}, nil
	}
	// The index points at a version that is no longer present as a live
	// row (should not happen — txIndex only ever records non-deleted
	// saves). Treat defensively as not found rather than panicking.
	return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
}

// GetVersionMetadata returns entityID's version metadata — no entity
// payload — newest first, ties broken by Version DESC. opts.From/
// opts.Until bound the window inclusively (nil side unbounded); opts.Limit
// caps the row count (0 means all). Deleted is true only on the DELETED
// tombstone row, and Version is populated on every returned row, including
// the tombstone (entityVersion.version is the source of truth for this —
// see its doc comment).
func (s *EntityStore) GetVersionMetadata(ctx context.Context, entityID string, opts spi.VersionMetadataOptions) ([]spi.EntityVersionMeta, error) {
	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()

	versions, ok := s.factory.entityData[s.tenant][entityID]
	if !ok || len(versions) == 0 {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}

	result := make([]spi.EntityVersionMeta, 0, len(versions))
	for _, v := range versions {
		if opts.From != nil && v.submitTime.Before(*opts.From) {
			continue
		}
		if opts.Until != nil && v.submitTime.After(*opts.Until) {
			continue
		}
		var transition string
		if v.entity != nil { // a DELETED tombstone carries no entity
			transition = v.entity.Meta.TransitionForLatestSave
		}
		result = append(result, spi.EntityVersionMeta{
			Version:        v.version,
			Transition:     transition,
			ChangeType:     v.changeType,
			Timestamp:      v.submitTime,
			User:           v.user,
			AttributedKind: v.changeUserKind,
			Executor:       v.executor,
			TransactionID:  v.transactionID,
			Deleted:        v.changeType == "DELETED",
		})
	}

	// Newest first, ties broken by Version DESC.
	sort.Slice(result, func(i, j int) bool {
		if !result[i].Timestamp.Equal(result[j].Timestamp) {
			return result[i].Timestamp.After(result[j].Timestamp)
		}
		return result[i].Version > result[j].Version
	})

	if opts.Limit > 0 && len(result) > opts.Limit {
		result = result[:opts.Limit]
	}
	return result, nil
}
