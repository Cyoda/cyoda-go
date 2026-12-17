package e2e_test

// grouped_stats_test.go — in-process e2e tests for
// POST /api/entity/stats/{entityName}/{modelVersion}/query. The parity suite
// (e2e/parity/grouped_stats.go) covers cross-backend behavioural agreement
// via subprocess-launched fixtures; these tests verify the HTTP wiring on the
// canonical backend (postgres testcontainer): handler → service → SPI →
// postgres GROUP BY → JSON response. They exercise the happy path, an
// aggregation request (sum + avg + stdev), the validation-error path (empty
// groupBy → 400 MISSING_GROUP_BY surfaced via the common RFC 9457
// problem+json shape with properties.errorCode), typed group keys and their
// round trip through EQUALS, and one test per refusal of the path table.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/cyoda/cyoda-go/internal/common/commontest"
	"github.com/google/uuid"
)

// statsWorkflowJSON is the same canonical workflow used by the search tests:
// auto NONE → CREATED on create, manual CREATED → APPROVED. Entities created
// here land in CREATED, which makes the lifecycle-state condition path
// meaningful (state == "CREATED" matches all rows).
const statsWorkflowJSON = `{
	"importMode": "REPLACE",
	"workflows": [{
		"version": "1.1", "name": "stats-wf", "initialState": "NONE", "active": true,
		"states": {
			"NONE":     {"transitions": [{"name": "init",    "next": "CREATED",  "manual": false}]},
			"CREATED":  {"transitions": [{"name": "approve", "next": "APPROVED", "manual": true}]},
			"APPROVED": {}
		}
	}]
}`

// statsSampleDoc is the canonical sample document for SAMPLE_DATA schema
// inference. The default importModelE2E sample (`{name, amount, status}`)
// does not include variantId/price, and the resulting strict schema rejects
// extra fields on createEntity — so this test imports its own sample that
// covers every field used in the corpus.
const statsSampleDoc = `{"variantId":"v1","price":1.0}`

// setupStatsModel imports a model whose schema is inferred from
// statsSampleDoc, locks it, and imports statsWorkflowJSON. The combination
// gives every created entity an auto-init to CREATED so the lifecycle
// condition path is exercisable.
func setupStatsModel(t *testing.T, entityName string) {
	t.Helper()
	const modelVersion = 1
	importPath := fmt.Sprintf("/api/model/import/JSON/SAMPLE_DATA/%s/%d", entityName, modelVersion)
	resp := doAuth(t, http.MethodPost, importPath, statsSampleDoc)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import stats model %s: expected 200, got %d: %s", entityName, resp.StatusCode, body)
	}
	lockModelE2E(t, entityName, modelVersion)
	status, lockBody := importWorkflowE2E(t, entityName, modelVersion, statsWorkflowJSON)
	if status != http.StatusOK {
		t.Fatalf("import stats workflow %s: expected 200, got %d: %s", entityName, status, lockBody)
	}
}

// decodeBuckets parses the response body as the wire-shape grouped-stats
// array. Keeping the decoder local mirrors the parity client but avoids
// pulling its dependencies into the in-process e2e package.
func decodeBuckets(t *testing.T, body string) []map[string]any {
	t.Helper()
	var buckets []map[string]any
	if err := json.Unmarshal([]byte(body), &buckets); err != nil {
		t.Fatalf("decode grouped-stats response: %v\nbody: %s", err, body)
	}
	return buckets
}

// findBucket locates the bucket whose groupKey contains a (path, value) pair.
// Returns nil if not found. The wire format is groupKey: [{path, value}, ...].
func findBucket(buckets []map[string]any, path string, value any) map[string]any {
	for _, b := range buckets {
		gk, _ := b["groupKey"].([]any)
		for _, e := range gk {
			em, _ := e.(map[string]any)
			if em["path"] == path && em["value"] == value {
				return b
			}
		}
	}
	return nil
}

