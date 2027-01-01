package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// Every read at an instant, compared with the version history. referenceAt
// gives the entities at the instant from entity_versions alone, Go code
// computes from them what each read must return, and the read goes through the
// store's API.

// pitRead is one kind of read. run returns the result as text, one line per
// entity, group or page row; want is the same text computed from the
// reference rows, which are in byte order of the entity id. run is given that
// text for a read whose request depends on the size of the result.
type pitRead struct {
	name string
	run  func(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, want []string) ([]string, error)
	want func(rows []refRow) []string
}

const (
	pitPageSize    = 7
	pitSearchLimit = 1000 // above every result
	pitWorkers     = 8    // concurrent reads; the pools of pitModes hold more connections
	pitMaxPerRead  = 3    // differences reported per kind of read
)

var (
	pitTwoStates = []string{"NEW", "OPEN"}
	pitByN       = []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Desc: true, Kind: spi.OrderNumeric}}
	pitByState   = []spi.GroupExpr{{Kind: spi.GroupExprState}}
	pitByS       = []spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "s", Declared: []spi.DataType{spi.String}}}
	pitSumN      = []spi.AggregateExpr{{Op: spi.AggSum, Field: "n", Alias: "sum"}}
)

// pitFilter is a filter and the same condition in Go.
type pitFilter struct {
	name    string
	filter  spi.Filter
	matches func(r refRow) bool
}

var (
	pitAll   = pitFilter{"all", spi.Filter{}, func(refRow) bool { return true }}
	pitLarge = pitFilter{"n >= 50", dataLeaf(spi.FilterGte, "n", json.Number("50"), spi.Integer),
		func(r refRow) bool { return pitDocOf(r).N >= 50 }}
	pitOpen = pitFilter{"state OPEN", spi.Filter{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "state", Value: "OPEN"},
		func(r refRow) bool { return r.State == "OPEN" }}
	// A regular expression is not decided in SQL: the store tests the rows
	// that pass n >= 20 again in Go.
	pitResidual = pitFilter{"n >= 20 and opt matches", spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{
		dataLeaf(spi.FilterGte, "n", json.Number("20"), spi.Integer),
		dataLeaf(spi.FilterMatchesRegex, "opt", "^opt[02468]$", spi.String),
	}}, func(r refRow) bool { d := pitDocOf(r); return d.N >= 20 && pitOptMatches(d) }}
)

// pitNested and pitNegated are one condition on both the state and the
// transition. A statement decides no negation: GroupedAggregate declines
// pitNegated, and Iterate, which its caller then counts over, tests it in Go.
var (
	pitNested = pitFilter{"NEW, or OPEN by a transition below 5",
		pitMetaOp(spi.FilterOr,
			pitMetaLeaf(spi.FilterEq, "state", "NEW"),
			pitMetaOp(spi.FilterAnd,
				pitMetaLeaf(spi.FilterEq, "state", "OPEN"),
				pitMetaLeaf(spi.FilterLt, "transitionForLatestSave", "transition-5"))),
		pitNestedMatches}
	pitNegated = pitFilter{"not (DONE, or OPEN by a transition of 5 or above)",
		pitMetaOp(spi.FilterNot, pitMetaOp(spi.FilterOr,
			pitMetaLeaf(spi.FilterEq, "state", "DONE"),
			pitMetaOp(spi.FilterAnd,
				pitMetaLeaf(spi.FilterEq, "state", "OPEN"),
				pitMetaLeaf(spi.FilterGte, "transitionForLatestSave", "transition-5")))),
		pitNestedMatches}
)

func pitNestedMatches(r refRow) bool {
	return r.State == "NEW" || r.State == "OPEN" && r.Transition < "transition-5"
}

func pitMetaOp(op spi.FilterOp, children ...spi.Filter) spi.Filter {
	return spi.Filter{Op: op, Children: children}
}

func pitMetaLeaf(op spi.FilterOp, path, value string) spi.Filter {
	return spi.Filter{Op: op, Source: spi.SourceMeta, Path: path, Value: value, Declared: []spi.DataType{spi.String}}
}

