package callout

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	"github.com/cyoda/cyoda-go/internal/cluster/dispatch"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// The tests here run on synctest's clock: a pause takes exactly its length, and
// whatever does not wait takes no time at all.

// endpointTry scripts one try of an endpoint. A nil open is ready at once.
type endpointTry struct {
	open    func(ctx context.Context) error
	deliver func(ctx context.Context, ce *cepb.CloudEvent) internalgrpc.Delivery
}

// scriptedEndpoint is one endpoint and its dialer: each try takes the next
// script, and the last one repeats.
type scriptedEndpoint struct {
	mu     sync.Mutex
	script []endpointTry
	opened []time.Time
	passes []string
}

func (s *scriptedEndpoint) Open(ctx context.Context, _ *internalgrpc.Endpoint) (internalgrpc.EndpointStream, error) {
	try := func() endpointTry {
		s.mu.Lock()
		defer s.mu.Unlock()
		try := s.script[min(len(s.opened), len(s.script)-1)]
		s.opened = append(s.opened, time.Now())
		return try
	}()
	if try.open != nil {
		if err := try.open(ctx); err != nil {
			return nil, err
		}
	}
	return &scriptedStream{endpoint: s, try: try}, nil
}

func (s *scriptedEndpoint) tries() int { return len(s.openedAt()) }

func (s *scriptedEndpoint) openedAt() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.opened)
}

func (s *scriptedEndpoint) passesSeen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.passes)
}

type scriptedStream struct {
	endpoint *scriptedEndpoint
	try      endpointTry
}

func (s *scriptedStream) Deliver(ctx context.Context, ce *cepb.CloudEvent, pass string) internalgrpc.Delivery {
	func() {
		s.endpoint.mu.Lock()
		defer s.endpoint.mu.Unlock()
		s.endpoint.passes = append(s.endpoint.passes, pass)
	}()
	return s.try.deliver(ctx, ce)
}

func (*scriptedStream) Close() {}

// useEndpoint gives the owner one endpoint of tenantA with the tag "x".
func (e *env) useEndpoint(script ...endpointTry) *scriptedEndpoint {
	s := &scriptedEndpoint{script: script}
	e.owner.local.UseEndpoints([]*internalgrpc.Endpoint{{Name: "orders", TenantID: tenantA, Tags: []string{"x"}}}, s)
	return s
}

// down is an endpoint that cannot be connected to; the attempt takes d.
func down(d time.Duration) endpointTry {
	return endpointTry{open: func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return errors.New("connection refused")
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
}

// endsAs is an endpoint that takes the work and ends the try as del.
func endsAs(del internalgrpc.Delivery) endpointTry {
	return endpointTry{deliver: func(context.Context, *cepb.CloudEvent) internalgrpc.Delivery { return del }}
}

// endpointAnswers answers a processor or a function callout.
func endpointAnswers(t *testing.T, by string) endpointTry {
	return endpointTry{deliver: func(_ context.Context, ce *cepb.CloudEvent) internalgrpc.Delivery {
		_, payload, err := internalgrpc.ParseCloudEvent(ce)
		if err != nil {
			t.Errorf("ParseCloudEvent: %v", err)
			return internalgrpc.Delivery{Lost: true}
		}
		var request struct {
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal(payload, &request); err != nil {
			t.Errorf("request payload: %v", err)
			return internalgrpc.Delivery{Lost: true}
		}
		body := `"payload":{"data":{"by":"` + by + `"}}`
		if ce.Type == internalgrpc.EntityFunctionCalculationRequest {
			body = `"resultKind":"Schedule","result":{"by":"` + by + `"}`
		}
		return internalgrpc.Delivery{Answer: &cepb.CloudEvent{
			Id: "a", Source: "cnode", SpecVersion: "1.0", Type: strings.Replace(ce.Type, "Request", "Response", 1),
			Data: &cepb.CloudEvent_TextData{TextData: `{"requestId":"` + request.RequestID + `",` + body + `}`},
		}}
	}}
}

// runProcessor makes a processor callout and returns the data; idempotent is its author's
// declaration.
func (e *env) runProcessor(ctx context.Context, idempotent bool) (string, error) {
	entity, err := e.owner.DispatchProcessor(ctx, testEntity(), processorDef("x", "", idempotent), "wf1", "t1", "tx-1")
	if err != nil {
		return "", err
	}
	return string(entity.Data), nil
}

// wantElapsed checks how long the callout took on synctest's clock.
func wantElapsed(t *testing.T, start time.Time, want time.Duration) {
	t.Helper()
	if got := time.Since(start); got != want {
		t.Errorf("the callout took %s, want %s", got, want)
	}
}

func TestLoop_PeerAskedBeforeEndpointIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, ReadyTimeout: 20 * time.Second})
		router := newScriptedRouter("node-b")
		router.script("node-b", peerAnswers("node-b"))
		e.owner.peers = router
		ep := e.useEndpoint(down(0))
		start := time.Now()

		by, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if err != nil || by != "node-b" {
			t.Fatalf("answered by %q, err %v; want the peer", by, err)
		}
		if ep.tries() != 1 {
			t.Errorf("the endpoint was tried %d times, want 1", ep.tries())
		}
		wantElapsed(t, start, 0)
	})
}

