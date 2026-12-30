package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
	"github.com/cyoda/cyoda-go/internal/logging"
)

// ErrDialerClosed is what Open's error wraps once the dialer is closed.
var ErrDialerClosed = errors.New("the endpoint dialer is closed")

// EndpointDialer opens the stream of one try to an endpoint.
type EndpointDialer interface {
	// Open returns once the endpoint has said that it can take the work.
	// Nothing of the callout is sent before that, so every error means that the
	// work did not leave this pnode. ctx is bounded by the callout's ready
	// budget; Open returns promptly when it ends.
	//
	// ctx ends as soon as Open has returned, so the stream must not depend on
	// it: a gRPC stream lives no longer than the context it was created with.
	// The stream lives until Close.
	//
	// The dialer logs its failures: its error, which may name the URL, is
	// neither logged nor shown to a client by the caller. An error that wraps
	// ErrDialerClosed is no failure of the endpoint and is not logged: this pnode
	// is stopping, and the callout ends.
	Open(ctx context.Context, ep *Endpoint) (EndpointStream, error)
}

// EndpointStream is one try on an endpoint that is ready.
type EndpointStream interface {
	// Deliver hands ce over, serves the callbacks that carry pass, and returns
	// when the try has ended or ctx has. It is called at most once. The frame
	// that carries ce has at most calloutstream.MaxMessage bytes.
	Deliver(ctx context.Context, ce *cepb.CloudEvent, pass string) Delivery
	// Close ends the stream. It is called exactly once, after Deliver if that
	// was called.
	Close()
}

// Delivery is how a try ended on an endpoint. At most one of Answer,
// NotDelivered, AppFailed and Lost is set; none is when ctx ended first.
type Delivery struct {
	// Answer is the response event, not read yet.
	Answer *cepb.CloudEvent
	// NotDelivered: the application provably was not given the work. A stream
	// found broken before anything of the work was sent counts as this.
	NotDelivered bool
	// AppFailed: what the application returned is not an answer; Reason says
	// why, and Status is its HTTP status for the reason STATUS.
	AppFailed bool
	// Lost: the stream ended without a verdict, or broke the protocol.
	Lost bool
	// SawCallback: the stream carried a callback, which proves that the
	// application had the work whatever else the Delivery says.
	SawCallback bool
	// Closed is set beside NotDelivered or Lost if the dialer was closed: no
	// failure of the endpoint, and the callout ends.
	Closed bool
	Status int
	Reason cyodapb.AppFailed_Reason
}

// ReadyBudget is the time a callout may spend, over all its tries, waiting for
// endpoints to become ready. It is used from the goroutine that runs the
// callout only.
type ReadyBudget struct {
	left time.Duration
}

// NewReadyBudget returns a budget of d.
func NewReadyBudget(d time.Duration) *ReadyBudget { return &ReadyBudget{left: d} }

// spend takes d off the budget.
func (b *ReadyBudget) spend(d time.Duration) { b.left = max(b.left-d, 0) }

// Left is what remains, never negative.
func (b *ReadyBudget) Left() time.Duration { return b.left }

// UseEndpoints gives the dispatcher the operator's endpoints and the way to
// reach them. It is called at most once, before the first callout.
func (d *ProcessorDispatcher) UseEndpoints(eps []*Endpoint, dialer EndpointDialer) {
	d.endpoints, d.dialer = eps, dialer
}

// HasEndpoint reports whether a callout of the tenant with these tags may be
// given to an endpoint.
func (d *ProcessorDispatcher) HasEndpoint(tenant spi.TenantID, tagsCSV string) bool {
	return slices.ContainsFunc(d.endpoints, func(ep *Endpoint) bool { return ep.serves(tenant, tagsCSV) })
}

// RunOwner is one pass of the callout's owner: RunLocal with the matching
// endpoints as candidates beside the members, in one round robin. An endpoint is
// tried at most once in the pass. ready is the callout's own and serves all its
// passes; when it is used up no further try of an endpoint starts.
func (d *ProcessorDispatcher) RunOwner(ctx context.Context, call Callout, maxTries int, ready *ReadyBudget) LocalResult {
	return d.runPass(ctx, call, maxTries, d.endpoints, ready)
}

