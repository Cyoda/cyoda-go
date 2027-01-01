package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"

	"github.com/google/uuid"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/health"
)

// prepareAsyncScan is the core every async job runs before its scan, on every
// store: the engine's executor (runAsyncJob) and a store that runs its own
// jobs (AsyncSearchRunner.PrepareJob). It holds cond to the model as the node
// reads it for the tenant of ctx, with one refresh if that read refuses it, as
// a request is held (validateConditionOn); a refusal is the request's error,
// with its 400 code. It translates cond on the fields it was accepted on,
// which a condition accepted at submission always does, since a schema only
// widens after locking: a translate failure is a server-side failure. It
// returns the order to scan by: orderBy, or, when that is empty, the engine's
// canonical entity-id order, which Iterate does not apply by itself.
//
// A schema that cannot be read or refreshed is a server-side failure: without
// the fields, every data leaf declares no type, and the job would report an
// outage as a fault of the client's condition.
func prepareAsyncScan(ctx context.Context, factory spi.StoreFactory, modelRef spi.ModelRef, cond predicate.Condition, orderBy []spi.OrderSpec) (spi.Filter, []spi.OrderSpec, error) {
	read, err := validateConditionOn(ctx, factory, modelRef, cond)
	if err != nil {
		return spi.Filter{}, nil, err
	}
	filter, err := spi.ConditionToFilter(cond, read.fields)
	if err != nil {
		return spi.Filter{}, nil, common.Internal("failed to translate search condition", err)
	}
	if len(orderBy) == 0 {
		orderBy = []spi.OrderSpec{{Source: spi.SourceMeta, Path: "id"}}
	}
	return filter, orderBy, nil
}

// AsyncSearchRunner is the engine's spi.AsyncSearchRunner: it prepares and
// words the async jobs of a store that runs its own jobs
// (spi.SelfExecutingSearchStore), by the rules the engine's own executor
// follows, so every backend refuses, translates, orders and words a failure
// alike.
//
// It is built before the storage factory, given to it with
// spi.WithAsyncSearchRunner, and bound to the caching store factory and the
// health latch before the factory's Start. A store takes no job before Start,
// so a bound runner is the only one a conforming store calls.
type AsyncSearchRunner struct {
	bound atomic.Pointer[runnerBinding]
}

// runnerBinding is what a runner reads a job's model through and trips on a
// recovered panic.
type runnerBinding struct {
	factory spi.StoreFactory
	latch   *health.Latch
}

var _ spi.AsyncSearchRunner = (*AsyncSearchRunner)(nil)

// NewAsyncSearchRunner returns an unbound runner.
func NewAsyncSearchRunner() *AsyncSearchRunner { return &AsyncSearchRunner{} }

// Bind gives the runner the caching store factory it reads models through
// and the health latch it trips on a recovered panic.
func (r *AsyncSearchRunner) Bind(factory spi.StoreFactory, latch *health.Latch) {
	r.bound.Store(&runnerBinding{factory: factory, latch: latch})
}

// PrepareJob prepares a job of tenant for its scan, from its stored condition
// and options. It reads the model under a system context for tenant, as the
// search reaper and the scheduler read a tenant's data with no client request,
// and reads no other tenant's model. It decodes the stored job as the reclaim
// path does (decodeStoredJob), runs prepareAsyncScan and prepares the filter.
//
// A refusal is an engine error carrying its 400 code. A stored job that does
// not decode, an empty tenant and an unbound runner are defects: a server
// error, ticketed when it is recorded. A panic is recovered here as the
// engine's executor recovers one: its value and stack logged under a ticket,
// the health latch tripped, and a server error under that ticket returned.
func (r *AsyncSearchRunner) PrepareJob(ctx context.Context, tenant spi.TenantID, model spi.ModelRef, condition, searchOpts json.RawMessage) (job spi.PreparedJob, err error) {
	b := r.bound.Load()
	if b == nil {
		return spi.PreparedJob{}, common.Internal("async search runner used before it was bound", nil)
	}
	if tenant == "" {
		return spi.PreparedJob{}, common.Internal("async search job has no tenant", nil)
	}
	defer func() {
		if rec := recover(); rec != nil {
			ticket := uuid.New().String()
			slog.Error("panic recovered while preparing an async search job", "pkg", "search",
				"tenant", tenant, "model", model, "ticket", ticket, "err", fmt.Errorf("panic: %v", rec),
				"stack", string(debug.Stack()))
			// The same latch the doors and the engine's executor trip: this
			// is the same engine code, so the node's state is unverified.
			b.latch.Trip()
			job, err = spi.PreparedJob{}, common.Internal("panic while preparing an async search job", nil).WithTicket(ticket)
		}
	}()

	cond, _, orderBy, decErr := decodeStoredJob(&spi.SearchJob{Condition: condition, SearchOpts: searchOpts})
	if decErr != nil {
		return spi.PreparedJob{}, common.Internal("failed to decode stored search job", decErr)
	}
	sysCtx := spi.WithUserContext(ctx, common.SystemUserContextValue(tenant))
	filter, order, err := prepareAsyncScan(sysCtx, b.factory, model, cond, orderBy)
	if err != nil {
		return spi.PreparedJob{}, err
	}
	prepared, err := spi.Prepare(filter)
	if err != nil {
		if appErr := ClassifyStoreQueryError(err); appErr != nil {
			return spi.PreparedJob{}, appErr
		}
		return spi.PreparedJob{}, common.Internal("failed to prepare search condition", err)
	}
	return spi.PreparedJob{Filter: filter, Prepared: prepared, OrderBy: order}, nil
}

// FailureReason returns the reason to record for jobID, failed with err, and
// logs the failure once (jobReason). Only engine text is recorded: an engine
// error as it is, the store's async search ceiling as the ceiling text, a
// result-count limit as SEARCH_RESULT_LIMIT, a storage outage as
// STORAGE_UNAVAILABLE, and a recovered panic (spi.ErrRecoveredPanic) as a
// ticketed server error, with the health latch tripped. Anything else — a
// kernel sentinel a plugin built itself included — is a ticketed server
// error: the plugin's text reaches the log, never the reason.
func (r *AsyncSearchRunner) FailureReason(_ context.Context, jobID string, err error) string {
	return jobReason(jobID, err, func(err error) *common.AppError {
		switch {
		case errors.Is(err, spi.ErrSearchResultLimitExceeded):
			return resultLimitExceeded(err)
		case errors.Is(err, spi.ErrRecoveredPanic):
			r.latch().Trip()
			return common.InternalWithCode(common.ErrCodeServerError, "async search shard panicked", err)
		}
		if outage := common.StorageUnavailable(err); outage != nil {
			return outage
		}
		return common.InternalWithCode(common.ErrCodeServerError, "async search failed", err)
	})
}

// latch is the bound health latch, nil (which Trip ignores) while unbound.
func (r *AsyncSearchRunner) latch() *health.Latch {
	if b := r.bound.Load(); b != nil {
		return b.latch
	}
	return nil
}
