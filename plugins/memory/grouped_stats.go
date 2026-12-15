package memory

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/tidwall/gjson"
)

// This file implements spi.EntityStore.Iterate and spi.GroupedAggregator on
// *EntityStore for the grouped entity statistics query endpoint
// (POST /api/entity/stats/{name}/{version}/query). The design follows
// spec §6.1 (decisions D11, D14, D18, D20):
//
//   - D20: the snapshot is []*spi.Entity (the .entity field of each matching
//     entityVersion), NOT []*entityVersion. The pointers are heap-stable —
//     saveUnlocked assigns a fresh *spi.Entity per save and never mutates it
//     afterwards (see entityVersion's invariant godoc). This lets iterators
//     walk the snapshot lock-free after the read-lock is released.
//
//   - D11: in-tx callers (spi.GetTransaction(ctx) != nil) overlay tx.Buffer
//     and exclude tx.Deletes, matching the Search/GetPage in-tx branch in
//     entity_store.go.
//
//   - D14: the read lock is held only for the snapshot build (one append per
//     matching entity). Filter evaluation and bucket tally happen lock-free.
//
//   - D18: encodeGroupKey produces the spec-mandated collision-free encoding
//     (sentinel byte 0x00=null / 0x01=string + 8-byte big-endian length +
//     raw bytes). This MUST stay bit-for-bit identical with
//     internal/domain/entity/grouped_stats_accumulator.go::buildGroupKey —
//     the two encoders feed independent code paths but represent the same
//     contract.
//
//   - D4: scalar group-key extraction uses res.Raw for numbers and booleans
//     so the canonical JSON text (e.g. "1", "true") is the bucket key,
//     matching the service-layer's buildGroupKeyFromEntity. Object/array/
//     missing values coerce to nil.
//
//   - Filter evaluation delegates to the shared spi.Prepare/PreparedFilter
//     kernel — the same evaluator plugins/sqlite/post_filter.go and
//     plugins/postgres/grouped_stats.go delegate to — so all backends agree
//     bit-for-bit on filter semantics. The filter is prepared once per query
//     (see Iterate and GroupedAggregate) and matched per row; there is no
//     plugin-local leaf evaluator here.

// Iterate implements spi.EntityStore.Iterate. The filter is prepared once here and
// evaluated per row by the shared kernel — the same evaluator the sqlite
// (plugins/sqlite/post_filter.go) and postgres (plugins/postgres/
// grouped_stats.go) backends use, so all three backends agree bit-for-bit on
// filter semantics, including CoerceTemporal and the canonical client-name
// meta vocabulary. A zero-value filter prepares to match-all, matching the
// historical "no filter" contract.
func (s *EntityStore) Iterate(
	ctx context.Context,
	model spi.ModelRef,
	filter spi.Filter,
	opts spi.IterateOptions,
) (spi.Iterator, error) {
	// Same path checks the sqlite and postgres backends run at their Iterate
	// boundary, in the same order — see validateFilterPaths/validateOrderSpecs.
	if err := validateFilterPaths(filter); err != nil {
		return nil, err
	}
	if err := validateOrderSpecs(opts.OrderBy); err != nil {
		return nil, err
	}
	// A non-empty OrderBy with an ambient transaction is unsupported (see
	// EntityStore.Iterate's doc comment) — reject up front rather than silently
	// ignoring the requested order.
	if len(opts.OrderBy) > 0 && spi.GetTransaction(ctx) != nil {
		return nil, fmt.Errorf("iterate: ordered iteration inside a transaction is unsupported")
	}

	snapshot, bufferedIDs, err := s.buildSnapshot(ctx, model, opts.PointInTime)
	if err != nil {
		return nil, err
	}
	if len(opts.OrderBy) > 0 {
		sort.SliceStable(snapshot, func(i, j int) bool {
			return spi.LessByOrder(snapshot[i], snapshot[j], opts.OrderBy)
		})
	}
	// A leaf spi.Prepare genuinely cannot evaluate fails the iteration
	// outright rather than degrading to an iterator that matches nothing.
	prepared, err := spi.Prepare(filter)
	if err != nil {
		return nil, fmt.Errorf("Iterate: %w", err)
	}
	// A point-in-time read is committed-only and ignores the ambient
	// transaction (buildSnapshot's PIT path already bypasses the overlay), so
	// the iterator carries no transaction either: no per-yield tx check, no
	// recording. tx, trackingRead and bufferedIDs are meaningful only for an
	// in-transaction, non-PIT iteration.
	var tx *spi.TransactionState
	if opts.PointInTime == nil {
		tx = spi.GetTransaction(ctx)
	}
	return &memoryIter{
		snapshot:     snapshot,
		prepared:     prepared,
		ctx:          ctx,
		tx:           tx,
		trackingRead: opts.TrackingRead,
		bufferedIDs:  bufferedIDs,
	}, nil
}

