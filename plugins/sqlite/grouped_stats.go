package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
)

// This file implements spi.EntityStore.Iterate and spi.GroupedAggregator on
// *entityStore for the grouped entity statistics query endpoint
// (POST /api/entity/stats/{name}/{version}/query).
//
// Design (spec §6.2):
//   - Iterate reuses the existing planFor() WHERE-pushdown machinery and
//     evaluateFilter() residual evaluator from searcher.go, exactly mirroring
//     Search's pre-filter + post-filter pattern. The only structural
//     difference is that results are streamed through an Iterator wrapper
//     around sql.Rows instead of being collected into a slice.
//   - GroupedAggregate pushes COUNT/SUM/AVG/MIN/MAX as a native SQL GROUP BY.
//     It opts out (ErrAggregationNotPushdownable) whenever the request shape
//     can't be safely pushed:
//       * any AggStdev requested (D9 — sqlite has no native STDDEV and the
//         single-pass numerically-unsafe formula isn't acceptable; service
//         layer falls through to Iterate-streaming-tally with Welford).
//       * the filter has a residual (post-aggregation residual application
//         can't reconstruct per-bucket counts safely).
//     With opts.PointInTime set it aggregates the latest version of each
//     entity at or before that instant (committed only, on the read pool),
//     over the same group / aggregate / filter SQL as the live read.
//
// Cardinality detection follows D17: we LIMIT MaxBuckets+1 and surface
// ErrGroupCardinalityExceeded the moment we observe MaxBuckets+1 rows.
//
// GROUP BY uses the full extractor expression (not the column alias) for
// portability across SQL dialects — even where sqlite would accept alias
// references, we don't rely on it.

// Compile-time interface check. The spi.EntityStore assertion in
// entity_store.go covers Iterate.
var _ spi.GroupedAggregator = (*entityStore)(nil)

// Iterate implements spi.EntityStore.Iterate.
//
// Returns an iterator over entities in the model matching filter. Pushable
// filter parts go into SQL WHERE; the residual is applied inside Next() via
// the same evaluateFilter() used by Search.
//
// PointInTime (when non-nil) walks entity_versions at the requested snapshot
// time (snapshotRowsQuery), matching getSnapshot and GetAsAt.
//
// In-tx semantics (D11 RYW): when a transaction is active and PointInTime
// is NOT set, the iterator streams the same overlay
// (entity_versions @ tx.SnapshotTime + tx.Buffer − tx.Deletes) through one
// cursor (tx_overlay.go). Without this branch, grouped-stats would query
// the `entities` table directly and miss buffered writes / fail to mask
// buffered deletes, violating read-your-writes promised by spec D11.
//
// A point-in-time read is committed-only: with PointInTime set, an ambient
// transaction is ignored and its buffer is not overlaid. The read goes
// through the plain PIT path over entity_versions, as do counts and
// grouped stats at an instant.
//
// OrderBy: empty means order is unspecified (a deterministic entity_id
// order is still emitted — a conformant choice within "unspecified"); a
// non-empty OrderBy is honoured on the non-tx and point-in-time paths by the
// statements Search runs (currentRowsQuery, snapshotRowsQuery), which order
// by orderKeys. A non-empty OrderBy with an ambient transaction
// is unsupported per the EntityStore.Iterate doc — rejected up front, before either
// tx branch below runs.
func (s *entityStore) Iterate(
	ctx context.Context,
	model spi.ModelRef,
	filter spi.Filter,
	opts spi.IterateOptions,
) (spi.Iterator, error) {
	if err := validateFilterPaths(filter); err != nil {
		return nil, err
	}
	if err := validateOrderSpecs(opts.OrderBy); err != nil {
		return nil, err
	}

	tx := spi.GetTransaction(ctx)
	if len(opts.OrderBy) > 0 && tx != nil {
		return nil, fmt.Errorf("Iterate: ordered iteration inside a transaction is unsupported")
	}

	// In-tx, non-PIT: one overlay cursor (committed snapshot on readDB merged
	// with the buffer, deletes suppressed), residual applied inside the
	// stream — never a materialised merged view. See tx_overlay.go.
	if tx != nil && opts.PointInTime == nil {
		return s.iterateTx(ctx, tx, model, filter, opts.TrackingRead)
	}

	// Zero-value Filter means "match all" per the spi.EntityStore.Iterate contract.
	plan, err := planFor(filter)
	if err != nil {
		return nil, fmt.Errorf("Iterate: %w", err)
	}

	searchOpts := spi.SearchOptions{
		ModelName:    model.EntityName,
		ModelVersion: model.ModelVersion,
		PointInTime:  opts.PointInTime,
	}

	var baseQuery string
	var baseArgs []any
	pointInTime := opts.PointInTime != nil
	if pointInTime {
		baseQuery, baseArgs, err = s.snapshotRowsQuery(searchOpts, timeToMicro(*opts.PointInTime), plan, opts.OrderBy, -1)
		if err != nil {
			return nil, fmt.Errorf("Iterate: %w", err)
		}
	} else {
		baseQuery, baseArgs, err = s.currentRowsQuery(searchOpts, plan, opts.OrderBy, -1)
		if err != nil {
			return nil, fmt.Errorf("Iterate: %w", err)
		}
	}

	// Non-tx iteration streams from the dedicated reader connection (readDB),
	// not the writer db: an Iterate caller may hold rows open across an
	// arbitrary number of Next() calls, and pinning that to the writer's
	// single-connection pool would starve concurrent writes (e.g. a streamed
	// async-search SaveResults chunk) for as long as the iterator stays open.
	rows, err := s.readDB.QueryContext(ctx, baseQuery, baseArgs...)
	if err != nil {
		return nil, fmt.Errorf("iterate query: %w", err)
	}
	return &sqliteIter{
		ctx:         ctx,
		rows:        rows,
		residual:    plan.residual,
		pointInTime: pointInTime,
	}, nil
}