func TestLoop_NoneAsksNoPeerAfterAFailedTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, Patience: 5 * time.Second, ReadyTimeout: 20 * time.Second})
		router := newScriptedRouter("node-b")
		router.script("node-b", peerAnswers("node-b"))
		e.owner.peers = router
		ep := e.useEndpoint(down(0))
		start := time.Now()

		_, err := e.dispatchFunction(userCtx(tenantA), "x", "NONE")

		if got := appErrOf(t, err); got.Code != common.ErrCodeComputeMemberDisconnected {
			t.Errorf("code = %s, want the try's own", got.Code)
		}
		if ep.tries() != 1 || len(router.made()) != 0 {
			t.Errorf("%d tries and %d hand-overs, want one try and no hand-over", ep.tries(), len(router.made()))
		}
		wantElapsed(t, start, 0)
	})
}

// Nothing was handed off, so even a processor that must not run twice is given
// to the endpoint again.
func TestLoop_EndpointRetriedAfterPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, ReadyTimeout: 20 * time.Second})
		undelivered := endsAs(internalgrpc.Delivery{NotDelivered: true})
		ep := e.useEndpoint(undelivered, undelivered, undelivered, endpointAnswers(t, "orders"))
		ctx, stats := contract.WithCalloutStats(userCtx(tenantA))

		data, err := e.runProcessor(ctx, false)

		if err != nil || !strings.Contains(data, "orders") {
			t.Fatalf("data = %s, err %v; want the endpoint's answer", data, err)
		}
		opened := ep.openedAt()
		if len(opened) != 4 {
			t.Fatalf("%d tries, want 4", len(opened))
		}
		for i, want := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second} {
			if gap := opened[i+1].Sub(opened[i]); gap != want {
				t.Errorf("pause %d = %s, want %s", i+1, gap, want)
			}
		}
		var last uint32
		for i, pass := range ep.passesSeen() {
			major := claimsOf(t, e, pass).Major
			if major <= last {
				t.Errorf("try %d has the fencing number %d after %d, want a higher one", i+1, major, last)
			}
			last = major
		}
		if stats.Waited != 0 {
			t.Errorf("Waited = %s, want 0: a pause is not a wait for a cnode to exist", stats.Waited)
		}
	})
}

// Peers are asked again in the pass after a pause, and a peer's failure does not
// keep the endpoint from its next try.
func TestLoop_PeersAskedAgainAfterThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 4, ReadyTimeout: 20 * time.Second})
		router := newScriptedRouter("node-b")
		router.script("node-b", losesTheAnswer(1), peerAnswers("node-b"))
		e.owner.peers = router
		ep := e.useEndpoint(down(0))
		start := time.Now()

		by, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if err != nil || by != "node-b" {
			t.Fatalf("answered by %q, err %v; want the peer in the second pass", by, err)
		}
		if ep.tries() != 2 {
			t.Errorf("the endpoint was tried %d times, want once in each pass", ep.tries())
		}
		wantElapsed(t, start, 250*time.Millisecond)
	})
}

