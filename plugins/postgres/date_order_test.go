package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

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

	var texts []string
	for _, v := range mixedValues {
		var s string
		if json.Unmarshal([]byte(v), &s) == nil {
			texts = append(texts, s)
		}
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
