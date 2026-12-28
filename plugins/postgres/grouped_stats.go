package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	spi "github.com/cyoda/cyoda-go-spi"
)

// This file implements spi.EntityStore.Iterate and spi.GroupedAggregator on
// *entityStore for the grouped entity statistics query endpoint
// (POST /api/entity/stats/{name}/{version}/query).
//
//   - Iterate plans its filter as Search does (planFor, query_planner.go) and
//     matches the residual, when there is one, inside Next().
//   - GroupedAggregate pushes COUNT/SUM/AVG/MIN/MAX *and* STDDEV_SAMP as a
//     native SQL GROUP BY. STDDEV_SAMP is numerically stable, so every request
//     shape is pushable as long as no residual is involved. At a point in time
//     the same GROUP BY runs once over the two parts of the read (pit_read.go),
//     committed-only.
//
// Decline case (return spi.ErrAggregationNotPushdownable):
//   - The filter has a residual: a GROUP BY over rows that still have to be
//     matched counts rows the filter does not match.
//   - Two SQL groups have one key, and the request asks for an aggregate or
//     reaches its bound (mergeGroups).
//   - An aggregate overflows float8 on the way to its result
//     (isAggregateOverflow), and the statement did not run in the caller's
//     transaction, which its failure aborts.
//
// Cardinality detection: LIMIT MaxBuckets+1 and surface
// ErrGroupCardinalityExceeded the moment we observe MaxBuckets+1 rows.
//
// A metadata-only statement groups by the full expression (not the column
// alias). A statement that reads the document computes its group keys and
// aggregate arguments in an inner query that reads each document once, and
// groups by that query's columns (groupedDocOnceQuery).

// Compile-time interface check. The spi.EntityStore assertion in
// searcher.go covers Iterate.
var _ spi.GroupedAggregator = (*entityStore)(nil)

// Iterate implements spi.EntityStore.Iterate.
//
// Returns an iterator over entities in the model matching filter. Pushable
// filter parts go into SQL WHERE; the residual is matched inside Next().
//
// PointInTime (when non-nil) reads the entities unchanged since the instant
// from entities, and the version at the instant of those changed since from
// entity_versions (pitScanQuery). It is committed-only — it ignores any
// ambient transaction and runs through committedQuerier (search_base.go), like
// GetAsAt/GetPage(asAt) and Search with a PointInTime.
//
// Ordering: empty OrderBy means unspecified (a deterministic entity_id
// COLLATE "C" order is still emitted — a conformant, if stronger-than-
// required, choice within "unspecified"); a non-empty OrderBy is honoured via
// orderTerms, shared with Search. A non-empty OrderBy with an ambient
// transaction is unsupported per the spi.EntityStore.Iterate doc — rejected up front,
// before any query is built. Postgres runs every transaction as a real
// pgx.Tx and could technically order an in-tx scan natively, but the SPI
// contract draws this line uniformly across backends, so it is honoured here
// even though this backend does not need the restriction for correctness.
//
// TrackingRead: when set, current-state (PointInTime == nil) iteration
// records each yielded entity's observed version into the ambient
// transaction's read-set via recordReadIfInTx, exactly like Search's
// TrackingRead block — but recorded per-entity as Next() yields it, since
// Iterate streams rather than collecting a slice up front.
// recordReadIfInTx no-ops when no transaction is active, so this is a plain
// no-op outside a transaction (including the async-search ceiling path
// below, which never runs inside one).
//
// Ceiling: under the same three-way gate searchCommitted uses (a context the
// AsyncSearchStore marked, a pool to open a dedicated transaction on, and no
// transaction already active — an async job never runs in one, so this is a
// guard, not a branch the production path takes), the scan runs in its own
// transaction with the async-search statement ceiling raised via SET LOCAL.
// See iterateUnderOwnCeiling.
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
	if len(opts.OrderBy) > 0 && spi.GetTransaction(ctx) != nil {
		return nil, fmt.Errorf("Iterate: ordered iteration inside a transaction is unsupported")
	}

	baseQuery, baseArgs, residual, err := s.iterateQuery(s.currentRoot(), model, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("Iterate: %w", err)
	}

	// TrackingRead is gated exactly like Search's: current-state only
	// (PointInTime == nil — an in-tx point-in-time read is committed-only and
	// tracks nothing, consistent with GetAsAt), and only when
	// requested. Bound as a closure so postgresIter's Next() can call it
	// per-entity without knowing about entityStore/TransactionManager.
	var recordRead func(id string, version int64)
	if opts.TrackingRead && opts.PointInTime == nil && s.tm != nil {
		recordRead = func(id string, version int64) { s.tm.recordReadIfInTx(ctx, id, version) }
	}

	if ceiling, ok := searchScanCeiling(ctx); ok && s.pool != nil && spi.GetTransaction(ctx) == nil {
		return s.iterateUnderOwnCeiling(ctx, ceiling, baseQuery, baseArgs, residual)
	}

	// A point-in-time iteration is committed-only, so it runs OFF any ambient
	// transaction through committedQuerier (search_base.go) — s.q would resolve
	// the caller's pgx.Tx and yield that transaction's own uncommitted writes.
	// The ceiling branch above already reads committed-only by construction (it
	// opens a transaction of its own, and only ever when none is active).
	q := s.q
	if opts.PointInTime != nil {
		q = s.committedQuerier()
	}

	rows, err := q.Query(ctx, baseQuery, baseArgs...)
	if err != nil {
		return nil, fmt.Errorf("iterate query: %w", err)
	}
	return &postgresIter{
		ctx:        ctx,
		rows:       rows,
		residual:   residual,
		recordRead: recordRead,
	}, nil
}

