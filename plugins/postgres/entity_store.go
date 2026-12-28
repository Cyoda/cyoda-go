package postgres

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
)

// entityStore implements spi.EntityStore backed by PostgreSQL with
// dual-table writes: entities (current state) + entity_versions (history).
type entityStore struct {
	q        Querier
	tenantID spi.TenantID
	tm       *TransactionManager

	// pool is for the three kinds of statement that must NOT join the caller's
	// transaction, and so cannot go through q (which resolves it per call):
	//
	//   - every point-in-time read, which is committed-only by contract and
	//     therefore runs pool-pinned via committedQuerier (search_base.go);
	//   - the async-search scan, which runs in a transaction of its own so it
	//     can raise its statement ceiling with SET LOCAL (searcher.go,
	//     grouped_stats.go);
	//   - a compare-and-save taken OUTSIDE a caller transaction, which runs in
	//     a transaction of its own so the check's row lock and the write it
	//     guards commit as one step (CompareAndSave).
	//
	// acquireTimeout bounds the wait for a connection on all of them: the two
	// own-transaction Begins, and the second connection an IN-TRANSACTION
	// point-in-time read takes while the caller still holds the transaction's
	// (the hold-and-wait unjoinedQuerier documents). It bounds getting the
	// connection only, never using it.
	//
	// Every other statement goes through q, except those a non-transactional
	// write runs after its commit stamp: they go to the server in one batch,
	// on ownTx (stampOwnCommitInstant). acquireTimeout is zero on the
	// test-only construction in export_test.go, which opens no transaction of
	// its own and issues no point-in-time read.
	pool           *pgxpool.Pool
	acquireTimeout time.Duration

	// ownTx is the transaction this plugin opened for itself and repointed
	// the store at (CompareAndSave's txStore, or save's / Delete's own non-tx
	// branch below); nil on the store a caller obtained from the factory. It
	// exists because spi.GetTransaction(ctx) cannot see that transaction:
	// that function reports only a transaction the CALLER opened
	// through TransactionManager, so a raw pgx.Tx this plugin holds for its
	// own purposes still reads as "no ambient transaction" to it.
	// Without ownTx, save/Delete's non-tx branch would treat a store already
	// inside such a transaction as needing one of its own and BeginTx a
	// SECOND transaction on the same pool — exactly the self-deadlock
	// CompareAndSave hit against its own row lock. Checking ownTx makes the
	// guard structural: a nested call on an ownTx store falls through to the
	// body instead of opening another transaction, no matter which call site
	// reaches it, not just the ones a comment warns about today.
	ownTx pgx.Tx

	// keys is the factory's tenant marker-key cache (tenantKeys). markerKey
	// is this tenant's key, resolved from it before a non-transactional write
	// opens its own transaction; inOwnTx sets it, with q and ownTx, on the
	// copy that runs inside that transaction, and stampOwnCommitInstant takes
	// it. Resolving it there, not in the stamp, keeps the key lookup out of
	// the transaction and off a second connection taken while the transaction
	// holds one.
	keys      *tenantKeys
	markerKey int32

	// indexes is the factory's answer of which expressions the indexes on
	// entities serve (indexLookup); currentRoot reads it.
	indexes *indexLookup

	// clock is the factory's business clock (StoreFactory.clock); nil in
	// production. It supplies the placeholder dates (placeholderAtArg) and the
	// stamp of a write with no SPI transaction (stampAtArg).
	clock spi.Clock

	// periods is the installation mode (StoreFactory.periods).
	periods bool
}

// inOwnTx returns the copy of s that runs inside tx, a transaction this plugin
// opened for itself: q repointed at tx, ownTx set, and markerKey — the
// tenant's key, resolved before tx began — for the commit stamp. Every ownTx
// copy is made here, so none can stamp without the key. A copy rather than s
// itself, because saveOn, deleteOn and replaceClaims read q and ownTx from
// their receiver (see saveOn's doc comment).
func (s *entityStore) inOwnTx(tx pgx.Tx, markerKey int32) *entityStore {
	c := *s
	c.q = classifiedQuerier{inner: tx}
	c.ownTx = tx
	c.markerKey = markerKey
	return &c
}

// SaveAll delegates to Save per-entity via spi.DefaultSaveAll; each Save
// call records in writeSet (for updates) via recordWriteIfInTx. If this
// is ever optimized to a batch INSERT, the writeSet hooks must be preserved.
func (s *entityStore) SaveAll(ctx context.Context, entities iter.Seq[*spi.Entity]) ([]int64, error) {
	return spi.DefaultSaveAll(s, ctx, entities)
}

func (s *entityStore) Save(ctx context.Context, entity *spi.Entity) (int64, error) {
	return s.save(ctx, entity)
}

func (s *entityStore) save(ctx context.Context, entity *spi.Entity) (int64, error) {
	// A non-transactional save issues several statements — the entities
	// upsert, its doc update, the entity_versions insert, and the model-keys
	// read and unique-claims delete-then-insert replaceClaims issues at the
	// end of saveOn's body — that would otherwise auto-commit one at a time. Run them in one
	// transaction of its own so a failure cannot leave the entities row
	// updated without its version row (or a claim row without the write it
	// belongs to), and so no reader observes the placeholder document the
	// upsert writes before the real one lands. CompareAndSave has done this
	// since it gained its row lock; this brings the plain path level with
	// it.
	//
	// s.ownTx == nil, not just "no ambient spi transaction", guards this —
	// see ownTx's doc comment on the struct for why spi.GetTransaction(ctx)
	// alone cannot tell a store already inside a transaction THIS PLUGIN
	// opened from one that needs to open its own.
	if spi.GetTransaction(ctx) == nil && s.ownTx == nil {
		markerKey, err := s.keys.get(ctx, s.pool, s.acquireTimeout, s.tenantID)
		if err != nil {
			return 0, fmt.Errorf("non-transactional save: %w", err)
		}
		acquireCtx, cancelAcquire := newAcquireContext(ctx, s.acquireTimeout)
		tx, err := s.pool.BeginTx(acquireCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		cancelAcquire() // BeginTx has returned; the handle must not inherit the deadline
		if err != nil {
			return 0, classifyAcquireErr(ctx, acquireCtx, "failed to begin non-transactional save", err)
		}
		// Rollback after a successful Commit is a no-op, so this covers every
		// error return below without a second exit path.
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_tenant', $1, true)", string(s.tenantID)); err != nil {
			return 0, fmt.Errorf("failed to set tenant for non-transactional save: %w", classifyError(err))
		}

		// A copy (inOwnTx) with q repointed at the transaction, ownTx and the
		// marker key set: saveOn (and replaceClaims, which it calls) read s.q
		// and s.ownTx on THIS receiver, not a parameter — see saveOn's doc
		// comment. Setting ownTx here is what makes it safe for any future
		// code path to call back into save/Save on this copy: the guard above
		// will see s.ownTx set and fall through to saveOn instead of
		// trying to open a second transaction.
		txStore := s.inOwnTx(tx, markerKey)
		version, err := txStore.saveOn(ctx, entity)
		if err != nil {
			closeIfStampFailed(ctx, tx, err)
			return 0, err
		}
		// classifyCommitOutcome, not classifyError: a torn socket on COMMIT
		// leaves the outcome in doubt and must not read as retryable.
		if err := tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("failed to commit non-transactional save: %w", classifyCommitOutcome(err))
		}
		return version, nil
	}
	return s.saveOn(ctx, entity)
}

