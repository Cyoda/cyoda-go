//go:build perf

// Package perf is a manual performance harness for the PostgreSQL plugin. It
// is never part of an automated build, test or CI run: every file carries the
// perf build tag. See README.md.
package perf

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// explicitCountGiven reports whether the test binary's arguments carry
// -test.count. go test passes it only when -count was given, and a run with an
// explicit count is never replayed from the test cache.
func explicitCountGiven(args []string) bool {
	for _, a := range args[1:] {
		a = strings.TrimLeft(a, "-")
		if a == "test.count" || strings.HasPrefix(a, "test.count=") {
			return true
		}
	}
	return false
}

// requireExplicitCount fails a measuring or generating run that go test could
// replay from its cache: the cached result would report an earlier run as if
// this one had measured.
func requireExplicitCount(t *testing.T) {
	t.Helper()
	if !explicitCountGiven(os.Args) {
		t.Fatal("run the harness with -count=1: without it go test may replay a cached result of an earlier run instead of measuring")
	}
}

// TestPerf is the harness: it prepares (or reuses) the dataset of the
// configured scenario and tier, then measures the catalog on every layout and
// writes results.json, report.md and summary.md. Run by hand with
// scripts/perf.sh, or from plugins/postgres/perf:
//
//	go test -tags perf -run '^TestPerf$' -count=1 -timeout 0 -v .
func TestPerf(t *testing.T) {
	requireExplicitCount(t)
	ctx := context.Background()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC() // realtime: run identification
	runID := started.Format("20060102T150405Z") + "-" + c.Scenario + "-" + strings.ToLower(c.Tier)
	dir := filepath.Join(c.OutDir, runID)
	if c.Action == "run" {
		// Taken now, so a run whose id is in use fails before any work.
		if err := createRunDir(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(dir) }) // only an empty one: a run that wrote no results
	}
	pc, err := ensureContainer(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if c.Action == "drop" {
		if err := pc.drop(ctx); err != nil {
			t.Fatal(err)
		}
		t.Logf("dropped container %s and volume %s", pc.Name, pc.Volume)
		return
	}
	if dropAtEnd(c, pc.Created) {
		t.Cleanup(func() {
			if err := pc.drop(context.Background()); err != nil {
				t.Errorf("drop container %s: %v", pc.Name, err)
				return
			}
			t.Logf("dropped container %s and volume %s (CYODA_PERF_KEEP=1 keeps them)", pc.Name, pc.Volume)
		})
	}

	if !pc.Created && !c.Keep && c.Action == "run" {
		t.Logf("container %s was there before this run: it is kept (CYODA_PERF_ACTION=drop removes it)", pc.Name)
	}

	info, err := prepareDataset(ctx, pc, c, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if c.Action == "generate" {
		t.Logf("dataset ready in container %s; it is kept", pc.Name)
		return
	}

	r := &runResult{RunID: runID, StartedAt: started, Scenario: c.Scenario, Tier: c.Tier, Container: pc.Name,
		Reps: c.Reps, Dataset: info, Build: readBuild(ctx, ".")}
	// Other work on the machine competes with the measurement; how much is
	// recorded, not judged.
	if r.OtherContainers, err = otherRunningContainers(ctx, pc.Name); err != nil {
		t.Fatal(err)
	}
	switch {
	case !c.Cold:
		r.ColdMode = "not measured (CYODA_PERF_COLD=0)"
	case c.DropCaches:
		r.ColdMode = "container restart (shared_buffers empty) and the Docker VM's page cache dropped"
	default:
		r.ColdMode = "container restart: shared_buffers empty, the Docker VM's page cache NOT evicted (CYODA_PERF_DROP_CACHES=1 evicts it)"
	}

	owner, err := ownerConn(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close(context.Background()) }()
	if r.Settings, err = readSettings(ctx, owner); err != nil {
		t.Fatal(err)
	}

	asAt := time.UnixMicro(info.T0us + (info.T1us-info.T0us)*6/10).UTC()
	if c.Scenario == ScenarioNewTenant {
		nt, newAsAt, cleanup, err := loadNewTenant(ctx, pc, owner, c, info.ArmedAtMs, t.Logf)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			t.Fatal(err)
		}
		r.NewTenant, asAt = nt, newAsAt
		r.Notes = append(r.Notes, fmt.Sprintf("The new tenant %s was loaded with autovacuum disabled on %s "+
			"(and their TOAST tables) and was not analysed: the planner's statistics have not sampled it. "+
			"Its rows are deleted and autovacuum is reset when the run ends.", newTenantID, strings.Join(newTenantTables(c), ", ")))
	}

	layouts := []layoutInfo{{Name: "current"}}
	for _, o := range c.Overlays {
		li := layoutInfo{Name: strings.TrimSuffix(filepath.Base(o), ".sql"), Overlay: o}
		if down := strings.TrimSuffix(o, ".sql") + ".down.sql"; fileExists(down) {
			li.Down = down
		} else {
			r.Notes = append(r.Notes, fmt.Sprintf("Overlay %s has no %s: it stays applied for the layouts after it and in a kept dataset.",
				o, filepath.Base(strings.TrimSuffix(o, ".sql")+".down.sql")))
		}
		layouts = append(layouts, li)
	}

	rep := 0
	for li := range layouts {
		l := &layouts[li]
		if l.Overlay != "" {
			start := time.Now() // realtime: overlay apply duration
			if err := applySQLFile(ctx, owner, l.Overlay); err != nil {
				t.Fatalf("apply overlay %s: %v", l.Overlay, err)
			}
			if _, err := owner.Exec(ctx, "ANALYZE"); err != nil {
				t.Fatal(err)
			}
			if err := pc.checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
			l.ApplySec = time.Since(start).Seconds() // realtime: overlay apply duration
			t.Logf("layout %s: overlay applied in %.1fs", l.Name, l.ApplySec)
		}
		for _, mt := range c.MeasuredTenants() {
			results, err := measureTenant(ctx, pc, &owner, c, mt, asAt, info.ArmedAtMs, l.Name, &rep, t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			r.Results = append(r.Results, results...)
		}
		if l.Down != "" {
			if err := applySQLFile(ctx, owner, l.Down); err != nil {
				t.Fatalf("revert overlay %s: %v", l.Overlay, err)
			}
			if _, err := owner.Exec(ctx, "ANALYZE"); err != nil {
				t.Fatal(err)
			}
			if err := pc.checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.Layouts = layouts
	r.FinishedAt = time.Now().UTC() // realtime: run identification
	if err := writeResults(dir, r); err != nil {
		t.Fatal(err)
	}
	t.Logf("results: %s", filepath.Join(dir, "results.json"))
	t.Logf("report:  %s", filepath.Join(dir, "report.md"))
	t.Logf("summary: %s", filepath.Join(dir, "summary.md"))
	// A failed entry is in the report, marked, without timings; the run is
	// not a pass.
	for _, e := range r.Results {
		if e.Failed {
			t.Errorf("%s/%s %s failed: %s", e.Layout, e.TenantRole, e.Entry, e.MethodError)
		}
	}
}

// measureTenant runs the catalog against one tenant: every entry warm, then
// (CYODA_PERF_COLD) every entry's statements again after a restart each.
// owner is reopened after restarts.
func measureTenant(ctx context.Context, pc *pgContainer, owner **pgx.Conn, c Config, mt measuredTenant,
	asAt time.Time, schedNowMs int64, layout string, rep *int, log logf) ([]entryResult, error) {
	args, err := resolveArgs(ctx, *owner, mt.ID, c.Models[0], asAt, callsPerEntry(c.Reps))
	if err != nil {
		return nil, err
	}
	args.SchedNowMs = schedNowMs
	log("%s/%s point-in-time instants: %s, old %s, recent %s", layout, mt.Role, asAt.Format(time.RFC3339),
		args.OldAt.UTC().Format(time.RFC3339), args.RecentAt.UTC().Format(time.RFC3339))
	dsn, err := pc.dsn(ctx, ownerRole, dbName)
	if err != nil {
		return nil, err
	}
	ws := &dsnSessions{dsn: dsn}
	defer ws.close()
	explainConn, err := openExplainConn(ctx, dsn)
	if err != nil {
		return nil, err
	}
	entries := buildCatalog(func() *session { return ws.cur }, args)
	var results []entryResult
	for _, e := range entries {
		res := measureWarm(ctx, ws, explainConn, e, c.Reps, rep)
		res.Layout, res.Scenario, res.TenantRole, res.Tenant = layout, c.Scenario, mt.Role, mt.ID
		log("%s/%s %-34s first %9.2f ms, settled %9.2f ms %s (%d statements)%s", layout, mt.Role, e.Name,
			res.First.Ms, res.MethodMs, res.planKind(), len(res.Statements),
			errSuffix(res.MethodError))
		results = append(results, res)
	}
	ws.close()
	ws.cur = nil
	_ = explainConn.Close(context.Background())
	if !c.Cold {
		return results, nil
	}
	_ = (*owner).Close(context.Background())
	for i := range results {
		if results[i].Failed {
			continue // nothing to measure
		}
		if err := pc.restart(ctx, c.DropCaches); err != nil {
			return nil, fmt.Errorf("restart for cold measurement: %w", err)
		}
		if dsn, err = pc.dsn(ctx, ownerRole, dbName); err != nil {
			return nil, err
		}
		conn, err := openExplainConn(ctx, dsn)
		if err != nil {
			return nil, err
		}
		measureCold(ctx, conn, &results[i])
		_ = conn.Close(context.Background())
		var coldSum float64
		for _, s := range results[i].Statements {
			if s.Cold != nil {
				coldSum += s.Cold.MedianExec
			}
		}
		log("%s/%s %-34s cold %9.2f ms (sum of statement executions)", layout, mt.Role, results[i].Entry, coldSum)
	}
	if *owner, err = ownerConn(ctx, pc); err != nil {
		return nil, err
	}
	return results, nil
}

func errSuffix(s string) string {
	if s == "" {
		return ""
	}
	return "  error: " + trunc(s, 100)
}

func ownerConn(ctx context.Context, pc *pgContainer) (*pgx.Conn, error) {
	dsn, err := pc.dsn(ctx, ownerRole, dbName)
	if err != nil {
		return nil, err
	}
	return connect(ctx, dsn)
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func applySQLFile(ctx context.Context, conn *pgx.Conn, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	_, err = conn.Exec(ctx, string(b))
	return err
}

// readSettings records the server version and the settings that shape plans.
func readSettings(ctx context.Context, conn *pgx.Conn) (map[string]string, error) {
	out := map[string]string{}
	var v string
	if err := conn.QueryRow(ctx, `SHOW server_version`).Scan(&v); err != nil {
		return nil, err
	}
	out["server_version"] = v
	rows, err := conn.Query(ctx, `SELECT name, current_setting(name) FROM pg_settings WHERE name IN (
		'shared_buffers', 'effective_cache_size', 'work_mem', 'random_page_cost', 'seq_page_cost', 'jit',
		'max_parallel_workers_per_gather', 'default_statistics_target', 'autovacuum', 'default_toast_compression',
		'plan_cache_mode', 'effective_io_concurrency', 'io_method')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, s string
		if err := rows.Scan(&k, &s); err != nil {
			return nil, err
		}
		out[k] = s
	}
	return out, rows.Err()
}

// newTenantTables are the tables whose statistics must not sample the new
// tenant.
func newTenantTables(c Config) []string {
	tables := []string{"entities", "entity_versions", "unique_claims", "scheduled_tasks"}
	if c.EntityPeriods {
		tables = append(tables, "entity_periods")
	}
	return tables
}

// loadNewTenant loads the new-tenant scenario's tenant into the single-tenant
// dataset with autovacuum off on the tenant tables and no ANALYZE, so the
// planner's statistics have not sampled it. Its history covers the last week.
// The returned cleanup deletes the tenant and resets autovacuum.
func loadNewTenant(ctx context.Context, pc *pgContainer, owner *pgx.Conn, c Config, armedAtMs int64, log logf) (map[string]any, time.Time, func(), error) {
	n := max(1, int(float64(c.Entities)*c.NewTenantShare))
	cleanup := func() {
		cctx := context.Background()
		conn, err := ownerConn(cctx, pc)
		if err != nil {
			log("new tenant cleanup: %v", err)
			return
		}
		defer func() { _ = conn.Close(cctx) }()
		tables := []string{"search_job_results", "search_jobs", "scheduled_tasks", "unique_claims",
			"entity_versions", "entities", "models", "submit_times"}
		if c.EntityPeriods {
			tables = append(tables, "entity_periods")
		}
		for _, t := range tables {
			if _, err := conn.Exec(cctx, "DELETE FROM "+t+" WHERE tenant_id = $1", newTenantID); err != nil {
				log("new tenant cleanup of %s: %v", t, err)
			}
		}
		for _, t := range newTenantTables(c) {
			if _, err := conn.Exec(cctx, "ALTER TABLE "+t+" RESET (autovacuum_enabled, toast.autovacuum_enabled)"); err != nil {
				log("reset autovacuum on %s: %v", t, err)
			}
		}
		log("new tenant %s deleted and autovacuum reset", newTenantID)
	}
	var exists bool
	if err := owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM entities WHERE tenant_id = $1)`, newTenantID).Scan(&exists); err != nil {
		return nil, time.Time{}, nil, err
	}
	if exists {
		return nil, time.Time{}, nil, fmt.Errorf("tenant %s already exists in %s (an earlier run stopped before its cleanup); drop the dataset", newTenantID, pc.Name)
	}
	for _, t := range newTenantTables(c) {
		if _, err := owner.Exec(ctx, "ALTER TABLE "+t+" SET (autovacuum_enabled = false, toast.autovacuum_enabled = false)"); err != nil {
			return nil, time.Time{}, cleanup, err
		}
	}
	dsn, err := pc.dsn(ctx, ownerRole, dbName)
	if err != nil {
		return nil, time.Time{}, cleanup, err
	}
	sess, err := openSession(ctx, dsn, 16)
	if err != nil {
		return nil, time.Time{}, cleanup, err
	}
	defer sess.close()
	end := time.Now().Add(-time.Hour) // realtime: the new tenant's history ends an hour before the run
	p := paramsFrom(c, end)
	p.T0us = end.AddDate(0, 0, -7).UnixMicro()
	start := time.Now() // realtime: load duration
	if err := saveModels(ctx, sess, newTenantID, c.Models); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	if err := planTenant(ctx, owner, newTenantID, structSeed(c.Seed, newTenantID), c.Models, n, p); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	if err := loadFromPlan(ctx, owner, []string{newTenantID}, log); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	if err := requireHistory(ctx, owner, []string{newTenantID}, log); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	if err := loadClaims(ctx, owner, newTenantID, c.Models); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	if _, err := owner.Exec(ctx, `TRUNCATE perf_harness.plan_rows`); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	// Armed at the dataset's arm instant, so the claim's due share is the
	// same for both tenants.
	armed, err := armScheduledTasks(ctx, sess, owner, newTenantID, c.SchedRate, c.Seed, armedAtMs)
	if err != nil {
		return nil, time.Time{}, cleanup, err
	}
	if _, err := createSearchJobs(ctx, sess, owner, newTenantID, c.Models[0].Name, c.SearchJobs, 10000); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	if err := pc.checkpoint(ctx); err != nil {
		return nil, time.Time{}, cleanup, err
	}
	var modSinceAnalyze int64
	_ = owner.QueryRow(ctx, `SELECT n_mod_since_analyze FROM pg_stat_user_tables WHERE relname = 'entities'`).Scan(&modSinceAnalyze)
	info := map[string]any{"tenant": newTenantID, "entitiesPerModel": n, "scheduledTasks": armed,
		"loadSeconds":             time.Since(start).Seconds(), // realtime: load duration
		"entitiesModSinceAnalyze": modSinceAnalyze}
	log("new tenant %s loaded: %d entities per model, entities.n_mod_since_analyze=%d", newTenantID, n, modSinceAnalyze)
	asAt := time.UnixMicro(p.T0us + (p.T1us-p.T0us)*6/10).UTC()
	return info, asAt, cleanup, nil
}
