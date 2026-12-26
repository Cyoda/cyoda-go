package postgres_test

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// The numeric sort key of a stored number is the kernel's sort value of it,
// to the bit: the nearest float64, infinite from 2^1024 − 2^970 in magnitude,
// and +0, never -0, for every number nearer to 0 than half the smallest
// subnormal. Every value that is no number has no key.
func TestNumberOrder_MatchesKernel(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	numbers := slices.Concat(spitest.SortNumbers(), spitest.PushdownStoredNumbers())
	// Every power of two and the float64 below it, and random float64s, each
	// in its shortest spelling and as the halfway points beside it.
	for e := -1074; e < 1024; e++ {
		x := math.Ldexp(1, e)
		numbers = append(numbers, strconv.FormatFloat(x, 'e', -1, 64), strconv.FormatFloat(math.Nextafter(x, 0), 'e', -1, 64))
	}
	rng := rand.New(rand.NewPCG(3, 4))
	// The midpoints of float64s beside one another, normal and subnormal, of
	// either sign, written out exactly, and a digit either side of each: the
	// C library's strtod has to read every digit to round them.
	for i := range 3000 {
		x := math.Float64frombits(rng.Uint64() & 0x7fefffffffffffff)
		if i%2 == 1 {
			x = math.Float64frombits(rng.Uint64() & 0x000fffffffffffff)
		}
		if i == 0 {
			x = math.MaxFloat64
		}
		for _, m := range []string{midpointText(x), "-" + midpointText(x)} {
			if strings.Contains(m, ".") {
				numbers = append(numbers, m, m+"1", m[:len(m)-1]+string(m[len(m)-1]-1)+"9")
			} else {
				numbers = append(numbers, m, m+".1")
			}
		}
	}
	for range 5000 {
		if x := math.Float64frombits(rng.Uint64()); !math.IsNaN(x) && !math.IsInf(x, 0) {
			numbers = append(numbers, strconv.FormatFloat(x, 'e', -1, 64), strconv.FormatFloat(-x, 'g', 40, 64))
		}
		numbers = append(numbers, fmt.Sprintf("%d.%d", rng.IntN(1000)-500, rng.IntN(100000)), fmt.Sprintf("0.%d%d", rng.Uint64(), rng.Uint64()))
	}

	rows, err := pool.Query(context.Background(),
		`SELECT n, cyoda_number_order(n::jsonb) FROM unnest($1::text[]) AS n`, numbers)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	wrong, seen := 0, 0
	for rows.Next() {
		var n string
		var got *float64
		if err := rows.Scan(&n, &got); err != nil {
			t.Fatalf("scan: %v", err)
		}
		seen++
		want, ok := spi.NumberSortValue(n)
		if !ok {
			t.Fatalf("%.60s is no number to the kernel", n)
		}
		if got == nil || math.Float64bits(*got) != math.Float64bits(want) {
			if wrong++; wrong <= 20 {
				t.Errorf("cyoda_number_order(%.60s) = %s, want %s", n, showFloat(got), showFloat(&want))
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if seen != len(numbers) || wrong > 0 {
		t.Errorf("%d of %d numbers are wrong, %d read", wrong, len(numbers), seen)
	}

	others := []string{`"5"`, `"NaN"`, `"Infinity"`, `"1e400"`, "true", "false", "null", "[]", "[5]", "{}", `{"x":5}`}
	var keys int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(cyoda_number_order(v::jsonb)) + count(cyoda_number_order(NULL)) FROM unnest($1::text[]) AS v`,
		others).Scan(&keys); err != nil {
		t.Fatalf("query: %v", err)
	}
	if keys != 0 {
		t.Errorf("%d values that are no number have a numeric sort key, want none", keys)
	}
}

// midpointText is the exact decimal text of the midpoint between x and the
// next float64 above it. Above the largest float64 that is 2^1024, which no
// float64 holds, and the midpoint is where the sort value becomes +Inf.
func midpointText(x float64) string {
	next := new(big.Rat).SetInt(new(big.Int).Lsh(big.NewInt(1), 1024))
	if up := math.Nextafter(x, math.Inf(1)); !math.IsInf(up, 1) {
		next.SetFloat64(up)
	}
	mid := new(big.Rat).Add(new(big.Rat).SetFloat64(x), next)
	mid.Quo(mid, big.NewRat(2, 1))
	places := 0
	for den := new(big.Int).Set(mid.Denom()); den.BitLen() > 1; den.Rsh(den, 1) {
		places++ // the denominator is a power of two: as many decimal places
	}
	return mid.FloatString(places)
}

// showFloat writes a float8 with the sign of a zero.
func showFloat(x *float64) string {
	switch {
	case x == nil:
		return "NULL"
	case *x == 0 && math.Signbit(*x):
		return "-0"
	}
	return strconv.FormatFloat(*x, 'g', -1, 64)
}

// Search sorts a data field as the kernel does, under every ordering class and
// in both directions, over values of every kind at once, committed and inside
// a transaction that has written, changed and deleted rows.
func TestPostgres_SortSoundness(t *testing.T) {
	factory, closeFactory, err := openClockFactory(nil)
	if err != nil {
		t.Fatalf("open factory: %v", err)
	}
	t.Cleanup(func() {
		if err := closeFactory(); err != nil {
			t.Errorf("close factory: %v", err)
		}
	})
	spitest.SortSoundness(t, spitest.SortHarness{Factory: factory, Ctx: ctxWithTenant("sort-tenant"), InTx: true})
}
