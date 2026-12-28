package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"syscall"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

// pgDurationMillis renders a Go duration in the form PostgreSQL's
// statement_timeout / idle_in_transaction_session_timeout / lock_timeout GUCs
// accept in the startup packet: a bare integer count of milliseconds, which is
// their default unit.
//
// Nothing may pass a Go duration through verbatim. PostgreSQL's units are
// us/ms/s/min/h/d — "m" is not among them — and Go renders five minutes as
// "5m0s", which is invalid twice over. A malformed value here fails pool.Ping at
// boot for every deployment, so a test asserts the rendered form.
func pgDurationMillis(d time.Duration) string {
	return strconv.FormatInt(d.Milliseconds(), 10)
}

// envCeiling parses a PostgreSQL-ceiling env var. It reports whether the
// operator set it explicitly, which applyCeiling needs in order to decide
// against a value supplied in the DSN.
//
// Unlike the envInt/envDuration/envBool helpers next door, a malformed value is
// an error rather than a silent fall back to the default: a silently-defaulted
// ceiling is a silently-removed safety limit.
func envCeiling(getenv func(string) string, key string, dflt time.Duration) (time.Duration, bool, error) {
	v := getenv(key)
	if v == "" {
		return dflt, false, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, false, fmt.Errorf("%s=%q is not a valid duration: %w", key, v, err)
	}
	if d < 0 {
		return 0, false, fmt.Errorf("%s=%q must not be negative", key, v)
	}
	if d > 0 && d < time.Millisecond {
		// Rejected rather than accepted, and the wording covers every caller:
		// the GUC ceilings are rendered as integer milliseconds, so a
		// sub-millisecond value truncates to "0" and tells PostgreSQL "no
		// limit" — the exact inversion of the operator's intent; and the
		// Go-side acquire deadline, which has no PostgreSQL setting behind it,
		// would be too short for any acquire to complete. Both outcomes are
		// worse than saying no.
		return 0, false, fmt.Errorf(
			"%s=%q is below the 1ms resolution these limits are expressed in; "+
				"use 0 to disable the limit explicitly, or a value of at least 1ms", key, v)
	}
	return d, true, nil
}

// applyCeiling writes a ceiling into the pool's startup RuntimeParams.
//
// pgxpool.ParseConfig folds unrecognised DSN keys into RuntimeParams, so a value
// the operator set in CYODA_POSTGRES_URL is already present here. Since these
// settings now have non-zero defaults, writing unconditionally would let a
// default nobody set override a value somebody did. So: an explicitly set env
// var always wins (and says so when it is overriding), a DSN-only value is left
// alone, and the default applies when neither is present.
//
// The warning names the setting and the two rendered values only — never the
// connection string, which carries credentials.
func applyCeiling(params map[string]string, name string, d time.Duration, explicit bool) {
	dsnValue, inDSN := params[name]
	if inDSN && !explicit {
		return
	}
	if inDSN && explicit {
		slog.Warn("overriding a PostgreSQL setting supplied in CYODA_POSTGRES_URL with the environment variable",
			"pkg", "postgres", "setting", name, "dsnValue", dsnValue, "envValue", pgDurationMillis(d))
	}
	params[name] = pgDurationMillis(d)
}

// newAcquireContext bounds a connection acquire — and ONLY the acquire.
//
// pgxpool.Config has no AcquireTimeout field, so the wait for a free pooled
// connection is bounded Go-side. The caller must cancel the returned context as
// soon as the acquiring call has returned: the context a transaction then lives
// under is derived from the CALLER's context, never from this one. A deadline
// that reached the transaction handle would cancel it the moment the acquire
// window closed, killing every later operation on a perfectly healthy
// transaction.
//
// A zero timeout disables the deadline, matching the convention the GUC ceilings
// use.
func newAcquireContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return newLimitedAcquireContext(ctx, acquireLimit{timeout: timeout})
}

