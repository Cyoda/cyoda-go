package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// runnerProbePlugin is the memory plugin whose factory keeps the async search
// runner it is given and, in Start, prepares a job with it, as a store that
// runs its own jobs may from Start on.
type runnerProbePlugin struct {
	mu       sync.Mutex
	runner   spi.AsyncSearchRunner
	startErr error
	started  bool
}

func (*runnerProbePlugin) Name() string { return "async-runner-probe" }

func (p *runnerProbePlugin) NewFactory(ctx context.Context, getenv func(string) string, opts ...spi.FactoryOption) (spi.StoreFactory, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runner = spi.ApplyFactoryOptions(opts).AsyncSearchRunner()
	return &runnerProbeFactory{StoreFactory: memory.NewStoreFactory(), plugin: p}, nil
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