// TestGroupedStats_E2E_HappyPath verifies HTTP wiring on postgres: import a
// model with a workflow, create entities with mixed variantIds, POST a
// grouped-stats request, and assert the response shape, bucket count, and
// per-bucket count values.
func TestGroupedStats_E2E_HappyPath(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}

	const model = "e2e-grouped-stats-happy"
	setupStatsModel(t, model)

	// 3 variants, 5 entities: v1=2, v2=2, v3=1. All land in CREATED.
	createEntityE2E(t, model, 1, `{"variantId":"v1","price":10.0}`)
	createEntityE2E(t, model, 1, `{"variantId":"v1","price":12.0}`)
	createEntityE2E(t, model, 1, `{"variantId":"v2","price":8.0}`)
	createEntityE2E(t, model, 1, `{"variantId":"v2","price":8.0}`)
	createEntityE2E(t, model, 1, `{"variantId":"v3","price":100.0}`)

	reqBody := `{
		"groupBy": ["$.variantId"]
	}`
	path := fmt.Sprintf("/api/entity/stats/%s/1/query", model)
	resp := doAuth(t, http.MethodPost, path, reqBody)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grouped-stats happy: expected 200, got %d: %s", resp.StatusCode, body)
	}

	buckets := decodeBuckets(t, body)
	if len(buckets) != 3 {
		t.Fatalf("expected 3 buckets (v1, v2, v3), got %d: %s", len(buckets), body)
	}

	// Per-bucket counts. The wire `count` is JSON-decoded as float64 — the
	// service emits int64 but Go's encoding/json normalises numbers into a
	// single `any` type on decode.
	check := func(variant string, want float64) {
		b := findBucket(buckets, "$.variantId", variant)
		if b == nil {
			t.Errorf("missing bucket for variantId=%s; buckets=%s", variant, body)
			return
		}
		got, _ := b["count"].(float64)
		if got != want {
			t.Errorf("variantId=%s: count got %v, want %v", variant, got, want)
		}
		// No aggregations requested — the field must be omitted or empty.
		if aggs, ok := b["aggregations"].(map[string]any); ok && len(aggs) != 0 {
			t.Errorf("variantId=%s: aggregations should be omitted, got %v", variant, aggs)
		}
	}
	check("v1", 2)
	check("v2", 2)
	check("v3", 1)
}

// TestGroupedStats_E2E_Aggregations verifies the aggregation path end-to-end:
// sum + avg + stdev over $.price grouped by $.variantId, with a lifecycle
// condition `state == "CREATED"`. The condition matches all entities (they
// all auto-land in CREATED) but exercises the condition-parsing wire path.
func TestGroupedStats_E2E_Aggregations(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}

	const model = "e2e-grouped-stats-agg"
	setupStatsModel(t, model)

	// Four prices in one group: 10, 20, 30, 40 → sum=100, avg=25, stdev=sqrt(166.6...)
	// Using the sample-stdev formula: variance = sum((x-mean)^2)/(n-1) = 500/3,
	// stdev = sqrt(500/3) ≈ 12.909944487358056.
	prices := []float64{10, 20, 30, 40}
	for _, p := range prices {
		body := fmt.Sprintf(`{"variantId":"v1","price":%v}`, p)
		createEntityE2E(t, model, 1, body)
	}

	reqBody := `{
		"groupBy": ["$.variantId"],
		"condition": {"type":"lifecycle","field":"state","operatorType":"EQUALS","value":"CREATED"},
		"aggregations": [
			{"op":"sum",   "field":"$.price", "as":"total"},
			{"op":"avg",   "field":"$.price", "as":"mean"},
			{"op":"stdev", "field":"$.price", "as":"s"}
		]
	}`
	path := fmt.Sprintf("/api/entity/stats/%s/1/query", model)
	resp := doAuth(t, http.MethodPost, path, reqBody)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grouped-stats agg: expected 200, got %d: %s", resp.StatusCode, body)
	}

	buckets := decodeBuckets(t, body)
	if len(buckets) != 1 {
		t.Fatalf("expected 1 bucket, got %d: %s", len(buckets), body)
	}
	b := buckets[0]
	if got, _ := b["count"].(float64); got != 4 {
		t.Errorf("count: got %v, want 4", got)
	}

	aggs, ok := b["aggregations"].(map[string]any)
	if !ok {
		t.Fatalf("missing aggregations map; bucket=%v", b)
	}
	// sum is exact (integer-valued float64 sums).
	if got, _ := aggs["total"].(float64); got != 100 {
		t.Errorf("sum total: got %v, want 100", got)
	}
	// avg is exact for this corpus (100/4 = 25 — bit-exact in float64).
	if got, _ := aggs["mean"].(float64); got != 25 {
		t.Errorf("avg mean: got %v, want 25", got)
	}
	// stdev: sample stdev of {10,20,30,40} = sqrt(500/3). Allow 1e-9 relative
	// tolerance (matches the parity-suite ceiling for Welford ↔ STDDEV_SAMP).
	wantStdev := math.Sqrt(500.0 / 3.0)
	gotStdev, _ := aggs["s"].(float64)
	if math.Abs(gotStdev-wantStdev)/wantStdev > 1e-9 {
		t.Errorf("stdev s: got %.17g, want %.17g (rel diff %.3e)",
			gotStdev, wantStdev, math.Abs(gotStdev-wantStdev)/wantStdev)
	}
}

