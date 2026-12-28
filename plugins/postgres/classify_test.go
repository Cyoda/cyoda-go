package postgres

// classify_test.go — the two server-side aborts the connection ceilings raise.
//
// They are classified DIFFERENTLY, because they differ in whether retrying
// helps. An idle-in-transaction abort (25P03) is transient contention: the
// transaction is gone, but the same request on a fresh one may well succeed, so
// it carries the storage-unavailable marker the application layer turns into a
// retryable 503. A cancelled statement (57014) is not: re-running a statement
// that just exceeded the ceiling will exceed it again, so it stays a 500 with a
// ticket and must never acquire a retryable sentinel on the way there.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
)

// hasStorageUnavailableMarker reports whether err reports
// spi.ErrStorageUnavailable, which the application layer turns into a
// retryable 503.
func hasStorageUnavailableMarker(err error) bool {
	return errors.Is(err, spi.ErrStorageUnavailable)
}

// TestClassifyError_IdleInTxAbort_BothShapes — 25P03 terminates the SESSION, not
// merely the transaction, so what the next operation sees depends on whether pgx
// read the buffered ErrorResponse before noticing the socket had gone: either a
// PgError carrying 25P03, or a transport error. Both shapes are the same event
// and both must classify. See isConnectionTorn for the shapes observed live.
func TestClassifyError_IdleInTxAbort_BothShapes(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"server error response", &pgconn.PgError{
			Code:     pgerrcode.IdleInTransactionSessionTimeout,
			Severity: "FATAL",
			Message:  "terminating connection due to idle-in-transaction timeout",
		}},
		{"driver closed the connection first", pgconn.ErrConnClosed},
		{"driver closed it under pgx's own wrapping", fmt.Errorf(
			"failed to deallocate cached statement(s): %w", pgconn.ErrConnClosed)},
		{"unexpected EOF", io.ErrUnexpectedEOF},
		{"broken pipe", &net.OpError{Op: "write", Err: syscall.EPIPE}},
		{"connection reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}},
		{"socket already closed", net.ErrClosed},
		{"server host gone", &net.OpError{Op: "read", Err: syscall.ETIMEDOUT}},
		{"host unreachable", &net.OpError{Op: "read", Err: syscall.EHOSTUNREACH}},
		{"network unreachable", &net.OpError{Op: "write", Err: syscall.ENETUNREACH}},
		{"network down", &net.OpError{Op: "write", Err: syscall.ENETDOWN}},
		{"connection aborted", &net.OpError{Op: "read", Err: syscall.ECONNABORTED}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// As the stores see it: wrapped at least once by the time a
			// classifier runs.
			wrapped := fmt.Errorf("failed to get DB timestamps: %w", tc.err)

			if !isSessionEnded(wrapped) {
				t.Fatalf("not classified as an idle-in-transaction abort: %v", tc.err)
			}
			if !hasStorageUnavailableMarker(classifyError(wrapped)) {
				t.Fatalf("classifyError did not mark it storage-unavailable, so it would surface as a 500 rather than a retryable 503: %v", tc.err)
			}
		})
	}
}

// TestClassifyError_CallerGoingAwayIsNotAnIdleAbort is the boundary Task 10 drew
// for the acquire deadline, held here too: a request whose own context ended is
// not a server-side outage, and reporting it as a retryable 503 would blame the
// server for the client's departure.
func TestClassifyError_CallerGoingAwayIsNotAnIdleAbort(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"caller cancelled", context.Canceled},
		{"caller deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("query failed: %w", tc.err)
			if isSessionEnded(err) {
				t.Fatalf("a caller going away was classified as an idle-in-transaction abort: %v", err)
			}
			if hasStorageUnavailableMarker(classifyError(err)) {
				t.Fatalf("a caller going away was reported as a retryable server outage: %v", err)
			}
		})
	}
}