// buildSnapshot captures all entities matching modelRef visible to this
// caller, returning a slice of *spi.Entity pointers. For in-tx callers
// the snapshot reflects the tx-merged view (committed-at-snapshot-time
// minus tx.Deletes plus tx.Buffer), matching Search's in-tx branch.
// Non-tx callers see the latest committed version per entity.
//
// PIT (opts.PointInTime, when non-nil) reads the historical snapshot at
// the requested instant, ignoring any in-flight tx — consistent with the
// rest of the SPI's historical-read semantics.
//
// The snapshot build records nothing into the read-set. Recording is the
// iterator's job, per yield — see memoryIter.checkAndRecord.
//
// The second return value is the set of ids the transaction's own buffer
// contributed to the snapshot (nil outside a transaction). Those are
// own-writes: already write-set entries, never read-set entries.
func (s *EntityStore) buildSnapshot(ctx context.Context, model spi.ModelRef, pit *time.Time) ([]*spi.Entity, map[string]struct{}, error) {
	// PIT path: historical read, bypass tx overlay.
	if pit != nil {
		var snapshot []*spi.Entity
		var snapErr error
		func() {
			s.factory.entityMu.RLock()
			defer s.factory.entityMu.RUnlock()
			snapshot, snapErr = s.getAllSnapshotPointersUnlocked(ctx, model, *pit)
		}()
		if snapErr != nil {
			return nil, nil, fmt.Errorf("Iterate: %w", snapErr)
		}
		return snapshot, nil, nil
	}

	tx := spi.GetTransaction(ctx)
	if tx != nil {
		// Mirror Search's in-tx branch: hold tx.OpMu.RLock across the
		// snapshot read AND the buffer/deletes overlay so Commit/Rollback
		// (tx.OpMu.Lock) can't race with us. Lock order: tx.OpMu before
		// factory.entityMu.
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return nil, nil, fmt.Errorf("Iterate: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return nil, nil, fmt.Errorf("Iterate: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}

		var mainEntities []*spi.Entity
		var snapErr error
		func() {
			s.factory.entityMu.RLock()
			defer s.factory.entityMu.RUnlock()
			mainEntities, snapErr = s.getAllSnapshotPointersUnlocked(ctx, model, tx.SnapshotTime)
		}()
		if snapErr != nil {
			return nil, nil, fmt.Errorf("Iterate: %w", snapErr)
		}

		merged := make(map[string]*spi.Entity, len(mainEntities))
		for _, e := range mainEntities {
			if !tx.Deletes[e.Meta.ID] {
				merged[e.Meta.ID] = e
			}
		}
		// Overlay tx.Buffer. The buffered *spi.Entity is owned by the tx
		// and not yet committed; for snapshot semantics we copy it so the
		// iterator can read it lock-free without aliasing live tx state.
		bufferedIDs := make(map[string]struct{}, len(tx.Buffer))
		for id, e := range tx.Buffer {
			if e.Meta.ModelRef == model {
				merged[id] = copyEntity(e)
				bufferedIDs[id] = struct{}{}
			}
		}

		snapshot := make([]*spi.Entity, 0, len(merged))
		for _, e := range merged {
			snapshot = append(snapshot, e)
		}
		return snapshot, bufferedIDs, nil
	}

	// Non-tx: latest committed version per entity matching the model.
	var snapshot []*spi.Entity
	func() {
		s.factory.entityMu.RLock()
		defer s.factory.entityMu.RUnlock()
		snapshot = make([]*spi.Entity, 0)
		for _, versions := range s.factory.entityData[s.tenant] {
			if len(versions) == 0 {
				continue
			}
			latest := versions[len(versions)-1]
			if latest.deleted {
				continue
			}
			if latest.entity.Meta.ModelRef != model {
				continue
			}
			// D20: capture the *spi.Entity pointer directly. The entityVersion
			// invariant (immutable post-publish) guarantees lock-free read
			// safety after we release the lock.
			snapshot = append(snapshot, latest.entity)
		}
	}()
	return snapshot, nil, nil
}