// iterateQuery is the statement Iterate runs and the filter its rows are
// matched against again in Go, nil when the statement decides the filter on
// its own. root is the document root of a statement over entities. The
// statement has no LIMIT: the caller stops the stream.
func (s *entityStore) iterateQuery(root docRoot, model spi.ModelRef, filter spi.Filter, opts spi.IterateOptions) (string, []any, *spi.PreparedFilter, error) {
	// Zero-value Filter means "match all" per the spi.EntityStore.Iterate contract.
	if opts.PointInTime != nil {
		plans, err := planAt(filter, root)
		if err != nil {
			return "", nil, nil, err
		}
		query, args, err := s.pitScanQuery(model.EntityName, model.ModelVersion, *opts.PointInTime, plans, opts.OrderBy, 0)
		return query, args, plans.unchanged.residual, err
	}
	plan, err := planFor(filter, root)
	if err != nil {
		return "", nil, nil, err
	}
	query, args, err := s.entityScanQuery(model.EntityName, model.ModelVersion, plan, opts.OrderBy)
	return query, args, plan.residual, err
}

// iterateUnderOwnCeiling runs the scan in a transaction whose first
// statement replaces the interactive statement ceiling with the
// async-search one — the Iterate mirror of searchUnderOwnCeiling
// (searcher.go). SET LOCAL, never SET, for the same reason: the ceiling must
// die with the transaction rather than riding the pooled connection back to
// cap or uncap whatever interactive statement borrows it next.
//
// Unlike searchUnderOwnCeiling, the scan here does not run to completion
// before returning: Iterate hands back an Iterator the caller drives with
// its own Next() calls, so the transaction — and its rollback — must outlive
// this function. Ownership of tx passes to the returned postgresIter, whose
// Close() performs the rollback (mirroring searcher.go's rollback-on-
// WithoutCancel reasoning: Close may run after the caller's own context has
// been cancelled or expired, and rolling back on an expired context destroys
// the pooled connection instead of returning it). Every early-exit path
// below — before an iterator exists to own that responsibility — rolls the
// transaction back itself, so the transaction is rolled back exactly once on
// every exit: early failure here, or Close() once an iterator is handed out.
//
// A statement_timeout cancellation (57014) reached mid-iteration surfaces
// through pgx.Rows.Err() during Next(), not here — postgresIter classifies
// that error through classifyScanErr (set below) so it comes back wrapping
// spi.ErrSearchCeilingExceeded the same way a same-shaped Search failure does.
func (s *entityStore) iterateUnderOwnCeiling(
	ctx context.Context,
	ceiling time.Duration,
	baseQuery string,
	baseArgs []any,
	residual *spi.PreparedFilter,
) (spi.Iterator, error) {
	// Acquire-only deadline, cancelled the moment Begin has returned — see
	// newAcquireContext. A deadline that reached the transaction handle would
	// cancel the scan when the acquire window closed, which is the opposite of
	// giving it room to run.
	acquireCtx, cancelAcquire := newAcquireContext(ctx, s.acquireTimeout)
	tx, err := s.pool.Begin(acquireCtx)
	cancelAcquire()
	if err != nil {
		return nil, classifyAcquireErr(ctx, acquireCtx, "begin async search iterate", err)
	}

	// The tenant RLS policies read, matching what TransactionManager.Begin does
	// for every other transaction this plugin opens. set_config rather than SET
	// LOCAL because PostgreSQL's SET takes no bound parameters.
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_tenant', $1, true)", string(s.tenantID)); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("set tenant for async search iterate: %w", classifyError(err))
	}

	// pgDurationMillis, never a Go duration string: PostgreSQL's time units are
	// us/ms/s/min/h/d — "m" is not among them — and Go renders 30 minutes as
	// "30m0s", which is invalid twice over.
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = "+pgDurationMillis(ceiling)); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("set search iterate ceiling: %w", classifyError(err))
	}

	rows, err := tx.Query(ctx, baseQuery, baseArgs...)
	if err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return nil, s.classifyScanError(fmt.Errorf("iterate query: %w", err))
	}

	return &postgresIter{
		ctx:             ctx,
		rows:            rows,
		residual:        residual,
		tx:              tx,
		classifyScanErr: s.classifyScanError,
	}, nil
}