// newFixedAcquireContext is newAcquireContext for a wait that is not an
// operator setting: the scheduler and heartbeat pools wait a fixed limit that
// CYODA_POSTGRES_ACQUIRE_TIMEOUT does not change, and an expiry says so.
func newFixedAcquireContext(ctx context.Context, timeout time.Duration, owner string) (context.Context, context.CancelFunc) {
	return newLimitedAcquireContext(ctx, acquireLimit{timeout: timeout, fixedOwner: owner})
}

// acquireLimit is what bounded one acquire. It travels on the acquire context,
// so classifyAcquireErr names the limit that applied and not one that merely
// sounds right: the context that expired is the one that says what its limit was.
type acquireLimit struct {
	timeout    time.Duration
	fixedOwner string // non-empty: not an operator setting; the pool that fixes it
}

type acquireLimitKey struct{}

func newLimitedAcquireContext(ctx context.Context, l acquireLimit) (context.Context, context.CancelFunc) {
	ctx = context.WithValue(ctx, acquireLimitKey{}, l)
	if l.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, l.timeout)
}

// describe names the limit in the words an operator can act on.
func (l acquireLimit) describe() string {
	if l.fixedOwner != "" {
		return fmt.Sprintf("the %s's fixed %s connection wait (not an operator setting)", l.fixedOwner, l.timeout)
	}
	return fmt.Sprintf("CYODA_POSTGRES_ACQUIRE_TIMEOUT (%s)", l.timeout)
}

// acquireTimeoutError marks a failure caused by this plugin's own
// connection-acquire deadline expiring: the pool could not supply a connection
// in time. It reports spi.ErrStorageUnavailable, which the application layer
// matches with errors.Is.
type acquireTimeoutError struct {
	cause error
	limit acquireLimit
}

func (e *acquireTimeoutError) Error() string {
	return "could not acquire a database connection within " + e.limit.describe() + ": " + e.cause.Error()
}
func (e *acquireTimeoutError) Unwrap() error        { return e.cause }
func (e *acquireTimeoutError) Is(target error) bool { return target == spi.ErrStorageUnavailable }

// classifyAcquireErr distinguishes "our acquire deadline expired" from "the
// caller's request context expired". The pool surfaces a context error for both,
// and reporting a client timeout as a retryable server 503 would be wrong — so
// the caller's context is checked first, and only this plugin's own deadline
// produces the storage-unavailable marker.
//
// It is package-level, and every acquire in this plugin goes through it, because
// the sites that open a transaction on the pool — TransactionManager.Begin,
// the model store's transactions, the async-search scan's own-ceiling transaction and
// a non-transactional compare-and-save's row-lock transaction — contend for the
// same connections and must therefore say the same thing about running out of
// them. When only Begin classified, a saturated pool answered a
// retryable 503 through the write doors and a ticketed 500 through the
// schema-extension path, for one condition.
//
// An acquire also fails for transient reasons other than the deadline, so that
// branch is not a bare wrap: it runs classifyError, the same classifier every
// other statement in this plugin runs. The server may be down or out of
// connection slots (isUnavailable), or the socket may be torn while pgx opens
// the transaction (isConnectionTorn). classifyError does not mark a caller's
// own context error, so a caller that cancelled still never reads as a
// server-side outage.
func classifyAcquireErr(callerCtx, acquireCtx context.Context, what string, err error) error {
	if callerCtx.Err() == nil && errors.Is(acquireCtx.Err(), context.DeadlineExceeded) {
		// Only newLimitedAcquireContext gives an acquire context its own
		// deadline, and it always sets the limit; a deadline without one is
		// a programming error, and the assertion panics rather than name a
		// limit that did not apply.
		limit := acquireCtx.Value(acquireLimitKey{}).(acquireLimit)
		return fmt.Errorf("%s: %w", what, &acquireTimeoutError{cause: err, limit: limit})
	}
	return fmt.Errorf("%s: %w", what, classifyError(err))
}

