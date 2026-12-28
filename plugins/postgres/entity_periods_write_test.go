package postgres_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// Every commit writes the period rows of the versions it replaces, or fails.
// TestPITReads_MatchHistory compares the table with a random history.

// periodsFixture writes entities of one model and reads their period rows.
type periodsFixture struct {
	t     *testing.T
	ctx   context.Context
	f     *postgres.StoreFactory
	pool  *pgxpool.Pool
	model spi.ModelRef
}

func newPeriodsFixture(t *testing.T, migrate func(*pgxpool.Pool) error) periodsFixture {
	t.Helper()
	return newPeriodsFixtureOn(t, newCTPool(t, freshCTDatabase(t), 10, nil), migrate)
}

func newPeriodsFixtureOn(t *testing.T, pool *pgxpool.Pool, migrate func(*pgxpool.Pool) error) periodsFixture {
	t.Helper()
	if err := migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	f := postgres.NewStoreFactoryForTest(t, pool)
	f.InitTransactionManager(newTestUUIDGenerator())
	t.Cleanup(func() { postgres.CloseModelPoolForTest(f) })
	ctx := ctxWithTenant("periods-tenant")
	lockModels(t, f, ctx, orderModel)
	return periodsFixture{t: t, ctx: ctx, f: f, pool: pool, model: orderModel}
}

func (p periodsFixture) store() spi.EntityStore {
	p.t.Helper()
	s, err := p.f.EntityStore(p.ctx)
	if err != nil {
		p.t.Fatalf("EntityStore: %v", err)
	}
	return s
}

func (p periodsFixture) save(ctx context.Context, id string) error {
	_, err := p.store().Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: p.model, State: "NEW"}, Data: []byte(`{"n":1}`)})
	return err
}

// write runs fn in a transaction, or outside one, and returns the error of the
// commit. Within a transaction an error of fn itself ends the test.
func (p periodsFixture) write(inTx bool, fn func(ctx context.Context) error) error {
	p.t.Helper()
	if !inTx {
		return fn(p.ctx)
	}
	tm, err := p.f.TransactionManager(p.ctx)
	if err != nil {
		p.t.Fatalf("TransactionManager: %v", err)
	}
	txID, ctx, err := tm.Begin(p.ctx)
	if err != nil {
		p.t.Fatalf("Begin: %v", err)
	}
	if err := fn(ctx); err != nil {
		_ = tm.Rollback(ctx, txID)
		p.t.Fatalf("write in the transaction: %v", err)
	}
	return tm.Commit(ctx, txID)
}

func (p periodsFixture) mustWrite(inTx bool, fn func(ctx context.Context) error) {
	p.t.Helper()
	if err := p.write(inTx, fn); err != nil {
		p.t.Fatalf("write: %v", err)
	}
}

// backend returns the server process of the pool's connection. It names the
// connection when the pool holds one.
func (p periodsFixture) backend() (pid int) {
	p.t.Helper()
	if err := p.pool.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		p.t.Fatalf("read the backend: %v", err)
	}
	return pid
}

