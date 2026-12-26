package sqlite

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cyoda/cyoda-go-spi/spitest"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/functions.golden from the functions")

// goldenFile pins what the functions an operator's index may name return.
const goldenFile = "testdata/functions.golden"

// An index on one of these functions holds its results, and SQLite does not
// rebuild the index when the function changes, so a changed result leaves the
// index wrong without an error. The functions are Go code in this process: an
// SPI pin, a dependency or a Go toolchain update can change one. This pins
// every one of them over the corpus: a change shows here, and is then a change
// to stored data, made on purpose and with the rebuild of the indexes that
// depend on it. -update rewrites the file.
func TestFunctions_Golden(t *testing.T) {
	db := openPlannerDB(t).db

	numbers := sortedUnique(slices.Concat(spitest.SortNumbers(), spitest.PushdownStoredNumbers()))
	var strs []string
	for _, s := range sortedUnique(spitest.PushdownStoredStrings()) {
		strs = append(strs, jsonString(t, s))
	}
	others := []string{"true", "false", "null", "[]", "[5]", `["2024"]`, "{}", `{"x":5}`, ""}
	everything := slices.Concat(numbers, strs, others)

	var b strings.Builder
	section := func(title, expr string, args ...any) {
		fmt.Fprintf(&b, "# %s\n", title)
		for i, out := range storedResults(t, db, everything, expr, args...) {
			in := everything[i]
			if in == "" {
				in = "(absent)"
			}
			fmt.Fprintf(&b, "%s\t%s\n", abbreviateGolden(in), abbreviateGolden(showResult(t, out)))
		}
		b.WriteString("\n")
	}
	section("cyoda_number_order", `cyoda_number_order(data -> '$.p')`)
	section("cyoda_string_key", `cyoda_string_key(data -> '$.p')`)
	section("cyoda_bool_key", `cyoda_bool_key(data -> '$.p')`)
	for _, typ := range dateTypes {
		section("cyoda_date_key "+typ.String(), `cyoda_date_key(data -> '$.p', ?)`, typ.String())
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

// showResult writes a function's result with its SQL type: NULL, a REAL with
// the sign of a zero, an INTEGER, a TEXT quoted, a BLOB in hex.
func showResult(t *testing.T, v any) string {
	t.Helper()
	switch r := v.(type) {
	case nil:
		return "NULL"
	case float64:
		return "real " + showFloat(r)
	case int64:
		return "integer " + strconv.FormatInt(r, 10)
	case string:
		return "text " + strconv.Quote(r)
	case []byte:
		return "blob " + hex.EncodeToString(r)
	}
	t.Fatalf("a result of the type %T", v)
	return ""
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
