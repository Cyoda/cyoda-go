package postgres_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// dateTypes are the date and time types a data field can declare.
var dateTypes = []spi.DataType{spi.Year, spi.YearMonth, spi.LocalDate, spi.LocalTime, spi.LocalDateTime, spi.ZonedDateTime}

// The date key reads a stored string as the kernel does: over every spelling,
// near misses of one included, cyoda_date_key has a key exactly where
// spi.ParseTemporalSubtype reads a value of the type, and the key is the one
// the planner binds for that value, to the nanosecond. Every value that is no
// string has no key.
func TestDateKey_ReadsDatesAsTheKernel(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	texts := []string{
		"", "abc", "é", "٢٠٢٤", "２０２４", " 2024-01-01", "2024-01-01 ", "2024-01-01\n", "\n2024-01-01", "2024\n2024",
		"+2024", "-2024", "02024", "2024-1", "2024-01-01 00:00:00Z", "2024-01-01t00:00:00Z", "2024-01-01T00:00:00z",
		"2024-01-01T00:00:00+0100", "0000-01-01T00:00:00+24:60", "9999-12-31T23:59:59.999999999-24:60", "9:00", "10:00:60",
	}
	texts = append(texts, spitest.PushdownStoredStrings()...)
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

	for _, typ := range dateTypes {
		rows, err := pool.Query(context.Background(),
			`SELECT t, cyoda_date_key(to_jsonb(t), $2)::text FROM unnest($1::text[]) AS t`, texts, typ.String())
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		dates := 0
		for rows.Next() {
			var s string
			var got *string
			if err := rows.Scan(&s, &got); err != nil {
				t.Fatalf("scan: %v", err)
			}
			v, ok := spi.ParseTemporalSubtype(s, typ)
			switch {
			case !ok && got != nil:
				t.Errorf("%q as %s has the key %s, want none", s, typ, *got)
			case ok && got == nil:
				t.Errorf("%q as %s has no key, want %s", s, typ, postgres.DateKeyOperandForTest(v.At()))
			case ok:
				dates++
				if want := postgres.DateKeyOperandForTest(v.At()).String(); *got != want {
					t.Errorf("%q as %s has the key %s, want %s", s, typ, *got, want)
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if dates < 100 {
			t.Errorf("only %d of the texts are a %s: this compares too little", dates, typ)
		}
	}

	others := []string{"0", "-0", "5", "2024", "20240101", "1e400", "true", "false", "null", "[]", `["2024"]`, "{}", `{"v":"2024"}`}
	for _, typ := range dateTypes {
		var keys int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(cyoda_date_key(v::jsonb, $2)) + count(cyoda_date_key(NULL, $2))
			   FROM unnest($1::text[]) AS v`, others, typ.String()).Scan(&keys); err != nil {
			t.Fatalf("query: %v", err)
		}
		if keys != 0 {
			t.Errorf("%d values that are no string have a %s key, want none", keys, typ)
		}
	}

	// A value has no key as no type: the key of a date is that of its type.
	var keys int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(cyoda_date_key(to_jsonb(t), NULL)) FROM unnest($1::text[]) AS t`, texts).Scan(&keys); err != nil {
		t.Fatalf("query: %v", err)
	}
	if keys != 0 {
		t.Errorf("%d strings have a key as no type, want none", keys)
	}
}

// An index on a key function is built, rebuilt and analysed under the search
// path PostgreSQL uses for maintenance, where a function this plugin defines is
// found only by a qualified name. So each key function is IMMUTABLE and
// PARALLEL SAFE, and either resolves its names when it is created (BEGIN
// ATOMIC) or calls none of the plugin's functions.
func TestKeyFunctions_IndexableUnderMaintenance(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ours := regexp.MustCompile(`(?i)cyoda_\w+`)
	for _, name := range []string{"cyoda_date_key", "cyoda_number_order", "cyoda_string_key", "cyoda_bool_key"} {
		var src string
		var atomic bool
		var volatility, parallel string
		err := pool.QueryRow(context.Background(),
			`SELECT prosrc, prosqlbody IS NOT NULL, provolatile::text, proparallel::text FROM pg_proc WHERE proname = $1`,
			name).Scan(&src, &atomic, &volatility, &parallel)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if volatility != "i" || parallel != "s" {
			t.Errorf("%s is volatility %q, parallel %q; want IMMUTABLE (i) and PARALLEL SAFE (s)", name, volatility, parallel)
		}
		if !atomic {
			if calls := ours.FindAllString(src, -1); len(calls) > 0 {
				t.Errorf("%s names %v in its body", name, calls)
			}
		}
	}
}
