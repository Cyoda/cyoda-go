package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/internal/common/commontest"
)

// ---------------------------------------------------------------------------
// Temporal search filters: creationDate / lastUpdateTime
// chronological compare via LifecycleCondition, on a running Postgres
// backend through the full HTTP stack.
// ---------------------------------------------------------------------------

// lifecycleCond builds a {"type":"lifecycle",...} condition JSON string.
// value may be a string (scalar operand) or []string (BETWEEN's [lo, hi]).
func lifecycleCond(t *testing.T, field, operatorType string, value any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"type":         "lifecycle",
		"field":        field,
		"operatorType": operatorType,
		"value":        value,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle condition: %v", err)
	}
	return string(b)
}

// idSet returns the sorted set of entity IDs (via meta.id) from search results.
func idSet(t *testing.T, results []map[string]any) []string {
	t.Helper()
	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = resultMetaID(t, r)
	}
	sort.Strings(ids)
	return ids
}

// assertIDSet fails the test unless results contains exactly the given IDs
// (order-independent — GT/LT/GE/LE/NE/BETWEEN don't guarantee ordering).
func assertIDSet(t *testing.T, results []map[string]any, want []string) {
	t.Helper()
	got := idSet(t, results)
	wantSorted := append([]string(nil), want...)
	sort.Strings(wantSorted)
	if len(got) != len(wantSorted) {
		t.Fatalf("expected %d results %v, got %d %v", len(wantSorted), wantSorted, len(got), got)
	}
	for i := range got {
		if got[i] != wantSorted[i] {
			t.Fatalf("expected result set %v, got %v", wantSorted, got)
		}
	}
}

// setupTemporalEntities creates three entities A, B, C on model with a 50ms
// gap between each (guaranteeing distinct, chronologically ordered
// creationDate/lastUpdateTime), then reads back their meta.creationDate via
// a @creationDate:asc sorted search. Returns entity IDs and creationDate
// strings in chronological order (A, B, C).
func setupTemporalEntities(t *testing.T, model string) (ids [3]string, times [3]string) {
	t.Helper()
	setupSearchModel(t, model)

	idA := createEntityE2E(t, model, 1, `{"name":"A","amount":1,"status":"new"}`)
	time.Sleep(50 * time.Millisecond)
	idB := createEntityE2E(t, model, 1, `{"name":"B","amount":2,"status":"new"}`)
	time.Sleep(50 * time.Millisecond)
	idC := createEntityE2E(t, model, 1, `{"name":"C","amount":3,"status":"new"}`)

	status, results := directSearchSorted(t, model, 1, matchAllCond, []string{"@creationDate:asc"})
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}

	wantIDs := []string{idA, idB, idC}
	for i, wantID := range wantIDs {
		gotID := resultMetaID(t, results[i])
		if gotID != wantID {
			t.Fatalf("result[%d] id = %q, want %q (creation order) — entities not chronologically distinct?", i, gotID, wantID)
		}
	}

	for i := range results {
		meta, ok := results[i]["meta"].(map[string]any)
		if !ok {
			t.Fatalf("result[%d] has no meta object: %v", i, results[i])
		}
		cd, ok := meta["creationDate"].(string)
		if !ok || cd == "" {
			t.Fatalf("result[%d] meta.creationDate missing or not a string: %v", i, meta)
		}
		times[i] = cd
	}

	return [3]string{idA, idB, idC}, times
}

// --- Chronological correctness: creationDate ---

func TestSearchTemporal_CreationDate_GreaterThan(t *testing.T) {
	const model = "e2e-search-temporal-cd-gt"
	ids, times := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "creationDate", "GREATER_THAN", times[0])
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[1], ids[2]})
}

func TestSearchTemporal_CreationDate_GreaterOrEqual(t *testing.T) {
	const model = "e2e-search-temporal-cd-ge"
	ids, times := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "creationDate", "GREATER_OR_EQUAL", times[1])
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[1], ids[2]})
}

func TestSearchTemporal_CreationDate_LessThan(t *testing.T) {
	const model = "e2e-search-temporal-cd-lt"
	ids, times := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "creationDate", "LESS_THAN", times[2])
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[0], ids[1]})
}

func TestSearchTemporal_CreationDate_LessOrEqual(t *testing.T) {
	const model = "e2e-search-temporal-cd-le"
	ids, times := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "creationDate", "LESS_OR_EQUAL", times[1])
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[0], ids[1]})
}

func TestSearchTemporal_CreationDate_Equals(t *testing.T) {
	const model = "e2e-search-temporal-cd-eq"
	ids, times := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "creationDate", "EQUALS", times[1])
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[1]})
}

