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

	Serialization     *serialization `json:"serialization,omitempty"`
	ConflictingTuples float64        `json:"conflictingTuples,omitempty"`
	ReplayNote        string         `json:"replayNote,omitempty"`
	PrefixSkipped     int            `json:"prefixSkipped,omitempty"` // earlier statements of the call whose replay failed and was skipped
}

type serialization struct {
	TimeMs     float64 `json:"timeMs"`
	OutputKB   float64 `json:"outputKB"`
	SharedHit  int64   `json:"sharedHitBlocks"`
	SharedRead int64   `json:"sharedReadBlocks"`
}

// stmtResult is one statement a catalog entry issued.
type stmtResult struct {
	Index        int          `json:"index"`
	SQL          string       `json:"sql"`
	ArgTypes     []string     `json:"argTypes,omitempty"`
	Calls        int          `json:"callsPerRun"`
	ClientMedian float64      `json:"clientMedianMs"` // pgx-measured, over the settled repetitions
	Custom       int64        `json:"customPlans"`    // executions of the settled repetitions planned for their arguments
	Generic      int64        `json:"genericPlans"`   // and those that ran the generic plan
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
	MethodRuns  int          `json:"methodRuns"`     // repetitions of each of the two timings
	MethodMs    float64      `json:"methodMedianMs"` // wall time of the whole method call on a settled connection
	MethodMinMs float64      `json:"methodMinMs"`
	MethodMaxMs float64      `json:"methodMaxMs"`
	First       timing       `json:"firstCalls"` // the same with custom plans, as a connection's first calls run
	MethodError string       `json:"methodError,omitempty"`
	Failed      bool         `json:"failed,omitempty"`
	Statements  []stmtResult `json:"statements"`

	captured []capturedStmt   // the first warm call's statements, for the cold phase
	prefixes [][]capturedStmt // a write's: the statements run before each captured one
	entry    entry
}

// timing is the wall time of a method call over the repetitions.
type timing struct {
	Ms    float64 `json:"medianMs"`
	MinMs float64 `json:"minMs"`
	MaxMs float64 `json:"maxMs"`
}

func timingOf(wall []float64) timing {
	return timing{Ms: median(wall), MinMs: slices.Min(wall), MaxMs: slices.Max(wall)}
}

