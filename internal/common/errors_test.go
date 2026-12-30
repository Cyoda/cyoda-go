package common_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
)

func TestOperationalError(t *testing.T) {
	err := common.Operational(http.StatusNotFound, "ENTITY_NOT_FOUND", "entity not found")
	if err.Level != common.LevelOperational {
		t.Errorf("expected OPERATIONAL, got %v", err.Level)
	}
	if err.Status != 404 {
		t.Errorf("expected 404, got %d", err.Status)
	}
}

func TestInternalError(t *testing.T) {
	cause := errors.New("db connection failed")
	err := common.Internal("store error", cause)
	if err.Level != common.LevelInternal {
		t.Errorf("expected INTERNAL, got %v", err.Level)
	}
	if err.Status != 500 {
		t.Errorf("expected 500, got %d", err.Status)
	}
	if err.Err != cause {
		t.Error("expected wrapped cause")
	}
	if err.Detail == "" {
		t.Error("expected detail from cause error")
	}
}

func TestInternal_AutoRoutesErrConflict(t *testing.T) {
	// Internal() must detect spi.ErrConflict anywhere in the error chain and
	// return a 409 Conflict with retryable=true — not a 500. The postgres
	// plugin's classifyError wraps 40001/40P01 in spi.ErrConflict; every
	// common.Internal call site in the handler relies on this auto-routing
	// rather than checking errors.Is itself.
	t.Run("direct sentinel", func(t *testing.T) {
		err := common.Internal("save failed", spi.ErrConflict)
		if err.Status != http.StatusConflict {
			t.Errorf("status = %d, want 409", err.Status)
		}
		if !err.Retryable {
			t.Error("expected retryable=true")
		}
		if err.Level != common.LevelOperational {
			t.Errorf("level = %v, want Operational", err.Level)
		}
	})

	t.Run("wrapped sentinel", func(t *testing.T) {
		wrapped := fmt.Errorf("failed to insert entity: %w: some pg detail", spi.ErrConflict)
		err := common.Internal("save failed", wrapped)
		if err.Status != http.StatusConflict {
			t.Errorf("status = %d, want 409", err.Status)
		}
		if !err.Retryable {
			t.Error("expected retryable=true")
		}
	})

	t.Run("non-conflict error stays 500", func(t *testing.T) {
		err := common.Internal("save failed", errors.New("plain db error"))
		if err.Status != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", err.Status)
		}
		if err.Retryable {
			t.Error("plain errors must not be retryable")
		}
	})
}

func TestFatalError(t *testing.T) {
	err := common.Fatal("data corruption", errors.New("bad state"))
	if err.Level != common.LevelFatal {
		t.Errorf("expected FATAL, got %v", err.Level)
	}
}

func TestWriteErrorSanitizedInternal(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	appErr := common.Internal("something broke", errors.New("secret details"))

	common.WriteError(w, r, appErr)

	if w.Code != 500 {
		t.Errorf("expected 500, got %d", w.Code)
	}
	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] == nil || pd["ticket"] == "" {
		t.Error("expected ticket UUID in sanitized response")
	}
	// detail should include the ticket UUID for client correlation, NOT the internal "secret details"
	detail, _ := pd["detail"].(string)
	ticket, _ := pd["ticket"].(string)
	expectedDetail := "SERVER_ERROR: internal error [ticket: " + ticket + "]"
	if detail != expectedDetail {
		t.Errorf("expected %q, got %q", expectedDetail, detail)
	}
}

func TestWriteErrorVerboseInternal(t *testing.T) {
	common.SetErrorResponseMode("verbose")
	defer common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	appErr := common.Internal("something broke", errors.New("db conn string here"))

	common.WriteError(w, r, appErr)

	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] == nil {
		t.Error("expected ticket in verbose mode")
	}
	detail, _ := pd["detail"].(string)
	if detail != "db conn string here" {
		t.Errorf("expected internal detail in verbose mode, got %q", detail)
	}
}

func TestWriteErrorOperationalNoTicket(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	appErr := common.Operational(http.StatusBadRequest, "BAD_REQUEST", "invalid input")

	common.WriteError(w, r, appErr)

	if w.Code != 400 {
		t.Errorf("expected 400, got %d", w.Code)
	}
	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] != nil {
		t.Error("OPERATIONAL errors should not have ticket")
	}
	detail, _ := pd["detail"].(string)
	if detail != "BAD_REQUEST: invalid input" {
		t.Errorf("expected message as detail, got %q", detail)
	}
}

