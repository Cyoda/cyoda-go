package entity

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// BenchmarkMaterialize_DateAndTextKeys orders n buckets of one count each, so
// every comparison falls to the key, on a dimension of dates and text.
func BenchmarkMaterialize_DateAndTextKeys(b *testing.B) {
	for _, n := range []int{10_000, 100_000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			dims := []spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "d", Declared: []spi.DataType{spi.LocalDate, spi.String}}}
			req := &ValidatedGroupedStatsRequest{GroupBy: []GroupExprValidated{{Path: "$.d"}}}
			acc := newAccumulators(req, dims)
			r := rand.New(rand.NewPCG(1, 2))
			for i := range n {
				var v string
				if i%4 == 0 {
					v = fmt.Sprintf("text-%d", r.IntN(1<<30))
				} else {
					v = fmt.Sprintf("%04d-%02d-%02d", 1000+r.IntN(8000), 1+r.IntN(12), 1+r.IntN(28))
				}
				acc.observe(strconv.Itoa(i), []GroupKeyEntryWire{{Path: "$.d", Value: v}}, nil)
			}
			b.ResetTimer()
			for b.Loop() {
				acc.materialize()
			}
		})
	}
}
