package entity

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/consistency"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
)

// GroupedStatsService is the per-request dispatcher described in spec §4.
// It decides between native pushdown (spi.GroupedAggregator) and the
// streaming-tally fallback (EntityStore.Iterate + in-process accumulator).
type GroupedStatsService struct {
	maxBuckets int
	cons       *consistency.Service
}

// NewGroupedStatsService constructs a service with the configured
// cardinality ceiling. The ceiling is the value of CYODA_STATS_GROUP_MAX
// and is enforced inside both the pushdown and the streaming branches.
func NewGroupedStatsService(maxBuckets int, cons *consistency.Service) *GroupedStatsService {
	if cons == nil {
		panic("entity.NewGroupedStatsService: nil consistency service")
	}
	return &GroupedStatsService{maxBuckets: maxBuckets, cons: cons}
}

// QueryGroupedStats runs the grouped-stats query and translates the known
// domain/SPI sentinels into client-facing *common.AppError before
// returning, so every transport (HTTP now, gRPC later) surfaces the
// documented status without a per-handler switch. Unknown storage/driver
// errors are returned unchanged and surface as 500 via the transport's
// Internal fallback.
//
// fields are the model's fields the request was validated on; they type the
// condition and the group keys. refresh is the one read of the model the
// request has left ([search.ValidateRequestForModel]), nil when it has none.
// A stored value that fields cannot key (spi.ErrStaleSchema) was written
// under a newer schema: the query runs again on the schema refresh reads, and
// a value that schema cannot key either fails the request as an internal
// error. It is never keyed null.
func (s *GroupedStatsService) QueryGroupedStats(
	ctx context.Context,
	store spi.EntityStore,
	model spi.ModelRef,
	fields map[string]schema.FieldDescriptor,
	req *ValidatedGroupedStatsRequest,
	refresh search.FieldsLoader,
) ([]GroupedStatsBucket, error) {
	buckets, err := s.queryGroupedStatsInner(ctx, store, model, fields, req)
	if errors.Is(err, spi.ErrStaleSchema) && refresh != nil {
		fresh, rErr := refresh()
		switch {
		case rErr != nil:
			err = rErr
		case fresh != nil:
			buckets, err = s.queryGroupedStatsInner(ctx, store, model, fresh, req)
		}
	}
	if err != nil {
		return nil, classifyGroupedStatsError(err)
	}
	unsignZeros(buckets)
	return buckets, nil
}

// unsignZeros answers every zero aggregate as 0. Which of -0 and 0 a minimum
// or a maximum keeps depends on the order its numbers are read in, and that
// order differs between backends and the tally, so the sign of a zero is not
// part of a result.
func unsignZeros(buckets []GroupedStatsBucket) {
	for _, b := range buckets {
		for alias, v := range b.Aggregations {
			if f, ok := v.(float64); ok && f == 0 {
				b.Aggregations[alias] = 0.0
			}
		}
	}
}

// nonFiniteAggregate reports the first aggregate in aggs that is not a finite
// number.
func nonFiniteAggregate(aggs map[string]any) (alias string, value float64, found bool) {
	for alias, v := range aggs {
		if f, ok := v.(float64); ok && (math.IsInf(f, 0) || math.IsNaN(f)) {
			return alias, f, true
		}
	}
	return "", 0, false
}

// requireFiniteAggregates fails a tally result holding an aggregate that is
// not a finite number — a sum or a standard deviation beyond float64. The
// tally answers a finite number whenever the true result is one, so such a
// value is the result itself; it has no JSON form, and no other value may
// stand in for it, so the request fails as an internal error before anything
// is written.
func requireFiniteAggregates(buckets []GroupedStatsBucket) error {
	for _, b := range buckets {
		if alias, f, found := nonFiniteAggregate(b.Aggregations); found {
			return fmt.Errorf("grouped statistics: aggregation %q is %v, not a finite number", alias, f)
		}
	}
	return nil
}