// saveOn is save's body. It reaches the database through its own receiver,
// s.q — never a parameter — because by the time saveOn is called, s.q already IS
// the right connection: the original store when a caller's transaction is
// already ambient, or (via save's non-tx branch) a copy already repointed at
// the transaction save opened for itself. A separate q parameter here would
// carry no information s.q doesn't already have, while inviting exactly the
// bug that motivated this function's transaction: a future caller passing a
// q that quietly disagrees with s.q would split writes across two
// connections again, the same partial-write shape this function exists to
// prevent. (Contrast compareTxID, which takes q because its receiver is
// deliberately NOT always repointed to match it.)
func (s *entityStore) saveOn(ctx context.Context, entity *spi.Entity) (int64, error) {
	// Defensive copy — stores own their copies (Ownership Rule 4).
	e := *entity
	if entity.Data != nil {
		e.Data = make([]byte, len(entity.Data))
		copy(e.Data, entity.Data)
	}
	entity = &e

	// The document to store: the data itself, or {} for empty data. Checked
	// before any statement runs, so data that is not a JSON object writes
	// nothing.
	doc, err := validateEntityData(entity.Data)
	if err != nil {
		return 0, err
	}

	tid := string(s.tenantID)
	eid := entity.Meta.ID

	entity.Meta.TenantID = s.tenantID

	// Stamp the transaction ID from context so callers can read it back
	// after commit (required by the SPI conformance contract). Unconditional:
	// the committing transaction owns this field, so a caller-supplied value
	// is not authoritative — honouring one would let a row claim it was
	// committed by a transaction that did not commit it, and would make the
	// compare-and-save precondition depend on what the caller happened to
	// stamp rather than on the store's own record. Outside a transaction the
	// write is its own transaction and records no id: empty, the value
	// CompareAndSave rests on a non-transactional write storing.
	//
	// The stamp lands on saveOn's own copy (made above), as every other field
	// this function sets does: nothing is written back to the caller's
	// *spi.Entity. The stamped values reach a caller through a subsequent
	// read, and the version through this function's return.
	//
	// The same value goes into the entity_versions.transaction_id COLUMN,
	// which must carry ONLY a transaction that actually commits these rows:
	// the commit phase finds its own rows by it
	// (TransactionManager.stampCommitInstant).
	ambientTxID := ""
	if tx := spi.GetTransaction(ctx); tx != nil {
		ambientTxID = tx.ID
	}
	entity.Meta.TransactionID = ambientTxID

	// dbNow is a PROVISIONAL stamp only. Every temporal column it feeds is
	// corrected to the transaction's real instant immediately before that
	// transaction commits — TransactionManager.Commit's stampCommitInstant for
	// a caller's transaction, stampOwnCommitInstant below for a write that has
	// none. Without a business clock it is CURRENT_TIMESTAMP, this
	// transaction's START, which is precisely the value those stamps exist to
	// replace; it is kept here because it must be non-null before the stamp
	// lands, and because it ties every row a transaction writes to one
	// valid_time in the interim exactly as it does afterwards. With a business
	// clock it is that clock's reading at each save (placeholderAtArg), because
	// a read inside the transaction sees it and must see platform time; the
	// rows of one transaction then carry different provisional dates until the
	// commit stamp, which finds them by transaction id, equalises them.
	//
	// clock_timestamp() is a deliberately different value: wall_clock_time is
	// the physical moment of insertion by design, and no stamp ever rewrites it.
	//
	// The same statement finds this transaction's pending version of the
	// entity, if it has one (saveTimesQuery), so finding it costs no round
	// trip of its own.
	var dbNow, wallClockTime time.Time
	var pendingVersion *int64
	var pending pendingVersionRow
	if err := s.q.QueryRow(ctx, saveTimesQuery,
		placeholderAtArg(s.clock), tid, eid, ambientTxID).Scan(&dbNow, &wallClockTime, &pendingVersion, &pending.prior); err != nil {
		return 0, fmt.Errorf("failed to read save times and pending version: %w", err)
	}

	// One version per entity per transaction: a transaction that already
	// wrote this entity replaces its pending version instead of adding one.
	if pendingVersion != nil {
		pending.version = *pendingVersion
		return s.replacePendingSave(ctx, entity, doc, ambientTxID, pending, dbNow, wallClockTime)
	}

	// Atomically upsert the entities row, incrementing version in the database
	// without a prior SELECT. The single-statement upsert keeps version
	// allocation inside one tuple-level operation, and this statement is
	// where this transaction TAKES the entities row lock (see the lock-order
	// note below). Concurrent writers to the same (tenant_id, entity_id)
	// serialise via that lock: under the ambient-transaction path
	// (TransactionManager.Begin's REPEATABLE READ), the loser sees 40001,
	// classifyError → spi.ErrConflict, the instant it tries to acquire the
	// lock a concurrent writer already committed under. Under save's own
	// non-tx branch (ReadCommitted, this statement's transaction), a
	// concurrent writer instead BLOCKS on the lock and proceeds once it is
	// released — it only fails if that wait forms a genuine deadlock (see
	// below) or the pool's acquire deadline expires first; concurrent
	// inserts of DISTINCT entities never contend under either isolation
	// level.
	//
	// Lock order vs. deleteOn: this statement takes the entities row lock
	// BEFORE the entity_versions INSERT below; deleteOn's point-lookup takes
	// the SAME lock BEFORE its own entity_versions INSERT too. Both
	// statements taking the same lock in the same order is what makes a
	// concurrent non-transactional Save and Delete on the same entity simply
	// serialize on it — the loser blocks (ReadCommitted; re-evaluates once
	// granted) rather than racing on entity_versions_pkey or deadlocking. See
	// TestNonTxSaveDeleteConcurrent_NoTornWrite,
	// TestPostgres_DeleteConcurrent_NonTx_OneWinner and
	// TestPostgres_DeleteConcurrent_TxJoined_OneWinner.
	//
	// The statement writes the document and every metadata column, so the row
	// is written once. change_type is CREATED on insert and UPDATED in the
	// DO UPDATE arm; the version is 1 or the stored version plus one. The
	// (xmax = 0) expression is true for a newly inserted row and false for an
	// updated one, which tells the version row below which of the two it is.
	//
	// The WHERE guard is the enforcement point for spi.ErrEntityModelMismatch:
	// an entity's model reference is fixed at creation and never rewritten by
	// a later Save (see EntityMeta.ModelRef's doc comment). ON CONFLICT no
	// longer touches model_name/model_version at all, and the UPDATE half
	// only fires when the conflicting row's model already matches the
	// incoming one. A conflicting row whose model differs matches neither the
	// INSERT (the row exists) nor the UPDATE (the WHERE fails), so the
	// statement returns no rows — translated to the sentinel below.
	// creation_date and last_modified are written explicitly from dbNow, the
	// provisional value, on insert; the UPDATE half sets last_modified to it
	// as well — and never creation_date — so an updated row's
	// LastModifiedDate actually advances (Get/GetPage/Search project this
	// column, entity_store.go) and the intermediate state before a later
	// commit-phase stamp lands matches what migrations/000012's comment
	// documents: "stale by up to the transaction's own lifetime", not "never
	// updated at all". Without a business clock dbNow is the value the column
	// defaults would give (CURRENT_TIMESTAMP); with one, the defaults would be
	// the wrong clock.
	cols := metaColumnsOf(entity.Meta)
	var nextVersion int64
	var isNew bool
	err = s.q.QueryRow(ctx,
		`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc, creation_date, last_modified,
		                       state, transition, change_type, change_user, change_user_kind,
		                       change_executor_id, change_executor_kind, transaction_id)
		 VALUES ($1, $2, $3, $4, 1, false, $6, $5, $5, $7, $8, 'CREATED', $9, $10, $11, $12, $13)
		 ON CONFLICT (tenant_id, entity_id) DO UPDATE SET
		   version = entities.version + 1,
		   deleted = false,
		   doc = EXCLUDED.doc,
		   last_modified = $5,
		   state = EXCLUDED.state,
		   transition = EXCLUDED.transition,
		   change_type = 'UPDATED',
		   change_user = EXCLUDED.change_user,
		   change_user_kind = EXCLUDED.change_user_kind,
		   change_executor_id = EXCLUDED.change_executor_id,
		   change_executor_kind = EXCLUDED.change_executor_kind,
		   transaction_id = EXCLUDED.transaction_id
		 WHERE entities.model_name = EXCLUDED.model_name
		   AND entities.model_version = EXCLUDED.model_version
		 RETURNING version, (xmax = 0)`,
		tid, eid,
		entity.Meta.ModelRef.EntityName, entity.Meta.ModelRef.ModelVersion, dbNow, doc,
		cols.State, cols.Transition, cols.ChangeUser, cols.ChangeUserKind,
		cols.ChangeExecutorID, cols.ChangeExecutorKind, cols.TransactionID).Scan(&nextVersion, &isNew)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The upsert's WHERE guard refused: the stored entity belongs to
			// a different model. An entity's model is fixed at creation.
			return 0, fmt.Errorf("entity %s: %w", eid, spi.ErrEntityModelMismatch)
		}
		// Already classified by s.q. Re-classifying here would nest the
		// wrapper a second time.
		return 0, fmt.Errorf("failed to upsert entity: %w", err)
	}

	entity.Meta.Version = nextVersion

	// Record writes only for updates (not fresh inserts). Fresh inserts
	// (isNew=true) are not tracked in writeSet: the UPSERT's ON CONFLICT DO
	// UPDATE means concurrent inserts are gracefully converted to updates by
	// the database — no insert race can produce a false conflict. Tracking
	// fresh inserts would falsely fire because validateInChunks runs inside the
	// current transaction and sees the tx's own uncommitted writes.
	if s.tm != nil && !isNew {
		s.tm.recordWriteIfInTx(ctx, eid, nextVersion-1)
	}

	// No pending version, so this write adds the transaction's version: the
	// entity's first version exactly when the upsert inserted its row, since
	// an entities row is never removed while it has versions. isNew reads
	// that from the upsert itself, which matters outside a transaction: at
	// READ COMMITTED a writer that lost an insert race updates a row its
	// statement snapshot cannot see, so a lookup of earlier versions would
	// find none and wrongly report CREATED.
	setSaveChangeType(entity, isNew)

	// Insert version row. valid_time and transaction_time take dbNow, the
	// provisional value, until the commit stamp replaces them.
	if err := s.insertVersion(ctx, tid, eid, entity.Meta.ModelRef, nextVersion, dbNow, wallClockTime,
		doc, metaColumnsOf(entity.Meta)); err != nil {
		return 0, err
	}

	if err := s.maintainClaims(ctx, entity); err != nil {
		return 0, fmt.Errorf("failed to maintain unique claims: %w", err)
	}

	// Last statement before this write's own transaction commits — see
	// stampOwnCommitInstant. A write made under a CALLER's transaction is
	// stamped by TransactionManager.Commit instead, and must not be stamped
	// here: its instant is not known until that caller commits.
	if spi.GetTransaction(ctx) == nil {
		if err := s.stampOwnCommitInstant(ctx, tid, eid, nextVersion, isNew); err != nil {
			return 0, err
		}
	}

	return nextVersion, nil
}

