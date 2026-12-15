package entity

import (
	"encoding/binary"
	"sort"

	spi "github.com/cyoda/cyoda-go-spi"
)

// buildGroupKey encodes a group-key tuple as a unique Go string suitable
// for use as a map key. Encoding per spec D18:
//
//	per entry: sentinel byte (0x00 = null, 0x01 = string)
//	           + 8-byte big-endian length prefix (only when sentinel = 0x01)
//	           + raw value bytes
//
// Concatenation across entries. Collision-free under arbitrary inputs.
//
// Callers pass either nil (null bucket — per spec D4 this covers
// object/array runtime values, JSON null, and missing fields) or a Go
// string (scalar value: original string, canonical number text, or
// "true"/"false"). Any other Go type is defensively treated as null.
func buildGroupKey(values []any) string {
	var size int
	for _, v := range values {
		if v == nil {
			size++
			continue
		}
		s, ok := v.(string)
		if !ok {
			// Non-scalar coerces to null per D4.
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

// bucketState is per-group-key state: the raw group-key tuple, the
// bucket count, and per-aggregation accumulators.
type bucketState struct {
	groupKey []GroupKeyEntryWire
	count    int64
	aggs     []*spi.AggregateAccumulator
}

// observe records one entity's contribution to this bucket.
// numerics[i] is the value for aggregation i; the accumulator does not
// observe NaN or ±Inf, the value a missing or non-numeric field yields.
func (b *bucketState) observe(numerics []float64) {
	b.count++
	for i, x := range numerics {
		b.aggs[i].Observe(x)
	}
}

// accumulators holds all buckets keyed by the encoded group key.
type accumulators struct {
	req     *ValidatedGroupedStatsRequest
	buckets map[string]*bucketState
}

func newAccumulators(req *ValidatedGroupedStatsRequest) *accumulators {
	return &accumulators{
		req:     req,
		buckets: make(map[string]*bucketState),
	}
}

// has reports whether a bucket already exists for the encoded key. Used
// by the service layer's strict-> cardinality check before admitting a
// new bucket.
func (a *accumulators) has(k string) bool {
	_, ok := a.buckets[k]
	return ok
}

// len returns the current bucket count.
func (a *accumulators) len() int { return len(a.buckets) }

// observe records one entity in the bucket for k, creating the bucket
// on first sight.
func (a *accumulators) observe(k string, groupKey []GroupKeyEntryWire, numerics []float64) {
	b, ok := a.buckets[k]
	if !ok {
		b = &bucketState{
			groupKey: groupKey,
			aggs:     make([]*spi.AggregateAccumulator, len(a.req.Aggregations)),
		}
		for i, expr := range a.req.Aggregations {
			b.aggs[i] = spi.NewAggregateAccumulator(spi.AggregateOp(expr.Op))
		}
		a.buckets[k] = b
	}
	b.observe(numerics)
}

// materialize converts the bucket map to a sorted []GroupedStatsBucket
// applying the D12 total order (count desc, then group-key lex) and the
// request's Limit.
func (a *accumulators) materialize() []GroupedStatsBucket {
	out := make([]GroupedStatsBucket, 0, len(a.buckets))
	for _, b := range a.buckets {
		bucket := GroupedStatsBucket{
			GroupKey: b.groupKey,
			Count:    b.count,
		}
		if len(a.req.Aggregations) > 0 {
			bucket.Aggregations = make(map[string]any, len(a.req.Aggregations))
			for i, expr := range a.req.Aggregations {
				v, ok := b.aggs[i].Result()
				if ok {
					bucket.Aggregations[expr.Alias] = v
				} else {
					bucket.Aggregations[expr.Alias] = nil
				}
			}
		}
		out = append(out, bucket)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return compareGroupKey(out[i].GroupKey, out[j].GroupKey) < 0
	})
	if a.req.Limit != nil && *a.req.Limit < len(out) {
		out = out[:*a.req.Limit]
	}
	return out
}

// compareGroupKey applies the D12 total order: pairwise by entry index;
// null < any string; strings compared byte-wise.
func compareGroupKey(a, b []GroupKeyEntryWire) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		ai, bi := a[i].Value, b[i].Value
		as, _ := ai.(string)
		bs, _ := bi.(string)
		switch {
		case ai == nil && bi == nil:
			continue
		case ai == nil:
			return -1
		case bi == nil:
			return 1
		default:
			if as < bs {
				return -1
			}
			if as > bs {
				return 1
			}
		}
	}
	return len(a) - len(b)
}
