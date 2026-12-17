package parity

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

	"github.com/google/uuid"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// search_boundary.go holds the searches whose operand or stored value sits at
// the edge of what a SQL backend can represent: numbers beyond binary64 or
// beyond a decimal column, numbers that binary64 rounds, dates a fraction of a
// millisecond apart, operands whose type the field does not declare, fields
// that hold several types, an empty suffix, and grouped statistics over values
// of mixed kinds. The kernel
// (cyoda-go-spi EvalLeaf) defines every answer, and every backend must return
// the rows the kernel selects: a pushed SQL predicate may select more rows
// than the kernel, never fewer.
//
// Each scenario imports every document it stores as a model sample before the
// lock, so each field is declared with the types of the values stored in it.
// A document holds only the fields of its own check, so a document of another
// check is absent from the field and never matches a comparison. The expected
// rows are written by hand from the kernel's rules.

// boundaryDoc is one stored document and the label a check refers to it by.
type boundaryDoc struct {
	label string
	doc   string
}

// setupBoundaryEntities imports every document as a sample, locks the model,
// imports workflowJSON and creates one entity per document. It returns the
// entity ids by label.
func setupBoundaryEntities(t *testing.T, c *client.Client, modelName, workflowJSON string, docs []boundaryDoc) map[string]string {
	t.Helper()
	const modelVersion = 1
	for _, d := range docs {
		if err := c.ImportModel(t, modelName, modelVersion, d.doc); err != nil {
			t.Fatalf("ImportModel %s: %v", d.doc, err)
		}
	}
	if err := c.LockModel(t, modelName, modelVersion); err != nil {
		t.Fatalf("LockModel: %v", err)
	}
	if err := c.ImportWorkflow(t, modelName, modelVersion, workflowJSON); err != nil {
		t.Fatalf("ImportWorkflow: %v", err)
	}
	ids := make(map[string]string, len(docs))
	for _, d := range docs {
		id, err := c.CreateEntity(t, modelName, modelVersion, d.doc)
		if err != nil {
			t.Fatalf("CreateEntity %s: %v", d.doc, err)
		}
		ids[d.label] = id.String()
	}
	return ids
}

// simpleCondition is a simple condition whose operand is the JSON text value,
// written as is, so a number keeps every digit it is written with.
func simpleCondition(path, op, value string) string {
	return fmt.Sprintf(`{"type":"simple","jsonPath":%q,"operatorType":%q,"value":%s}`, path, op, value)
}

// assertBoundarySearch runs condition as a direct search and as an async
// search, and asserts that each answers with exactly the entities of the given
// labels: an async job is held to the same typed rules as a direct search.
func assertBoundarySearch(t *testing.T, c *client.Client, modelName string, ids map[string]string, condition string, wantLabels ...string) {
	t.Helper()
	label := abbreviateCondition(condition)
	want := make([]string, len(wantLabels))
	for i, l := range wantLabels {
		id, ok := ids[l]
		if !ok {
			t.Fatalf("no document labelled %q", l)
		}
		want[i] = id
	}
	sort.Strings(want)
	check := func(door string, got []string) {
		t.Helper()
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s search %s: got documents %v, want %v", door, label, labelsOf(ids, got), wantLabels)
		}
	}

	status, body, err := c.SyncSearchRaw(t, modelName, 1, condition)
	if err != nil {
		t.Fatalf("search %s: %v", label, err)
	}
	if status != http.StatusOK {
		t.Errorf("direct search %s: status %d, want 200; body: %s", label, status, body)
	} else {
		check("direct", resultIDs(t, body))
	}

	if got, ok := asyncSearchIDs(t, c, modelName, condition); ok {
		check("async", got)
	}
}

