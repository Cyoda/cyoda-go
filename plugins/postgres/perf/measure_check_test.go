//go:build perf

package perf

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestExplainCountsDocumentFetch: a statement that returns stored documents
// is measured with their fetch. EXPLAIN ANALYZE alone discards the result
// rows without detoasting them, so the 2-10 KB TOAST reads would be missing
// from both the time and the buffers.
func TestExplainCountsDocumentFetch(t *testing.T) {
	ctx := context.Background()
	_, pc, _ := sampleDB(t, "cyoda-perf-explain-fetch-test", 20)
	dsn, err := pc.dsn(ctx, ownerRole, shapeDBName)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := openExplainConn(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	pr, _ := explainStatement(ctx, conn, capturedStmt{
		SQL:  `SELECT doc FROM entity_versions WHERE tenant_id = $1 AND doc IS NOT NULL`,
		Args: []any{genSampleTenant}}, nil, "custom", 3)
	if pr.Error != "" || !pr.Analyzed {
		t.Fatalf("explain failed: %+v", pr)
	}
	s := pr.Serialization
	if s == nil {
		t.Fatal("no serialization figures recorded")
	}
	if s.OutputKB <= 0 {
		t.Errorf("serialization output volume %v kB, want > 0", s.OutputKB)
	}
	if s.SharedHit+s.SharedRead == 0 {
		t.Errorf("serialization touched no buffers: the documents' TOAST reads are not counted")
	}
	if s.TimeMs <= 0 {
		t.Errorf("serialization time %v ms, want > 0", s.TimeMs)
	}
	if pr.Runs != 3 {
		t.Errorf("runs %d, want 3", pr.Runs)
	}
	t.Logf("exec median %.3f ms, serialization %.3f ms, %v kB, buffers %d/%d (plan %d/%d)",
		pr.MedianExec, s.TimeMs, s.OutputKB, s.SharedHit, s.SharedRead, pr.SharedHit, pr.SharedRead)
}

// TestWriteReplays: a create is replayed as a create (a fresh entity, its
// own transaction id and claim), and every statement of a write runs after
// the statements its transaction ran before it, so each is measured on the
// rows it met in the call. A replay that cannot run, or that takes an ON
// CONFLICT arm the call did not, is flagged.
func TestWriteReplays(t *testing.T) {
	ctx := context.Background()
	c, pc, sdb := sampleDB(t, "cyoda-perf-write-replay-test", 60)
	dsn, err := pc.dsn(ctx, ownerRole, shapeDBName)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := openExplainConn(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	args, err := resolveArgs(ctx, sdb.conn, genSampleTenant, c.Models[0], time.Now(), callsPerEntry(2)) // realtime: every sample entity was created before now
	if err != nil {
		t.Fatal(err)
	}
	ws := &dsnSessions{dsn: dsn}
	t.Cleanup(ws.close)
	byName := map[string]entry{}
	for _, e := range buildCatalog(func() *session { return ws.cur }, args) {
		byName[e.Name] = e
	}
	rep := 0

	create := measureWarm(ctx, ws, conn, byName["tx_create"], 2, &rep)
	if create.Failed {
		t.Fatalf("tx_create failed: %s", create.MethodError)
	}
	var sawInsert bool
	for _, s := range create.Statements {
		for _, pr := range s.Plans {
			if !pr.Analyzed || pr.ReplayNote != "" || pr.ConflictingTuples > 0 {
				t.Errorf("tx_create #%d %s: analyzed=%v conflicts=%v note=%q error=%q\n%s",
					s.Index, pr.Mode, pr.Analyzed, pr.ConflictingTuples, pr.ReplayNote, pr.Error, s.SQL)
			}
		}
		if strings.HasPrefix(strings.TrimSpace(s.SQL), "INSERT INTO entity_versions") {
			sawInsert = true
		}
	}
	if !sawInsert {
		t.Errorf("tx_create recorded no version insert")
	}

	// A delete's replay meets the entity its call deleted: every plan of it
	// points to the client time.
	del := measureWarm(ctx, ws, conn, byName["tx_delete"], 2, &rep)
	if del.Failed {
		t.Fatalf("tx_delete failed: %s", del.MethodError)
	}
	for _, s := range del.Statements {
		for _, pr := range s.Plans {
			if pr.ReplayNote == "" {
				t.Errorf("tx_delete #%d %s not flagged:\n%s", s.Index, pr.Mode, s.SQL)
			}
		}
	}

	update := measureWarm(ctx, ws, conn, byName["tx_update"], 2, &rep)
	if update.Failed {
		t.Fatalf("tx_update failed: %s", update.MethodError)
	}
	for _, s := range update.Statements {
		sql := strings.TrimSpace(s.SQL)
		pr := s.Plans[0]
		switch {
		case strings.HasPrefix(sql, "INSERT INTO entity_versions"):
			// The version the call inserted is committed: its replay meets
			// the key and is flagged, pointing at the client time.
			if pr.ReplayNote == "" {
				t.Errorf("tx_update version insert replay not flagged: %+v", pr)
			}
		case strings.HasPrefix(sql, "INSERT INTO entities"):
			// The update takes the upsert's ON CONFLICT arm in the call too.
			if pr.ConflictingTuples != 1 || pr.ReplayNote != "" {
				t.Errorf("tx_update upsert: conflicts=%v note=%q, want 1 and no note", pr.ConflictingTuples, pr.ReplayNote)
			}
		case strings.HasPrefix(sql, "INSERT INTO submit_times"):
			// The call inserted its transaction's submit time; the replay
			// meets it and takes the ON CONFLICT arm: flagged.
			if pr.ConflictingTuples != 1 || pr.ReplayNote == "" {
				t.Errorf("tx_update submit time: conflicts=%v note=%q, want 1 and a note", pr.ConflictingTuples, pr.ReplayNote)
			}
		case strings.HasPrefix(sql, "INSERT INTO entity_periods"):
			// Committed by the call too: its replay meets the key.
			if pr.ReplayNote == "" {
				t.Errorf("tx_update period insert replay not flagged: %+v", pr)
			}
		case strings.HasPrefix(sql, "UPDATE entity_versions SET valid_time"):
			// The commit stamp runs after the failed version insert, which
			// is skipped; it still meets the committed version row.
			if !pr.Analyzed || pr.PrefixSkipped != 1 || !strings.Contains(pr.Summary, "rows=1") {
				t.Errorf("tx_update stamp: analyzed=%v skipped=%d plan %s", pr.Analyzed, pr.PrefixSkipped, pr.Summary)
			}
		}
	}
}

// noSessions are the sessions of an entry that uses none.
type noSessions struct{}

func (noSessions) fresh(context.Context, string) error                 { return nil }
func (noSessions) plans(context.Context) (map[string]planCount, error) { return nil, nil }

// previousPlans are dsnSessions that keep the plan counts of the session they
// replaced last.
type previousPlans struct {
	dsnSessions
	previous map[string]planCount
}

func (p *previousPlans) fresh(ctx context.Context, planCacheMode string) error {
	if p.cur != nil {
		var err error
		if p.previous, err = p.plans(ctx); err != nil {
			return err
		}
	}
	return p.dsnSessions.fresh(ctx, planCacheMode)
}

// TestEntriesStartOnTheirOwnConnection: two entries that send the same
// statement are each timed with a connection's first calls and then settled
// ones, whatever ran before them; the first calls run custom plans only, and the
// settled calls' plans are counted.
func TestEntriesStartOnTheirOwnConnection(t *testing.T) {
	ctx := context.Background()
	c, pc, sdb := sampleDB(t, "cyoda-perf-fresh-connection-test", 60)
	dsn, err := pc.dsn(ctx, ownerRole, shapeDBName)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := openExplainConn(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	args, err := resolveArgs(ctx, sdb.conn, genSampleTenant, c.Models[0], time.Now(), 2) // realtime: every sample entity was created before now
	if err != nil {
		t.Fatal(err)
	}
	const reps = 5 // enough calls for a generic plan, were custom plans not forced
	ws := &previousPlans{dsnSessions: dsnSessions{dsn: dsn}}
	defer ws.close()
	rep := 0
	var sql []string
	for _, e := range buildCatalog(func() *session { return ws.cur }, args) {
		if e.Name != "pit_count" && e.Name != "pit_old_count" {
			continue
		}
		res := measureWarm(ctx, ws, conn, e, reps, &rep)
		if res.Failed {
			t.Fatalf("%s failed: %s", e.Name, res.MethodError)
		}
		s := res.Statements[0]
		sql = append(sql, s.SQL)
		if s.Custom+s.Generic != reps {
			t.Errorf("%s: %d custom and %d generic plans counted, want %d in all", e.Name, s.Custom, s.Generic, reps)
		}
		if n := ws.previous[s.SQL]; n.custom != firstUnrecorded+reps || n.generic != 0 {
			t.Errorf("%s: the first calls ran %d custom and %d generic plans, want %d and 0", e.Name, n.custom, n.generic, firstUnrecorded+reps)
		}
		plans, err := ws.plans(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n := plans[s.SQL]; n.custom+n.generic != settlingCalls+reps {
			t.Errorf("%s: its connection ran the statement %d times, want %d", e.Name, n.custom+n.generic, settlingCalls+reps)
		}
		if res.First.Ms <= 0 || res.MethodMs <= 0 {
			t.Errorf("%s: first calls %v ms, settled %v ms", e.Name, res.First.Ms, res.MethodMs)
		}
	}
	if len(sql) != 2 || sql[0] != sql[1] {
		t.Fatalf("the two entries do not send one statement: %q", sql)
	}
}

// TestFailedEntryIsNotMeasured: an entry whose call fails has no medians and
// no statements; its error-path timings would otherwise stand in the report
// as the entry's cost.
func TestFailedEntryIsNotMeasured(t *testing.T) {
	calls := 0
	e := entry{Name: "flaky", Group: "test", Run: func(context.Context, int) error {
		calls++
		if calls == 4 { // one timed repetition fails
			return errors.New("boom")
		}
		return nil
	}}
	rep := 0
	res := measureWarm(context.Background(), noSessions{}, nil, e, 3, &rep)
	if !res.Failed {
		t.Fatal("entry with a failed call not marked failed")
	}
	if res.MethodMs != 0 || res.MethodMinMs != 0 || res.MethodMaxMs != 0 || len(res.Statements) != 0 {
		t.Errorf("failed entry carries timings: %+v", res)
	}
	if !strings.Contains(res.MethodError, "boom") {
		t.Errorf("method error %q does not name the failure", res.MethodError)
	}
	md := markdown(&runResult{Results: []entryResult{res}})
	if !strings.Contains(md, "FAILED") {
		t.Errorf("report does not mark the entry failed:\n%s", md)
	}
}

// TestEveryReadEntryRuns: every read entry of the catalog runs on a sample
// dataset without an error. An entry whose call fails is marked FAILED in a
// real run, which is found only after the dataset has been generated; this
// finds it on a sample of a few seconds.
func TestEveryReadEntryRuns(t *testing.T) {
	ctx := context.Background()
	c, _, sdb := sampleDB(t, "cyoda-perf-read-entries-test", 60)
	args, err := resolveArgs(ctx, sdb.conn, genSampleTenant, c.Models[0], time.Now(), 2) // realtime: every sample entity was created before now
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range buildCatalog(func() *session { return sdb.sess }, args) {
		if e.Write {
			continue
		}
		if err := e.Run(ctx, 0); err != nil {
			t.Errorf("%s: %v", e.Name, err)
		}
	}
}