// TestClassifyError_StatementTimeout_IsNotRetryable is coverage row 12's unit
// half.
func TestClassifyError_StatementTimeout_IsNotRetryable(t *testing.T) {
	err := classifyError(&pgconn.PgError{
		Code:    pgerrcode.QueryCanceled,
		Message: "canceling statement due to statement timeout",
	})
	if hasStorageUnavailableMarker(err) {
		t.Fatal("statement timeout advertised as retryable; re-running it would exceed the ceiling again")
	}
	if !isStatementTimeout(err) {
		t.Fatal("statement timeout not recognised; it would surface as an unexplained failure")
	}
}

// TestClassifyError_StatementTimeoutIsNotAConflict guards the boundary against
// the existing 40001/40P01 mapping — and against common.Internal, which routes
// any ErrConflict-bearing cause to a RETRYABLE 409. Acquiring that sentinel
// anywhere in the chain would turn this 500 into exactly the lie the split
// exists to avoid.
func TestClassifyError_StatementTimeoutIsNotAConflict(t *testing.T) {
	err := classifyError(&pgconn.PgError{Code: pgerrcode.QueryCanceled})
	if errors.Is(err, spi.ErrConflict) {
		t.Fatal("statement timeout mapped to a retryable conflict")
	}
	if errors.Is(err, spi.ErrUniqueViolation) || errors.Is(err, spi.ErrPartialUniqueKey) {
		t.Fatal("statement timeout acquired a unique-key sentinel; common.Internal would downgrade it to a 4xx")
	}
}

// TestClassifyError_IdleInTxAbortIsNotAConflict — the same guard on the other
// side. A 503 that also carried ErrConflict would be re-routed to a 409 by
// common.Internal before the storage-unavailable branch ever saw it.
func TestClassifyError_IdleInTxAbortIsNotAConflict(t *testing.T) {
	err := classifyError(&pgconn.PgError{Code: pgerrcode.IdleInTransactionSessionTimeout})
	if errors.Is(err, spi.ErrConflict) {
		t.Fatal("idle-in-transaction abort mapped to a conflict")
	}
}

// TestClassifyError_NamesTheCeilingThatFired — for the cancelled statement the
// log line IS the change: the response stays a deliberately opaque 500 with a
// ticket, so an operator correlating that ticket has nothing else to go on. Both
// ceilings therefore name the setting that fired, using the setting's own name
// so it can be grepped straight back to the configuration.
func TestClassifyError_NamesTheCeilingThatFired(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    string
		setting string
	}{
		{"cancelled statement", pgerrcode.QueryCanceled, "statement_timeout"},
		{"reclaimed transaction", pgerrcode.IdleInTransactionSessionTimeout, "idle_in_transaction_session_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			classifyError(&pgconn.PgError{Code: tc.code})

			if !strings.Contains(buf.String(), tc.setting) {
				t.Fatalf("the log does not name %s, so the failure stays unexplained: %s", tc.setting, buf.String())
			}
		})
	}
}

// TestClassifyCommitError_TornSocketStaysNonRetryable — a torn socket raised by
// the COMMIT itself is not proof the transaction is gone. If the backend
// received the COMMIT and the connection died before its response, the
// transaction COMMITTED; the outcome is in doubt. Entity ids are minted per
// attempt, so a client honouring retryable=true would create a duplicate. Only
// the server saying 25P03 proves nothing was applied.
func TestClassifyCommitError_TornSocketStaysNonRetryable(t *testing.T) {
	tm := NewTransactionManager(nil, newTestUUIDGenerator())

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unexpected EOF", io.ErrUnexpectedEOF},
		{"broken pipe", &net.OpError{Op: "write", Err: syscall.EPIPE}},
		{"connection reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}},
		{"driver closed the connection", pgconn.ErrConnClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tm.classifyCommitError("tx-1", fmt.Errorf("Commit: %w", tc.err))
			if hasStorageUnavailableMarker(err) {
				t.Fatalf("an in-doubt commit was advertised as retryable; a retry would double-apply it: %v", err)
			}
		})
	}
}