// sqliteIter wraps sql.Rows, applying any residual filter inside Next()
// before yielding each row. Err() is sticky; Close() is idempotent;
// ctx cancellation is observed.
type sqliteIter struct {
	ctx         context.Context
	rows        *sql.Rows
	residual    *spi.PreparedFilter
	pointInTime bool

	cur    *spi.Entity
	err    error
	closed bool
}

func (it *sqliteIter) Next() bool {
	if it.err != nil || it.closed {
		return false
	}
	if err := it.ctx.Err(); err != nil {
		it.err = err
		return false
	}
	for it.rows.Next() {
		if err := it.ctx.Err(); err != nil {
			it.err = err
			return false
		}
		e, serr := scanEntity(it.rows)
		if serr != nil {
			it.err = serr
			return false
		}
		if it.residual != nil && !evaluateFilter(*it.residual, e) {
			continue
		}
		it.cur = e
		return true
	}
	if err := it.rows.Err(); err != nil {
		it.err = fmt.Errorf("row iteration: %w", err)
	}
	return false
}

func (it *sqliteIter) Entity() *spi.Entity { return it.cur }
func (it *sqliteIter) Err() error          { return it.err }

func (it *sqliteIter) Close() error {
	if it.closed {
		return nil
	}
	it.closed = true
	it.cur = nil
	if it.rows != nil {
		return it.rows.Close()
	}
	return nil
}

