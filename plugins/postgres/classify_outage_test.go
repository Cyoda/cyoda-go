package postgres

// classify_outage_test.go — how the plugin reports a PostgreSQL that is down,
// restarting or out of a resource. A condition that clears without anyone
// acting (a restart, a momentary lack of connection slots) carries
// spi.ErrStorageUnavailable and becomes a retryable 503. One that lasts until
// an operator acts (disk full, out of memory) does not: it stays a 500 whose
// log line names the cause.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
)

// connectFailure returns the driver's own error for a connection attempt whose
// dial fails with cause.
func connectFailure(t *testing.T, cause error) error {
	t.Helper()
	cfg, err := pgconn.ParseConfig("postgres://u@192.0.2.1:5432/d?sslmode=disable")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, cause }
	_, err = pgconn.ConnectConfig(context.Background(), cfg)
	var connErr *pgconn.ConnectError
	if !errors.As(err, &connErr) {
		t.Fatalf("precondition: got %T, want a *pgconn.ConnectError: %v", err, err)
	}
	return err
}

func TestClassifyError_ConnectFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cause       error
		unavailable bool
	}{
		{"starting up, shutting down or in recovery", &pgconn.PgError{Code: pgerrcode.CannotConnectNow}, true},
		{"terminated while connecting", &pgconn.PgError{Code: pgerrcode.AdminShutdown}, true},
		{"crashed while connecting", &pgconn.PgError{Code: pgerrcode.CrashShutdown}, true},
		{"no connection slot left", &pgconn.PgError{Code: pgerrcode.TooManyConnections}, true},
		{"connection refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		{"host unreachable", &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}, true},
		{"name not resolved", &net.DNSError{Err: "no such host"}, true},
		{"connect timeout", context.DeadlineExceeded, true},
		{"closed during startup", io.ErrUnexpectedEOF, true},
		{"host gone during startup", &net.OpError{Op: "read", Err: syscall.ETIMEDOUT}, true},
		{"password rejected", &pgconn.PgError{Code: pgerrcode.InvalidPassword}, false},
		{"pg_hba rejection", &pgconn.PgError{Code: pgerrcode.InvalidAuthorizationSpecification}, false},
		{"database does not exist", &pgconn.PgError{Code: pgerrcode.InvalidCatalogName}, false},
		{"pool closed", context.Canceled, false},
		{"anything else", errors.New("tls: certificate not trusted"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyError(fmt.Errorf("begin: %w", connectFailure(t, tc.cause)))
			if got := hasStorageUnavailableMarker(err); got != tc.unavailable {
				t.Fatalf("storage-unavailable = %v, want %v: %v", got, tc.unavailable, err)
			}
			// No session existed, so no transaction ended with it.
			if isSessionEnded(err) || errors.Is(err, spi.ErrTxNotFound) {
				t.Fatalf("a failed connect was reported as a transaction that is gone: %v", err)
			}
		})
	}
}

// TestClassifyError_ConnectionClosedDuringTLSStartup — pgx reports a close
// before or during the TLS handshake as a bare io.EOF.
func TestClassifyError_ConnectionClosedDuringTLSStartup(t *testing.T) {
	for _, afterSSLReply := range []bool{false, true} {
		t.Run(fmt.Sprintf("after the SSL reply %v", afterSSLReply), func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					_, _ = io.ReadFull(c, make([]byte, 8)) // SSLRequest
					if afterSSLReply {
						_, _ = c.Write([]byte("S"))
						_, _ = c.Read(make([]byte, 4096)) // ClientHello
					}
					_ = c.Close()
				}
			}()
			_, err = pgconn.Connect(context.Background(), "postgres://u@"+ln.Addr().String()+"/d?sslmode=require")
			if err == nil {
				t.Fatal("precondition: the connect succeeded")
			}
			if !hasStorageUnavailableMarker(classifyError(err)) {
				t.Fatalf("not reported storage-unavailable: %v", err)
			}
		})
	}
}