// TestWriteError_OperationalOmitsCauseWhenAbsent keeps the log line unchanged
// for the overwhelming majority of operational errors, which carry no cause.
func TestWriteError_OperationalOmitsCauseWhenAbsent(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)

	common.WriteError(w, r, common.Operational(http.StatusBadRequest, "BAD_REQUEST", "invalid input"))

	if strings.Contains(buf.String(), `"cause"`) {
		t.Errorf("causeless operational error logged an empty cause: %s", buf.String())
	}
}

// TestWriteError_OperationalLogsCause pins the only server-side breadcrumb an
// operational error has. Most 4xx codes put full domain detail in the message,
// but a 503 STORAGE_UNAVAILABLE deliberately keeps its cause out of the
// response — a pool error can carry the connection string — so if the log drops
// it too, the failure is undiagnosable. WithCause is the opt-in; log-only,
// never the body.
func TestWriteError_OperationalLogsCause(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)

	cause := errors.New("acquire timed out: postgres://u:p@db/cyoda")
	appErr := common.Operational(
		http.StatusServiceUnavailable,
		common.ErrCodeStorageUnavailable,
		"storage is temporarily unavailable — retry",
	).AsRetryable().WithCause(cause)

	common.WriteError(w, r, appErr)

	if !strings.Contains(buf.String(), "acquire timed out") {
		t.Errorf("operational log dropped the cause, leaving the 503 undiagnosable: %s", buf.String())
	}
	if body := w.Body.String(); strings.Contains(body, "postgres://") {
		t.Errorf("response body leaked the cause to the client: %s", body)
	}
}

// A storage outage is the server failing, so its one line is an ERROR, whether
// the site built the 503 itself or Internal found the outage in the chain.
func TestStorageUnavailable_IsLoggedAtError(t *testing.T) {
	down := fmt.Errorf("failed to read: %w: connection refused", spi.ErrStorageUnavailable)
	for name, appErr := range map[string]*common.AppError{
		"StorageUnavailable": common.StorageUnavailable(down),
		"Internal":           common.Internal("failed to read", down),
	} {
		t.Run(name, func(t *testing.T) {
			buf := captureSlog(t)
			w := httptest.NewRecorder()
			common.WriteError(w, httptest.NewRequest("GET", "/test", nil), appErr)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", w.Code)
			}
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if len(lines) != 1 || !strings.Contains(lines[0], `"level":"ERROR"`) || !strings.Contains(lines[0], "connection refused") {
				t.Errorf("log = %q, want one ERROR line carrying the cause", lines)
			}
		})
	}
}

