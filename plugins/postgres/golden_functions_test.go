package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/functions.golden from the database")

// goldenFile pins what the functions an operator's index may name return.
const goldenFile = "testdata/functions.golden"

// An index on one of these functions holds its results, and PostgreSQL does
// not rebuild the index when the function changes, so a changed result leaves
// the index wrong without an error. This pins every one of them over the
// corpus: a change shows here, and is then a change to stored data, made on
// purpose and with the rebuild of the indexes that depend on it. -update
// rewrites the file.
func TestFunctions_Golden(t *testing.T) {
	pool := newCTPool(t, freshCTDatabase(t), 4, nil)
	if err := postgres.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	numbers := sortedUnique(slices.Concat(spitest.SortNumbers(), spitest.PushdownStoredNumbers()))
	var strs []string
	for _, s := range sortedUnique(spitest.PushdownStoredStrings()) {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("marshal %q: %v", s, err)
		}
		strs = append(strs, string(raw))
	}
	others := []string{"true", "false", "null", "[]", "[5]", `["2024"]`, "{}", `{"x":5}`}
	everything := slices.Concat(numbers, strs, others)

	var b strings.Builder
	section := func(title, query string, show func(string) string, values []string, args ...any) {
		fmt.Fprintf(&b, "# %s\n", title)
		rows, err := pool.Query(context.Background(), query, append([]any{values}, args...)...)
		if err != nil {
			t.Fatalf("%s: %v", title, err)
		}
		defer rows.Close()
		for rows.Next() {
			var in string
			var out *string
			if err := rows.Scan(&in, &out); err != nil {
				t.Fatalf("%s: scan: %v", title, err)
			}
			result := "NULL"
			if out != nil {
				result = abbreviateGolden(show(*out))
			}
			fmt.Fprintf(&b, "%s\t%s\n", abbreviateGolden(in), result)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", title, err)
		}
		b.WriteString("\n")
	}

	asIs := func(s string) string { return s }
	// A float8 is read as its bits, which the session's settings do not
	// change, and written as Go's shortest text of them, with the sign of a
	// zero.
	float8Bits := func(s string) string {
		bits, err := strconv.ParseUint(strings.TrimPrefix(s, `\x`), 16, 64)
		if err != nil {
			t.Fatalf("float8 bits %q: %v", s, err)
		}
		return strconv.FormatFloat(math.Float64frombits(bits), 'g', -1, 64)
	}
	section("cyoda_number_order", `SELECT v, float8send(cyoda_number_order(v::jsonb))::text
	   FROM unnest($1::text[]) WITH ORDINALITY AS u(v, i) ORDER BY i`, float8Bits, everything)
	section("cyoda_jsonb_numeric", `SELECT v, cyoda_jsonb_numeric(v::jsonb)::text
	   FROM unnest($1::text[]) WITH ORDINALITY AS u(v, i) ORDER BY i`, asIs, everything)
	section("cyoda_string_key", `SELECT v, cyoda_string_key(v::jsonb)
	   FROM unnest($1::text[]) WITH ORDINALITY AS u(v, i) ORDER BY i`, asIs, everything)
	section("cyoda_bool_key", `SELECT v, cyoda_bool_key(v::jsonb)::text
	   FROM unnest($1::text[]) WITH ORDINALITY AS u(v, i) ORDER BY i`, asIs, everything)
	for _, typ := range dateTypes {
		section("cyoda_date_key "+typ.String(), `SELECT v, cyoda_date_key(v::jsonb, $2)::text
		   FROM unnest($1::text[]) WITH ORDINALITY AS u(v, i) ORDER BY i`, asIs, everything, typ.String())
	}
	got := b.String()

	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenFile), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(goldenFile, []byte(got), 0o644); err != nil {
			t.Fatalf("write %s: %v", goldenFile, err)
		}
		return
	}
	want, err := os.ReadFile(goldenFile)
	if err != nil {
		t.Fatalf("read %s (run with -update to write it): %v", goldenFile, err)
	}
	if got != string(want) {
		gotLines, wantLines := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		shown := 0
		for i := 0; i < max(len(gotLines), len(wantLines)) && shown < 20; i++ {
			var g, w string
			if i < len(gotLines) {
				g = gotLines[i]
			}
			if i < len(wantLines) {
				w = wantLines[i]
			}
			if g != w {
				shown++
				t.Errorf("line %d:\n  got  %s\n  want %s", i+1, g, w)
			}
		}
		t.Errorf("the functions' results differ from %s", goldenFile)
	}
}

// sortedUnique is values sorted, each once.
func sortedUnique(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}

// abbreviateGolden keeps a golden line readable: a long text is written as its
// ends, its length and a hash of the whole, which still pins every byte.
func abbreviateGolden(s string) string {
	s = strings.NewReplacer("\\", `\\`, "\n", `\n`, "\t", `\t`).Replace(s)
	if len(s) <= 120 {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	head, tail := 40, len(s)-20
	for !utf8.RuneStart(s[head]) {
		head--
	}
	for !utf8.RuneStart(s[tail]) {
		tail++
	}
	return fmt.Sprintf("%s…%s (%d bytes, sha256 %s)", s[:head], s[tail:], len(s), hex.EncodeToString(sum[:8]))
}
