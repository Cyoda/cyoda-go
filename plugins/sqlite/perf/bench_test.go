//go:build perf

// Package perf measures the SQLite plugin's numeric conditions against the
// option of an exact Go comparison function (README.md). It runs only by
// hand: every file carries the perf build tag.
package perf

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

const (
	tenant = "perf"
	model  = "order"
)

var modelRef = spi.ModelRef{EntityName: model, ModelVersion: "1"}

// fields is the model's field view: the declared type of each field a
// condition, a group or an aggregate names.
var fields = map[string]spi.FieldDescriptor{
	"$.amount":   {Path: "$.amount", Types: []spi.DataType{spi.Double}},
	"$.priority": {Path: "$.priority", Types: []spi.DataType{spi.Integer}},
	"$.region":   {Path: "$.region", Types: []spi.DataType{spi.String}},
}

func envInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("%s=%q: want a positive integer", name, v)
	}
	return n
}

// explicitCountGiven reports whether -test.count was given: without it go
// test may replay a cached result of an earlier run as if this one had
// measured.
func explicitCountGiven(args []string) bool {
	for _, a := range args {
		a = strings.TrimLeft(a, "-")
		if a == "test.count" || strings.HasPrefix(a, "test.count=") {
			return true
		}
	}
	return false
}

func tenantCtx() context.Context {
	return spi.WithUserContext(context.Background(), &spi.UserContext{
		UserID: "user-perf", UserName: "user-perf", Kind: spi.PrincipalUser,
		Tenant: spi.Tenant{ID: tenant, Name: tenant}, Roles: []string{"ROLE_ADMIN"},
		Executor: &spi.Principal{ID: "client-perf", Kind: spi.PrincipalService},
	})
}

// filler is incompressible text of length n.
func filler(r *rand.Rand, n int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789yz"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.IntN(len(alphabet))]
	}
	return string(b)
}

// document is entity i's data: 2-10 KB of JSON, sized as the PostgreSQL
// harness sizes its documents (2048 + 8192·u² bytes), with an amount of two
// decimals in [0, 10000), a priority in 1..5 and one of 20 regions.
func document(r *rand.Rand, i int) []byte {
	size := 2048 + int(8192*math.Pow(r.Float64(), 2))
	head := fmt.Sprintf(`{"ref":"ORD-%09d","amount":%s,"priority":%d,"region":"r-%02d","notes":"`,
		i, strconv.FormatFloat(math.Round(r.Float64()*1000000)/100, 'f', 2, 64), 1+r.IntN(5), r.IntN(20))
	return []byte(head + filler(r, max(1, size-len(head)-2)) + `"}`)
}

// load writes n entities of one model through the plugin's entity store.
func load(t *testing.T, f *sqlite.StoreFactory, n int) {
	t.Helper()
	ctx := tenantCtx()
	spitest.EnsureLockedModel(t, f, ctx, modelRef)
	store, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 2))
	const batch = 1000
	for from := 0; from < n; from += batch {
		entities := func(yield func(*spi.Entity) bool) {
			for i := from; i < min(n, from+batch); i++ {
				e := &spi.Entity{Meta: spi.EntityMeta{ID: fmt.Sprintf("e-%07d", i), ModelRef: modelRef, State: "open"},
					Data: document(r, i)}
				if !yield(e) {
					return
				}
			}
		}
		if _, err := store.SaveAll(ctx, iter.Seq[*spi.Entity](entities)); err != nil {
			t.Fatalf("load entities from %d: %v", from, err)
		}
	}
}