// setSaveChangeType sets the change type of a save's version: CREATED for the
// entity's first version, UPDATED otherwise. A change type the caller left on
// the entity is ignored: it is the store's, like the rest of the entity's
// metadata. A delete records DELETED on its own path.
func setSaveChangeType(entity *spi.Entity, first bool) {
	if first {
		entity.Meta.ChangeType = "CREATED"
		return
	}
	entity.Meta.ChangeType = "UPDATED"
}

// pendingVersionRow is the version a caller's transaction has already written
// of an entity and not yet committed.
type pendingVersionRow struct {
	// version is the pending version's number, which a write replacing it
	// keeps.
	version int64
	// prior reports whether the entity has a version from before this
	// transaction. A save that replaces the pending version is CREATED
	// without one and UPDATED with one, whatever the transaction wrote in
	// between: a delete followed by a save of an entity that existed is one
	// UPDATED version, and so is a re-create of an entity an earlier
	// transaction deleted.
	prior bool
}

// saveTimesQuery is saveOn's first statement. It reads the provisional and
// wall-clock times (see saveOn) and finds the version transaction $4 has
// written of entity $3 and not yet committed: the entity_versions row at the
// entity's current version, when that row carries $4. The pending version's
// number is NULL when there is none. The last column reports whether the
// entity has a version from before the transaction: a transaction writes at
// most one version of an entity, always the newest, so every lower version
// was written before it.
//
// The lookup is in SQL rather than recorded in Go, so it is never stale: a
// ROLLBACK TO SAVEPOINT undoes the row writes that made or replaced a pending
// version, and this query sees exactly what is left. txState's savepoint
// snapshots hold the read and write sets and the record of written entities,
// never the pending version.
//
// The guard that $4 is not empty is required: only a caller's transaction
// has a pending version. A write outside a transaction passes the empty id,
// which its own rows and every earlier non-transactional version store, and
// must add a version.
//
// When there is a pending version, this transaction already holds the
// entities row lock: the write that made the pending version took it, and a
// ROLLBACK TO SAVEPOINT that released it would also have removed the pending
// version. So no other writer can change the row between this read and the
// write that follows.
//
// $1 business-clock reading or NULL, $2 tenant, $3 entity id, $4 the
// caller's transaction id or the empty string.
var saveTimesQuery = `WITH pending AS (
	    SELECT e.version
	      FROM entities e
	      JOIN entity_versions v
	        ON v.tenant_id = e.tenant_id AND v.entity_id = e.entity_id AND v.version = e.version
	     WHERE e.tenant_id = ` + tenantParam("$2") + ` AND e.entity_id = $3 AND $4 <> '' AND v.transaction_id = $4)
	SELECT coalesce($1::pg_catalog.timestamptz,
		CURRENT_TIMESTAMP), -- realtime: no test clock configured; production's business clock is the database clock, a test clock is passed as $1
		clock_timestamp(), -- realtime: wall_clock_time is the physical insertion time, kept for analysis
		(SELECT version FROM pending),
		EXISTS (SELECT 1 FROM entity_versions p, pending
		         WHERE p.tenant_id = $2 AND p.entity_id = $3 AND p.version < pending.version)`

// insertVersion adds a version row: the document (nil for a deleted version,
// which stores NULL) and every metadata column.
//
// wall_clock_time records the physical moment of insertion, for debugging
// and analysis; nothing reads it. Under a test clock (spi.WithClock) it
// keeps physical time, so it differs from the business times.
//
// creation_date is sourced from the entities row's own creation_date via a
// sub-select on (tenant_id, entity_id) rather than dbNow: dbNow is THIS
// transaction's stamp, correct for a version-1 insert (the entities row was
// just given that exact value by saveOn's upsert) but wrong for every later
// version, which must report the entity's ORIGINAL creation instant — a
// tombstone included, which reports when the entity was CREATED, not when it
// was deleted. The entities row already exists and holds the right value by
// the time this statement runs: no UPDATE ever sets creation_date on conflict.
func (s *entityStore) insertVersion(ctx context.Context, tid, entityID string, mref spi.ModelRef, version int64,
	dbNow, wallClockTime time.Time, doc []byte, cols metaColumns) error {
	if _, err := s.q.Exec(ctx,
		`INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version,
		                              valid_time, transaction_time, wall_clock_time, transaction_id, creation_date, doc,
		                              state, transition, change_type, change_user, change_user_kind,
		                              change_executor_id, change_executor_kind)
		 VALUES ($1, $2, $3, $4, $5, $6, $6, $7, $8,
		         (SELECT creation_date FROM entities WHERE tenant_id = `+tenantParam("$1")+` AND entity_id = $2),
		         $9, $10, $11, $12, $13, $14, $15, $16)`,
		tid, entityID, mref.EntityName, mref.ModelVersion, version,
		dbNow, wallClockTime, cols.TransactionID, docArg(doc),
		cols.State, cols.Transition, cols.ChangeType, cols.ChangeUser, cols.ChangeUserKind,
		cols.ChangeExecutorID, cols.ChangeExecutorKind); err != nil {
		return fmt.Errorf("failed to insert entity version: %w", err)
	}
	return nil
}

// docArg is the document parameter for a version row: NULL for a deleted
// version (nil doc), the document otherwise.
func docArg(doc []byte) any {
	if doc == nil {
		return nil
	}
	return doc
}

// replacePendingVersionRow writes a replacing write's version into the
// pending version's entity_versions row, in place: every column the version
// INSERT writes, except the key, transaction_id (the key's match) and
// creation_date, which the replaced row already holds correctly (the entity's
// original creation instant). doc is nil when the replacing write is a delete,
// which stores NULL. The dates are the same provisional values the INSERT
// takes, and the commit stamp, which finds the row by transaction_id, corrects
// them in the same way.
func (s *entityStore) replacePendingVersionRow(ctx context.Context, tid, entityID string, mref spi.ModelRef, version int64,
	txID string, doc []byte, cols metaColumns, dbNow, wallClockTime time.Time) error {
	if _, err := s.q.Exec(ctx,
		`UPDATE entity_versions SET model_name = $1, model_version = $2, doc = $3,
		        valid_time = $4, transaction_time = $4, wall_clock_time = $5,
		        state = $10, transition = $11, change_type = $12, change_user = $13,
		        change_user_kind = $14, change_executor_id = $15, change_executor_kind = $16
		  WHERE tenant_id = $6 AND entity_id = $7 AND version = $8 AND transaction_id = $9`,
		mref.EntityName, mref.ModelVersion, docArg(doc), dbNow, wallClockTime,
		tid, entityID, version, txID,
		cols.State, cols.Transition, cols.ChangeType, cols.ChangeUser,
		cols.ChangeUserKind, cols.ChangeExecutorID, cols.ChangeExecutorKind); err != nil {
		return fmt.Errorf("failed to replace pending version: %w", err)
	}
	return nil
}

