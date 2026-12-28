package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cyoda/cyoda-go/e2e/parity"
	"github.com/cyoda/cyoda-go/e2e/parity/client"
	"github.com/cyoda/cyoda-go/e2e/parity/fixtureutil"
	"github.com/cyoda/cyoda-go/internal/testing/childproc"
)

// The installation without the period table (CYODA_POSTGRES_ENTITY_PERIODS=
// false), on the running binary. Each test uses a database of its own, so the
// shared parity server stays in the default mode.

const envNoPeriods = "CYODA_POSTGRES_ENTITY_PERIODS"

// periodsWorkflowJSON moves a created entity to a second state on "approve", so
// that the states at an instant differ from the current ones.
const periodsWorkflowJSON = `{
	"importMode": "REPLACE",
	"workflows": [{
		"version": "1.1",
		"name": "periods-workflow",
		"initialState": "NONE",
		"active": true,
		"states": {
			"NONE":     {"transitions": [{"name": "create", "next": "CREATED", "manual": false}]},
			"CREATED":  {"transitions": [{"name": "approve", "next": "APPROVED", "manual": true}]},
			"APPROVED": {}
		}
	}]
}`

// hasPeriodTable reports whether the database at dbURL has the period table.
func hasPeriodTable(t *testing.T, dbURL string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.entity_periods') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("look for the period table: %v", err)
	}
	return exists
}

func TestEntityPeriodsFalse_ReadsAtAnInstant(t *testing.T) {
	dbURL := sharedFixture.newDatabase(t)
	stack := sharedFixture.launchOn(t, dbURL, map[string]string{envNoPeriods: "false"})
	if hasPeriodTable(t, dbURL) {
		t.Fatal("the database has the period table: the stack does not run the mode under test")
	}
	c := client.NewClient(stack.BaseURL(), stack.NewTenant(t).Token)

	const model, version = "periods-false", 1
	if err := c.ImportModel(t, model, version, `{"name":"Periods","amount":0}`); err != nil {
		t.Fatalf("ImportModel: %v", err)
	}
	if err := c.LockModel(t, model, version); err != nil {
		t.Fatalf("LockModel: %v", err)
	}
	if err := c.ImportWorkflow(t, model, version, periodsWorkflowJSON); err != nil {
		t.Fatalf("ImportWorkflow: %v", err)
	}
	create := func(amount int) uuid.UUID {
		t.Helper()
		id, err := c.CreateEntity(t, model, version, fmt.Sprintf(`{"name":"Periods","amount":%d}`, amount))
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		return id
	}

	updated := create(1)
	deletedLater := create(2)
	deletedBefore := create(3)
	untouched := create(5)
	if err := c.DeleteEntity(t, deletedBefore); err != nil {
		t.Fatalf("DeleteEntity: %v", err)
	}
	instant := parity.LatestChangeTime(t, c, deletedBefore)
	time.Sleep(2 * time.Millisecond)

	if err := c.UpdateEntity(t, updated, "approve", `{"name":"Periods","amount":10}`); err != nil {
		t.Fatalf("UpdateEntity: %v", err)
	}
	if err := c.DeleteEntity(t, deletedLater); err != nil {
		t.Fatalf("DeleteEntity: %v", err)
	}
	createdLater := create(4)

	type doc struct {
		state  string
		amount float64
	}
	oldDocs := map[string]doc{
		updated.String():      {"CREATED", 1},
		deletedLater.String(): {"CREATED", 2},
		untouched.String():    {"CREATED", 5},
	}
	docs := func(read string, got []client.EntityResult, err error) map[string]doc {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", read, err)
		}
		out := make(map[string]doc, len(got))
		for _, e := range got {
			amount, _ := e.Data["amount"].(float64)
			out[e.Meta.ID] = doc{e.Meta.State, amount}
		}
		if len(out) != len(got) {
			t.Errorf("%s: an entity appears twice among %d results", read, len(got))
		}
		return out
	}
	const all = `{"type":"simple","jsonPath":"$.name","operatorType":"EQUALS","value":"Periods"}`

	listed, err := c.ListEntitiesByModelAt(t, model, version, instant)
	if got := docs("list at the instant", listed, err); !maps.Equal(got, oldDocs) {
		t.Errorf("list at the instant: got %v, want %v", got, oldDocs)
	}
	found, err := c.SyncSearchAt(t, model, version, all, instant)
	if got := docs("search at the instant", found, err); !maps.Equal(got, oldDocs) {
		t.Errorf("search at the instant: got %v, want %v", got, oldDocs)
	}
	count, err := c.ModelCountAt(t, model, version, instant)
	if err != nil {
		t.Fatalf("count at the instant: %v", err)
	}
	if count != 3 {
		t.Errorf("count at the instant: got %d, want 3", count)
	}
	states, err := c.StateCountsAt(t, model, version, instant)
	if err != nil {
		t.Fatalf("statistics by state at the instant: %v", err)
	}
	if want := map[string]int64{"CREATED": 3}; !maps.Equal(states, want) {
		t.Errorf("statistics by state at the instant: got %v, want %v", states, want)
	}
	buckets, err := c.QueryGroupedStats(t, model, version, client.GroupedStatsRequest{
		GroupBy:      []string{"state"},
		Aggregations: []client.AggregationExpr{{Op: "sum", Field: "$.amount", As: "total"}},
		PointInTime:  &instant,
	})
	if err != nil {
		t.Fatalf("grouped statistics at the instant: %v", err)
	}
	if len(buckets) != 1 || len(buckets[0].GroupKey) != 1 || buckets[0].GroupKey[0].Value != "CREATED" ||
		buckets[0].Count != 3 || buckets[0].Aggregations["total"] != float64(8) {
		t.Errorf("grouped statistics at the instant: got %+v, want CREATED: 3, total 8", buckets)
	}

	// The current state differs, so the reads above did not answer from it.
	current, err := c.ListEntitiesByModel(t, model, version)
	wantNow := map[string]doc{
		updated.String():      {"APPROVED", 10},
		untouched.String():    {"CREATED", 5},
		createdLater.String(): {"CREATED", 4},
	}
	if got := docs("current list", current, err); !maps.Equal(got, wantNow) {
		t.Errorf("current list: got %v, want %v", got, wantNow)
	}
}

