package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// runnerProbePlugin is the memory plugin whose factory keeps the async search
// runner it is given and, in Start, prepares a job with it, as a store that
// runs its own jobs may from Start on.
type runnerProbePlugin struct {
	mu       sync.Mutex
	runner   spi.AsyncSearchRunner
	factory  *runnerProbeFactory
	startErr error
	started  bool
}

func (*runnerProbePlugin) Name() string { return "async-runner-probe" }

func (p *runnerProbePlugin) NewFactory(ctx context.Context, getenv func(string) string, opts ...spi.FactoryOption) (spi.StoreFactory, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runner = spi.ApplyFactoryOptions(opts).AsyncSearchRunner()
	p.factory = &runnerProbeFactory{StoreFactory: memory.NewStoreFactory(), plugin: p}
	p.started = false
	return p.factory, nil
}

type runnerProbeFactory struct {
	*memory.StoreFactory
	plugin *runnerProbePlugin
}

func (f *runnerProbeFactory) Start(ctx context.Context) error {
	p := f.plugin
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started = true
	if p.runner == nil {
		return nil
	}
	cond := json.RawMessage(`{"type":"simple","jsonPath":"$.n","operatorType":"EQUALS","value":7}`)
	_, p.startErr = p.runner.PrepareJob(ctx, "probe-tenant", spi.ModelRef{EntityName: "probe", ModelVersion: "1"}, cond, json.RawMessage(`{"limit":10}`))
	return nil
}

var runnerProbe = &runnerProbePlugin{}

func init() { spi.Register(runnerProbe) }

// The engine gives the storage factory its async search runner, and binds it
// before Start: a runner called from Start reads the model store, here
// answering that the probe tenant has no such model, instead of refusing as
// an unbound runner.
func TestApp_AsyncSearchRunnerGivenAndBoundBeforeStart(t *testing.T) {
	cfg := app.DefaultConfig()
	cfg.StorageBackend = runnerProbe.Name()
	a := app.New(cfg)
	t.Cleanup(func() { _ = a.Close() })

	runnerProbe.mu.Lock()
	defer runnerProbe.mu.Unlock()
	if runnerProbe.runner == nil {
		t.Fatal("the storage factory was given no async search runner")
	}
	if !runnerProbe.started {
		t.Fatal("the probe factory was not started")
	}
	var appErr *common.AppError
	if !errors.As(runnerProbe.startErr, &appErr) || appErr.Status != http.StatusNotFound || appErr.Code != common.ErrCodeModelNotFound {
		t.Fatalf("PrepareJob in Start = %v, want 404 %s from a bound runner", runnerProbe.startErr, common.ErrCodeModelNotFound)
	}
}

// newProbeApp builds an app on the probe plugin and returns it with the
// runner and the raw factory the plugin was given and built.
func newProbeApp(t *testing.T) (*app.App, spi.AsyncSearchRunner, spi.StoreFactory) {
	t.Helper()
	cfg := app.DefaultConfig()
	cfg.StorageBackend = runnerProbe.Name()
	a := app.New(cfg)
	t.Cleanup(func() { _ = a.Close() })
	runnerProbe.mu.Lock()
	defer runnerProbe.mu.Unlock()
	if runnerProbe.runner == nil {
		t.Fatal("the storage factory was given no async search runner")
	}
	return a, runnerProbe.runner, runnerProbe.factory
}

// A panic a self-executing store recovers marks this node unverified: the
// runner trips the app's own health latch, so the node fails readiness.
func TestApp_AsyncSearchRunnerTripsTheAppsHealthLatch(t *testing.T) {
	a, runner, _ := newProbeApp(t)
	if err := a.ReadinessCheck(); err != nil {
		t.Fatalf("before the panic: ReadinessCheck() = %v, want nil", err)
	}
	runner.FailureReason(context.Background(), "job-1", fmt.Errorf("shard 2: %w", spi.ErrRecoveredPanic))
	if err := a.ReadinessCheck(); err == nil {
		t.Fatal("after a recovered shard panic: ReadinessCheck() = nil, want the node unready")
	}
}

// saveProbeModel saves a locked model declaring n with dt straight into the
// plugin's store, as another node's write reaches it: this app's model cache
// is not told.
func saveProbeModel(t *testing.T, raw spi.StoreFactory, ctx context.Context, ref spi.ModelRef, dt schema.DataType) {
	t.Helper()
	node := schema.NewObjectNode()
	node.SetChild("n", schema.NewLeafNode(dt))
	sch, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	ms, err := raw.ModelStore(ctx)
	if err != nil {
		t.Fatalf("ModelStore: %v", err)
	}
	if err := ms.Save(ctx, &spi.ModelDescriptor{Ref: ref, State: spi.ModelLocked, Schema: sch}); err != nil {
		t.Fatalf("Save model: %v", err)
	}
}

// The runner reads models through the app's caching store factory: when the
// node's cached copy refuses an operand, PrepareJob refreshes it once, and the
// refreshed model is what the app's own model reads see afterwards.
func TestApp_AsyncSearchRunnerRefreshesTheAppsModelCache(t *testing.T) {
	a, runner, raw := newProbeApp(t)
	const tenant = spi.TenantID("wiring-tenant")
	ctx := ctxWithTenant(tenant)
	ref := spi.ModelRef{EntityName: "wired", ModelVersion: "1"}

	saveProbeModel(t, raw, ctx, ref, schema.String)
	readDeclared := func() string {
		t.Helper()
		ms, err := a.StoreFactory().ModelStore(ctx)
		if err != nil {
			t.Fatalf("ModelStore: %v", err)
		}
		d, err := ms.Get(ctx, ref)
		if err != nil {
			t.Fatalf("Get model: %v", err)
		}
		return string(d.Schema)
	}
	cachedString := readDeclared() // the app caches the [STRING] model

	saveProbeModel(t, raw, ctx, ref, schema.Integer) // another node widens it
	if readDeclared() != cachedString {
		t.Fatal("the app's model read is not cached: the test cannot tell a refresh from a miss")
	}

	cond := json.RawMessage(`{"type":"simple","jsonPath":"$.n","operatorType":"EQUALS","value":7}`)
	job, err := runner.PrepareJob(context.Background(), tenant, ref, cond, json.RawMessage(`{"limit":10}`))
	if err != nil {
		t.Fatalf("PrepareJob: %v, want the refreshed model to admit the number", err)
	}
	if len(job.Filter.Declared) != 1 || job.Filter.Declared[0] != spi.Integer {
		t.Errorf("declared %v, want the refreshed INTEGER", job.Filter.Declared)
	}
	if readDeclared() == cachedString {
		t.Error("the app still reads the stale model: PrepareJob did not refresh it through the app's model cache")
	}
}
