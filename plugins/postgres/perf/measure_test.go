//go:build perf

package perf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// planResult is one statement explained in one plan mode.
type planResult struct {
	Mode        string   `json:"mode"`     // custom | generic
	Analyzed    bool     `json:"analyzed"` // false: EXPLAIN without ANALYZE (the replay failed)
	Runs        int      `json:"runs"`
	MedianExec  float64  `json:"medianExecMs"`
	MedianPlan  float64  `json:"medianPlanMs"`
	SharedHit   int64    `json:"sharedHitBlocks"`
	SharedRead  int64    `json:"sharedReadBlocks"`
	Rows        float64  `json:"rows"`
	Summary     string   `json:"summary"`
	IndexesUsed []string `json:"indexesUsed,omitempty"`
	SeqScans    []string `json:"seqScans,omitempty"`
	Plan        any      `json:"plan,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// stmtResult is one statement a catalog entry issued.
type stmtResult struct {
	Index        int          `json:"index"`
	SQL          string       `json:"sql"`
	ArgTypes     []string     `json:"argTypes,omitempty"`
	Calls        int          `json:"callsPerRun"`
	ClientMedian float64      `json:"clientMedianMs"` // pgx-measured, warm, over the method repetitions
	Plans        []planResult `json:"plans"`
	Cold         *planResult  `json:"cold,omitempty"`
}

// entryResult is one catalog entry on one layout and tenant.
type entryResult struct {
	Layout      string       `json:"layout"`
	Scenario    string       `json:"scenario"`
	TenantRole  string       `json:"tenantRole"`
	Tenant      string       `json:"tenant"`
	Entry       string       `json:"entry"`
	Group       string       `json:"group"`
	Write       bool         `json:"write"`
	MethodRuns  int          `json:"methodRuns"`
	MethodMs    float64      `json:"methodMedianMs"` // wall time of the whole method call, warm
	MethodMinMs float64      `json:"methodMinMs"`
	MethodMaxMs float64      `json:"methodMaxMs"`
	MethodError string       `json:"methodError,omitempty"`
	Statements  []stmtResult `json:"statements"`

	captured []capturedStmt // the first warm call's statements, for the cold phase
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// measureWarm runs the entry: one priming call (it fills the factory's
// one-time caches, such as the tenant's marker key, and is not recorded), one
// recorded warm-up call (whose statements become the entry's statement list),
// then reps timed calls, then every statement explained in custom and generic
// plan mode, reps times each.
func measureWarm(ctx context.Context, sess *session, explainConn *pgx.Conn, e entry, reps int, rep *int) entryResult {
	res := entryResult{Entry: e.Name, Group: e.Group, Write: e.Write}
	_ = e.Run(ctx, *rep)
	*rep++
	warm := &recorder{}
	if err := e.Run(withRecorder(ctx, warm), *rep); err != nil {
		res.MethodError = err.Error()
	}
	*rep++
	res.captured = workStatements(warm.list())

	var wall []float64
	perStmt := map[string][]float64{}
	for i := 0; i < reps; i++ {
		r := &recorder{}
		start := time.Now() // realtime: method duration measurement
		err := e.Run(withRecorder(ctx, r), *rep)
		d := time.Since(start) // realtime: method duration measurement
		*rep++
		if err != nil && res.MethodError == "" {
			res.MethodError = err.Error()
		}
		wall = append(wall, ms(d))
		sums := map[string]time.Duration{}
		for _, s := range r.list() {
			sums[s.SQL] += s.Dur
		}
		for sql, d := range sums {
			perStmt[sql] = append(perStmt[sql], ms(d))
		}
	}
	res.MethodRuns = reps
	res.MethodMs = median(wall)
	res.MethodMinMs, res.MethodMaxMs = slices.Min(wall), slices.Max(wall)

	calls := map[string]int{}
	for _, s := range warm.list() {
		calls[s.SQL]++
	}
	for i, s := range res.captured {
		sr := stmtResult{Index: i + 1, SQL: s.SQL, Calls: calls[s.SQL], ClientMedian: median(perStmt[s.SQL])}
		for _, mode := range []string{"custom", "generic"} {
			pr, types := explainStatement(ctx, explainConn, s.SQL, s.Args, mode, reps)
			sr.ArgTypes = types
			sr.Plans = append(sr.Plans, pr)
		}
		res.Statements = append(res.Statements, sr)
	}
	return res
}

// workStatements returns the distinct statements that do work, in first-seen
// order, with the arguments of their first call.
func workStatements(all []capturedStmt) []capturedStmt {
	seen := map[string]bool{}
	var out []capturedStmt
	for _, s := range all {
		if isControlStmt(s.SQL) || seen[s.SQL] {
			continue
		}
		seen[s.SQL] = true
		out = append(out, s)
	}
	return out
}

// explainOut is one element of EXPLAIN (FORMAT JSON)'s result.
type explainOut struct {
	Plan          map[string]any `json:"Plan"`
	PlanningTime  float64        `json:"Planning Time"`
	ExecutionTime float64        `json:"Execution Time"`
}

// explainStatement prepares sql under a fixed name, forces the plan mode and
// runs EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE with the captured
// arguments as typed literals, reps times, each inside a savepoint that is
// rolled back, so a write leaves nothing behind and every repetition sees the
// same rows. When the replay cannot run (a write whose replay conflicts), the
// plan is still shown, without ANALYZE.
func explainStatement(ctx context.Context, conn *pgx.Conn, sql string, args []any, mode string, reps int) (planResult, []string) {
	pr := planResult{Mode: mode}
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		pr.Error = err.Error()
		return pr, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		_, _ = conn.Exec(context.WithoutCancel(ctx), "DEALLOCATE perf_stmt")
	}()
	if _, err := conn.Exec(ctx, "PREPARE perf_stmt AS "+sql); err != nil {
		pr.Error = "prepare: " + err.Error()
		return pr, nil
	}
	var oids []uint32
	var types []string
	if err := conn.QueryRow(ctx, `SELECT parameter_types::oid[], parameter_types::text[] FROM pg_prepared_statements
		WHERE name = 'perf_stmt'`).Scan(&oids, &types); err != nil {
		pr.Error = "parameter types: " + err.Error()
		return pr, nil
	}
	lits, err := literals(conn.TypeMap(), oids, types, args)
	if err != nil {
		pr.Error = err.Error()
		return pr, types
	}
	cacheMode := "force_custom_plan"
	if mode == "generic" {
		cacheMode = "force_generic_plan"
	}
	if _, err := conn.Exec(ctx, "SET LOCAL plan_cache_mode = "+cacheMode); err != nil {
		pr.Error = err.Error()
		return pr, types
	}
	exec := "EXECUTE perf_stmt"
	if len(lits) > 0 {
		exec += "(" + strings.Join(lits, ", ") + ")"
	}
	var execs, plans []float64
	for i := 0; i < reps; i++ {
		out, err := explainOnce(ctx, conn, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+exec)
		if err != nil {
			pr.Error = "analyze: " + err.Error()
			if out, err2 := explainOnce(ctx, conn, "EXPLAIN (FORMAT JSON) "+exec); err2 == nil {
				fillPlan(&pr, out)
			}
			return pr, types
		}
		pr.Analyzed = true
		pr.Runs++
		execs = append(execs, out.ExecutionTime)
		plans = append(plans, out.PlanningTime)
		if i == 0 {
			fillPlan(&pr, out)
		}
	}
	pr.MedianExec, pr.MedianPlan = median(execs), median(plans)
	return pr, types
}

func explainOnce(ctx context.Context, conn *pgx.Conn, stmt string) (explainOut, error) {
	if _, err := conn.Exec(ctx, "SAVEPOINT perf_rep"); err != nil {
		return explainOut{}, err
	}
	var raw []byte
	err := conn.QueryRow(ctx, stmt).Scan(&raw)
	if _, rerr := conn.Exec(ctx, "ROLLBACK TO SAVEPOINT perf_rep"); rerr != nil && err == nil {
		err = rerr
	}
	if err != nil {
		return explainOut{}, err
	}
	var outs []explainOut
	if err := json.Unmarshal(raw, &outs); err != nil || len(outs) != 1 {
		return explainOut{}, fmt.Errorf("decode EXPLAIN output: %v", err)
	}
	return outs[0], nil
}

// literals renders the captured arguments as typed SQL literals, encoded by
// pgx's own codecs for the parameter types the server inferred.
func literals(m *pgtype.Map, oids []uint32, types []string, args []any) ([]string, error) {
	if len(oids) != len(args) {
		return nil, fmt.Errorf("statement has %d parameters, the call passed %d arguments", len(oids), len(args))
	}
	out := make([]string, len(args))
	for i, a := range args {
		// pgx encodes an empty Go string as NULL on this path; bind it as
		// non-null text so a replay measures the statement that ran.
		if str, ok := a.(string); ok && str == "" && isTextOID(oids[i]) {
			a = pgtype.Text{String: "", Valid: true}
		}
		buf, err := m.Encode(oids[i], pgtype.TextFormatCode, a, nil)
		if err != nil {
			return nil, fmt.Errorf("encode argument %d as %s: %w", i+1, types[i], err)
		}
		if buf == nil && !isEmptyText(a) {
			out[i] = "NULL::" + types[i]
			continue
		}
		out[i] = "'" + strings.ReplaceAll(string(buf), "'", "''") + "'::" + types[i]
	}
	return out, nil
}

func isTextOID(oid uint32) bool {
	switch oid {
	case pgtype.TextOID, pgtype.VarcharOID, pgtype.BPCharOID, pgtype.NameOID:
		return true
	}
	return false
}

func isEmptyText(a any) bool {
	t, ok := a.(pgtype.Text)
	return ok && t.Valid && t.String == ""
}

// fillPlan records the plan's shape and the root node's figures.
func fillPlan(pr *planResult, out explainOut) {
	pr.Plan = out.Plan
	pr.SharedHit = int64(num(out.Plan["Shared Hit Blocks"]))
	pr.SharedRead = int64(num(out.Plan["Shared Read Blocks"]))
	pr.Rows = num(out.Plan["Actual Rows"])
	var parts []string
	walkPlan(out.Plan, 0, &parts, &pr.IndexesUsed, &pr.SeqScans)
	pr.Summary = strings.Join(parts, " > ")
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

// walkPlan renders the plan tree depth first, one node per part, nesting shown
// by the depth prefix.
func walkPlan(n map[string]any, depth int, parts, indexes, seqs *[]string) {
	if n == nil {
		return
	}
	s := strings.Repeat("·", depth) + fmt.Sprint(n["Node Type"])
	if v, ok := n["Index Name"]; ok {
		s += " " + fmt.Sprint(v)
		*indexes = append(*indexes, fmt.Sprint(v))
	}
	if v, ok := n["Relation Name"]; ok {
		s += " on " + fmt.Sprint(v)
		if n["Node Type"] == "Seq Scan" {
			*seqs = append(*seqs, fmt.Sprint(v))
		}
	}
	if v, ok := n["Actual Rows"]; ok {
		loops := num(n["Actual Loops"])
		s += fmt.Sprintf(" rows=%.0f", num(v)*max(loops, 1))
		if loops > 1 {
			s += fmt.Sprintf(" loops=%.0f", loops)
		}
	}
	if v, ok := n["Rows Removed by Filter"]; ok && num(v) > 0 {
		s += fmt.Sprintf(" removed=%.0f", num(v)*max(num(n["Actual Loops"]), 1))
	}
	*parts = append(*parts, s)
	if kids, ok := n["Plans"].([]any); ok {
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				walkPlan(m, depth+1, parts, indexes, seqs)
			}
		}
	}
}

// measureCold explains each statement of the entry once, custom plan, right
// after a restart: shared_buffers are empty; the VM's page cache is empty only
// with CYODA_PERF_DROP_CACHES.
func measureCold(ctx context.Context, explainConn *pgx.Conn, res *entryResult) {
	for i, s := range res.captured {
		pr, _ := explainStatement(ctx, explainConn, s.SQL, s.Args, "custom", 1)
		res.Statements[i].Cold = &pr
	}
}

// openExplainConn opens the connection statements are explained on: simple
// protocol, so pgx prepares nothing of its own beside perf_stmt.
func openExplainConn(ctx context.Context, dsn string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("parse explain DSN: " + scrubDSN(err.Error(), dsn))
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.RuntimeParams["statement_timeout"] = "300000"
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(cctx, cfg)
	if err != nil {
		return nil, errors.New("connect explain connection: " + scrubDSN(err.Error(), dsn))
	}
	return conn, nil
}