// TestSessionEnded_OnlyATransactionsOwnStatementLosesIt — the session of a
// statement outside the transaction can end while the transaction lives, so
// only the transaction-scoped classifier says the transaction is gone.
func TestSessionEnded_OnlyATransactionsOwnStatementLosesIt(t *testing.T) {
	tm := NewTransactionManager(nil, newTestUUIDGenerator())
	for _, cause := range []error{
		&pgconn.PgError{Code: pgerrcode.AdminShutdown, Severity: "FATAL"},
		&pgconn.PgError{Code: pgerrcode.CrashShutdown, Severity: "FATAL"},
		&pgconn.PgError{Code: pgerrcode.IdleInTransactionSessionTimeout, Severity: "FATAL"},
		io.ErrUnexpectedEOF,
	} {
		t.Run(cause.Error(), func(t *testing.T) {
			raw := fmt.Errorf("query: %w", cause)
			err := classifyError(raw)
			if !hasStorageUnavailableMarker(err) || errors.Is(err, spi.ErrTxNotFound) {
				t.Errorf("classifyError: want storage-unavailable without tx-not-found: %v", err)
			}
			err = tm.classifyTxError("tx-1", raw)
			if !hasStorageUnavailableMarker(err) || !errors.Is(err, spi.ErrTxNotFound) {
				t.Errorf("classifyTxError: want storage-unavailable and tx-not-found: %v", err)
			}
		})
	}
}

// TestClassifyCommitError_ShutdownStaysNonRetryable — the server can commit
// and then act on the shutdown before it answers the COMMIT, so its 57P01 does
// not prove that nothing was applied.
func TestClassifyCommitError_ShutdownStaysNonRetryable(t *testing.T) {
	tm := NewTransactionManager(nil, newTestUUIDGenerator())
	for _, code := range []string{pgerrcode.AdminShutdown, pgerrcode.CrashShutdown} {
		t.Run(code, func(t *testing.T) {
			raw := fmt.Errorf("Commit: %w", &pgconn.PgError{Code: code})
			for name, err := range map[string]error{
				"managed":   tm.classifyCommitError("tx-1", raw),
				"unmanaged": classifyCommitOutcome(raw),
			} {
				if hasStorageUnavailableMarker(err) {
					t.Errorf("%s: an in-doubt commit was advertised as retryable: %v", name, err)
				}
			}
		})
	}
}

// TestClassifyError_ExhaustedResourceIsNamedNotRetryable — the answer is a 500
// with a ticket, so the log line is what tells the operator what to fix.
func TestClassifyError_ExhaustedResourceIsNamedNotRetryable(t *testing.T) {
	for _, tc := range []struct{ code, cause string }{
		{pgerrcode.DiskFull, "disk full"},
		{pgerrcode.OutOfMemory, "out of memory"},
	} {
		t.Run(tc.cause, func(t *testing.T) {
			var err error
			out := captureSlog(t, func() { err = classifyError(&pgconn.PgError{Code: tc.code}) })
			if hasStorageUnavailableMarker(err) || errors.Is(err, spi.ErrConflict) {
				t.Fatalf("advertised as retryable, but it lasts until an operator acts: %v", err)
			}
			if !strings.Contains(out, tc.cause) || !strings.Contains(out, "ERROR") {
				t.Fatalf("no ERROR line names %q: %s", tc.cause, out)
			}
		})
	}
}

// --- live server -----------------------------------------------------------

// TestBegin_NoConnectionSlotLeftIsRetryable — the server refuses the
// connection itself, both for a tenant whose marker key is not cached (the key
// lookup connects first) and for one whose key is.
func TestBegin_NoConnectionSlotLeftIsRetryable(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("key cached %v", cached), func(t *testing.T) {
			migrateSharedSchema(t)
			dsn, refuse := limitedRole(t)
			pool := openCeilingPool(t, ceilingEnv(dsn, nil))
			tm := NewTransactionManager(pool, newTestUUIDGenerator())
			ctx := classifyTestCtx()
			if cached {
				txID, _, err := tm.Begin(ctx)
				if err != nil {
					t.Fatalf("Begin: %v", err)
				}
				if err := tm.Rollback(ctx, txID); err != nil {
					t.Fatalf("Rollback: %v", err)
				}
			}
			refuse()
			pool.Reset()

			_, _, err := tm.Begin(ctx)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.TooManyConnections {
				t.Fatalf("precondition: want 53300 from the server, got %v", err)
			}
			if !hasStorageUnavailableMarker(err) {
				t.Fatalf("not reported storage-unavailable: %v", err)
			}
		})
	}
}

