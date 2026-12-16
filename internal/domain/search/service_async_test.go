package search_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	spitest "github.com/cyoda/cyoda-go-spi/spitest"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
	"github.com/cyoda/cyoda-go/internal/platformclock"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// An async job is validated when it is submitted and runs later, possibly on
// another node whose cached schema differs from the one submit read. The run
// holds the condition to the schema it runs on, by the same sequence and the
// same one refresh as a request: a refusal the refresh does not lift fails the
// job with the refusal's code, and a refusal it lifts lets the job run.

// phasedModelStore serves the submit descriptor until Run is called. From then
// on a cached read serves runCached and a refresh serves runFresh, and the
// refreshes of the run are counted.
type phasedModelStore struct {
	mu                       sync.Mutex
	submit, runCached, fresh *spi.ModelDescriptor
	running                  bool
	runRefreshes             int
}

func (s *phasedModelStore) Run() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = true
}

func (s *phasedModelStore) RunRefreshes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runRefreshes
}

func (s *phasedModelStore) Get(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return s.runCached, nil
	}
	return s.submit, nil
}

func (s *phasedModelStore) refreshed() *spi.ModelDescriptor {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return s.submit
	}
	s.runRefreshes++
	return s.fresh
}

func (s *phasedModelStore) SchemaNode(ctx context.Context, ref spi.ModelRef) (*schema.ModelNode, error) {
	desc, _ := s.Get(ctx, ref)
	return schema.Unmarshal(desc.Schema)
}

func (s *phasedModelStore) RefreshSchemaNode(context.Context, spi.ModelRef) (*schema.ModelNode, error) {
	return schema.Unmarshal(s.refreshed().Schema)
}

func (s *phasedModelStore) Save(context.Context, *spi.ModelDescriptor) error { return nil }
func (s *phasedModelStore) GetAll(context.Context) ([]spi.ModelRef, error)   { return nil, nil }
func (s *phasedModelStore) Delete(context.Context, spi.ModelRef) error       { return nil }
func (s *phasedModelStore) Lock(context.Context, spi.ModelRef) error         { return nil }
func (s *phasedModelStore) Unlock(context.Context, spi.ModelRef) error       { return nil }
func (s *phasedModelStore) IsLocked(context.Context, spi.ModelRef) (bool, error) {
	return true, nil
}
func (s *phasedModelStore) SetChangeLevel(context.Context, spi.ModelRef, spi.ChangeLevel) error {
	return nil
}
func (s *phasedModelStore) ExtendSchema(context.Context, spi.ModelRef, spi.SchemaDelta) error {
	return nil
}

var _ spi.ModelStore = (*phasedModelStore)(nil)

// runOnCreateStore moves the model store to its run phase when the job row is
// created: after submit has validated, before a worker picks the job up.
type runOnCreateStore struct {
	spi.AsyncSearchStore
	ms *phasedModelStore
}

func (s *runOnCreateStore) CreateJob(ctx context.Context, job *spi.SearchJob) error {
	s.ms.Run()
	return s.AsyncSearchStore.CreateJob(ctx, job)
}

// iterateCountingFactory counts the scans the job asks the entity store for.
type iterateCountingFactory struct {
	spi.StoreFactory
	ms    spi.ModelStore
	scans *atomic.Int64
}

func (f *iterateCountingFactory) ModelStore(context.Context) (spi.ModelStore, error) {
	return f.ms, nil
}

func (f *iterateCountingFactory) EntityStore(ctx context.Context) (spi.EntityStore, error) {
	es, err := f.StoreFactory.EntityStore(ctx)
	if err != nil {
		return nil, err
	}
	return &iterateCountingEntityStore{EntityStore: es, scans: f.scans}, nil
}

type iterateCountingEntityStore struct {
	spi.EntityStore
	scans *atomic.Int64
}

func (s *iterateCountingEntityStore) Iterate(ctx context.Context, ref spi.ModelRef, filter spi.Filter, opts spi.IterateOptions) (spi.Iterator, error) {
	s.scans.Add(1)
	return s.EntityStore.Iterate(ctx, ref, filter, opts)
}

// typedDescriptor is a locked descriptor declaring each field with one type.
func typedDescriptor(t *testing.T, ref spi.ModelRef, fields map[string]schema.DataType) *spi.ModelDescriptor {
	t.Helper()
	node := schema.NewObjectNode()
	for name, dt := range fields {
		node.SetChild(name, schema.NewLeafNode(dt))
	}
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	return &spi.ModelDescriptor{Ref: ref, State: spi.ModelLocked, Schema: raw}
}