// TestSearchTemporal_CreationDate_Equals_FullPrecision: EQUALS compares the
// instant, so it finds B in another offset and not a microsecond after B.
func TestSearchTemporal_CreationDate_Equals_FullPrecision(t *testing.T) {
	const model = "e2e-search-temporal-cd-eq-full"
	ids, times := setupTemporalEntities(t, model)
	b, err := time.Parse(time.RFC3339Nano, times[1])
	if err != nil {
		t.Fatalf("parse creationDate %q: %v", times[1], err)
	}

	for _, tc := range []struct {
		operand string
		want    []string
	}{
		{b.In(time.FixedZone("", 2*60*60)).Format(time.RFC3339Nano), []string{ids[1]}},
		{b.Add(time.Microsecond).Format(time.RFC3339Nano), nil},
	} {
		status, results := directSearch(t, model, 1, lifecycleCond(t, "creationDate", "EQUALS", tc.operand))
		if status != http.StatusOK {
			t.Fatalf("EQUALS %s: expected 200, got %d", tc.operand, status)
		}
		assertIDSet(t, results, tc.want)
	}
}

func TestSearchTemporal_CreationDate_NotEqual(t *testing.T) {
	const model = "e2e-search-temporal-cd-ne"
	ids, times := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "creationDate", "NOT_EQUAL", times[1])
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[0], ids[2]})
}

// TestSearchTemporal_CreationDate_Between exercises the kernel-authoritative
// EXCLUSIVE BETWEEN alongside its inclusive twin BETWEEN_INCLUSIVE. With the
// operands pinned to A's and C's exact instants, EXCLUSIVE BETWEEN drops both
// on-boundary rows (A == lo, C == hi) and keeps only B, which lies strictly
// inside; BETWEEN_INCLUSIVE keeps all three. Mirrors the numeric convention in
// plugins/*/searcher_test.go (FilterBetween excludes its bounds).
func TestSearchTemporal_CreationDate_Between(t *testing.T) {
	const model = "e2e-search-temporal-cd-between"
	ids, times := setupTemporalEntities(t, model)

	// EXCLUSIVE: A (== times[0]) and C (== times[2]) sit on the boundary and are
	// dropped; only B (times[1]) lies strictly inside the open interval.
	cond := lifecycleCond(t, "creationDate", "BETWEEN", []string{times[0], times[2]})
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[1]})

	// INCLUSIVE twin: the same window keeps both on-boundary rows plus B.
	condInc := lifecycleCond(t, "creationDate", "BETWEEN_INCLUSIVE", []string{times[0], times[2]})
	statusInc, resultsInc := directSearch(t, model, 1, condInc)
	if statusInc != http.StatusOK {
		t.Fatalf("expected 200, got %d", statusInc)
	}
	assertIDSet(t, resultsInc, []string{ids[0], ids[1], ids[2]})
}

// --- lastUpdateTime ---

// TestSearchTemporal_LastUpdateTime_GreaterThan verifies lastUpdateTime is
// wired through the same chronological (not lexical) comparison path.
// lastUpdateTime == creationDate immediately after create (no updates have
// happened), so filtering on lastUpdateTime > A's creationDate must return
// exactly {B, C} — the same set as the creationDate GT case.
func TestSearchTemporal_LastUpdateTime_GreaterThan(t *testing.T) {
	const model = "e2e-search-temporal-lut-gt"
	ids, times := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "lastUpdateTime", "GREATER_THAN", times[0])
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[1], ids[2]})
}

// --- Accepted 200 (explicit status check on top of the matrix above) ---

func TestSearchTemporal_Accepted200(t *testing.T) {
	const model = "e2e-search-temporal-accepted"
	ids, _ := setupTemporalEntities(t, model)

	cond := lifecycleCond(t, "creationDate", "GREATER_THAN", "2000-01-01T00:00:00Z")
	status, results := directSearch(t, model, 1, cond)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	assertIDSet(t, results, []string{ids[0], ids[1], ids[2]})
}

// --- 400 error table ---

// TestSearchTemporal_400_StringOpOnTemporalField verifies that a string
// operator (CONTAINS) on a temporal meta field is REJECTED as 400
// CONDITION_TYPE_MISMATCH: the operator does not apply to the field's type.
func TestSearchTemporal_400_StringOpOnTemporalField(t *testing.T) {
	const model = "e2e-search-temporal-400-string-op"
	setupSearchModel(t, model)
	createEntityE2E(t, model, 1, `{"name":"A","amount":1,"status":"new"}`)

	cond := lifecycleCond(t, "creationDate", "CONTAINS", "2021")
	resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/search/direct/%s/%d", model, 1), cond)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		body := readBody(t, resp)
		t.Fatalf("expected 400, got %d; body: %s", resp.StatusCode, body)
	}
	commontest.ExpectErrorCode(t, resp, "CONDITION_TYPE_MISMATCH")
}

