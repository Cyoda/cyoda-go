package entity

import (
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestSortBuckets_Order: buckets by count, most first, then by key: null,
// false, true, numbers by value, then strings, each dimension by its own
// declared types; the first dimension that differs decides. On a date
// dimension strings are ordered by time.
func TestSortBuckets_Order(t *testing.T) {
	dims := []spi.GroupExpr{
		{Kind: spi.GroupExprDataPath, Path: "a", Declared: []spi.DataType{spi.Integer, spi.Boolean, spi.String}},
		{Kind: spi.GroupExprDataPath, Path: "at", Declared: []spi.DataType{spi.ZonedDateTime}},
	}
	bucket := func(count int64, values ...any) GroupedStatsBucket {
		key := make([]GroupKeyEntryWire, len(values))
		for i, v := range values {
			key[i].Value = v
		}
		return GroupedStatsBucket{GroupKey: key, Count: count}
	}
	const whole, fraction = "2024-06-01T08:00:00Z", "2024-06-01T08:00:00.5Z"
	ordered := []GroupedStatsBucket{
		bucket(2, "9", fraction), bucket(2, "zz", whole),
		bucket(1, nil, fraction), bucket(1, false, fraction), bucket(1, true, whole), bucket(1, true, fraction),
		bucket(1, json.Number("9"), fraction), bucket(1, json.Number("10"), whole), bucket(1, "10", fraction), bucket(1, "9", whole), bucket(1, "9", fraction),
	}
	r := rand.New(rand.NewPCG(3, 5))
	for range 50 {
		got := slices.Clone(ordered)
		r.Shuffle(len(got), func(i, j int) { got[i], got[j] = got[j], got[i] })
		sortBuckets(dims, got)
		for i := range got {
			if !reflect.DeepEqual(got[i], ordered[i]) {
				t.Fatalf("position %d: %v, want %v", i, got[i], ordered[i])
			}
		}
	}
}
