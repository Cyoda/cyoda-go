package postgres_test

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tidwall/gjson"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// The SQL that sorts a field of dates reads a stored string as the kernel
// does: over every spelling, near misses of one included, cyoda_date_order has
// a date key exactly where spi.ParseTemporalSubtype reads a date of the type,
// and the key is that value, to the nanosecond.
func TestDateOrder_ReadsDatesAsTheKernel(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	types := []spi.DataType{spi.Year, spi.YearMonth, spi.LocalDate, spi.LocalTime, spi.LocalDateTime, spi.ZonedDateTime}

	texts := []string{
		"", "abc", "é", "٢٠٢٤", "２０２４", " 2024-01-01", "2024-01-01 ", "2024-01-01\n", "\n2024-01-01", "2024\n2024",
		"+2024", "-2024", "02024", "2024-1", "2024-01-01 00:00:00Z", "2024-01-01t00:00:00Z", "2024-01-01T00:00:00z",
		"2024-01-01T00:00:00+0100", "0000-01-01T00:00:00+24:60", "9999-12-31T23:59:59.999999999-24:60", "9:00", "10:00:60",
	}
	// Every day of years around each leap rule, and one day past each month.
	for _, y := range []int{0, 1, 4, 100, 400, 1582, 1900, 1969, 1970, 1972, 2000, 2023, 2024, 2100, 9999} {
		for m := range 14 {
			for d := range 33 {
				texts = append(texts, fmt.Sprintf("%04d-%02d-%02d", y, m, d))
			}
		}
	}
	// Every minute of a day, alone and on a date.
	for m := range 24 * 60 {
		at := fmt.Sprintf("%d:%02d", m/60, m%60)
		texts = append(texts, at, fmt.Sprintf("0%s:%02d.%d", at, m%61, m), "2024-02-29T"+at, "1969-12-31T"+at+":59,9")
	}
	// Dates built from fields at and beyond their limits, and mutations.
	rng := rand.New(rand.NewPCG(1, 2))
	pick := func(of ...string) string { return of[rng.IntN(len(of))] }
	for range 20000 {
		s := pick("2024-02-29", "2023-02-28", "0000-01-01", "9999-12-31", "1969-12-31", "1970-01-01", "2024", "2024-06", "")
		if rng.IntN(4) > 0 {
			s += pick("T", "T", "T", " ", "t", "") + pick("00", "09", "23", "24", "7", "007") + pick(":", ":", ":", "") + pick("00", "59", "60", "5")
			if rng.IntN(3) > 0 {
				s += ":" + pick("00", "01", "59", "60", "3") + pick("", "", ".5", ",5", ".", ".000000001", ".9999999999999", ".1234567891", ".x")
			}
			s += pick("", "Z", "Z", "z", "+00:00", "-00:00", "+24:00", "-24:60", "+25:00", "+05:61", "+05:30", "-0530", "+05", "-5:00", "Z ")
		}
		if rng.IntN(4) == 0 {
			_, s, _ = strings.Cut(s, "T") // the time alone
		}
		if b := []byte(s); len(b) > 0 && rng.IntN(5) == 0 {
			b[rng.IntN(len(b))] = "0123456789-:.,TZ+ x"[rng.IntN(19)]
			s = string(b)
		}
		texts = append(texts, s)
	}

	for _, typ := range types {
		dates := 0
		for _, desc := range []bool{false, true} {
			date, other := "0", "1"
			if desc {
				date, other = other, date
			}
			rows, err := pool.Query(context.Background(),
				`SELECT t, cyoda_date_order(to_jsonb(t), $2, $3) FROM unnest($1::text[]) AS t`, texts, typ.String(), desc)
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			for rows.Next() {
				var s, got string
				if err := rows.Scan(&s, &got); err != nil {
					t.Fatalf("scan: %v", err)
				}
				want := other + s
				if v, ok := spi.ParseTemporalSubtype(s, typ); ok {
					dates++
					want = fmt.Sprintf("%s%013d%09d", date, v.At().Unix()+1_000_000_000_000, v.At().Nanosecond())
				}
				if got != want {
					t.Errorf("%q as %s, descending %v = %q, want %q", s, typ, desc, got, want)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("%s: %v", typ, err)
			}
		}
		if dates < 100 {
			t.Errorf("only %d of the texts are a %s: this compares too little", dates, typ)
		}
	}
}

// A stored number, which a field of dates holds only until its schema
// catches up, has the key of the kernel's text for it: its digits when it has
// nothing else, otherwise the shortest decimal of its float64, written out.
func TestDateOrder_ReadsNumbersAsTheKernel(t *testing.T) {
	// The answer does not depend on the session's precision of a float8 text.
	pool := newCTPool(t, freshCTDatabase(t), 4, func(cfg *pgxpool.Config) {
		cfg.ConnConfig.RuntimeParams["extra_float_digits"] = "0"
	})
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	numbers := []string{
		"0", "-0", "0.0", "-0.0", "5", "5.0", "-1.50", "1e3", "0.1", "0.1234567890123456789", "0.12345678901234568",
		"1e400", "-1e400", "1e-400", "-1e-400", "4.9e-324", "2.4e-324", "2.5e-324", "2.2250738585072014e-308", "2.2250738585072011e-308",
		"1.7976931348623157e308", "1.7976931348623159e308", "0.000001", "0.0000001", "123456789012345678901234567890", "123456789012345678901234567890.5",
		"9007199254740993.5", "9007199254740992.5", "-9007199254740991.75",
	}
	whole := strings.Repeat("9", 400)
	numbers = append(numbers, whole, whole+".5", "-"+whole+".5")
	// Every power of two: around one, the gap to the next float64 below is
	// half the gap above.
	for e := -1074; e < 1024; e++ {
		x := math.Ldexp(1, e)
		numbers = append(numbers, strconv.FormatFloat(x, 'e', -1, 64), strconv.FormatFloat(math.Nextafter(x, 0), 'e', -1, 64))
	}
	rng := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		if x := math.Float64frombits(rng.Uint64()); !math.IsNaN(x) && !math.IsInf(x, 0) {
			numbers = append(numbers, strconv.FormatFloat(x, 'e', -1, 64))
		}
		// Halfway between two float64, 4 apart here: one of them has this
		// shorter spelling, which PostgreSQL's own text of it does not use.
		numbers = append(numbers, fmt.Sprintf("%d0.0", 1801439850948199+2*rng.Int64N(900000000000000)))
		// Few digits, and more than a float64 has.
		numbers = append(numbers, fmt.Sprintf("%d.%d", rng.IntN(1000)-500, rng.IntN(100000)), fmt.Sprintf("0.%d%d", rng.Uint64(), rng.Uint64()))
	}

	rows, err := pool.Query(context.Background(),
		`SELECT n::jsonb::text, cyoda_date_order(n::jsonb, 'LOCAL_DATE', false) FROM unnest($1::text[]) AS n`, numbers)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	wrong := 0
	for rows.Next() {
		var stored, got string
		if err := rows.Scan(&stored, &got); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if want := "1" + gjson.Parse(stored).String(); got != want {
			if wrong++; wrong <= 20 {
				t.Errorf("%.60s = %.60q, want %.60q", stored, got, want)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if wrong > 0 {
		t.Errorf("%d of %d numbers are wrong", wrong, len(numbers))
	}
}