// replacePendingSave is saveOn's body when the caller's transaction has
// already written the entity: the save replaces that transaction's pending
// version in place and keeps its number, so the transaction still records one
// version of the entity. It runs only inside a caller's transaction, which
// stamps the rows at commit (TransactionManager.stampCommitInstant). doc is
// the document saveOn validated.
//
// The write set needs no update: the write that made the pending version
// recorded the entity, or, for an entity this transaction created, had no
// committed version to record.
func (s *entityStore) replacePendingSave(ctx context.Context, entity *spi.Entity, doc []byte, txID string, pending pendingVersionRow, dbNow, wallClockTime time.Time) (int64, error) {
	tid := string(s.tenantID)
	eid := entity.Meta.ID

	entity.Meta.Version = pending.version
	setSaveChangeType(entity, !pending.prior)
	cols := metaColumnsOf(entity.Meta)

	// The model guard is the upsert's (see saveOn): an entity's model is
	// fixed at creation, also within the transaction that created it. The
	// row exists and this transaction holds its lock (saveTimesQuery), so a
	// row the UPDATE does not match is a row of a different model. The row
	// keeps its version: the replaced write already set it.
	tag, err := s.q.Exec(ctx,
		`UPDATE entities SET deleted = false, doc = $1, last_modified = $2,
		        state = $7, transition = $8, change_type = $9, change_user = $10,
		        change_user_kind = $11, change_executor_id = $12, change_executor_kind = $13,
		        transaction_id = $14
		  WHERE tenant_id = `+tenantParam("$3")+` AND entity_id = $4
		    AND model_name = $5 AND model_version = $6`,
		doc, dbNow, tid, eid,
		entity.Meta.ModelRef.EntityName, entity.Meta.ModelRef.ModelVersion,
		cols.State, cols.Transition, cols.ChangeType, cols.ChangeUser,
		cols.ChangeUserKind, cols.ChangeExecutorID, cols.ChangeExecutorKind, cols.TransactionID)
	if err != nil {
		return 0, fmt.Errorf("failed to update entity: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("entity %s: %w", eid, spi.ErrEntityModelMismatch)
	}

	if err := s.replacePendingVersionRow(ctx, tid, eid, entity.Meta.ModelRef, pending.version,
		txID, doc, cols, dbNow, wallClockTime); err != nil {
		return 0, err
	}

	if err := s.maintainClaims(ctx, entity); err != nil {
		return 0, fmt.Errorf("failed to maintain unique claims: %w", err)
	}
	return pending.version, nil
}

// maintainClaims is a save's unique-key and model work. Outside a caller's
// transaction the save is its own transaction and does it now
// (replaceClaims). Inside one it only records the save — its model and the
// bytes it was given — for the transaction's Commit, which checks the models
// and computes the claims of its final entities (commitWrittenClaims); a save in
// between claims nothing and checks no model. entity is saveOn's own copy, so
// its bytes are handed over without another copy.
func (s *entityStore) maintainClaims(ctx context.Context, entity *spi.Entity) error {
	if spi.GetTransaction(ctx) == nil {
		return s.replaceClaims(ctx, entity)
	}
	return s.tm.recordSave(ctx, entity.Meta.ID, entity.Meta.ModelRef, entity.Data)
}

// stampOwnCommitInstant dates a write that has no SPI transaction at the
// instant its OWN transaction is about to commit.
//
// TransactionManager.Commit's commit-phase stamp is reachable only from a
// caller's transaction. A non-transactional Save, Delete or CompareAndSave
// opens its own transaction (save's and Delete's non-tx branches,
// CompareAndSave's) with no SPI transaction and no transaction id, so it never
// passes through there. Without this, such a row keeps its provisional date —
// CURRENT_TIMESTAMP, its transaction's START — as its permanent recorded time,
// which is the exact defect commit stamping exists to remove: the fix would be
// correct for transactional writes and a no-op for every other one.
//
// The rows are addressed by primary key rather than by transaction_id, which
// is empty here and identifies nothing: a non-transactional write knows
// exactly which row it wrote.
//
// isNew, not `version = 1`, decides whether creation_date is restamped. It is
// the upsert's own (xmax = 0), so an entity whose entities row already existed
// keeps its original creation instant; a delete passes false, because a delete
// never creates an entity and its tombstone must report when the entity was
// CREATED.
func (s *entityStore) stampOwnCommitInstant(ctx context.Context, tid, entityID string, version int64, isNew bool) error {
	var instant time.Time
	// cyoda_stamp takes this write's in-flight marker and a stamp above the
	// floor (see stampCommitInstant). Nothing after this statement waits on a
	// lock: the two UPDATEs below address by primary key rows this transaction
	// already wrote and locks, and the period insert cannot meet another
	// transaction's key (see stampCommitInstant). s.markerKey was resolved
	// before this transaction began (see the keys field). The arguments are
	// typed for the reason given at stampCommitInstant's call; the second is
	// NULL without a business clock (stampAtArg).
	if err := s.q.QueryRow(ctx, `SELECT cyoda_stamp($1::pg_catalog.int4, $2::pg_catalog.int8)`,
		s.markerKey, stampAtArg(s.clock)).Scan(&instant); err != nil {
		return fmt.Errorf("failed to read commit instant: %w", classifyStampError(err))
	}
	stmts := []commitStatement{{"failed to stamp version row",
		`UPDATE entity_versions SET valid_time = $1, transaction_time = $1,
		        creation_date = CASE WHEN $5 THEN $1 ELSE creation_date END
		  WHERE tenant_id = $2 AND entity_id = $3 AND version = $4`,
		[]any{instant, tid, entityID, version, isNew},
	}, {"failed to stamp entity row",
		`UPDATE entities SET last_modified = $1,
		        creation_date = CASE WHEN $4 THEN $1 ELSE creation_date END
		  WHERE tenant_id = ` + tenantParam("$2") + ` AND entity_id = $3`,
		[]any{instant, tid, entityID, isNew},
	}}
	if s.periods {
		stmts = append(stmts, periodsStatement(periodSelector{tenant: tid, entityID: entityID, version: version}))
	}
	// One round trip, on ownTx itself rather than through the classifying s.q,
	// so the error is classified here.
	if what, err := runCommitStatements(ctx, s.ownTx, stmts); err != nil {
		return fmt.Errorf("%s: %w", what, classifyError(err))
	}
	return nil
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

	// Inside the caller's transaction the check and the write already run on
	// one connection, under that transaction — the check reads the
	// transaction's own view, and neither half can commit before the caller
	// says so. Nothing to add here.
	if spi.GetTransaction(ctx) != nil {
		if err := s.compareTxID(ctx, s.q, entity.Meta.ID, expectedTxID, false); err != nil {
			return 0, err
		}
		return s.Save(ctx, entity)
	}

	// Outside a transaction every statement is separately auto-committed, so
	// a check taken on its own leaves a check-then-write window: several
	// callers naming the same expected transaction ID all read it, all pass,
	// and all write, each silently clobbering the last instead of getting
	// ErrConflict. One database transaction closes it — the check takes the
	// row lock (FOR UPDATE) and the write commits under it, so a concurrent
	// caller blocks on the check and then reads the winner's ID. The row is
	// always there to lock: expectedTxID is non-empty, so an absent row's
	// current ID ("") cannot match and the check has already conflicted.
	//
	// The tenant's marker key, which this write's commit stamp takes, is
	// resolved first, before the transaction's connection is taken (see the
	// keys field and tenantKeys).
	markerKey, err := s.keys.get(ctx, s.pool, s.acquireTimeout, s.tenantID)
	if err != nil {
		return 0, fmt.Errorf("compare-and-save: %w", err)
	}
	// Same scoping rule as every other acquire in this plugin: the deadline
	// bounds getting the connection and is cancelled the instant BeginTx
	// returns, so the transaction handle — which outlives it — cannot inherit
	// it (newAcquireContext).
	//
	// READ COMMITTED is explicit, not inherited from the server default or a
	// DSN override, because it IS the mechanism described above: a caller
	// queued on the row lock re-reads the row once the winner commits and sees
	// the winner's transaction ID. Under REPEATABLE READ it would instead read
	// its pre-lock snapshot and abort with a serialization failure — a coarser
	// answer for a condition this path reports precisely.
	acquireCtx, cancelAcquire := newAcquireContext(ctx, s.acquireTimeout)
	tx, err := s.pool.BeginTx(acquireCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	cancelAcquire() // BeginTx has returned; the handle must not inherit the deadline
	if err != nil {
		// Same classification as every other acquire in this plugin: a
		// saturated pool is transient contention and carries the
		// storage-unavailable marker the application layer turns into a
		// retryable 503, while a caller who gave up first does not.
		return 0, classifyAcquireErr(ctx, acquireCtx, "failed to begin compare-and-save transaction", err)
	}
	// Rollback after a successful Commit is a no-op, so this covers every
	// error return below without a second exit path. On a context derived
	// WithoutCancel: a caller that cancelled mid-save is exactly when this
	// runs, and a rollback issued on an expired context never reaches the
	// server — leaving the transaction status non-idle, after which
	// pgxpool.Release destroys the connection instead of returning it.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// The tenant the RLS policies read, as every other transaction this plugin
	// opens sets it (TransactionManager.Begin, the model store's transactions,
	// the async-search scan). set_config rather than SET LOCAL because
	// PostgreSQL's SET takes no bound parameters.
	if _, err := tx.Exec(ctx,
		"SELECT set_config('app.current_tenant', $1, true)", string(s.tenantID)); err != nil {
		return 0, fmt.Errorf("failed to set tenant for compare-and-save: %w", classifyError(err))
	}

	// The whole save runs on that transaction's connection rather than
	// through s.q, which would resolve the pool and auto-commit each
	// statement. classifiedQuerier is the plain funnel s.q applies outside a
	// transaction, so the errors callers see are unchanged. ownTx marks the
	// copy as already inside a transaction this plugin opened for itself —
	// see ownTx's doc comment on the struct — so the call to save below is
	// safe: its guard sees ownTx set and falls straight through to
	// saveOn instead of trying to BeginTx a second transaction on the same
	// pool while this one still holds the row lock from compareTxID's FOR
	// UPDATE, which is exactly the self-deadlock this store used to hit here.
	txStore := s.inOwnTx(tx, markerKey)

	if err := txStore.compareTxID(ctx, txStore.q, entity.Meta.ID, expectedTxID, true); err != nil {
		return 0, err
	}
	// saveOn stamps this write at the instant just before the Commit below,
	// not at this transaction's start — which matters here more than
	// anywhere: this transaction fixes its start time BEFORE waiting on
	// compareTxID's row lock, so a caller that queued behind another writer
	// would otherwise date its own version earlier than the version it just
	// read and superseded, and a point-in-time read would order the two
	// backwards. See stampOwnCommitInstant.
	version, err := txStore.save(ctx, entity)
	if err != nil {
		closeIfStampFailed(ctx, tx, err)
		return 0, err
	}
	// classifyCommitOutcome: see save's non-tx branch.
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("failed to commit compare-and-save: %w", classifyCommitOutcome(err))
	}
	return version, nil
}

// compareTxIDQuery is compareTxID's statement; it reads the transaction_id column only.
func compareTxIDQuery(forUpdate bool) string {
	query := `SELECT transaction_id FROM entities WHERE tenant_id = ` + tenantParam("$1") + ` AND entity_id = $2 AND NOT deleted`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	return query
}

// compareTxID reports whether the stored entity still carries expectedTxID,
// returning spi.ErrConflict when it does not. expectedTxID is compared
// literally: the entity's current transaction ID is the row's, or "" when
// there is no entity — never written, or deleted. So an expected ID against a
// missing entity conflicts: it names a version that does not exist.
// CompareAndSave rejects an empty expectedTxID before calling this, so ""
// never reaches the comparison as a value a caller may match.
//
// The row is read with NOT deleted, as Get and Delete read it: a deleted
// entity is no entity, so its tombstone does not offer up the superseded
// version's transaction ID for a caller to match against and resurrect the
// row. A delete applied earlier in the caller's own transaction is visible on
// that transaction's connection, so the same rule covers it — matching what
// the buffered backends answer for a same-transaction delete. A row actually
// stored with an empty transaction ID also reads as "" here, which is exactly
// why CompareAndSave will not let a caller name it.
//
// forUpdate locks the row for the rest of the caller's database transaction —
// what makes the non-transactional path's check and write indivisible. It is
// false inside the caller's own transaction, whose write is not committed
// here and must not hold a row lock the caller did not ask for. The row is
// there to lock whenever the check passes, because a non-empty expected ID
// never matches an absent row.
func (s *entityStore) compareTxID(ctx context.Context, q Querier, entityID, expectedTxID string, forUpdate bool) error {
	currentTxID := ""
	err := q.QueryRow(ctx, compareTxIDQuery(forUpdate), string(s.tenantID), entityID).Scan(&currentTxID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("failed to check transaction ID: %w", err)
	}
	if currentTxID != expectedTxID {
		return fmt.Errorf("entity %s transaction ID mismatch (current=%q, expected=%q): %w",
			entityID, currentTxID, expectedTxID, spi.ErrConflict)
	}
	return nil
}

func (s *entityStore) Get(ctx context.Context, entityID string) (*spi.Entity, error) {
	entity, err := scanEntity(s.q.QueryRow(ctx,
		`SELECT `+entityColumnList+` FROM entities WHERE tenant_id = `+tenantParam("$1")+` AND entity_id = $2 AND NOT deleted`,
		string(s.tenantID), entityID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("ENTITY_NOT_FOUND: entity %s not found: %w", entityID, spi.ErrNotFound)
		}
		return nil, fmt.Errorf("failed to get entity %s: %w", entityID, err)
	}
	if s.tm != nil {
		s.tm.recordReadIfInTx(ctx, entity.Meta.ID, entity.Meta.Version)
	}
	return entity, nil
}

// GetAsAt is committed-only: it runs through committedQuerier (pool-pinned)
// rather than s.q, so an ambient transaction's own uncommitted writes are
// invisible to it — see committedQuerier's doc comment.
//
// The reported LastModifiedDate is transaction_time, not valid_time: per this
// project's definitions lastUpdateTime is the submit instant (transaction_time)
// — valid_time merely equals it for a normal change and is reserved for a
// backdated write, not yet implemented. GetAsAt and the reads of a model at
// an instant (pit_read.go) project a version through versionMetaColumnList,
// which makes that choice once.
func (s *entityStore) GetAsAt(ctx context.Context, entityID string, asAt time.Time) (*spi.Entity, error) {
	entity, err := scanEntity(s.committedQuerier().QueryRow(ctx, getAsAtQuery, string(s.tenantID), entityID, asAt))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("ENTITY_NOT_FOUND: entity %s not found at %v: %w", entityID, asAt, spi.ErrNotFound)
		}
		return nil, fmt.Errorf("failed to get entity %s as-at %v: %w", entityID, asAt, err)
	}
	return entity, nil
}