// runPhasedJob submits `$.n EQUALS 7` on a model whose submit schema declares
// n INTEGER, with ms's run phase serving the run, over one stored entity with
// n = 7. It returns the job's terminal status and the scans the job made.
func runPhasedJob(t *testing.T, ref spi.ModelRef, ms *phasedModelStore) (search.SearchJobStatus, int64) {
	t.Helper()
	base := memory.NewStoreFactory()
	t.Cleanup(func() { base.Close() })

	ctx := tenantCtx("tenant-async-run-schema")
	spitest.EnsureLockedModel(t, base, ctx, ref) // the entity store needs it; the fake serves the schema
	saveEntity(t, ctx, base, ref, "e1", []byte(`{"n":7}`))

	scans := &atomic.Int64{}
	factory := &iterateCountingFactory{StoreFactory: base, ms: ms, scans: scans}
	realAsync, err := base.AsyncSearchStore(context.Background())
	if err != nil {
		t.Fatalf("AsyncSearchStore: %v", err)
	}
	pool := search.NewWorkerPool(2, 8)
	t.Cleanup(func() { pool.Drain(context.Background()) })
	svc := search.NewSearchService(factory, common.NewTestUUIDGenerator(),
		&runOnCreateStore{AsyncSearchStore: realAsync, ms: ms},
		newTestConsistency(t, factory), platformclock.Real()).WithAsyncPool(pool)

	cond := &predicate.SimpleCondition{JsonPath: "$.n", OperatorType: "EQUALS", Value: json.Number("7")}
	jobID, err := svc.SubmitAsync(ctx, ref, cond, search.SearchOptions{Limit: 10})
	if err != nil {
		t.Fatalf("SubmitAsync: %v", err)
	}
	return pollUntilTerminal(t, svc, ctx, jobID, 5*time.Second), scans.Load()
}

func TestAsyncSearchJob_RunSchemaRefusesAfterRefresh_FailsWithTypeMismatch(t *testing.T) {
	ref := spi.ModelRef{EntityName: "asyncrunrefuses", ModelVersion: "1"}
	asText := typedDescriptor(t, ref, map[string]schema.DataType{"n": schema.String})
	ms := &phasedModelStore{
		submit:    typedDescriptor(t, ref, map[string]schema.DataType{"n": schema.Integer}),
		runCached: asText,
		fresh:     asText,
	}

	status, scans := runPhasedJob(t, ref, ms)

	if status.Status != "FAILED" {
		t.Fatalf("job %s with %d result(s), want FAILED: the run's schema gives the operand no type",
			status.Status, status.Total)
	}
	if !strings.HasPrefix(status.FailureReason, common.ErrCodeConditionTypeMismatch+":") {
		t.Errorf("failure reason %q, want the %s refusal", status.FailureReason, common.ErrCodeConditionTypeMismatch)
	}
	if !strings.Contains(status.FailureReason, "$.n") {
		t.Errorf("failure reason %q does not name the field", status.FailureReason)
	}
	if got := ms.RunRefreshes(); got != 1 {
		t.Errorf("the run refreshed %d times, want 1: a refusal is decided on a refreshed schema", got)
	}
	if scans != 0 {
		t.Errorf("the job scanned %d times for a condition its schema refuses, want 0", scans)
	}
}

func TestAsyncSearchJob_RunSchemaStale_RefreshesAndSucceeds(t *testing.T) {
	ref := spi.ModelRef{EntityName: "asyncrunstale", ModelVersion: "1"}
	asNumber := typedDescriptor(t, ref, map[string]schema.DataType{"n": schema.Integer})
	ms := &phasedModelStore{
		submit:    asNumber,
		runCached: typedDescriptor(t, ref, map[string]schema.DataType{"n": schema.String}),
		fresh:     asNumber,
	}

	status, _ := runPhasedJob(t, ref, ms)

	if status.Status != "SUCCESSFUL" || status.Total != 1 {
		t.Fatalf("job %s with %d result(s) (reason %q), want SUCCESSFUL with 1: the refreshed schema admits the operand",
			status.Status, status.Total, status.FailureReason)
	}
	if got := ms.RunRefreshes(); got != 1 {
		t.Errorf("the run refreshed %d times, want 1", got)
	}
}

func TestAsyncSearchJob_RunSchemaAdmits_NoRefresh(t *testing.T) {
	ref := spi.ModelRef{EntityName: "asyncrunadmits", ModelVersion: "1"}
	asNumber := typedDescriptor(t, ref, map[string]schema.DataType{"n": schema.Integer})
	ms := &phasedModelStore{submit: asNumber, runCached: asNumber, fresh: asNumber}

	status, _ := runPhasedJob(t, ref, ms)

	if status.Status != "SUCCESSFUL" || status.Total != 1 {
		t.Fatalf("job %s with %d result(s) (reason %q), want SUCCESSFUL with 1",
			status.Status, status.Total, status.FailureReason)
	}
	if got := ms.RunRefreshes(); got != 0 {
		t.Errorf("the run refreshed %d times for a condition its cached schema admits, want 0", got)
	}
}