// shiftPlaceholders renumbers $N tokens in s, adding offset to each. Used to
// merge planFor's WHERE fragment (which starts at $1) into a query that
// has already used $1..$offset for base args (tenant/model/PIT).
//
// The transformation is purely lexical on $N where N is a decimal integer
// directly following '$'. planFor writes no other '$' (binder.bind), so a
// byte-level rewrite is sufficient and avoids pulling in a full SQL parser.
func shiftPlaceholders(s string, offset int) string {
	if offset == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			b.WriteByte(s[i])
			continue
		}
		// Collect the run of digits after '$'.
		j := i + 1
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j == i+1 {
			// Lone '$' with no digits — preserve verbatim.
			b.WriteByte('$')
			continue
		}
		var n int
		for k := i + 1; k < j; k++ {
			n = n*10 + int(s[k]-'0')
		}
		fmt.Fprintf(&b, "$%d", n+offset)
		i = j - 1
	}
	return b.String()
}

// postgresIter wraps pgx.Rows, matching the residual filter, when the plan has
// one, inside Next() before yielding each row. Err() is sticky; Close() is
// idempotent; ctx cancellation is observed.
type postgresIter struct {
	ctx      context.Context
	rows     pgx.Rows
	residual *spi.PreparedFilter

	// recordRead, when non-nil, is called with the id and observed version of
	// every entity Next() yields — Iterate's TrackingRead read-set recording.
	// nil when TrackingRead was not requested, PointInTime narrowed the read
	// to committed-only, or this iterator is the ceiling-scoped async-search
	// scan (which never runs inside a transaction, so recording would be a
	// no-op anyway). See Iterate's doc comment (grouped_stats.go).
	recordRead func(id string, version int64)

	// tx and classifyScanErr are set only by iterateUnderOwnCeiling — the
	// async-search ceiling-scoped scan opens its own transaction, and because
	// this iterator outlives that function, ownership of both the rollback
	// and the mid-scan error classification moves here. tx is nil for every
	// other Iterate call, which runs through the context-resolving Querier
	// and never owns a transaction to close.
	tx              pgx.Tx
	classifyScanErr func(error) error

	cur    *spi.Entity
	err    error
	closed bool
}