// TestGroupedStats_UnknownModel_404 asserts that a grouped-stats query for a
// model that was never registered returns 404 MODEL_NOT_FOUND.
func TestGroupedStats_UnknownModel_404(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	model := "never-registered-" + uuid.NewString()
	path := fmt.Sprintf("/api/entity/stats/%s/1/query", model)
	resp := doAuth(t, http.MethodPost, path, `{"groupBy":["state"]}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	commontest.ExpectErrorCode(t, resp, "MODEL_NOT_FOUND")
}

// TestGroupedStats_E2E_ValidationError verifies the validation-error wire
// path: empty groupBy returns 400 with properties.errorCode = MISSING_GROUP_BY
// in the RFC 9457 problem+json shape (per common.WriteError).
func TestGroupedStats_E2E_ValidationError(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}

	const model = "e2e-grouped-stats-valid"
	setupStatsModel(t, model)

	reqBody := `{"groupBy": []}`
	path := fmt.Sprintf("/api/entity/stats/%s/1/query", model)
	resp := doAuth(t, http.MethodPost, path, reqBody)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", resp.StatusCode, body)
	}

	var pd struct {
		Status     int            `json:"status"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(body), &pd); err != nil {
		t.Fatalf("decode problem detail: %v\nbody: %s", err, body)
	}
	if pd.Status != http.StatusBadRequest {
		t.Errorf("ProblemDetail.status: got %d, want 400", pd.Status)
	}
	if code, _ := pd.Properties["errorCode"].(string); code != "MISSING_GROUP_BY" {
		t.Errorf("properties.errorCode: got %q, want MISSING_GROUP_BY; body=%s", code, body)
	}
}

// --- Typed group keys and the path table ---

// typedStatsSamples are the sample documents of the typed-keys model, imported
// one after the other so that each field declares all their types:
//
//	$.k     INTEGER and STRING
//	$.n     numbers, among them a 30-digit integer
//	$.at    ZONED_DATE_TIME
//	$.s     STRING only
//	$.nul   NULL only
//	$.obj   an object only (one STRING child)
//	$.arr   an array only
var typedStatsSamples = []string{
	`{"k":5,"n":5,"at":"2024-06-01T10:00:00Z","s":"x","nul":null,"obj":{"c":"x"},"arr":[1]}`,
	`{"k":"5","n":5.5,"at":"2024-06-01T10:00:00Z","s":"x","nul":null,"obj":{"c":"x"},"arr":[1]}`,
	`{"k":5,"n":123456789012345678901234567890,"at":"2024-06-01T10:00:00Z","s":"x","nul":null,"obj":{"c":"x"},"arr":[1]}`,
}

// setupTypedStatsModel imports typedStatsSamples as the model's samples, locks
// it and imports statsWorkflowJSON.
func setupTypedStatsModel(t *testing.T, entityName string) {
	t.Helper()
	for _, sample := range typedStatsSamples {
		resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/model/import/JSON/SAMPLE_DATA/%s/1", entityName), sample)
		if body := readBody(t, resp); resp.StatusCode != http.StatusOK {
			t.Fatalf("import sample %s: %d %s", sample, resp.StatusCode, body)
		}
	}
	lockModelE2E(t, entityName, 1)
	if status, body := importWorkflowE2E(t, entityName, 1, statsWorkflowJSON); status != http.StatusOK {
		t.Fatalf("import workflow: %d %s", status, body)
	}
}

// typedBucket is a grouped-stats bucket decoded with every number kept as its
// JSON text.
type typedBucket struct {
	GroupKey []struct {
		Path  string `json:"path"`
		Value any    `json:"value"`
	} `json:"groupKey"`
	Count int64 `json:"count"`
}