// pitUpdatedLately is the versions of the last 20 ms up to the instant. An
// entity changed since has a version at the instant that can match, and a
// current one that does not.
func pitUpdatedLately(at time.Time) pitFilter {
	from := at.Add(-20 * time.Millisecond)
	return pitFilter{"updated lately", spi.Filter{
		Op: spi.FilterBetweenInclusive, Source: spi.SourceMeta, Path: "lastUpdateTime",
		Values:   []any{from.UTC().Format(time.RFC3339Nano), at.UTC().Format(time.RFC3339Nano)},
		Declared: []spi.DataType{spi.ZonedDateTime},
	}, func(r refRow) bool { return !r.Modified.Before(from) && !r.Modified.After(at) }}
}

// pitReads are the reads compared at the instant. Their names and number do
// not depend on it.
func pitReads(at time.Time) []pitRead {
	reads := []pitRead{
		{
			name: "Count",
			run: func(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, _ []string) ([]string, error) {
				n, err := store.Count(ctx, model, &at)
				return []string{fmt.Sprint(n)}, err
			},
			want: func(rows []refRow) []string { return []string{fmt.Sprint(len(rows))} },
		},
		pitCountByState("CountByState", nil, pitAll.matches),
		pitCountByState("CountByState of two states", pitTwoStates,
			func(r refRow) bool { return slices.Contains(pitTwoStates, r.State) }),
		{name: "GetPage", run: pitRunPages, want: func(rows []refRow) []string {
			var out []string
			for i, r := range rows {
				out = append(out, pitPageLine(i/pitPageSize, r))
			}
			return out
		}},
		pitIterate(pitLarge, nil),
		pitIterate(pitLarge, pitByN),
		pitIterate(pitResidual, nil),
		pitIterate(pitNegated, nil),
		pitGrouped("by state", pitByState, pitAll, nil),
		pitGrouped("by state", pitByState, pitOpen, nil),
		pitGrouped("by state", pitByState, pitLarge, nil),
		pitGrouped("by state", pitByState, pitUpdatedLately(at), nil),
		pitGrouped("by state", pitByState, pitNested, nil),
		pitGrouped("by s", pitByS, pitAll, nil),
		pitGrouped("by state with sum(n)", pitByState, pitAll, pitSumN),
	}
	for _, filter := range []pitFilter{pitAll, pitLarge, pitOpen, pitResidual} {
		reads = append(reads, pitSearch(filter, nil), pitSearch(filter, pitByN))
	}
	for _, filter := range []pitFilter{pitAll, pitLarge} {
		reads = append(reads, pitSearchAtLimit(filter, nil), pitSearchAtLimit(filter, pitByN))
	}
	return reads
}

func pitCountByState(name string, states []string, counted func(refRow) bool) pitRead {
	return pitRead{
		name: name,
		run: func(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, _ []string) ([]string, error) {
			counts, err := store.CountByState(ctx, model, states, &at)
			return pitCountLines(counts), err
		},
		want: func(rows []refRow) []string {
			counts := map[string]int64{}
			for _, r := range rows {
				if counted(r) {
					counts[r.State]++
				}
			}
			return pitCountLines(counts)
		},
	}
}

func pitCountLines(counts map[string]int64) []string {
	var out []string
	for state, n := range counts {
		out = append(out, fmt.Sprintf("%s: %d", state, n))
	}
	slices.Sort(out)
	return out
}

func pitPageLine(page int, r refRow) string { return fmt.Sprintf("page %d: %s", page, r) }

// pitRunPages reads page after page until one is empty.
func pitRunPages(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, _ []string) ([]string, error) {
	var out []string
	for page := 0; ; page++ {
		if page > pitSearchLimit {
			return nil, fmt.Errorf("no empty page after %d pages", page)
		}
		entities, err := store.GetPage(ctx, model, pitPageSize, page*pitPageSize, &at)
		if err != nil || len(entities) == 0 {
			return out, err
		}
		for _, e := range entities {
			out = append(out, pitPageLine(page, pitRowOf(e)))
		}
	}
}

