package e2e_test

// search_boundary_test.go — searches whose operand or stored value sits at the
// edge of what PostgreSQL represents, over the full HTTP stack: numbers beyond
// binary64 and beyond PostgreSQL's numeric, creation dates a microsecond apart, a
// bounded search on a numeric condition, grouped statistics under a numeric
// condition, a quoted number on every surface that takes a condition, and a
// text operand that holds U+0000. The kernel defines every answer; the
// expected rows are written by hand from its rules. The cross-backend parity
// scenarios of the same shapes are in e2e/parity/search_boundary.go.
//
// Each test imports every document it stores as a model sample, so each field
// is declared with the types of the values stored in it, and a document holds
// only the fields of its own check.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// boundaryWorkflowJSON creates every entity in CREATED; "approve" moves one to
// APPROVED.
const boundaryWorkflowJSON = statsWorkflowJSON

// setupBoundaryModel imports every document as a sample, locks the model,
// imports workflowJSON and creates one entity per document. It returns the
// entity ids in the order of docs.
func setupBoundaryModel(t *testing.T, model, workflowJSON string, docs ...string) []string {
	t.Helper()
	for _, d := range docs {
		importModelSampleE2E(t, model, 1, d)
	}
	lockModelE2E(t, model, 1)
	if status, body := importWorkflowE2E(t, model, 1, workflowJSON); status != http.StatusOK {
		t.Fatalf("import workflow for %s: %d: %s", model, status, body)
	}
	ids := make([]string, len(docs))
	for i, d := range docs {
		ids[i] = createEntityE2E(t, model, 1, d)
	}
	return ids
}

// boundaryCond is a simple condition whose operand is the JSON text value,
// written as is, so a number keeps every digit it is written with.
func boundaryCond(path, op, value string) string {
	return fmt.Sprintf(`{"type":"simple","jsonPath":%q,"operatorType":%q,"value":%s}`, path, op, value)
}

// ndjsonIDs reads the entity ids of an NDJSON search answer. The documents are
// not decoded: a number beyond binary64 is not a Go float64.
func ndjsonIDs(t *testing.T, body string) []string {
	t.Helper()
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r struct {
			Meta struct {
				ID string `json:"id"`
			} `json:"meta"`
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode search answer line: %v; line: %s", err, line)
		}
		ids = append(ids, r.Meta.ID)
	}
	return ids
}

// assertSameIDs fails unless got and want hold the same ids.
func assertSameIDs(t *testing.T, what string, got, want []string) {
	t.Helper()
	g := slices.Clone(got)
	w := slices.Clone(want)
	sort.Strings(g)
	sort.Strings(w)
	if !slices.Equal(g, w) {
		t.Errorf("%s: got ids %v, want %v", what, g, w)
	}
}

// assertDirectSearch runs a direct search and asserts that it answers 200 with
// exactly the want ids.
func assertDirectSearch(t *testing.T, model, condition string, want ...string) {
	t.Helper()
	status, body := searchDirectRaw(t, model, 1, condition, "")
	if status != http.StatusOK {
		t.Errorf("search %s: status %d, want 200; body: %s", condition, status, body)
		return
	}
	assertSameIDs(t, "search "+condition, ndjsonIDs(t, body), want)
}

// TestSearch_NumberBeyondFloat64: an operand above the binary64 range finds
// every smaller stored number, and a stored number above it is found.
func TestSearch_NumberBeyondFloat64(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-boundary-beyond-float64"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON,
		`{"below":5}`, `{"below":1e308}`, `{"above":1e400}`, `{"above":5}`)
	assertDirectSearch(t, model, boundaryCond("$.below", "LESS_THAN", "1e400"), ids[0], ids[1])
	assertDirectSearch(t, model, boundaryCond("$.above", "GREATER_THAN", "100"), ids[2])
}

// TestSearch_OperandBeyondStorableNumber: an operand PostgreSQL's numeric
// cannot hold — a huge exponent, or more fractional digits than it keeps — is
// answered as the kernel compares it, never with an error.
func TestSearch_OperandBeyondStorableNumber(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-boundary-beyond-storable"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, `{"n":0}`, `{"n":5}`)
	assertDirectSearch(t, model, boundaryCond("$.n", "LESS_THAN", "1e2000000000"), ids[0], ids[1])
	assertDirectSearch(t, model, boundaryCond("$.n", "GREATER_THAN", "1e-20000"), ids[1])
	assertDirectSearch(t, model, boundaryCond("$.n", "GREATER_THAN", "-5e-16384"), ids[0], ids[1])
	// 0e2000000000 is zero, and BETWEEN excludes its bounds.
	assertDirectSearch(t, model, boundaryCond("$.n", "BETWEEN", "[0e2000000000, 10]"), ids[1])
}