// TestClassifyCommitError_ReclaimedTransactionIsStillRetryable — the shape that
// DOES prove the transaction was reclaimed keeps its promotion, because nothing
// was applied and a retry is genuinely safe.
func TestClassifyCommitError_ReclaimedTransactionIsStillRetryable(t *testing.T) {
	tm := NewTransactionManager(nil, newTestUUIDGenerator())

	err := tm.classifyCommitError("tx-1", fmt.Errorf("Commit: %w",
		&pgconn.PgError{Code: pgerrcode.IdleInTransactionSessionTimeout}))
	if !hasStorageUnavailableMarker(err) {
		t.Fatalf("a transaction the server said it reclaimed was not reported retryable: %v", err)
	}
}

// TestClassifyCommitError_KeepsTheConflictMapping — the commit site still has to
// recognise a serialization abort, which is the ordinary reason a COMMIT fails.
func TestClassifyCommitError_KeepsTheConflictMapping(t *testing.T) {
	tm := NewTransactionManager(nil, newTestUUIDGenerator())

	err := tm.classifyCommitError("tx-1", fmt.Errorf("Commit: %w",
		&pgconn.PgError{Code: pgerrcode.SerializationFailure}))
	if !errors.Is(err, spi.ErrConflict) {
		t.Fatalf("a serialization failure at commit lost its conflict sentinel: %v", err)
	}
}

// TestIsConnectionTorn_ExcludesAFailedConnect — "could not establish a
// connection" is a different condition from "the session went away underneath
// this operation". It covers causes a retry never clears (bad password, pg_hba
// rejection), and inside classifyTxError it would make discardTx roll back and
// de-register a transaction that is perfectly alive.
func TestIsConnectionTorn_ExcludesAFailedConnect(t *testing.T) {
	err := fmt.Errorf("dial: %w", &pgconn.ConnectError{Config: &pgconn.Config{}})
	if isConnectionTorn(err) {
		t.Fatal("a failed connect was classified as a torn session")
	}
	if isSessionEnded(err) {
		t.Fatal("a failed connect was classified as an idle-in-transaction abort")
	}
}

// TestIsSessionEnded_RecognisesItsOwnType — the predicate and the marker it
// mints must be each other's inverse, or a caller that classifies twice gets a
// different answer the second time.
func TestIsSessionEnded_RecognisesItsOwnType(t *testing.T) {
	minted := classifyError(&pgconn.PgError{Code: pgerrcode.IdleInTransactionSessionTimeout})
	if !isSessionEnded(minted) {
		t.Fatalf("classifyError minted a marker its own predicate does not recognise: %#v", minted)
	}
	if !isSessionEnded(fmt.Errorf("wrapped: %w", minted)) {
		t.Fatal("the marker stops being recognised once wrapped")
	}
}

// TestDeadTxError_DoesNotClaimTheCeilingReclaimedIt — a registry miss has
// several possible causes (a reclaimed session, a failed commit, a transaction
// already finished), and the operator log must not assert one of them. It still
// carries the storage-unavailable marker: the transaction is gone either way.
func TestDeadTxError_DoesNotClaimTheCeilingReclaimedIt(t *testing.T) {
	err := deadTxQuerier{txID: "tx-1"}.err()

	if !hasStorageUnavailableMarker(err) {
		t.Fatal("a statement on a transaction that no longer exists was not reported storage-unavailable")
	}
	if strings.Contains(err.Error(), "reclaimed") {
		t.Fatalf("the message asserts a cause it cannot know: %v", err)
	}
	var idle *sessionEndedError
	if errors.As(err, &idle) {
		t.Fatal("a registry miss reuses the idle-ceiling type, so the log blames a ceiling that may not have fired")
	}
}

// --- live server -----------------------------------------------------------

// abortFixture is a manager plus the store-facing querier, on a pool whose
// idle-in-transaction ceiling is short enough to fire inside a test.
type abortFixture struct {
	tm   *TransactionManager
	q    Querier
	pool *pgxpool.Pool
}