// condition translates a condition in the API's wire syntax as the engine
// does.
func condition(t *testing.T, wire string) spi.Filter {
	t.Helper()
	c, err := predicate.ParseCondition([]byte(wire))
	if err != nil {
		t.Fatal(err)
	}
	f, err := spi.ConditionToFilter(c, fields)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// leafOf is the one leaf of f as a planner sees it.
func leafOf(t *testing.T, f spi.Filter) spi.LeafView {
	t.Helper()
	var leaves []spi.LeafView
	if _, err := spi.PlanPushdown(f, func(l spi.LeafView) spi.LeafClass {
		leaves = append(leaves, l)
		return spi.LeafExact
	}); err != nil {
		t.Fatal(err)
	}
	if len(leaves) != 1 || leaves[0].Source != spi.SourceData {
		t.Fatalf("want one data leaf, got %+v", leaves)
	}
	return leaves[0]
}

// The option: cyoda_number_cmp(value, operand, type) compares the stored
// JSON text of a number with the operand by the kernel's Decimal: -1, 0 or 1
// for a number the type admits (spi.AdmitsNumeric), NULL for anything else.
// The operand's parse is kept per statement (aux data).
func sqlNumberCmp(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if arg[0].Type() == sqlite3.NULL {
		return
	}
	operand, ok := ctx.GetAuxData(1).(spi.Decimal)
	if !ok {
		d, err := spi.ParseDecimal(arg[1].Text())
		if err != nil {
			ctx.ResultError(fmt.Errorf("operand: %w", err))
			return
		}
		operand = d
		ctx.SetAuxData(1, d)
	}
	raw := arg[0].Text()
	if raw == "" || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return // not a JSON number
	}
	v, err := spi.ParseDecimal(raw)
	if err != nil || !spi.AdmitsNumeric(spi.DataType(arg[2].Int()), v) {
		return
	}
	ctx.ResultInt(v.Cmp(operand))
}

// sqlGroupKey is the plugin's cyoda_group_key (sql_functions.go), which the
// grouped statement of the exact option calls as the plugin's does. The
// plugin does not export it.
func sqlGroupKey(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if arg[0].Type() == sqlite3.NULL {
		return
	}
	declared, ok := ctx.GetAuxData(1).([]spi.DataType)
	if !ok {
		for t := range strings.SplitSeq(arg[1].Text(), ",") {
			if n, err := strconv.Atoi(t); err == nil {
				declared = append(declared, spi.DataType(n))
			}
		}
		ctx.SetAuxData(1, declared)
	}
	raw := arg[0].RawText()
	key, err := spi.GroupKeyOfJSON(spi.GroupExpr{Kind: spi.GroupExprDataPath, Declared: declared}, raw)
	if err != nil {
		ctx.ResultRawText(raw)
		return
	}
	switch k := key.(type) {
	case nil:
	case json.Number:
		ctx.ResultText(k.String())
	default:
		text, err := json.Marshal(k)
		if err != nil {
			ctx.ResultError(err)
			return
		}
		ctx.ResultRawText(text)
	}
}

// openOption opens a connection pool on the file with the option's function
// and the plugin's group key, under the pragmas of the plugin's readers.
func openOption(path string) (*sql.DB, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=cache_size(-64000)&_pragma=mmap_size(268435456)"
	return driver.Open(dsn, func(c *sqlite3.Conn) error {
		const flags = sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS
		if err := c.CreateFunction("cyoda_number_cmp", 3, flags, sqlNumberCmp); err != nil {
			return err
		}
		return c.CreateFunction("cyoda_group_key", 2, flags, sqlGroupKey)
	})
}

// cmpOp is the SQL comparison of cyoda_number_cmp's result with 0 for op.
var cmpOp = map[spi.FilterOp]string{
	spi.FilterEq: "= 0", spi.FilterNe: "<> 0", spi.FilterGt: "> 0", spi.FilterGte: ">= 0",
	spi.FilterLt: "< 0", spi.FilterLte: "<= 0",
}

// exactSQL is the leaf as the option renders it: the kernel's comparison of
// every numeric condition, by cyoda_number_cmp. It is EXACT: no re-check.
func exactSQL(t *testing.T, l spi.LeafView) (string, []any) {
	t.Helper()
	raw := fmt.Sprintf("data -> '$.%s'", l.Path)
	call := func(v spi.Decimal, typ spi.DataType) string {
		return fmt.Sprintf("cyoda_number_cmp(%s, '%s', %d)", raw, v.ExponentString(), int(typ))
	}
	var parts []string
	for _, c := range l.Numeric {
		op, ok := cmpOp[c.Op]
		if !ok || c.NotNull {
			t.Fatalf("condition %+v: not measured", c)
		}
		parts = append(parts, call(c.Value, c.Type)+" "+op)
	}
	if r := l.NumericRange; r != nil {
		lower, upper := ">= 0", "<= 0"
		if l.Op == spi.FilterBetween {
			lower, upper = "> 0", "< 0"
		}
		for _, typ := range r.Types {
			parts = append(parts, call(r.Lo, typ)+" "+lower+" AND "+call(r.Hi, typ)+" "+upper)
		}
	}
	if len(parts) == 0 {
		t.Fatalf("leaf %+v has no numeric condition", l)
	}
	return "(" + strings.Join(parts, ") OR (") + ")", nil
}

