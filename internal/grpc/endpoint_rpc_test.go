package grpc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
)

// endpoint_rpc_test.go covers what an entityManage client gets when the one try
// of a callout, on an endpoint, fails: a test for each kind of failure.

// endpointRPCCase is one way in which the try ends.
type endpointRPCCase struct {
	endpoint  fakeEndpoint
	code      string // the message begins with it
	retryable bool
	message   string // is in the message
	entity    string // is in the entity
}

// answering is an endpoint that answers with payload, in which $ID stands for
// the callout's request id.
func answering(t *testing.T, eventType, payload string) fakeEndpoint {
	return fakeEndpoint{deliver: func(_ context.Context, ce *cepb.CloudEvent, _ string) Delivery {
		id, err := extractRequestID(ce)
		if err != nil {
			t.Error(err)
		}
		return Delivery{Answer: answerEvent(t, eventType, strings.ReplaceAll(payload, "$ID", id))}
	}}
}

// assertEndpointEnvelopes runs an entityManage create whose processor goes to
// the endpoint of each case, and checks the envelope and that nothing is stored.
func assertEndpointEnvelopes(t *testing.T, cases map[string]endpointRPCCase) {
	t.Helper()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			svc, model, ctx := endpointRPCEnv(t, tc.endpoint)
			typed := createNamedEntity(t, svc, ctx, model, "order"+tc.entity)
			assertClientErrorEnvelope(t, typed, tc.code)
			if tc.message == "" || !strings.HasPrefix(typed.Error.Message, tc.code+": ") || !strings.Contains(typed.Error.Message, tc.message) {
				t.Errorf("message = %q; want %q first, and %q", typed.Error.Message, tc.code, tc.message)
			}
			if got := typed.Error.Retryable != nil && *typed.Error.Retryable; got != tc.retryable {
				t.Errorf("retryable = %t; want %t", got, tc.retryable)
			}
			if strings.Contains(typed.Error.Message, urlMarker) || strings.Contains(typed.Error.Message, "://") {
				t.Errorf("message = %q; want no address in it", typed.Error.Message)
			}
			if n := countRPCEntities(t, svc, ctx, model); n != 0 {
				t.Errorf("%d entities stored; want none", n)
			}
		})
	}
}

// endpointRPCEnv is a service with ep as its one endpoint, one try for each
// callout, and a model whose create runs a processor there.
func endpointRPCEnv(t *testing.T, script fakeEndpoint) (*CloudEventsServiceImpl, string, context.Context) {
	t.Helper()
	const model, tag = "grpc-endpoint", "x"
	ep := endpointNamed("orders")
	ep.TenantID = testTenant
	svc, wfHandler, ctx := newTestEnvWithOwner(t, 30*time.Second, 60*time.Second, OwnerTestConfig{
		ReadyTimeout: 50 * time.Millisecond,
		Endpoints:    []*Endpoint{ep},
		Dialer:       &fakeDialer{scripts: map[*Endpoint]fakeEndpoint{ep: script}},
	})
	setupScheduledWorkflowRPCEnv(t, svc, wfHandler, ctx, model, processorRPCWorkflowJSON("wf", "p", tag, 50))
	return svc, model, ctx
}

func countRPCEntities(t *testing.T, svc *CloudEventsServiceImpl, ctx context.Context, model string) int {
	t.Helper()
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(makeCE(EntityGetAllRequest, map[string]any{
		"id": "count", "model": map[string]any{"name": model, "version": 1},
	}), stream); err != nil {
		t.Fatalf("get all: %v", err)
	}
	return len(stream.sent)
}

// TestRPC_Endpoint_Success is the control of the tests below.
func TestRPC_Endpoint_Success(t *testing.T) {
	svc, model, ctx := endpointRPCEnv(t, answering(t, EntityProcessorCalculationResponse, `{"requestId":"$ID","success":true}`))
	if typed := createScheduledEntity(t, svc, ctx, model); !typed.Success {
		t.Errorf("the create failed: %+v", typed.Error)
	}
	if n := countRPCEntities(t, svc, ctx, model); n != 1 {
		t.Errorf("%d entities stored; want 1", n)
	}
}

// TestRPC_Endpoint_NoHandOff: nobody had the work.
func TestRPC_Endpoint_NoHandOff(t *testing.T) {
	assertEndpointEnvelopes(t, map[string]endpointRPCCase{
		"no connection": {unreachable(), "COMPUTE_MEMBER_DISCONNECTED", true, "could not be reached", ""},
		"not ready":     {neverReady(), "DISPATCH_TIMEOUT", true, "not ready", ""},
		"not delivered": {ends(Delivery{NotDelivered: true}), "COMPUTE_MEMBER_DISCONNECTED", true, "application could not be reached", ""},
	})
}