func TestLoop_PauseDoesNotUsePatience(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, Patience: 0, ReadyTimeout: 20 * time.Second})
		ep := e.useEndpoint(down(0), endpointAnswers(t, "orders"))

		by, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if err != nil || by != "orders" || ep.tries() != 2 {
			t.Fatalf("answered by %q after %d tries, err %v; want the endpoint's second try", by, ep.tries(), err)
		}
	})
}

// A cnode that comes or goes does not cut the pause short.
func TestLoop_AMemberChangeDoesNotEndThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, Patience: 5 * time.Second, ReadyTimeout: 20 * time.Second})
		e.useEndpoint(down(0))
		time.AfterFunc(100*time.Millisecond, func() { e.attach(t, "m-1", tenantA, "x", answers("m-1")) })
		start := time.Now()

		by, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if err != nil || by != "m-1" {
			t.Fatalf("answered by %q, err %v; want the cnode that attached", by, err)
		}
		wantElapsed(t, start, 250*time.Millisecond)
	})
}

func TestLoop_NoAnswerNotRepeatSafeStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, Patience: 5 * time.Second, ReadyTimeout: 20 * time.Second})
		ep := e.useEndpoint(endsAs(internalgrpc.Delivery{Lost: true}))
		start := time.Now()

		_, err := e.runProcessor(userCtx(tenantA), false)

		if got := appErrOf(t, err); got.Code != common.ErrCodeComputeMemberDisconnected {
			t.Errorf("code = %s, want the try's own", got.Code)
		}
		if contract.ProvesNoHandOff(err) {
			t.Error("the error claims that nothing was handed off")
		}
		if ep.tries() != 1 {
			t.Errorf("%d tries, want 1: the processor may have run", ep.tries())
		}
		wantElapsed(t, start, 0)
	})
}

// No try is left after the last one, so no pause follows it.
func TestLoop_TriesUsedUpEndsWithoutAPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 1, Patience: 5 * time.Second, ReadyTimeout: 20 * time.Second})
		ep := e.useEndpoint(down(0))
		start := time.Now()

		_, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if got := appErrOf(t, err); got.Code != common.ErrCodeCalloutFailed || ep.tries() != 2 {
			t.Errorf("code = %s after %d tries, want CALLOUT_FAILED after 2", got.Code, ep.tries())
		}
		wantElapsed(t, start, 250*time.Millisecond)
	})
}

// The ready budget is one for the callout. Used up, it ends the callout with
// what the tries reported, at once: the patience is not waited out.
func TestLoop_BudgetUsedUpStops(t *testing.T) {
	const patience = 5 * time.Second
	t.Run("in the first pass", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, Config{FixedNumRetries: 3, Patience: patience, ReadyTimeout: time.Second})
			ep := e.useEndpoint(down(time.Minute))
			start := time.Now()

			_, err := e.dispatchFunction(userCtx(tenantA), "x", "")

			if got := appErrOf(t, err); got.Code != common.ErrCodeDispatchTimeout || errors.Is(err, contract.ErrNoMatchingMember) {
				t.Errorf("err = %v, want the try's DISPATCH_TIMEOUT", err)
			}
			if ep.tries() != 1 {
				t.Errorf("%d tries, want 1", ep.tries())
			}
			wantElapsed(t, start, time.Second)
		})
	})
	t.Run("after the peers were asked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, Config{FixedNumRetries: 3, Patience: patience, ReadyTimeout: time.Second})
			router := newScriptedRouter("node-b")
			router.script("node-b", peerAnswers("node-b"))
			e.owner.peers = router
			ep := e.useEndpoint(down(time.Minute))
			start := time.Now()

			by, err := e.dispatchFunction(userCtx(tenantA), "x", "")

			if err != nil || by != "node-b" || ep.tries() != 1 {
				t.Errorf("answered by %q after %d tries of the endpoint, err %v; want the peer after 1", by, ep.tries(), err)
			}
			wantElapsed(t, start, time.Second)
		})
	})
	t.Run("over several passes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, Config{FixedNumRetries: 9, Patience: patience, ReadyTimeout: time.Second})
			ep := e.useEndpoint(down(400 * time.Millisecond))
			start := time.Now()

			_, err := e.dispatchFunction(userCtx(tenantA), "x", "")

			var failure *contract.CalloutFailure
			if !errors.As(err, &failure) || failure.Code != common.ErrCodeCalloutFailed || len(failure.Attempts) != 3 {
				t.Errorf("err = %v, want CALLOUT_FAILED with three attempts", err)
			}
			if ep.tries() != 3 {
				t.Errorf("%d tries, want 3", ep.tries())
			}
			// 400 ms, 400 ms and the 200 ms left, and the two pauses between them.
			wantElapsed(t, start, time.Second+750*time.Millisecond)
		})
	})
}