// TestSearch_CreationDateInstants: creationDate compares as an instant, at full
// precision, in any offset the operand is written in.
func TestSearch_CreationDateInstants(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-boundary-creation-date"
	a := setupBoundaryModel(t, model, boundaryWorkflowJSON, `{"n":1}`)[0]
	// b is created at a later instant than a.
	time.Sleep(50 * time.Millisecond)
	b := createEntityE2E(t, model, 1, `{"n":2}`)

	status, results := directSearchSorted(t, model, 1, matchAllCond, []string{"@creationDate:asc"})
	if status != http.StatusOK || len(results) != 2 || resultMetaID(t, results[0]) != a {
		t.Fatalf("creation order: status %d, results %v", status, results)
	}
	created := make([]time.Time, 2)
	for i, r := range results {
		meta, _ := r["meta"].(map[string]any)
		cd, _ := meta["creationDate"].(string)
		tm, err := time.Parse(time.RFC3339Nano, cd)
		if err != nil {
			t.Fatalf("creationDate %q: %v", cd, err)
		}
		created[i] = tm
	}
	if !created[0].Before(created[1]) {
		t.Fatalf("creation dates not increasing: %v", created)
	}
	utc := func(tm time.Time) string { return tm.UTC().Format(time.RFC3339Nano) }
	east := created[0].In(time.FixedZone("", 5*60*60+30*60)).Format(time.RFC3339Nano)

	for _, tc := range []struct {
		op    string
		value any
		want  []string
	}{
		{"LESS_THAN", "2099-01-01T00:00:00Z", []string{a, b}},
		{"GREATER_THAN", "2099-01-01T00:00:00Z", nil},
		{"BETWEEN", []string{"2001-01-01T00:00:00Z", "2099-01-01T00:00:00Z"}, []string{a, b}},
		{"EQUALS", utc(created[0]), []string{a}},
		{"EQUALS", east, []string{a}},
		{"NOT_EQUAL", east, []string{b}},
		{"EQUALS", utc(created[0].Add(time.Microsecond)), nil},
		{"LESS_THAN", utc(created[0].Add(time.Microsecond)), []string{a}},
		{"GREATER_THAN", utc(created[0].Add(-time.Microsecond)), []string{a, b}},
		{"GREATER_THAN", utc(created[0]), []string{b}},
	} {
		assertDirectSearch(t, model, lifecycleCond(t, "creationDate", tc.op, tc.value), tc.want...)
	}
}

// TestSearch_TextOperandHoldingNUL: a text operand may hold U+0000, which
// PostgreSQL's text cannot. Text compares byte by byte, so "b" < "b\u0000" <
// "ba", and no stored text equals or starts with such an operand. The search
// answers 200 with the rows the kernel matches, on a data field and on state.
func TestSearch_TextOperandHoldingNUL(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-boundary-text-nul"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, `{"t":"a"}`, `{"t":"b"}`, `{"t":"ba"}`, `{"t":"c"}`)
	approveE2E(t, ids[2], `{"t":"ba"}`)

	for _, tc := range []struct {
		op, value string
		want      []string
	}{
		{"LESS_THAN", `"b\u0000"`, []string{ids[0], ids[1]}},
		{"GREATER_OR_EQUAL", `"b\u0000"`, []string{ids[2], ids[3]}},
		{"BETWEEN", `["a\u0000", "b\u0000"]`, []string{ids[1]}},
		{"NOT_EQUAL", `"b\u0000"`, ids},
		{"STARTS_WITH", `"b\u0000"`, nil},
	} {
		assertDirectSearch(t, model, boundaryCond("$.t", tc.op, tc.value), tc.want...)
	}
	assertDirectSearch(t, model, lifecycleCond(t, "state", "LESS_THAN", "APPROVED\x00"), ids[2])
	assertDirectSearch(t, model, lifecycleCond(t, "state", "GREATER_THAN", "APPROVED\x00"), ids[0], ids[1], ids[3])
}