func (it *postgresIter) Next() bool {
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
		e, err := scanEntity(it.rows)
		if err != nil {
			it.err = fmt.Errorf("scan iterate row: %w", err)
			return false
		}
		if it.residual != nil && !evalPostFilter(*it.residual, e) {
			continue
		}
		if it.recordRead != nil {
			it.recordRead(e.Meta.ID, e.Meta.Version)
		}
		it.cur = e
		return true
	}
	if err := it.rows.Err(); err != nil {
		wrapped := fmt.Errorf("row iteration: %w", err)
		// A statement_timeout cancellation (57014) reaching the ceiling-scoped
		// scan mid-iteration must be classified the same way a same-shaped
		// Search failure is (searcher.go's classifyScanError) — otherwise the
		// caller sees a raw driver error rather than the ceiling sentinel, and
		// an operator's log names the wrong knob or none at all.
		if it.classifyScanErr != nil {
			it.err = it.classifyScanErr(wrapped)
		} else {
			it.err = wrapped
		}
	}
	return false
}

func (it *postgresIter) Entity() *spi.Entity { return it.cur }
func (it *postgresIter) Err() error          { return it.err }

func (it *postgresIter) Close() error {
	if it.closed {
		return nil
	}
	it.closed = true
	it.cur = nil
	if it.rows != nil {
		it.rows.Close()
	}
	if it.tx != nil {
		// Rollback on a context derived WithoutCancel: mirrors
		// searchUnderOwnCeiling (searcher.go). Close may run after the
		// caller's own context has been cancelled or has expired — including
		// via the ceiling itself firing mid-scan — and a rollback issued on an
		// already-expired context destroys the pooled connection instead of
		// returning it. Idempotent via the it.closed guard above: this runs
		// at most once per iterator regardless of how many times Close() is
		// called, and every early-error exit in iterateUnderOwnCeiling rolls
		// back itself without ever handing out an iterator, so the
		// transaction is rolled back exactly once on every code path.
		_ = it.tx.Rollback(context.WithoutCancel(it.ctx))
	}
	return nil
}

// GroupedAggregate implements spi.GroupedAggregator. Returns
// ErrAggregationNotPushdownable for request shapes the SQL path cannot
// safely cover (the list at the top of this file: a residual filter, two
// spellings of one date where the request has an aggregate or the statement
// reaches its bound, an aggregate that overflows); the caller is expected to
// fall back to Iterate-driven streaming tally.
func (s *entityStore) GroupedAggregate(
	ctx context.Context,
	model spi.ModelRef,
	groupBy []spi.GroupExpr,
	filter spi.Filter,
	opts spi.GroupedAggregationsOptions,
) ([]spi.GroupedAggregateBucket, error) {
	if err := validateFilterPaths(filter); err != nil {
		return nil, err
	}
	// Group-by and aggregation paths are held to the same grammar, and
	// validated HERE rather than only inside groupExprToSQL /
	// aggregateExprToSQL: those run after the residual-filter decline below, so
	// a request that carried a residual filter had its malformed path reported
	// as ErrAggregationNotPushdownable. The service layer takes that as "stream
	// it instead" and the streaming tally resolves the malformed path to
	// nothing, bucketing every entity as null — a wrong-but-available answer,
	// and the same input classified differently per backend (memory validates
	// both unconditionally). The checks inside the two translators stay: they
	// are the injection guard at the point of interpolation, not the
	// client-error classification.
	if err := validateGroupAndAggregatePaths(groupBy, opts.Aggregations); err != nil {
		return nil, err
	}
	q, args, groupPaths, err := groupedAggregateQuery(string(s.tenantID), s.periods, s.currentRoot(), model, groupBy, filter, opts)
	if err != nil {
		return nil, err
	}
	var qr Querier = s.q
	if opts.PointInTime != nil {
		qr = s.committedQuerier()
	}
	// A statement in the caller's transaction that fails aborts it, and the
	// tally could read nothing more there, so an overflow is declined only
	// outside one.
	declineOverflow := opts.PointInTime != nil || spi.GetTransaction(ctx) == nil

	rows, err := qr.Query(ctx, q, args...)
	if declineOverflow && isAggregateOverflow(err) {
		return nil, spi.ErrAggregationNotPushdownable
	}
	if err != nil {
		return nil, fmt.Errorf("grouped aggregate query: %w", err)
	}
	defer rows.Close()

	// Build scan destinations once. Each group-key column is a text or NULL
	// (groupExprToSQL), the count is int64, each aggregate is a nullable
	// float64.
	nGroups := len(groupBy)
	nAggs := len(opts.Aggregations)
	groupVals := make([]*string, nGroups)
	var countVal int64
	aggVals := make([]*float64, nAggs)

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
		bucket := spi.GroupedAggregateBucket{
			GroupKey: make([]spi.GroupKeyEntry, nGroups),
			Count:    countVal,
		}
		for i, gv := range groupVals {
			v, err := groupKeyOf(gv, groupBy[i])
			if err != nil {
				return nil, fmt.Errorf("GroupedAggregate: %w", err)
			}
			bucket.GroupKey[i] = spi.GroupKeyEntry{
				Path:  groupPaths[i],
				Value: v,
			}
		}
		if nAggs > 0 {
			bucket.Aggregations = make(map[string]any, nAggs)
			for i, a := range opts.Aggregations {
				if aggVals[i] != nil {
					bucket.Aggregations[a.Alias] = *aggVals[i]
				} else {
					bucket.Aggregations[a.Alias] = nil
				}
			}
		}
		out = append(out, bucket)
	}
	if err := rows.Err(); declineOverflow && isAggregateOverflow(err) {
		return nil, spi.ErrAggregationNotPushdownable
	} else if err != nil {
		return nil, fmt.Errorf("iterate grouped rows: %w", err)
	}

	return mergeGroups(out, opts)
}

