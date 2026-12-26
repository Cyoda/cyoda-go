package parity

import (
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// search_date_pushdown.go holds the searches whose answer depends on how a
// backend reads a date or a number in entity data: date conditions, which the
// SQL backends evaluate in the database through a date key, and a numeric sort
// over numbers beyond and below float64's range. The kernel (cyoda-go-spi)
// defines every answer, and every backend returns the rows, and the order, the
// kernel gives.

// RunSearchDateRangeOnData: a date condition on entity data compares values of
// the field's date type by the instant they stand for, at full precision. Two
// spellings of one instant are one value, a date before 1970 orders before
// every later one, and on a field declared [LOCAL_DATE, STRING] a date operand
// sees only the stored dates and a text operand only the stored text. A limit
// equal to the matched count answers every match, and one below it answers
// 400 SEARCH_RESULT_LIMIT.
func RunSearchDateRangeOnData(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	// $.z is declared [ZONED_DATE_TIME]: "utc" and "offset" are one instant.
	const zonedModel = "parity-search-date-range-zoned"
	z := setupBoundaryEntities(t, c, zonedModel, searchWorkflowJSON, []boundaryDoc{
		{"pre-1970", `{"z":"1969-07-20T20:17:40Z"}`},
		{"utc", `{"z":"2024-01-01T00:00:00Z"}`},
		{"offset", `{"z":"2024-01-01T01:00:00+01:00"}`},
		{"later", `{"z":"2024-06-01T00:00:00.000000001Z"}`},
	})
	for _, tc := range []struct {
		op, value string
		want      []string
	}{
		{"EQUALS", `"2024-01-01T02:00:00+02:00"`, []string{"utc", "offset"}},
		{"NOT_EQUAL", `"2024-01-01T00:00:00Z"`, []string{"pre-1970", "later"}},
		{"LESS_THAN", `"1970-01-01T00:00:00Z"`, []string{"pre-1970"}},
		{"GREATER_THAN", `"1969-07-20T20:17:40Z"`, []string{"utc", "offset", "later"}},
		{"LESS_OR_EQUAL", `"2024-01-01T01:00:00+01:00"`, []string{"pre-1970", "utc", "offset"}},
		{"GREATER_OR_EQUAL", `"2024-06-01T00:00:00.000000001Z"`, []string{"later"}},
		{"GREATER_THAN", `"2024-06-01T00:00:00Z"`, []string{"later"}},
		{"BETWEEN", `["1969-07-20T20:17:40Z", "2024-06-01T00:00:00.000000001Z"]`, []string{"utc", "offset"}},
		{"BETWEEN_INCLUSIVE", `["1969-07-20T21:17:40+01:00", "2024-01-01T00:00:00Z"]`, []string{"pre-1970", "utc", "offset"}},
	} {
		assertBoundarySearch(t, c, zonedModel, z, simpleCondition("$.z", tc.op, tc.value), tc.want...)
	}
	assertLimitAtMatchedCount(t, c, zonedModel, z, simpleCondition("$.z", "GREATER_OR_EQUAL", `"1900-01-01T00:00:00Z"`),
		"pre-1970", "utc", "offset", "later")

	// $.l is declared [LOCAL_DATE, STRING]: three dates beside two texts.
	const localModel = "parity-search-date-range-local"
	l := setupBoundaryEntities(t, c, localModel, searchWorkflowJSON, []boundaryDoc{
		{"pre-1970", `{"l":"1960-02-29"}`},
		{"jan", `{"l":"2024-01-15"}`},
		{"next-year", `{"l":"2025-03-01"}`},
		{"text-0", `{"l":"0-text"}`},
		{"text-abc", `{"l":"abc"}`},
	})
	for _, tc := range []struct {
		op, value string
		want      []string
	}{
		{"LESS_THAN", `"1970-01-01"`, []string{"pre-1970"}},
		{"GREATER_OR_EQUAL", `"2024-01-15"`, []string{"jan", "next-year"}},
		{"BETWEEN_INCLUSIVE", `["1960-02-29", "2024-01-15"]`, []string{"pre-1970", "jan"}},
		{"EQUALS", `"2024-01-15"`, []string{"jan"}},
		// A stored text is no date: it is not equal to one.
		{"NOT_EQUAL", `"2024-01-15"`, []string{"pre-1970", "next-year", "text-0", "text-abc"}},
		// A text operand compares with the stored text by bytes.
		{"EQUALS", `"abc"`, []string{"text-abc"}},
		{"LESS_THAN", `"1"`, []string{"text-0"}},
	} {
		assertBoundarySearch(t, c, localModel, l, simpleCondition("$.l", tc.op, tc.value), tc.want...)
	}
	assertLimitAtMatchedCount(t, c, localModel, l, simpleCondition("$.l", "LESS_THAN", `"2025-01-01"`),
		"pre-1970", "jan")
}

// assertLimitAtMatchedCount asserts that a direct search of condition with a
// limit equal to the matched count answers exactly the labelled documents,
// and with a limit one below it answers 400 SEARCH_RESULT_LIMIT.
func assertLimitAtMatchedCount(t *testing.T, c *client.Client, modelName string, ids map[string]string, condition string, wantLabels ...string) {
	t.Helper()
	want := make([]string, len(wantLabels))
	for i, l := range wantLabels {
		want[i] = ids[l]
	}
	sort.Strings(want)

	status, body, err := c.SyncSearchRawLimit(t, modelName, 1, condition, len(want))
	if err != nil {
		t.Fatalf("search %s at the limit: %v", condition, err)
	}
	if status != http.StatusOK {
		t.Errorf("search %s, limit %d: status %d, want 200; body: %s", condition, len(want), status, body)
	} else {
		got := resultIDs(t, body)
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("search %s, limit %d: got documents %v, want %v", condition, len(want), labelsOf(ids, got), wantLabels)
		}
	}

	status, body, err = c.SyncSearchRawLimit(t, modelName, 1, condition, len(want)-1)
	if err != nil {
		t.Fatalf("search %s over the limit: %v", condition, err)
	}
	if status != http.StatusBadRequest || !containsErrorCode(body, "SEARCH_RESULT_LIMIT") {
		t.Errorf("search %s, limit %d: status %d, want 400 SEARCH_RESULT_LIMIT; body: %s", condition, len(want)-1, status, body)
	}
}

