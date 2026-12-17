package entity

import (
	"cmp"
	"slices"

	spi "github.com/cyoda/cyoda-go-spi"
)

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
	sortBuckets(a.dims, out)
	if a.req.Limit != nil && *a.req.Limit < len(out) {
		out = out[:*a.req.Limit]
	}
	return out
}

// sortBuckets puts buckets in the order of a response: by count, most
// first, then by key, dimension by dimension, each value by
// spi.CompareGroupKeyValue on its dimension of dims. Every key is put in its
// order once, before the sort.
func sortBuckets(dims []spi.GroupExpr, buckets []GroupedStatsBucket) {
	type ranked struct {
		bucket GroupedStatsBucket
		key    []spi.GroupKeyOrder
	}
	orders := make([]spi.GroupKeyOrder, len(buckets)*len(dims))
	rs := make([]ranked, len(buckets))
	for i, b := range buckets {
		key := orders[i*len(dims) : (i+1)*len(dims) : (i+1)*len(dims)]
		for d, e := range b.GroupKey {
			key[d] = spi.NewGroupKeyOrder(dims[d], e.Value)
		}
		rs[i] = ranked{bucket: b, key: key}
	}
	slices.SortFunc(rs, func(x, y ranked) int {
		if c := cmp.Compare(y.bucket.Count, x.bucket.Count); c != 0 {
			return c
		}
		for d := range x.key {
			if c := x.key[d].Compare(y.key[d]); c != 0 {
				return c
			}
		}
		return 0
	})
	for i, r := range rs {
		buckets[i] = r.bucket
	}
}
