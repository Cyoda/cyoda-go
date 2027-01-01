package postgres_test

import (
	"context"
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

var numericTypes = []spi.DataType{
	spi.Integer, spi.Long, spi.BigInteger, spi.UnboundInteger,
	spi.Double, spi.BigDecimal, spi.UnboundDecimal,
}

// migratedPool returns a pool on a fresh database with every migration applied.
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}

// neighbours returns d and the decimals one unit of its last stored digit
// below and above it, and one unit of the units digit when d is a whole
// number written with an exponent.
func neighbours(t *testing.T, d spi.Decimal) []string {
	t.Helper()
	s := d.ExponentString()
	mant, exp, hasExp := strings.Cut(s, "e")
	m, ok := new(big.Int).SetString(mant, 10)
	if !ok {
		t.Fatalf("bad mantissa in %q", s)
	}
	out := []string{s}
	suffix := ""
	if hasExp {
		suffix = "e" + exp
	}
	for _, delta := range []int64{-1, 1} {
		out = append(out, new(big.Int).Add(m, big.NewInt(delta)).String()+suffix)
	}
	if hasExp {
		var e int
		fmt.Sscanf(exp, "%d", &e)
		if e > 0 && e < 400 {
			whole := new(big.Int).Mul(m, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(e)), nil))
			for _, delta := range []int64{-1, 1} {
				out = append(out, new(big.Int).Add(whole, big.NewInt(delta)).String())
			}
		}
	}
	return out
}

// doubleEdgeDecimal draws a value that DOUBLE's precision rule decides: an
// integer coefficient of 13 to 18 digits whose first and last digits are
// non-zero, so the stored scale is exactly the exponent. Half of the values
// have a scale from 288 to 296, around the scale limit of 292; the rest have
// a scale from 0 to 30, where the 15-digit rule alone decides. Either sign.
func doubleEdgeDecimal(r *rand.Rand) string {
	digits := 13 + r.Intn(6)
	var scale int
	if r.Intn(2) == 0 {
		scale = 288 + r.Intn(9)
	} else {
		scale = r.Intn(31)
	}
	var b strings.Builder
	if r.Intn(2) == 0 {
		b.WriteByte('-')
	}
	b.WriteByte(byte('1' + r.Intn(9)))
	for i := 1; i < digits-1; i++ {
		b.WriteByte(byte('0' + r.Intn(10)))
	}
	b.WriteByte(byte('1' + r.Intn(9)))
	if scale > 0 {
		fmt.Fprintf(&b, "e-%d", scale)
	}
	return b.String()
}

func randomDecimal(r *rand.Rand) string {
	digits := 1 + r.Intn(40)
	var b strings.Builder
	if r.Intn(2) == 0 {
		b.WriteByte('-')
	}
	b.WriteByte(byte('1' + r.Intn(9)))
	for i := 1; i < digits; i++ {
		b.WriteByte(byte('0' + r.Intn(10)))
	}
	if r.Intn(3) == 0 { // trailing zeros
		b.WriteString(strings.Repeat("0", r.Intn(6)))
	}
	switch r.Intn(3) {
	case 0:
		fmt.Fprintf(&b, "e%d", r.Intn(700)-350)
	case 1:
		fmt.Fprintf(&b, "e-%d", r.Intn(60))
	}
	return b.String()
}