// classifyGroupedStatsError maps the known sentinels to AppErrors, each of
// which still matches its sentinel with errors.Is: a stored value no schema the
// request read can key is a 500, the others are operational. Any other error
// is returned unchanged (surfaces as 500 at the transport).
func classifyGroupedStatsError(err error) error {
	if errors.Is(err, spi.ErrStaleSchema) {
		// The detail names the path and its declared types; it is logged
		// with the ticket and not answered.
		return common.Internal("grouped statistics could not key a stored value", err)
	}
	if errors.Is(err, spi.ErrGroupCardinalityExceeded) {
		return common.Operational(http.StatusUnprocessableEntity, common.ErrCodeGroupCardinalityExceeded,
			"group cardinality exceeds the configured maximum").WithCause(err)
	}
	// A backend refusing the filter it is handed is a request error, by the
	// one table search uses. Request validation has refused such a filter
	// already, so it comes only from a backend or from a schema that changed
	// in between.
	if appErr := search.ClassifyStoreQueryError(err); appErr != nil {
		return appErr
	}
	return err
}

// queryGroupedStatsInner dispatches a validated grouped-stats request
// against any storage backend. Every backend implements Iterate, so the
// query always has an execution path; GroupedAggregator is the optional
// pushdown on top of it.
//
// Decision tree (spec §4, decisions D11/D14):
//  1. Native pushdown — only when (a) store implements GroupedAggregator,
//     (b) the store accepts the shape, AND (c) we're not inside a
//     transaction (D11: tx visibility requires the streaming path).
//  2. Otherwise stream Iterate with the translated filter and tally.
//
// A condition that will not translate is refused before either branch, so
// neither ever sees a filter that does not match the request, and neither
// scans the whole model to re-match a predicate in this process.
//
// A native result holding an aggregate that is not a finite number falls
// through to the tally: a native aggregate may keep a running sum or square
// that leaves float64 on the way to a finite result, and the tally answers it.
func (s *GroupedStatsService) queryGroupedStatsInner(
	ctx context.Context,
	store spi.EntityStore,
	model spi.ModelRef,
	fields map[string]schema.FieldDescriptor,
	req *ValidatedGroupedStatsRequest,
) ([]GroupedStatsBucket, error) {
	// A nil Condition is the "match all" case (no predicate filtering). The
	// request carries it already parsed.
	parsedCond := req.Condition

	// The condition was validated by the handler through
	// search.ValidateConditionForModel (structure, patterns, paths, types),
	// the one sequence every surface runs; this layer translates and
	// executes it.

	// Translate to a pushdown Filter. A nil parsedCond yields the zero-value
	// Filter ("match all").
	//
	// One path, as on search and conditional delete: the condition either
	// translates or the request is refused. A translation failure is
	// unreachable from input that cleared search.ValidateConditionForModel —
	// the same pairing search runs, checked by
	// TestDeleteAndGroupedStats_ClearingImpliesTranslates — so refusing
	// costs no valid request.
	//
	// Translating is not the same as pushing down: a wildcard leaf still has
	// no SQL form on either backend (the split both SQL backends share,
	// spi.PlanPushdown, leaves it to that backend's own residual, see
	// spi.ErrAggregationNotPushdownable below), so a
	// successfully-translated wildcard Filter can still fall through to the
	// streaming branch below. That residual is the backend's, applied to a
	// filter it was actually given — not a whole-model scan re-matched in
	// this process.
	var pushFilter spi.Filter
	if parsedCond != nil {
		f, terr := spi.ConditionToFilter(parsedCond, fields)
		if terr != nil {
			if appErr := search.ClassifyStoreQueryError(terr); appErr != nil {
				return nil, appErr
			}
			return nil, common.Operational(http.StatusBadRequest,
				common.ErrCodeInvalidCondition,
				"condition cannot be translated to a backend predicate")
		}
		pushFilter = f
	}

	// Every request error above wins over the fence; a read at an instant
	// later than the consistency time is refused before any backend runs.
	if req.PointInTime != nil {
		if err := s.cons.Fence(ctx, *req.PointInTime); err != nil {
			return nil, err
		}
	}

	inTx := spi.GetTransaction(ctx) != nil

	// 1. Native pushdown branch.
	if ga, ok := store.(spi.GroupedAggregator); ok && !inTx {
		spiGroups := translateGroupBy(req.GroupBy, fields)
		spiAggs := translateAggregations(req.Aggregations)
		out, err := ga.GroupedAggregate(ctx, model, spiGroups, pushFilter, spi.GroupedAggregationsOptions{
			PointInTime:  req.PointInTime,
			MaxBuckets:   s.maxBuckets,
			Aggregations: spiAggs,
		})
		switch {
		case err == nil && !anyNonFinite(out):
			return postProcessPushdown(out, req, spiGroups), nil
		case err == nil:
			// A native aggregate is not a finite number; the tally answers.
		case !errors.Is(err, spi.ErrAggregationNotPushdownable):
			return nil, err
		}
		// Plugin declined this shape; fall through to streaming.
	}

	// 2. Stream and tally.
	buckets, err := s.tallyStreaming(ctx, store, model, fields, req, pushFilter)
	if err != nil {
		return nil, err
	}
	if err := requireFiniteAggregates(buckets); err != nil {
		return nil, err
	}
	return buckets, nil
}