func TestLoop_CallerGoneDuringPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, Patience: 5 * time.Second, ReadyTimeout: 20 * time.Second})
		ep := e.useEndpoint(down(0))
		ctx, cancel := context.WithCancel(userCtx(tenantA))
		defer cancel()
		time.AfterFunc(100*time.Millisecond, cancel)
		start := time.Now()

		_, err := e.dispatchFunction(ctx, "x", "")

		if !errors.Is(err, common.ErrClientGone) || !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want the caller's departure", err)
		}
		if ep.tries() != 1 {
			t.Errorf("%d tries, want 1", ep.tries())
		}
		wantElapsed(t, start, 100*time.Millisecond)
	})
}

// The deadline can pass during a pause when a hand-over took longer than it was
// allowed: the callout then reports its attempts.
func TestLoop_DeadlineDuringPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := Config{FixedNumRetries: 3, ReadyTimeout: time.Second}
		deadline := MaxDuration(4, limitMs*time.Millisecond, 0, 0, cfg.ReadyTimeout, true)
		e := newEnv(t, cfg)
		router := newScriptedRouter("node-b")
		router.script("node-b", func(context.Context) dispatch.HandOverAnswer {
			time.Sleep(deadline - 100*time.Millisecond)
			return lostAnswer(1)
		})
		e.owner.peers = router
		ep := e.useEndpoint(down(0))
		start := time.Now()

		_, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if got := appErrOf(t, err); got.Code != common.ErrCodeCalloutFailed || ep.tries() != 1 {
			t.Errorf("code = %s after %d tries of the endpoint, want CALLOUT_FAILED after 1", got.Code, ep.tries())
		}
		wantElapsed(t, start, deadline)
	})
}

// Each part of the deadline an endpoint adds is needed: the ready budget is
// all but used up, every answer limit too, and the last try still answers.
func TestLoop_DeadlineLeavesRoomForReadyAndPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = limitMs * time.Millisecond
		almostReady := func(context.Context) error { time.Sleep(time.Second - time.Millisecond); return nil }
		silent := endpointTry{open: almostReady, deliver: func(ctx context.Context, _ *cepb.CloudEvent) internalgrpc.Delivery {
			<-ctx.Done()
			return internalgrpc.Delivery{}
		}}
		reply := endpointAnswers(t, "orders").deliver
		last := endpointTry{open: almostReady, deliver: func(ctx context.Context, ce *cepb.CloudEvent) internalgrpc.Delivery {
			time.Sleep(limit - time.Millisecond)
			if ctx.Err() != nil {
				return internalgrpc.Delivery{}
			}
			return reply(ctx, ce)
		}}
		e := newEnv(t, Config{FixedNumRetries: 3, ReadyTimeout: 4 * time.Second})
		ep := e.useEndpoint(silent, silent, silent, last)

		by, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if err != nil || by != "orders" || ep.tries() != 4 {
			t.Errorf("answered by %q after %d tries, err %v; want the fourth try's answer", by, ep.tries(), err)
		}
	})
}

