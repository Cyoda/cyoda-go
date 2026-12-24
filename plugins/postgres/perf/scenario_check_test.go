//go:build perf

package perf

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestNewTenantRefusesOverlays: an overlay is followed by a database-wide
// ANALYZE, which would sample the new tenant the scenario keeps unsampled.
func TestNewTenantRefusesOverlays(t *testing.T) {
	t.Setenv("CYODA_PERF_OVERLAYS", "candidate.sql")
	t.Setenv("CYODA_PERF_SCENARIO", ScenarioNewTenant)
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "CYODA_PERF_OVERLAYS") {
		t.Errorf("new-tenant with overlays: err %v, want a refusal naming CYODA_PERF_OVERLAYS", err)
	}
	t.Setenv("CYODA_PERF_SCENARIO", ScenarioSingle)
	if _, err := LoadConfig(); err != nil {
		t.Errorf("single with overlays refused: %v", err)
	}
}

// TestResolveArgsSkipsTombstoneTransaction: the version-by-transaction entry
// reads a live entity's version 2 by its transaction; a re-created entity's
// version 2 can be its delete, which would measure a tombstone read.
func TestResolveArgsSkipsTombstoneTransaction(t *testing.T) {
	ctx := context.Background()
	c, _, sdb := sampleDB(t, "cyoda-perf-resolve-args-test", 60)
	m := c.Models[0]
	var live int
	if err := sdb.conn.QueryRow(ctx, `SELECT count(*) FROM entities WHERE tenant_id = $1 AND model_name = $2 AND NOT deleted`,
		genSampleTenant, m.Name).Scan(&live); err != nil {
		t.Fatal(err)
	}
	tx, err := sdb.conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Version 2 of the first candidates, the one picked among them, becomes
	// a delete.
	tag, err := tx.Exec(ctx, `UPDATE entity_versions v SET change_type = 'DELETED', doc = NULL
		 WHERE v.tenant_id = $1 AND v.version = 2 AND v.entity_id IN (
		   SELECT entity_id FROM entities WHERE tenant_id = $1 AND model_name = $2 AND NOT deleted AND version >= 3
		    ORDER BY entity_id COLLATE "C" LIMIT $3)`, genSampleTenant, m.Name, live/10*2+2)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() == 0 {
		t.Fatal("no version 2 turned into a delete")
	}
	a, err := resolveArgs(ctx, sdb.conn, genSampleTenant, m, time.Now(), 2) // realtime: every sample entity was created before now
	if err != nil {
		t.Fatal(err)
	}
	var changeType string
	if err := sdb.conn.QueryRow(ctx, `SELECT change_type FROM entity_versions WHERE tenant_id = $1 AND entity_id = $2 AND transaction_id = $3`,
		genSampleTenant, a.LiveID, a.TxID).Scan(&changeType); err != nil {
		t.Fatal(err)
	}
	if changeType == "DELETED" {
		t.Errorf("picked transaction %s of entity %s is a delete", a.TxID, a.LiveID)
	}
}

// TestSchedulerClaimsAtTheArmInstant: scheduled tasks are armed with due
// times spread around the generation instant; the claim entry asks for the
// tasks due at that instant, so the due share stays as generated however old
// the dataset is. Also: the run counts the other containers running.
func TestSchedulerClaimsAtTheArmInstant(t *testing.T) {
	ctx := context.Background()
	c, pc, sdb := sampleDB(t, "cyoda-perf-sched-instant-test", 20)
	armedAt := time.Now().Add(-10 * 24 * time.Hour).UnixMilli() // realtime: a generation ten days ago
	n, err := armScheduledTasks(ctx, sdb.sess, sdb.conn, genSampleTenant, 0.5, c.Seed, armedAt)
	if err != nil || n == 0 {
		t.Fatalf("armed %d tasks: %v", n, err)
	}
	// Due times lie from a day before the arm instant to thirty days after.
	const day = int64(86_400_000)
	var lo, hi int64
	if err := sdb.conn.QueryRow(ctx, `SELECT min(scheduled_time), max(scheduled_time) FROM scheduled_tasks WHERE tenant_id = $1`,
		genSampleTenant).Scan(&lo, &hi); err != nil {
		t.Fatal(err)
	}
	if lo < armedAt-day || hi > armedAt+30*day {
		t.Errorf("due times [%d, %d] not within a day before and thirty days after the arm instant %d", lo, hi, armedAt)
	}

	a, err := resolveArgs(ctx, sdb.conn, genSampleTenant, c.Models[0], time.Now(), 2) // realtime: every sample entity was created before now
	if err != nil {
		t.Fatal(err)
	}
	a.SchedNowMs = armedAt
	var claim entry
	for _, e := range buildCatalog(func() *session { return sdb.sess }, a) {
		if e.Name == "sched_claim_due" {
			claim = e
		}
	}
	r := &recorder{}
	if err := claim.Run(withRecorder(ctx, r), 0); err != nil {
		t.Fatal(err)
	}
	var sawInstant bool
	for _, s := range r.list() {
		for _, arg := range s.Args {
			if v, ok := arg.(int64); ok && v == armedAt {
				sawInstant = true
			}
		}
	}
	if !sawInstant {
		t.Errorf("no claim statement asked for the tasks due at the arm instant %d", armedAt)
	}

	others, err := otherRunningContainers(ctx, pc.Name)
	if err != nil {
		t.Fatal(err)
	}
	all, err := otherRunningContainers(ctx, "cyoda-perf-no-such-container")
	if err != nil {
		t.Fatal(err)
	}
	if all != others+1 {
		t.Errorf("other running containers: %d excluding the harness's, %d excluding none", others, all)
	}
}

// TestFracIsUniform: the Go side's deterministic uniform spreads scheduled
// due times; a skewed one puts every due time in one narrow band, so none (or
// all) are due at the arm instant.
func TestFracIsUniform(t *testing.T) {
	const n = 20000
	var buckets [10]int
	due := 0
	for i := int64(0); i < n; i++ {
		f := frac(1, i)
		if f < 0 || f >= 1 {
			t.Fatalf("frac(1, %d) = %v outside [0, 1)", i, f)
		}
		buckets[int(f*10)]++
		if f < 1.0/31 {
			due++
		}
	}
	for b, c := range buckets {
		if c < n/10*9/10 || c > n/10*11/10 {
			t.Errorf("bucket %d holds %d of %d draws, want about %d", b, c, n, n/10)
		}
	}
	if share := float64(due) / n; share < 0.025 || share > 0.04 {
		t.Errorf("due share %.3f, want about 1/31", share)
	}
}
