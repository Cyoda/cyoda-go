package sqlite

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
)

// The numeric sort key of a stored number is the kernel's sort value of it,
// to the bit: SQLite hands the function the number's literal as it was
// written, which it reads as the kernel does. Every value that is no number
// has no key.
func TestNumberOrder_MatchesKernel(t *testing.T) {
	db := openPlannerDB(t).db

	numbers := slices.Concat(spitest.SortNumbers(), spitest.PushdownStoredNumbers())
	// Every power of two and the float64 below it, and random float64s, each
	// in its shortest spelling and as the halfway points beside it.
	for e := -1074; e < 1024; e++ {
		x := math.Ldexp(1, e)
		numbers = append(numbers, strconv.FormatFloat(x, 'e', -1, 64), strconv.FormatFloat(math.Nextafter(x, 0), 'e', -1, 64))
	}
	rng := rand.New(rand.NewPCG(3, 4))
	// The midpoints of float64s beside one another, normal and subnormal, of
	// either sign, written out exactly, and a digit either side of each.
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

	wrong := 0
	for i, key := range storedResults(t, db, numbers, `cyoda_number_order(data -> '$.p')`) {
		want, ok := spi.NumberSortValue(numbers[i])
		if !ok {
			t.Fatalf("%.60s is no number to the kernel", numbers[i])
		}
		got, isReal := key.(float64)
		if !isReal || math.Float64bits(got) != math.Float64bits(want) {
			if wrong++; wrong <= 20 {
				t.Errorf("cyoda_number_order(%.60s) = %s, want %s", numbers[i], showKey(key), showFloat(want))
			}
		}
	}
	if wrong > 0 {
		t.Errorf("%d of %d numbers are wrong", wrong, len(numbers))
	}

	others := []string{`"5"`, `"NaN"`, `"Infinity"`, `"1e400"`, "true", "false", "null", "[]", "[5]", "{}", `{"x":5}`, ""}
	for i, key := range storedResults(t, db, others, `cyoda_number_order(data -> '$.p')`) {
		if key != nil {
			t.Errorf("%s, which is no number, has the numeric sort key %s, want none", others[i], showKey(key))
		}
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

// showFloat writes a float64 with the sign of a zero.
func showFloat(x float64) string {
	if x == 0 && math.Signbit(x) {
		return "-0"
	}
	return strconv.FormatFloat(x, 'g', -1, 64)
}

// showKey writes a value a key function returned: NULL, a REAL with the sign
// of a zero, or the value as Go formats it.
func showKey(v any) string {
	switch k := v.(type) {
	case nil:
		return "NULL"
	case float64:
		return showFloat(k)
	}
	return fmt.Sprintf("%#v", v)
}

// sortTestCtx is a context of the tenant tenantID.
func sortTestCtx(tenantID string) context.Context {
	return spi.WithUserContext(context.Background(), &spi.UserContext{
		UserID: "sort-user", Kind: spi.PrincipalUser,
		Tenant: spi.Tenant{ID: spi.TenantID(tenantID), Name: tenantID},
		Roles:  []string{"ROLE_USER"},
	})
}

// openSortFactory is a store factory over a database file of the test's own.
func openSortFactory(t *testing.T) *StoreFactory {
	t.Helper()
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "sort.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// Search sorts a data field as the kernel does, under every ordering class and
// in both directions, over values of every kind at once, committed and inside
// a transaction that has written, changed and deleted rows.
func TestSQLite_SortSoundness(t *testing.T) {
	spitest.SortSoundness(t, spitest.SortHarness{Factory: openSortFactory(t), Ctx: sortTestCtx("sort-tenant"), InTx: true})
}

// Inside a transaction, Search merges the committed rows, which SQL sorts,
// with the transaction's own writes, which Go sorts by spi.LessByOrder. The
// merge is the kernel's order only if SQL sorts the committed rows by it too:
// numbers beyond float64 as ±Inf, below it as 0, a literal longer than SQLite
// reads exactly by its float64, and a string after every number.
func TestNumberSort_InTxMatchesKernel(t *testing.T) {
	f := openSortFactory(t)
	ctx := sortTestCtx("number-sort")
	model := spi.ModelRef{EntityName: "numbers", ModelVersion: "1"}
	spitest.EnsureLockedModel(t, f, ctx, model)

	// c0 is the float64 the kernel reads c3 as, so the two tie and the id
	// decides; a 20-digit literal is committed and another one buffered.
	committed := map[string]string{
		"c0": "167296.63442585626", "c1": "1e400", "c2": `"abc"`, "c3": "167296.634425856245799", "c4": "1e-400",
		"c5": "12345678901234567891",
	}
	buffered := map[string]string{"b1": "-1e400", "b2": "12345678901234567890"}
	save := func(ctx context.Context, values map[string]string) {
		t.Helper()
		store, err := f.EntityStore(ctx)
		if err != nil {
			t.Fatalf("EntityStore: %v", err)
		}
		for id, raw := range values {
			if _, err := store.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{ID: id, ModelRef: model, State: "NEW"},
				Data: []byte(`{"n":` + raw + `}`)}); err != nil {
				t.Fatalf("save %s: %v", id, err)
			}
		}
	}
	save(ctx, committed)

	tm, err := f.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	t.Cleanup(func() { _ = tm.Rollback(ctx, txID) })
	save(txCtx, buffered)

	store, err := f.EntityStore(txCtx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	all, err := store.GetPage(txCtx, model, 100, 0, nil)
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}
	if len(all) != 8 {
		t.Fatalf("the transaction sees %d entities, want 8", len(all))
	}
	for _, desc := range []bool{false, true} {
		order := []spi.OrderSpec{{Source: spi.SourceData, Path: "n", Kind: spi.OrderNumeric, Desc: desc}}
		want := slices.Clone(all)
		slices.SortFunc(want, func(a, b *spi.Entity) int {
			switch {
			case spi.LessByOrder(a, b, order):
				return -1
			case spi.LessByOrder(b, a, order):
				return 1
			}
			return 0
		})
		got, err := store.Search(txCtx, spi.Filter{}, spi.SearchOptions{
			ModelName: model.EntityName, ModelVersion: model.ModelVersion, Limit: 100, OrderBy: order})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if g, w := showOrder(got), showOrder(want); g != w {
			t.Errorf("descending %t:\n  got  %s\n  want %s", desc, g, w)
		}
	}
}

// showOrder writes entities as their ids and data, in order.
func showOrder(entities []*spi.Entity) string {
	parts := make([]string, len(entities))
	for i, e := range entities {
		parts[i] = e.Meta.ID + " " + string(e.Data)
	}
	return strings.Join(parts, ", ")
}