// TestRPC_Endpoint_NoAnswer: somebody may have had the work.
func TestRPC_Endpoint_NoAnswer(t *testing.T) {
	assertEndpointEnvelopes(t, map[string]endpointRPCCase{
		"not delivered after a callback": {ends(Delivery{NotDelivered: true, SawCallback: true}), "COMPUTE_MEMBER_DISCONNECTED", true, "application could not be reached", ""},
		"stream lost":                    {ends(Delivery{Lost: true}), "COMPUTE_MEMBER_DISCONNECTED", true, "disconnected during", ""},
		"no answer in time":              {silent(), "DISPATCH_TIMEOUT", true, "no response", ""},
		"status 500":                     {ends(Delivery{AppFailed: true, Reason: cyodapb.AppFailed_STATUS, Status: 500}), "COMPUTE_MEMBER_DISCONNECTED", true, "status 500", ""},
		"connection to the application lost": {ends(Delivery{AppFailed: true, Reason: cyodapb.AppFailed_CONNECTION_LOST}),
			"COMPUTE_MEMBER_DISCONNECTED", true, "closed the connection", ""},
	})
}

// TestRPC_Endpoint_Terminal: another compute node would do no better.
func TestRPC_Endpoint_Terminal(t *testing.T) {
	const processor = EntityProcessorCalculationResponse
	notAsked := fakeEndpoint{open: func(context.Context) error { t.Error("the endpoint was asked"); return errors.New("asked") }}
	assertEndpointEnvelopes(t, map[string]endpointRPCCase{
		"work too large":         {endpoint: notAsked, code: "WORKFLOW_FAILED", message: "larger than the limit of 16 MiB", entity: strings.Repeat("x", calloutstream.MaxMessage)},
		"status 404":             {ends(Delivery{AppFailed: true, Reason: cyodapb.AppFailed_STATUS, Status: 404}), "WORKFLOW_FAILED", false, "status 404", ""},
		"redirect":               {ends(Delivery{AppFailed: true, Reason: cyodapb.AppFailed_STATUS, Status: 302}), "WORKFLOW_FAILED", false, "status 302", ""},
		"not JSON":               {ends(Delivery{AppFailed: true, Reason: cyodapb.AppFailed_NOT_JSON}), "WORKFLOW_FAILED", false, "not JSON", ""},
		"too large":              {ends(Delivery{AppFailed: true, Reason: cyodapb.AppFailed_TOO_LARGE}), "WORKFLOW_FAILED", false, "too large", ""},
		"unreadable":             {answering(t, processor, `{"requestId":"$ID","success":null}`), "WORKFLOW_FAILED", false, "success was null", ""},
		"no request id":          {answering(t, processor, `{"success":true}`), "WORKFLOW_FAILED", false, "requestId was missing", ""},
		"another request id":     {answering(t, processor, `{"requestId":"another","success":true}`), "WORKFLOW_FAILED", false, "requestId was not the callout's", ""},
		"answer of another kind": {answering(t, EntityCriteriaCalculationResponse, `{"requestId":"$ID","success":true,"matches":true}`), "WORKFLOW_FAILED", false, "the answer was of another type", ""},
	})
}

// TestRPC_Endpoint_MemberFailed: the application's own verdict, with its word on
// whether to try again.
func TestRPC_Endpoint_MemberFailed(t *testing.T) {
	const processor = EntityProcessorCalculationResponse
	assertEndpointEnvelopes(t, map[string]endpointRPCCase{
		"no word":       {answering(t, processor, `{"requestId":"$ID","success":false,"error":{"code":"E","message":"card declined"}}`), "WORKFLOW_FAILED", false, "card declined", ""},
		"retryable":     {answering(t, processor, `{"requestId":"$ID","success":false,"error":{"code":"E","message":"card declined","retryable":true}}`), "WORKFLOW_FAILED", true, "card declined", ""},
		"not retryable": {answering(t, processor, `{"requestId":"$ID","success":false,"error":{"code":"E","message":"card declined","retryable":false}}`), "WORKFLOW_FAILED", false, "card declined", ""},
	})
}

// TestRPC_CalloutTokenIsUnauthenticated: the token by which a server proves
// itself to a compute node opens neither a unary call nor a stream, though the
// server's own key signed it.
func TestRPC_CalloutTokenIsUnauthenticated(t *testing.T) {
	authSvc, ks := keyStoreAuth(t)
	token, err := auth.MintCalloutToken(context.Background(), ks, auth.CalloutTokenRequest{
		Issuer: testIssuer, Audience: "https://" + urlMarker, Tenant: testTenant, TTL: time.Minute})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ctx := bearerContext(token)
	_, err = UnaryAuthInterceptor(authSvc)(ctx, nil, &googlegrpc.UnaryServerInfo{FullMethod: cyodapb.CloudEventsService_EntityManage_FullMethodName},
		func(context.Context, any) (any, error) { t.Error("the call was served"); return nil, nil })
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("unary: %v; want Unauthenticated", err)
	}
	err = StreamAuthInterceptor(authSvc)(nil, &mockServerStream{ctx: ctx}, &googlegrpc.StreamServerInfo{FullMethod: cyodapb.CloudEventsService_StartStreaming_FullMethodName},
		func(any, googlegrpc.ServerStream) error { t.Error("the stream was served"); return nil })
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("stream: %v; want Unauthenticated", err)
	}
}