// tryEndpoint makes one try on an endpoint. It waits for the endpoint to be
// ready on the callout's ready budget; the pass is minted and the answer limit
// starts only then, because starting a cnode is not the application's work.
func (d *ProcessorDispatcher) tryEndpoint(ctx context.Context, ep *Endpoint, call Callout, major, minor uint32, ready *ReadyBudget) tryOutcome {
	label := call.Kind.String()
	ce, failure := d.buildRequestEvent(call, ep.Name)
	if failure != nil {
		return failedTry(failure, false)
	}

	// A callout too large to send is refused before a compute node is started for
	// it. This pass only gives the size: it lives too short to be sent once the
	// endpoint is ready, and the one that is has the same length.
	pass, err := d.mintPass(call, major, minor)
	if err != nil {
		return passNotMinted(err)
	}
	AttachTxToken(ce, pass)
	if size := proto.Size(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Work{Work: ce}}); size > calloutstream.MaxMessage {
		slog.Error("callout is larger than an endpoint can be sent", "pkg", "grpc", "memberId", ep.Name, "tenantId", string(ep.TenantID), "label", label, "name", call.Name,
			"requestId", call.RequestID, "bytes", size, "limit", calloutstream.MaxMessage)
		return failedTry(&contract.CalloutFailure{Kind: contract.Terminal, Message: fmt.Sprintf(
			"%s dispatch to compute member %q: the callout is larger than the limit of %d MiB", label, ep.Name, calloutstream.MaxMessage>>20)}, false)
	}

	start := time.Now() // realtime: ready budget
	openCtx, cancelOpen := context.WithTimeout(ctx, ready.Left())
	stream, err := d.dialer.Open(openCtx, ep)
	ready.spend(time.Since(start)) // realtime: ready budget
	openErr := openCtx.Err()
	cancelOpen()
	if err == nil {
		defer stream.Close()
	}
	switch {
	case calloutDeadlinePassed(ctx):
		slog.Error("dispatch cut off by the callout deadline", "pkg", "grpc", "phase", "ready", "memberId", ep.Name, "tenantId", string(ep.TenantID), "label", label, "name", call.Name, "requestId", call.RequestID)
		return failedTry(appFailure(contract.NoHandOff, common.Operational(http.StatusServiceUnavailable, common.ErrCodeDispatchTimeout,
			fmt.Sprintf("%s dispatch cut off at the callout deadline: member not ready", label)).AsRetryable()), false)
	case ctx.Err() != nil:
		return tryOutcome{ctxErr: ctx.Err()}
	case errors.Is(err, ErrDialerClosed):
		return brokenOff(call, ep, false)
	case err != nil && openErr != nil:
		return failedTry(appFailure(contract.NoHandOff, common.Operational(http.StatusServiceUnavailable, common.ErrCodeDispatchTimeout,
			fmt.Sprintf("%s dispatch timed out: member not ready", label)).AsRetryable()), false)
	case err != nil:
		return failedTry(unavailableMember(contract.NoHandOff, fmt.Sprintf("compute member could not be reached for %s dispatch", label)), false)
	}

	pass, err = d.mintPass(call, major, minor)
	if err != nil {
		return passNotMinted(err)
	}
	AttachTxToken(ce, pass)
	slog.Debug("dispatch request", "pkg", "grpc", "requestId", call.RequestID, "memberId", ep.Name,
		"payload", logging.PayloadPreview([]byte(ce.GetTextData()), 200))

	answerCtx, cancelAnswer := context.WithTimeout(ctx, call.AnswerLimit)
	defer cancelAnswer()
	del := stream.Deliver(answerCtx, ce, pass)

	// A verdict of the endpoint counts even if the context has ended since.
	switch {
	case del.Answer != nil:
		result, failure := d.readAnswer(ctx, call, endpointAnswer(call, del.Answer, ep.Name), ep.Name)
		if failure != nil {
			return failedTry(failure, true)
		}
		return tryOutcome{result: result, handedOff: true}
	case del.Closed:
		return brokenOff(call, ep, !del.NotDelivered || del.SawCallback)
	case del.NotDelivered:
		// A callback proves that the application had the work after all.
		kind := contract.NoHandOff
		if del.SawCallback {
			kind = contract.NoAnswer
		}
		slog.Error("endpoint did not deliver the work", "pkg", "grpc", "memberId", ep.Name, "tenantId", string(ep.TenantID), "label", label, "name", call.Name,
			"requestId", call.RequestID, "sawCallback", del.SawCallback)
		return failedTry(unavailableMember(kind, fmt.Sprintf("the compute member's application could not be reached for %s dispatch", label)), del.SawCallback)
	case del.AppFailed:
		slog.Error("endpoint's application did not answer the callout", "pkg", "grpc", "memberId", ep.Name, "tenantId", string(ep.TenantID), "label", label, "name", call.Name,
			"requestId", call.RequestID, "reason", del.Reason.String(), "status", del.Status)
		return failedTry(applicationFailure(del), true)
	case answerCtx.Err() != nil:
		failure, ctxErr := noAnswerInTime(ctx, call, ep.Name)
		if failure != nil {
			return failedTry(failure, true)
		}
		return tryOutcome{handedOff: true, ctxErr: ctxErr}
	default: // Lost
		slog.Error("endpoint's stream was lost mid-dispatch", "pkg", "grpc", "memberId", ep.Name, "tenantId", string(ep.TenantID), "label", label, "name", call.Name, "requestId", call.RequestID)
		return failedTry(appFailure(contract.NoAnswer, disconnectedErr(label)), true)
	}
}