// anyNonFinite reports whether a native result holds an aggregate that is not
// a finite number.
func anyNonFinite(out []spi.GroupedAggregateBucket) bool {
	for _, b := range out {
		if _, _, found := nonFiniteAggregate(b.Aggregations); found {
			return true
		}
	}
	return false
}

// tallyStreaming implements the streaming branch: iterate the translated
// filter, group, accumulate, materialize. pushFilter is what the condition
// translated to, so every yielded entity matches the request; the tally has
// no residual of its own.
func (s *GroupedStatsService) tallyStreaming(
	ctx context.Context,
	store spi.EntityStore,
	model spi.ModelRef,
	fields map[string]schema.FieldDescriptor,
	req *ValidatedGroupedStatsRequest,
	pushFilter spi.Filter,
) ([]GroupedStatsBucket, error) {
	iter, err := store.Iterate(ctx, model, pushFilter, spi.IterateOptions{PointInTime: req.PointInTime})
	if err != nil {
		return nil, err
	}

	exprs := translateGroupBy(req.GroupBy, fields)
	acc := newAccumulators(req, exprs)
	// stopErr (a definitive stop, not a scan fault: the bucket cap, or a value
	// with no group key) takes priority over scanErr when both are set: it
	// answers the request whatever the scan reports.
	var stopErr, scanErr error
	func() {
		// Close() before Err(), inside a defer so both run even on the
		// early returns below (stopErr): some iterator implementations
		// surface a sticky scan error only at Close, not at the last
		// Next(), so reading Err() before Close() can miss it. Err() is
		// read after Close() everywhere an iterator is drained.
		defer func() {
			if closeErr := iter.Close(); closeErr != nil {
				scanErr = closeErr
			}
			if errErr := iter.Err(); errErr != nil {
				scanErr = errErr
			}
		}()
		for iter.Next() {
			e := iter.Entity()
			keyValues, groupKey, err := groupKeyOf(req.GroupBy, exprs, e)
			if err != nil {
				stopErr = err
				return
			}
			k := buildGroupKey(keyValues)
			if !acc.has(k) && acc.len() >= s.maxBuckets {
				stopErr = spi.ErrGroupCardinalityExceeded
				return
			}
			acc.observe(k, groupKey, e.Data)
		}
	}()
	if stopErr != nil {
		return nil, stopErr
	}
	if scanErr != nil {
		return nil, scanErr
	}
	return acc.materialize(), nil
}

// groupKeyOf returns e's group-key values, for buildGroupKey, and its
// response group-key entries. exprs is translateGroupBy of groups; every value
// is spi.GroupKeyValue's, the rule the memory plugin keys its buckets by too.
func groupKeyOf(groups []GroupExprValidated, exprs []spi.GroupExpr, e *spi.Entity) ([]any, []GroupKeyEntryWire, error) {
	values := make([]any, len(groups))
	keys := make([]GroupKeyEntryWire, len(groups))
	for i, g := range groups {
		path := g.Path
		if g.IsState {
			path = "state"
		}
		value, err := spi.GroupKeyValue(exprs[i], e)
		if err != nil {
			return nil, nil, err
		}
		values[i] = value
		keys[i] = GroupKeyEntryWire{Path: path, Value: value}
	}
	return values, keys, nil
}