// asyncSearchIDs submits condition as an async search, waits for the job to
// end, and returns the entity ids of its results. A job that is refused at
// submission or does not end SUCCESSFUL fails the check and reports false.
// The documents are not decoded: a number beyond binary64 is not a Go
// float64.
func asyncSearchIDs(t *testing.T, c *client.Client, modelName, condition string) ([]string, bool) {
	t.Helper()
	label := abbreviateCondition(condition)
	status, body, err := c.SubmitAsyncSearchRaw(t, modelName, 1, condition)
	if err != nil {
		t.Fatalf("async search %s: %v", label, err)
	}
	if status != http.StatusOK {
		t.Errorf("async search %s: submit status %d, want 200; body: %s", label, status, body)
		return nil, false
	}
	var jobID string
	if err := json.Unmarshal(body, &jobID); err != nil {
		t.Fatalf("async search %s: decode job id: %v; body: %s", label, err, body)
	}
	deadline := time.Now().Add(30 * time.Second) // realtime: test poll deadline
	for {
		st, err := c.GetAsyncSearchStatusBody(t, jobID)
		if err != nil {
			t.Fatalf("async search %s: status: %v", label, err)
		}
		if st.SearchJobStatus == "SUCCESSFUL" {
			break
		}
		if st.SearchJobStatus != "RUNNING" {
			reason := ""
			if st.FailureReason != nil {
				reason = *st.FailureReason
			}
			t.Errorf("async search %s: job ended %s (%s), want SUCCESSFUL", label, st.SearchJobStatus, reason)
			return nil, false
		}
		if time.Now().After(deadline) { // realtime: test poll deadline
			t.Fatalf("async search %s: job %s still RUNNING after 30s", label, jobID)
		}
		time.Sleep(20 * time.Millisecond)
	}
	status, raw, err := c.DoRaw(t, http.MethodGet, "/api/search/async/"+jobID+"?pageSize=1000", "")
	if err != nil {
		t.Fatalf("async search %s: results: %v", label, err)
	}
	if status != http.StatusOK {
		t.Fatalf("async search %s: results status %d; body: %s", label, status, raw)
	}
	var page struct {
		Content []struct {
			Meta struct {
				ID string `json:"id"`
			} `json:"meta"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("async search %s: decode results: %v", label, err)
	}
	ids := make([]string, len(page.Content))
	for i, r := range page.Content {
		ids[i] = r.Meta.ID
	}
	return ids, true
}

// resultIDs reads the entity ids of an NDJSON search answer. The documents are
// not decoded: a number beyond binary64 is not a Go float64.
func resultIDs(t *testing.T, body []byte) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r struct {
			Meta struct {
				ID string `json:"id"`
			} `json:"meta"`
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode search answer line: %v; line: %s", err, abbreviateCondition(line))
		}
		out = append(out, r.Meta.ID)
	}
	return out
}

// labelsOf names the documents of the given entity ids, for a failure message.
func labelsOf(ids map[string]string, got []string) []string {
	byID := make(map[string]string, len(ids))
	for l, id := range ids {
		byID[id] = l
	}
	names := make([]string, len(got))
	for i, id := range got {
		names[i] = byID[id]
	}
	return names
}

// abbreviateCondition shortens a condition with a very long operand for a
// failure message.
func abbreviateCondition(condition string) string {
	if len(condition) <= 200 {
		return condition
	}
	return condition[:120] + "…" + condition[len(condition)-60:]
}

// RunSearchNumberBeyondFloat64: an operand above the binary64 range and a
// stored value above it compare as the numbers they are written as.
func RunSearchNumberBeyondFloat64(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-beyond-float64"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"below-5", `{"below":5}`},
		{"below-1e308", `{"below":1e308}`},
		{"above-1e400", `{"above":1e400}`},
		{"above-5", `{"above":5}`},
	})
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.below", "LESS_THAN", "1e400"), "below-5", "below-1e308")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.above", "GREATER_THAN", "100"), "above-1e400")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.above", "EQUALS", "1e400"), "above-1e400")
}

// RunSearchNumberBelowFloat64: a stored subnormal and a stored value below the
// smallest binary64 compare as the numbers they are written as, not as the 0
// a binary64 reading of the second gives.
func RunSearchNumberBelowFloat64(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-below-float64"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"zero", `{"tiny":0}`},
		{"subnormal", `{"tiny":1e-320}`},
		{"underflow", `{"tiny":1e-400}`},
		{"negative-underflow", `{"tiny":-1e-400}`},
		{"five", `{"tiny":5}`},
	})
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.tiny", "EQUALS", "0"), "zero")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.tiny", "GREATER_THAN", "0"), "subnormal", "underflow", "five")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.tiny", "LESS_THAN", "0"), "negative-underflow")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.tiny", "EQUALS", "1e-400"), "underflow")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.tiny", "LESS_THAN", "1e-320"), "zero", "underflow", "negative-underflow")
}

// RunSearchOperandBeyondStorableNumber: an operand that no backend can store —
// a huge exponent, or more fractional digits than a decimal column holds — is
// accepted and answered as the kernel compares it.
func RunSearchOperandBeyondStorableNumber(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-beyond-storable"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"0", `{"n":0}`},
		{"5", `{"n":5}`},
	})
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.n", "LESS_THAN", "1e2000000000"), "0", "5")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.n", "GREATER_THAN", "1e-20000"), "5")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.n", "GREATER_THAN", "-5e-16384"), "0", "5")
	// 0e2000000000 is zero, and BETWEEN excludes its bounds.
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.n", "BETWEEN", "[0e2000000000, 10]"), "5")
}

// RunSearchLargeAndLongNumbers: integers beyond 2^53 and decimals with more
// digits than binary64 holds compare exactly, whatever their written form.
func RunSearchLargeAndLongNumbers(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-large-long"
	const bigDecimalMin = "-170141183460469231731.687303715884105728"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		// As binary64 the operand below is 18014398509481988, above this value.
		{"long", `{"long":18014398509481987}`},
		// A LONG written with a fraction.
		{"fraction", `{"fraction":9007199254740993.0}`},
		{"twenty", `{"twenty":167296.634425856245799}`},
		// The smallest BIG_DECIMAL: the unscaled value is -2^127.
		{"bigmin", `{"bigmin":` + bigDecimalMin + `}`},
	})
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.long", "GREATER_THAN", "18014398509481986.5"), "long")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.fraction", "EQUALS", "9007199254740993"), "fraction")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.twenty", "EQUALS", "167296.634425856245799"), "twenty")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.bigmin", "EQUALS", bigDecimalMin), "bigmin")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.bigmin", "LESS_THAN", "1e400"), "bigmin")
}

// assertOperandRefused asserts that each condition answers 400
// CONDITION_TYPE_MISMATCH, as a direct search and as an async search's
// submission.
func assertOperandRefused(t *testing.T, c *client.Client, modelName string, conditions ...string) {
	t.Helper()
	for _, cond := range conditions {
		for door, search := range map[string]func(*testing.T, string, int, string) (int, []byte, error){
			"direct": c.SyncSearchRaw,
			"async":  c.SubmitAsyncSearchRaw,
		} {
			status, body, err := search(t, modelName, 1, cond)
			if err != nil {
				t.Fatalf("%s search %s: %v", door, cond, err)
			}
			if status != http.StatusBadRequest || !containsErrorCode(body, "CONDITION_TYPE_MISMATCH") {
				t.Errorf("%s search %s: status %d, want 400 CONDITION_TYPE_MISMATCH; body: %s", door, cond, status, body)
			}
		}
	}
}

// RunSearchQuotedNumberRefused: a quoted number is text and a quoted boolean is
// text, so neither has a type on a number or a boolean field. The unquoted
// operand selects by value.
func RunSearchQuotedNumberRefused(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-quoted-number"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"42", `{"i":42}`},
		{"42.0", `{"i":42.0}`},
		{"100", `{"i":100}`},
		{"true", `{"b":true}`},
		{"false", `{"b":false}`},
	})
	assertOperandRefused(t, c, modelName,
		simpleCondition("$.i", "EQUALS", `"42"`),
		simpleCondition("$.i", "NOT_EQUAL", `"42"`),
		simpleCondition("$.i", "GREATER_THAN", `"42"`),
		simpleCondition("$.i", "BETWEEN", `["9", "101"]`),
		simpleCondition("$.i", "BETWEEN", `[9, "101"]`),
		simpleCondition("$.b", "EQUALS", `"true"`))

	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.i", "EQUALS", `42`), "42", "42.0")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.i", "EQUALS", `42.0`), "42", "42.0")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.i", "GREATER_THAN", `42`), "100")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.i", "BETWEEN", `[9, 101]`), "42", "42.0", "100")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.b", "EQUALS", `true`), "true")
}

// RunSearchQuotedNumberOnMixedField: on a field declared [INTEGER, STRING] a
// number operand sees only the stored numbers and a quoted one only the stored
// text. A negative operator holds for every value of the other type.
func RunSearchQuotedNumberOnMixedField(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-quoted-mixed"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"42", `{"m":42}`},
		{"42.0", `{"m":42.0}`},
		{"text-42", `{"m":"42"}`},
		{"100", `{"m":100}`},
		{"text-100", `{"m":"100"}`},
	})
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.m", "EQUALS", `42`), "42", "42.0")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.m", "EQUALS", `"42"`), "text-42")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.m", "EQUALS", `"42.0"`))
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.m", "GREATER_THAN", `42`), "100")
	// As text, "100" is below "42".
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.m", "LESS_THAN", `"42"`), "text-100")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.m", "NOT_EQUAL", `42`), "text-42", "100", "text-100")
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.m", "NOT_EQUAL", `"42"`), "42", "42.0", "100", "text-100")
}

// RunSearchUnquotedOperandOnTextField: a boolean or a number operand has no
// type on a text field, under a text operator, an ordering and a range alike.
// The quoted operand compares as text, byte by byte:
// "-1" < "0" < "1" < "10" < "3" < "5" < "a".
func RunSearchUnquotedOperandOnTextField(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-unquoted-text"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"true", `{"word":"true"}`},
		{"untrue", `{"word":"untrue"}`},
		{"trueish", `{"word":"trueish"}`},
		{"abc", `{"word":"abc"}`},
		{"a", `{"code":"a"}`},
		{"-1", `{"code":"-1"}`},
		{"10", `{"code":"10"}`},
		{"3", `{"code":"3"}`},
	})
	for _, tc := range []struct {
		path, op, quoted, unquoted string
		want                       []string
	}{
		{"$.word", "EQUALS", `"true"`, `true`, []string{"true"}},
		{"$.word", "CONTAINS", `"true"`, `true`, []string{"true", "untrue", "trueish"}},
		{"$.word", "STARTS_WITH", `"true"`, `true`, []string{"true", "trueish"}},
		{"$.word", "ENDS_WITH", `"true"`, `true`, []string{"true", "untrue"}},
		{"$.code", "GREATER_THAN", `"0"`, `0`, []string{"a", "10", "3"}},
		{"$.code", "LESS_THAN", `"5"`, `5`, []string{"-1", "10", "3"}},
		{"$.code", "BETWEEN", `["1", "5"]`, `[1, 5]`, []string{"10", "3"}},
	} {
		assertBoundarySearch(t, c, modelName, ids, simpleCondition(tc.path, tc.op, tc.quoted), tc.want...)
		assertOperandRefused(t, c, modelName, simpleCondition(tc.path, tc.op, tc.unquoted))
	}
}

// RunSearchCoarseDateOnMeta: creationDate is a date-time with an offset. A
// year, a date and a date-time without an offset are other types, so they are
// refused and never read as the start of a period.
func RunSearchCoarseDateOnMeta(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-coarse-date"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{{"a", `{"n":1}`}, {"b", `{"n":2}`}})

	for _, field := range []string{"creationDate", "lastUpdateTime"} {
		assertOperandRefused(t, c, modelName,
			lifecycleTemporalCond(t, field, "LESS_THAN", "2099"),
			lifecycleTemporalCond(t, field, "LESS_THAN", "2099-01"),
			lifecycleTemporalCond(t, field, "LESS_THAN", "2099-01-01"),
			lifecycleTemporalCond(t, field, "LESS_THAN", "2099-01-01T00:00:00"),
			lifecycleTemporalCond(t, field, "BETWEEN", []string{"2001", "2099"}),
			lifecycleTemporalCond(t, field, "BETWEEN", []string{"2001-01-01T00:00:00Z", "2099"}))
		assertBoundarySearch(t, c, modelName, ids, lifecycleTemporalCond(t, field, "LESS_THAN", "2099-01-01T00:00:00Z"), "a", "b")
		assertBoundarySearch(t, c, modelName, ids, lifecycleTemporalCond(t, field, "BETWEEN", []string{"2001-01-01T00:00:00Z", "2099-01-01T00:00:00+05:30"}), "a", "b")
		assertBoundarySearch(t, c, modelName, ids, lifecycleTemporalCond(t, field, "GREATER_THAN", "2099-01-01T00:00:00Z"))
	}
}

// RunSearchEmptyTransactionId: every saved entity carries the id of its
// transaction, so transactionId is never null. The empty text is not a
// transaction id and is refused as an operand; a well-formed id that names no
// transaction equals none and differs from all.
func RunSearchEmptyTransactionId(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-empty-transaction-id"
	const noTransaction = "00000000-0000-0000-0000-000000000000"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{{"a", `{"n":1}`}, {"b", `{"n":2}`}})

	presence := func(op string) string {
		return fmt.Sprintf(`{"type":"lifecycle","field":"transactionId","operatorType":%q,"value":null}`, op)
	}
	assertBoundarySearch(t, c, modelName, ids, presence("IS_NULL"))
	assertBoundarySearch(t, c, modelName, ids, presence("NOT_NULL"), "a", "b")
	assertBoundarySearch(t, c, modelName, ids, lifecycleTemporalCond(t, "transactionId", "EQUALS", noTransaction))
	assertBoundarySearch(t, c, modelName, ids, lifecycleTemporalCond(t, "transactionId", "NOT_EQUAL", noTransaction), "a", "b")
	assertOperandRefused(t, c, modelName,
		lifecycleTemporalCond(t, "transactionId", "EQUALS", ""),
		lifecycleTemporalCond(t, "transactionId", "NOT_EQUAL", ""))
}

// RunSearchEndsWithEmpty: every text ends with "", and a number is not text.
func RunSearchEndsWithEmpty(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-ends-with-empty"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"abc", `{"s":"abc"}`},
		{"empty", `{"s":""}`},
		{"5", `{"s":5}`},
	})
	assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.s", "ENDS_WITH", `""`), "abc", "empty")
}

// RunSearchLimitOnNumericCondition: a numeric condition with a limit is
// bounded or fails — limit equal to the matches answers every match, one
// below answers 400 SEARCH_RESULT_LIMIT.
func RunSearchLimitOnNumericCondition(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-limit-numeric"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"1", `{"amount":1}`},
		{"2", `{"amount":2}`},
		{"3", `{"amount":3}`},
		{"4", `{"amount":4}`},
		{"5", `{"amount":5}`},
	})
	cond := simpleCondition("$.amount", "GREATER_OR_EQUAL", "3")

	status, body, err := c.SyncSearchRawLimit(t, modelName, 1, cond, 3)
	if err != nil {
		t.Fatalf("search at the limit: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("3 matches, limit 3: status %d, want 200; body: %s", status, body)
	}
	got := resultIDs(t, body)
	sort.Strings(got)
	want := []string{ids["3"], ids["4"], ids["5"]}
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("3 matches, limit 3: got documents %v, want 3, 4, 5", labelsOf(ids, got))
	}

	status, body, err = c.SyncSearchRawLimit(t, modelName, 1, cond, 2)
	if err != nil {
		t.Fatalf("search over the limit: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Errorf("3 matches, limit 2: status %d, want 400; body: %s", status, body)
	}
	if !containsErrorCode(body, "SEARCH_RESULT_LIMIT") {
		t.Errorf("3 matches, limit 2: body lacks SEARCH_RESULT_LIMIT: %s", body)
	}
}

// mixedDateDocs are stored on a field declared [ZONED_DATE_TIME, STRING]: three
// date-times, two of them one instant, and three texts.
var mixedDateDocs = []boundaryDoc{
	{"utc", `{"d":"2024-01-01T00:00:00Z"}`},
	{"offset", `{"d":"2024-01-01T01:00:00+01:00"}`},
	{"next-day", `{"d":"2024-01-02T00:00:00Z"}`},
	{"text-0", `{"d":"0-text"}`},
	{"text-2024", `{"d":"x2024"}`},
	{"text-abc", `{"d":"abc"}`},
}

// RunSearchDateOperandOnMixedField: on a field declared [ZONED_DATE_TIME,
// STRING] an operand written as a date-time is an instant and sees only the
// stored date-times; 01:00+01:00 is before 00:30Z, though not as text. An
// operand written as a month has the format of no declared date type, so it is
// text.
func RunSearchDateOperandOnMixedField(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-date-mixed"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, mixedDateDocs)
	search := func(op, value string, want ...string) {
		t.Helper()
		assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.d", op, value), want...)
	}
	search("LESS_THAN", `"2024-01-01T00:30:00Z"`, "utc", "offset")
	search("GREATER_OR_EQUAL", `"2024-01-01T00:30:00Z"`, "next-day")
	search("BETWEEN_INCLUSIVE", `["2024-01-01T00:00:00Z", "2024-01-02T01:00:00+01:00"]`, "utc", "offset", "next-day")
	search("EQUALS", `"2024-01"`)
	search("LESS_THAN", `"2024-01"`, "text-0")
	assertOperandRefused(t, c, modelName, simpleCondition("$.d", "BETWEEN", `["2024-01-01T00:00:00Z", "zzz"]`))
}

// RunSearchMixedTextAndDates: on a field declared [ZONED_DATE_TIME, STRING] a
// text operand, and every text operator, sees only the stored text. A stored
// date-time is never text: it contains nothing and is above nothing, and it
// matches a negative operator because the positive one is false.
func RunSearchMixedTextAndDates(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-mixed-text-dates"
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, mixedDateDocs)
	for _, tc := range []struct {
		op, value string
		want      []string
	}{
		{"EQUALS", `"abc"`, []string{"text-abc"}},
		{"EQUALS", `"2024-01-01T00:30:00+00:30"`, []string{"utc", "offset"}},
		{"NOT_EQUAL", `"abc"`, []string{"utc", "offset", "next-day", "text-0", "text-2024"}},
		{"CONTAINS", `"2024"`, []string{"text-2024"}},
		{"NOT_CONTAINS", `"2024"`, []string{"utc", "offset", "next-day", "text-0", "text-abc"}},
		{"GREATER_THAN", `"b"`, []string{"text-2024"}},
		// As text every stored date-time is above "1".
		{"GREATER_THAN", `"1"`, []string{"text-2024", "text-abc"}},
		{"GREATER_THAN", `"2024-01-01T00:30:00Z"`, []string{"next-day"}},
	} {
		assertBoundarySearch(t, c, modelName, ids, simpleCondition("$.d", tc.op, tc.value), tc.want...)
	}
}

// RunSearchSubMillisecondDates: dates in entity data compare and sort at full
// precision, a date-time with an offset by its instant. Two spellings of one
// instant are equal, and the entity id breaks their tie.
func RunSearchSubMillisecondDates(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-search-sub-ms-dates"
	// In chronological order; as text "one-plus2" is the greatest z.
	ids := setupBoundaryEntities(t, c, modelName, searchWorkflowJSON, []boundaryDoc{
		{"zero", `{"z":"2024-01-01T00:00:00Z","l":"2024-01-01T00:00:00"}`},
		{"one", `{"z":"2024-01-01T00:00:00.0000001Z","l":"2024-01-01T00:00:00.0000001"}`},
		{"one-plus2", `{"z":"2024-01-01T02:00:00.0000001+02:00","l":"2024-01-01T00:00:00.00000015"}`},
		{"two", `{"z":"2024-01-01T00:00:00.0000002Z","l":"2024-01-01T00:00:00.0000002"}`},
		{"micros", `{"z":"2024-01-01T00:00:00.000001Z","l":"2024-01-01T00:00:00.000001"}`},
	})
	for _, tc := range []struct {
		path, op, value string
		want            []string
	}{
		{"$.z", "EQUALS", `"2024-01-01T00:00:00Z"`, []string{"zero"}},
		{"$.z", "EQUALS", `"2024-01-01T00:00:00.0000001Z"`, []string{"one", "one-plus2"}},
		{"$.z", "NOT_EQUAL", `"2024-01-01T01:00:00.0000001+01:00"`, []string{"zero", "two", "micros"}},
		{"$.z", "GREATER_THAN", `"2024-01-01T00:00:00.0000001Z"`, []string{"two", "micros"}},
		{"$.z", "LESS_OR_EQUAL", `"2024-01-01T00:00:00.0000001Z"`, []string{"zero", "one", "one-plus2"}},
		{"$.z", "BETWEEN", `["2024-01-01T00:00:00Z", "2024-01-01T00:00:00.000001Z"]`, []string{"one", "one-plus2", "two"}},
		{"$.l", "EQUALS", `"2024-01-01T00:00:00.0000001"`, []string{"one"}},
		{"$.l", "GREATER_THAN", `"2024-01-01T00:00:00.0000001"`, []string{"one-plus2", "two", "micros"}},
	} {
		assertBoundarySearch(t, c, modelName, ids, simpleCondition(tc.path, tc.op, tc.value), tc.want...)
	}

	// The two spellings of one instant, in entity id order.
	tie := []string{"one", "one-plus2"}
	sort.Slice(tie, func(i, j int) bool { return ids[tie[i]] < ids[tie[j]] })
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{"z:asc", []string{"zero", tie[0], tie[1], "two", "micros"}},
		{"z:desc", []string{"micros", "two", tie[0], tie[1], "zero"}},
		{"l:asc", []string{"zero", "one", "one-plus2", "two", "micros"}},
		{"l:desc", []string{"micros", "two", "one-plus2", "one", "zero"}},
	} {
		results, err := c.SyncSearchSorted(t, modelName, 1, sortMatchAll, []string{tc.key})
		if err != nil {
			t.Fatalf("sort %s: %v", tc.key, err)
		}
		want := make([]string, len(tc.want))
		for i, l := range tc.want {
			want[i] = ids[l]
		}
		assertSortedIDs(t, tc.key, results, want)
	}
}

// assertBucket asserts one bucket's count and its sum, avg, min and max; a nil
// want is JSON null.
func assertBucket(t *testing.T, buckets []client.GroupedStatsBucket, key []client.GroupKeyEntry, count int64, sum, avg, lo, hi *float64) {
	t.Helper()
	b := findBucketByGroupKey(buckets, key)
	if b == nil {
		t.Errorf("no bucket %+v in %+v", key, buckets)
		return
	}
	if b.Count != count {
		t.Errorf("bucket %+v: count %d, want %d", key, b.Count, count)
	}
	for _, a := range []struct {
		alias string
		want  *float64
	}{{"sum", sum}, {"avg", avg}, {"min", lo}, {"max", hi}} {
		got, present := b.Aggregations[a.alias]
		if !present {
			t.Errorf("bucket %+v: aggregation %q missing", key, a.alias)
			continue
		}
		if a.want == nil {
			if got != nil {
				t.Errorf("bucket %+v: %s = %v, want null", key, a.alias, got)
			}
			continue
		}
		assertAggFloat(t, fmt.Sprintf("%+v %s", key, a.alias), floatFromAgg(got), *a.want, avgTol)
	}
}

func fp(f float64) *float64 { return &f }

// assertKeyOrder asserts that the buckets of a one-dimension request come in
// the order of keys.
func assertKeyOrder(t *testing.T, buckets []client.GroupedStatsBucket, keys ...any) {
	t.Helper()
	if len(buckets) != len(keys) {
		t.Errorf("got %d buckets, want %d in the order %v", len(buckets), len(keys), keys)
		return
	}
	for i, k := range keys {
		if !sameKeyValue(buckets[i].GroupKey[0].Value, k) {
			t.Errorf("bucket %d has key %#v, want %#v; the order is %v", i, buckets[i].GroupKey[0].Value, k, keys)
		}
	}
}

// mustUUID parses an entity id setupBoundaryEntities returned.
func mustUUID(t *testing.T, id string) uuid.UUID {
	t.Helper()
	u, err := uuid.Parse(id)
	if err != nil {
		t.Fatalf("parse entity id %q: %v", id, err)
	}
	return u
}

// fourAggregations asks for sum, avg, min and max of field.
func fourAggregations(field string) []client.AggregationExpr {
	return []client.AggregationExpr{
		{Op: "sum", Field: field, As: "sum"},
		{Op: "avg", Field: field, As: "avg"},
		{Op: "min", Field: field, As: "min"},
		{Op: "max", Field: field, As: "max"},
	}
}

// RunParityGroupedStats_NumericCondition: grouped statistics under a numeric
// condition count every matching entity, including one holding a number
// beyond binary64, and aggregate only the finite numbers.
func RunParityGroupedStats_NumericCondition(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-stats-numeric-condition"
	docs := []boundaryDoc{
		{"5", `{"amount":5}`},
		{"10", `{"amount":10}`},
		{"1e400", `{"amount":1e400}`},
		{"20", `{"amount":20}`},
		{"30", `{"amount":30}`},
	}
	ids := setupBoundaryEntities(t, c, modelName, statsModelAutoWorkflowJSON, docs)
	for _, l := range []string{"20", "30"} {
		if err := c.UpdateEntity(t, mustUUID(t, ids[l]), "ship", `{"amount":`+l+`}`); err != nil {
			t.Fatalf("ship %s: %v", l, err)
		}
	}

	buckets, err := c.QueryGroupedStats(t, modelName, 1, client.GroupedStatsRequest{
		GroupBy:      []string{"state"},
		Condition:    &client.AggregationCond{"type": "simple", "jsonPath": "$.amount", "operatorType": "GREATER_OR_EQUAL", "value": 10},
		Aggregations: fourAggregations("$.amount"),
	})
	if err != nil {
		t.Fatalf("QueryGroupedStats: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("want 2 buckets, got %d: %+v", len(buckets), buckets)
	}
	// CREATED holds 10 and 1e400; 5 does not match. 1e400 is counted, not
	// aggregated.
	assertBucket(t, buckets, []client.GroupKeyEntry{{Path: "state", Value: "CREATED"}}, 2, fp(10), fp(10), fp(10), fp(10))
	assertBucket(t, buckets, []client.GroupKeyEntry{{Path: "state", Value: "SHIPPED"}}, 2, fp(50), fp(25), fp(20), fp(30))
}

// RunParityGroupedStats_MixedValues: a bucket key is the scalar with its type —
// true, false, the number 5, the text "5" — and null for anything else, so 5
// and "5" are two buckets; only finite JSON numbers are aggregated. Buckets
// come by count, then by key: null, false, true, numbers, then text. The same
// holds with a condition on state, which every backend can answer in SQL.
func RunParityGroupedStats_MixedValues(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-stats-mixed-values"
	docs := []boundaryDoc{
		{"true-10", `{"k":true,"v":10}`},
		{"true-40", `{"k":true,"v":40}`},
		{"false-20", `{"k":false,"v":20}`},
		{"5-30", `{"k":5,"v":30}`},
		{"text5-text7", `{"k":"5","v":"7"}`},
		{"null-abc", `{"k":null,"v":"abc"}`},
		{"object-true", `{"k":{"x":1},"v":true}`},
		{"missing-1e400", `{"v":1e400}`},
	}
	ids := setupBoundaryEntities(t, c, modelName, statsModelAutoWorkflowJSON, docs)
	if err := c.UpdateEntity(t, mustUUID(t, ids["true-40"]), "ship", `{"k":true,"v":40}`); err != nil {
		t.Fatalf("ship true-40: %v", err)
	}

	key := func(v any) []client.GroupKeyEntry { return []client.GroupKeyEntry{{Path: "$.k", Value: v}} }

	t.Run("NoCondition", func(t *testing.T) {
		buckets, err := c.QueryGroupedStats(t, modelName, 1, client.GroupedStatsRequest{
			GroupBy:      []string{"$.k"},
			Aggregations: fourAggregations("$.v"),
		})
		if err != nil {
			t.Fatalf("QueryGroupedStats: %v", err)
		}
		if len(buckets) != 5 {
			t.Errorf("want 5 buckets, got %d: %+v", len(buckets), buckets)
		}
		assertBucket(t, buckets, key(true), 2, fp(50), fp(25), fp(10), fp(40))
		assertBucket(t, buckets, key(false), 1, fp(20), fp(20), fp(20), fp(20))
		assertBucket(t, buckets, key(float64(5)), 1, fp(30), fp(30), fp(30), fp(30))
		assertBucket(t, buckets, key("5"), 1, nil, nil, nil, nil)
		assertBucket(t, buckets, key(nil), 3, nil, nil, nil, nil)
		assertKeyOrder(t, buckets, nil, true, false, float64(5), "5")
	})

	t.Run("StateCondition", func(t *testing.T) {
		buckets, err := c.QueryGroupedStats(t, modelName, 1, client.GroupedStatsRequest{
			GroupBy:      []string{"$.k"},
			Condition:    &client.AggregationCond{"type": "lifecycle", "field": "state", "operatorType": "EQUALS", "value": "CREATED"},
			Aggregations: fourAggregations("$.v"),
		})
		if err != nil {
			t.Fatalf("QueryGroupedStats: %v", err)
		}
		if len(buckets) != 5 {
			t.Errorf("want 5 buckets, got %d: %+v", len(buckets), buckets)
		}
		assertBucket(t, buckets, key(true), 1, fp(10), fp(10), fp(10), fp(10))
		assertBucket(t, buckets, key(false), 1, fp(20), fp(20), fp(20), fp(20))
		assertBucket(t, buckets, key(float64(5)), 1, fp(30), fp(30), fp(30), fp(30))
		assertBucket(t, buckets, key("5"), 1, nil, nil, nil, nil)
		assertBucket(t, buckets, key(nil), 3, nil, nil, nil, nil)
		assertKeyOrder(t, buckets, nil, false, true, float64(5), "5")
	})
}

// RunParityGroupedStats_AggregatesAtFloat64Limits: an aggregate is answered
// whenever its value is a finite number, though a sum on the way to it or a
// square inside it is beyond float64 or below its normal numbers; only a
// result beyond float64 fails the request, with a 5xx problem document. A
// stored number is read correctly rounded: one step above float64's limit it
// is left out, one step below it is the largest float64. The same holds at a
// point in time. A condition on a text field, which every backend answers in
// SQL, selects each case.
func RunParityGroupedStats_AggregatesAtFloat64Limits(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)
	const modelName = "parity-stats-float64-limits"
	docs := []boundaryDoc{
		{"large-1", `{"case":"large","x":1e300}`},
		{"large-2", `{"case":"large","x":2e300}`},
		{"small-1", `{"case":"small","x":1e-300}`},
		{"small-2", `{"case":"small","x":2e-300}`},
		{"limit-1", `{"case":"limit","x":1e308}`},
		{"limit-2", `{"case":"limit","x":1e308}`},
		{"cancel-1", `{"case":"cancel","x":1e308}`},
		{"cancel-2", `{"case":"cancel","x":1e308}`},
		{"cancel-3", `{"case":"cancel","x":-1e308}`},
		{"above-limit", `{"case":"above","x":1.79769313486231580794e308}`},
		{"below-limit", `{"case":"below","x":1.79769313486231580793e308}`},
		// 1e-320 is a subnormal float64; 1e-400 is below the smallest one and
		// reads as 0.
		{"subnormal-min-1", `{"case":"subnormal-min","x":1e-320}`},
		{"subnormal-min-2", `{"case":"subnormal-min","x":1}`},
		{"subnormal-min-3", `{"case":"subnormal-min","x":2}`},
		{"subnormal-max-1", `{"case":"subnormal-max","x":1e-320}`},
		{"subnormal-max-2", `{"case":"subnormal-max","x":-1}`},
		{"subnormal-max-3", `{"case":"subnormal-max","x":-2}`},
		{"subnormal-sum-1", `{"case":"subnormal-sum","x":1e-320}`},
		{"subnormal-sum-2", `{"case":"subnormal-sum","x":2e-320}`},
		{"underflow-min-1", `{"case":"underflow-min","x":1e-400}`},
		{"underflow-min-2", `{"case":"underflow-min","x":1}`},
		{"underflow-min-3", `{"case":"underflow-min","x":2}`},
		{"underflow-max-1", `{"case":"underflow-max","x":-1e-400}`},
		{"underflow-max-2", `{"case":"underflow-max","x":-1}`},
		{"underflow-max-3", `{"case":"underflow-max","x":-2}`},
		{"underflow-sum-1", `{"case":"underflow-sum","x":1e-400}`},
		{"underflow-sum-2", `{"case":"underflow-sum","x":1e-320}`},
		{"zero-sign-1", `{"case":"zero-sign","x":-0}`},
		{"zero-sign-2", `{"case":"zero-sign","x":-1e-400}`},
	}
	// Read at run time: a constant expression is computed exactly and rounded
	// once, where the tally adds two float64 values.
	sub1, sub2 := 1e-320, 2e-320
	ids := setupBoundaryEntities(t, c, modelName, statsModelAutoWorkflowJSON, docs)
	var pit time.Time
	for _, id := range ids {
		if ts := LatestChangeTime(t, c, mustUUID(t, id)); ts.After(pit) {
			pit = ts
		}
	}

	// One aggregate per request: a backend answers a request in SQL or
	// streams it as a whole, and stdev alone is streamed on SQLite.
	request := func(name string, at *time.Time, op string) client.GroupedStatsRequest {
		return client.GroupedStatsRequest{
			GroupBy:      []string{"state"},
			Condition:    &client.AggregationCond{"type": "simple", "jsonPath": "$.case", "operatorType": "EQUALS", "value": name},
			Aggregations: []client.AggregationExpr{{Op: op, Field: "$.x", As: op}},
			PointInTime:  at,
		}
	}
	for _, at := range []*time.Time{nil, &pit} {
		label := "now"
		if at != nil {
			label = "at a point in time"
		}
		for _, tc := range []struct {
			name  string
			count int64
			want  map[string]float64
		}{
			{"large", 2, map[string]float64{"sum": 3e300, "avg": 1.5e300, "min": 1e300, "max": 2e300, "stdev": 7.071067811865476e299}},
			{"small", 2, map[string]float64{"sum": 3e-300, "avg": 1.5e-300, "min": 1e-300, "max": 2e-300, "stdev": 7.071067811865475e-301}},
			{"limit", 2, map[string]float64{"avg": 1e308, "min": 1e308, "max": 1e308, "stdev": 0}},
			{"cancel", 3, map[string]float64{"sum": 1e308, "avg": 3.3333333333333335e307, "min": -1e308, "max": 1e308, "stdev": 1.1547005383792515e308}},
			{"below", 1, map[string]float64{"sum": math.MaxFloat64, "avg": math.MaxFloat64, "min": math.MaxFloat64, "max": math.MaxFloat64}},
			{"subnormal-min", 3, map[string]float64{"sum": 3, "min": sub1, "max": 2}},
			{"subnormal-max", 3, map[string]float64{"sum": -3, "min": -2, "max": sub1}},
			{"subnormal-sum", 2, map[string]float64{"sum": sub1 + sub2, "min": sub1, "max": sub2}},
			{"underflow-min", 3, map[string]float64{"sum": 3, "min": 0, "max": 2}},
			{"underflow-max", 3, map[string]float64{"sum": -3, "min": -2, "max": 0}},
			{"underflow-sum", 2, map[string]float64{"sum": sub1, "min": 0, "max": sub1}},
			{"zero-sign", 2, map[string]float64{"sum": 0, "avg": 0, "min": 0, "max": 0}},
		} {
			for op, want := range tc.want {
				buckets, err := c.QueryGroupedStats(t, modelName, 1, request(tc.name, at, op))
				if err != nil {
					t.Errorf("%s %s, %s: %v", op, tc.name, label, err)
					continue
				}
				if len(buckets) != 1 || buckets[0].Count != tc.count {
					t.Errorf("%s %s, %s: want one bucket of %d, got %+v", op, tc.name, label, tc.count, buckets)
					continue
				}
				got := floatFromAgg(buckets[0].Aggregations[op])
				// A relative tolerance, also for values below 1. A zero is
				// answered as 0, whatever the sign of the numbers it comes from.
				if math.IsNaN(got) || math.Abs(got-want) > avgTol*math.Abs(want) || got == 0 && math.Signbit(got) {
					t.Errorf("%s %s, %s: got %v, want %v", op, tc.name, label, buckets[0].Aggregations[op], want)
				}
			}
		}

		// A number above float64's limit is counted, not aggregated.
		for _, op := range []string{"sum", "avg", "min", "max"} {
			buckets, err := c.QueryGroupedStats(t, modelName, 1, request("above", at, op))
			if err != nil {
				t.Errorf("%s above the limit, %s: %v", op, label, err)
				continue
			}
			if len(buckets) != 1 || buckets[0].Count != 1 || buckets[0].Aggregations[op] != nil {
				t.Errorf("%s above the limit, %s: want one bucket of 1 with %s null, got %+v", op, label, op, buckets)
			}
		}

		// 1e308 + 1e308 is beyond float64.
		status, body, err := c.QueryGroupedStatsRaw(t, modelName, 1, request("limit", at, "sum"))
		if err != nil {
			t.Fatalf("sum beyond float64, %s: %v", label, err)
		}
		if status < 500 || !containsErrorCode(body, "SERVER_ERROR") {
			t.Errorf("sum beyond float64, %s: status %d, want 5xx SERVER_ERROR; body: %q", label, status, body)
		}
	}
}
