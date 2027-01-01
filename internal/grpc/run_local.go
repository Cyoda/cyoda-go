package grpc

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
)

// TryNumberer gives the fencing number for the next try. RunLocal and RunOwner
// call it once before each try, before the try's pass is minted.
//
// On the owner, Next raises the callout's major — which shuts the earlier
// cnode out and waits for its write in progress — and returns (major, 0). On a
// pnode that received a hand-over it counts minor = 1, 2, … under the major the
// hand-over carried. That is what lets one run make several tries while
// the number still rises before each.
type TryNumberer interface {
	Next() (major, minor uint32)
}

// MinorNumberer numbers the tries of a pnode that received a hand-over: (major,
// 1), (major, 2), … It touches no fence — the arbiter is the owner's. RunLocal
// calls it from one goroutine; it is not safe for concurrent use.
type MinorNumberer struct {
	major, minor uint32
}

func NewMinorNumberer(major uint32) *MinorNumberer { return &MinorNumberer{major: major} }

func (n *MinorNumberer) Next() (uint32, uint32) {
	n.minor++
	return n.major, n.minor
}

// LocalResult is what one run of the local procedure produced.
type LocalResult struct {
	// Result is the cnode's answer; meaningful when OK.
	Result CalloutResult
	// Failure is the last try's failure, or — when no matching cnode was there
	// to try — NoHandOff wrapping contract.ErrNoMatchingMember. Whether another
	// pnode may be asked is Failure.Kind.MayTryAnother(call.RepeatSafe).
	Failure *contract.CalloutFailure
	// CtxErr is the caller's ctx.Err(), unchanged, when its context ended
	// during a try or between tries. Failure is then nil. Exception: when the
	// context ended because the callout's own deadline passed
	// (contract.ErrCalloutDeadline as its cause), that try is classified
	// instead — NoAnswer, or NoHandOff when the work had not been handed
	// off — and CtxErr stays nil.
	CtxErr error
	// TriesUsed counts every cnode chosen, whether or not the hand-off
	// succeeded, a try in progress when the caller went away included.
	TriesUsed int
	// Attempts is one entry per failed try, in order.
	Attempts []contract.CalloutAttempt
	// HandedOff is true when any try of this run may have given a cnode the
	// work, whatever the run then produced: Member.Send returned nil, or an
	// endpoint was sent the work and did not prove that its application never
	// got it. It is never cleared by a later try.
	HandedOff bool
	// TriedEndpoint is true when any try of this run was given to an endpoint.
	TriedEndpoint bool
}

// OK reports whether a cnode answered.
func (r LocalResult) OK() bool { return r.Failure == nil && r.CtxErr == nil }

// Err is the run's error: the caller's context error, else the failure, else nil.
func (r LocalResult) Err() error {
	if r.CtxErr != nil {
		return r.CtxErr
	}
	if r.Failure != nil {
		return r.Failure
	}
	return nil
}

// RunLocal tries the callout on this pnode's own matching cnodes, one after
// another, until one answers, a failure that forbids another try occurs, the
// matching cnodes are used up, or maxTries (at least 1) is reached.
//
// There is no pause between cnodes. A cnode is never tried twice within one
// run; the tried set lives in the call and is shared with nothing. The matching
// cnodes are looked up afresh before every try, so one that attaches during the
// run is seen. Every try sends call.RequestID. RunLocal never waits for a cnode
// to appear: when none is left it returns at once, and waiting is the owner's.
//
// It never uses this pnode's endpoints: it is what a peer runs for an owner, and
// the owner has the same endpoints and calls them itself (RunOwner).
func (d *ProcessorDispatcher) RunLocal(ctx context.Context, call Callout, maxTries int) LocalResult {
	return d.runPass(ctx, call, maxTries, nil, nil)
}