// groupKeyOf is the kernel's key in the dimension g of an SQL group, whose
// column groupExprToSQL renders: a state, or a data value as JSON text.
func groupKeyOf(column *string, g spi.GroupExpr) (any, error) {
	switch {
	case column == nil:
		return nil, nil
	case g.Kind == spi.GroupExprState:
		return spi.GroupKeyValue(g, &spi.Entity{Meta: spi.EntityMeta{State: *column}})
	}
	return spi.GroupKeyOfJSON(g, []byte(*column))
}

// mergeGroups turns SQL's groups into the kernel's. SQL tells apart every two
// values with different keys, but also two spellings of one date, which have
// one key; their groups become one.
//
// That needs every group and a count alone: the aggregates of two groups are
// not added up here, and beyond the bound the statement stops before the last
// group. Such a request is declined, and the streaming tally answers it. More
// merged groups than the bound exceed it, whatever else there is. On a stale
// schema the statement can stop at the bound before the group whose key it
// cannot type, and the request then reports the bound, not spi.ErrStaleSchema;
// either way the answer is never wrong data.
func mergeGroups(groups []spi.GroupedAggregateBucket, opts spi.GroupedAggregationsOptions) ([]spi.GroupedAggregateBucket, error) {
	merged := make([]spi.GroupedAggregateBucket, 0, len(groups))
	at := make(map[string]int, len(groups))
	for _, g := range groups {
		key := spi.EncodeGroupKey(g.GroupKey)
		if i, ok := at[key]; ok {
			merged[i].Count += g.Count
			continue
		}
		at[key] = len(merged)
		merged = append(merged, g)
	}
	switch {
	case opts.MaxBuckets > 0 && len(merged) > opts.MaxBuckets:
		return nil, spi.ErrGroupCardinalityExceeded
	case len(merged) == len(groups):
		return merged, nil
	case len(opts.Aggregations) > 0, opts.MaxBuckets > 0 && len(groups) > opts.MaxBuckets:
		return nil, spi.ErrAggregationNotPushdownable
	}
	return merged, nil
}

// isAggregateOverflow reports whether err is PostgreSQL finding a value of an
// aggregate beyond the range of float8. It can be an intermediate one, of a
// result within the range: AVG keeps a sum of squares and raises on 1e200 and
// 2e200. The streaming tally defines the answer, so such a request is left to
// it. No other part of the statement raises this error: cyoda_try_float8
// catches it, and the numeric operands of the filter are within numeric's
// range.
func isAggregateOverflow(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.NumericValueOutOfRange
}

