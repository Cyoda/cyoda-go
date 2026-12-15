package entity

import (
	"math"
	"math/big"
	"testing"
)

// trueAggregate is op over xs computed in 512-bit binary floating point and
// rounded to float64 once: ±Inf when the result is beyond float64, the
// nearest float64 otherwise.
func trueAggregate(op AggregateOp, xs []float64) float64 {
	const prec = 512
	nf := func(x float64) *big.Float { return new(big.Float).SetPrec(prec).SetFloat64(x) }
	sum := nf(0)
	for _, x := range xs {
		sum.Add(sum, nf(x))
	}
	mean := new(big.Float).SetPrec(prec).Quo(sum, nf(float64(len(xs))))
	var out *big.Float
	switch op {
	case AggSum:
		out = sum
	case AggAvg:
		out = mean
	case AggMin, AggMax:
		m := xs[0]
		for _, x := range xs[1:] {
			if (op == AggMin && x < m) || (op == AggMax && x > m) {
				m = x
			}
		}
		return m
	case AggStdev:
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

// observeAll feeds xs to an accumulator for op and returns its result.
func observeAll(op AggregateOp, xs []float64) (float64, bool) {
	a := newAccumulator(AggregationExprValidated{Op: op, Field: "$.v", Alias: "a"})
	for _, x := range xs {
		a.observeFloat(x)
	}
	return a.result()
}

// An aggregate is finite whenever its true value is: an intermediate value
// beyond float64 — a sum on the way to an average, a square in the standard
// deviation — or below its smallest normal number does not decide the answer.
// Only a result beyond float64 is infinite.
func TestAccumulator_ResultsAtFloat64Limits(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   AggregateOp
		xs   []float64
	}{
		{"stdev of large values", AggStdev, []float64{1e300, 2e300}},
		{"stdev of small values", AggStdev, []float64{1e-300, 2e-300}},
		{"stdev of values of both signs at the limit", AggStdev, []float64{-1e308, 1e308}},
		{"stdev of subnormal values", AggStdev, []float64{5e-324, 1e-323, 1.5e-323}},
		{"avg of large values", AggAvg, []float64{1e308, 1e308}},
		{"avg of values of both signs at the limit", AggAvg, []float64{-1e308, -1e308, 1e308}},
		{"sum that comes back within range", AggSum, []float64{1e308, 1e308, -1e308}},
		{"stdev after a cancelling sum", AggStdev, []float64{1e308, 1e308, -1e308}},
		{"ordinary stdev", AggStdev, []float64{50.0, 50.5, 49.5, 50.2, 49.8}},
		{"large value after small ones", AggStdev, []float64{1e-300, 2e-300, 1e300}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := trueAggregate(tc.op, tc.xs)
			got, ok := observeAll(tc.op, tc.xs)
			if !ok {
				t.Fatalf("no result")
			}
			if math.IsInf(got, 0) || math.IsNaN(got) || math.Abs(got-want) > 1e-12*math.Abs(want) {
				t.Errorf("%s of %v = %v, want %v", tc.op, tc.xs, got, want)
			}
		})
	}
}

// A result beyond float64 is infinite, and the service refuses it.
func TestAccumulator_ResultBeyondFloat64IsInfinite(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   AggregateOp
		xs   []float64
	}{
		{"sum", AggSum, []float64{1e308, 1e308}},
		{"stdev", AggStdev, []float64{-1.7e308, 1.7e308}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if want := trueAggregate(tc.op, tc.xs); !math.IsInf(want, 1) {
				t.Fatalf("oracle: %v is not beyond float64", want)
			}
			if got, _ := observeAll(tc.op, tc.xs); !math.IsInf(got, 1) {
				t.Errorf("%s of %v = %v, want +Inf", tc.op, tc.xs, got)
			}
		})
	}
}

// FuzzAccumulator_FiniteWhenTrueResultIs: for any finite samples, every
// aggregate is finite when its true value is, and within a few units of the
// largest sample's last place of it.
func FuzzAccumulator_FiniteWhenTrueResultIs(f *testing.F) {
	f.Add(1e300, 2e300, 3e300)
	f.Add(1e-300, 2e-300, -1e-300)
	f.Add(1e308, 1e308, -1e308)
	f.Add(-1.7e308, 0.0, 1.7e308)
	f.Add(5e-324, 0.0, 1e300)
	f.Fuzz(func(t *testing.T, x, y, z float64) {
		xs := []float64{x, y, z}
		maxAbs := 0.0
		for _, v := range xs {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Skip()
			}
			maxAbs = math.Max(maxAbs, math.Abs(v))
		}
		for _, op := range []AggregateOp{AggSum, AggAvg, AggMin, AggMax, AggStdev} {
			want := trueAggregate(op, xs)
			got, _ := observeAll(op, xs)
			if math.IsInf(want, 0) {
				// Rounded near float64's largest value either way is fine.
				continue
			}
			if math.IsInf(got, 0) || math.IsNaN(got) {
				// Within a rounding of the largest float64 the computed value may
				// overflow.
				if math.Abs(want) > math.MaxFloat64*(1-1e-12) {
					continue
				}
				t.Fatalf("%s of %v = %v, want %v", op, xs, got, want)
			}
			if math.Abs(got-want) > 1e-13*maxAbs*4 {
				t.Fatalf("%s of %v = %v, want %v (max |x| %v)", op, xs, got, want, maxAbs)
			}
		}
	})
}
