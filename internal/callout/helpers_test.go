package callout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	"github.com/cyoda/cyoda-go/internal/cluster/token"
	"github.com/cyoda/cyoda-go/internal/common"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	"github.com/cyoda/cyoda-go/internal/testing/fakeclock"
	"github.com/cyoda/cyoda-go/internal/txcoord"
)

const (
	tenantA = spi.TenantID("tenant-a")
	tenantB = spi.TenantID("tenant-b")

	// limitMs is the answer limit the tests give a cnode that stays silent.
	limitMs = 60
)

func userCtx(tenant spi.TenantID) context.Context {
	return spi.WithUserContext(context.Background(), &spi.UserContext{
		UserID:   "user-1",
		UserName: "test-user",
		Kind:     spi.PrincipalUser,
		Tenant:   spi.Tenant{ID: tenant, Name: "Test Tenant"},
	})
}

func secret() []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i + 1)
	}
	return b
}

// env is an owner over a real dispatcher, a real member registry and a real
// transaction coordination, the way app.go builds them.
type env struct {
	reg    *internalgrpc.MemberRegistry
	coord  txcoord.Coordination
	signer *token.Signer
	// clock is the owner's platform clock.
	clock *fakeclock.Clock
	owner *Coordinator
}

// envStart is the platform time an env's clock starts at: not the real time,
// and finer than a microsecond, so a test can tell the owner's clock from any
// other and see the time as the wire carries it.
var envStart = time.Date(2015, 3, 1, 9, 30, 0, 123_456_789, time.UTC)

func newEnv(t *testing.T, cfg Config) *env {
	t.Helper()
	return newEnvOver(t, cfg, noopTM{})
}

// newEnvOver is newEnv with the transaction manager the coordination asks.
func newEnvOver(t *testing.T, cfg Config, tm spi.TransactionManager) *env {
	t.Helper()
	signer, err := token.NewSigner(secret())
	if err != nil {
		t.Fatalf("token.NewSigner: %v", err)
	}
	reg := internalgrpc.NewMemberRegistry()
	coord := txcoord.New(tm)
	local := internalgrpc.NewProcessorDispatcher(reg, internalgrpc.NewRoundRobinSelector(reg),
		signer, 30*time.Second, 60*time.Second, 30*time.Second, false)
	if cfg.SelfNodeID == "" {
		cfg.SelfNodeID = "node-owner"
	}
	clk := fakeclock.New(envStart)
	return &env{reg: reg, coord: coord, signer: signer, clock: clk, owner: New(local, reg, nil, coord, common.NewTestUUIDGenerator(), clk, cfg)}
}

// noopTM stands in for the transaction manager of "tx-1", a transaction the
// tests never open: a callback scope's savepoint is taken and ended without
// doing anything, and no transaction has lost a race.
type noopTM struct{ spi.TransactionManager }

func (noopTM) Savepoint(context.Context, string) (string, error)         { return "sp", nil }
func (noopTM) ReleaseSavepoint(context.Context, string, string) error    { return nil }
func (noopTM) RollbackToSavepoint(context.Context, string, string) error { return nil }
func (noopTM) LostRace(context.Context, string) (bool, error)            { return false, nil }

// callback opens the scope of a joined request of "tx-1" under pairs (own pair
// first), as the join layer does, and returns it with the context its handler
// runs on.
func (e *env) callback(t *testing.T, class txcoord.RequestClass, pairs ...txcoord.Pair) (txcoord.Scope, context.Context) {
	t.Helper()
	joined := spi.WithTransaction(userCtx(tenantA), &spi.TransactionState{ID: "tx-1"})
	s, ctx, err := e.coord.Enter(joined, "tx-1", pairs, class, 0)
	if err != nil {
		t.Fatalf("callback %v refused: %v", pairs, err)
	}
	return s, ctx
}