// runPass is RunLocal with the matching ones of endpoints as further
// candidates, for as long as ready has time left. ready is not read when there
// are no endpoints.
func (d *ProcessorDispatcher) runPass(ctx context.Context, call Callout, maxTries int, endpoints []*Endpoint, ready *ReadyBudget) LocalResult {
	var res LocalResult
	var last *contract.CalloutFailure
	// Keyed by the candidate, not its id: a cnode that re-registered under the
	// same id is a new connection and may be tried.
	tried := make(map[Candidate]struct{})

	for res.TriesUsed < maxTries {
		if err := ctx.Err(); err != nil {
			if calloutDeadlinePassed(ctx) {
				break // no try starts after the callout's deadline
			}
			res.CtxErr = err
			return res
		}
		var untried []Candidate
		for _, m := range d.registry.Candidates(call.TenantID, call.Tags) {
			if _, done := tried[m]; !done {
				untried = append(untried, m)
			}
		}
		for _, ep := range endpoints {
			if _, done := tried[ep]; !done && ready.Left() > 0 && ep.serves(call.TenantID, call.Tags) {
				untried = append(untried, ep)
			}
		}
		if len(untried) == 0 {
			break
		}
		candidate := d.selector.Select(untried)
		tried[candidate] = struct{}{}
		major, minor := call.Number.Next()
		// Numbering waits on the owner for the joined requests of the
		// callout's earlier passes still in progress, and one can run past
		// the callout's deadline. A try that would start after it does not
		// start at all: it charges no try and names no member. The count is
		// taken once the try is certain.
		if err := ctx.Err(); err != nil {
			if calloutDeadlinePassed(ctx) {
				break
			}
			res.CtxErr = err
			return res
		}
		res.TriesUsed++
		id := candidate.CandidateID()

		slog.Debug("callout try", "pkg", "grpc", "kind", call.Kind.String(), "name", call.Name,
			"memberId", id, "entityId", call.EntityID, "requestId", call.RequestID,
			"try", res.TriesUsed, "major", major, "minor", minor)

		var out tryOutcome
		switch c := candidate.(type) {
		case *Member:
			out = d.tryMember(ctx, c, call, major, minor)
		case *Endpoint:
			res.TriedEndpoint = true
			out = d.tryEndpoint(ctx, c, call, major, minor, ready)
		}
		if out.handedOff {
			res.HandedOff = true
		}
		if out.ctxErr != nil {
			res.CtxErr = out.ctxErr
			return res
		}
		if out.failure == nil {
			res.Result = out.result
			return res
		}
		res.Attempts = append(res.Attempts, contract.CalloutAttempt{MemberID: id, Kind: out.failure.Kind, Cause: out.cause})
		last = out.failure
		if !out.failure.Kind.MayTryAnother(call.RepeatSafe) {
			break
		}
	}

	if last == nil && calloutDeadlinePassed(ctx) {
		appErr := common.Operational(http.StatusServiceUnavailable, common.ErrCodeDispatchTimeout,
			"the callout deadline passed before a try could start").AsRetryable().WithCause(contract.ErrCalloutDeadline)
		last = appFailure(contract.NoHandOff, appErr)
	}
	if last == nil {
		slog.Debug("no matching compute member", "pkg", "grpc", "tags", call.Tags, "entityId", call.EntityID)
		last = &contract.CalloutFailure{
			Kind:    contract.NoHandOff,
			Code:    common.ErrCodeNoComputeMemberForTag,
			Message: fmt.Sprintf("%s: no compute member for tags %q", common.ErrCodeNoComputeMemberForTag, call.Tags),
			Err:     fmt.Errorf("%w: tags %q", contract.ErrNoMatchingMember, call.Tags),
		}
	}
	res.Failure = last
	return res
}

// tryOutcome is what one try produced: result when both failure and ctxErr are
// nil. See dispatchCalloutToMember for what each means.
type tryOutcome struct {
	result  CalloutResult
	failure *contract.CalloutFailure
	// cause is the failure's client-safe text in the list of attempts.
	cause     string
	handedOff bool
	ctxErr    error
}

func failedTry(failure *contract.CalloutFailure, handedOff bool) tryOutcome {
	return tryOutcome{failure: failure, cause: failure.Message, handedOff: handedOff}
}

// passNotMinted is a try whose pass could not be minted. It would fail
// identically for any cnode; and a try without its pass would leave the cnode's
// callbacks outside the transaction.
func passNotMinted(err error) tryOutcome {
	return tryOutcome{
		failure: appFailure(contract.Terminal, common.Internal("failed to mint transaction pass", err)),
		cause:   "internal error",
	}
}

// tryMember makes one try on a cnode that dialled in.
func (d *ProcessorDispatcher) tryMember(ctx context.Context, member *Member, call Callout, major, minor uint32) tryOutcome {
	pass, err := d.mintPass(call, major, minor)
	if err != nil {
		return passNotMinted(err)
	}
	result, failure, handedOff, ctxErr := d.dispatchCalloutToMember(ctx, member, call, pass)
	if failure != nil {
		return failedTry(failure, handedOff)
	}
	return tryOutcome{result: result, handedOff: handedOff, ctxErr: ctxErr}
}
