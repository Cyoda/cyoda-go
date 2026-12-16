package entity

import (
	"encoding/binary"
	"encoding/json"
	"sort"

	spi "github.com/cyoda/cyoda-go-spi"
)

// buildGroupKey encodes a group-key tuple as the Go string that keys its
// bucket: per value a byte for its type, and for a number or a string an
// 8-byte big-endian length and its bytes. Two tuples have one encoding exactly
// when every value has the same type and is equal, so the number 5 and the
// string "5" are two groups.
//
// The values are those spi.GroupKeyValue returns: nil (null, missing, an
// object or an array), a bool, a json.Number in its one canonical spelling, or
// a string.
func buildGroupKey(values []any) string {
	buf := make([]byte, 0, 64)
	text := func(tag byte, s string) {
		buf = append(buf, tag)
		buf = binary.BigEndian.AppendUint64(buf, uint64(len(s)))
		buf = append(buf, s...)
	}
	for _, v := range values {
		switch x := v.(type) {
		case nil:
			buf = append(buf, 'n')
		case bool:
			if x {
				buf = append(buf, 't')
			} else {
				buf = append(buf, 'f')
			}
		case json.Number:
			text('#', x.String())
		case string:
			text('s', x)
		}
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

// observe records one entity's contribution to this bucket: its count,
// and for aggregation i the sample spi.AggregateSample reads at fields[i],
// if there is one.
func (b *bucketState) observe(fields []string, data []byte) {
	b.count++
	for i, f := range fields {
		if x, ok := spi.AggregateSample(data, f); ok {
			b.aggs[i].Observe(x)
		}
	}
}

// accumulators holds all buckets keyed by the encoded group key.
type accumulators struct {
	req *ValidatedGroupedStatsRequest
	// dims are the group-by dimensions, which order the keys.
	dims []spi.GroupExpr
	// fields are the aggregation fields without their "$." prefix.
	fields  []string
	buckets map[string]*bucketState
}

func newAccumulators(req *ValidatedGroupedStatsRequest, dims []spi.GroupExpr) *accumulators {
	fields := make([]string, len(req.Aggregations))
	for i, a := range req.Aggregations {
		fields[i] = stripJSONPathPrefix(a.Field)
	}
	return &accumulators{
		req:     req,
		dims:    dims,
		fields:  fields,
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
func (a *accumulators) observe(k string, groupKey []GroupKeyEntryWire, data []byte) {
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
	b.observe(a.fields, data)
}

// materialize converts the bucket map to a sorted []GroupedStatsBucket
// applying the D12 total order (count desc, then group key) and the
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
		return compareGroupKey(a.dims, out[i].GroupKey, out[j].GroupKey) < 0
	})
	if a.req.Limit != nil && *a.req.Limit < len(out) {
		out = out[:*a.req.Limit]
	}
	return out
}

// compareGroupKey orders two keys of one request dimension by dimension, each
// by spi.CompareGroupKeyValue on its dimension of dims.
func compareGroupKey(dims []spi.GroupExpr, a, b []GroupKeyEntryWire) int {
	for i := range a {
		if c := spi.CompareGroupKeyValue(dims[i], a[i].Value, b[i].Value); c != 0 {
			return c
		}
	}
	return 0
}