// TestStatement_TerminatedSessionReclaimsTheTransaction — a session the server
// ends under an open transaction: the statement is retryable, and the
// transaction's bookkeeping and pooled connection are released.
func TestStatement_TerminatedSessionReclaimsTheTransaction(t *testing.T) {
	f := newAbortFixture(t, time.Minute)
	ctx := classifyTestCtx()
	txID, txCtx, err := f.tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	// Releases the connection when the test fails: pool.Close waits for it.
	t.Cleanup(func() {
		if tx, ok := f.tm.LookupTx(txID); ok {
			_ = tx.Rollback(ctx)
		}
	})
	var pid int
	if err := f.q.QueryRow(txCtx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("read pid: %v", err)
	}
	// The timeout makes the call return once the backend has gone.
	var gone bool
	if err := f.pool.QueryRow(ctx, `SELECT pg_terminate_backend($1, 10000)`, pid).Scan(&gone); err != nil || !gone {
		t.Fatalf("terminate backend: gone=%v err=%v", gone, err)
	}

	_, err = f.q.Exec(txCtx, `SELECT 1`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.AdminShutdown {
		t.Fatalf("precondition: want the server's 57P01, got %v", err)
	}
	if !hasStorageUnavailableMarker(err) {
		t.Fatalf("not reported storage-unavailable: %v", err)
	}
	if _, ok := f.tm.LookupTx(txID); ok {
		t.Fatal("the dead transaction is still registered")
	}
	// The pool destroys a dead connection in the background.
	deadline := time.Now().Add(30 * time.Second)
	for f.pool.Stat().AcquiredConns() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the dead connection is still checked out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestGetSubmitTime_TerminatedSessionIsNotAMissingTransaction — the lookup
// runs on the pool. Losing its session says nothing about the transaction it
// asks for, and "no such transaction" would be a false answer.
func TestGetSubmitTime_TerminatedSessionIsNotAMissingTransaction(t *testing.T) {
	f := newAbortFixture(t, time.Minute)
	ctx := classifyTestCtx()
	admin, err := pgx.Connect(ctx, testDBURL(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	// pgxpool replaces a dead connection idle for over a second, so a stall
	// between the kill and the lookup costs a retry.
	for range 5 {
		var pid int
		if err := f.pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatalf("read pid: %v", err)
		}
		if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend($1, 10000)`, pid); err != nil {
			t.Fatalf("terminate backend: %v", err)
		}
		_, err = f.tm.GetSubmitTime(ctx, uuid.NewString())
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			continue
		}
		if !hasStorageUnavailableMarker(err) || errors.Is(err, spi.ErrTxNotFound) {
			t.Fatalf("want storage-unavailable without tx-not-found: %v", err)
		}
		return
	}
	t.Fatalf("no lookup met the terminated session; last error: %v", err)
}

// limitedRole creates a login role that may use the migrated schema, and
// returns a DSN for it and a function that makes the server refuse the role's
// every new connection with 53300. The container's own role cannot stand in: it
// is a superuser, which connection limits do not bind.
func limitedRole(t *testing.T) (dsn string, refuse func()) {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, testDBURL(t))
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(admin.Close)
	const role = "classify_limited"
	password := strings.ReplaceAll(uuid.NewString(), "-", "")
	exec := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("prepare role: %v", err)
		}
	}
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD '` + password + `'`)
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, `DROP OWNED BY `+role+`; DROP ROLE `+role); err != nil {
			t.Errorf("drop role: %v", err)
		}
	})
	exec(`GRANT USAGE ON SCHEMA public TO ` + role + `; GRANT ALL ON ALL TABLES IN SCHEMA public TO ` + role + `; GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO ` + role)

	u, err := url.Parse(testDBURL(t))
	if err != nil {
		t.Fatal("parse CYODA_TEST_DB_URL")
	}
	u.User = url.UserPassword(role, password)
	return u.String(), func() { exec(`ALTER ROLE ` + role + ` CONNECTION LIMIT 0`) }
}