// RunSearchSortDataNumericBeyondFloat: a numeric sort orders a number by the
// float64 it stands for, so a number beyond float64's range sorts as ±Inf and
// one below it as 0, where it ties with a stored 0 and the entity id decides.
// A tie keeps id order in both directions.
func RunSearchSortDataNumericBeyondFloat(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-sort-numeric-beyond-float"
	ids := setupBoundaryEntities(t, c, modelName, sortSimpleWorkflowJSON, []boundaryDoc{
		{"1e400", `{"n":1e400}`},
		{"-1e400", `{"n":-1e400}`},
		{"1e-400", `{"n":1e-400}`},
		{"0", `{"n":0}`},
		{"5", `{"n":5}`},
	})
	zeros := byID(ids, "0", "1e-400")

	assertRawSortedBothDoors(t, c, modelName, ids, "n:asc", "-1e400", zeros[0], zeros[1], "5", "1e400")
	assertRawSortedBothDoors(t, c, modelName, ids, "n:desc", "1e400", "5", zeros[0], zeros[1], "-1e400")

	// The edges of float64 and literals a database reads otherwise than
	// float64's nearest value: from 2^1024 − 2^970 a number sorts as +Inf and
	// just below as the largest float64; up to 2^-1075 in magnitude as 0, and
	// just above as the smallest subnormal; a 54-digit literal just below and
	// one just above the midpoint between 1 and the next float64; and 2.5
	// written with 100,000 zeros after the point.
	const edgeModel = "parity-sort-numeric-float-edges"
	inf, maxFloat, zero, minSubnormal := numberSortEdges()
	e := setupBoundaryEntities(t, c, edgeModel, sortSimpleWorkflowJSON, []boundaryDoc{
		{"inf", `{"m":` + inf + `}`},
		{"-inf", `{"m":-` + inf + `}`},
		{"max", `{"m":` + maxFloat + `}`},
		{"-max", `{"m":-` + maxFloat + `}`},
		{"zero-edge", `{"m":` + zero + `}`},
		{"-zero-edge", `{"m":-` + zero + `}`},
		{"0", `{"m":0}`},
		{"min-subnormal", `{"m":` + minSubnormal + `}`},
		{"1", `{"m":1}`},
		{"1-below-mid", `{"m":1.00000000000000011102230246251565404236316680908203124}`},
		{"1-above-mid", `{"m":1.00000000000000011102230246251565404236316680908203126}`},
		{"2.5", `{"m":0.` + strings.Repeat("0", 100000) + `25e100001}`},
	})
	zeroTie := byID(e, "zero-edge", "-zero-edge", "0")
	oneTie := byID(e, "1", "1-below-mid")
	asc := slices.Concat([]string{"-inf", "-max"}, zeroTie, []string{"min-subnormal"}, oneTie,
		[]string{"1-above-mid", "2.5", "max", "inf"})
	desc := slices.Concat([]string{"inf", "max", "2.5", "1-above-mid"}, oneTie, []string{"min-subnormal"}, zeroTie,
		[]string{"-max", "-inf"})
	assertRawSortedBothDoors(t, c, edgeModel, e, "m:asc", asc...)
	assertRawSortedBothDoors(t, c, edgeModel, e, "m:desc", desc...)
}