// TestSearch_NumericCondition_BoundedOrFail: a numeric condition with a limit
// is bounded or fails — a limit equal to the matches answers every match, one
// below answers 400 SEARCH_RESULT_LIMIT.
func TestSearch_NumericCondition_BoundedOrFail(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-boundary-limit-numeric"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON,
		`{"amount":1}`, `{"amount":2}`, `{"amount":3}`, `{"amount":4}`, `{"amount":5}`)
	cond := boundaryCond("$.amount", "GREATER_OR_EQUAL", "3")

	status, body := searchDirectRaw(t, model, 1, cond, "?limit=3")
	if status != http.StatusOK {
		t.Fatalf("3 matches, limit 3: status %d, want 200; body: %s", status, body)
	}
	assertSameIDs(t, "3 matches, limit 3", ndjsonIDs(t, body), ids[2:])

	status, body = searchDirectRaw(t, model, 1, cond, "?limit=2")
	if status != http.StatusBadRequest {
		t.Fatalf("3 matches, limit 2: status %d, want 400; body: %s", status, body)
	}
	if code := problemErrorCode(body); code != "SEARCH_RESULT_LIMIT" {
		t.Errorf("3 matches, limit 2: errorCode %q, want SEARCH_RESULT_LIMIT; body: %s", code, body)
	}
}

// groupedStatsRaw posts a grouped-statistics request and returns the status and
// the body.
func groupedStatsRaw(t *testing.T, model, request string) (int, string) {
	t.Helper()
	resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/entity/stats/%s/1/query", model), request)
	return resp.StatusCode, readBody(t, resp)
}

// approveE2E moves an entity to APPROVED through the manual transition.
func approveE2E(t *testing.T, id, doc string) {
	t.Helper()
	resp := doAuth(t, http.MethodPut, "/api/entity/JSON/"+id+"/approve", doc)
	if body := readBody(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("approve %s: %d: %s", id, resp.StatusCode, body)
	}
}

// assertAggregate asserts one aggregate of a bucket.
func assertAggregate(t *testing.T, bucket map[string]any, alias string, want float64) {
	t.Helper()
	aggs, _ := bucket["aggregations"].(map[string]any)
	got, ok := aggs[alias].(float64)
	if !ok || math.Abs(got-want) > 1e-12*math.Max(math.Abs(want), 1) {
		t.Errorf("bucket %v: %s = %v, want %v", bucket["groupKey"], alias, aggs[alias], want)
	}
}

// TestGroupedStats_NumericCondition: grouped statistics under a numeric
// condition count every matching entity, including one holding a number beyond
// binary64, and aggregate only the finite numbers.
func TestGroupedStats_NumericCondition(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-boundary-stats-numeric"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON,
		`{"amount":5}`, `{"amount":10}`, `{"amount":1e400}`, `{"amount":20}`, `{"amount":30}`)
	approveE2E(t, ids[3], `{"amount":20}`)
	approveE2E(t, ids[4], `{"amount":30}`)

	status, body := groupedStatsRaw(t, model, `{
		"groupBy": ["state"],
		"condition": {"type":"simple","jsonPath":"$.amount","operatorType":"GREATER_OR_EQUAL","value":10},
		"aggregations": [
			{"op":"sum","field":"$.amount","as":"sum"},
			{"op":"avg","field":"$.amount","as":"avg"},
			{"op":"min","field":"$.amount","as":"min"},
			{"op":"max","field":"$.amount","as":"max"}
		]
	}`)
	if status != http.StatusOK {
		t.Fatalf("grouped statistics: status %d, want 200; body: %s", status, body)
	}
	buckets := decodeBuckets(t, body)
	if len(buckets) != 2 {
		t.Fatalf("want 2 buckets, got %d: %s", len(buckets), body)
	}
	// CREATED holds 10 and 1e400; 5 does not match. 1e400 is counted, not
	// aggregated.
	created := findBucket(buckets, "state", "CREATED")
	approved := findBucket(buckets, "state", "APPROVED")
	if created == nil || approved == nil {
		t.Fatalf("want buckets CREATED and APPROVED: %s", body)
	}
	if created["count"] != float64(2) || approved["count"] != float64(2) {
		t.Errorf("counts: CREATED %v, APPROVED %v, want 2 and 2", created["count"], approved["count"])
	}
	for alias, want := range map[string]float64{"sum": 10, "avg": 10, "min": 10, "max": 10} {
		assertAggregate(t, created, alias, want)
	}
	for alias, want := range map[string]float64{"sum": 50, "avg": 25, "min": 20, "max": 30} {
		assertAggregate(t, approved, alias, want)
	}
}

