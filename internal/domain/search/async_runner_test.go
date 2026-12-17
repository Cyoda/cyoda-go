package search_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
	"github.com/cyoda/cyoda-go/internal/health"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// The engine's async search runner prepares and words the jobs a store that
// runs its own jobs executes (spi.AsyncSearchRunner). A store calls it with no
// client request in flight: the shard's context carries no user, and the
// runner reads the job's tenant's model under a system context for that
// tenant.

var runnerRef = spi.ModelRef{EntityName: "runnermodel", ModelVersion: "1"}

// boundRunner returns a runner bound to a caching factory over base, and the
// latch it trips.
func boundRunner(base spi.StoreFactory) (*search.AsyncSearchRunner, *health.Latch) {
	latch := health.NewLatch()
	r := search.NewAsyncSearchRunner()
	r.Bind(cachedFactory(base), latch)
	return r, latch
}

// saveTenantModel stores ref for tenant with n declared as dt.
func saveTenantModel(t *testing.T, base spi.StoreFactory, tenant string, dt schema.DataType) {
	t.Helper()
	ms, err := base.ModelStore(tenantCtx(tenant))
	if err != nil {
		t.Fatalf("ModelStore: %v", err)
	}
	if err := ms.Save(tenantCtx(tenant), typedDescriptor(t, runnerRef, map[string]schema.DataType{"n": dt})); err != nil {
		t.Fatalf("Save model: %v", err)
	}
}

func condJSON(t *testing.T, c predicate.Condition) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal condition: %v", err)
	}
	return raw
}

// optsJSON is a job's stored options, as SubmitAsync persists them.
func optsJSON(t *testing.T, orderBy []spi.OrderSpec) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(struct {
		Limit   int             `json:"limit"`
		OrderBy []spi.OrderSpec `json:"orderBy,omitempty"`
	}{Limit: 10, OrderBy: orderBy})
	if err != nil {
		t.Fatalf("marshal options: %v", err)
	}
	return raw
}

func nEquals(v any) *predicate.SimpleCondition {
	return &predicate.SimpleCondition{JsonPath: "$.n", OperatorType: "EQUALS", Value: v}
}

// requireAppError fails unless err carries an engine error with status and
// code, and returns it.
func requireAppError(t *testing.T, err error, status int, code string) *common.AppError {
	t.Helper()
	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("got %v, want a %d %s engine error", err, status, code)
	}
	if appErr.Status != status || appErr.Code != code {
		t.Fatalf("got %d %s (%s), want %d %s", appErr.Status, appErr.Code, appErr.Message, status, code)
	}
	return appErr
}

// captureLog routes the default logger to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// PrepareJob holds the condition to the tenant's model, translates and
// prepares it, and returns the stored order.
func TestAsyncSearchRunner_PrepareJob_PreparesFilterAndOrder(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	saveTenantModel(t, base, "tenant-r1", schema.Integer)
	r, _ := boundRunner(base)

	order := []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Desc: true, Kind: spi.OrderNumeric}}
	cond := &predicate.SimpleCondition{JsonPath: "$.n", OperatorType: "GREATER_THAN", Value: json.Number("5")}
	job, err := r.PrepareJob(context.Background(), "tenant-r1", runnerRef, condJSON(t, cond), optsJSON(t, order))
	if err != nil {
		t.Fatalf("PrepareJob: %v", err)
	}
	if job.Filter.Path != "n" || len(job.Filter.Declared) != 1 || job.Filter.Declared[0] != spi.Integer {
		t.Errorf("filter %+v, want the leaf on n typed by the tenant's schema", job.Filter)
	}
	if !job.Prepared.Match([]byte(`{"n":7}`), spi.EntityMeta{}) || job.Prepared.Match([]byte(`{"n":3}`), spi.EntityMeta{}) {
		t.Error("the prepared filter does not check rows by the condition")
	}
	if len(job.OrderBy) != 1 || job.OrderBy[0] != order[0] {
		t.Errorf("order %+v, want the stored order %+v", job.OrderBy, order)
	}

	// With no stored order, the order is the engine's default: entity id.
	job, err = r.PrepareJob(context.Background(), "tenant-r1", runnerRef, condJSON(t, cond), optsJSON(t, nil))
	if err != nil {
		t.Fatalf("PrepareJob: %v", err)
	}
	want := spi.OrderSpec{Source: spi.SourceMeta, Path: "id"}
	if len(job.OrderBy) != 1 || job.OrderBy[0] != want {
		t.Errorf("order %+v, want [%+v]", job.OrderBy, want)
	}
}

// A refusal is an engine error with its 400 code, and FailureReason renders it
// unchanged even when the plugin wraps it in text of its own.
func TestAsyncSearchRunner_PrepareJob_RefusalIsEngineError(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	saveTenantModel(t, base, "tenant-r2", schema.Integer)
	r, _ := boundRunner(base)

	_, err := r.PrepareJob(context.Background(), "tenant-r2", runnerRef, condJSON(t, nEquals("7")), optsJSON(t, nil))
	appErr := requireAppError(t, err, http.StatusBadRequest, common.ErrCodeConditionTypeMismatch)

	reason := r.FailureReason(context.Background(), "job-r2", fmt.Errorf("cassandra shard 4 on 10.0.0.7: %w", err))
	if reason != appErr.Error() {
		t.Errorf("reason %q, want the engine's refusal %q unchanged", reason, appErr.Error())
	}
}