// refused reports whether a joined request under p is refused as superseded
// (true) or admitted (false). A probe that is still queued for the gate when
// its short wait ends answers neither, and is sent again: the answer is always
// one the coordination gave, never the probe's own timeout.
func (e *env) refused(p txcoord.Pair) bool {
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		s, _, err := e.coord.Enter(ctx, "tx-1", []txcoord.Pair{p}, txcoord.Outside, 0)
		cancel()
		switch {
		case err == nil:
			s.End(nil)
			return false
		case errors.Is(err, txcoord.ErrSuperseded):
			return true
		case errors.Is(err, common.ErrClientGone) && time.Now().Before(deadline):
			continue // queued behind a request in progress: ask again
		default:
			panic(fmt.Sprintf("refused: %v", err))
		}
	}
}

// cnode records what one scripted cnode was sent.
type cnode struct {
	mu         sync.Mutex
	requestIDs []string
	passes     []string
	// auth is the auth context of each request, by attribute name.
	auth []map[string]string
	// times is the CloudEvents time attribute of each request.
	times []time.Time
}

// timesSeen returns the CloudEvents time attribute of each request the cnode
// was sent.
func (n *cnode) timesSeen() []time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]time.Time(nil), n.times...)
}

// authSeen returns the auth context of each request the cnode was sent.
func (n *cnode) authSeen() []map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]map[string]string(nil), n.auth...)
}

func (n *cnode) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.requestIDs)
}

func (n *cnode) seen() (requestIDs, passes []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.requestIDs...), append([]string(nil), n.passes...)
}

// script is what a scripted cnode does with a request; answerType is the event
// type that answers it. A nil script takes the work and never answers.
type script func(reg *internalgrpc.MemberRegistry, m *internalgrpc.Member, requestID, answerType string)

// answers completes the request, whatever its kind, with a processor result, a
// criterion result and a function result in one response.
func answers(by string) script {
	return func(_ *internalgrpc.MemberRegistry, m *internalgrpc.Member, requestID, answerType string) {
		yes := true
		m.CompleteRequest(requestID, &internalgrpc.ProcessingResponse{
			EventType:  answerType,
			Success:    true,
			Payload:    json.RawMessage(`{"data":{"by":"` + by + `"}}`),
			Matches:    &yes,
			Reason:     by,
			ResultKind: "Schedule",
			Result:     json.RawMessage(`{"by":"` + by + `"}`),
		})
	}
}

// fails answers "I failed", with the cnode's own message and verdict.
func fails(message string, verdict *bool) script {
	return func(_ *internalgrpc.MemberRegistry, m *internalgrpc.Member, requestID, answerType string) {
		m.CompleteRequest(requestID, &internalgrpc.ProcessingResponse{EventType: answerType, Success: false, Error: message, Retryable: verdict})
	}
}

// detaches takes the work and goes away, as a cnode that crashed does: its
// stream handler unregisters it, which fails the request as disconnected.
func detaches() script {
	return func(reg *internalgrpc.MemberRegistry, m *internalgrpc.Member, _, _ string) { reg.Unregister(m) }
}

