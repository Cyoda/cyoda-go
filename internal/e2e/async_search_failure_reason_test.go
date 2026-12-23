package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestE2E_AsyncSearch_Successful_HasNoFailureReason is the other half of the
// failureReason contract on getAsyncSearchStatus: the member is present only
// when the status is FAILED (TestE2E_AsyncSearch_CeilingExceeded_ServesSanitizedFailureReason
// and TestE2E_AsyncSearch_AttemptCap_Fails cover that side), and a job that
// finished SUCCESSFUL carries none.
func TestE2E_AsyncSearch_Successful_HasNoFailureReason(t *testing.T) {
	const model = "e2e-async-search-no-failure-reason"
	setupSearchModel(t, model)
	createEntityE2E(t, model, 1, `{"name":"Alice","amount":100,"status":"active"}`)

	jobID := submitAsyncSearch(t, model, 1, `{"type":"group","operator":"AND","conditions":[]}`)
	if st := waitForAsyncSearch(t, jobID, 10*time.Second); st != "SUCCESSFUL" {
		t.Fatalf("status = %q, want SUCCESSFUL", st)
	}

	resp := doAuth(t, http.MethodGet, fmt.Sprintf("/api/search/async/%s/status", jobID), "")
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("getAsyncSearchStatus: %d %s", resp.StatusCode, body)
	}
	var status map[string]any
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatalf("status body is not JSON: %v; body: %s", err, body)
	}
	if reason, ok := status["failureReason"]; ok {
		t.Errorf("SUCCESSFUL status carries failureReason %v; want it absent. body: %s", reason, body)
	}
}

// TestE2E_AsyncSearch_RunRefusesCondition_FailsWithTheRefusal: a job is held
// to the schema of the node that runs it, which need not be the node that
// validated it at submit. The job here is one another node recorded (a row
// written straight into the store, orphaned so this node's reaper claims and
// runs it) with a condition this model's schema refuses: a text operand on the
// number field amount. The run refuses it after its one refresh, and the job
// FAILS with the refusal a direct search of the same condition gets, code and
// detail alike. It is never SUCCESSFUL with no rows.
func TestE2E_AsyncSearch_RunRefusesCondition_FailsWithTheRefusal(t *testing.T) {
	h := newCallbackHarnessConfigured(t, reaperFastCadence)

	const model = "async-run-refuses-e2e"
	h.setupModelSampleWithWorkflow(t, model, `{"name":"Alice","amount":1,"status":"new"}`, secondaryWorkflow)
	if _, status, body := h.CreateEntity(t, model, 1, `{"name":"Bob","amount":10,"status":"new"}`); status != http.StatusOK {
		t.Fatalf("seed: %d %s", status, body)
	}

	const refused = `{"type":"simple","jsonPath":"$.amount","operatorType":"GREATER_THAN","value":"5"}`
	resp := h.DoAuth(t, http.MethodPost, fmt.Sprintf("/api/search/direct/%s/1", model), refused, "")
	body := h.readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest || problemErrorCode(body) != "CONDITION_TYPE_MISMATCH" {
		t.Fatalf("direct search: %d %s, want 400 CONDITION_TYPE_MISMATCH", resp.StatusCode, body)
	}
	want := problemDetail(t, body)

	doAuth := func(method, path, body string) *http.Response { return h.DoAuth(t, method, path, body, "") }
	jobID := insertRunningJobRow(t, model, refused, 0, consistentInstant(t, doAuth, model))
	backdateJobLiveness(t, jobID, time.Hour)

	if status := h.waitForAsyncTerminal(t, jobID, 15*time.Second); status != "FAILED" {
		t.Fatalf("status = %s, want FAILED: the run's schema refuses the condition", status)
	}
	if reason, present := h.asyncJobFailureReason(t, jobID); !present || reason != want {
		t.Errorf("failureReason = %q (present %v), want the direct search's refusal %q", reason, present, want)
	}
}