func TestAdmissionSQL_MatchesKernel(t *testing.T) {
	pool := migratedPool(t)

	values := append([]string{}, spitest.PushdownStoredNumbers()...)
	if len(values) == 0 {
		t.Fatal("the stored-number corpus is empty")
	}
	for _, typ := range numericTypes {
		a, _ := spi.NumericAdmissionOf(typ)
		if !a.Bounded {
			continue
		}
		for _, d := range []spi.Decimal{a.Min, a.Max} {
			values = append(values, neighbours(t, d)...)
		}
	}
	r := rand.New(rand.NewSource(20240607))
	values = append(values, "0.00", "-0.0", "0e5")
	admitted, rejected := 0, 0
	for i := 0; i < 20000; i++ {
		if i%4 == 0 {
			v := doubleEdgeDecimal(r)
			values = append(values, v)
			d, err := spi.ParseDecimal(v)
			if err != nil {
				t.Fatalf("parse %q: %v", v, err)
			}
			if spi.AdmitsNumeric(spi.Double, d) {
				admitted++
			} else {
				rejected++
			}
		} else {
			values = append(values, randomDecimal(r))
		}
	}

	if admitted < 300 || rejected < 300 {
		t.Fatalf("the DOUBLE edge values split %d admitted / %d rejected; want at least 300 of each", admitted, rejected)
	}

	const batch = 2000
	for _, typ := range numericTypes {
		sqlText := fmt.Sprintf(
			"SELECT ord, %s FROM unnest($1::text[]) WITH ORDINALITY AS u(v, ord) ORDER BY ord",
			postgres.AdmissionSQLForTest("cyoda_jsonb_numeric(u.v::jsonb)", typ))
		for from := 0; from < len(values); from += batch {
			to := min(from+batch, len(values))
			rows, err := pool.Query(context.Background(), sqlText, values[from:to])
			if err != nil {
				t.Fatalf("%s: batch %d: %v", typ, from, err)
			}
			seen := 0
			for rows.Next() {
				seen++
				var ord int64
				var got *bool
				if err := rows.Scan(&ord, &got); err != nil {
					t.Fatalf("scan: %v", err)
				}
				raw := values[from+int(ord)-1]
				dec, err := spi.ParseDecimal(raw)
				if err != nil {
					t.Fatalf("parse %q: %v", raw, err)
				}
				want := spi.AdmitsNumeric(typ, dec)
				if got == nil || *got != want {
					t.Errorf("%s admits %q: SQL %s, kernel %v", typ, raw, boolText(got), want)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatalf("%s: batch %d: %v", typ, from, err)
			}
			if seen != to-from {
				t.Fatalf("%s: batch %d returned %d rows, want %d", typ, from, seen, to-from)
			}
		}
	}
}

func TestJSONBNumeric(t *testing.T) {
	pool := migratedPool(t)
	rows := []struct {
		name string
		doc  string // a document; the field is "a"
		want *string
	}{
		{"number", `{"a": 42.50}`, ptr("42.50")},
		{"numeric-looking string", `{"a": "42"}`, nil},
		{"boolean", `{"a": true}`, nil},
		{"json null", `{"a": null}`, nil},
		{"object", `{"a": {"b": 1}}`, nil},
		{"array", `{"a": [1]}`, nil},
		{"missing key", `{"b": 1}`, nil},
		{"huge exponent", `{"a": 1e5000}`, ptr("1" + strings.Repeat("0", 5000))},
	}
	for _, c := range rows {
		var got *string
		if err := pool.QueryRow(context.Background(),
			`SELECT cyoda_jsonb_numeric($1::jsonb -> 'a')::text`, c.doc).Scan(&got); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: got %v, want %v", c.name, deref(got), deref(c.want))
		}
	}
	var got *string
	if err := pool.QueryRow(context.Background(),
		`SELECT cyoda_jsonb_numeric(NULL::jsonb)::text`).Scan(&got); err != nil || got != nil {
		t.Errorf("SQL NULL: got %v, err %v; want NULL", deref(got), err)
	}
}

func TestNumericDigits(t *testing.T) {
	pool := migratedPool(t)
	for in, want := range map[string]int{
		"0": 1, "0.000": 1, "1": 1, "-1": 1, "100": 1, "1.50": 2, "0.00120": 2,
		"123456789012345": 15, "1234567890123456": 16, "-1e20": 1, "-1e-5": 1,
	} {
		var got int
		if err := pool.QueryRow(context.Background(),
			`SELECT cyoda_numeric_digits($1::numeric)`, in).Scan(&got); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got != want {
			t.Errorf("digits(%s) = %d, want %d", in, got, want)
		}
	}
	var got *int
	if err := pool.QueryRow(context.Background(),
		`SELECT cyoda_numeric_digits(NULL::numeric)`).Scan(&got); err != nil || got != nil {
		t.Errorf("digits(NULL): got %v, err %v; want NULL", got, err)
	}
}