// attach registers a scripted cnode. On a fresh registry cnodes are tried in
// the order they were attached.
func (e *env) attach(t *testing.T, id string, tenant spi.TenantID, tag string, s script) *cnode {
	t.Helper()
	n := &cnode{}
	m := e.reg.Register(id, tenant, []string{tag}, func(ce *cepb.CloudEvent) error {
		_, payload, err := internalgrpc.ParseCloudEvent(ce)
		if err != nil {
			t.Errorf("ParseCloudEvent: %v", err)
			return nil
		}
		var body struct {
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal(payload, &body); err != nil {
			t.Errorf("request payload: %v", err)
			return nil
		}
		func() {
			n.mu.Lock()
			defer n.mu.Unlock()
			n.requestIDs = append(n.requestIDs, body.RequestID)
			n.passes = append(n.passes, internalgrpc.TxTokenFromCloudEvent(ce))
			auth := map[string]string{}
			for _, key := range []string{"authid", "authtype", "authexecid", "authexectype", "authclaims"} {
				if v, ok := ce.Attributes[key]; ok {
					auth[key] = v.GetCeString()
				}
			}
			n.auth = append(n.auth, auth)
			n.times = append(n.times, ce.Attributes["time"].GetCeTimestamp().AsTime())
		}()
		if s != nil {
			if m := e.reg.Get(id); m != nil {
				s(e.reg, m, body.RequestID, strings.Replace(ce.Type, "Request", "Response", 1))
			}
		}
		return nil
	}, nil)
	t.Cleanup(func() { e.reg.Unregister(m) })
	return n
}

func testEntity() *spi.Entity {
	return &spi.Entity{Meta: spi.EntityMeta{ID: "entity-1", TenantID: tenantA}, Data: []byte(`{"foo":"bar"}`)}
}

func processorDef(tag, retryPolicy string, idempotent bool) spi.ProcessorDefinition {
	return spi.ProcessorDefinition{Name: "charge", Config: spi.ProcessorConfig{
		CalculationNodesTags: tag, ResponseTimeoutMs: limitMs, RetryPolicy: retryPolicy, Idempotent: idempotent,
	}}
}

func criterionJSON(tag, retryPolicy string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"type":"function","function":{"name":"isEligible","config":{"calculationNodesTags":%q,"responseTimeoutMs":%d,"retryPolicy":%q}}}`,
		tag, limitMs, retryPolicy))
}

func functionDef(tag, retryPolicy string) spi.ScheduleFunction {
	return spi.ScheduleFunction{Name: "calcFire", ResultKind: "Schedule", CalculationNodesTags: tag, ResponseTimeoutMs: limitMs, RetryPolicy: retryPolicy}
}

// patientLimitMs is the answer limit for a test whose try must be ended by
// something other than the limit — a caller that goes away, the fence releasing
// the callout. A cnode has half a minute to answer, so the thing under test is
// always what ends the try, whatever the machine is doing meanwhile.
const patientLimitMs = 30_000

// dispatchPatientFunction makes the callout of dispatchFunction with an answer
// limit no test waits out.
func (e *env) dispatchPatientFunction(ctx context.Context, tag string) error {
	fn := functionDef(tag, "")
	fn.ResponseTimeoutMs = patientLimitMs
	_, err := e.owner.DispatchFunction(ctx, testEntity(), fn, "wf1", "t1", "tx-1")
	return err
}

// dispatchFunction is the callout most tests make: a function is repeat-safe by
// rule, so every kind of failure that permits another cnode can be shown on it.
func (e *env) dispatchFunction(ctx context.Context, tag, retryPolicy string) (string, error) {
	return e.dispatchFunctionDef(ctx, functionDef(tag, retryPolicy))
}

// dispatchFunctionDef makes the callout of fn and returns the cnode that
// answered it.
func (e *env) dispatchFunctionDef(ctx context.Context, fn spi.ScheduleFunction) (string, error) {
	res, err := e.owner.DispatchFunction(ctx, testEntity(), fn, "wf1", "t1", "tx-1")
	if err != nil {
		return "", err
	}
	var by struct {
		By string `json:"by"`
	}
	if err := json.Unmarshal(res.Value, &by); err != nil {
		return "", fmt.Errorf("function result: %w", err)
	}
	return by.By, nil
}

func appErrOf(t *testing.T, err error) *common.AppError {
	t.Helper()
	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("no *AppError behind %v", err)
	}
	return appErr
}

func mustFinish(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not finish", what)
	}
}

// claimsOf reads the claims of a pass a cnode was given.
func claimsOf(t *testing.T, e *env, pass string) *token.Claims {
	t.Helper()
	claims, err := e.signer.Verify(pass)
	if err != nil {
		t.Fatalf("verify pass: %v", err)
	}
	return claims
}