// planKind names the plans the settled repetitions ran with: custom, generic,
// or how many of the entry's executions were generic.
func (r entryResult) planKind() string {
	var custom, generic int64
	for _, s := range r.Statements {
		custom, generic = custom+s.Custom, generic+s.Generic
	}
	switch {
	case custom+generic == 0:
		return ""
	case generic == 0:
		return "custom"
	case custom == 0:
		return "generic"
	}
	return fmt.Sprintf("generic %d%%", 100*generic/(custom+generic))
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

// settlingCalls are the unrecorded calls before the settled repetitions.
// PostgreSQL plans a prepared statement for its arguments the first five times
// a connection runs it; from then on it runs the generic plan, unless it
// estimates that one to cost more.
const settlingCalls = 5

// firstUnrecorded are the unrecorded calls before the first timing, both made
// by measureWarm itself: the priming call and the warm-up call.
const firstUnrecorded = 2

// callsPerEntry is how many calls measureWarm makes of an entry.
func callsPerEntry(reps int) int { return firstUnrecorded + reps + settlingCalls + reps }

// measureWarm times the entry twice, reps calls each, both times on a fresh
// connection, so that no plan an earlier entry left there is used:
//
//   - its first calls, after one priming call (it fills the factory's one-time
//     caches, such as the tenant's marker key) and one recorded warm-up call
//     (whose statements become the entry's statement list). Custom plans are
//     forced, so more than five calls can be timed;
//   - its settled calls, after settlingCalls, with the plans the server chooses.
//     They always come second, so they meet buffers the first ones have warmed.
//
// Then every statement is explained in custom and generic plan mode. An entry
// with a failed call is marked failed and not measured: its timings would be
// the error path's.
func measureWarm(ctx context.Context, ws warmSessions, explainConn *pgx.Conn, e entry, reps int, rep *int) entryResult {
	res := entryResult{Entry: e.Name, Group: e.Group, Write: e.Write, entry: e}
	warm := &recorder{}
	fail := func(err error) entryResult {
		res.Failed, res.MethodError = true, err.Error()
		return res
	}
	if err := ws.fresh(ctx, "force_custom_plan"); err != nil {
		return fail(err)
	}
	_ = e.Run(ctx, *rep)
	*rep++
	err := e.Run(withRecorder(ctx, warm), *rep)
	*rep++
	if err != nil {
		return fail(err)
	}
	// A write's statements are replayed after its transaction committed. A
	// create is replayed as a create: the identities its call minted are
	// replaced by fresh ones.
	var subs map[string]string
	if e.Remint != nil {
		if subs, err = e.Remint(); err != nil {
			return fail(fmt.Errorf("fresh identities for the replay: %w", err))
		}
	}
	var ran []capturedStmt // the warm call's statements, transaction control left out
	for _, s := range warm.list() {
		if !isTxControl(s.SQL) {
			s.Args = substitute(s.Args, subs)
			ran = append(ran, s)
		}
	}
	res.captured = workStatements(ran)
	if e.Write {
		res.prefixes = prefixes(ran, res.captured)
	}

	perStmt := map[string][]float64{}
	timed := func() (timing, error) {
		clear(perStmt)
		var wall []float64
		for i := 0; i < reps; i++ {
			r := &recorder{}
			start := time.Now() // realtime: method duration measurement
			err := e.Run(withRecorder(ctx, r), *rep)
			d := time.Since(start) // realtime: method duration measurement
			*rep++
			if err != nil {
				return timing{}, err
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
		return timingOf(wall), nil
	}
	var first, settled timing
	var before, after map[string]planCount
	if first, err = timed(); err == nil {
		err = ws.fresh(ctx, "auto")
	}
	for i := 0; i < settlingCalls && err == nil; i++ {
		err = e.Run(ctx, *rep)
		*rep++
	}
	if err == nil {
		before, err = ws.plans(ctx)
	}
	if err == nil {
		settled, err = timed()
	}
	if err == nil {
		after, err = ws.plans(ctx)
	}
	if err != nil {
		res.captured, res.prefixes = nil, nil
		return fail(err)
	}
	res.MethodRuns, res.First = reps, first
	res.MethodMs, res.MethodMinMs, res.MethodMaxMs = settled.Ms, settled.MinMs, settled.MaxMs

	calls := map[string]int{}
	for _, s := range warm.list() {
		calls[s.SQL]++
	}
	for i, s := range res.captured {
		sr := stmtResult{Index: i + 1, SQL: s.SQL, Calls: calls[s.SQL], ClientMedian: median(perStmt[s.SQL]),
			Custom:  after[s.SQL].custom - before[s.SQL].custom,
			Generic: after[s.SQL].generic - before[s.SQL].generic}
		for _, mode := range []string{"custom", "generic"} {
			pr, types := explainStatement(ctx, explainConn, s, res.prefix(i), mode, reps)
			flagReplay(&pr, e, s.SQL)
			sr.ArgTypes = types
			sr.Plans = append(sr.Plans, pr)
		}
		res.Statements = append(res.Statements, sr)
	}
	return res
}

func (r *entryResult) prefix(i int) []capturedStmt {
	if r.prefixes == nil {
		return nil
	}
	return r.prefixes[i]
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

// prefixes returns, for each work statement, the statements the call ran
// before its first execution: a write's replay runs them first, so the
// statement meets the rows its own transaction had written by then.
func prefixes(ran, work []capturedStmt) [][]capturedStmt {
	out := make([][]capturedStmt, len(work))
	for i, w := range work {
		for j, s := range ran {
			if s.SQL == w.SQL {
				out[i] = ran[:j:j]
				break
			}
		}
	}
	return out
}

// substitute returns args with every occurrence of each key of subs replaced
// by its value, in strings, byte slices (documents) and string arrays. Longer
// keys are replaced first.
func substitute(args []any, subs map[string]string) []any {
	if len(subs) == 0 {
		return args
	}
	keys := make([]string, 0, len(subs))
	for k := range subs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	repl := func(s string) string {
		for _, k := range keys {
			s = strings.ReplaceAll(s, k, subs[k])
		}
		return s
	}
	out := make([]any, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case string:
			out[i] = repl(v)
		case []byte:
			out[i] = []byte(repl(string(v)))
		case []string:
			c := make([]string, len(v))
			for j, x := range v {
				c[j] = repl(x)
			}
			out[i] = c
		default:
			out[i] = a
		}
	}
	return out
}

// flagReplay marks a plan whose replay does not stand for the statement as
// the call ran it: the replay failed (it shows the plan without ANALYZE), or
// it took an ON CONFLICT arm the call did not take. Its client time is then
// the statement's measurement.
func flagReplay(pr *planResult, e entry, sql string) {
	switch {
	case !pr.Analyzed:
		pr.ReplayNote = "replay failed; use client ms"
	case pr.ConflictingTuples > 0 && !e.takesConflictArm(sql):
		pr.ReplayNote = fmt.Sprintf("replay took ON CONFLICT on %.0f row(s), the call did not; use client ms", pr.ConflictingTuples)
	case e.ReplayCaveat != "":
		pr.ReplayNote = e.ReplayCaveat
	}
}

// explainOut is one element of EXPLAIN (FORMAT JSON)'s result.
type explainOut struct {
	Plan          map[string]any `json:"Plan"`
	PlanningTime  float64        `json:"Planning Time"`
	ExecutionTime float64        `json:"Execution Time"`
	Serialization map[string]any `json:"Serialization"`

	prefixSkipped int // earlier statements of the call whose replay failed
}

// The EXPLAIN options. SERIALIZE BINARY sends every result row through the
// output conversion the wire protocol does, so returned documents are
// detoasted and their TOAST reads are in the execution time and in the
// Serialization buffers; without it EXPLAIN ANALYZE discards the rows
// unread. The timed run carries per-node timing for the plan detail; the
// repetitions the medians come from run with TIMING OFF, which leaves out the
// per-node clock reads that inflate row-heavy plans.
const (
	explainTimed   = "EXPLAIN (ANALYZE, BUFFERS, SERIALIZE BINARY, FORMAT JSON) "
	explainUntimed = "EXPLAIN (ANALYZE, BUFFERS, SERIALIZE BINARY, TIMING OFF, FORMAT JSON) "
)

// explainStatement prepares st under a fixed name, forces the plan mode and
// explains EXECUTE with st's arguments as typed literals: one timed run, whose
// plan, buffers and serialization figures are recorded, then reps runs with
// TIMING OFF, whose execution and planning times give the medians. With reps
// 0 (the cold measurement) the timed run is the only one and gives the times.
// Each run is inside a savepoint that is rolled back, so a write leaves
// nothing behind and every run sees the same rows. prefix, the statements the
// call ran before st, runs inside the savepoint before each run. When the
// replay cannot run, the plan is still shown, without ANALYZE.
func explainStatement(ctx context.Context, conn *pgx.Conn, st capturedStmt, prefix []capturedStmt, mode string, reps int) (planResult, []string) {
	pr := planResult{Mode: mode}
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		pr.Error = err.Error()
		return pr, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		_, _ = conn.Exec(context.WithoutCancel(ctx), "DEALLOCATE ALL")
	}()
	cacheMode := "force_custom_plan"
	if mode == "generic" {
		cacheMode = "force_generic_plan"
	}
	if _, err := conn.Exec(ctx, "SET LOCAL plan_cache_mode = "+cacheMode); err != nil {
		pr.Error = err.Error()
		return pr, nil
	}
	var pre []string
	for i, p := range prefix {
		exec, _, err := prepareExecute(ctx, conn, fmt.Sprintf("perf_pre_%d", i), p)
		if err != nil {
			pr.Error = fmt.Sprintf("prefix statement %d: %v", i+1, err)
			return pr, nil
		}
		pre = append(pre, exec)
	}
	exec, types, err := prepareExecute(ctx, conn, "perf_stmt", st)
	if err != nil {
		pr.Error = err.Error()
		return pr, types
	}
	out, err := explainOnce(ctx, conn, pre, explainTimed+exec)
	if err != nil {
		pr.Error = "analyze: " + err.Error()
		if out, err2 := explainOnce(ctx, conn, pre, "EXPLAIN (FORMAT JSON) "+exec); err2 == nil {
			fillPlan(&pr, out)
		}
		return pr, types
	}
	pr.Analyzed = true
	fillPlan(&pr, out)
	if reps == 0 {
		pr.Runs, pr.MedianExec, pr.MedianPlan = 1, out.ExecutionTime, out.PlanningTime
		return pr, types
	}
	var execs, plans []float64
	for i := 0; i < reps; i++ {
		out, err := explainOnce(ctx, conn, pre, explainUntimed+exec)
		if err != nil {
			pr.Error = "analyze: " + err.Error()
			pr.Analyzed = false
			return pr, types
		}
		pr.Runs++
		execs = append(execs, out.ExecutionTime)
		plans = append(plans, out.PlanningTime)
	}
	pr.MedianExec, pr.MedianPlan = median(execs), median(plans)
	return pr, types
}

// prepareExecute prepares st under name and returns the EXECUTE statement
// that runs it with st's arguments as literals of the parameter types the
// server inferred.
func prepareExecute(ctx context.Context, conn *pgx.Conn, name string, st capturedStmt) (string, []string, error) {
	if _, err := conn.Exec(ctx, "PREPARE "+name+" AS "+st.SQL); err != nil {
		return "", nil, fmt.Errorf("prepare: %w", err)
	}
	var oids []uint32
	var types []string
	if err := conn.QueryRow(ctx, `SELECT parameter_types::oid[], parameter_types::text[] FROM pg_prepared_statements
		WHERE name = $1`, name).Scan(&oids, &types); err != nil {
		return "", nil, fmt.Errorf("parameter types: %w", err)
	}
	lits, err := literals(conn.TypeMap(), oids, types, st.Args)
	if err != nil {
		return "", types, err
	}
	exec := "EXECUTE " + name
	if len(lits) > 0 {
		exec += "(" + strings.Join(lits, ", ") + ")"
	}
	return exec, types, nil
}

func explainOnce(ctx context.Context, conn *pgx.Conn, prefix []string, stmt string) (explainOut, error) {
	if _, err := conn.Exec(ctx, "SAVEPOINT perf_rep"); err != nil {
		return explainOut{}, err
	}
	skipped, err := runPrefix(ctx, conn, prefix)
	var raw []byte
	if err == nil {
		err = conn.QueryRow(ctx, stmt).Scan(&raw)
	}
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
	outs[0].prefixSkipped = skipped
	return outs[0], nil
}

// runPrefix runs a write's earlier statements, each in its own savepoint. One
// whose replay fails (a version insert meeting the row its call committed) is
// skipped and counted: the committed row it would have written is there.
func runPrefix(ctx context.Context, conn *pgx.Conn, prefix []string) (int, error) {
	skipped := 0
	for _, p := range prefix {
		if _, err := conn.Exec(ctx, "SAVEPOINT perf_pre"); err != nil {
			return skipped, err
		}
		if _, err := conn.Exec(ctx, p); err != nil {
			skipped++
			if _, err := conn.Exec(ctx, "ROLLBACK TO SAVEPOINT perf_pre"); err != nil {
				return skipped, err
			}
			continue
		}
		if _, err := conn.Exec(ctx, "RELEASE SAVEPOINT perf_pre"); err != nil {
			return skipped, err
		}
	}
	return skipped, nil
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

// fillPlan records the plan's shape, the root node's figures, the rows taken
// by an ON CONFLICT arm and the serialization figures.
func fillPlan(pr *planResult, out explainOut) {
	pr.Plan = out.Plan
	pr.SharedHit = int64(num(out.Plan["Shared Hit Blocks"]))
	pr.SharedRead = int64(num(out.Plan["Shared Read Blocks"]))
	pr.Rows = num(out.Plan["Actual Rows"])
	pr.ConflictingTuples = conflicting(out.Plan)
	pr.PrefixSkipped = out.prefixSkipped
	if s := out.Serialization; s != nil {
		pr.Serialization = &serialization{TimeMs: num(s["Time"]), OutputKB: num(s["Output Volume"]),
			SharedHit: int64(num(s["Shared Hit Blocks"])), SharedRead: int64(num(s["Shared Read Blocks"]))}
	}
	var parts []string
	walkPlan(out.Plan, 0, &parts, &pr.IndexesUsed, &pr.SeqScans)
	pr.Summary = strings.Join(parts, " > ")
}

// conflicting sums the plan's "Conflicting Tuples": rows an INSERT ... ON
// CONFLICT sent to its conflict arm.
func conflicting(n map[string]any) float64 {
	if n == nil {
		return 0
	}
	sum := num(n["Conflicting Tuples"])
	if kids, ok := n["Plans"].([]any); ok {
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				sum += conflicting(m)
			}
		}
	}
	return sum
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
	if v, ok := n["Conflicting Tuples"]; ok && num(v) > 0 {
		s += fmt.Sprintf(" conflicts=%.0f", num(v))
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

// measureCold explains each statement of the entry once, custom plan, timed,
// right after a restart: shared_buffers are empty; the VM's page cache is
// empty only with CYODA_PERF_DROP_CACHES. A write's statements run after
// their prefix, as warm.
func measureCold(ctx context.Context, explainConn *pgx.Conn, res *entryResult) {
	for i, s := range res.captured {
		pr, _ := explainStatement(ctx, explainConn, s, res.prefix(i), "custom", 0)
		flagReplay(&pr, res.entry, s.SQL)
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