// The helpers must be IMMUTABLE and PARALLEL SAFE so that an expression index
// can use them, and must leave migrate-down clean.
func TestNumericHelpers_DeclarationAndDown(t *testing.T) {
	pool := migratedPool(t)
	check := func(wantPresent bool) {
		t.Helper()
		for _, fn := range []string{"cyoda_jsonb_numeric", "cyoda_numeric_digits"} {
			var vol, par string
			err := pool.QueryRow(context.Background(),
				`SELECT provolatile::text, proparallel::text FROM pg_proc WHERE proname = $1`, fn).Scan(&vol, &par)
			if !wantPresent {
				if err == nil {
					t.Errorf("%s still exists after down", fn)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", fn, err)
			}
			if vol != "i" || par != "s" {
				t.Errorf("%s: volatility %q parallel %q, want i and s", fn, vol, par)
			}
		}
	}
	check(true)
	if _, err := pool.Exec(context.Background(),
		`CREATE TABLE ix_probe (doc jsonb); CREATE INDEX ix_probe_n ON ix_probe (cyoda_jsonb_numeric(doc->'a'))`); err != nil {
		t.Fatalf("expression index: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `DROP TABLE ix_probe`); err != nil {
		t.Fatal(err)
	}
	if err := postgres.MigrateToVersionForTest(pool, 19); err != nil {
		t.Fatalf("migrate down to 19: %v", err)
	}
	check(false)
}

// The query shape the planner will render: a jsonb column holding every JSON
// kind under one key, filtered by the admission of a declared type. It must
// not raise and must return exactly the admitted numbers.
func TestAdmissionSQL_QueryShape(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	docs := []string{
		`{"a": 5}`, `{"a": 5.5}`, `{"a": 3000000000}`, `{"a": 1e5000}`, `{"a": -2147483648}`,
		`{"a": "5"}`, `{"a": true}`, `{"a": null}`, `{"a": {"b": 5}}`, `{"a": [5]}`, `{"b": 5}`, `{}`, `{"a": 1234567890123456}`,
	}
	// A TEMP table belongs to one connection, so use one throughout.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `CREATE TEMP TABLE shape (id int, doc jsonb)`); err != nil {
		t.Fatal(err)
	}
	for i, d := range docs {
		if _, err := conn.Exec(ctx, `INSERT INTO shape VALUES ($1, $2::jsonb)`, i, d); err != nil {
			t.Fatal(err)
		}
	}
	expr := "cyoda_jsonb_numeric(doc->'a')"
	for _, c := range []struct {
		typ   spi.DataType
		where string
		want  []int
	}{
		{spi.Integer, postgres.AdmissionSQLForTest(expr, spi.Integer), []int{0, 4}},
		{spi.UnboundInteger, postgres.AdmissionSQLForTest(expr, spi.UnboundInteger), []int{0, 2, 3, 4, 12}},
		{spi.Double, postgres.AdmissionSQLForTest(expr, spi.Double), []int{0, 1, 2, 4}},
		{spi.BigDecimal, postgres.AdmissionSQLForTest(expr, spi.BigDecimal), []int{0, 1, 2, 4, 12}},
		{spi.UnboundDecimal, expr + " IS NOT NULL AND " + postgres.AdmissionSQLForTest(expr, spi.UnboundDecimal), []int{0, 1, 2, 3, 4, 12}},
	} {
		rows, err := conn.Query(ctx, `SELECT id FROM shape WHERE `+c.where+` ORDER BY id`)
		if err != nil {
			t.Fatalf("%s: %v", c.typ, err)
		}
		var got []int
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", c.typ, err)
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: ids %v, want %v", c.typ, got, c.want)
		}
	}
}

// Both helpers are inlined by the planner, and an expression index over
// cyoda_jsonb_numeric is used by a query that writes the same expression.
func TestNumericHelpers_InlineAndIndex(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	explain := func(q string) string {
		t.Helper()
		rows, err := conn.Query(ctx, "EXPLAIN (VERBOSE, COSTS OFF) "+q)
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				t.Fatal(err)
			}
			b.WriteString(l + "\n")
		}
		return b.String()
	}
	if _, err := conn.Exec(ctx, `CREATE TEMP TABLE inl (doc jsonb)`); err != nil {
		t.Fatal(err)
	}
	plan := explain(`SELECT cyoda_jsonb_numeric(doc->'p'), cyoda_numeric_digits(2.50) FROM inl`)
	if strings.Contains(plan, "cyoda_jsonb_numeric(") || strings.Contains(plan, "cyoda_numeric_digits(") {
		t.Errorf("a helper was not inlined:\n%s", plan)
	}
	t.Logf("inline plan:\n%s", plan)
	if !strings.Contains(plan, "CASE") {
		t.Errorf("plan shows no inlined CASE:\n%s", plan)
	}

	if _, err := conn.Exec(ctx, `CREATE TEMP TABLE ix (id int, doc jsonb)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO ix SELECT i, jsonb_build_object('p', i) FROM generate_series(1, 20000) i`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `CREATE INDEX ix_p ON ix (cyoda_jsonb_numeric(doc->'p'))`); err != nil {
		t.Fatalf("expression index: %v", err)
	}
	if _, err := conn.Exec(ctx, `ANALYZE ix`); err != nil {
		t.Fatal(err)
	}
	plan = explain(`SELECT id FROM ix WHERE cyoda_jsonb_numeric(doc->'p') = 777`)
	t.Logf("index plan:\n%s", plan)
	if !strings.Contains(plan, "ix_p") {
		t.Errorf("the expression index is not used:\n%s", plan)
	}
}

func ptr(s string) *string { return &s }

func deref(s *string) string {
	if s == nil {
		return "NULL"
	}
	return *s
}

func boolText(b *bool) string {
	if b == nil {
		return "NULL"
	}
	return fmt.Sprint(*b)
}