// TestGroupedStats_NonFiniteAggregateFails: an aggregate whose result is
// beyond binary64 — a sum, a standard deviation — fails the request with a 5xx
// problem document carrying a ticket, never a 200 with a broken body. The body
// names neither the aggregation nor its value.
func TestGroupedStats_NonFiniteAggregateFails(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	for _, tc := range []struct {
		name, model, op string
		docs            []string
	}{
		{"SumBeyondFloat64", "e2e-boundary-stats-sum-overflow", "sum", []string{`{"v":1e308}`, `{"v":1e308}`}},
		{"StdevBeyondFloat64", "e2e-boundary-stats-stdev-overflow", "stdev", []string{`{"v":-1.7e308}`, `{"v":1.7e308}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBoundaryModel(t, tc.model, boundaryWorkflowJSON, tc.docs...)
			resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/entity/stats/%s/1/query", tc.model),
				fmt.Sprintf(`{"groupBy":["state"],"aggregations":[{"op":%q,"field":"$.v","as":"overflowing_aggregate"}]}`, tc.op))
			body := readBody(t, resp)
			if resp.StatusCode < 500 {
				t.Fatalf("status %d, want 5xx; body: %q", resp.StatusCode, body)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/problem+json" {
				t.Errorf("content-type %q, want application/problem+json; body: %q", ct, body)
			}
			var pd struct {
				Status int    `json:"status"`
				Ticket string `json:"ticket"`
			}
			if err := json.Unmarshal([]byte(body), &pd); err != nil {
				t.Fatalf("body is not a problem document: %v; body: %q", err, body)
			}
			if pd.Status != resp.StatusCode || pd.Ticket == "" {
				t.Errorf("problem document: status %d, ticket %q; want status %d and a ticket; body: %s", pd.Status, pd.Ticket, resp.StatusCode, body)
			}
			if code := problemErrorCode(body); code != "SERVER_ERROR" {
				t.Errorf("errorCode %q, want SERVER_ERROR; body: %s", code, body)
			}
			for _, internal := range []string{"overflowing_aggregate", "Inf"} {
				if strings.Contains(body, internal) {
					t.Errorf("body names %q; want neither the aggregation nor its value: %s", internal, body)
				}
			}
		})
	}
}

// TestGroupedStats_FiniteAggregateOfExtremeValuesAnswers: an aggregate whose
// result is a finite number is answered, though a sum on the way to it or a
// square inside it is beyond binary64 or below its normal numbers.
func TestGroupedStats_FiniteAggregateOfExtremeValuesAnswers(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	for _, tc := range []struct {
		name, model, op string
		docs            []string
		want            float64
	}{
		{"StdevOfLargeValues", "e2e-boundary-stats-stdev-large", "stdev", []string{`{"v":1e300}`, `{"v":2e300}`}, 7.071067811865476e299},
		{"StdevOfSmallValues", "e2e-boundary-stats-stdev-small", "stdev", []string{`{"v":1e-300}`, `{"v":2e-300}`}, 7.071067811865475e-301},
		{"AvgOfLargeValues", "e2e-boundary-stats-avg-large", "avg", []string{`{"v":1e308}`, `{"v":1e308}`}, 1e308},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBoundaryModel(t, tc.model, boundaryWorkflowJSON, tc.docs...)
			status, body := groupedStatsRaw(t, tc.model,
				fmt.Sprintf(`{"groupBy":["state"],"aggregations":[{"op":%q,"field":"$.v","as":"a"}]}`, tc.op))
			if status != http.StatusOK {
				t.Fatalf("status %d, want 200; body: %q", status, body)
			}
			buckets := decodeBuckets(t, body)
			if len(buckets) != 1 {
				t.Fatalf("want 1 bucket, got %d: %s", len(buckets), body)
			}
			aggs, _ := buckets[0]["aggregations"].(map[string]any)
			if got, ok := aggs["a"].(float64); !ok || math.Abs(got-tc.want) > 1e-12*tc.want {
				t.Errorf("%s = %v, want %v", tc.op, aggs["a"], tc.want)
			}
		})
	}
}

// TestQuotedNumber_RefusedOnEverySurface: on a number field GREATER_THAN 42
// selects the greater numbers and GREATER_THAN "42" is refused, on every
// surface that takes a condition — direct search, async search, grouped
// statistics, conditional delete and a workflow criterion.
func TestQuotedNumber_RefusedOnEverySurface(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	docs := []string{`{"i":42}`, `{"i":100}`}
	number := boundaryCond("$.i", "GREATER_THAN", `42`)
	quoted := boundaryCond("$.i", "GREATER_THAN", `"42"`)

	t.Run("Quoted", func(t *testing.T) {
		const model = "e2e-boundary-quoted-refused"
		ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, docs...)
		assertRefusedEverywhere(t, model, quoted, "CONDITION_TYPE_MISMATCH", "$.i")
		// The refused delete removed nothing.
		assertDirectSearch(t, model, matchAllCond, ids...)
	})

	t.Run("DirectSearch", func(t *testing.T) {
		const model = "e2e-boundary-number-direct"
		ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, docs...)
		assertDirectSearch(t, model, number, ids[1])
	})

	t.Run("AsyncSearch", func(t *testing.T) {
		const model = "e2e-boundary-number-async"
		ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, docs...)
		job := submitAsyncSearch(t, model, 1, number)
		if s := waitForAsyncSearch(t, job, 30*time.Second); s != "SUCCESSFUL" {
			t.Fatalf("async search ended %q, want SUCCESSFUL", s)
		}
		resp := doAuth(t, http.MethodGet, "/api/search/async/"+job+"?pageSize=10&pageNumber=0", "")
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("async results: %d: %s", resp.StatusCode, body)
		}
		var page struct {
			Content []struct {
				Meta struct {
					ID string `json:"id"`
				} `json:"meta"`
			} `json:"content"`
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			t.Fatalf("decode async results: %v; body: %s", err, body)
		}
		var got []string
		for _, c := range page.Content {
			got = append(got, c.Meta.ID)
		}
		assertSameIDs(t, "async search", got, ids[1:])
	})

	t.Run("GroupedStatistics", func(t *testing.T) {
		const model = "e2e-boundary-number-stats"
		setupBoundaryModel(t, model, boundaryWorkflowJSON, docs...)
		status, body := groupedStatsRaw(t, model, fmt.Sprintf(`{
			"groupBy": ["state"],
			"condition": %s,
			"aggregations": [{"op":"sum","field":"$.i","as":"sum"}]
		}`, number))
		if status != http.StatusOK {
			t.Fatalf("grouped statistics: status %d; body: %s", status, body)
		}
		buckets := decodeBuckets(t, body)
		if len(buckets) != 1 || buckets[0]["count"] != float64(1) {
			t.Fatalf("want 1 bucket with count 1: %s", body)
		}
		assertAggregate(t, buckets[0], "sum", 100)
	})

	t.Run("ConditionalDelete", func(t *testing.T) {
		const model = "e2e-boundary-number-delete"
		ids := setupBoundaryModel(t, model, boundaryWorkflowJSON, docs...)
		resp := doAuth(t, http.MethodDelete, fmt.Sprintf("/api/entity/%s/1?verbose=true", model), number)
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("conditional delete: %d: %s", resp.StatusCode, body)
		}
		var out struct {
			IDs []string `json:"ids"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("decode delete answer: %v; body: %s", err, body)
		}
		assertSameIDs(t, "deleted", out.IDs, ids[1:])
		assertDirectSearch(t, model, matchAllCond, ids[0])
	})

	t.Run("WorkflowCriterion", func(t *testing.T) {
		criterionWorkflow := func(criterion string) string {
			return fmt.Sprintf(`{
				"importMode": "REPLACE",
				"workflows": [{
					"version": "1.1", "name": "number-criterion-wf", "initialState": "NONE", "active": true,
					"states": {
						"NONE": {"transitions": [{"name": "init", "next": "CREATED", "manual": false}]},
						"CREATED": {"transitions": [{"name": "advance", "next": "ADVANCED", "manual": false,
							"criterion": %s}]},
						"ADVANCED": {}
					}
				}]
			}`, criterion)
		}
		const model = "e2e-boundary-number-criterion"
		ids := setupBoundaryModel(t, model, criterionWorkflow(number), docs...)
		if s := getEntityState(t, ids[0]); s != "CREATED" {
			t.Errorf("i = 42: state %q, want CREATED", s)
		}
		if s := getEntityState(t, ids[1]); s != "ADVANCED" {
			t.Errorf("i = 100: state %q, want ADVANCED", s)
		}

		if status, body := importWorkflowE2E(t, model, 1, criterionWorkflow(quoted)); status != http.StatusOK {
			t.Fatalf("import workflow: %d: %s", status, body)
		}
		resp := doAuth(t, http.MethodPost, "/api/entity/JSON/"+model+"/1", docs[1])
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusBadRequest || problemErrorCode(body) != "WORKFLOW_FAILED" {
			t.Errorf("quoted criterion: status %d, want 400 WORKFLOW_FAILED; body: %s", resp.StatusCode, body)
		}
	})
}