func newAbortFixture(t *testing.T, idle time.Duration) *abortFixture {
	t.Helper()
	pool := openCeilingPool(t, ceilingEnv(testDBURL(t), map[string]string{
		"CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT": idle.String(),
	}))
	migrateSharedSchema(t)
	tm := NewTransactionManager(pool, newTestUUIDGenerator())
	f := newTestStoreFactory(t, pool, defaultStoreConfig(), tm.keys)
	f.setTransactionManager(tm)
	return &abortFixture{tm: tm, q: f.querier(), pool: pool}
}

// newStatementCeilingFixture is newAbortFixture for the other ceiling: a pool
// whose statement_timeout is short enough to cancel a statement inside a test.
// A zero ceiling disables it, for scenarios that abort the transaction some
// other way.
func newStatementCeilingFixture(t *testing.T, limit time.Duration) *abortFixture {
	t.Helper()
	pool := openCeilingPool(t, ceilingEnv(testDBURL(t), map[string]string{
		"CYODA_POSTGRES_STATEMENT_TIMEOUT": limit.String(),
	}))
	migrateSharedSchema(t)
	tm := NewTransactionManager(pool, newTestUUIDGenerator())
	f := newTestStoreFactory(t, pool, defaultStoreConfig(), tm.keys)
	f.setTransactionManager(tm)
	return &abortFixture{tm: tm, q: f.querier(), pool: pool}
}

// migrateSharedSchema brings the shared test database's schema up to date,
// on a pool of its own without the fixture's ceilings. Begin resolves the
// tenant's marker key from consistency_tenant_keys (migration 000016), so a
// fixture's transactions need the migrated schema even when they never
// commit.
func migrateSharedSchema(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, testDBURL(t))
	if err != nil {
		t.Fatalf("open migration pool: %v", err)
	}
	defer pool.Close()
	if err := runMigrations(ctx, pool, defaultMigrateLockTimeout, true); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

func classifyTestCtx() context.Context {
	return spi.WithUserContext(context.Background(), &spi.UserContext{
		UserID: "classify-user",
		Tenant: spi.Tenant{ID: "classify-tenant", Name: "classify-tenant"},
	})
}

// beginThenLetTheCeilingFire begins a transaction, sits idle past the ceiling
// and returns the transaction's ID together with the error the next operation
// raised — which is the thing under classification.
func (fx *abortFixture) beginThenLetTheCeilingFire(t *testing.T) (string, context.Context, error) {
	t.Helper()
	txID, txCtx := beginGuarded(t, fx.tm, classifyTestCtx())
	time.Sleep(2 * time.Second) // well past the fixture's ceiling

	var one int
	opErr := fx.q.QueryRow(txCtx, "SELECT 1").Scan(&one)
	if opErr == nil {
		t.Fatal("the transaction survived an idle gap past the ceiling; there is nothing to classify")
	}
	return txID, txCtx, opErr
}