// getAsAtQuery is GetAsAt's SQL: the entity's version as of $3, or no row when
// there is none or that version is a deletion. The deletion test is applied
// after the version is chosen, as in pitVersionAt: filtering it
// inside would return the version before the delete.
//
// $1 tenant, $2 entity id, $3 instant.
const getAsAtQuery = `SELECT ` + entityColumnList + ` FROM (
	SELECT ` + versionColumnList + ` FROM entity_versions ev
	 WHERE ev.tenant_id = $1 AND ev.entity_id = $2
	   AND ev.valid_time <= $3
	 ORDER BY ev.valid_time DESC, ev.transaction_time DESC, ev.version DESC
	 LIMIT 1) v
	WHERE change_type <> 'DELETED'`

func (s *entityStore) Delete(ctx context.Context, entityID string) error {
	// Same reasoning as save's non-tx branch, including the ownTx guard —
	// see save's and ownTx's doc comments. Delete issues its own version
	// INSERT and entities UPDATE (and releaseClaims's DELETE) as separately
	// auto-committed statements when there is no ambient transaction, so a
	// failure between them can leave a tombstone version row recorded in
	// history for a delete the entities table never actually applied. Run
	// them in one transaction of its own, mirroring CompareAndSave's
	// sequence exactly, the same way save does.
	if spi.GetTransaction(ctx) == nil && s.ownTx == nil {
		markerKey, err := s.keys.get(ctx, s.pool, s.acquireTimeout, s.tenantID)
		if err != nil {
			return fmt.Errorf("non-transactional delete: %w", err)
		}
		acquireCtx, cancelAcquire := newAcquireContext(ctx, s.acquireTimeout)
		tx, err := s.pool.BeginTx(acquireCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		cancelAcquire() // BeginTx has returned; the handle must not inherit the deadline
		if err != nil {
			return classifyAcquireErr(ctx, acquireCtx, "failed to begin non-transactional delete", err)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_tenant', $1, true)", string(s.tenantID)); err != nil {
			return fmt.Errorf("failed to set tenant for non-transactional delete: %w", classifyError(err))
		}

		// Same reason save needs a receiver copy — see save's non-tx branch.
		txStore := s.inOwnTx(tx, markerKey)
		if err := txStore.deleteOn(ctx, entityID); err != nil {
			closeIfStampFailed(ctx, tx, err)
			return err
		}
		// classifyCommitOutcome: see save's non-tx branch.
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("failed to commit non-transactional delete: %w", classifyCommitOutcome(err))
		}
		return nil
	}
	return s.deleteOn(ctx, entityID)
}