// getAllSnapshotPointersUnlocked returns all entities matching modelRef
// that were visible at snapshotTime, as *spi.Entity pointers (not copies).
// For Iterate / GroupedAggregate / Search / GetPage we deliberately do NOT
// copy — the *spi.Entity pointer is heap-stable and the entityVersion
// immutability invariant makes lock-free read safe.
//
// ctx gates the same amortized cancellation check the copying variant runs:
// every 1024 entities (i&1023==0, true at i==0 too) so an already-expired or
// since-expired ctx aborts the scan rather than walking the whole tenant
// first. ctx.Err() is a lock-free atomic read, so running it under
// entityMu.RLock() changes no locking structure.
//
// Caller must hold at least s.factory.entityMu.RLock().
func (s *EntityStore) getAllSnapshotPointersUnlocked(ctx context.Context, modelRef spi.ModelRef, snapshotTime time.Time) ([]*spi.Entity, error) {
	var result []*spi.Entity
	i := 0
	for _, versions := range s.factory.entityData[s.tenant] {
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		i++
		if len(versions) == 0 {
			continue
		}
		var found *spi.Entity
		for _, v := range versions {
			if !v.submitTime.After(snapshotTime) {
				if v.deleted {
					found = nil
				} else {
					found = v.entity
				}
			} else {
				break
			}
		}
		if found != nil && found.Meta.ModelRef == modelRef {
			result = append(result, found)
		}
	}
	return result, nil
}

// memoryIter walks a pre-built snapshot, applying the filter inside Next()
// before yielding each entity. Per the SPI contract: Err() is sticky,
// Close() is idempotent, ctx cancellation is observed.
//
// Inside a transaction EVERY yield first re-checks the transaction under a
// short tx.OpMu.RLock: Commit and Rollback take OpMu.Lock between two yields,
// and an iterator must neither keep serving a view of a transaction that has
// since closed nor record into one. The check is unconditional — a
// non-tracking iterator would otherwise go on yielding buffered writes that a
// concurrent Rollback has thrown away. With trackingRead the same critical
// section records the id, for committed entities only (own-writes are already
// in the write-set).
type memoryIter struct {
	snapshot     []*spi.Entity
	prepared     spi.PreparedFilter
	ctx          context.Context
	tx           *spi.TransactionState // nil outside a transaction
	trackingRead bool
	bufferedIDs  map[string]struct{} // own-writes are never read-set entries
	idx          int
	cur          *spi.Entity
	err          error
	closed       bool
}

func (it *memoryIter) Next() bool {
	if it.err != nil || it.closed {
		return false
	}
	if err := it.ctx.Err(); err != nil {
		it.err = err
		return false
	}
	for it.idx < len(it.snapshot) {
		e := it.snapshot[it.idx]
		it.idx++
		if !it.prepared.Match(e.Data, e.Meta) {
			continue
		}
		if it.tx != nil {
			if err := it.checkAndRecord(e.Meta.ID); err != nil {
				it.err = err
				return false
			}
		}
		it.cur = e
		return true
	}
	return false
}

// checkAndRecord is the per-yield critical section: the transaction must still
// be open for this yield to be served at all, and — when tracking — the
// committed id is recorded while the same lock is held, so a Commit cannot
// slip in between the check and the write.
func (it *memoryIter) checkAndRecord(id string) error {
	it.tx.OpMu.RLock()
	defer it.tx.OpMu.RUnlock()
	if it.tx.RolledBack {
		return fmt.Errorf("Iterate: %w (txID=%s)", spi.ErrTxRolledBack, it.tx.ID)
	}
	if it.tx.Closed {
		return fmt.Errorf("Iterate: %w (txID=%s)", spi.ErrTxAlreadyCommitted, it.tx.ID)
	}
	if !it.trackingRead {
		return nil
	}
	if _, buffered := it.bufferedIDs[id]; buffered {
		return nil
	}
	it.tx.ReadSet[id] = true
	return nil
}