// sessionEndedError marks a statement whose database session is gone: the
// server reclaimed a transaction that sat idle past the ceiling, ended the
// session for a shutdown, or the connection was lost. Transient, like pool
// exhaustion: the same request on a new session may well succeed, so it
// reports spi.ErrStorageUnavailable too.
//
// It says nothing about a transaction, because the session may be one that
// held none, such as a pool statement's. classifyTxError and the commit know
// that it was the transaction's own, and add that (txGoneError).
//
// The message does not name the ceiling, because a bare torn socket is
// produced identically by a network fault. Whenever the server did say why,
// the wrapped cause carries its SQLSTATE, and classifyError logs the setting
// by name.
type sessionEndedError struct{ cause error }

func (e *sessionEndedError) Error() string {
	return "the database session ended before the operation completed: " + e.cause.Error()
}
func (e *sessionEndedError) Unwrap() error        { return e.cause }
func (e *sessionEndedError) Is(target error) bool { return target == spi.ErrStorageUnavailable }

// txGoneError adds to a sessionEndedError that the session was the
// transaction's own, so the transaction no longer exists.
type txGoneError struct{ error }

func (e *txGoneError) Unwrap() error        { return e.error }
func (e *txGoneError) Is(target error) bool { return target == spi.ErrTxNotFound }

// withTxGone marks err, a classified error of a transaction's own session, as
// that transaction's end when it is one, and returns any other err unchanged.
func withTxGone(err error) error {
	var ended *sessionEndedError
	if errors.As(err, &ended) {
		return &txGoneError{err}
	}
	return err
}

// unavailableError marks a connection PostgreSQL could not supply: it is down,
// starting up, shutting down, in recovery, or out of connection slots. No
// session was lost.
type unavailableError struct{ cause error }

func (e *unavailableError) Error() string        { return "the database is unavailable: " + e.cause.Error() }
func (e *unavailableError) Unwrap() error        { return e.cause }
func (e *unavailableError) Is(target error) bool { return target == spi.ErrStorageUnavailable }

// isUnavailable reports whether err is PostgreSQL unable to supply a
// connection for a reason that clears by itself.
//
// When the server answered, its SQLSTATE decides: 57P03 (starting up, shutting
// down, in recovery) and 53300 (no connection slot left), and 57P01 or 57P02
// met while connecting. Any other answer, such as a rejected password or a
// pg_hba rule, lasts until an operator changes something. When it did not
// answer, the network's failure to reach it decides: a dial, name lookup or
// connect timeout failure, or a socket closed during startup. A TLS or
// authentication failure on our side is none of these. The pool connects on a
// context of its own, so a deadline here is the connect timeout, never the
// caller's; a cancellation is the pool closing.
func isUnavailable(err error) bool {
	var connErr *pgconn.ConnectError
	connecting := errors.As(err, &connErr)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == pgerrcode.CannotConnectNow || pgErr.Code == pgerrcode.TooManyConnections ||
			connecting && isShutdownCode(pgErr.Code)
	}
	if !connecting || errors.Is(err, context.Canceled) {
		return false
	}
	var opErr *net.OpError
	var dnsErr *net.DNSError
	return errors.As(err, &opErr) && opErr.Op == "dial" ||
		errors.As(err, &dnsErr) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || // closed before or during the TLS handshake
		isSocketFault(err)
}

// isShutdownCode reports the two SQLSTATEs with which PostgreSQL ends a
// session because the server, or the session, is being shut down.
func isShutdownCode(code string) bool {
	return code == pgerrcode.AdminShutdown || code == pgerrcode.CrashShutdown
}

