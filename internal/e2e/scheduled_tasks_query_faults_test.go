package e2e_test

// The 500 and 503 cells of GET /scheduled-tasks, injected for real on
// PostgreSQL. The 500 is a failure no retry clears: the table is missing, in a
// database of the test's own. The 503 is torn_connection_e2e_test.go's harness.

import (
	"context"
	"net/http"
	"testing"
)

func TestScheduledTasks_StorageFailure_500(t *testing.T) {
	h, s := newSchedulerHarness(t, nil)
	if _, err := s.pool.Exec(context.Background(), `ALTER TABLE scheduled_tasks RENAME TO scheduled_tasks_gone`); err != nil {
		t.Fatalf("rename the table: %v", err)
	}
	resp := h.DoAuth(t, http.MethodGet, "/api/scheduled-tasks", "", "")
	assertTicketed500(t, resp.StatusCode, h.readBody(t, resp), "scheduled_tasks", "42p01")
}

func TestScheduledTasks_TornConnection_503(t *testing.T) {
	h := newTornHarness(t)
	list := h.get("/api/scheduled-tasks")
	probeTorn(t, h, list, list) // asserts 503 STORAGE_UNAVAILABLE, retryable, no leak
}