// wantPeriods checks which versions have a period row.
func (p periodsFixture) wantPeriods(want ...string) {
	p.t.Helper()
	rows, err := p.pool.Query(context.Background(),
		`SELECT entity_id || ' v' || version FROM entity_periods ORDER BY entity_id, version`)
	if err != nil {
		p.t.Fatalf("read periods: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		p.t.Fatalf("read periods: %v", err)
	}
	if !slices.Equal(got, want) {
		p.t.Errorf("periods %v, want %v", got, want)
	}
}

func TestPeriods_SavepointRollback(t *testing.T) {
	p := newPeriodsFixture(t, postgres.Migrate)
	saveBoth := func(ctx context.Context) error { return errors.Join(p.save(ctx, "a"), p.save(ctx, "b")) }
	p.mustWrite(true, saveBoth)
	tm, err := p.f.TransactionManager(p.ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	p.mustWrite(true, func(ctx context.Context) error {
		txID := spi.GetTransaction(ctx).ID
		sp, err := tm.Savepoint(ctx, txID)
		if err != nil {
			return err
		}
		if err := saveBoth(ctx); err != nil {
			return err
		}
		if err := tm.RollbackToSavepoint(ctx, txID, sp); err != nil {
			return err
		}
		return p.save(ctx, "b")
	})
	p.wantPeriods("b v1")
}

// A version whose predecessor is missing, or is dated after it, has no valid
// period row to write: the commit fails as the period insert's error, not as a
// conflict to retry, and its connection returns to the pool, which holds one.
func TestPeriods_CommitRefused(t *testing.T) {
	p := newPeriodsFixtureOn(t, newCTPool(t, freshCTDatabase(t), 1, nil), postgres.Migrate)
	for damage, sql := range map[string]string{
		"predecessor missing":       `DELETE FROM entity_versions WHERE entity_id = $1 AND version = 1`,
		"predecessor in the future": `UPDATE entity_versions SET valid_time = '2100-01-01Z' WHERE entity_id = $1 AND version = 1`,
	} {
		for where, inTx := range map[string]bool{"in a transaction": true, "outside a transaction": false} {
			t.Run(damage+" "+where, func(t *testing.T) {
				p := p
				p.t = t
				id := damage + " " + where
				save := func(ctx context.Context) error { return p.save(ctx, id) }
				p.mustWrite(inTx, save)
				if tag, err := p.pool.Exec(context.Background(), sql, id); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("damage the history: %v, %v", tag, err)
				}
				backend := p.backend()
				err := p.write(inTx, save)
				if !errors.Is(err, spi.ErrStoreRejected) || !strings.Contains(err.Error(), "insert entity periods: ") {
					t.Errorf("error = %v, want the period insert's, an spi.ErrStoreRejected", err)
				}
				if p.backend() != backend {
					t.Error("the refused commit's connection was not returned to the pool")
				}
				if errors.Is(err, spi.ErrConflict) {
					t.Errorf("error %v is a conflict", err)
				}
				e, err := p.store().Get(p.ctx, id)
				if err != nil {
					t.Fatalf("Get: %v", err)
				}
				if e.Meta.Version != 1 {
					t.Errorf("the entity is at version %d, want 1", e.Meta.Version)
				}
				p.wantPeriods()
			})
		}
	}
	t.Run("the table refuses an empty period", func(t *testing.T) {
		_, err := p.pool.Exec(context.Background(),
			`INSERT INTO entity_periods (entity_id, tenant_id, version, model_name, model_version, state, model_key, period)
			 VALUES ('e', 't', 1, 'm', '1', 'NEW', 1, tstzrange('2026-01-01Z', '2026-01-01Z', '[)'))`)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.CheckViolation {
			t.Errorf("error = %v, want a check violation", err)
		}
	})
}

// The last statement of the commit phase fails, when it runs or when a
// connection that has not prepared it yet does: the error names that statement.
func TestCommit_LaterStatementFails(t *testing.T) {
	for name, tc := range map[string]struct{ sql, code string }{
		"when it runs":        {`ALTER TABLE submit_times ADD CHECK (false) NOT VALID`, pgerrcode.CheckViolation},
		"when it is prepared": {`ALTER TABLE submit_times RENAME TO submit_times_gone`, pgerrcode.UndefinedTable},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPeriodsFixture(t, postgres.Migrate)
			if _, err := p.pool.Exec(context.Background(), tc.sql); err != nil {
				t.Fatalf("break submit_times: %v", err)
			}
			err := p.write(true, func(ctx context.Context) error { return p.save(ctx, "e") })
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.code || !errors.Is(err, spi.ErrStoreRejected) {
				t.Errorf("error = %v, want an spi.ErrStoreRejected with SQLSTATE %s", err, tc.code)
			}
			if err == nil || !strings.Contains(err.Error(), "instant: "+spi.ErrStoreRejected.Error()+": record submit time: ERROR") {
				t.Errorf("error = %v, want the submit time's", err)
			}
			if _, err := p.store().Get(p.ctx, "e"); !errors.Is(err, spi.ErrNotFound) {
				t.Errorf("Get after the refused commit: %v, want spi.ErrNotFound", err)
			}
		})
	}
}