func TestSearchTemporal_400_BadOperand(t *testing.T) {
	const model = "e2e-search-temporal-400-bad-operand"
	setupSearchModel(t, model)
	createEntityE2E(t, model, 1, `{"name":"A","amount":1,"status":"new"}`)

	cond := lifecycleCond(t, "creationDate", "GREATER_THAN", "not-a-date")
	resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/search/direct/%s/%d", model, 1), cond)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		body := readBody(t, resp)
		t.Fatalf("expected 400, got %d; body: %s", resp.StatusCode, body)
	}
	commontest.ExpectErrorCode(t, resp, "CONDITION_TYPE_MISMATCH")
}

// TestSearchTemporal_400_OperandOfAnotherDateType: creationDate is a date-time
// with an offset, so a date-time without one, a date and a year are refused.
func TestSearchTemporal_400_OperandOfAnotherDateType(t *testing.T) {
	const model = "e2e-search-temporal-400-date-type"
	setupSearchModel(t, model)
	createEntityE2E(t, model, 1, `{"name":"A","amount":1,"status":"new"}`)

	for _, operand := range []string{"2021-01-01T00:00:00", "2021-01-01", "2021"} {
		t.Run(operand, func(t *testing.T) {
			resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/search/direct/%s/%d", model, 1), lifecycleCond(t, "creationDate", "GREATER_THAN", operand))
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d; body: %s", resp.StatusCode, readBody(t, resp))
			}
			commontest.ExpectErrorCode(t, resp, "CONDITION_TYPE_MISMATCH")
		})
	}
}

// TestSearchTemporal_400_BetweenScalarOperand verifies a BETWEEN condition
// whose operand is a scalar (not a 2-element array) is rejected with 400
// INVALID_CONDITION at the SearchService validation boundary (ValidateCondition ->
// validateOperand), rather than reaching a storage plugin. This is the
// postgres-panic repro: before the fix, betweenValues left spi.Filter.Values
// nil for a malformed BETWEEN and postgres's query planner panicked indexing
// f.Values[0] with no length guard (500), while sqlite's fallback silently
// matched all rows (200). Neither is acceptable — this must be 400.
func TestSearchTemporal_400_BetweenScalarOperand(t *testing.T) {
	const model = "e2e-search-temporal-400-between-scalar"
	setupSearchModel(t, model)
	createEntityE2E(t, model, 1, `{"name":"A","amount":1,"status":"new"}`)

	cond := lifecycleCond(t, "creationDate", "BETWEEN", "2021-01-01T00:00:00Z")
	resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/search/direct/%s/%d", model, 1), cond)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		body := readBody(t, resp)
		t.Fatalf("expected 400, got %d; body: %s", resp.StatusCode, body)
	}
	commontest.ExpectErrorCode(t, resp, "INVALID_CONDITION")
}

// TestSearchTemporal_400_BetweenWrongArity verifies a BETWEEN condition whose
// operand is an array with the wrong element count (1 or 3, rather than the
// required [lo, hi] pair) is rejected with 400 INVALID_CONDITION at the same
// validation boundary as the scalar-operand case above.
func TestSearchTemporal_400_BetweenWrongArity(t *testing.T) {
	const model = "e2e-search-temporal-400-between-arity"
	setupSearchModel(t, model)
	createEntityE2E(t, model, 1, `{"name":"A","amount":1,"status":"new"}`)

	cases := []struct {
		name  string
		value []string
	}{
		{"one-element", []string{"2021-01-01T00:00:00Z"}},
		{"three-element", []string{"2021-01-01T00:00:00Z", "2021-06-01T00:00:00Z", "2021-12-01T00:00:00Z"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cond := lifecycleCond(t, "creationDate", "BETWEEN", tc.value)
			resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/search/direct/%s/%d", model, 1), cond)
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusBadRequest {
				body := readBody(t, resp)
				t.Fatalf("expected 400, got %d; body: %s", resp.StatusCode, body)
			}
			commontest.ExpectErrorCode(t, resp, "INVALID_CONDITION")
		})
	}
}

func TestSearchTemporal_400_UnknownMetaField(t *testing.T) {
	const model = "e2e-search-temporal-400-unknown-field"
	setupSearchModel(t, model)
	createEntityE2E(t, model, 1, `{"name":"A","amount":1,"status":"new"}`)

	cond := lifecycleCond(t, "bogusField", "EQUALS", "x")
	resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/search/direct/%s/%d", model, 1), cond)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		body := readBody(t, resp)
		t.Fatalf("expected 400, got %d; body: %s", resp.StatusCode, body)
	}
	commontest.ExpectErrorCode(t, resp, "INVALID_FIELD_PATH")
}