// GroupedAggregate implements spi.GroupedAggregator. Returns
// ErrAggregationNotPushdownable for request shapes the SQL path cannot
// safely cover (stdev / residual filter); the caller is
// expected to fall back to Iterate-driven streaming tally.
func (s *entityStore) GroupedAggregate(
	ctx context.Context,
	model spi.ModelRef,
	groupBy []spi.GroupExpr,
	filter spi.Filter,
	opts spi.GroupedAggregationsOptions,
) ([]spi.GroupedAggregateBucket, error) {
	// Path validation runs BEFORE the stdev decline below, on every request
	// shape including a point in time. A malformed path is a client error
	// and must be classified the same way on every backend; declining first
	// would report an invalid path as ErrAggregationNotPushdownable whenever the request also asked for stdev,
	// and the service layer would then stream a filter it should have refused.
	if err := validateFilterPaths(filter); err != nil {
		return nil, err
	}
	// Group-by and aggregation paths are held to the same grammar, and
	// validated HERE rather than only inside groupExprToSQL /
	// aggregateExprToSQL: those run after the declines below, so a request
	// that also asked for stdev or carried a residual filter had its malformed
	// path reported as ErrAggregationNotPushdownable. The service layer takes
	// that as "stream it instead" and the streaming tally resolves the
	// malformed path to nothing, bucketing every entity as null — a
	// wrong-but-available answer, and the same input classified differently per
	// backend (memory validates both unconditionally). The checks inside the
	// two translators stay: they are the injection guard at the point of
	// interpolation, not the client-error classification.
	if err := validateGroupAndAggregatePaths(groupBy, opts.Aggregations); err != nil {
		return nil, err
	}
	// Planning runs spi.Prepare, which refuses a filter it cannot evaluate (an
	// unknown meta path, an operand fitting no declared type, ...). It too
	// comes before the stdev decline, for the same reason as path validation.
	// Zero-value Filter means "match all" (same convention as Iterate).
	plan, err := planFor(filter)
	if err != nil {
		return nil, fmt.Errorf("GroupedAggregate: %w", err)
	}

	// D9: sqlite has no native STDDEV and the single-pass formula is
	// numerically unsafe. Decline so service layer uses Welford in-memory.
	for _, a := range opts.Aggregations {
		if a.Op == spi.AggStdev {
			return nil, spi.ErrAggregationNotPushdownable
		}
	}
	if plan.residual != nil {
		// A SQL GROUP BY can't safely apply a residual filter after the
		// fact — it would corrupt per-bucket counts/aggregates. Defer to
		// streaming tally.
		return nil, spi.ErrAggregationNotPushdownable
	}

	groupExprs := make([]string, len(groupBy))
	groupPaths := make([]string, len(groupBy))
	for i, g := range groupBy {
		expr, path, err := groupExprToSQL(g)
		if err != nil {
			return nil, err
		}
		groupExprs[i] = expr
		groupPaths[i] = path
	}

	aggregates := make([]aggregateSQL, len(opts.Aggregations))
	for i, a := range opts.Aggregations {
		if aggregates[i], err = aggregateExprToSQL(a); err != nil {
			return nil, err
		}
	}

	q, args, queryDB := s.groupedAggregateQuery(model, groupExprs, aggregates, plan, opts)

	rows, err := queryDB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("grouped aggregate query: %w", err)
	}
	defer rows.Close()

	// Build scan destinations once. Each group-key column is a text or NULL
	// (groupExprToSQL), the count is int64, each aggregate is sql.NullFloat64.
	nGroups := len(groupExprs)
	nAggs := len(opts.Aggregations)
	groupVals := make([]sql.NullString, nGroups)
	var countVal int64
	aggVals := make([]sql.NullFloat64, nAggs)

	scanDest := make([]any, 0, nGroups+1+nAggs)
	for i := range groupVals {
		scanDest = append(scanDest, &groupVals[i])
	}
	scanDest = append(scanDest, &countVal)
	for i := range aggVals {
		scanDest = append(scanDest, &aggVals[i])
	}

	out := make([]spi.GroupedAggregateBucket, 0, 16)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := rows.Scan(scanDest...); err != nil {
			return nil, fmt.Errorf("scan grouped row: %w", err)
		}
		// D17: if we ever see MaxBuckets+1 rows, surface the cap-exceeded
		// signal. The driver may not let us short-circuit the rows.Next
		// loop cleanly, but we exit immediately on the overflow row.
		// On a stale schema the scan can reach the bound before the row
		// whose key it cannot type, and then reports the bound, not
		// spi.ErrStaleSchema; either way the answer is never wrong data.
		if opts.MaxBuckets > 0 && len(out) >= opts.MaxBuckets {
			return nil, spi.ErrGroupCardinalityExceeded
		}

		bucket := spi.GroupedAggregateBucket{
			GroupKey: make([]spi.GroupKeyEntry, nGroups),
			Count:    countVal,
		}
		for i, gv := range groupVals {
			var v any
			if gv.Valid {
				if v = gv.String; groupBy[i].Kind == spi.GroupExprDataPath {
					if v, err = spi.GroupKeyOfJSON(groupBy[i], []byte(gv.String)); err != nil {
						return nil, fmt.Errorf("GroupedAggregate: %w", err)
					}
				}
			}
			bucket.GroupKey[i] = spi.GroupKeyEntry{
				Path:  groupPaths[i],
				Value: v,
			}
		}
		if nAggs > 0 {
			bucket.Aggregations = make(map[string]any, nAggs)
			for i, a := range opts.Aggregations {
				if aggVals[i].Valid {
					bucket.Aggregations[a.Alias] = aggVals[i].Float64
				} else {
					bucket.Aggregations[a.Alias] = nil
				}
			}
		}
		out = append(out, bucket)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate grouped rows: %w", err)
	}

	return out, nil
}