// TestLive_IdleInTxCeiling_ErrorShape settles by observation which of the two
// documented shapes pgx surfaces — for the FIRST operation after the ceiling
// fires and for the one after that. It runs on a raw pgx transaction, with no
// classifier in the way, so what it records is the driver's behaviour rather
// than this plugin's reading of it. The observed shapes are written up in the
// comment above isConnectionTorn.
func TestLive_IdleInTxCeiling_ErrorShape(t *testing.T) {
	pool := openCeilingPool(t, ceilingEnv(testDBURL(t), map[string]string{
		"CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT": "300ms",
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var one int
	if err := tx.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("first statement in tx: %v", err)
	}

	time.Sleep(2 * time.Second) // well past the ceiling

	first := tx.QueryRow(ctx, "SELECT 1").Scan(&one)
	if first == nil {
		t.Fatal("the transaction survived an idle gap past the ceiling; there is nothing to classify")
	}
	t.Logf("first operation after the ceiling fired: %[1]T %#[1]v\n  Error() = %[1]v", first)
	if !isSessionEnded(first) {
		t.Fatalf("first shape not classified: %v", first)
	}

	second := tx.QueryRow(ctx, "SELECT 1").Scan(&one)
	if second == nil {
		t.Fatal("a second operation succeeded on a terminated session")
	}
	t.Logf("second operation on the dead session: %[1]T %#[1]v\n  Error() = %[1]v", second)
	if !isSessionEnded(second) {
		t.Fatalf("second shape not classified: %v", second)
	}
}

// TestIdleInTxAbort_LaterStatementsDoNotEscapeToThePool — reclaiming the
// transaction must not leave the context pointing at nothing, because a store
// resolving no transaction would fall back to the pool and run the rest of the
// request's statements outside it, committing each on its own.
func TestIdleInTxAbort_LaterStatementsDoNotEscapeToThePool(t *testing.T) {
	fx := newAbortFixture(t, 300*time.Millisecond)

	_, txCtx, _ := fx.beginThenLetTheCeilingFire(t)

	var one int
	err := fx.q.QueryRow(txCtx, "SELECT 1").Scan(&one)
	if err == nil {
		t.Fatal("a statement succeeded after the transaction was reclaimed; it ran on the pool, outside any transaction")
	}
	if !hasStorageUnavailableMarker(err) {
		t.Fatalf("a statement on a reclaimed transaction was not reported as storage-unavailable: %v", err)
	}
}

// TestIdleInTxAbort_ClearsPerTransactionState is coverage row 11f. PostgreSQL
// kills the session; cleanupTx only ever runs from Commit/Rollback, so without
// an explicit reclaim here the registry, tenants, origins and txStates entries —
// the last carrying the read and write sets — survive indefinitely.
func TestIdleInTxAbort_ClearsPerTransactionState(t *testing.T) {
	fx := newAbortFixture(t, 300*time.Millisecond)

	txID, _, _ := fx.beginThenLetTheCeilingFire(t)

	registry, tenant, origin, state := fx.tm.txResidue(txID)
	if registry || tenant || origin || state {
		t.Fatalf("per-transaction bookkeeping survived the abort: registry=%v tenant=%v origin=%v txState=%v",
			registry, tenant, origin, state)
	}
}

// TestCommitAfterStatementTimeout_IsNotAConflict is the whole point of the
// split, at the one place it was still being undone.
//
// A cancelled statement leaves the PostgreSQL transaction aborted, so every
// later statement — including Commit's own submit-time probe — comes back
// 25P02 in_failed_sql_transaction, which says only "something earlier failed".
// Reading that as a serialization conflict hands the caller a retryable 409 for
// a statement that would be cancelled again. A caller that swallows a per-item
// failure and commits anyway (DeleteEntitiesConditional does exactly that)
// reaches this every time.
func TestCommitAfterStatementTimeout_IsNotAConflict(t *testing.T) {
	fx := newStatementCeilingFixture(t, 300*time.Millisecond)

	ctx := classifyTestCtx()
	txID, txCtx := beginGuarded(t, fx.tm, ctx)

	var slept string
	stmtErr := fx.q.QueryRow(txCtx, "SELECT pg_sleep(3)").Scan(&slept)
	if stmtErr == nil {
		t.Fatal("a 3s statement completed under a 300ms ceiling; nothing aborted the transaction")
	}
	if !isStatementTimeout(stmtErr) {
		t.Fatalf("the statement did not fail with 57014, so this scenario proves nothing: %v", stmtErr)
	}
	requireNoLostRace(t, fx.tm, ctx, txID, "a transaction the statement ceiling aborted lost no race")

	commitErr := fx.tm.Commit(ctx, txID)
	if commitErr == nil {
		t.Fatal("a transaction aborted by the statement ceiling committed")
	}
	t.Logf("commit after a cancelled statement: %v", commitErr)

	if errors.Is(commitErr, spi.ErrConflict) {
		t.Fatal("reported as a retryable conflict; the client would retry a statement the ceiling cancels again")
	}
	if !isStatementTimeout(commitErr) {
		t.Fatalf("the commit failure does not name the cancelled statement, so nothing downstream can explain it: %v", commitErr)
	}
	if hasStorageUnavailableMarker(commitErr) {
		t.Fatal("reported as a transient storage outage, which is the same lie in another shape")
	}
}

// requireNoLostRace asserts LostRace answers (false, nil): a ceiling abort is
// not a lost write race, and the transaction's failure must not be reported as
// a conflict.
func requireNoLostRace(t *testing.T, tm *TransactionManager, ctx context.Context, txID, msg string) {
	t.Helper()
	lost, err := tm.LostRace(ctx, txID)
	if err != nil || lost {
		t.Fatalf("LostRace = (%v, %v), want (false, nil): %s", lost, err, msg)
	}
}

// TestCommitAfterSavepointRollback_StillReportsAConflict is the composite the
// recorded abort cause could otherwise get wrong.
//
// ROLLBACK TO SAVEPOINT is legal in an aborted transaction and returns it to a
// working state — the workflow engine relies on exactly that when a dispatch
// inside a savepoint fails. If the cause recorded before that rollback survives
// it, the NEXT abort is reported as the stale ceiling instead of as itself, and
// a serialization conflict that earns a retryable 409 silently becomes a 500.
//
// The second abort here is a division by zero rather than a real concurrent
// committer: both leave the transaction aborted, so Commit's probe returns 25P02
// either way and the branch under test is identical — and it needs no second
// connection racing this one.
func TestCommitAfterSavepointRollback_StillReportsAConflict(t *testing.T) {
	fx := newStatementCeilingFixture(t, 300*time.Millisecond)

	ctx := classifyTestCtx()
	txID, txCtx := beginGuarded(t, fx.tm, ctx)

	spID, err := fx.tm.Savepoint(ctx, txID)
	if err != nil {
		t.Fatalf("savepoint: %v", err)
	}

	// Inside the savepoint: a statement the ceiling cancels, which aborts the
	// transaction and records its cause.
	var slept string
	if err := fx.q.QueryRow(txCtx, "SELECT pg_sleep(3)").Scan(&slept); !isStatementTimeout(err) {
		t.Fatalf("the savepoint-scoped statement did not hit the ceiling: %v", err)
	}

	// Undo it. The transaction is usable again from here.
	if err := fx.tm.RollbackToSavepoint(ctx, txID, spID); err != nil {
		t.Fatalf("rollback to savepoint: %v", err)
	}
	requireNoLostRace(t, fx.tm, ctx, txID, "a savepoint rollback that clears a ceiling leaves no lost race")
	var one int
	if err := fx.q.QueryRow(txCtx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("the transaction did not recover from the savepoint rollback: %v", err)
	}

	// A second, unrelated abort — the kind that IS a retryable conflict.
	if err := fx.q.QueryRow(txCtx, "SELECT 1/0").Scan(&one); err == nil {
		t.Fatal("division by zero succeeded")
	}

	commitErr := fx.tm.Commit(ctx, txID)
	if commitErr == nil {
		t.Fatal("an aborted transaction committed")
	}
	t.Logf("commit after a rolled-back ceiling and a later abort: %v", commitErr)

	if isStatementTimeout(commitErr) {
		t.Fatal("reported the ceiling from before the savepoint rollback, which that rollback undid")
	}
	if !errors.Is(commitErr, spi.ErrConflict) {
		t.Fatalf("an abort that is a retryable conflict lost that mapping: %v", commitErr)
	}
}

// TestSavepointOps_StatementErrorIsClassified — the three savepoint methods run
// a statement like any other method here, and their statement's failure must go
// through the same classifier. Returning the driver's error raw hands the
// workflow engine something with no domain meaning: the transaction is gone, yet
// the caller is told neither that a retry in a moment would work (503) nor, for
// the shape the server reclaimed, that the per-transaction bookkeeping is stale.
//
// The condition is provoked with the idle-in-transaction ceiling, so the
// savepoint statement is the FIRST operation after the session went away and
// nothing else has classified the transaction first.
func TestSavepointOps_StatementErrorIsClassified(t *testing.T) {
	ops := []struct {
		name string
		// preSavepoint reports whether the op needs a savepoint to exist first.
		preSavepoint bool
		run          func(fx *abortFixture, ctx context.Context, txID, spID string) error
	}{
		{name: "Savepoint", run: func(fx *abortFixture, ctx context.Context, txID, _ string) error {
			_, err := fx.tm.Savepoint(ctx, txID)
			return err
		}},
		{name: "RollbackToSavepoint", preSavepoint: true, run: func(fx *abortFixture, ctx context.Context, txID, spID string) error {
			return fx.tm.RollbackToSavepoint(ctx, txID, spID)
		}},
		{name: "ReleaseSavepoint", preSavepoint: true, run: func(fx *abortFixture, ctx context.Context, txID, spID string) error {
			return fx.tm.ReleaseSavepoint(ctx, txID, spID)
		}},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			fx := newAbortFixture(t, 300*time.Millisecond)
			ctx := classifyTestCtx()
			txID, _ := beginGuarded(t, fx.tm, ctx)

			var spID string
			if op.preSavepoint {
				var err error
				if spID, err = fx.tm.Savepoint(ctx, txID); err != nil {
					t.Fatalf("savepoint: %v", err)
				}
			}
			time.Sleep(2 * time.Second) // well past the fixture's ceiling

			err := op.run(fx, ctx, txID, spID)
			if err == nil {
				t.Fatal("the savepoint operation succeeded on a reclaimed session; there is nothing to classify")
			}
			if !hasStorageUnavailableMarker(err) {
				t.Fatalf("a savepoint operation on a reclaimed transaction was not reported as storage-unavailable: %v", err)
			}
			if registry, tenant, origin, state := fx.tm.txResidue(txID); registry || tenant || origin || state {
				t.Fatalf("per-transaction bookkeeping survived the abort: registry=%v tenant=%v origin=%v txState=%v",
					registry, tenant, origin, state)
			}
		})
	}
}