// supersetSQL is the leaf as the plugin renders it today for the current
// state (query_planner.go, storedField.number and numberWithin): the REAL
// domain, bounds two binary64 steps outside the operand, a long literal
// always a candidate, the live-row term in each OR term.
func supersetSQL(t *testing.T, l spi.LeafView) (string, []any) {
	t.Helper()
	kind := fmt.Sprintf("json_type(data, '$.%s')", l.Path)
	value := fmt.Sprintf("json_extract(data, '$.%s')", l.Path)
	raw := fmt.Sprintf("data -> '$.%s'", l.Path)
	within := func(bounds string) string {
		return fmt.Sprintf("%s IN ('integer','real') AND (CAST(%s AS REAL)%s AND deleted = 0 OR length(%s) > 1000 AND deleted = 0)",
			kind, value, bounds, raw)
	}
	bounds := func(v spi.Decimal) (float64, float64) {
		lo := spi.JSONNumberFloat64(v.ExponentString())
		hi := lo
		for range 2 {
			lo, hi = math.Nextafter(lo, math.Inf(-1)), math.Nextafter(hi, math.Inf(1))
		}
		return lo, hi
	}
	var parts []string
	var args []any
	for _, c := range l.Numeric {
		lo, hi := bounds(c.Value)
		switch c.Op {
		case spi.FilterGt, spi.FilterGte:
			parts, args = append(parts, within(" >= ?")), append(args, lo)
		case spi.FilterLt, spi.FilterLte:
			parts, args = append(parts, within(" <= ?")), append(args, hi)
		default:
			parts, args = append(parts, within(" BETWEEN ? AND ?")), append(args, lo, hi)
		}
	}
	if r := l.NumericRange; r != nil {
		lo, _ := bounds(r.Lo)
		_, hi := bounds(r.Hi)
		parts, args = append(parts, within(" BETWEEN ? AND ?")), append(args, lo, hi)
	}
	return "(" + strings.Join(parts, ") OR (") + ")", args
}

// entityColumns are the columns the plugin's full-row reads select
// (entity_columns.go, entityColumnList).
const entityColumns = `entity_id, tenant_id, model_name, model_version, version, state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id, created_at, updated_at, json(data) AS data`

// scanRow scans a full row as the plugin's scanEntity does.
func scanRow(rows *sql.Rows) (*spi.Entity, error) {
	var (
		m                                    spi.EntityMeta
		tenantID, userKind, execID, execKind string
		createdAt, updatedAt                 int64
		data                                 []byte
	)
	if err := rows.Scan(&m.ID, &tenantID, &m.ModelRef.EntityName, &m.ModelRef.ModelVersion, &m.Version,
		&m.State, &m.TransitionForLatestSave, &m.ChangeType, &m.ChangeUser, &userKind,
		&execID, &execKind, &m.TransactionID, &createdAt, &updatedAt, &data); err != nil {
		return nil, err
	}
	m.TenantID = spi.TenantID(tenantID)
	m.ChangeUserKind = spi.PrincipalKind(userKind)
	m.ChangeExecutor = spi.Principal{ID: execID, Kind: spi.PrincipalKind(execKind)}
	m.CreationDate = time.UnixMicro(createdAt).UTC()
	m.LastModifiedDate = time.UnixMicro(updatedAt).UTC()
	return &spi.Entity{Meta: m, Data: data}, nil
}