// deleteOn is Delete's body. It reaches the database through its own
// receiver, never a parameter — see saveOn's doc comment for why.
func (s *entityStore) deleteOn(ctx context.Context, entityID string) error {
	tid := string(s.tenantID)

	// Get current entity (doc + version + dates) in a single point-lookup on
	// the PK. Fetching all four avoids a second round-trip.
	//
	// Lock order vs. saveOn: FOR UPDATE makes THIS statement take the entities
	// row lock, before version is read and before the entity_versions INSERT
	// below — the same order saveOn's upsert uses (see its lock-order note).
	// Without the lock here, two concurrent deletes of the same entity could
	// both read the same version and both compute the same next
	// entity_versions row, racing each other into entity_versions_pkey
	// (23505) — a genuine, retryable race that a bare read can never turn
	// into anything else. See TestPostgres_DeleteConcurrent_NonTx_OneWinner
	// and TestPostgres_DeleteConcurrent_TxJoined_OneWinner.
	//
	// With the lock taken here, a second writer instead waits on THIS
	// statement: under the ambient-transaction path (REPEATABLE READ), the
	// loser sees 40001 the instant it is granted a lock a concurrent writer
	// already committed under, classified to spi.ErrConflict exactly as
	// saveOn's upsert is; under save's/delete's own non-tx path (ReadCommitted),
	// the loser instead blocks and, once granted, re-evaluates AND NOT deleted
	// against the now-committed row — which the winner's delete already
	// excludes, so it comes back spi.ErrNotFound. Either way it fails before
	// ever reading a version, so it can never reach the entity_versions
	// INSERT with a value the winner already claimed.
	//
	// The same lookup reports whether this transaction already wrote the
	// entity's current version: one version per entity per transaction, as in
	// saveOn, so a delete of such an entity turns that pending version into
	// the tombstone, in place and under the same number, instead of adding
	// one. The guard that $3 is not empty is required for the reason
	// saveTimesQuery gives: only a caller's transaction has a pending
	// version, and a write outside one passes the empty id that every
	// non-transactional version stores. The row lock taken here is then the
	// one the pending version's write already held.
	ambientTxID := ""
	if tx := spi.GetTransaction(ctx); tx != nil {
		ambientTxID = tx.ID
	}
	var maxVersion int64
	var mref spi.ModelRef
	var state string
	var replacesPending bool
	err := s.q.QueryRow(ctx,
		`SELECT e.version, e.model_name, e.model_version, e.state,
		        EXISTS (SELECT 1 FROM entity_versions v
		                 WHERE v.tenant_id = e.tenant_id AND v.entity_id = e.entity_id
		                   AND v.version = e.version AND $3 <> '' AND v.transaction_id = $3)
		   FROM entities e
		  WHERE e.tenant_id = `+tenantParam("$1")+` AND e.entity_id = $2 AND NOT e.deleted
		    FOR UPDATE OF e`,
		tid, entityID, ambientTxID).Scan(&maxVersion, &mref.EntityName, &mref.ModelVersion, &state, &replacesPending)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ENTITY_NOT_FOUND: entity %s not found: %w", entityID, spi.ErrNotFound)
		}
		return fmt.Errorf("failed to get entity %s for delete: %w", entityID, err)
	}

	if s.tm != nil {
		s.tm.recordWriteIfInTx(ctx, entityID, maxVersion)
	}

	nextVersion := maxVersion + 1
	if replacesPending {
		nextVersion = maxVersion
	}

	// Provisional stamp, corrected to this write's real instant before its
	// transaction commits — exactly as in saveOn, whose comment on the same
	// statement carries the reasoning.
	var dbNow, wallClockTime time.Time
	if err := s.q.QueryRow(ctx, `SELECT coalesce($1::pg_catalog.timestamptz,
		CURRENT_TIMESTAMP), -- realtime: no test clock configured; production's business clock is the database clock, a test clock is passed as $1
		clock_timestamp() -- realtime: wall_clock_time is the physical insertion time, kept for analysis`,
		placeholderAtArg(s.clock)).Scan(&dbNow, &wallClockTime); err != nil {
		return fmt.Errorf("failed to get DB timestamps: %w", err)
	}

	// The tombstone's metadata. A delete has no data: the version row stores
	// no document, and the entities row keeps the one it has.
	//
	// Attribution is the DELETER's own (spi.AttributionFor(ctx) — the caller
	// of THIS Delete, i.e. the stager), never the previous version's: those
	// describe the entity's previous writer, not who deleted it. Unlike
	// memory/sqlite, postgres executes this delete (and its tombstone version
	// insert) immediately in SQL — there is no buffer/flush split — so the ctx
	// in scope here already IS the stager's.
	//
	// The state is the entity's state when it was deleted. The transition is
	// empty: a tombstone is not a transition's result.
	//
	// The transaction id is the DELETING transaction's, empty for a
	// non-transactional delete, matching Save's non-tx convention and memory's
	// tombstone semantics — GetVersionByTransaction's empty-txID pre-query
	// rejection means an empty stamp here never matches. The commit phase
	// finds its own rows by it — see saveOn's note on why only a transaction
	// that actually commits these rows may appear there.
	attributed, executor := spi.AttributionFor(ctx)
	cols := metaColumns{
		State:              state,
		Transition:         "",
		ChangeType:         "DELETED",
		ChangeUser:         attributed.ID,
		ChangeUserKind:     string(attributed.Kind),
		ChangeExecutorID:   executor.ID,
		ChangeExecutorKind: string(executor.Kind),
		TransactionID:      ambientTxID,
	}

	if replacesPending {
		if err := s.replacePendingVersionRow(ctx, tid, entityID, mref, nextVersion,
			ambientTxID, nil, cols, dbNow, wallClockTime); err != nil {
			return err
		}
	} else {
		// The entities row lock is already held — taken by the point-lookup
		// above, before version was read — so this INSERT's version number
		// cannot collide with a concurrent delete's: any other writer of this
		// row is still waiting on that earlier statement.
		if err := s.insertVersion(ctx, tid, entityID, mref, nextVersion, dbNow, wallClockTime, nil, cols); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
	}

	// Mark the entities row deleted — the row lock this statement would
	// otherwise take is already held (the point-lookup above). The document
	// is not read or written. last_modified is set to dbNow — the same
	// provisional value the row already uses — for the same reason the saveOn
	// upsert's ON CONFLICT DO UPDATE does: a delete without it would leave
	// LastModifiedDate frozen at the entity's creation forever, not merely
	// stale by the transaction's own lifetime. The real last_modified is
	// stamped at this write's commit — stampOwnCommitInstant below, or
	// TransactionManager.Commit's stamp inside a caller's transaction.
	_, err = s.q.Exec(ctx,
		`UPDATE entities SET version = $1, deleted = true, change_type = 'DELETED', transition = '',
		        state = $5, transaction_id = $6, change_user = $7, change_user_kind = $8,
		        change_executor_id = $9, change_executor_kind = $10, last_modified = $4
		  WHERE tenant_id = `+tenantParam("$2")+` AND entity_id = $3`,
		nextVersion, tid, entityID, dbNow,
		cols.State, cols.TransactionID, cols.ChangeUser, cols.ChangeUserKind,
		cols.ChangeExecutorID, cols.ChangeExecutorKind)
	if err != nil {
		return fmt.Errorf("failed to mark entity deleted: %w", err)
	}

	// Outside a caller's transaction, release the entity's unique-key claims
	// in this delete's own transaction. Inside one, record the delete: the
	// transaction's Commit releases the claims of every entity it wrote
	// (TransactionManager.commitWrittenClaims). Released here, an uncommitted
	// delete would make another transaction's commit of the value wait for
	// this one, where the value is still held by a committed entity.
	if spi.GetTransaction(ctx) == nil {
		if err := releaseClaims(ctx, s.q, s.tenantID, []string{entityID}); err != nil {
			return err
		}
	} else if err := s.tm.recordDelete(ctx, entityID); err != nil {
		return err
	}

	// Last statement before this delete's own transaction commits — see
	// stampOwnCommitInstant. isNew is false: a delete never creates an
	// entity, so neither the entity's nor the tombstone's creation_date may
	// move.
	if spi.GetTransaction(ctx) == nil {
		if err := s.stampOwnCommitInstant(ctx, tid, entityID, nextVersion, false); err != nil {
			return err
		}
	}

	return nil
}