func pitRowOf(e *spi.Entity) refRow { return pitRow(e.Meta, e.Data) }

func pitOrderName(order []spi.OrderSpec) string {
	if order == nil {
		return ""
	}
	return ", sorted by n"
}

// pitSelect is the rows that match filter, in order: the default order of the
// kernel, by entity id, when order is empty.
func pitSelect(rows []refRow, filter pitFilter, order []spi.OrderSpec) []string {
	var matched []refRow
	for _, r := range rows {
		if filter.matches(r) {
			matched = append(matched, r)
		}
	}
	entity := func(r refRow) *spi.Entity {
		return &spi.Entity{Meta: spi.EntityMeta{ID: r.ID, State: r.State, LastModifiedDate: r.Modified}, Data: []byte(r.Doc)}
	}
	slices.SortFunc(matched, func(a, b refRow) int {
		switch {
		case spi.LessByOrder(entity(a), entity(b), order):
			return -1
		case spi.LessByOrder(entity(b), entity(a), order):
			return 1
		}
		return 0
	})
	var out []string
	for _, r := range matched {
		out = append(out, r.String())
	}
	return out
}

func pitSearch(filter pitFilter, order []spi.OrderSpec) pitRead {
	return pitRead{
		name: "Search " + filter.name + pitOrderName(order),
		run: func(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, _ []string) ([]string, error) {
			return pitRunSearch(ctx, store, model, at, filter, order, pitSearchLimit)
		},
		want: func(rows []refRow) []string { return pitSelect(rows, filter, order) },
	}
}

// pitSearchAtLimit is a search whose limit is the size of the result, which
// returns it all, and, for two rows or more, one whose limit is one less,
// which is refused.
func pitSearchAtLimit(filter pitFilter, order []spi.OrderSpec) pitRead {
	return pitRead{
		name: "Search at the limit " + filter.name + pitOrderName(order),
		run: func(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, want []string) ([]string, error) {
			got, err := pitRunSearch(ctx, store, model, at, filter, order, max(len(want), 1))
			if errors.Is(err, spi.ErrSearchResultLimitExceeded) {
				return []string{"more rows than the limit"}, nil
			}
			if err != nil || len(want) < 2 {
				return got, err
			}
			_, err = pitRunSearch(ctx, store, model, at, filter, order, len(want)-1)
			if err == nil {
				return append(got, "no refusal at a limit one below the result"), nil
			}
			if !errors.Is(err, spi.ErrSearchResultLimitExceeded) {
				return nil, err
			}
			return got, nil
		},
		want: func(rows []refRow) []string { return pitSelect(rows, filter, order) },
	}
}

func pitRunSearch(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time,
	filter pitFilter, order []spi.OrderSpec, limit int) ([]string, error) {
	entities, err := store.Search(ctx, filter.filter, spi.SearchOptions{
		ModelName: model.EntityName, ModelVersion: model.ModelVersion,
		PointInTime: &at, Limit: limit, OrderBy: order,
	})
	var out []string
	for _, e := range entities {
		out = append(out, pitRowOf(e).String())
	}
	return out, err
}

// pitIterate is a streamed read. Without an order its order is unspecified, so
// the lines of both sides are sorted.
func pitIterate(filter pitFilter, order []spi.OrderSpec) pitRead {
	arrange := func(lines []string) []string {
		if order == nil {
			slices.Sort(lines)
		}
		return lines
	}
	return pitRead{
		name: "Iterate " + filter.name + pitOrderName(order),
		run: func(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, _ []string) ([]string, error) {
			it, err := store.Iterate(ctx, model, filter.filter, spi.IterateOptions{PointInTime: &at, OrderBy: order})
			if err != nil {
				return nil, err
			}
			defer func() { _ = it.Close() }()
			var out []string
			for it.Next() {
				out = append(out, pitRowOf(it.Entity()).String())
			}
			return arrange(out), it.Err()
		},
		want: func(rows []refRow) []string { return arrange(pitSelect(rows, filter, order)) },
	}
}