// Two tenants with one model name and different schemas: each job is held to
// its own tenant's schema, whatever the shard's context carries.
func TestAsyncSearchRunner_PrepareJob_TenantsSchemasAreSeparate(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	saveTenantModel(t, base, "tenant-num", schema.Integer)
	saveTenantModel(t, base, "tenant-text", schema.String)
	r, _ := boundRunner(base)

	cond := condJSON(t, nEquals(json.Number("7")))
	// The shard's context names another tenant: it is not the one read.
	shardCtx := tenantCtx("tenant-text")
	if _, err := r.PrepareJob(shardCtx, "tenant-num", runnerRef, cond, optsJSON(t, nil)); err != nil {
		t.Fatalf("tenant-num: %v, want the number operand admitted on its INTEGER field", err)
	}
	_, err := r.PrepareJob(context.Background(), "tenant-text", runnerRef, cond, optsJSON(t, nil))
	requireAppError(t, err, http.StatusBadRequest, common.ErrCodeConditionTypeMismatch)

	// A tenant with no such model: the model is not found, never another
	// tenant's.
	_, err = r.PrepareJob(context.Background(), "tenant-none", runnerRef, cond, optsJSON(t, nil))
	requireAppError(t, err, http.StatusNotFound, common.ErrCodeModelNotFound)
}

func TestAsyncSearchRunner_PrepareJob_EmptyTenantRefused(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	r, _ := boundRunner(base)

	_, err := r.PrepareJob(tenantCtx("tenant-ctx"), "", runnerRef, condJSON(t, nEquals(json.Number("7"))), optsJSON(t, nil))
	requireAppError(t, err, http.StatusInternalServerError, common.ErrCodeServerError)
}

// The node's cached schema predates a widening made behind the cache: the
// refusal is decided on the schema as stored, read through the caching
// factory, once.
func TestAsyncSearchRunner_PrepareJob_StaleCacheRefreshed(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	saveTenantModel(t, base, "tenant-stale", schema.String)
	r, _ := boundRunner(base)
	cond := condJSON(t, nEquals(json.Number("7")))

	// The node reads and caches [STRING].
	_, err := r.PrepareJob(context.Background(), "tenant-stale", runnerRef, cond, optsJSON(t, nil))
	requireAppError(t, err, http.StatusBadRequest, common.ErrCodeConditionTypeMismatch)

	// Another node widens the field; this node's cache is not told.
	saveTenantModel(t, base, "tenant-stale", schema.Integer)

	job, err := r.PrepareJob(context.Background(), "tenant-stale", runnerRef, cond, optsJSON(t, nil))
	if err != nil {
		t.Fatalf("PrepareJob: %v, want the refreshed schema to admit the operand", err)
	}
	if len(job.Filter.Declared) != 1 || job.Filter.Declared[0] != spi.Integer {
		t.Errorf("declared %v, want the refreshed schema's INTEGER", job.Filter.Declared)
	}
}

// A stored condition or options that do not decode are a defect, not the
// client's fault: a ticketed server error.
func TestAsyncSearchRunner_PrepareJob_UndecodableIsServerError(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	saveTenantModel(t, base, "tenant-undec", schema.Integer)
	r, _ := boundRunner(base)

	_, err := r.PrepareJob(context.Background(), "tenant-undec", runnerRef, json.RawMessage(`{"type":"nonsense"}`), optsJSON(t, nil))
	requireAppError(t, err, http.StatusInternalServerError, common.ErrCodeServerError)
	_, err = r.PrepareJob(context.Background(), "tenant-undec", runnerRef, condJSON(t, nEquals(json.Number("7"))), json.RawMessage(`{"orderBy":7}`))
	requireAppError(t, err, http.StatusInternalServerError, common.ErrCodeServerError)
}

// panickingModelFactory is a store factory whose model store panics on read.
type panickingModelFactory struct{ spi.StoreFactory }

func (panickingModelFactory) ModelStore(context.Context) (spi.ModelStore, error) {
	return panickingModelStore{}, nil
}

type panickingModelStore struct{ spi.ModelStore }

func (panickingModelStore) Get(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	panic("model store fault")
}

