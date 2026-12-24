package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
)

// dateTypes are the date and time types a data field can declare.
var dateTypes = []spi.DataType{spi.Year, spi.YearMonth, spi.LocalDate, spi.LocalTime, spi.LocalDateTime, spi.ZonedDateTime}

// storedResults stores each raw JSON value at the path p of a document, as the
// plugin stores one (jsonb), and returns what expr, an expression over
// data -> '$.p', gives for each, in the order of raws: nil, an int64, a
// float64, a string or a []byte. It runs on the plugin's own connections.
func storedResults(t *testing.T, db *sql.DB, raws []string, expr string, args ...any) []any {
	t.Helper()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS stored (i INTEGER PRIMARY KEY, data BLOB)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stored`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO stored (i, data) VALUES (?, jsonb(?))`)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for i, raw := range raws {
		doc := `{"p":` + raw + `}`
		if raw == "" {
			doc = `{}`
		}
		if _, err := stmt.ExecContext(ctx, i, doc); err != nil {
			t.Fatalf("store %.60s: %v", raw, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	// A text is read as its bytes: the driver turns a text that looks like a
	// time into a time.Time.
	rows, err := db.QueryContext(ctx, `SELECT typeof(x), CASE typeof(x) WHEN 'text' THEN CAST(x AS BLOB) ELSE x END
	   FROM (SELECT i, `+expr+` AS x FROM stored) ORDER BY i`, args...)
	if err != nil {
		t.Fatalf("query %s: %v", expr, err)
	}
	defer rows.Close()
	var out []any
	for rows.Next() {
		var typ string
		var v any
		if err := rows.Scan(&typ, &v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if b, ok := v.([]byte); ok && typ == "text" {
			v = string(b)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(out) != len(raws) {
		t.Fatalf("%d results for %d values", len(out), len(raws))
	}
	return out
}

// jsonString is s as a JSON string.
func jsonString(t *testing.T, s string) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return string(raw)
}

// The date key reads a stored string as the kernel does: over every spelling,
// near misses of one included, cyoda_date_key has a key exactly where
// spi.ParseTemporalSubtype reads a value of the type, and the key is the one
// the planner binds for that value, to the nanosecond. Every value that is no
// string has no key, and no value has a key as no type.
func TestDateKey_ReadsDatesAsTheKernel(t *testing.T) {
	db := openPlannerDB(t).db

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
	raws := make([]string, len(texts))
	for i, s := range texts {
		raws[i] = jsonString(t, s)
	}

	for _, typ := range dateTypes {
		keys := storedResults(t, db, raws, `cyoda_date_key(data -> '$.p', ?)`, typ.String())
		dates := 0
		for i, s := range texts {
			got, _ := keys[i].([]byte)
			if keys[i] != nil && got == nil {
				t.Fatalf("%q as %s has the key %#v, want a BLOB", s, typ, keys[i])
			}
			v, ok := spi.ParseTemporalSubtype(s, typ)
			switch {
			case !ok && got != nil:
				t.Errorf("%q as %s has the key %x, want none", s, typ, got)
			case ok && got == nil:
				t.Errorf("%q as %s has no key, want %x", s, typ, dateKeyBlob(v.At()))
			case ok:
				dates++
				if want := dateKeyBlob(v.At()); !bytes.Equal(got, want) {
					t.Errorf("%q as %s has the key %x, want %x", s, typ, got, want)
				}
			}
		}
		if dates < 100 {
			t.Errorf("only %d of the texts are a %s: this compares too little", dates, typ)
		}
	}

	others := []string{"0", "-0", "5", "2024", "20240101", "1e400", "true", "false", "null", "[]", `["2024"]`, "{}", `{"v":"2024"}`, ""}
	for _, typ := range dateTypes {
		for i, key := range storedResults(t, db, others, `cyoda_date_key(data -> '$.p', ?)`, typ.String()) {
			if key != nil {
				t.Errorf("%q, which is no string, has the %s key %x, want none", others[i], typ, key)
			}
		}
	}

	// A value has no key as no type, nor as a type that is no date or time
	// type: the key of a date is that of its type.
	for _, typ := range []any{nil, "", "STRING", "INTEGER", "local_date", "LOCAL_DATE ", 5} {
		for i, key := range storedResults(t, db, raws, `cyoda_date_key(data -> '$.p', ?)`, typ) {
			if key != nil {
				t.Errorf("%q has the key %x as the type %#v, want none", texts[i], key, typ)
				break
			}
		}
	}
}

// The date key orders as the instants do: SQLite compares BLOBs by their
// bytes, and the key of an earlier instant has the smaller bytes, from the
// year 0000 to 9999, to the nanosecond.
func TestDateKeyBlob_OrdersAsInstants(t *testing.T) {
	lo := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	hi := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	rng := rand.New(rand.NewPCG(5, 6))
	instants := []time.Time{time.Unix(lo, 0).UTC(), time.Unix(-1, 999999999).UTC(), time.Unix(0, 0).UTC(), time.Unix(0, 1).UTC(), time.Unix(hi-1, 999999999).UTC()}
	for range 20000 {
		at := time.Unix(lo+rng.Int64N(hi-lo), rng.Int64N(int64(time.Second))).UTC()
		instants = append(instants, at, at.Add(time.Nanosecond), at.Add(-time.Nanosecond))
	}
	for i := 1; i < len(instants); i++ {
		a, b := instants[i-1], instants[i]
		if got, want := bytes.Compare(dateKeyBlob(a), dateKeyBlob(b)), a.Compare(b); got != want {
			t.Fatalf("the keys of %s and %s compare %d, the instants %d", a.Format(time.RFC3339Nano), b.Format(time.RFC3339Nano), got, want)
		}
	}
}

// A key function reads its argument as JSON text and has a key only for a
// JSON value of its kind: a text that is no JSON, as a json_extract of a
// stored string gives, has none, however it begins.
func TestKeyFunctions_InvalidJSONHasNoKey(t *testing.T) {
	db := openPlannerDB(t).db
	for _, text := range []string{"trueX", "fals", "true false", `"abc`, `"abc"x`, "{", "[", "", " ", "garbage", "nul", "1x", `"2024-01-01`, `"2024-01-01"]`} {
		for _, expr := range []string{
			"cyoda_string_key(?)", "cyoda_bool_key(?)", "cyoda_number_order(?)", "cyoda_date_key(?, 'LOCAL_DATE')", "cyoda_date_key(?, 'YEAR')",
		} {
			var typ string
			if err := db.QueryRowContext(context.Background(), "SELECT typeof("+expr+")", text).Scan(&typ); err != nil {
				t.Fatalf("%s of %q: %v", expr, text, err)
			}
			if typ != "null" {
				t.Errorf("%s of %q is a %s, want NULL", expr, text, typ)
			}
		}
	}
}