// pitGrouped is a grouped statistic. The order of its groups is the caller's,
// so the lines of both sides are sorted.
func pitGrouped(name string, by []spi.GroupExpr, filter pitFilter, aggs []spi.AggregateExpr) pitRead {
	line := func(key any, count int64, sum any) string {
		if aggs == nil {
			return fmt.Sprintf("%v: %d", key, count)
		}
		return fmt.Sprintf("%v: %d, sum %v", key, count, sum)
	}
	return pitRead{
		name: "GroupedAggregate " + name + ", " + filter.name,
		run: func(ctx context.Context, store spi.EntityStore, model spi.ModelRef, at time.Time, _ []string) ([]string, error) {
			buckets, err := store.(spi.GroupedAggregator).GroupedAggregate(ctx, model, by, filter.filter,
				spi.GroupedAggregationsOptions{PointInTime: &at, MaxBuckets: 100, Aggregations: aggs})
			var out []string
			for _, b := range buckets {
				out = append(out, line(b.GroupKey[0].Value, b.Count, b.Aggregations["sum"]))
			}
			slices.Sort(out)
			return out, err
		},
		want: func(rows []refRow) []string {
			counts, sums := map[string]int64{}, map[string]float64{}
			for _, r := range rows {
				if !filter.matches(r) {
					continue
				}
				d := pitDocOf(r)
				key := r.State
				if by[0].Kind == spi.GroupExprDataPath {
					key = d.S
				}
				counts[key]++
				sums[key] += float64(d.N)
			}
			var out []string
			for key, n := range counts {
				out = append(out, line(key, n, sums[key]))
			}
			slices.Sort(out)
			return out
		},
	}
}

// referenceFunc gives the rows comparePITReads expects at an instant.
type referenceFunc func(t *testing.T, pool *pgxpool.Pool, tenant spi.TenantID, model spi.ModelRef, at time.Time) []refRow

// comparePITReads runs every read of pitReads for every tenant, model and
// instant of h and returns the differences from the reference rows, at most
// pitMaxPerRead for one kind of read. The rows come from referenceAt, or from
// reference where one is given. A read that fails is a test error, not a
// difference.
func comparePITReads(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool, h pitHistory, reference ...referenceFunc) []string {
	t.Helper()
	expect := referenceFunc(referenceAt)
	if len(reference) > 0 {
		expect = reference[0]
	}
	reads := pitReads(time.Time{}) // for their names; each case has its own

	// One case is one tenant and model at one instant. diffs and errs hold a
	// slot per case and read, so that the report does not depend on the
	// order in which the workers finish.
	type pitCase struct {
		tenant spi.TenantID
		model  spi.ModelRef
		at     time.Time
		rows   []refRow
	}
	var cases []pitCase
	stores := map[spi.TenantID]spi.EntityStore{}
	for _, tenant := range h.Tenants {
		store, err := f.EntityStore(ctxWithTenant(tenant))
		if err != nil {
			t.Fatalf("EntityStore: %v", err)
		}
		stores[tenant] = store
		for _, model := range h.Models {
			for _, at := range h.Instants {
				cases = append(cases, pitCase{tenant, model, at, expect(t, pool, tenant, model, at)})
			}
		}
	}

	diffs := make([][]string, len(cases))
	errs := make([][]error, len(cases))
	next := make(chan int)
	var wg sync.WaitGroup
	for range pitWorkers {
		wg.Go(func() {
			for i := range next {
				c := cases[i]
				ctx := ctxWithTenant(c.tenant)
				diffs[i], errs[i] = make([]string, len(reads)), make([]error, len(reads))
				for r, read := range pitReads(c.at) {
					want := read.want(c.rows)
					got, err := read.run(ctx, stores[c.tenant], c.model, c.at, want)
					where := fmt.Sprintf("%s: tenant %s, model %s version %s, at %s, seed %d", read.name, c.tenant,
						c.model.EntityName, c.model.ModelVersion, c.at.UTC().Format(time.RFC3339Nano), h.Seed)
					if err != nil {
						errs[i][r] = fmt.Errorf("%s: %w", where, err)
					} else if d := firstDifference(got, want); d != "" {
						diffs[i][r] = where + ": " + d
					}
				}
			}
		})
	}
	for i := range cases {
		next <- i
	}
	close(next)
	wg.Wait()

	var out []string
	for r, read := range reads {
		found, failed := 0, 0
		for i := range cases {
			if err := errs[i][r]; err != nil {
				if failed++; failed <= pitMaxPerRead {
					t.Error(err)
				}
			}
			if d := diffs[i][r]; d != "" {
				if found++; found <= pitMaxPerRead {
					out = append(out, d)
				}
			}
		}
		if failed > pitMaxPerRead || found > pitMaxPerRead {
			t.Logf("%s: %d differences and %d errors in %d cases; the first %d of each are reported",
				read.name, found, failed, len(cases), pitMaxPerRead)
		}
	}
	return out
}