// typedStats posts body to the model's grouped-stats endpoint and decodes the
// 200 answer keeping numbers as json.Number. It returns the raw body too.
func typedStats(t *testing.T, model, body string) ([]typedBucket, string) {
	t.Helper()
	resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/entity/stats/%s/1/query", model), body)
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grouped stats %s: %d %s", body, resp.StatusCode, raw)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var buckets []typedBucket
	if err := dec.Decode(&buckets); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return buckets, raw
}

// TestGroupedStats_E2E_TypedKeys: the number 5 and the text "5" are two
// groups, answered as a JSON number and a JSON string; 5 and 5.0 are one.
func TestGroupedStats_E2E_TypedKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-grouped-stats-typed-keys"
	setupTypedStatsModel(t, model)
	for _, doc := range []string{`{"k":5}`, `{"k":5.0}`, `{"k":"5"}`} {
		createEntityE2E(t, model, 1, doc)
	}

	buckets, raw := typedStats(t, model, `{"groupBy":["$.k"]}`)
	if len(buckets) != 2 {
		t.Fatalf("got %d buckets, want 2: %s", len(buckets), raw)
	}
	if v := buckets[0].GroupKey[0].Value; v != json.Number("5") || buckets[0].Count != 2 {
		t.Errorf("first bucket %#v count %d, want the number 5 count 2: %s", v, buckets[0].Count, raw)
	}
	if v := buckets[1].GroupKey[0].Value; v != "5" || buckets[1].Count != 1 {
		t.Errorf("second bucket %#v count %d, want the text \"5\" count 1: %s", v, buckets[1].Count, raw)
	}
	for _, s := range []string{`{"path":"$.k","value":5}`, `{"path":"$.k","value":"5"}`} {
		if !strings.Contains(raw, s) {
			t.Errorf("response %s does not hold %s", raw, s)
		}
	}
}

// TestGroupedStats_E2E_KeyRoundTrip: EQUALS with a returned key, on the
// group-by path, finds the entities its group counted: numbers grouped by
// value, a 30-digit number, and a ZONED_DATE_TIME stored at two offsets of
// one instant.
func TestGroupedStats_E2E_KeyRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-grouped-stats-key-round-trip"
	setupTypedStatsModel(t, model)
	for _, doc := range []string{
		`{"n":5,"at":"2024-06-01T10:00:00Z"}`,
		`{"n":5.0,"at":"2024-06-01T12:00:00+02:00"}`,
		`{"n":5e0,"at":"2024-06-01T09:00:00Z"}`,
		`{"n":123456789012345678901234567890,"at":"2024-06-01T09:00:00Z"}`,
		`{"n":123456789012345678901234567891,"at":"2024-06-01T10:00:00Z"}`,
	} {
		createEntityE2E(t, model, 1, doc)
	}

	for _, tc := range []struct {
		path string
		want map[string]int64 // key as JSON text -> count
	}{
		{"$.n", map[string]int64{"5": 3, "123456789012345678901234567890": 1, "123456789012345678901234567891": 1}},
		{"$.at", map[string]int64{`"2024-06-01T10:00:00Z"`: 3, `"2024-06-01T09:00:00Z"`: 2}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			buckets, raw := typedStats(t, model, fmt.Sprintf(`{"groupBy":[%q]}`, tc.path))
			if len(buckets) != len(tc.want) {
				t.Fatalf("got %d buckets, want %d: %s", len(buckets), len(tc.want), raw)
			}
			for _, b := range buckets {
				key, err := json.Marshal(b.GroupKey[0].Value)
				if err != nil {
					t.Fatalf("marshal key %#v: %v", b.GroupKey[0].Value, err)
				}
				if want, ok := tc.want[string(key)]; !ok || b.Count != want {
					t.Errorf("group %s count %d, want one of %v: %s", key, b.Count, tc.want, raw)
				}
				cond := fmt.Sprintf(`{"type":"simple","jsonPath":%q,"operatorType":"EQUALS","value":%s}`, tc.path, key)
				status, found := directSearch(t, model, 1, cond)
				if status != http.StatusOK {
					t.Fatalf("search %s: status %d", cond, status)
				}
				if int64(len(found)) != b.Count {
					t.Errorf("EQUALS %s finds %d entities, its group counted %d", key, len(found), b.Count)
				}
			}
		})
	}
}