// groupedAggregateQuery is GroupedAggregate's statement and arguments, with
// the response path of each group key. periods is the installation mode, and
// root the document root of a statement over entities. A filter with a residual
// is declined with spi.ErrAggregationNotPushdownable: the GROUP BY would count
// rows the residual rejects, and the streaming tally answers instead.
func groupedAggregateQuery(tenant string, periods bool, root docRoot, model spi.ModelRef, groupBy []spi.GroupExpr, filter spi.Filter, opts spi.GroupedAggregationsOptions) (string, []any, []string, error) {
	// Zero-value Filter means "match all" (same convention as Iterate).
	// Over the current state there is one plan, plans.unchanged.
	pit := opts.PointInTime != nil
	args := []any{tenant, model.EntityName, model.ModelVersion}
	var plans pitPlans
	var err error
	if pit {
		args = append(args, *opts.PointInTime)
		plans, err = planAt(filter, root)
	} else {
		plans.unchanged, err = planFor(filter, root)
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("GroupedAggregate: %w", err)
	}
	plan := plans.unchanged
	if plan.residual != nil {
		return "", nil, nil, spi.ErrAggregationNotPushdownable
	}
	g, err := groupingOver(root, groupBy, opts.Aggregations)
	if err != nil {
		return "", nil, nil, err
	}

	var q string
	reads := plan.reads.or(g.reads)
	switch {
	case !reads.any():
		// No data path is grouped by, so the state is the only group key.
		cols := pitMeta
		if stateOnlyFilter(filter) {
			cols = pitStateOnly
		}
		q = groupedMetaQuery(g.keys, pit, periods, cols, plan.averageTenant, plan.where, len(args))
		args = append(args, plan.args...)
	case pit:
		changed, err := groupingOver(plans.changed.root, groupBy, opts.Aggregations)
		if err != nil {
			return "", nil, nil, err
		}
		rows, filterArgs := pitDocRows(periods,
			scanPart{cols: g.scalars(), plan: plan, decompress: reads.decompressed},
			scanPart{cols: changed.scalars(), plan: plans.changed, decompress: plans.changed.reads.or(changed.reads).decompressed},
			len(args))
		q = groupedDocOnceQuery(g, rows)
		args = append(args, filterArgs...)
	default:
		q = groupedDocOnceQuery(g, docOnceScanQuery(g.scalars(), "", plan, reads.decompressed, len(args)))
		args = append(args, plan.args...)
	}
	// Cardinality detection: select one over the cap so we can detect
	// overflow without an extra COUNT(DISTINCT) round-trip.
	limit := opts.MaxBuckets + 1
	if opts.MaxBuckets <= 0 {
		limit = 0 // 0 disables LIMIT, treat as unbounded
	}
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT $%d", len(args)+1)
		args = append(args, limit)
	}
	return q, args, g.paths, nil
}

// grouping is a request's group keys and aggregates in SQL, over one document
// root.
type grouping struct {
	keys, paths         []string // each group key's expression and response path
	aggFormats, aggArgs []string // each aggregate, as aggregateExprToSQL gives it
	reads               docReads
}

// groupingOver renders groupBy and aggs over root.
func groupingOver(root docRoot, groupBy []spi.GroupExpr, aggs []spi.AggregateExpr) (grouping, error) {
	d := &docReader{root: root}
	var g grouping
	for _, by := range groupBy {
		expr, path, err := groupExprToSQL(by, d)
		if err != nil {
			return grouping{}, err
		}
		g.keys, g.paths = append(g.keys, expr), append(g.paths, path)
	}
	for _, a := range aggs {
		format, arg, err := aggregateExprToSQL(a, d)
		if err != nil {
			return grouping{}, err
		}
		g.aggFormats, g.aggArgs = append(g.aggFormats, format), append(g.aggArgs, arg)
	}
	g.reads = d.reads
	return g, nil
}

// scalars is the projection of the rows groupedDocOnceQuery groups: the group
// keys gk_i and the aggregate arguments ag_j.
func (g grouping) scalars() string {
	cols := make([]string, 0, len(g.keys)+len(g.aggArgs))
	for i, expr := range g.keys {
		cols = append(cols, fmt.Sprintf("%s AS gk_%d", expr, i))
	}
	for j, arg := range g.aggArgs {
		cols = append(cols, fmt.Sprintf("%s AS ag_%d", arg, j))
	}
	return strings.Join(cols, ", ")
}