// isSessionEnded reports whether err is a session that ended: PostgreSQL
// reclaiming a transaction that sat idle past the ceiling, or a shutdown
// (57P01, 57P02) met on a live session, or a lost connection.
//
// Two shapes, because 25P03 terminates the SESSION rather than merely aborting
// the transaction: pgx may read the buffered ErrorResponse and surface a
// PgError, or notice the connection is already gone and surface a transport
// error. Both are checked — the torn-socket test comes second but is not
// subordinate, since a chain can carry an unrelated PgError above a torn socket.
// It also recognises the marker classifyError mints, so the predicate and that
// marker are each other's inverse: classifying an already-classified error must
// not change the answer.
func isSessionEnded(err error) bool {
	var already *sessionEndedError
	if errors.As(err, &already) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == pgerrcode.IdleInTransactionSessionTimeout {
			return true
		}
		var connErr *pgconn.ConnectError
		if isShutdownCode(pgErr.Code) && !errors.As(err, &connErr) {
			return true
		}
	}
	return isConnectionTorn(err)
}

// isStatementTimeout reports whether err is PostgreSQL cancelling a statement
// that exceeded statement_timeout. Reachable on any statement and any endpoint,
// including reads.
func isStatementTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.QueryCanceled
}

// searchScanCeilingKey marks a context as belonging to the async-search scan.
// The value is the ceiling that scan runs under, minted by the AsyncSearchStore
// — the component that owns both the setting and the workload.
//
// A context value rather than a SearchOptions field: the scan reaches the store
// through the ordinary domain Search path, which has no async-specific
// parameter, and adding one to spi.SearchOptions would be a cross-repo SPI
// change for a detail exactly one backend acts on.
type searchScanCeilingKey struct{}

// withSearchScanCeiling marks ctx as the async-search scan's, running under d.
func withSearchScanCeiling(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, searchScanCeilingKey{}, d)
}

// searchScanCeiling reports the ceiling this context's scan runs under, and
// whether the context is an async-search scan's at all. A zero duration is a
// real answer, not an absent one — it is PostgreSQL's own convention for "no
// limit", so an operator who disables the search ceiling gets an unbounded scan
// rather than silently inheriting the interactive one.
func searchScanCeiling(ctx context.Context) (time.Duration, bool) {
	d, ok := ctx.Value(searchScanCeilingKey{}).(time.Duration)
	return d, ok
}

// isConnectionTorn reports whether the session behind err went away underneath
// the operation.
//
// The membership of this set was settled by observation against a live server,
// not by reading the driver. With the ceiling at 300ms and a 2s idle gap, the
// FIRST operation after the ceiling fires surfaces
//
//	*pgconn.PgError — "FATAL: terminating connection due to idle-in-transaction
//	timeout (SQLSTATE 25P03)"
//
// and every operation after that surfaces
//
//	"failed to deallocate cached statement(s): conn closed"
//
// — pgx's own wrapping of pgconn.ErrConnClosed, because the driver has by then
// closed the connection it read that fatal response on. Both shapes therefore
// occur in one request: the entity write path issues several statements, so
// which one reaches the handler depends on how far into the request the session
// died. The remaining members are the transport faults that produce the same
// condition without a server response to read, kept because a session
// terminated mid-write can surface as any of them.
//
// Two exclusions, both deliberate:
//
//   - A caller who went away. pgx reports a cancelled or expired request context
//     through the same call, and the server is not the reason such a request
//     failed — the distinction classifyAcquireErr draws for the acquire deadline.
//   - *pgconn.ConnectError, which means a connection could not be ESTABLISHED,
//     not that a live session went away. Its causes include ones no retry clears
//     (a rejected password, a pg_hba rule), and treating it as a torn session
//     would have discardTx roll back and de-register a transaction that is
//     perfectly alive. A failed connect is isUnavailable's territory.
func isConnectionTorn(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) {
		return false
	}
	return isSocketFault(err)
}

// isSocketFault reports the transport faults of a connection that is gone.
func isSocketFault(err error) bool {
	return errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ETIMEDOUT) || // the host went away without a reset; TCP keepalive gave up
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.ENETDOWN)
}