// TestWriteError_OperationalCarriesItsLogLevel — a site that sets the level
// of an operational error's line (WithLogLevel) gets that one line at that
// level, and no INFO line besides.
func TestWriteError_OperationalCarriesItsLogLevel(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)

	common.WriteError(w, r, common.Operational(http.StatusServiceUnavailable, common.ErrCodeTransactionNodeUnavailable, "transaction node is not available").
		WithCause(errors.New("node-2 is not live")).WithLogLevel(slog.LevelWarn))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"level":"WARN"`) || !strings.Contains(lines[0], "node-2 is not live") {
		t.Errorf("log = %q, want one WARN line carrying the cause", lines)
	}
}

// TestReportError_LogsOnceAndReturnsTheClientText — an error answered outside
// a problem response (an error element in a 200 body) is logged exactly as
// WriteError logs it, and the client gets what WriteError would give: the
// message of an operational error, the generic ticketed text of an internal
// one, its ticket naming the one ERROR line.
func TestReportError_LogsOnceAndReturnsTheClientText(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	t.Run("operational", func(t *testing.T) {
		buf := captureSlog(t)
		refusal := common.Operational(http.StatusNotFound, common.ErrCodeModelNotFound, "MODEL_NOT_FOUND: model m.1 not found")
		refusal.Detail = "engine text"
		if got := common.ReportError(context.Background(), refusal, "chunkIndex", 2); got != refusal.Message {
			t.Errorf("client text = %q, want the message", got)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 || !strings.Contains(lines[0], `"level":"INFO"`) || !strings.Contains(lines[0], `"chunkIndex":2`) || !strings.Contains(lines[0], "engine text") {
			t.Errorf("log = %q, want one INFO line with the attrs and the detail", lines)
		}
	})
	t.Run("internal", func(t *testing.T) {
		buf := captureSlog(t)
		got := common.ReportError(context.Background(), common.Internal("workflow segment boundary failed", errors.New("pgx: commit failed")))
		m := regexp.MustCompile(`^SERVER_ERROR: internal error \[ticket: ([0-9a-f-]{36})\]$`).FindStringSubmatch(got)
		if m == nil {
			t.Fatalf("client text = %q, want the generic ticketed text", got)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 || !strings.Contains(lines[0], `"level":"ERROR"`) || !strings.Contains(lines[0], m[1]) || !strings.Contains(lines[0], "pgx: commit failed") {
			t.Errorf("log = %q, want one ERROR line under the ticket with the detail", lines)
		}
	})
}

// TestReportError_IsSanitizedInVerboseMode — an error answered inside a 2xx
// body (a chunk element, a per-id delete map, which gRPC sends as it is)
// never carries an internal error's Detail, in any error-response mode.
func TestReportError_IsSanitizedInVerboseMode(t *testing.T) {
	common.SetErrorResponseMode("verbose")
	t.Cleanup(func() { common.SetErrorResponseMode("sanitized") })
	captureSlog(t)
	got := common.ReportError(context.Background(), common.Internal("entity delete failed", errors.New("pg: connection to host db-1 refused")))
	if strings.Contains(withoutUUIDs(got), "db-1") || !strings.HasPrefix(got, "SERVER_ERROR: internal error [ticket: ") {
		t.Errorf("client text = %q, want the generic ticketed text", got)
	}
}

// TestWriteError_LeavesTheErrorsPropsUntouched — writing an error adds its
// code and retry flag to the response's properties, not to the error, which
// may be shared.
func TestWriteError_LeavesTheErrorsPropsUntouched(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	appErr := common.Operational(http.StatusConflict, common.ErrCodeConflict, "transaction conflict — retry").AsRetryable()
	appErr.Props = map[string]any{"entityId": "e-1"}
	common.WriteError(httptest.NewRecorder(), httptest.NewRequest("GET", "/test", nil), appErr)
	if len(appErr.Props) != 1 {
		t.Errorf("Props = %v, want the error's own entityId only", appErr.Props)
	}
}

// captureSlog redirects the default logger into a buffer for the duration of
// the test. DEBUG and above are captured so a test can assert a log line was
// (or was not) emitted at DEBUG.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestWriteErrorFatalProducesTicketAndSanitizedDetail(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	appErr := common.Fatal("data corruption", errors.New("internal stack trace"))

	common.WriteError(w, r, appErr)

	if w.Code != 500 {
		t.Errorf("expected 500, got %d", w.Code)
	}
	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] == nil || pd["ticket"] == "" {
		t.Error("expected ticket UUID in FATAL response")
	}
	// In sanitized mode, detail should include the ticket UUID for correlation, not the internal trace.
	detail, _ := pd["detail"].(string)
	ticket, _ := pd["ticket"].(string)
	expectedDetail := "SERVER_ERROR: internal error [ticket: " + ticket + "]"
	if detail != expectedDetail {
		t.Errorf("expected %q, got %q", expectedDetail, detail)
	}
}

func TestWriteErrorSanitizedDoesNotLeakSecrets(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)

	// Simulate an error that contains a "secret" connection string.
	secretErr := errors.New("pq: password authentication failed for user admin@host:5432/mydb?sslmode=disable")
	appErr := common.Internal("database error", secretErr)

	common.WriteError(w, r, appErr)

	body := w.Body.String()
	clean := withoutUUIDs(body)
	// The response body must NOT contain the connection string.
	if strings.Contains(clean, "admin@host") {
		t.Error("sanitized response leaked connection string")
	}
	if strings.Contains(clean, "5432") {
		t.Error("sanitized response leaked port number")
	}
	if strings.Contains(clean, "sslmode") {
		t.Error("sanitized response leaked connection parameter")
	}
	// Should contain the ticket-based generic message.
	if !strings.Contains(body, "SERVER_ERROR: internal error [ticket:") {
		t.Error("expected ticket-based generic message in response")
	}
}

// TestSetErrorResponseModeConcurrent verifies that errorResponseMode is safe
// for concurrent read/write access (IM-02).
func TestSetErrorResponseModeConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	// Concurrent writers
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			common.SetErrorResponseMode("verbose")
			common.SetErrorResponseMode("sanitized")
		}()
	}
	// Concurrent readers via WriteError (which reads the mode)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			common.WriteError(httptest.NewRecorder(), httptest.NewRequest("GET", "/test", nil), common.Internal("test", errors.New("test")))
		}()
	}
	wg.Wait()
	// If we get here without a race detector failure, the test passes.
}

func TestSetErrorResponseModeRoundTrip(t *testing.T) {
	captureSlog(t)
	detail := func() string {
		w := httptest.NewRecorder()
		common.WriteError(w, httptest.NewRequest("GET", "/test", nil), common.Internal("failed", errors.New("raw detail")))
		var pd common.ProblemDetail
		if err := json.Unmarshal(w.Body.Bytes(), &pd); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return pd.Detail
	}
	common.SetErrorResponseMode("verbose")
	// In verbose mode, a problem response carries an internal error's detail.
	if got := detail(); got != "raw detail" {
		t.Errorf("expected 'raw detail' in verbose mode, got %q", got)
	}

	common.SetErrorResponseMode("sanitized")
	if got := detail(); !strings.HasPrefix(got, "SERVER_ERROR: internal error [ticket: ") {
		t.Errorf("expected the generic ticketed text in sanitized mode, got %q", got)
	}
}

func TestAppErrorImplementsError(t *testing.T) {
	appErr := common.Operational(400, "BAD_REQUEST", "bad request")
	var err error = appErr
	if err.Error() != "BAD_REQUEST: bad request" {
		t.Errorf("expected 'BAD_REQUEST: bad request', got %q", err.Error())
	}
}

func TestErrEpochMismatch_IsSentinel(t *testing.T) {
	wrapped := fmt.Errorf("Begin failed: %w", spi.ErrEpochMismatch)
	if !errors.Is(wrapped, spi.ErrEpochMismatch) {
		t.Fatalf("expected wrapped error to match sentinel, got %v", wrapped)
	}
}

func TestErrCodeEpochMismatch_Defined(t *testing.T) {
	if common.ErrCodeEpochMismatch == "" {
		t.Fatal("ErrCodeEpochMismatch must be a non-empty string")
	}
}

func TestErrCodeSearchJobNotFound(t *testing.T) {
	if common.ErrCodeSearchJobNotFound != "SEARCH_JOB_NOT_FOUND" {
		t.Errorf("got %q", common.ErrCodeSearchJobNotFound)
	}
}

func TestErrCodeSearchJobAlreadyTerminal(t *testing.T) {
	if common.ErrCodeSearchJobAlreadyTerminal != "SEARCH_JOB_ALREADY_TERMINAL" {
		t.Errorf("got %q", common.ErrCodeSearchJobAlreadyTerminal)
	}
}

func TestErrCodeSearchResultLimit(t *testing.T) {
	if common.ErrCodeSearchResultLimit != "SEARCH_RESULT_LIMIT" {
		t.Errorf("got %q", common.ErrCodeSearchResultLimit)
	}
}

// A write or commit refused because the entity exists under another model is
// a 400 on every route, with the store's text, which names
// the entity, kept for the log only.
func TestInternal_EntityModelMismatch(t *testing.T) {
	e := common.Internal("commit", fmt.Errorf("entity e-1: %w", spi.ErrEntityModelMismatch))
	if e.Status != http.StatusBadRequest || e.Code != common.ErrCodeEntityModelMismatch || e.Retryable {
		t.Fatalf("Internal = %d %s retryable=%t, want 400 %s, not retryable", e.Status, e.Code, e.Retryable, common.ErrCodeEntityModelMismatch)
	}
	if e.OperationalLogLevel() != slog.LevelError {
		t.Fatalf("log level = %v, want ERROR: no request can cause this, so it is a defect", e.OperationalLogLevel())
	}
	if !strings.Contains(e.Detail, "e-1") || strings.Contains(e.Message, "e-1") {
		t.Fatalf("detail = %q, message = %q, want the entity named in the detail only", e.Detail, e.Message)
	}
}

// TestInternal_UniqueViolation verifies that an error wrapping spi.ErrUniqueViolation
// is routed to a non-retryable 409 UNIQUE_VIOLATION — not a 500 SERVER_ERROR.
func TestInternal_UniqueViolation(t *testing.T) {
	e := common.Internal("save", fmt.Errorf("w: %w", spi.ErrUniqueViolation))
	if e.Status != 409 {
		t.Fatalf("status = %d, want 409", e.Status)
	}
	if e.Code != common.ErrCodeUniqueViolation {
		t.Fatalf("code = %q, want %q", e.Code, common.ErrCodeUniqueViolation)
	}
	if e.Retryable {
		t.Fatal("UNIQUE_VIOLATION must not be retryable")
	}
	if e.Level != common.LevelOperational {
		t.Fatalf("level = %v, want Operational", e.Level)
	}
	if want := "UNIQUE_VIOLATION: a unique key constraint was violated"; e.Message != want {
		t.Errorf("message = %q, want %q", e.Message, want)
	}
}

// TestInternal_PartialKey verifies that an error wrapping spi.ErrPartialUniqueKey
// is routed to a non-retryable 422 INVALID_UNIQUE_KEY — not a 500 SERVER_ERROR.
func TestInternal_PartialKey(t *testing.T) {
	e := common.Internal("save", fmt.Errorf("w: %w", spi.ErrPartialUniqueKey))
	if e.Status != 422 {
		t.Fatalf("status = %d, want 422", e.Status)
	}
	if e.Code != common.ErrCodeInvalidUniqueKey {
		t.Fatalf("code = %q, want %q", e.Code, common.ErrCodeInvalidUniqueKey)
	}
	if e.Retryable {
		t.Fatal("INVALID_UNIQUE_KEY must not be retryable")
	}
}

// TestInternal_ConflictStillRetryable guards that the existing ErrConflict
// routing is not disturbed by the new more-specific branches above it.
func TestInternal_ConflictStillRetryable(t *testing.T) {
	e := common.Internal("c", fmt.Errorf("w: %w", spi.ErrConflict))
	if e.Code != common.ErrCodeConflict {
		t.Fatalf("code = %q, want %q", e.Code, common.ErrCodeConflict)
	}
	if !e.Retryable {
		t.Fatal("ErrConflict must remain retryable")
	}
}

// stubUnavailable is a storage error of a plugin's own type that reports
// spi.ErrStorageUnavailable, as a plugin's outage does.
type stubUnavailable struct{ error }

func (stubUnavailable) Is(target error) bool { return target == spi.ErrStorageUnavailable }

// TestInternal_StorageUnavailableBecomes503 — the marker has to be honoured on
// the generic 500 funnel, not only at the transaction-Begin call sites. A
// transaction the database reclaimed surfaces from whichever statement ran next,
// and every one of those failures reaches the caller through Internal.
func TestInternal_StorageUnavailableBecomes503(t *testing.T) {
	cause := stubUnavailable{errors.New("the transaction was reclaimed: conn closed")}
	e := common.Internal("failed to save entity", fmt.Errorf("failed to get DB timestamps: %w", cause))

	if e.Status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", e.Status)
	}
	if e.Code != common.ErrCodeStorageUnavailable {
		t.Fatalf("code = %q, want %q", e.Code, common.ErrCodeStorageUnavailable)
	}
	if !e.Retryable {
		t.Fatal("STORAGE_UNAVAILABLE must be retryable")
	}
	if e.Level != common.LevelOperational {
		t.Fatalf("level = %v, want Operational — an Internal level would mint a ticket and hide the code", e.Level)
	}
	if e.Err == nil {
		t.Fatal("the cause was dropped, leaving the 503 undiagnosable in the log")
	}
	if strings.Contains(e.Message, "conn closed") {
		t.Fatalf("the client-facing message leaked infrastructure detail: %q", e.Message)
	}
}

// TestInternal_StatementTimeoutStaysA500 is the other half of the ceiling split.
// A cancelled statement carries no marker and no conflict sentinel, so it must
// come out as a 500 with a ticket: re-running a statement that just exceeded the
// ceiling will exceed it again, and calling that retryable would be a lie.
func TestInternal_StatementTimeoutStaysA500(t *testing.T) {
	e := common.Internal("failed to save entity",
		errors.New("failed to upsert entity: ERROR: canceling statement due to statement timeout (SQLSTATE 57014)"))

	if e.Status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", e.Status)
	}
	if e.Retryable {
		t.Fatal("a cancelled statement was advertised as retryable")
	}
	if e.Level != common.LevelInternal {
		t.Fatalf("level = %v, want Internal so the response carries a ticket", e.Level)
	}
}

// TestOperational_NotRetryableByDefault pins that 4xx errors from the
// primitive Operational constructor are non-retryable by default —
// retryable is opt-in via AsRetryable(). A permanent business-logic
// conflict ("model already locked", ETag mismatch on If-Match) must
// not advertise retryable; the parity HTTP client retries on
// properties.retryable=true and would burn 5 attempts × 30+ms backoff
// per permanent conflict otherwise.
func TestOperational_NotRetryableByDefault(t *testing.T) {
	err := common.Operational(http.StatusConflict, common.ErrCodeModelAlreadyLocked, "model already locked")
	if err.Status != http.StatusConflict {
		t.Errorf("status = %d, want 409", err.Status)
	}
	if err.Retryable {
		t.Error("Operational() must default to retryable=false")
	}
	if err.Level != common.LevelOperational {
		t.Errorf("level = %v, want Operational", err.Level)
	}
}

// TestOperational_AsRetryable_FlipsRetryableBit pins the contract:
// the three axes (status, code, retryable) are independent and any
// 4xx with any code can be flagged retryable via the fluent
// AsRetryable() opt-in, so a code other than the generic CONFLICT can
// be answered retryable without setting the field directly.
func TestOperational_AsRetryable_FlipsRetryableBit(t *testing.T) {
	err := common.Operational(http.StatusConflict, common.ErrCodeConflict, "transaction conflict — retry").AsRetryable()
	if err.Status != http.StatusConflict {
		t.Errorf("status = %d, want 409", err.Status)
	}
	if !err.Retryable {
		t.Error("AsRetryable() must set retryable=true")
	}
	if err.Code != common.ErrCodeConflict {
		t.Errorf("code = %q, want %q", err.Code, common.ErrCodeConflict)
	}
}

// TestOperational_AsRetryable_ReturnsSameInstance pins that the
// fluent helper returns the receiver — chains compose without
// allocating, and the returned pointer equals the input.
func TestOperational_AsRetryable_ReturnsSameInstance(t *testing.T) {
	err := common.Operational(http.StatusConflict, common.ErrCodeConflict, "x")
	if got := err.AsRetryable(); got != err {
		t.Errorf("AsRetryable() returned %p, want receiver %p", got, err)
	}
}

// TestWriteError_PermanentConflict_NoRetryableProperty verifies the wire
// shape the parity client sees: when retryable=false the response body
// must NOT advertise properties.retryable=true. Without that, the
// client would amplify load 5x on every business-logic 409.
func TestWriteError_PermanentConflict_NoRetryableProperty(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/test", nil)

	common.WriteError(w, r, common.Operational(http.StatusConflict, common.ErrCodeModelAlreadyLocked, "model already locked"))

	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", w.Code)
	}
	var pd map[string]any
	if err := json.NewDecoder(w.Body).Decode(&pd); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	props, _ := pd["properties"].(map[string]any)
	if props == nil {
		t.Fatal("expected properties map in problem detail")
	}
	if v, ok := props["retryable"]; ok {
		t.Errorf("permanent conflict must omit properties.retryable, got %v", v)
	}
}

// TestWriteError_RetryableConflict_AdvertisesRetryable verifies the
// retry-eligible path still advertises properties.retryable=true so the
// parity client can engage its backoff loop.
func TestWriteError_RetryableConflict_AdvertisesRetryable(t *testing.T) {
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/test", nil)

	common.WriteError(w, r, common.Operational(http.StatusConflict, common.ErrCodeConflict, "transaction conflict — retry").AsRetryable())

	var pd map[string]any
	if err := json.NewDecoder(w.Body).Decode(&pd); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	props, _ := pd["properties"].(map[string]any)
	if props == nil {
		t.Fatal("expected properties map in problem detail")
	}
	got, ok := props["retryable"].(bool)
	if !ok || !got {
		t.Errorf("retryable conflict must advertise properties.retryable=true, got %v", props["retryable"])
	}
}

func TestAppError_WithCause_PreservesErrorsIs(t *testing.T) {
	sentinel := errors.New("some sentinel")
	appErr := common.Operational(http.StatusBadRequest, "SOME_CODE", "human message").WithCause(sentinel)

	if !errors.Is(appErr, sentinel) {
		t.Errorf("errors.Is(appErr, sentinel) = false, want true")
	}
	var ae *common.AppError
	if !errors.As(appErr, &ae) {
		t.Fatalf("errors.As(appErr, &AppError) = false, want true")
	}
	if ae.Status != http.StatusBadRequest || ae.Code != "SOME_CODE" {
		t.Errorf("got status=%d code=%q, want 400/SOME_CODE", ae.Status, ae.Code)
	}
}

// clientGone is the coordination's own "the request ended while it queued for
// the transaction's gate", as internal/txcoord marks it. It is the one cause a
// door's funnel may file as a departed client.
func clientGone() error {
	return fmt.Errorf("%w: %w", common.ErrClientGone, context.Canceled)
}

// TestWriteError_ClientGoneCancellation_LogsDebugNoTicket: a client that
// disconnects while its request is in flight is not a server fault. Nothing
// was wrong, there is nobody to quote a ticket to, and this is exactly the
// moment (a compute member failing over) an operator wants a clean log.
func TestWriteError_ClientGoneCancellation_LogsDebugNoTicket(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	r = r.WithContext(ctx)

	appErr := common.Internal("joined request ended while it queued for the transaction's gate", clientGone())
	common.WriteError(w, r, appErr)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d — the door writes the same status it writes today", w.Code, http.StatusInternalServerError)
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("a client disconnect must not log at ERROR: %s", buf.String())
	}
	if strings.Contains(buf.String(), `"ticket"`) {
		t.Errorf("a client disconnect must not mint or log a ticket: %s", buf.String())
	}
	if !strings.Contains(buf.String(), `"level":"DEBUG"`) {
		t.Errorf("a client disconnect must log at DEBUG: %s", buf.String())
	}
	// The gRPC funnel logs this same event; the two must collate, so they carry
	// the same fields. The path is the HTTP door's own addition.
	for _, field := range []string{`"code"`, `"message"`, `"detail"`, `"path"`} {
		if !strings.Contains(buf.String(), field) {
			t.Errorf("the client-gone line is missing %s, so it does not collate with the gRPC funnel's: %s", field, buf.String())
		}
	}
	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] != nil {
		t.Errorf("the response must not carry a ticket nobody can be quoted: %v", pd["ticket"])
	}
}

// TestWriteError_InternalFailureWrappingACancellation_KeepsItsTicket is the
// regression that matters: a joined request is deliberately detached from its
// client (txjoin uses context.WithoutCancel), so work that outlives its caller
// can fail with an internal error that merely wraps an unrelated
// context.Canceled — classifyWorkflowError wraps any such cause as Internal —
// while the request's own context is long since done. Filing that as a departed
// client would log a genuine fault at DEBUG with no ticket, below the default
// level: the fault would leave no trace at all.
func TestWriteError_InternalFailureWrappingACancellation_KeepsItsTicket(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	ctx, cancel := context.WithCancel(r.Context())
	cancel() // the client has gone — but that is not what went wrong
	r = r.WithContext(ctx)

	appErr := common.Internal("workflow aborted by context cancellation",
		fmt.Errorf("failed to join transaction: %w", context.Canceled))
	common.WriteError(w, r, appErr)

	if !strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("a genuine fault must log at ERROR even when the client has also gone: %s", buf.String())
	}
	if !strings.Contains(buf.String(), `"ticket"`) {
		t.Errorf("a genuine fault must mint a ticket: %s", buf.String())
	}
	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] == nil || pd["ticket"] == "" {
		t.Error("expected a ticket in the response")
	}
}

// TestWriteError_ClientGoneCancellation_VerboseModeKeepsDetailNoTicket covers
// the verbose arm of the client-gone branch, which the sanitized-mode test
// above does not exercise: verbose mode still shows appErr.Detail (as it does
// for every other internal error) and still omits the ticket — there is
// nobody to quote it to regardless of response mode.
func TestWriteError_ClientGoneCancellation_VerboseModeKeepsDetailNoTicket(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("verbose")
	defer common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	r = r.WithContext(ctx)

	cause := clientGone()
	appErr := common.Internal("joined request ended while it queued for the transaction's gate", cause)
	common.WriteError(w, r, appErr)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", w.Code, http.StatusInternalServerError)
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("a client disconnect must not log at ERROR, even in verbose mode: %s", buf.String())
	}
	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] != nil {
		t.Errorf("verbose mode must still omit the ticket nobody can be quoted: %v", pd["ticket"])
	}
	detail, _ := pd["detail"].(string)
	if detail != cause.Error() {
		t.Errorf("detail = %q, want appErr.Detail (%q) in verbose mode", detail, cause.Error())
	}
}

// TestWriteError_OrdinaryInternalError_StillLogsErrorWithTicket pins the
// regression this task must not cause: an internal error on a request whose
// context is NOT done still mints a ticket and logs at ERROR.
func TestWriteError_OrdinaryInternalError_StillLogsErrorWithTicket(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil) // context is live, not cancelled

	appErr := common.Internal("something broke", errors.New("db connection failed"))
	common.WriteError(w, r, appErr)

	if !strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("an ordinary internal error must still log at ERROR: %s", buf.String())
	}
	if !strings.Contains(buf.String(), `"ticket"`) {
		t.Errorf("an ordinary internal error must still mint a ticket: %s", buf.String())
	}
	var pd map[string]any
	json.NewDecoder(w.Body).Decode(&pd)
	if pd["ticket"] == nil || pd["ticket"] == "" {
		t.Error("expected a ticket in the response")
	}
}

// TestWriteError_FeatureDeadlineTimeout_Untouched: a request whose own
// feature deadline expired carries context.DeadlineExceeded, not
// context.Canceled, and must not be caught by the client-gone rule even
// though the request's context is also done.
func TestWriteError_FeatureDeadlineTimeout_Untouched(t *testing.T) {
	buf := captureSlog(t)
	common.SetErrorResponseMode("sanitized")
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/test", nil)
	ctx, cancel := context.WithTimeout(r.Context(), 0) // already expired
	defer cancel()
	<-ctx.Done()
	r = r.WithContext(ctx)

	appErr := common.Internal("workflow aborted by context cancellation", context.DeadlineExceeded)
	common.WriteError(w, r, appErr)

	if !strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("a DeadlineExceeded cause must still log at ERROR, not be treated as a client disconnect: %s", buf.String())
	}
	if !strings.Contains(buf.String(), `"ticket"`) {
		t.Errorf("a DeadlineExceeded cause must still mint a ticket: %s", buf.String())
	}
}

func TestTxAbortedConflict(t *testing.T) {
	cause := fmt.Errorf("store: %w", spi.ErrTxAborted)
	appErr := common.TxAbortedConflict(cause)
	if appErr == nil || appErr.Status != http.StatusConflict || appErr.Code != common.ErrCodeConflict || !appErr.Retryable {
		t.Fatalf("common.TxAbortedConflict(%v) = %+v, want a retryable 409 %s", cause, appErr, common.ErrCodeConflict)
	}
	if !errors.Is(appErr, spi.ErrTxAborted) {
		t.Fatal("the cause is not attached")
	}
	if got := common.TxAbortedConflict(fmt.Errorf("cas: %w", spi.ErrConflict)); got != nil {
		t.Fatalf("a plain conflict — a precondition that was evaluated — was answered %+v", got)
	}
	if got := common.TxAbortedConflict(nil); got != nil {
		t.Fatalf("nil was answered %+v", got)
	}
}

// TestInternal_EpochMismatchIsARetryable409 — a store that lost ownership of a
// shard mid-transaction (spi.ErrEpochMismatch) has rolled the transaction back,
// so the same request can succeed on a fresh attempt. It must not reach the
// caller as an opaque 500, and the store's own wording stays in the log.
func TestInternal_EpochMismatchIsARetryable409(t *testing.T) {
	cause := fmt.Errorf("transactional save aborted: shard revoked: %w", spi.ErrEpochMismatch)
	e := common.Internal("failed to save entity", cause)

	if e.Status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", e.Status)
	}
	if e.Code != common.ErrCodeEpochMismatch {
		t.Fatalf("code = %q, want %q", e.Code, common.ErrCodeEpochMismatch)
	}
	if !e.Retryable {
		t.Fatal("EPOCH_MISMATCH must be retryable")
	}
	if e.Level != common.LevelOperational {
		t.Fatalf("level = %v, want Operational", e.Level)
	}
	if e.Err == nil {
		t.Fatal("the cause was dropped from the log")
	}
	if strings.Contains(e.Message, "shard revoked") {
		t.Fatalf("the client-facing message leaked the store's wording: %q", e.Message)
	}
}

// uuidText matches a UUID, such as an error's ticket.
var uuidText = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// withoutUUIDs removes every UUID from s. A leak check removes them first: a
// random ticket can contain a short marker such as a port number by chance.
func withoutUUIDs(s string) string { return uuidText.ReplaceAllString(s, "") }

// A client can ask for a path of any length, before it is authenticated.
func TestShortenForLog(t *testing.T) {
	for in, want := range map[string]string{
		"":                             "",
		"/api/entity/1":                "/api/entity/1",
		strings.Repeat("a", 256):       strings.Repeat("a", 256),
		strings.Repeat("a", 257):       strings.Repeat("a", 256) + "...",
		strings.Repeat("a", 255) + "é": strings.Repeat("a", 255) + "...",
	} {
		if got := common.ShortenForLog(in); got != want {
			t.Errorf("ShortenForLog(%.300q) = %.300q, want %.300q", in, got, want)
		}
	}
}

func TestWriteError_CutsALongPathInTheLogOnly(t *testing.T) {
	buf := captureSlog(t)
	path := "/" + strings.Repeat("x", 700<<10)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	r.URL.Path = path
	common.WriteError(w, r, common.Operational(http.StatusNotFound, common.ErrCodeBadRequest, "none"))
	if buf.Len() == 0 || buf.Len() > 1<<10 {
		t.Errorf("logged %d bytes, want one short line", buf.Len())
	}
	if !strings.Contains(w.Body.String(), path) {
		t.Error("the answer does not name the whole path")
	}
}