// groupedMetaQuery is GroupedAggregate's statement, up to (not including) its
// LIMIT, for a request that reads no document: no aggregates, and neither a
// group expression nor the filter reads one. It runs over the current-state
// table or, at an instant, over pitMetaRows, committed-only; neither projects
// a document, so the plan reads none.
//
// At an instant the filter is applied inside each part of pitMetaRows, where
// every column it may name is in scope, and the grouping runs once above them:
// a group can have members in both. cols is what the parts project, periods the
// installation mode, and averageTenant the form of the tenant
// (currentTenantTerm).
//
// baseArgs is the number of placeholders the base consumes; the filter's own placeholders are shifted past them.
func groupedMetaQuery(groupExprs []string, pit, periods bool, cols pitCols, averageTenant bool, where string, baseArgs int) string {
	if where != "" {
		where = shiftPlaceholders(where, baseArgs)
	}
	selectParts := make([]string, 0, len(groupExprs)+1)
	for i, expr := range groupExprs {
		selectParts = append(selectParts, fmt.Sprintf("%s AS gk_%d", expr, i))
	}
	q := "SELECT " + strings.Join(append(selectParts, "COUNT(*) AS gs_count"), ", ")
	if pit {
		q += " FROM (" + pitMetaRows(periods, cols, averageTenant, where) + ") pit"
	} else {
		q += " FROM entities WHERE " + currentTenantTerm(averageTenant) + " AND model_name = $2 AND model_version = $3 AND NOT deleted" + andFilter(where)
	}
	if len(groupExprs) > 0 {
		// GROUP BY uses full expressions (not aliases) for portability.
		q += " GROUP BY " + strings.Join(groupExprs, ", ")
	}
	return q
}

// groupedDocOnceQuery is GroupedAggregate's statement, up to (not including)
// its LIMIT, for a request that reads the document. rows reads each row's
// document once (docOnceScanQuery, and at an instant pitDocRows) and projects
// only g's scalars. The grouping above it, sorted or hashed, therefore never
// carries a document, and at an instant it groups the members of both parts
// together. OFFSET 0 keeps the planner from pulling rows up into the grouping.
func groupedDocOnceQuery(g grouping, rows string) string {
	outer := make([]string, 0, len(g.keys)+1+len(g.aggArgs))
	keys := make([]string, 0, len(g.keys))
	for i := range g.keys {
		outer = append(outer, fmt.Sprintf("gk_%d::text", i))
		keys = append(keys, fmt.Sprintf("gk_%d", i))
	}
	outer = append(outer, "COUNT(*) AS gs_count")
	for j, format := range g.aggFormats {
		outer = append(outer, fmt.Sprintf(format, fmt.Sprintf("ag_%d", j))+fmt.Sprintf(" AS agg_%d", j))
	}
	q := "SELECT " + strings.Join(outer, ", ") + " FROM (" + rows + " OFFSET 0) g"
	if len(keys) > 0 {
		q += " GROUP BY " + strings.Join(keys, ", ")
	}
	return q
}

// ErrInvalidGroupExpr signals a malformed spi.GroupExpr reaching the plugin.
// Inputs are normally validated upstream; this is defence-in-depth.
var ErrInvalidGroupExpr = errors.New("invalid group expression")