// firstDifference describes the first line in which got and want differ, or
// is "" when they are equal.
func firstDifference(got, want []string) string {
	line := func(lines []string, i int) string {
		if i < len(lines) {
			return lines[i]
		}
		return "nothing"
	}
	for i := range max(len(got), len(want)) {
		if g, w := line(got, i), line(want, i); g != w {
			return fmt.Sprintf("row %d of %d is %s, want %s (of %d)", i+1, len(got), g, w, len(want))
		}
	}
	return ""
}

// pitModes runs run once per installation mode, each on a database of its own.
func pitModes(t *testing.T, run func(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool)) {
	t.Helper()
	for _, mode := range []struct {
		name    string
		migrate func(*pgxpool.Pool) error
	}{
		{"with", postgres.Migrate},
		{"without", postgres.MigrateWithoutPeriodsForTest},
	} {
		t.Run(mode.name, func(t *testing.T) {
			f, pool := pitDatabase(t, mode.migrate)
			run(t, f, pool)
		})
	}
}

// pitDatabase is a factory on a database of its own, migrated by migrate. The
// database's default collation is a language's, not byte order, so an ordering
// by id that does not ask for byte order gives another result.
func pitDatabase(t *testing.T, migrate func(*pgxpool.Pool) error) (*postgres.StoreFactory, *pgxpool.Pool) {
	t.Helper()
	pool := newCTPool(t, freshICUDatabase(t), 10, nil)
	if err := migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	f := postgres.NewStoreFactoryForTest(t, pool)
	f.InitTransactionManager(newTestUUIDGenerator())
	t.Cleanup(func() { postgres.CloseSchedulerPoolsForTest(f) })
	t.Cleanup(func() { postgres.CloseModelPoolForTest(f) })
	return f, pool
}

func TestPITReads_MatchHistory(t *testing.T) {
	pitModes(t, func(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool) {
		h := randomHistory(t, f, pool, 751)
		if objects, _ := m29Objects(t, pool); slices.Contains(objects, "table") {
			assertPeriodsMatchHistory(t, pool)
		}
		for _, d := range comparePITReads(t, f, pool, h) {
			t.Error(d)
		}
	})
}

// The two documents recreateEntity writes, as pitJSON spells them.
const (
	pitDocOne = `{"n":60,"opt":"opt2","s":"ant"}`
	pitDocTwo = `{"n":70,"opt":"opt4","s":"Bee"}`
)