// ErrInvalidGroupExpr signals a malformed spi.GroupExpr reaching the plugin.
// Inputs are normally validated upstream; this is defence-in-depth.
var ErrInvalidGroupExpr = errors.New("invalid group expression")

// groupedAggregateQuery builds the GroupedAggregate statement, grouped by
// groupExprs and filtered by plan, with its arguments, and returns the pool it
// runs on. Its columns are the group keys, the count and the aggregates.
//
// The live read aggregates the live rows of entities on the writer; an instant
// aggregates the entities as they were then (snapshotRows), committed only, on
// the read pool. A subquery computes the group keys and the aggregates' inputs
// from each row, so the grouping above it, which spans the parts of the
// candidates, carries no document.
func (s *entityStore) groupedAggregateQuery(model spi.ModelRef, groupExprs []string, aggregates []aggregateSQL, plan sqlPlan, opts spi.GroupedAggregationsOptions) (string, []any, *sql.DB) {
	searchOpts := spi.SearchOptions{ModelName: model.EntityName, ModelVersion: model.ModelVersion}
	rows, queryDB := s.currentRows(searchOpts, plan), s.db
	if opts.PointInTime != nil {
		rows, queryDB = s.snapshotRows(searchOpts, timeToMicro(*opts.PointInTime), plan), s.readDB
	}
	var inputs, keys, selected []string
	for i, expr := range groupExprs {
		key := fmt.Sprintf("gk_%d", i)
		inputs = append(inputs, expr+" AS "+key)
		keys = append(keys, key)
	}
	selected = append(selected, keys...)
	selected = append(selected, "COUNT(*) AS gs_count")
	for i, a := range aggregates {
		inputs = append(inputs, fmt.Sprintf("%s AS av_%d, %s AS al_%d", a.value, i, a.long, i))
		selected = append(selected, fmt.Sprintf("CASE WHEN MAX(al_%[2]d) THEN 9e999 ELSE %[1]s(av_%[2]d) END AS agg_%[2]d", a.fn, i))
	}
	if len(inputs) == 0 {
		inputs = []string{"1"}
	}
	q := "SELECT " + strings.Join(selected, ", ") + " FROM (" + rows.union(same(strings.Join(inputs, ", ")), -1) + ")"
	args := rows.args
	if len(keys) > 0 {
		q += " GROUP BY " + strings.Join(keys, ", ")
	}
	// One over the cap, so that an overflow is detected without a second count
	// of the groups. No cap, no bound.
	if opts.MaxBuckets > 0 {
		q += " LIMIT ?"
		args = append(args, opts.MaxBuckets+1)
	}
	return q, args, queryDB
}

// groupExprToSQL translates a spi.GroupExpr into a SQL expression and the
// canonical path string that ends up in the response GroupKeyEntry.Path.
//
// The key is spi.GroupKeyValue's, which the service's Go tally uses too when
// GroupedAggregate declines a request. Null, an object, an array, an absent
// field and an empty state are NULL. A state is its text; any other key is the
// JSON text of the typed key (groupKeySQL).
//
// Safety invariant: g.Path (for GroupExprDataPath) MUST have been validated
// via validateJSONPath; the validator's grammar permits only characters that
// cannot break out of a single-quoted JSON path literal.
func groupExprToSQL(g spi.GroupExpr) (string, string, error) {
	switch g.Kind {
	case spi.GroupExprState:
		return "NULLIF(state, '')", "state", nil
	case spi.GroupExprDataPath:
		if err := validateJSONPath(g.Path); err != nil {
			return "", "", err
		}
		return groupKeySQL(fmt.Sprintf("data -> '$.%s'", g.Path), g.Declared), g.Path, nil
	default:
		return "", "", fmt.Errorf("%w: unknown kind %d", ErrInvalidGroupExpr, g.Kind)
	}
}