func (s *entityStore) DeleteAll(ctx context.Context, modelRef spi.ModelRef) error {
	tid := string(s.tenantID)

	// Get all entity IDs for this model.
	rows, err := s.q.Query(ctx,
		`SELECT entity_id FROM entities WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3 AND NOT deleted`,
		tid, modelRef.EntityName, modelRef.ModelVersion)
	if err != nil {
		return fmt.Errorf("failed to query entities for deleteAll: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("failed to scan entity ID: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("row iteration error: %w", err)
	}

	// Each Delete releases its entity's claims: at once outside a caller's
	// transaction, at the transaction's commit inside one. There is no
	// model-wide release: a claim row exists only for an entity whose write
	// committed it, and a model-wide DELETE would also drop the claims of an
	// entity saved after the query above, or, inside a transaction, of an
	// entity a rolled-back savepoint restored.
	for _, id := range ids {
		if err := s.Delete(ctx, id); err != nil {
			return fmt.Errorf("failed to delete entity %s: %w", id, err)
		}
	}
	return nil
}

// Deliberately not tracked in readSet: boolean probe; no version to validate.
func (s *entityStore) Exists(ctx context.Context, entityID string) (bool, error) {
	var exists bool
	err := s.q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM entities WHERE tenant_id = `+tenantParam("$1")+` AND entity_id = $2 AND NOT deleted)`,
		string(s.tenantID), entityID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("failed to check existence of entity %s: %w", entityID, err)
	}
	return exists, nil
}

// Deliberately not tracked in readSet: aggregate with no per-row identity. See spec §Known limitation (phantom reads).
func (s *entityStore) Count(ctx context.Context, modelRef spi.ModelRef, asAt *time.Time) (int64, error) {
	if asAt != nil {
		// Committed-only, like every instant read: off the ambient transaction.
		var count int64
		args := []any{string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion, *asAt}
		err := s.committedQuerier().QueryRow(ctx, countPITQuery(s.periods), args...).Scan(&count)
		if err != nil {
			return 0, fmt.Errorf("failed to count entities as at: %w", err)
		}
		return count, nil
	}
	var count int64
	err := s.q.QueryRow(ctx, countCurrentQuery,
		string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count entities: %w", err)
	}
	return count, nil
}

// countCurrentQuery and countPITQuery are Count's SQL, current and at an
// instant. Both are metadata-only: they name no document column
// (metadata_only_sql_test.go). $1 tenant, $2 model name, $3 model version,
// and for the instant form $4 the instant. periods is the installation mode.
const countCurrentQuery = `SELECT count(*) FROM entities WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3 AND NOT deleted`

func countPITQuery(periods bool) string {
	return `SELECT count(*) FROM (` + pitMetaRows(periods, pitStateOnly, false, "") + `) pit`
}

// countByStatePITQuery is CountByState's instant SQL, with or without a state
// filter ($5, text[]). Metadata-only.
func countByStatePITQuery(periods, filtered bool) string {
	where := ""
	if filtered {
		where = "state = ANY($5)"
	}
	return `SELECT state, COUNT(*) FROM (` + pitMetaRows(periods, pitStateOnly, filtered, where) + `) pit GROUP BY state`
}

// countByStateCurrentQuery and countByStateCurrentFilteredQuery are
// CountByState's current-state SQL, without and with a state filter. They are
// named so the plan test (grouped_stats_test.go) EXPLAINs the statement
// that runs: the filtered form must be served by entities_state_idx.
//
// $1 tenant, $2 model name, $3 model version, $4 the states (text[]; pgx
// encodes a []string as one).
const countByStateCurrentQuery = `SELECT state, COUNT(*) FROM entities
	 WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3 AND NOT deleted
	 GROUP BY state`

var countByStateCurrentFilteredQuery = `SELECT state, COUNT(*) FROM entities
	 WHERE tenant_id = ` + tenantParam("$1") + ` AND model_name = $2 AND model_version = $3 AND NOT deleted
	   AND state = ANY($4)
	 GROUP BY state`

// CountByState returns counts of non-deleted entities grouped by state for the
// given model. See SPI godoc on EntityStore.CountByState for filter semantics.
//
// State is the state column; the current-state count reads it through
// entities_state_idx and reads no document.
//
// Deliberately not tracked in readSet: aggregate with no per-row identity. See
// Count's note on phantom reads.
func (s *entityStore) CountByState(ctx context.Context, modelRef spi.ModelRef, states []string, asAt *time.Time) (map[string]int64, error) {
	if states != nil && len(states) == 0 {
		return map[string]int64{}, nil
	}

	var (
		q    string
		args []any
		qr   Querier
	)
	if asAt != nil {
		// At an instant: the version as of asAt per entity, committed-only
		// (off the ambient transaction), like every instant read.
		args = []any{string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion, *asAt}
		if states != nil {
			args = append(args, states)
		}
		q = countByStatePITQuery(s.periods, states != nil)
		qr = s.committedQuerier()
	} else {
		args = []any{string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion}
		q = countByStateCurrentQuery
		if states != nil {
			args = append(args, states)
			q = countByStateCurrentFilteredQuery
		}
		qr = s.q
	}

	rows, err := qr.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to count entities by state: %w", err)
	}
	defer rows.Close()

	result := make(map[string]int64)
	for rows.Next() {
		var st string
		var n int64
		if err := rows.Scan(&st, &n); err != nil {
			return nil, fmt.Errorf("failed to scan count by state row: %w", err)
		}
		result[st] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate count by state rows: %w", err)
	}
	return result, nil
}

// pageSlice-equivalent bounds check shared by GetPage's asAt and non-asAt
// paths.
func validatePageBounds(limit, offset int) error {
	if limit < 1 {
		return fmt.Errorf("GetPage: limit must be >= 1")
	}
	if offset < 0 {
		return fmt.Errorf("GetPage: offset must be >= 0")
	}
	return nil
}

// GetPage returns a page of modelRef's entities in canonical (byte-wise,
// COLLATE "C") entity-ID order. See spi.EntityStore.GetPage's doc comment
// for the full contract: limit>=1 && offset>=0 is required; asAt==nil reads
// the live (in-tx overlay, when a transaction is ambient) view and,
// in-tx, unconditionally records every returned entity in the
// transaction's read-set; asAt!=nil ignores any ambient transaction and
// reads committed-only state as of that instant.
//
// Unlike memory/sqlite, postgres's asAt==nil path needs no Go-side overlay
// merge (spi.MergeOrdered) at all, tx or not: s.q (ctxQuerier) already
// resolves to the ambient pgx.Tx when one is in context, and a PostgreSQL
// transaction always sees its own uncommitted writes on its own connection
// — Save/Delete write straight into the entities table (see Save/Delete's
// doc comments: postgres has no buffer/flush split) — so ONE query against
// entities, issued through s.q, already reflects "committed-as-of-BEGIN
// union this tx's own writes" with the WHERE NOT deleted / ORDER BY / LIMIT
// / OFFSET all pushed into SQL. This also sidesteps the failure mode a
// buffer-merge approach has to defend against: MergeOrdered pulls extra
// committed rows to replace ones shadowed by staged deletes, so a
// LIMIT/OFFSET-bounded prefetch can under-fill a page when deletes land
// inside that prefetch. There is no prefetch here to under-fill — every
// delete already flipped `deleted` to true in the very rows this query
// scans, before this statement even runs.
func (s *entityStore) GetPage(ctx context.Context, modelRef spi.ModelRef, limit, offset int, asAt *time.Time) ([]*spi.Entity, error) {
	if err := validatePageBounds(limit, offset); err != nil {
		return nil, err
	}
	if asAt != nil {
		return s.getPageAsAt(ctx, modelRef, limit, offset, *asAt)
	}
	return s.getPageCurrent(ctx, modelRef, limit, offset)
}

// getPageCurrentQuery is the SQL getPageCurrent runs. It is a named variable
// rather than an inline literal for one reason: entity_page_plan_test.go's
// EXPLAIN assertion must plan the query that ACTUALLY runs. A test that
// re-types the SQL keeps passing after the production query changes underneath
// it — a dropped COLLATE "C", a reordered ORDER BY — and the plan guarantee it
// exists to protect silently stops being checked. Sharing the variable makes
// that impossible: any edit here moves the test with it.
//
// The page is meant to walk idx_entities_model_entity_id in id order and stop.
// The tenant is written with tenantParam, so that the page of a tenant missing
// from the statistics does. LIMIT and OFFSET are subqueries, whose values the
// planner does not know: it takes the tenant for an average one, and where that
// tenant's model fits on the page it would read all live entities and sort
// them, however large the model really is. With the values unknown it plans for
// a tenth of the rows, and the walk is cheaper.
//
// The index holds deleted entities too, and the walk passes over them until the
// page is full: a page of a model with few live and many deleted entities can
// read most of the model. The planner turns to entities_state_idx, which holds
// the live ones, only where the statistics show it.
//
// $1 tenant, $2 model name, $3 model version, $4 limit, $5 offset.
var getPageCurrentQuery = `SELECT ` + entityColumnList + ` FROM entities
	 WHERE tenant_id = ` + tenantParam("$1") + ` AND model_name = $2 AND model_version = $3 AND NOT deleted
	 ORDER BY entity_id COLLATE "C"
	 LIMIT (SELECT $4::bigint) OFFSET (SELECT $5::bigint)`

// getPageCurrent is GetPage's asAt==nil path (see GetPage's doc comment for
// why tx and non-tx share this one query): idx_entities_model_entity_id
// (migrations/000028_entities_model_modified.up.sql) serves both the
// WHERE equality filter and the ORDER BY entity_id COLLATE "C" from one
// index, so the plan needs no separate sort step — asserted by
// entity_page_plan_test.go via EXPLAIN over getPageCurrentQuery itself.
func (s *entityStore) getPageCurrent(ctx context.Context, modelRef spi.ModelRef, limit, offset int) ([]*spi.Entity, error) {
	rows, err := s.q.Query(ctx, getPageCurrentQuery,
		string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("GetPage: query: %w", err)
	}
	defer rows.Close()

	page, err := scanEntities(rows)
	if err != nil {
		return nil, fmt.Errorf("GetPage: %w", err)
	}

	// Unconditional: every entity on the returned page enters the
	// transaction's read-set — no TrackingRead knob, per GetPage's SPI doc
	// comment (unlike Search/Iterate's opt-in TrackingRead). No-op when ctx
	// carries no transaction (recordReadIfInTx's own guard).
	if s.tm != nil {
		for _, e := range page {
			s.tm.recordReadIfInTx(ctx, e.Meta.ID, e.Meta.Version)
		}
	}
	return page, nil
}

// getPageAsAt is GetPage's asAt!=nil path: a committed-only snapshot, read by
// getPageAtQuery.
//
// Deliberately bypasses s.q (which would resolve an ambient transaction)
// and issues the query through the pool-pinned committedQuerier instead —
// GetPage's SPI contract requires asAt!=nil to "ignore any ambient
// transaction and read committed-only state as of that instant", and s.q
// would otherwise see this transaction's own uncommitted writes on its own
// connection (the same read-your-own-writes behavior getPageCurrent relies
// on, here the wrong thing).
func (s *entityStore) getPageAsAt(ctx context.Context, modelRef spi.ModelRef, limit, offset int, asAt time.Time) ([]*spi.Entity, error) {
	rows, err := s.committedQuerier().Query(ctx, getPageAtQuery,
		string(s.tenantID), modelRef.EntityName, modelRef.ModelVersion, asAt, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("GetPage: asAt query: %w", err)
	}
	defer rows.Close()

	page, err := scanEntities(rows)
	if err != nil {
		return nil, fmt.Errorf("GetPage: asAt: %w", err)
	}
	return page, nil
}

// getVersionByTransactionQuery is the SQL GetVersionByTransaction runs, named
// for the same reason as getPageCurrentQuery: the EXPLAIN test that guards its
// index usage must plan the query that actually runs, not a copy of it.
//
// $1 tenant, $2 entity id, $3 transaction id.
const getVersionByTransactionQuery = `SELECT ev.valid_time, ` + versionColumnList + ` FROM entity_versions ev
	 WHERE ev.tenant_id = $1 AND ev.transaction_id = $3 AND ev.entity_id = $2
	   AND ev.change_type <> 'DELETED'`

// GetVersionByTransaction returns the version of entityID that transaction
// txID wrote — a transaction writes at most one version of an entity — once
// txID has committed. DELETED tombstones never match — see
// spi.EntityStore.GetVersionByTransaction's doc comment — and an empty txID
// never matches, even a stored-empty one from a non-transactional write, so
// it is rejected pre-query rather than reaching SQL at all.
//
// The read is committed-only, like every history read (GetAsAt,
// GetVersionMetadata): it runs through committedQuerier, so a caller inside
// a transaction — txID itself included — never sees txID's pending version.
//
// The lookup is on the transaction_id column, the one the commit phase finds
// a transaction's rows by, through idx_ev_transaction (transaction_id,
// tenant_id, entity_id, version) rather than a scan of the entity's
// history — asserted by entity_page_plan_test.go via EXPLAIN over
// getVersionByTransactionQuery itself. A transaction writes one version of an
// entity, so at most one row matches. Deliberately not tracked in readSet:
// historical reads target immutable versions, matching GetAsAt.
//
// Timestamp is valid_time — the instant this version became effective. The
// embedded Entity's LastModifiedDate is transaction_time, the instant the
// transaction that wrote it committed (spi.EntityMeta.LastModifiedDate), as
// GetAsAt and the reads of a model at an instant report it. The two are equal
// for every write today; valid_time is reserved for a backdated write.
func (s *entityStore) GetVersionByTransaction(ctx context.Context, entityID, txID string) (*spi.EntityVersion, error) {
	if txID == "" {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}

	var validTime time.Time
	var r entityRow
	err := s.committedQuerier().QueryRow(ctx, getVersionByTransactionQuery,
		string(s.tenantID), entityID, txID).Scan(append([]any{&validTime}, r.dest()...)...)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
		}
		return nil, fmt.Errorf("GetVersionByTransaction: %w", err)
	}
	entity, err := r.entity()
	if err != nil {
		return nil, fmt.Errorf("GetVersionByTransaction: %w", err)
	}
	return &spi.EntityVersion{
		Entity:         entity,
		ChangeType:     entity.Meta.ChangeType,
		User:           entity.Meta.ChangeUser,
		Timestamp:      validTime,
		Version:        entity.Meta.Version,
		AttributedKind: entity.Meta.ChangeUserKind,
		Executor:       entity.Meta.ChangeExecutor,
	}, nil
}

// versionMetadataQuery is GetVersionMetadata's version-listing statement; it
// reads metadata columns only.
func versionMetadataQuery(tid, entityID string, opts spi.VersionMetadataOptions) (string, []any) {
	query := `SELECT version, valid_time, change_type, change_user, change_user_kind,
	                 change_executor_id, change_executor_kind, transaction_id, transition
	            FROM entity_versions WHERE tenant_id = $1 AND entity_id = $2`
	args := []any{tid, entityID}
	if opts.From != nil {
		args = append(args, *opts.From)
		query += fmt.Sprintf(" AND valid_time >= $%d", len(args))
	}
	if opts.Until != nil {
		args = append(args, *opts.Until)
		query += fmt.Sprintf(" AND valid_time <= $%d", len(args))
	}
	query += " ORDER BY version DESC"
	if opts.Limit > 0 {
		args = append(args, opts.Limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	return query, args
}

// GetVersionMetadata returns entityID's version metadata — no entity
// payload, just the audit trail — newest first, ties broken by Version
// DESC. opts.From/opts.Until bound the window inclusively on valid_time (the
// same column GetAsAt/GetVersionByTransaction treat as the
// canonical Timestamp); opts.Limit caps the row count (0 means all). The
// query reads the metadata columns and never the document, per
// spi.EntityStore.GetVersionMetadata's doc comment: this method surfaces
// audit metadata only.
//
// The listing is committed-only, like every history read: both statements run
// through committedQuerier, so an ambient transaction's own uncommitted
// versions are not listed.
//
// Existence is checked BEFORE the window filter is applied: an entity with
// a non-empty version history whose versions all fall outside
// [opts.From, opts.Until] returns an empty slice, not ErrNotFound.
// ErrNotFound is reserved for an entity with no version history at all —
// the memory plugin's canonical semantics for this method.
func (s *entityStore) GetVersionMetadata(ctx context.Context, entityID string, opts spi.VersionMetadataOptions) ([]spi.EntityVersionMeta, error) {
	tid := string(s.tenantID)

	var exists bool
	if err := s.committedQuerier().QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM entity_versions WHERE tenant_id = $1 AND entity_id = $2)`,
		tid, entityID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("GetVersionMetadata: existence check: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("entity %s: %w", entityID, spi.ErrNotFound)
	}

	query, args := versionMetadataQuery(tid, entityID, opts)

	rows, err := s.committedQuerier().Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("GetVersionMetadata: query: %w", err)
	}
	defer rows.Close()

	result := []spi.EntityVersionMeta{}
	for rows.Next() {
		var m spi.EntityVersionMeta
		var userKind, executorID, executorKind string
		if err := rows.Scan(&m.Version, &m.Timestamp, &m.ChangeType, &m.User, &userKind,
			&executorID, &executorKind, &m.TransactionID, &m.Transition); err != nil {
			return nil, fmt.Errorf("GetVersionMetadata: scan: %w", err)
		}
		m.AttributedKind = spi.PrincipalKind(userKind)
		m.Executor = spi.Principal{ID: executorID, Kind: spi.PrincipalKind(executorKind)}
		m.Deleted = m.ChangeType == "DELETED"
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetVersionMetadata: row iteration: %w", err)
	}
	return result, nil
}

// scanEntities reads all Entity rows from a result set of entityColumnList.
func scanEntities(rows pgx.Rows) ([]*spi.Entity, error) {
	var result []*spi.Entity
	for rows.Next() {
		ent, err := scanEntity(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan entity row: %w", err)
		}
		result = append(result, ent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("row iteration error: %w", err)
	}
	if result == nil {
		result = []*spi.Entity{}
	}
	return result, nil
}
