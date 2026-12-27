package postgres_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cyoda/cyoda-go-spi/spitest"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// freshICUDatabase creates a scratch database on the test server whose
// DEFAULT collation is ICU's root ("und") collation rather than the
// server's own default. Under the postgres:18-alpine image this suite and
// CI both run against, the server's own default is unavoidably "C" in
// practice: the image's musl libc carries no real locale data, so every
// libc-provided collation (LC_COLLATE/LOCALE) behaves as "C" regardless of
// what name is requested. ICU is a bundled library, not an OS locale, so
// its root collation is available even on musl — giving this file a
// genuinely non-C collation to test the fix against.
//
// TEMPLATE template0 is required: template1 (and the implicit default
// template) carry the cluster's own locale provider, and CREATE DATABASE
// refuses to switch locale provider against a template that doesn't share
// it.
//
// This deliberately duplicates the shape of migrate_concurrency_test.go's
// freshDatabase rather than reusing it: that helper lives in the internal
// `postgres` test package (unexported, not reachable from this `postgres_test`
// package) and does not parameterise the locale provider — this one only
// ever needs ICU.
func freshICUDatabase(t *testing.T) string {
	t.Helper()
	base := testDBURL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(admin.Close)

	name := "cyoda_icu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	quoted := pgx.Identifier{name}.Sanitize()
	ddl := "CREATE DATABASE " + quoted + " TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER 'icu' ICU_LOCALE 'und'"
	if _, err := admin.Exec(ctx, ddl); err != nil {
		t.Fatalf("create ICU-collated database %s: %v", name, err)
	}
	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer dropCancel()
		if _, err := admin.Exec(dropCtx, "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})

	u, err := url.Parse(base)
	if err != nil {
		// *url.Error renders the raw URL (Op, URL, and Err); a malformed
		// CYODA_TEST_DB_URL could carry an embedded credential, and that
		// string would otherwise land in CI logs verbatim. Unwrap to just
		// the underlying parse error — it names what's wrong without
		// repeating the URL (security review L4).
		t.Fatalf("parse CYODA_TEST_DB_URL: %v", errors.Unwrap(err))
	}
	u.Path = "/" + name
	return u.String()
}

// TestPushdownSoundness_NonCCollation runs the pushdown corpus on a database
// whose default collation does not order text by byte, as the kernel does. A
// text comparison without COLLATE "C" loses rows here and nowhere else in the
// suite.
//
// The self-checks hold the database to that: the two texts differ in the case
// of their last letter only. ICU's root collation sorts the lower case first,
// byte order the upper case ('Z' is 0x5A, 'z' 0x7A).
func TestPushdownSoundness_NonCCollation(t *testing.T) {
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(freshICUDatabase(t))
	if err != nil {
		t.Fatal("parse the ICU database DSN")
	}
	cfg.HealthCheckPeriod = 24 * time.Hour // see newConformancePool
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect to ICU-collated database: %v", err)
	}
	t.Cleanup(pool.Close)

	const upper, lower = "2024-01-15T10:00:00Z", "2024-01-15T10:00:00z"
	var icuLowerFirst, cLowerFirst bool
	if err := pool.QueryRow(ctx, `SELECT $1::text < $2::text, ($1::text COLLATE "C") < ($2::text COLLATE "C")`, lower, upper).
		Scan(&icuLowerFirst, &cLowerFirst); err != nil {
		t.Fatalf("collation self-check query: %v", err)
	}
	if !icuLowerFirst {
		t.Fatalf("the database's default collation sorts %q after %q, as byte order does: this test would prove nothing", lower, upper)
	}
	if cLowerFirst {
		t.Fatalf("COLLATE \"C\" sorts %q before %q, which is not byte order", lower, upper)
	}

	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate ICU-collated database: %v", err)
	}
	factory := postgres.NewStoreFactoryForTest(t, pool)
	factory.InitTransactionManager(newTestUUIDGenerator())
	t.Cleanup(func() {
		postgres.CloseSchedulerPoolsForTest(factory)
		postgres.CloseModelPoolForTest(factory)
	})
	spitest.PushdownSoundness(t, pushdownHarnessOver(factory))
}