// tallyReadDigits is the number of digits from which SQLite may read a JSON
// number literal differently from spi.JSONNumberFloat64.
//
// sqlite3AtoF gathers the significant digits into a 64-bit integer while it
// is below 0x1999999999999998, so it keeps the first 19 or 20 and drops the
// rest without rounding (numericMarginSteps). A literal of 19 digits or fewer
// reaches the conversion whole. sqlite3Fp10Convert2 converts that integer and
// the decimal exponent: it multiplies the integer by a power of ten held in at
// most 96 bits (a 64-bit word and a 32-bit extension, the extension zero from
// 10^0 to 10^26), keeps the top of the 128-bit product with a guard and a
// sticky bit, and rounds to nearest, ties to even. It has no exact fallback,
// so the function does not show that a whole significand is read correctly
// rounded. That rests on a measurement: on literals of 19 digits or fewer it
// matched spi.JSONNumberFloat64 on 399,790 near-halfway literals.
//
// Next to float64's limit one step decides whether the value is left out, and
// elsewhere the last digit of a minimum or a maximum.
const tallyReadDigits = 20

// ErrInvalidAggregate signals a malformed AggregateExpr reaching the plugin.
var ErrInvalidAggregate = errors.New("invalid aggregate expression")

// aggregateSQL is an aggregate in SQL: the function fn over value, unless a row
// of the group has long.
type aggregateSQL struct {
	fn    string // SUM, AVG, MIN or MAX
	value string // the row's number as REAL, NULL when it is left out
	long  string // whether the row holds a number of tallyReadDigits digits or more
}

// aggregateExprToSQL translates AggSum/AggAvg/AggMin/AggMax into the matching
// SQL aggregate over the stored JSON numbers as REAL. As in the service's Go
// tally, any other value and a number beyond binary64 range are left out, and
// the aggregate of no value is NULL. Returns an error for AggStdev (caller
// filters it out earlier) or unknown ops.
//
// The tally reads a number correctly rounded, and SQLite does so only for a
// literal of fewer than tallyReadDigits digits. A group holding a longer one
// has the aggregate 9e999, infinity: a value that is not finite, which the
// grouped statistics service answers through its tally.
//
// Safety invariant: a.Field MUST have been validated upstream — see
// validateJSONPath grammar.
func aggregateExprToSQL(a spi.AggregateExpr) (aggregateSQL, error) {
	if err := validateJSONPath(a.Field); err != nil {
		return aggregateSQL{}, err
	}
	// 9e999 reads as infinity. A test with abs() would fail on -2^63.
	col := fmt.Sprintf("CASE WHEN json_type(data, '$.%[1]s') IN ('integer','real') "+
		"AND CAST(json_extract(data, '$.%[1]s') AS REAL) > -9e999 AND CAST(json_extract(data, '$.%[1]s') AS REAL) < 9e999 "+
		"THEN CAST(json_extract(data, '$.%[1]s') AS REAL) END", a.Field)
	// The digits of the literal r are its characters before any exponent,
	// less a sign and a point. The length test spares a shorter literal the
	// string work.
	r := fmt.Sprintf("(data -> '$.%s')", a.Field)
	digits := "length(CASE WHEN instr(lower(" + r + "), 'e') > 0 THEN substr(" + r + ", 1, instr(lower(" + r + "), 'e') - 1) ELSE " + r + " END)" +
		" - (substr(" + r + ", 1, 1) = '-') - (instr(" + r + ", '.') > 0)"
	long := fmt.Sprintf("json_type(data, '$.%[1]s') IN ('integer','real') AND length(%[2]s) >= %[3]d AND %[4]s >= %[3]d",
		a.Field, r, tallyReadDigits, digits)
	switch a.Op {
	case spi.AggSum:
		return aggregateSQL{fn: "SUM", value: col, long: long}, nil
	case spi.AggAvg:
		return aggregateSQL{fn: "AVG", value: col, long: long}, nil
	case spi.AggMin:
		return aggregateSQL{fn: "MIN", value: col, long: long}, nil
	case spi.AggMax:
		return aggregateSQL{fn: "MAX", value: col, long: long}, nil
	case spi.AggStdev:
		// Caller filters stdev out before reaching us. Defence-in-depth.
		return aggregateSQL{}, fmt.Errorf("%w: stdev not pushable", ErrInvalidAggregate)
	default:
		return aggregateSQL{}, fmt.Errorf("%w: unknown op %q", ErrInvalidAggregate, a.Op)
	}
}