// statsPathRefused posts body to a fresh typed-keys model and asserts a 400
// with code.
func statsPathRefused(t *testing.T, model, body, code string) {
	t.Helper()
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	setupTypedStatsModel(t, model)
	createEntityE2E(t, model, 1, `{"k":5,"s":"x"}`)
	resp := doAuth(t, http.MethodPost, fmt.Sprintf("/api/entity/stats/%s/1/query", model), body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", resp.StatusCode, readBody(t, resp))
	}
	commontest.ExpectErrorCode(t, resp, code)
}

// TestGroupedStats_GroupByObjectPath_Returns400: a path the model declares
// only as an object has no value to group by.
func TestGroupedStats_GroupByObjectPath_Returns400(t *testing.T) {
	statsPathRefused(t, "e2e-grouped-stats-groupby-object", `{"groupBy":["$.obj"]}`, "INVALID_GROUP_BY_PATH")
}

// TestGroupedStats_GroupByArrayPath_Returns400: nor has one the model declares
// only as an array.
func TestGroupedStats_GroupByArrayPath_Returns400(t *testing.T) {
	statsPathRefused(t, "e2e-grouped-stats-groupby-array", `{"groupBy":["$.arr"]}`, "INVALID_GROUP_BY_PATH")
}

// TestGroupedStats_GroupByNullOnlyPath_Returns400: nor has one that holds only
// null.
func TestGroupedStats_GroupByNullOnlyPath_Returns400(t *testing.T) {
	statsPathRefused(t, "e2e-grouped-stats-groupby-null", `{"groupBy":["$.nul"]}`, "INVALID_GROUP_BY_PATH")
}

// TestGroupedStats_AggregationObjectField_Returns400: an aggregation field the
// model declares only as an object holds no number.
func TestGroupedStats_AggregationObjectField_Returns400(t *testing.T) {
	statsPathRefused(t, "e2e-grouped-stats-agg-object",
		`{"groupBy":["state"],"aggregations":[{"op":"sum","field":"$.obj"}]}`, "INVALID_AGGREGATION_FIELD")
}

// TestGroupedStats_AggregationArrayField_Returns400: nor does one the model
// declares only as an array, though the array holds numbers.
func TestGroupedStats_AggregationArrayField_Returns400(t *testing.T) {
	statsPathRefused(t, "e2e-grouped-stats-agg-array",
		`{"groupBy":["state"],"aggregations":[{"op":"sum","field":"$.arr"}]}`, "INVALID_AGGREGATION_FIELD")
}

// TestGroupedStats_AggregationNullOnlyField_Returns400: nor does one that
// holds only null.
func TestGroupedStats_AggregationNullOnlyField_Returns400(t *testing.T) {
	statsPathRefused(t, "e2e-grouped-stats-agg-null",
		`{"groupBy":["state"],"aggregations":[{"op":"avg","field":"$.nul"}]}`, "INVALID_AGGREGATION_FIELD")
}

// TestGroupedStats_AggregationNonNumericField_Returns400: nor does one that
// declares no numeric type.
func TestGroupedStats_AggregationNonNumericField_Returns400(t *testing.T) {
	statsPathRefused(t, "e2e-grouped-stats-agg-text",
		`{"groupBy":["state"],"aggregations":[{"op":"sum","field":"$.s"}]}`, "INVALID_AGGREGATION_FIELD")
}

// TestGroupedStats_AggregationMixedField_Accepted: a field that declares a
// numeric type and others aggregates its stored numbers only, and a groupBy on
// a path without a numeric type is accepted.
func TestGroupedStats_AggregationMixedField_Accepted(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-grouped-stats-agg-mixed"
	setupTypedStatsModel(t, model)
	for _, doc := range []string{`{"k":5,"s":"x"}`, `{"k":7,"s":"x"}`, `{"k":"9","s":"x"}`} {
		createEntityE2E(t, model, 1, doc)
	}
	_, raw := typedStats(t, model, `{"groupBy":["$.s"],"aggregations":[{"op":"sum","field":"$.k"}]}`)
	if !strings.Contains(raw, `"count":3`) || !strings.Contains(raw, `"sum_k":12`) {
		t.Errorf("response %s, want one group of 3 whose sum_k is 12", raw)
	}
}