// A NotDelivered try proves that the work reached no application.
func TestLoop_NotDeliveredCarriesNoHandOffProof(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, Config{FixedNumRetries: 3, ReadyTimeout: 20 * time.Second})
		ep := e.useEndpoint(endsAs(internalgrpc.Delivery{NotDelivered: true}))

		_, err := e.dispatchFunction(userCtx(tenantA), "x", "")

		if got := appErrOf(t, err); got.Code != common.ErrCodeCalloutFailed || ep.tries() != 4 {
			t.Errorf("code = %s after %d tries, want CALLOUT_FAILED after 4", got.Code, ep.tries())
		}
		if !contract.ProvesNoHandOff(err) {
			t.Error("the error does not prove that nothing was handed off")
		}
	})
}

// A callout no endpoint matches keeps its deadline and its passes, whether or
// not the owner has endpoints.
func TestLoop_WithoutEndpointsUnchanged(t *testing.T) {
	for name, useEndpoints := range map[string]bool{"none configured": false, "none matches": true} {
		setUp := func(t *testing.T, cfg Config) *env {
			e := newEnv(t, cfg)
			if useEndpoints {
				e.useEndpoint(down(0))
			}
			return e
		}
		t.Run(name+"/deadline", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const patience, allowance = 5 * time.Second, 30 * time.Second
				e := setUp(t, Config{FixedNumRetries: 3, Patience: patience, HandoverAllowance: allowance, ReadyTimeout: 20 * time.Second})
				var deadline time.Time
				router := newScriptedRouter("node-b", "node-c")
				router.script("node-b", hangs())
				// The second hand-over may take less than its own allowance: the
				// callout's deadline comes first.
				router.script("node-c", func(ctx context.Context) dispatch.HandOverAnswer {
					deadline, _ = ctx.Deadline()
					return peerAnswers("node-c")(ctx)
				})
				e.owner.peers = router
				start := time.Now()

				if by, err := e.dispatchFunction(userCtx(tenantA), "y", ""); err != nil || by != "node-c" {
					t.Fatalf("answered by %q, err %v; want node-c", by, err)
				}
				if got, want := deadline.Sub(start), 4*limitMs*time.Millisecond+patience+allowance; got != want {
					t.Errorf("the callout may take %s, want %s", got, want)
				}
			})
		})
		t.Run(name+"/passes", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const patience = 5 * time.Second
				e := setUp(t, Config{FixedNumRetries: 3, Patience: patience, ReadyTimeout: 20 * time.Second})
				router := newScriptedRouter("node-b")
				router.script("node-b", losesTheAnswer(1), losesTheAnswer(1))
				e.owner.peers = router
				ctx, stats := contract.WithCalloutStats(userCtx(tenantA))
				start := time.Now()

				_, err := e.dispatchFunction(ctx, "y", "")

				if got := appErrOf(t, err); got.Code != common.ErrCodeDispatchForwardFailed {
					t.Errorf("code = %s, want the only attempt's", got.Code)
				}
				if calls := router.made(); len(calls) != 1 {
					t.Errorf("%d hand-overs, want 1: no change, no further pass", len(calls))
				}
				if stats.Waited != patience {
					t.Errorf("Waited = %s, want the patience", stats.Waited)
				}
				wantElapsed(t, start, patience)
			})
		})
	}
}

// A closed dialer means that this pnode is stopping: the callout ends at once,
// without a pause and without a peer.
func TestLoop_DialerClosedEndsTheCallout(t *testing.T) {
	for name, try := range map[string]endpointTry{
		"not ready":      {open: func(context.Context) error { return internalgrpc.ErrDialerClosed }},
		"after the work": endsAs(internalgrpc.Delivery{Lost: true, Closed: true}),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, Config{FixedNumRetries: 3, Patience: 5 * time.Second, ReadyTimeout: 20 * time.Second})
				router := newScriptedRouter("node-b")
				router.script("node-b", peerAnswers("node-b"))
				e.owner.peers = router
				ep := e.useEndpoint(try)
				start := time.Now()

				if by, err := e.dispatchFunction(userCtx(tenantA), "x", ""); err == nil {
					t.Errorf("answered by %q, want a failure", by)
				}
				if ep.tries() != 1 || len(router.made()) != 0 {
					t.Errorf("%d tries and %d hand-overs, want one try and no hand-over", ep.tries(), len(router.made()))
				}
				wantElapsed(t, start, 0)
			})
		})
	}
}
