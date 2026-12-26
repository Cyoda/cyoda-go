package e2e_test

// search_date_key_test.go — a date condition on entity data over the full HTTP
// stack: PostgreSQL evaluates it in the database, through the date key, and
// answers with the rows the kernel selects. The cross-backend parity scenario
// of the same shapes is RunSearchDateRangeOnData (e2e/parity).

import (
	"net/http"
	"strconv"
	"testing"
)

// TestSearch_DateRangeOnDataField: on a field declared [ZONED_DATE_TIME] two
// spellings of one instant are one value and a date before 1970 orders before
// every later one; on a field declared [LOCAL_DATE, STRING] a date operand
// sees only the stored dates and a text operand only the stored text. A limit
// equal to the matched count answers every match, one below it 400
// SEARCH_RESULT_LIMIT.
func TestSearch_DateRangeOnDataField(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const zoned = "e2e-search-date-range-zoned"
	z := setupBoundaryModel(t, zoned, boundaryWorkflowJSON,
		`{"z":"1969-07-20T20:17:40Z"}`,
		`{"z":"2024-01-01T00:00:00Z"}`,
		`{"z":"2024-01-01T01:00:00+01:00"}`,
		`{"z":"2024-06-01T00:00:00.000000001Z"}`)
	pre1970, utc, offset, later := z[0], z[1], z[2], z[3]
	for _, tc := range []struct {
		op, value string
		want      []string
	}{
		{"EQUALS", `"2024-01-01T02:00:00+02:00"`, []string{utc, offset}},
		{"NOT_EQUAL", `"2024-01-01T00:00:00Z"`, []string{pre1970, later}},
		{"LESS_THAN", `"1970-01-01T00:00:00Z"`, []string{pre1970}},
		{"GREATER_THAN", `"1969-07-20T20:17:40Z"`, []string{utc, offset, later}},
		{"LESS_OR_EQUAL", `"2024-01-01T01:00:00+01:00"`, []string{pre1970, utc, offset}},
		{"GREATER_OR_EQUAL", `"2024-06-01T00:00:00.000000001Z"`, []string{later}},
		{"GREATER_THAN", `"2024-06-01T00:00:00Z"`, []string{later}},
		{"BETWEEN", `["1969-07-20T20:17:40Z", "2024-06-01T00:00:00.000000001Z"]`, []string{utc, offset}},
		{"BETWEEN_INCLUSIVE", `["1969-07-20T21:17:40+01:00", "2024-01-01T00:00:00Z"]`, []string{pre1970, utc, offset}},
	} {
		assertDirectSearch(t, zoned, boundaryCond("$.z", tc.op, tc.value), tc.want...)
	}
	assertDirectSearchLimit(t, zoned, boundaryCond("$.z", "GREATER_OR_EQUAL", `"1900-01-01T00:00:00Z"`),
		pre1970, utc, offset, later)

	const local = "e2e-search-date-range-local"
	l := setupBoundaryModel(t, local, boundaryWorkflowJSON,
		`{"l":"1960-02-29"}`,
		`{"l":"2024-01-15"}`,
		`{"l":"2025-03-01"}`,
		`{"l":"0-text"}`,
		`{"l":"abc"}`)
	lPre, jan, nextYear, text0, textAbc := l[0], l[1], l[2], l[3], l[4]
	for _, tc := range []struct {
		op, value string
		want      []string
	}{
		{"LESS_THAN", `"1970-01-01"`, []string{lPre}},
		{"GREATER_OR_EQUAL", `"2024-01-15"`, []string{jan, nextYear}},
		{"BETWEEN_INCLUSIVE", `["1960-02-29", "2024-01-15"]`, []string{lPre, jan}},
		{"EQUALS", `"2024-01-15"`, []string{jan}},
		{"NOT_EQUAL", `"2024-01-15"`, []string{lPre, nextYear, text0, textAbc}},
		{"EQUALS", `"abc"`, []string{textAbc}},
		{"LESS_THAN", `"1"`, []string{text0}},
	} {
		assertDirectSearch(t, local, boundaryCond("$.l", tc.op, tc.value), tc.want...)
	}
	assertDirectSearchLimit(t, local, boundaryCond("$.l", "LESS_THAN", `"2025-01-01"`), lPre, jan)
}

// assertDirectSearchLimit asserts that a direct search of condition with a
// limit equal to the matched count answers 200 with exactly want, and with a
// limit one below it answers 400 SEARCH_RESULT_LIMIT.
func assertDirectSearchLimit(t *testing.T, model, condition string, want ...string) {
	t.Helper()
	status, body := searchDirectRaw(t, model, 1, condition, "?limit="+strconv.Itoa(len(want)))
	if status != http.StatusOK {
		t.Errorf("search %s, limit %d: status %d, want 200; body: %s", condition, len(want), status, body)
	} else {
		assertSameIDs(t, "search "+condition+" at the limit", ndjsonIDs(t, body), want)
	}
	status, body = searchDirectRaw(t, model, 1, condition, "?limit="+strconv.Itoa(len(want)-1))
	if status != http.StatusBadRequest || problemErrorCode(body) != "SEARCH_RESULT_LIMIT" {
		t.Errorf("search %s, limit %d: status %d, want 400 SEARCH_RESULT_LIMIT; body: %s", condition, len(want)-1, status, body)
	}
}
