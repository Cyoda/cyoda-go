package memory

import (
	"math"
	"math/big"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// trueAggregate is op over xs computed in 512-bit binary floating point and
// rounded to float64 once: ±Inf when the result is beyond float64.
func trueAggregate(op spi.AggregateOp, xs []float64) float64 {
	const prec = 512
	nf := func(x float64) *big.Float { return new(big.Float).SetPrec(prec).SetFloat64(x) }
	sum := nf(0)
	for _, x := range xs {
		sum.Add(sum, nf(x))
	}
	mean := new(big.Float).SetPrec(prec).Quo(sum, nf(float64(len(xs))))
	var out *big.Float
	switch op {
	case spi.AggSum:
		out = sum
	case spi.AggAvg:
		out = mean
	case spi.AggStdev:
		ss := nf(0)
		for _, x := range xs {
			d := new(big.Float).SetPrec(prec).Sub(nf(x), mean)
			ss.Add(ss, d.Mul(d, d))
		}
		ss.Quo(ss, nf(float64(len(xs)-1)))
		out = ss.Sqrt(ss)
	}
	f, _ := out.Float64()
	return f
}

// The native aggregates answer as the engine's tally: finite whenever the true
// result is, whatever an intermediate value would be; infinite only when the
// result is beyond float64.
func TestMemAcc_ResultsAtFloat64Limits(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   spi.AggregateOp
		xs   []float64
	}{
		{"stdev of large values", spi.AggStdev, []float64{1e300, 2e300}},
		{"stdev of small values", spi.AggStdev, []float64{1e-300, 2e-300}},
		{"stdev of values of both signs at the limit", spi.AggStdev, []float64{-1e308, 1e308}},
		{"avg of large values", spi.AggAvg, []float64{1e308, 1e308}},
		{"sum that comes back within range", spi.AggSum, []float64{1e308, 1e308, -1e308}},
		{"sum beyond float64", spi.AggSum, []float64{1e308, 1e308}},
		{"ordinary stdev", spi.AggStdev, []float64{50.0, 50.5, 49.5, 50.2, 49.8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &memAcc{op: tc.op}
			for _, x := range tc.xs {
				a.observeFloat(x)
			}
			got, _ := a.result().(float64)
			want := trueAggregate(tc.op, tc.xs)
			if math.IsInf(want, 0) {
				if got != want {
					t.Errorf("%s of %v = %v, want %v", tc.op, tc.xs, got, want)
				}
				return
			}
			if math.IsInf(got, 0) || math.IsNaN(got) || math.Abs(got-want) > 1e-12*math.Abs(want) {
				t.Errorf("%s of %v = %v, want %v", tc.op, tc.xs, got, want)
			}
		})
	}
}