// TestCommitAfterSerializationFailure_IsStillAConflict is the control: the
// ordinary reason a transaction is found aborted must keep its retryable 409.
func TestCommitAfterSerializationFailure_IsStillAConflict(t *testing.T) {
	fx := newStatementCeilingFixture(t, 0) // no ceiling; the abort comes from bad SQL

	ctx := classifyTestCtx()
	txID, txCtx := beginGuarded(t, fx.tm, ctx)

	// Any failed statement aborts the transaction; this one is not a ceiling.
	var n int
	if err := fx.q.QueryRow(txCtx, "SELECT 1/0").Scan(&n); err == nil {
		t.Fatal("division by zero succeeded")
	}

	commitErr := fx.tm.Commit(ctx, txID)
	if commitErr == nil {
		t.Fatal("an aborted transaction committed")
	}
	if !errors.Is(commitErr, spi.ErrConflict) {
		t.Fatalf("an aborted transaction with no ceiling involved lost its conflict mapping: %v", commitErr)
	}
}

// TestIdleInTxAbort_ReturnsThePooledConnection — reclaiming the bookkeeping must
// not orphan the pgx handle. Dropping the registry entry without rolling the
// transaction back would leave pgxpool believing the connection is still checked
// out, so the pool would shrink by one on every reclaimed transaction until it
// could serve nothing at all.
func TestIdleInTxAbort_ReturnsThePooledConnection(t *testing.T) {
	fx := newAbortFixture(t, 300*time.Millisecond)

	fx.beginThenLetTheCeilingFire(t)

	// puddle destroys a released-but-dead resource on its own goroutine, so the
	// hand-back is observable promptly rather than instantly.
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := fx.pool.Stat().AcquiredConns()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connection(s) still checked out after the transaction was reclaimed; the pgx handle was orphaned", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestClassifyAcquireErr_TornSocketKeepsItsMarker — an acquire fails for two
// transient reasons, not one. The deadline case is this plugin's own ceiling
// expiring; the other is the socket being torn out from under pgx while it
// opens the transaction, which carries no SQLSTATE because the session was gone
// before the server could send one.
//
// Both must reach the caller marked, or the second silently degrades to a
// ticketed 500 for a condition a retry clears. The non-deadline branch therefore
// runs the same classifier every other statement in this plugin runs.
func TestClassifyAcquireErr_TornSocketKeepsItsMarker(t *testing.T) {
	// A caller context that is fine and an acquire context that never expired:
	// this is the "not our deadline" branch.
	callerCtx := context.Background()
	acquireCtx, cancel := context.WithCancel(callerCtx)
	defer cancel()

	err := classifyAcquireErr(callerCtx, acquireCtx, "begin", fmt.Errorf("write: %w", pgconn.ErrConnClosed))
	if !hasStorageUnavailableMarker(err) {
		t.Fatalf("a torn socket during acquire lost its storage-unavailable marker: %v", err)
	}
}

// The server-reported half of the same event: 25P03 arrives as a PgError when
// PostgreSQL manages to answer before the session goes.
func TestClassifyAcquireErr_IdleInTxAbortKeepsItsMarker(t *testing.T) {
	callerCtx := context.Background()
	acquireCtx, cancel := context.WithCancel(callerCtx)
	defer cancel()

	err := classifyAcquireErr(callerCtx, acquireCtx, "begin",
		&pgconn.PgError{Code: pgerrcode.IdleInTransactionSessionTimeout})
	if !hasStorageUnavailableMarker(err) {
		t.Fatalf("a server-reported idle-in-transaction abort during acquire lost its marker: %v", err)
	}
}

// The other direction, and the reason the branch cannot simply mark everything:
// a caller that cancelled is not a server-side outage, and classifyError leaves
// context errors alone precisely so this stays true.
func TestClassifyAcquireErr_CallerCancelledStaysUnmarked(t *testing.T) {
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	acquireCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := classifyAcquireErr(callerCtx, acquireCtx, "begin", context.Canceled)
	if hasStorageUnavailableMarker(err) {
		t.Fatalf("a cancelled caller was reported as a server-side outage: %v", err)
	}
}

// An acquire that ran out of its own deadline names the limit that applied,
// so the log says which ceiling fired — and an operator is never pointed at a
// setting that changes nothing for the pool that failed.
func TestClassifyAcquireErr_DeadlineNamesTheLimitThatApplied(t *testing.T) {
	for _, tc := range []struct {
		name string
		mk   func(context.Context) (context.Context, context.CancelFunc)
		want []string
		not  string
	}{
		{"main pool", func(c context.Context) (context.Context, context.CancelFunc) {
			return newAcquireContext(c, time.Nanosecond)
		}, []string{"CYODA_POSTGRES_ACQUIRE_TIMEOUT", "1ns"}, ""},
		{"scheduler work pool", func(c context.Context) (context.Context, context.CancelFunc) {
			return newFixedAcquireContext(c, time.Nanosecond, schedulerQuerier{}.owner())
		}, []string{"scheduler pool's fixed 1ns connection wait"}, "CYODA_POSTGRES_ACQUIRE_TIMEOUT"},
		{"scheduler heartbeat pool", func(c context.Context) (context.Context, context.CancelFunc) {
			return newFixedAcquireContext(c, time.Nanosecond, schedulerQuerier{heartbeat: true}.owner())
		}, []string{"scheduler heartbeat pool's fixed 1ns connection wait"}, "CYODA_POSTGRES_ACQUIRE_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callerCtx := context.Background()
			acquireCtx, cancel := tc.mk(callerCtx)
			defer cancel()
			<-acquireCtx.Done()

			err := classifyAcquireErr(callerCtx, acquireCtx, "begin", context.DeadlineExceeded)
			if !errors.Is(err, spi.ErrStorageUnavailable) {
				t.Fatalf("not classified as an outage: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error does not contain %q: %v", w, err)
				}
			}
			if tc.not != "" && strings.Contains(err.Error(), tc.not) {
				t.Errorf("error names %q, which does not apply to this pool: %v", tc.not, err)
			}
		})
	}
}