func (it *memoryIter) Entity() *spi.Entity { return it.cur }
func (it *memoryIter) Err() error          { return it.err }

func (it *memoryIter) Close() error {
	if it.closed {
		return nil
	}
	it.closed = true
	it.snapshot = nil
	it.cur = nil
	return nil
}

// GroupedAggregate implements spi.GroupedAggregator. Walks the same
// snapshot used by Iterate, applies the filter, and tallies per-bucket
// counts and aggregations inline. Returns ErrGroupCardinalityExceeded
// the moment a new key would push the bucket map past opts.MaxBuckets.
//
// Sorting/limiting is handled by the service-layer postProcessPushdown
// (and a nil-vs-zero aggregations map there); the plugin returns raw
// per-bucket results.
func (s *EntityStore) GroupedAggregate(
	ctx context.Context,
	model spi.ModelRef,
	groupBy []spi.GroupExpr,
	filter spi.Filter,
	opts spi.GroupedAggregationsOptions,
) ([]spi.GroupedAggregateBucket, error) {
	// Filter-path check, as sqlite and postgres run at their GroupedAggregate
	// boundary. They validate after their ErrAggregationNotPushdownable
	// early-returns (PIT, and stdev on sqlite); memory declines nothing and
	// always evaluates the filter itself, so the check belongs up front. The
	// caller-visible outcome still converges: where the SQL backends decline,
	// the service layer streams the same filter through Iterate, which
	// validates it there.
	if err := validateFilterPaths(filter); err != nil {
		return nil, err
	}

	// Group-by and aggregation paths are held to the same grammar, as sqlite
	// and postgres hold them in groupExprToSQL / aggregateExprToSQL. Memory
	// resolves them with gjson rather than interpolating them into SQL, so
	// this is not an injection guard here — it exists because gjson answers a
	// malformed path by finding nothing, which silently buckets every entity
	// as null and reports the empty aggregate. That is a wrong-but-available
	// answer to a question the caller never asked, and the same input
	// classified differently per backend.
	//
	// GroupExprState carries no path and is exempt, matching both SQL
	// backends' state arm.
	//
	// A GroupExpr.Path or AggregateExpr.Field is checked against "" before
	// validateJSONPath: unlike a filter leaf's Path, where empty is the
	// legitimate "no field" shape the AND/OR tree operators carry (and
	// validateFilterPaths skips it before ever reaching validateJSONPath),
	// a group-by or aggregate path always names a real field — there is no
	// operator-node reading for it. validateJSONPath alone admits ""
	// (it delegates to the one grammar, which is right for a filter leaf),
	// so this catches the empty case itself rather than silently letting a
	// meaningless "group by nothing" request through. Mirrors sqlite's and
	// postgres's validateGroupAndAggregatePaths.
	for _, g := range groupBy {
		if g.Kind != spi.GroupExprDataPath {
			continue
		}
		if g.Path == "" {
			return nil, fmt.Errorf("%w: empty group-by path", ErrInvalidFilterPath)
		}
		if err := validateJSONPath(g.Path); err != nil {
			return nil, err
		}
		if err := rejectSubscript(g.Path, "group-by path"); err != nil {
			return nil, err
		}
	}
	for _, a := range opts.Aggregations {
		if a.Field == "" {
			return nil, fmt.Errorf("%w: empty aggregate field", ErrInvalidFilterPath)
		}
		if err := validateJSONPath(a.Field); err != nil {
			return nil, err
		}
		if err := rejectSubscript(a.Field, "aggregate field"); err != nil {
			return nil, err
		}
	}

	// In-transaction grouped stats records nothing into the read-set — the
	// rule every backend shares (sqlite and postgres record nothing; the
	// engine passes no TrackingRead for stats either).
	snapshot, _, err := s.buildSnapshot(ctx, model, opts.PointInTime)
	if err != nil {
		return nil, err
	}

	// Prepared once for the whole aggregation — the filter does not vary by
	// row. A leaf spi.Prepare genuinely cannot evaluate fails the aggregation
	// outright rather than degrading to a wrong-but-available bucketing.
	pf, err := spi.Prepare(filter)
	if err != nil {
		return nil, fmt.Errorf("GroupedAggregate: %w", err)
	}

	buckets := make(map[string]*memBucket)
	for _, e := range snapshot {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !pf.Match(e.Data, e.Meta) {
			continue
		}
		rawVals, keys := extractGroupKey(groupBy, e)
		k := encodeGroupKey(rawVals)
		b, ok := buckets[k]
		if !ok {
			if opts.MaxBuckets > 0 && len(buckets) >= opts.MaxBuckets {
				return nil, spi.ErrGroupCardinalityExceeded
			}
			b = &memBucket{groupKey: keys, aggs: make([]*memAcc, len(opts.Aggregations))}
			for i, a := range opts.Aggregations {
				b.aggs[i] = &memAcc{op: a.Op, alias: a.Alias, field: a.Field}
			}
			buckets[k] = b
		}
		b.observe(e.Data)
	}

	out := make([]spi.GroupedAggregateBucket, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, b.toBucket(opts.Aggregations))
	}
	return out, nil
}