// A panic inside PrepareJob is recovered there: logged under a ticket, the
// latch tripped, and a ticketed error returned that FailureReason records
// under the same ticket.
func TestAsyncSearchRunner_PrepareJob_PanicLatches(t *testing.T) {
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })
	logs := captureLog(t)
	latch := health.NewLatch()
	r := search.NewAsyncSearchRunner()
	r.Bind(panickingModelFactory{base}, latch)

	_, err := r.PrepareJob(context.Background(), "tenant-panic", runnerRef, condJSON(t, nEquals(json.Number("7"))), optsJSON(t, nil))
	appErr := requireAppError(t, err, http.StatusInternalServerError, common.ErrCodeServerError)
	if !latch.Tripped() {
		t.Error("a panic in PrepareJob left the health latch untripped")
	}
	if appErr.Ticket == "" || !strings.Contains(logs.String(), appErr.Ticket) || !strings.Contains(logs.String(), "model store fault") {
		t.Fatalf("the panic is not logged under the error's ticket:\n%s", logs.String())
	}
	if reason := r.FailureReason(context.Background(), "job-p", err); reason != fmt.Sprintf("%s: internal error [ticket: %s]", common.ErrCodeServerError, appErr.Ticket) {
		t.Errorf("reason %q, want the ticketed server error under the panic's ticket", reason)
	}
}

// An unbound runner is a startup defect: PrepareJob returns a ticketed error
// at once and does not wait for a binding.
func TestAsyncSearchRunner_PrepareJob_UnboundErrors(t *testing.T) {
	r := search.NewAsyncSearchRunner()
	_, err := r.PrepareJob(context.Background(), "tenant-unbound", runnerRef, condJSON(t, nEquals(json.Number("7"))), optsJSON(t, nil))
	requireAppError(t, err, http.StatusInternalServerError, common.ErrCodeServerError)
}

// storeOutage is a plugin error carrying the storage outage marker.
type storeOutage struct{}

func (storeOutage) Error() string        { return "gocql: no hosts available in the pool (10.0.0.7:9042)" }
func (storeOutage) Is(target error) bool { return target == spi.ErrStorageUnavailable }

// FailureReason records only the engine's text: an engine error as it is, the
// SPI sentinels as fixed engine text, and anything else, a kernel sentinel a
// plugin built itself included, as a ticketed server error. A plugin's text
// reaches the log, never the reason.
func TestAsyncSearchRunner_FailureReason(t *testing.T) {
	const pluginText = "10.0.0.7"
	engineRefusal := common.Operational(http.StatusBadRequest, common.ErrCodeInvalidFieldPath, "condition references unknown field path(s): $.x")
	cases := []struct {
		name      string
		err       error
		want      func(string) bool
		wantLatch bool
	}{
		{"engine error wrapped in plugin text", fmt.Errorf("shard 2 at %s: %w", pluginText, engineRefusal),
			func(r string) bool { return r == engineRefusal.Error() }, false},
		{"search ceiling", fmt.Errorf("shard 1 ran 30s at %s: %w", pluginText, spi.ErrSearchCeilingExceeded),
			func(r string) bool { return strings.HasPrefix(r, "search exceeded the async search ceiling") }, false},
		{"result-count limit", fmt.Errorf("shard 1 matched 10001 at %s: %w", pluginText, spi.ErrSearchResultLimitExceeded),
			func(r string) bool { return strings.HasPrefix(r, common.ErrCodeSearchResultLimit+": ") }, false},
		{"storage outage", fmt.Errorf("shard 0: %w", storeOutage{}),
			func(r string) bool { return strings.HasPrefix(r, common.ErrCodeStorageUnavailable+": ") }, false},
		{"recovered panic", fmt.Errorf("shard 3 at %s: %w", pluginText, spi.ErrRecoveredPanic),
			ticketedReasonPattern.MatchString, true},
		{"plugin-built type mismatch", fmt.Errorf("shard 0 at %s: %w", pluginText, spi.ErrOperandTypeMismatch),
			ticketedReasonPattern.MatchString, false},
		{"plugin-built invalid path", fmt.Errorf("shard 0 at %s: %w", pluginText, spi.ErrInvalidFilterPath),
			ticketedReasonPattern.MatchString, false},
		{"plugin-built conflict", fmt.Errorf("shard 0 at %s: %w", pluginText, spi.ErrConflict),
			ticketedReasonPattern.MatchString, false},
		{"plugin error", fmt.Errorf("write pages at %s: timeout", pluginText),
			ticketedReasonPattern.MatchString, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := memory.NewStoreFactory()
			t.Cleanup(func() { base.Close() })
			logs := captureLog(t)
			r, latch := boundRunner(base)

			reason := r.FailureReason(context.Background(), "job-fr", tc.err)
			if !tc.want(reason) {
				t.Errorf("reason %q is not the engine's text for this failure", reason)
			}
			if strings.Contains(reason, pluginText) || strings.Contains(reason, "shard") {
				t.Errorf("reason %q carries the plugin's text", reason)
			}
			if latch.Tripped() != tc.wantLatch {
				t.Errorf("latch tripped = %v, want %v", latch.Tripped(), tc.wantLatch)
			}
			if n := strings.Count(logs.String(), "\n"); n != 1 || !strings.Contains(logs.String(), "job-fr") {
				t.Errorf("want the failure logged once with the job id:\n%s", logs.String())
			}
		})
	}
}
