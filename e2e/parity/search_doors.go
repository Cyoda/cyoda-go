package parity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// search_doors.go runs one condition through both search doors, direct and
// async, and holds them to one answer: an async job is held to the same typed
// rules, the same matches and the same order as a direct search, on every
// backend.

// asyncSearchIDs submits condition as an async search, sorted by sortKeys when
// there are any, waits for the job to end, and returns the entity ids of its
// results in result order. A job that is refused at submission or does not
// end SUCCESSFUL fails the check and reports false. The documents are not
// decoded: a number beyond binary64 is not a Go float64.
func asyncSearchIDs(t *testing.T, c *client.Client, modelName string, modelVersion int, condition string, sortKeys []string) ([]string, bool) {
	t.Helper()
	label := abbreviateCondition(condition)
	path := fmt.Sprintf("/api/search/async/%s/%d", modelName, modelVersion)
	if len(sortKeys) > 0 {
		vals := url.Values{}
		for _, k := range sortKeys {
			vals.Add("sort", k)
		}
		path += "?" + vals.Encode()
	}
	status, body, err := c.DoRaw(t, http.MethodPost, path, condition)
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

// assertSearchBothDoors runs condition as a direct and as an async search and
// asserts that each answers with exactly the entities want, in any order.
func assertSearchBothDoors(t *testing.T, c *client.Client, modelName string, modelVersion int, condition, label string, want []string) {
	t.Helper()
	want = slices.Clone(want)
	sort.Strings(want)
	check := func(door string, got []string) {
		t.Helper()
		got = slices.Clone(got)
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("[%s] %s search: want result set %v, got %v", label, door, want, got)
		}
	}
	status, body, err := c.SyncSearchRaw(t, modelName, modelVersion, condition)
	if err != nil {
		t.Fatalf("[%s] direct search: %v", label, err)
	}
	if status != http.StatusOK {
		t.Errorf("[%s] direct search: status %d, want 200; body: %s", label, status, body)
	} else {
		check("direct", resultIDs(t, body))
	}
	if got, ok := asyncSearchIDs(t, c, modelName, modelVersion, condition, nil); ok {
		check("async", got)
	}
}

// assertSortedBothDoors runs condition sorted by sortKeys as a direct and as
// an async search and asserts that each answers with exactly want, in that
// order.
func assertSortedBothDoors(t *testing.T, c *client.Client, modelName string, modelVersion int, condition string, sortKeys []string, label string, want []string) {
	t.Helper()
	results, err := c.SyncSearchSorted(t, modelName, modelVersion, condition, sortKeys)
	if err != nil {
		t.Fatalf("[%s] direct search: %v", label, err)
	}
	assertSortedIDs(t, label+" (direct)", results, want)
	if got, ok := asyncSearchIDs(t, c, modelName, modelVersion, condition, sortKeys); ok && !slices.Equal(got, want) {
		t.Errorf("[%s] async search: want %v in that order, got %v", label, want, got)
	}
}

// assertRefusedBothDoors asserts that condition answers 400 with code, as a
// direct search and as an async search's submission.
func assertRefusedBothDoors(t *testing.T, c *client.Client, modelName string, modelVersion int, condition, code string) {
	t.Helper()
	for _, door := range []struct {
		name   string
		search func(*testing.T, string, int, string) (int, []byte, error)
	}{{"direct", c.SyncSearchRaw}, {"async", c.SubmitAsyncSearchRaw}} {
		status, body, err := door.search(t, modelName, modelVersion, condition)
		if err != nil {
			t.Fatalf("%s search %s: %v", door.name, condition, err)
		}
		if status != http.StatusBadRequest || !containsErrorCode(body, code) {
			t.Errorf("%s search %s: status %d, want 400 %s; body: %s", door.name, condition, status, code, body)
		}
	}
}