// recreateEntity creates an entity, deletes it, creates it again and updates
// it, and returns the instants of the four versions. Versions 1 and 3 match
// every filter of pitReads. A version's transition and user carry its number.
func recreateEntity(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool, tenant spi.TenantID, model spi.ModelRef, id string) [4]time.Time {
	t.Helper()
	ctx := ctxWithTenant(tenant)
	spitest.EnsureLockedModel(t, f, ctx, model)
	store, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	save := func(version int, state, doc string) {
		pitSave(t, ctx, store, spi.EntityMeta{ID: id, ModelRef: model, State: state,
			TransitionForLatestSave: fmt.Sprintf("transition-%d", version),
			ChangeUser:              fmt.Sprintf("user-%d", version), ChangeUserKind: spi.PrincipalUser,
			ChangeExecutor: spi.Principal{ID: "executor", Kind: spi.PrincipalService}}, doc)
	}
	save(1, "OPEN", pitDocOne)
	if err := store.Delete(ctx, id); err != nil {
		t.Fatalf("delete %s: %v", id, err)
	}
	save(3, "OPEN", pitDocTwo)
	save(4, "DONE", pitDocOne)

	var at [4]time.Time
	for i := range at {
		if err := pool.QueryRow(context.Background(),
			`SELECT valid_time FROM entity_versions WHERE tenant_id = $1 AND entity_id = $2 AND version = $3`,
			string(tenant), id, i+1).Scan(&at[i]); err != nil {
			t.Fatalf("read the instant of version %d: %v", i+1, err)
		}
	}
	return at
}

// TestPITReads_RecreatedEntity compares every read, and the reference, with
// rows written down here.
func TestPITReads_RecreatedEntity(t *testing.T) {
	pitModes(t, func(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool) {
		const tenant spi.TenantID = "pit-recreated"
		model := spi.ModelRef{EntityName: "pit-recreated", ModelVersion: "1"}
		at := recreateEntity(t, f, pool, tenant, model, "e")

		// The creation date stays that of version 1. A write outside a
		// transaction records no transaction id.
		row := func(version int, state, doc, changeType string) []refRow {
			return []refRow{{"e", int64(version), state, doc, at[version-1].UTC(), fmt.Sprintf("transition-%d", version),
				fmt.Sprintf(`of tenant pit-recreated, model pit-recreated/1, created %s, %s, user "user-%d" "user", executor "executor" "service", tx ""`,
					at[0].UTC().Format("2006-01-02T15:04:05.999999Z"), changeType, version)}}
		}
		first := row(1, "OPEN", pitDocOne, "CREATED")
		third := row(3, "OPEN", pitDocTwo, "UPDATED")
		fourth := row(4, "DONE", pitDocOne, "UPDATED")
		h := pitHistory{Tenants: []spi.TenantID{tenant}, Models: []spi.ModelRef{model}}
		want := map[time.Time][]refRow{}
		for _, c := range []struct {
			name string
			at   time.Time
			rows []refRow
		}{
			{"before t1", at[0].Add(-time.Microsecond), nil},
			{"t1", at[0], first},
			{"t2", at[1], nil},
			{"between t2 and t3", at[1].Add(at[2].Sub(at[1]) / 2).Truncate(time.Microsecond), nil},
			{"t3", at[2], third},
			{"before t4", at[3].Add(-time.Microsecond), third},
			{"t4", at[3], fourth},
		} {
			h.Instants = append(h.Instants, c.at)
			want[c.at] = c.rows
			if got := referenceAt(t, pool, tenant, model, c.at); !slices.Equal(got, c.rows) {
				t.Errorf("reference at %s = %v, want %v", c.name, got, c.rows)
			}
		}
		written := func(_ *testing.T, _ *pgxpool.Pool, _ spi.TenantID, _ spi.ModelRef, at time.Time) []refRow {
			return want[at]
		}
		for _, d := range comparePITReads(t, f, pool, h, written) {
			t.Error(d)
		}
	})
}