func TestEntityPeriods_NodeRefusesOtherMode(t *testing.T) {
	bin, err := fixtureutil.BuildCyodaBinary()
	if err != nil {
		t.Fatalf("BuildCyodaBinary: %v", err)
	}
	dbURL := sharedFixture.newDatabase(t)
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatalf("parse connection string: %v", errors.Unwrap(err))
	}
	password, _ := u.User.Password()
	// redact keeps the connection string and the password out of test output.
	redact := func(out []byte) string {
		s := strings.ReplaceAll(string(out), dbURL, "[redacted]")
		if password != "" {
			s = strings.ReplaceAll(s, password, "[redacted]")
		}
		return s
	}

	// run runs the binary to its exit, in an empty directory so that it reads
	// no env file, and returns its combined output and exit code.
	run := func(periods bool, args ...string) (string, int) {
		t.Helper()
		var ports [3]int
		for i := range ports {
			if ports[i], err = fixtureutil.FreePort(); err != nil {
				t.Fatalf("FreePort: %v", err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(fixtureutil.CyodaEnv(ports[0], ports[1], sharedFixture.keySet),
			fmt.Sprintf("CYODA_ADMIN_PORT=%d", ports[2]),
			"CYODA_STORAGE_BACKEND=postgres",
			"CYODA_POSTGRES_URL="+dbURL,
			"CYODA_POSTGRES_AUTO_MIGRATE=true",
			fmt.Sprintf("%s=%t", envNoPeriods, periods))
		out := &fixtureutil.SyncBuffer{}
		cmd.Stdout, cmd.Stderr = out, out
		release, err := childproc.Default().Start(cmd)
		if err != nil {
			t.Fatalf("start cyoda: %v", err)
		}
		defer release()
		err = cmd.Wait()
		text := redact([]byte(out.String()))
		if ctx.Err() != nil {
			t.Fatalf("cyoda %v did not exit: %s", args, text)
		}
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatalf("cyoda %v: %v", args, err)
		}
		return text, cmd.ProcessState.ExitCode()
	}

	if out, code := run(true, "migrate"); code != 0 {
		t.Fatalf("cyoda migrate: exit %d: %s", code, out)
	}
	if !hasPeriodTable(t, dbURL) {
		t.Fatal("cyoda migrate did not create the period table")
	}

	out, code := run(false)
	if code == 0 {
		t.Errorf("a node in the other mode exited 0: %s", out)
	}
	const want = "CYODA_POSTGRES_ENTITY_PERIODS=false, but this database was installed with the period table. " +
		"The mode is fixed at installation: set CYODA_POSTGRES_ENTITY_PERIODS=true on every node."
	if !strings.Contains(out, want) {
		t.Errorf("the output does not carry the message %q: %s", want, out)
	}
}
