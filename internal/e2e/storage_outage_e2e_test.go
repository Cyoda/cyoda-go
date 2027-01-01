package e2e_test

// storage_outage_e2e_test.go — PostgreSQL gone, and PostgreSQL out of disk.
//
// A server that cannot be reached comes back by itself: every operation
// answers the retryable 503 STORAGE_UNAVAILABLE. A full disk stays full until
// an operator acts: the answer is a 500 with a ticket, and the log names the
// cause.
//
// Isolation: the first test cuts only its own stack's proxy; the second runs
// on a database of its own.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestE2E_DatabaseUnreachable_503(t *testing.T) {
	h := newTornHarness(t)
	model := storageCeilingModel(t, "unreachable")
	h.setupModelSampleWithWorkflow(t, model, storageCeilingSample, secondaryWorkflow)
	entityID, status, body := h.CreateEntity(t, model, 1, storageCeilingSample)
	if status != http.StatusOK {
		t.Fatalf("create entity: %d %s", status, body)
	}

	restore := h.proxy.refuse(t)
	defer restore() // the harness's own cleanup needs the database

	// Uses up the torn connection, so every request below has to connect.
	status, body = h.get("/api/entity/" + entityID)(t)
	assertRetryable503(t, status, body)

	for _, tc := range []struct {
		name string
		call tornCall
	}{
		{"create", h.post("/api/entity/JSON/"+model+"/1", storageCeilingSample)},
		{"read", h.get("/api/entity/" + entityID)},
		{"async search status", h.get("/api/search/async/" + healJobID + "/status")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := tc.call(t)
			assertRetryable503(t, status, body)
		})
	}
}

func TestE2E_DiskFull_500(t *testing.T) {
	h, s := newSchedulerHarness(t, nil)
	model := storageCeilingModel(t, "diskfull")
	h.setupModelSampleWithWorkflow(t, model, storageCeilingSample, secondaryWorkflow)
	refuseEntityWrites(t, s.pool)

	_, status, body := h.CreateEntity(t, model, 1, storageCeilingSample)
	assertTicketed500(t, status, body, "53100", "device")
}

// refuseEntityWrites makes PostgreSQL answer every entity write with 53100
// disk_full, on a database the caller owns.
func refuseEntityWrites(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		CREATE FUNCTION e2e_disk_full() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'could not extend file: No space left on device' USING ERRCODE = 'disk_full'; END $$;
		CREATE TRIGGER e2e_disk_full BEFORE INSERT OR UPDATE ON entities
		  FOR EACH ROW EXECUTE FUNCTION e2e_disk_full();`); err != nil {
		t.Fatalf("install the disk-full trigger: %v", err)
	}
}

// assertTicketed500 asserts the opaque 500: a ticket, not retryable, and none
// of leaks (lower case) in the body.
func assertTicketed500(t *testing.T, status int, body string, leaks ...string) {
	t.Helper()
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body: %s", status, body)
	}
	var pd struct {
		Ticket string         `json:"ticket"`
		Props  map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(body), &pd); err != nil {
		t.Fatalf("problem detail is not JSON: %v; body: %s", err, body)
	}
	if code, _ := pd.Props["errorCode"].(string); code != "SERVER_ERROR" {
		t.Errorf("errorCode = %q, want SERVER_ERROR; body: %s", code, body)
	}
	if pd.Ticket == "" {
		t.Errorf("no ticket to find the log line with; body: %s", body)
	}
	if retryable, _ := pd.Props["retryable"].(bool); retryable {
		t.Errorf("advertised as retryable; body: %s", body)
	}
	for _, leak := range append(leaks, "sqlstate") {
		if strings.Contains(strings.ToLower(body), leak) {
			t.Errorf("response leaked storage internals (%q): %s", leak, body)
		}
	}
}