// TestPITReads_ComparisonHasTeeth moves one version's valid_time by one
// microsecond after the reference rows are computed: at the version's instant
// every kind of read must then differ, for its tenant and model alone.
func TestPITReads_ComparisonHasTeeth(t *testing.T) {
	pitModes(t, func(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool) {
		h := randomHistory(t, f, pool, 752)
		tenant, model := h.Tenants[0], h.Models[0]
		// Version 3 follows a deletion, so without it the entity is absent.
		moved := recreateEntity(t, f, pool, tenant, model, "Moved")[2]
		h.Instants = []time.Time{moved}

		if d := comparePITReads(t, f, pool, h); len(d) > 0 {
			t.Fatalf("differences before the version is moved:\n%s", strings.Join(d, "\n"))
		}

		last := h.Models[len(h.Models)-1]
		moveAfterReference := func(t *testing.T, pool *pgxpool.Pool, tn spi.TenantID, m spi.ModelRef, at time.Time) []refRow {
			rows := referenceAt(t, pool, tn, m, at)
			if tn == h.Tenants[len(h.Tenants)-1] && m == last {
				tag, err := pool.Exec(context.Background(),
					`UPDATE entity_versions SET valid_time = valid_time + interval '1 microsecond'
					  WHERE tenant_id = $1 AND entity_id = 'Moved' AND version = 3`, string(tenant))
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("move the version: %v, %d rows", err, tag.RowsAffected())
				}
				redatePeriods(t, pool, string(tenant), "Moved")
			}
			return rows
		}
		diffs := comparePITReads(t, f, pool, h, moveAfterReference)

		where := fmt.Sprintf(": tenant %s, model %s version %s,", tenant, model.EntityName, model.ModelVersion)
		for _, d := range diffs {
			if !strings.Contains(d, where) {
				t.Errorf("a difference where no version was moved: %s", d)
			}
		}
		for _, read := range pitReads(moved) {
			if !slices.ContainsFunc(diffs, func(d string) bool { return strings.HasPrefix(d, read.name+where) }) {
				t.Errorf("%s: no difference reported", read.name)
			}
		}
	})
}

// TestPITReads_PeriodsHaveTeeth: with the period table, a period row that does
// not match the history makes every kind of read differ, but for the page,
// which does not read the table.
func TestPITReads_PeriodsHaveTeeth(t *testing.T) {
	f, pool := pitDatabase(t, postgres.Migrate)
	const tenant spi.TenantID = "pit-periods"
	model := spi.ModelRef{EntityName: "pit-periods", ModelVersion: "1"}
	recreateEntity(t, f, pool, tenant, model, "e")
	// One millisecond apart, so that version 3 is updated lately at t4 too.
	pinVersions(t, pool, string(tenant), "e", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00.001Z",
		"2026-01-01T00:00:00.002Z", "2026-01-01T00:00:00.003Z")
	t3 := time.Date(2026, 1, 1, 0, 0, 0, 2_000_000, time.UTC)
	t4 := t3.Add(time.Millisecond)
	h := pitHistory{Tenants: []spi.TenantID{tenant}, Models: []spi.ModelRef{model}, Instants: []time.Time{t3, t4}}
	if d := comparePITReads(t, f, pool, h); len(d) > 0 {
		t.Fatalf("differences before a period is damaged:\n%s", strings.Join(d, "\n"))
	}
	for _, damage := range []struct {
		name, sql string
		at        time.Time
	}{
		{"the period ends one microsecond late", `UPDATE entity_periods
			SET period = tstzrange(lower(period), upper(period) + interval '1 microsecond', '[)') WHERE version = 3`, t4},
		{"the period is missing", `DELETE FROM entity_periods WHERE version = 3`, t3},
	} {
		if tag, err := pool.Exec(context.Background(), damage.sql); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("%s: %v, %d rows", damage.name, err, tag.RowsAffected())
		}
		h.Instants = []time.Time{damage.at}
		diffs := comparePITReads(t, f, pool, h)
		for _, read := range pitReads(damage.at) {
			differs := slices.ContainsFunc(diffs, func(d string) bool { return strings.HasPrefix(d, read.name+": ") })
			if want := read.name != "GetPage"; differs != want {
				t.Errorf("%s: %s differs %t, want %t", damage.name, read.name, differs, want)
			}
		}
	}
}