// rowsWhere selects the full rows of the live entities where cond holds, in
// entity id order, as the plugin's current-state Search and Iterate do
// (searcher.go, currentRowsQuery); limit < 0 is no bound.
func rowsWhere(ctx context.Context, db *sql.DB, cond string, args []any, limit int) ([]*spi.Entity, error) {
	q := `SELECT ` + entityColumns + ` FROM entities WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND deleted = 0 AND (` +
		cond + `) ORDER BY entity_id`
	all := append([]any{tenant, model, "1"}, args...)
	if limit >= 0 {
		q += " LIMIT ?"
		all = append(all, limit)
	}
	rows, err := db.QueryContext(ctx, q, all...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*spi.Entity
	for rows.Next() {
		e, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// bucket is a group of the conditioned aggregate: its count and sum.
type bucket struct {
	count int64
	sum   float64
}

// tally is the engine's streaming tally of the grouped aggregate over the
// entities an iteration yields: group by region, count, sum amount.
func tally(next func() (*spi.Entity, bool), errf func() error) (map[string]bucket, error) {
	out := map[string]bucket{}
	for {
		e, ok := next()
		if !ok {
			break
		}
		var d struct {
			Region string  `json:"region"`
			Amount float64 `json:"amount"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return nil, err
		}
		b := out[d.Region]
		b.count++
		b.sum += d.Amount
		out[d.Region] = b
	}
	return out, errf()
}

// sumAmount is the plugin's SUM over amount (grouped_stats.go,
// aggregateExprToSQL): the stored numbers as REAL, infinity for a group
// holding a literal SQLite may misread.
const sumAmount = `CASE WHEN MAX(json_type(data, '$.amount') IN ('integer','real') AND length((data -> '$.amount')) >= 20 AND ` +
	`length(CASE WHEN instr(lower((data -> '$.amount')), 'e') > 0 THEN substr((data -> '$.amount'), 1, instr(lower((data -> '$.amount')), 'e') - 1) ELSE (data -> '$.amount') END)` +
	` - (substr((data -> '$.amount'), 1, 1) = '-') - (instr((data -> '$.amount'), '.') > 0) >= 20) THEN 9e999 ELSE ` +
	`SUM(CASE WHEN json_type(data, '$.amount') IN ('integer','real') AND CAST(json_extract(data, '$.amount') AS REAL) > -9e999 ` +
	`AND CAST(json_extract(data, '$.amount') AS REAL) < 9e999 THEN CAST(json_extract(data, '$.amount') AS REAL) END) END`

// groupedWhere is the plugin's grouped statement (grouped_stats.go,
// groupedAggregateQuery) with cond as its condition: the native GROUP BY a
// condition with no re-check allows.
func groupedWhere(ctx context.Context, db *sql.DB, cond string, args []any) (map[string]bucket, error) {
	key := fmt.Sprintf("cyoda_group_key(data -> '$.region', '%d')", int(spi.String))
	q := `SELECT ` + key + ` AS gk_0, COUNT(*) AS gs_count, ` + sumAmount + ` AS agg_0 FROM entities ` +
		`WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND deleted = 0 AND (` + cond + `) GROUP BY ` + key + ` LIMIT ?`
	rows, err := db.QueryContext(ctx, q, append(append([]any{tenant, model, "1"}, args...), 1001)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bucket{}
	for rows.Next() {
		var k sql.NullString
		var b bucket
		var sum sql.NullFloat64
		if err := rows.Scan(&k, &b.count, &sum); err != nil {
			return nil, err
		}
		var region string
		if err := json.Unmarshal([]byte(k.String), &region); err != nil {
			return nil, err
		}
		b.sum = sum.Float64
		out[region] = b
	}
	return out, rows.Err()
}

// result is what one call returned, for the check that every arm returns the
// same: the entity ids, or the buckets.
type result struct {
	ids     []string
	buckets map[string]bucket
}

func idsOf(es []*spi.Entity) []string {
	ids := make([]string, len(es))
	for i, e := range es {
		ids[i] = e.Meta.ID
	}
	slices.Sort(ids)
	return ids
}

func sameResult(a, b result) error {
	if !slices.Equal(a.ids, b.ids) {
		return fmt.Errorf("%d ids vs %d ids, or different ids", len(a.ids), len(b.ids))
	}
	if len(a.buckets) != len(b.buckets) {
		return fmt.Errorf("%d buckets vs %d", len(a.buckets), len(b.buckets))
	}
	for k, x := range a.buckets {
		y, ok := b.buckets[k]
		if !ok || x.count != y.count || math.Abs(x.sum-y.sum) > 1e-6*math.Max(1, math.Abs(x.sum)) {
			return fmt.Errorf("bucket %q: %+v vs %+v", k, x, y)
		}
	}
	return nil
}

// arm is one way of answering an operation.
type arm struct {
	name string
	run  func(ctx context.Context) (result, error)
}

// operation is one measured question, answered by each arm.
type operation struct {
	name string
	arms []arm
}

type timing struct {
	op, arm, layout string
	ms              []float64
	rows            int
}

func stats(ms []float64) (lo, med, hi float64) {
	s := slices.Clone(ms)
	slices.Sort(s)
	return s[0], s[len(s)/2], s[len(s)-1]
}

// TestNumericOption measures a numeric range search, an iteration with a
// numeric leaf and a conditioned grouped aggregate three ways: the plugin as
// it is (the REAL-domain superset, re-checked in Go; the aggregate declined
// and tallied from the iteration, as the engine does), the option's exact
// function alone, and the option's function behind the superset's range, which
// an index on the REAL value can serve. It measures them without operator
// indexes, then with the numeric condition's indexes in their documented form
// (the shipped prefix, the REAL value or the literal's length, deleted = 0).
func TestNumericOption(t *testing.T) {
	if !explicitCountGiven(os.Args) {
		t.Fatal("run with -count=1: go test may replay a cached result as if this run had measured")
	}
	n := envInt(t, "CYODA_SQLITE_PERF_ENTITIES", 75000)
	reps := envInt(t, "CYODA_SQLITE_PERF_REPS", 7)
	dir := os.Getenv("CYODA_SQLITE_PERF_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	path := filepath.Join(dir, fmt.Sprintf("numeric-option-%d.db", n))
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("%s exists: remove it, the run writes a fresh file", path)
	}
	t.Cleanup(func() {
		for _, s := range []string{"", "-wal", "-shm", ".lock"} {
			_ = os.Remove(path + s)
		}
	})

	ctx := tenantCtx()
	f, err := sqlite.NewStoreFactoryForTest(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	start := time.Now() // realtime: load duration, reported
	load(t, f, n)
	t.Logf("loaded %d entities in %s", n, time.Since(start).Round(time.Second)) // realtime: load duration, reported
	db, err := openOption(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	var fileBytes, avgDoc int64
	if err := db.QueryRowContext(ctx, `SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()`).Scan(&fileBytes); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT CAST(avg(length(json(data))) AS INTEGER) FROM entities`).Scan(&avgDoc); err != nil {
		t.Fatal(err)
	}
	t.Logf("file %.1f MiB, average document %d bytes", float64(fileBytes)/(1<<20), avgDoc)

	store, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// About 1% of the entities: 100 of the amount's 10,000.
	rangeF := condition(t, `{"type":"simple","jsonPath":"$.amount","operatorType":"BETWEEN_INCLUSIVE","value":[5000,5100]}`)
	// About 40%: priorities 4 and 5.
	priorityF := condition(t, `{"type":"simple","jsonPath":"$.priority","operatorType":"GREATER_OR_EQUAL","value":4}`)
	rangeLeaf, priorityLeaf := leafOf(t, rangeF), leafOf(t, priorityF)
	rangeExact, _ := exactSQL(t, rangeLeaf)
	rangeSuper, rangeSuperArgs := supersetSQL(t, rangeLeaf)
	prioExact, _ := exactSQL(t, priorityLeaf)
	prioSuper, prioSuperArgs := supersetSQL(t, priorityLeaf)
	const limit = 1000

	iterate := func(ctx context.Context, filter spi.Filter) (spi.Iterator, error) {
		return store.Iterate(ctx, modelRef, filter, spi.IterateOptions{})
	}
	drain := func(it spi.Iterator) ([]*spi.Entity, error) {
		defer func() { _ = it.Close() }()
		var out []*spi.Entity
		for it.Next() {
			out = append(out, it.Entity())
		}
		return out, it.Err()
	}
	ops := []operation{
		{"search_amount_range", []arm{
			{"plugin (superset + re-check)", func(ctx context.Context) (result, error) {
				es, err := store.Search(ctx, rangeF, spi.SearchOptions{ModelName: model, ModelVersion: "1", Limit: limit})
				return result{ids: idsOf(es)}, err
			}},
			{"exact function", func(ctx context.Context) (result, error) {
				es, err := rowsWhere(ctx, db, rangeExact, nil, limit+1)
				return result{ids: idsOf(es)}, err
			}},
			{"superset AND exact function", func(ctx context.Context) (result, error) {
				es, err := rowsWhere(ctx, db, rangeSuper+" AND "+rangeExact, rangeSuperArgs, limit+1)
				return result{ids: idsOf(es)}, err
			}},
		}},
		{"iterate_priority_gte_4", []arm{
			{"plugin (superset + re-check)", func(ctx context.Context) (result, error) {
				it, err := iterate(ctx, priorityF)
				if err != nil {
					return result{}, err
				}
				es, err := drain(it)
				return result{ids: idsOf(es)}, err
			}},
			{"exact function", func(ctx context.Context) (result, error) {
				es, err := rowsWhere(ctx, db, prioExact, nil, -1)
				return result{ids: idsOf(es)}, err
			}},
			{"superset AND exact function", func(ctx context.Context) (result, error) {
				es, err := rowsWhere(ctx, db, prioSuper+" AND "+prioExact, prioSuperArgs, -1)
				return result{ids: idsOf(es)}, err
			}},
		}},
		{"stats_region_sum_amount_priority_gte_4", []arm{
			{"plugin (declines; iterate + tally)", func(ctx context.Context) (result, error) {
				_, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, modelRef,
					[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region", Declared: []spi.DataType{spi.String}}}, priorityF,
					spi.GroupedAggregationsOptions{MaxBuckets: 1000,
						Aggregations: []spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}}})
				if !errors.Is(err, spi.ErrAggregationNotPushdownable) {
					return result{}, fmt.Errorf("the plugin did not decline: %v", err)
				}
				it, err := iterate(ctx, priorityF)
				if err != nil {
					return result{}, err
				}
				defer func() { _ = it.Close() }()
				b, err := tally(func() (*spi.Entity, bool) {
					if it.Next() {
						return it.Entity(), true
					}
					return nil, false
				}, it.Err)
				return result{buckets: b}, err
			}},
			{"exact function", func(ctx context.Context) (result, error) {
				b, err := groupedWhere(ctx, db, prioExact, nil)
				return result{buckets: b}, err
			}},
			{"superset AND exact function", func(ctx context.Context) (result, error) {
				b, err := groupedWhere(ctx, db, prioSuper+" AND "+prioExact, prioSuperArgs)
				return result{buckets: b}, err
			}},
		}},
	}

	indexes := []string{
		`CREATE INDEX perf_amount ON entities (tenant_id, model_name, model_version, CAST(json_extract(data, '$.amount') AS REAL)) WHERE deleted = 0`,
		`CREATE INDEX perf_amount_len ON entities (tenant_id, model_name, model_version, length(data -> '$.amount')) WHERE deleted = 0`,
		`CREATE INDEX perf_priority ON entities (tenant_id, model_name, model_version, CAST(json_extract(data, '$.priority') AS REAL)) WHERE deleted = 0`,
		`CREATE INDEX perf_priority_len ON entities (tenant_id, model_name, model_version, length(data -> '$.priority')) WHERE deleted = 0`,
	}
	var timings []timing
	for _, layout := range []string{"no operator index", "documented numeric indexes"} {
		if layout != "no operator index" {
			for _, ddl := range indexes {
				if _, err := db.ExecContext(ctx, ddl); err != nil {
					t.Fatalf("%s: %v", ddl, err)
				}
			}
			if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
				t.Fatal(err)
			}
		}
		for _, op := range ops {
			// A priming call per arm, which also checks that every arm
			// answers as the plugin does.
			var want result
			for i, a := range op.arms {
				got, err := a.run(ctx)
				if err != nil {
					t.Fatalf("%s / %s: %v", op.name, a.name, err)
				}
				if i == 0 {
					want = got
				} else if err := sameResult(want, got); err != nil {
					t.Fatalf("%s: %s answers otherwise than the plugin: %v", op.name, a.name, err)
				}
			}
			rows := len(want.ids)
			for _, b := range want.buckets {
				rows += int(b.count)
			}
			ts := make([]timing, len(op.arms))
			for i, a := range op.arms {
				ts[i] = timing{op: op.name, arm: a.name, layout: layout, rows: rows}
			}
			// The arms alternate within each repetition, so load on the
			// machine falls on all of them alike.
			for range reps {
				for i, a := range op.arms {
					s := time.Now() // realtime: measured duration
					if _, err := a.run(ctx); err != nil {
						t.Fatalf("%s / %s: %v", op.name, a.name, err)
					}
					ts[i].ms = append(ts[i].ms, float64(time.Since(s).Microseconds())/1000) // realtime: measured duration
				}
			}
			timings = append(timings, ts...)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n%d entities, one model, %d repetitions, average document %d bytes\n\n", n, reps, avgDoc)
	b.WriteString("| layout | operation | arm | rows matched | min ms | median ms | max ms |\n|---|---|---|---|---|---|---|\n")
	for _, tm := range timings {
		lo, med, hi := stats(tm.ms)
		fmt.Fprintf(&b, "| %s | %s | %s | %d | %.2f | %.2f | %.2f |\n", tm.layout, tm.op, tm.arm, tm.rows, lo, med, hi)
	}
	t.Log(b.String())
}