// brokenOff is a try that ended because this pnode is stopping. The failure is
// Terminal, so that the callout ends and its transaction with it: no pause, no
// other cnode and no peer.
func brokenOff(call Callout, ep *Endpoint, handedOff bool) tryOutcome {
	label := call.Kind.String()
	slog.Warn("callout broken off: this node is stopping", "pkg", "grpc", "memberId", ep.Name, "tenantId", string(ep.TenantID), "label", label, "name", call.Name,
		"requestId", call.RequestID, "handedOff", handedOff)
	return failedTry(unavailableMember(contract.Terminal, fmt.Sprintf("%s dispatch was broken off: the server is stopping", label)), handedOff)
}

// endpointAnswer decodes the answer an endpoint gave to call. The stream
// carries one callout, so an answer that does not name it is unreadable at once.
func endpointAnswer(call Callout, ce *cepb.CloudEvent, id string) *ProcessingResponse {
	eventType, payload, err := ParseCloudEvent(ce)
	if err != nil {
		warnUndecodable(ce.Type, id, call.RequestID, err)
		return &ProcessingResponse{EventType: ce.Type, Unreadable: unreadableUndecodable}
	}
	requestID, resp := parseAnswer(eventType, payload)
	if resp.decodeErr != nil {
		warnUndecodable(eventType, id, call.RequestID, resp.decodeErr)
	}
	switch {
	case resp.Unreadable != "": // keeps its own reason
	case requestID == "":
		resp.Unreadable = unreadableNoRequestID
	case requestID != call.RequestID:
		resp.Unreadable = unreadableRequestID
	}
	return resp
}

// applicationFailure is what an application's HTTP answer that is not an answer
// to the callout means. A 5xx or a lost connection says nothing about the work,
// so it is NoAnswer; anything else would repeat on every cnode.
func applicationFailure(del Delivery) *contract.CalloutFailure {
	const subject = "the compute member's application "
	terminal := func(what string) *contract.CalloutFailure {
		return &contract.CalloutFailure{Kind: contract.Terminal, Message: subject + what}
	}
	switch del.Reason {
	case cyodapb.AppFailed_STATUS:
		what := fmt.Sprintf("answered with HTTP status %d", del.Status)
		if del.Status >= 500 && del.Status <= 599 {
			return unavailableMember(contract.NoAnswer, subject+what)
		}
		return terminal(what)
	case cyodapb.AppFailed_CONNECTION_LOST:
		return unavailableMember(contract.NoAnswer, subject+"closed the connection without an answer")
	case cyodapb.AppFailed_NOT_JSON:
		return terminal("gave an answer that was not JSON")
	case cyodapb.AppFailed_TOO_LARGE:
		return terminal("gave an answer that was too large")
	default:
		return terminal("gave no usable answer")
	}
}

// unavailableMember is a failure of the given kind with the retryable 503 of a
// cnode that is gone, in words of its own.
func unavailableMember(kind contract.CalloutFailureKind, message string) *contract.CalloutFailure {
	return appFailure(kind, common.Operational(http.StatusServiceUnavailable, common.ErrCodeComputeMemberDisconnected, message).AsRetryable())
}