// memBucket is the per-group accumulator state. Plugin-local; the
// service layer translates spi.GroupedAggregateBucket into its own DTOs.
type memBucket struct {
	groupKey []spi.GroupKeyEntry
	count    int64
	aggs     []*memAcc
}

// memAcc holds running per-aggregation stats: count, sum, min, max, and
// the Welford n/mean/m2 recurrence for stable sample stdev (spec D9).
// Bit-for-bit parity with internal/domain/entity/grouped_stats_accumulator.go
// is required.
//
// The running sum, mean and m2 are kept in units of 2^exp, where 2^exp is
// above the magnitude of every sample seen, so no intermediate value leaves
// float64 on either side; a result is infinite only when the result itself is
// beyond float64. Scaling by a power of two is exact.
type memAcc struct {
	op    spi.AggregateOp
	alias string
	field string

	n    int64
	minV float64
	maxV float64
	init bool

	scaled bool // true once a non-zero sample has set exp
	exp    int
	sum    float64 // sum of the samples / 2^exp
	mean   float64 // mean of the samples / 2^exp
	m2     float64 // sum of squared deviations from the mean / 2^(2·exp)
}

func (b *memBucket) observe(data []byte) {
	b.count++
	for _, a := range b.aggs {
		// a.field passed validateJSONPath at the GroupedAggregate boundary, so
		// it is already the bare dotted-identifier form spi.ParseFilterPath
		// expects.
		res := resolveScalarPath(data, a.field)
		if !res.Exists() || res.Type != gjson.Number {
			continue
		}
		x := res.Float()
		if math.IsNaN(x) || math.IsInf(x, 0) {
			continue
		}
		a.observeFloat(x)
	}
}

func (a *memAcc) observeFloat(x float64) {
	a.n++
	if !a.init {
		a.minV, a.maxV = x, x
		a.init = true
	} else {
		if x < a.minV {
			a.minV = x
		}
		if x > a.maxV {
			a.maxV = x
		}
	}
	if x != 0 {
		if _, e := math.Frexp(x); !a.scaled || e > a.exp {
			// Re-express the running values in units of 2^e. Before the first
			// non-zero sample they are all zero.
			a.sum = math.Ldexp(a.sum, a.exp-e)
			a.mean = math.Ldexp(a.mean, a.exp-e)
			a.m2 = math.Ldexp(a.m2, 2*(a.exp-e))
			a.exp, a.scaled = e, true
		}
	}
	xs := math.Ldexp(x, -a.exp)
	a.sum += xs
	// Welford recurrence — spec §4, D9.
	delta := xs - a.mean
	a.mean += delta / float64(a.n)
	delta2 := xs - a.mean
	a.m2 += delta * delta2
}

func (b *memBucket) toBucket(aggs []spi.AggregateExpr) spi.GroupedAggregateBucket {
	var aggMap map[string]any
	if len(aggs) > 0 {
		aggMap = make(map[string]any, len(aggs))
		for i, a := range aggs {
			aggMap[a.Alias] = b.aggs[i].result()
		}
	}
	return spi.GroupedAggregateBucket{
		GroupKey:     b.groupKey,
		Count:        b.count,
		Aggregations: aggMap,
	}
}