// numberSortEdges returns, as JSON number literals, 2^1024 − 2^970 (the least
// number that sorts as +Inf), the integer just below it (which sorts as the
// largest float64), 2^-1075 exactly (the greatest that sorts as 0), and a
// number just above it (which sorts as the smallest subnormal).
func numberSortEdges() (inf, maxFloat, zero, minSubnormal string) {
	two := big.NewInt(2)
	edge := new(big.Int).Sub(new(big.Int).Exp(two, big.NewInt(1024), nil), new(big.Int).Exp(two, big.NewInt(970), nil))
	inf = edge.String()
	maxFloat = new(big.Int).Sub(edge, big.NewInt(1)).String()
	// 2^-1075 has exactly 1075 digits after the point.
	zero = new(big.Float).SetMantExp(big.NewFloat(1), -1075).Text('f', 1075)
	minSubnormal = zero + "1"
	return inf, maxFloat, zero, minSubnormal
}

// byID returns the labels in the order of their entity ids, the order a tie
// on the sort key takes in both directions.
func byID(ids map[string]string, labels ...string) []string {
	out := slices.Clone(labels)
	sort.Slice(out, func(i, j int) bool { return ids[out[i]] < ids[out[j]] })
	return out
}

// assertRawSortedBothDoors runs a match-all search sorted by sortKey as a
// direct and as an async search and asserts that each answers with exactly the
// labelled documents in that order. The documents are not decoded: a number
// beyond float64 is not a Go float64.
func assertRawSortedBothDoors(t *testing.T, c *client.Client, modelName string, ids map[string]string, sortKey string, wantLabels ...string) {
	t.Helper()
	want := make([]string, len(wantLabels))
	for i, l := range wantLabels {
		want[i] = ids[l]
	}
	vals := url.Values{}
	vals.Add("sort", sortKey)
	status, body, err := c.DoRaw(t, http.MethodPost, "/api/search/direct/"+modelName+"/1?"+vals.Encode(), sortMatchAll)
	if err != nil {
		t.Fatalf("[%s] direct search: %v", sortKey, err)
	}
	if status != http.StatusOK {
		t.Errorf("[%s] direct search: status %d, want 200; body: %s", sortKey, status, body)
	} else if got := resultIDs(t, body); !slices.Equal(got, want) {
		t.Errorf("[%s] direct search: got %v, want %v", sortKey, labelsOf(ids, got), wantLabels)
	}
	if got, ok := asyncSearchIDs(t, c, modelName, 1, sortMatchAll, []string{sortKey}); ok && !slices.Equal(got, want) {
		t.Errorf("[%s] async search: got %v, want %v", sortKey, labelsOf(ids, got), wantLabels)
	}
}