// A commit cancelled while the server runs one of the statements after the
// stamp stores nothing, also when the server then finishes those statements,
// and the pool replaces the connection, the only one it holds.
func TestCommit_CancelledAmongItsStatements(t *testing.T) {
	for name, inTx := range map[string]bool{"in a transaction": true, "outside a transaction": false} {
		t.Run(name, func(t *testing.T) {
			bg := context.Background()
			dsn := freshCTDatabase(t)
			p := newPeriodsFixtureOn(t, newCTPool(t, dsn, 1, nil), postgres.Migrate)
			save := func(ctx context.Context) error { return p.save(ctx, "e") }
			p.mustWrite(inTx, save)

			// The period insert waits for the gate to open.
			admin := newCTPool(t, dsn, 2, nil)
			if _, err := admin.Exec(bg, `
				CREATE SEQUENCE gate MINVALUE 0 START 0;
				CREATE FUNCTION gate_wait() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
				  WHILE (SELECT last_value FROM gate) = 0 LOOP PERFORM pg_sleep(0.01); END LOOP;
				  RETURN NULL;
				END $$;
				CREATE TRIGGER gate_wait AFTER INSERT ON entity_periods EXECUTE FUNCTION gate_wait()`); err != nil {
				t.Fatalf("install the gate: %v", err)
			}
			open := func() {
				if _, err := admin.Exec(bg, `SELECT setval('gate', 1)`); err != nil {
					t.Errorf("open the gate: %v", err)
				}
			}
			t.Cleanup(open)

			writer := p
			var cancel context.CancelFunc
			writer.ctx, cancel = context.WithCancel(p.ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- writer.write(inTx, save) }()
			const waiting = `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event = 'PgSleep' AND query LIKE 'INSERT INTO entity_periods%')`
			awaitTrue(t, admin, waiting)
			cancel()
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want a context.Canceled", err)
			}
			if errors.Is(err, spi.ErrConflict) || errors.Is(err, spi.ErrStoreRejected) {
				t.Errorf("error %v is a conflict or a rejection", err)
			}

			// The server runs the rest once the gate opens, then finds the
			// client gone.
			open()
			awaitTrue(t, admin, `SELECT NOT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND xact_start IS NOT NULL AND pid <> pg_backend_pid()
				  AND backend_type = 'client backend')`)
			var versions int
			if err := admin.QueryRow(bg, `SELECT count(*) FROM entity_versions`).Scan(&versions); err != nil {
				t.Fatalf("count versions: %v", err)
			}
			e, err := p.store().Get(p.ctx, "e")
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if versions != 1 || e.Meta.Version != 1 {
				t.Errorf("%d versions, the entity at version %d, want 1 and 1", versions, e.Meta.Version)
			}
			p.wantPeriods()
			p.mustWrite(inTx, save)
			p.wantPeriods("e v1")
		})
	}
}

// awaitTrue polls query, which returns one boolean, until it is true.
func awaitTrue(t *testing.T, pool *pgxpool.Pool, query string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var ok bool
		if err := pool.QueryRow(context.Background(), query).Scan(&ok); err != nil {
			t.Fatalf("poll: %v", err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still false after 30 s: %s", query)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPeriods_WithoutModeWritesNothing(t *testing.T) {
	p := newPeriodsFixture(t, postgres.MigrateWithoutPeriodsForTest)
	for _, inTx := range []bool{true, false} {
		for range 2 {
			p.mustWrite(inTx, func(ctx context.Context) error { return p.save(ctx, "e") })
		}
	}
	if objects, _ := m29Objects(t, p.pool); len(objects) != 0 {
		t.Errorf("the database has %v, want nothing", objects)
	}
}

func TestPeriods_CompareAndSave(t *testing.T) {
	p := newPeriodsFixture(t, postgres.Migrate)
	p.mustWrite(true, func(ctx context.Context) error { return p.save(ctx, "e") })
	e, err := p.store().Get(p.ctx, "e")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if _, err := p.store().CompareAndSave(p.ctx, e, e.Meta.TransactionID); err != nil {
		t.Fatalf("CompareAndSave: %v", err)
	}
	p.wantPeriods("e v1")
}