// groupExprToSQL translates a spi.GroupExpr into a SQL expression and the
// canonical path string that ends up in the response GroupKeyEntry.Path.
//
// Safety invariant: g.Path (for GroupExprDataPath) MUST be validated by
// validateJSONPath before interpolation. We re-validate at the SQL boundary
// as defence-in-depth — a malformed path surfaces as a validation error
// rather than malformed SQL.
//
// A data path groups by the jsonb value of the decompressed document, read
// through d: no index serves a grouping. jsonb equality is the kernel's
// equality of keys but for dates: it compares numbers by value (5, 5.0), texts
// by their characters, and never two kinds. An object, an array and a JSON null
// are NULL, as an absent value is.
func groupExprToSQL(g spi.GroupExpr, d *docReader) (string, string, error) {
	switch g.Kind {
	case spi.GroupExprState:
		// The state column, which every statement has in scope.
		return "state", "state", nil
	case spi.GroupExprDataPath:
		if err := validateJSONPath(g.Path); err != nil {
			return "", "", err
		}
		value := jsonbExtractJSONB(d.whole(), g.Path)
		return fmt.Sprintf("CASE WHEN jsonb_typeof(%[1]s) IN ('string','number','boolean') THEN %[1]s END", value), g.Path, nil
	default:
		return "", "", fmt.Errorf("%w: unknown kind %d", ErrInvalidGroupExpr, g.Kind)
	}
}

// ErrInvalidAggregate signals a malformed AggregateExpr reaching the plugin.
var ErrInvalidAggregate = errors.New("invalid aggregate expression")

// aggregateExprToSQL translates AggSum/AggAvg/AggMin/AggMax/AggStdev into the
// matching SQL aggregate, a format whose %[1]s is the column of the argument,
// and that argument. Stdev is pushed natively via STDDEV_SAMP, which is
// numerically stable on postgres, except for a group of very small values.
// STDDEV_SAMP squares the differences between the values, and when every
// value is below 1e-120 those squares can fall below float8's normal numbers
// and lose the answer: 1e-300 and 2e-300 give 0. Such a group's deviation is
// 'NaN', a value that is not a finite number, which the grouped statistics
// service answers through its tally. From a
// largest magnitude M of 1e-120 up the answer holds: unless the values are all
// equal, one differs from the value of magnitude M by at least M·2^-53, so the
// sum of squares is at least about 1e-272, and a square too small for a normal
// float8 is negligible beside it.
//
// The argument is the field as the streaming tally reads it: a JSON number as
// float8, and NULL, which every aggregate skips, for anything else — text that
// looks like a number included — and for a number beyond float8's range. A
// number too small for float8 is 0: cyoda_try_float8 is NULL for it, as for one
// that is too large, and the two lie on either side of 1.
//
// The argument reads the decompressed document through d: no index serves an
// aggregate.
//
// Safety invariant: a.Field is re-validated at the SQL boundary even though
// the caller validates it.
func aggregateExprToSQL(a spi.AggregateExpr, d *docReader) (format, arg string, err error) {
	if err := validateJSONPath(a.Field); err != nil {
		return "", "", err
	}
	root := d.whole()
	value := jsonbExtractJSONB(root, a.Field)
	arg = fmt.Sprintf("CASE WHEN jsonb_typeof(%s) = 'number' THEN COALESCE(cyoda_try_float8(%s), CASE WHEN abs(cyoda_jsonb_numeric(%s)) < 1 THEN 0 END) END",
		value, jsonbExtractText(root, a.Field), value)
	switch a.Op {
	case spi.AggSum:
		return "SUM(%[1]s)", arg, nil
	case spi.AggAvg:
		return "AVG(%[1]s)", arg, nil
	case spi.AggMin:
		return "MIN(%[1]s)", arg, nil
	case spi.AggMax:
		return "MAX(%[1]s)", arg, nil
	case spi.AggStdev:
		return "CASE WHEN MAX(abs(%[1]s)) > 0 AND MAX(abs(%[1]s)) < 1e-120 THEN 'NaN'::float8 ELSE STDDEV_SAMP(%[1]s) END", arg, nil
	default:
		return "", "", fmt.Errorf("%w: unknown op %q", ErrInvalidAggregate, a.Op)
	}
}

// ---------- Post-filter evaluator (residual application) ----------

// evalPostFilter evaluates an already-prepared residual filter against a
// decoded entity in Go. It takes a prepared filter so the operand parse, type
// bucketing and regex compilation happen once per query at the plan site rather
// than once per row here.
//
// It is given entity.Data, the entity's domain data; meta is reached through
// Source: SourceMeta, which reads entity.Meta.
func evalPostFilter(p spi.PreparedFilter, entity *spi.Entity) bool {
	return p.Match(entity.Data, entity.Meta)
}