// translateGroupBy maps the validation-layer types to the SPI types used
// by the pushdown plugin. The leading "$." (kept by normalizeScalarPath
// for the wire-shape group-key Path) is stripped here because every
// plugin's validateJSONPath rejects "$" as a disallowed character — the
// SPI contract is a bare dotted-identifier path ("foo.bar"), and the
// "$." prefix lives only at the public surface (response GroupKeyEntry.Path).
//
// fields is the model's declared fields, keyed by the wire-form path. Declared
// is what types a stored string at the path, and so decides its key.
func translateGroupBy(groups []GroupExprValidated, fields map[string]schema.FieldDescriptor) []spi.GroupExpr {
	out := make([]spi.GroupExpr, len(groups))
	for i, g := range groups {
		if g.IsState {
			out[i] = spi.GroupExpr{Kind: spi.GroupExprState}
		} else {
			out[i] = spi.GroupExpr{Kind: spi.GroupExprDataPath, Path: stripJSONPathPrefix(g.Path), Declared: fields[g.Path].Types}
		}
	}
	return out
}

// translateAggregations applies the same "$." stripping rule as
// translateGroupBy to the aggregation field — the plugin's path
// validator is shared between group-by and aggregation paths.
func translateAggregations(aggs []AggregationExprValidated) []spi.AggregateExpr {
	out := make([]spi.AggregateExpr, len(aggs))
	for i, a := range aggs {
		out[i] = spi.AggregateExpr{
			Op:    spi.AggregateOp(a.Op),
			Field: stripJSONPathPrefix(a.Field),
			Alias: a.Alias,
		}
	}
	return out
}

// stripJSONPathPrefix removes the leading "$." that normalizeScalarPath
// preserves for the wire-shape group-key. The plugins' validateJSONPath,
// spi.GroupKeyValue and spi.AggregateSample all take bare dotted-identifier
// paths. A path without the prefix is returned unchanged so the helper is
// idempotent — re-applying it is safe.
func stripJSONPathPrefix(p string) string {
	if len(p) >= 2 && p[0] == '$' && p[1] == '.' {
		return p[2:]
	}
	return p
}

// restoreJSONPathPrefix re-attaches the "$." prefix on the pushdown
// response path so it matches the streaming-branch wire shape. We use
// the validated request's GroupBy as the authoritative source rather
// than re-deriving the prefix from the plugin's response: the reserved
// token "state" never carries a "$." prefix even though it is also a
// bare identifier; the request's IsState flag is what tells us which
// shape to emit.
func restoreJSONPathPrefix(pluginPath string, groups []GroupExprValidated, i int) string {
	if i < len(groups) && groups[i].IsState {
		return "state"
	}
	if len(pluginPath) >= 2 && pluginPath[0] == '$' && pluginPath[1] == '.' {
		return pluginPath
	}
	return "$." + pluginPath
}

// postProcessPushdown converts the plugin's []GroupedAggregateBucket into
// the service's []GroupedStatsBucket, applies the D12 total order, and
// truncates to req.Limit. The plugin is responsible for the aggregations
// values themselves; we only re-shape the keys, normalize missing
// alias entries to JSON null, sort, and limit.
//
// The bucket's GroupKey path is rewritten from the plugin's bare-dotted
// form ("variantId") back to the wire-shape "$." prefix form ("$.variantId")
// so that the response matches what the streaming branch produces. The
// reserved token "state" is preserved verbatim — IsState entries never
// carry the "$." prefix.
func postProcessPushdown(buckets []spi.GroupedAggregateBucket, req *ValidatedGroupedStatsRequest, dims []spi.GroupExpr) []GroupedStatsBucket {
	out := make([]GroupedStatsBucket, 0, len(buckets))
	for _, b := range buckets {
		keys := make([]GroupKeyEntryWire, len(b.GroupKey))
		for i, k := range b.GroupKey {
			keys[i] = GroupKeyEntryWire{Path: restoreJSONPathPrefix(k.Path, req.GroupBy, i), Value: k.Value}
		}
		bucket := GroupedStatsBucket{
			GroupKey: keys,
			Count:    b.Count,
		}
		if len(req.Aggregations) > 0 {
			bucket.Aggregations = make(map[string]any, len(req.Aggregations))
			for _, a := range req.Aggregations {
				if v, ok := b.Aggregations[a.Alias]; ok {
					bucket.Aggregations[a.Alias] = v
				} else {
					bucket.Aggregations[a.Alias] = nil
				}
			}
		}
		out = append(out, bucket)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return compareGroupKey(dims, out[i].GroupKey, out[j].GroupKey) < 0
	})
	if req.Limit != nil && *req.Limit < len(out) {
		out = out[:*req.Limit]
	}
	return out
}