// result returns the aggregation value, or nil for "no numeric samples"
// (or n<2 for stdev). nil here propagates to a JSON null in the response,
// matching the service-layer accumulator.
func (a *memAcc) result() any {
	switch a.op {
	case spi.AggSum:
		if a.n == 0 {
			return nil
		}
		return math.Ldexp(a.sum, a.exp)
	case spi.AggAvg:
		if a.n == 0 {
			return nil
		}
		return math.Ldexp(a.sum/float64(a.n), a.exp)
	case spi.AggMin:
		if a.n == 0 {
			return nil
		}
		return a.minV
	case spi.AggMax:
		if a.n == 0 {
			return nil
		}
		return a.maxV
	case spi.AggStdev:
		if a.n < 2 {
			return nil
		}
		return math.Ldexp(math.Sqrt(a.m2/float64(a.n-1)), a.exp)
	}
	return nil
}

// resolveScalarPath resolves a bare dotted-identifier groupBy/aggregation
// field (the plugin-facing form validateJSONPath admits — no "$." leader,
// no subscript) against data through [spi.ParseFilterPath] and
// [spi.ResolvePath] — the same addressing rule every other resolver in the
// stack applies — rather than gjson.GetBytes's own path syntax, which
// resolves an all-digit segment against an ARRAY receiver as a positional
// index. That divergence let "obj.0" over {"obj":["X","Y"]} return "X" here
// while spi.ResolvePath, and both SQL backends, correctly report it absent (a
// field literally named "0" is not the same address as element 0).
//
// The GroupedAggregate boundary has already rejected any subscript on this
// surface, so this is always a 0-or-1-value resolution: absent, or the
// single value the path names.
func resolveScalarPath(data []byte, path string) gjson.Result {
	hops, err := spi.ParseFilterPath(path)
	if err != nil {
		return gjson.Result{}
	}
	results := spi.ResolvePath(data, hops)
	if len(results) != 1 {
		return gjson.Result{}
	}
	return results[0]
}

// extractGroupKey returns the raw key values (for map-key encoding) and
// the response group-key entries. D4 coercion: scalar values become
// strings (using res.Raw for numbers/booleans so the canonical JSON text
// is preserved); objects/arrays/missing/null coerce to nil.
//
// Parity with internal/domain/entity/grouped_stats_service.go::
// buildGroupKeyFromEntity is required — group-key identity must match
// across pushdown and streaming paths.
func extractGroupKey(groups []spi.GroupExpr, e *spi.Entity) ([]any, []spi.GroupKeyEntry) {
	rawVals := make([]any, len(groups))
	keys := make([]spi.GroupKeyEntry, len(groups))
	for i, g := range groups {
		var path string
		var val any
		if g.Kind == spi.GroupExprState {
			path = "state"
			if e.Meta.State != "" {
				val = e.Meta.State
			}
		} else {
			path = g.Path
			// g.Path passed validateJSONPath at the GroupedAggregate boundary.
			res := resolveScalarPath(e.Data, g.Path)
			switch {
			case !res.Exists():
				val = nil
			case res.Type == gjson.String:
				val = res.String()
			case res.Type == gjson.Number:
				// Canonical JSON-text representation, matching the postgres
				// `doc->>'field'` cast and the service-layer extractor.
				val = res.Raw
			case res.Type == gjson.True || res.Type == gjson.False:
				val = res.Raw
			default:
				// gjson.Null, gjson.JSON (object/array): null per D4.
				val = nil
			}
		}
		rawVals[i] = val
		keys[i] = spi.GroupKeyEntry{Path: path, Value: val}
	}
	return rawVals, keys
}

// encodeGroupKey produces the collision-free encoding of a group-key
// tuple as a Go string. MUST stay bit-for-bit identical to
// internal/domain/entity/grouped_stats_accumulator.go::buildGroupKey
// (spec D18): sentinel byte 0x00=null / 0x01=string + 8-byte big-endian
// length prefix + raw bytes.
func encodeGroupKey(values []any) string {
	var size int
	for _, v := range values {
		if v == nil {
			size++
			continue
		}
		s, ok := v.(string)
		if !ok {
			size++
			continue
		}
		size += 1 + 8 + len(s)
	}
	buf := make([]byte, 0, size)
	var lenBuf [8]byte
	for _, v := range values {
		if v == nil {
			buf = append(buf, 0x00)
			continue
		}
		s, ok := v.(string)
		if !ok {
			buf = append(buf, 0x00)
			continue
		}
		buf = append(buf, 0x01)
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		buf = append(buf, lenBuf[:]...)
		buf = append(buf, s...)
	}
	return string(buf)
}
