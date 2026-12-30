// Package callout holds the owner's loop: the one place that decides how often,
// where and for how long a processor, criterion or function callout is tried.
// The pnode that holds the operation's transaction — the owner — runs it; a
// pnode that receives a hand-over runs the local procedure only and never this.
package callout

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/cluster/dispatch"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
	"github.com/cyoda/cyoda-go/internal/txcoord"
)

// retryPolicyNone is the retryPolicy value that selects a single try. Every
// other accepted value — FIXED, or none — selects 1 + Config.FixedNumRetries.
const retryPolicyNone = "NONE"

// PeerRouter is the owner's view of the other pnodes. *dispatch.PeerRouter
// satisfies it. A Coordinator on a single pnode has none.
type PeerRouter interface {
	// Peers returns the alive pnodes other than this one that advertise any of
	// tagsCSV for tenantID, in the order in which they should be asked.
	Peers(tenantID, tagsCSV string) []contract.NodeInfo
	// HandOver passes call to peer with triesLeft tries under fencing number
	// major. The deadline on ctx bounds the owner's wait for the answer.
	HandOver(ctx context.Context, peer contract.NodeInfo, call internalgrpc.Callout, triesLeft int, major uint32) dispatch.HandOverAnswer
	// Changed returns a channel that is closed when a pnode joins or leaves or
	// a pnode's list of tenants and tags arrives. Take it before looking.
	Changed() <-chan struct{}
}

// Config is the part of the server configuration the owner's loop reads.
type Config struct {
	// SelfNodeID is this pnode's id: the owner named in every pass.
	SelfNodeID string
	// FixedNumRetries is the number of tries after the first under retryPolicy
	// FIXED or none.
	FixedNumRetries int
	// Patience is how long one callout waits, in total, for a cnode to exist.
	// Zero disables waiting.
	Patience time.Duration
	// HandoverAllowance is what the owner allows a hand-over on top of
	// tries × answer limit.
	HandoverAllowance time.Duration
	// ReadyTimeout is how long one callout waits, in total over its tries, for
	// endpoints to be ready. It is read only for a callout an endpoint matches.
	ReadyTimeout time.Duration
}

// Coordinator implements contract.ExternalProcessingService on the owner.
//
// Every entry point must be called with the chain's scope paused, never
// holding the transaction's gate: the Advance before each try, and the
// callout's end, wait for the callbacks of the callout's earlier passes, which
// need the gate to end, so a Coordinator whose chain held it would wait for
// itself. The engine pauses the scope around every dispatch site
// (txcoord.Pause).
type Coordinator struct {
	local *internalgrpc.ProcessorDispatcher
	// members is this pnode's cnode registry: the change signal a callout that
	// found no cnode waits on.
	members *internalgrpc.MemberRegistry
	// peers is the other pnodes, nil on a single pnode.
	peers PeerRouter
	// coord is the transaction coordination the callouts are registered with:
	// the one the callback doors open their scopes in.
	coord txcoord.Coordination
	uuids spi.UUIDGenerator
	// clock is the platform clock: the owner reads the platform time of each
	// callout from it, once.
	clock spi.Clock
	cfg   Config
}

// New builds the owner's loop. peers is nil on a single pnode — pass an untyped
// nil, not a nil *dispatch.PeerRouter, which would be a non-nil interface. It
// panics on a nil clock.
func New(local *internalgrpc.ProcessorDispatcher, members *internalgrpc.MemberRegistry, peers PeerRouter, coord txcoord.Coordination, uuids spi.UUIDGenerator, clock spi.Clock, cfg Config) *Coordinator {
	if clock == nil {
		panic("callout.New: nil clock")
	}
	return &Coordinator{local: local, members: members, peers: peers, coord: coord, uuids: uuids, clock: clock, cfg: cfg}
}

// triesFor is the number of tries retryPolicy selects.
func (c *Coordinator) triesFor(retryPolicy string) int {
	if retryPolicy == retryPolicyNone {
		return 1
	}
	return 1 + c.cfg.FixedNumRetries
}

// majorCounter is the one fencing counter of a callout. Both the local
// procedure (as its TryNumberer) and every hand-over draw from it, so the
// number rises — and the earlier cnode is shut out, and its joined request in
// progress waited for (it ends discarded) — before the work is given to anyone
// else. It is used from the goroutine that runs the callout only.
type majorCounter struct {
	coord     txcoord.Coordination
	calloutID string
	major     uint32
}

func (n *majorCounter) Next() (uint32, uint32) {
	n.major++
	n.coord.Advance(n.calloutID, n.major)
	return n.major, 0
}

// progress is the running account of one callout.
type progress struct {
	triesLeft int
	attempts  []contract.CalloutAttempt
	// lastTried is the failure of the latest try that was actually made, here
	// or on another pnode. A pass that found no cnode does not overwrite it.
	lastTried *contract.CalloutFailure
	// noCnode is what the latest pass that made no try reported.
	noCnode *contract.CalloutFailure
	stats   contract.CalloutStats
	// paused is the time spent in the pauses between passes over an endpoint.
	// It is no part of stats.Waited, the wait for a cnode to exist.
	paused time.Duration
	// handedOff is set once the work may have reached a cnode — a try of the
	// owner's that may have handed it off (LocalResult.HandedOff: Member.Send
	// returned nil, or an endpoint was sent the work and did not prove that its
	// application never got it), or a hand-over that got past StageNotConnected
	// without an authenticated no_handoff answer to a callout that is not
	// repeat-safe — and is never cleared. While it is false the callout's error
	// carries contract.NoHandOffProof.
	handedOff bool
}

// run is the owner's loop. call comes from one of the three builders; run
// fills in what the owner decides.
func (c *Coordinator) run(ctx context.Context, call internalgrpc.Callout) (internalgrpc.CalloutResult, error) {
	limit, failure := c.local.ResolveAnswerLimit(call.ResponseTimeoutMs)
	if failure != nil {
		return internalgrpc.CalloutResult{}, &contract.NoHandOffProof{Err: failure}
	}
	tries := c.triesFor(call.RetryPolicy)
	// The pairs this chain was admitted under, if it is a callback of an outer
	// callout: the callout is begun under them, and every pass it mints carries
	// them.
	outer := txcoord.Pairs(ctx)
	call.RequestID = uuid.UUID(c.uuids.NewTimeUUID()).String()
	call.AnswerLimit = limit
	call.OwnerNodeID = c.cfg.SelfNodeID
	call.Outer = outer
	// Who the callout is for and who executes it, computed once here: the
	// local tries and every hand-over carry this one value, and a peer
	// attaches it as received.
	call.Identity = internalgrpc.IdentityFrom(ctx)
	// The platform time of the callout, taken once here when the owner takes
	// it up: every try, here or on a peer, sends this one value, whatever the
	// clock reads by then. It is cut to the microsecond a hand-over carries,
	// so a local try and a peer's try send the same instant.
	call.At = time.UnixMicro(c.clock.Now().UnixMicro()).UTC()
	number := &majorCounter{coord: c.coord, calloutID: call.RequestID}
	call.Number = number

	// The callout is registered with the scope this chain runs in, and ended
	// on every exit path, a panic included: from then on all its passes are
	// refused, and end waits for a joined request of its last cnode that is
	// still in progress (it ends discarded).
	cctx, end := c.coord.BeginCallout(ctx, call.TxID, call.RequestID)
	defer end()

	// The hard limit on time, fixed now. A lost hand-over answer counts one try
	// while the peer may have made more, so the number of tries can exceed the
	// setting; the time cannot. It is a context of the callout's own, with a
	// cause of its own, never the caller's: that is how the local procedure
	// tells "this callout ran out of time" — the try in progress is NoAnswer —
	// from "the caller went away".
	start := time.Now() // realtime: callout wait and deadline
	deadline := start.Add(MaxDuration(tries, limit, c.cfg.Patience, c.cfg.HandoverAllowance, c.cfg.ReadyTimeout,
		c.local.HasEndpoint(call.TenantID, call.Tags)))
	cctx, cancel := context.WithDeadlineCause(cctx, deadline, contract.ErrCalloutDeadline)
	defer cancel()

	p := &progress{triesLeft: tries}
	result, err := c.loop(cctx, call, number, p)
	// No outcome of the loop outranks the scope the callout was made from: a
	// callout made from a scope that can no longer complete (its pass was
	// superseded, or the backend that coordinates the transaction could not
	// be asked) fails with that scope's refusal, however it ended. The
	// callout is ended first: end returns once no callback admitted under it
	// is still open.
	end()
	if cerr := txcoord.Check(cctx); cerr != nil {
		result, err = internalgrpc.CalloutResult{}, cerr
	}

	used := tries - p.triesLeft
	if stats := contract.CalloutStatsFrom(ctx); stats != nil {
		*stats = p.stats
	}
	// The one INFO line of a callout, and only for a callout that was not
	// ordinary: one try, answered, no wait and no pause. The cnode's own
	// failure text is tenant content; it goes to the client and is not repeated
	// here.
	if used > 1 || p.stats.Waited > 0 || p.paused > 0 {
		slog.Info("callout needed more than one try or waited", "pkg", "callout",
			"kind", call.Kind.String(), "name", call.Name, "tenantId", string(call.TenantID), "tags", call.Tags,
			"entityId", call.EntityID, "requestId", call.RequestID,
			"tries", used, "handOvers", len(p.stats.HandOvers),
			"waitedMs", p.stats.Waited.Milliseconds(), "pausedMs", p.paused.Milliseconds(),
			"elapsedMs", time.Since(start).Milliseconds(), // realtime: callout wait and deadline
			"succeeded", err == nil)
	}
	return result, withHandOffProof(err, p.handedOff)
}

// withHandOffProof marks err with contract.NoHandOffProof when no try of the
// callout may have handed the work off. A nil err stays nil.
func withHandOffProof(err error, handedOff bool) error {
	if err == nil || handedOff {
		return err
	}
	return &contract.NoHandOffProof{Err: err}
}

// loop makes passes — this pnode's own candidates, then one hand-over per peer —
// until a cnode answers, a failure forbids another try, the tries are used up,
// or nothing more can be done within the patience, the ready budget and the
// deadline.
//
// What it waits for between two passes depends on the pass. An endpoint stands
// for many instances, so a pass that tried one is followed by a pause and a
// further pass. After any other pass only a change among the cnodes and pnodes
// can help, and the patience bounds the wait for one.
func (c *Coordinator) loop(cctx context.Context, call internalgrpc.Callout, number *majorCounter, p *progress) (internalgrpc.CalloutResult, error) {
	none := internalgrpc.CalloutResult{}
	patienceLeft := c.cfg.Patience
	ready := internalgrpc.NewReadyBudget(c.cfg.ReadyTimeout)
	pauses := 0
	for {
		// Both channels are taken before looking, so a change that happens
		// while this pass looks is not lost to the wait that follows it.
		localChanged := c.members.Changed()
		var peersChanged <-chan struct{}
		if c.peers != nil {
			peersChanged = c.peers.Changed()
		}

		r := c.local.RunOwner(cctx, call, p.triesLeft, ready)
		if r.HandedOff {
			p.handedOff = true
		}
		p.triesLeft -= r.TriesUsed
		p.attempts = append(p.attempts, r.Attempts...)
		for _, a := range r.Attempts {
			p.stats.Tries = append(p.stats.Tries, a.Kind.String())
		}
		switch {
		case r.CtxErr != nil:
			// No calloutDeadlinePassed filter here: RunOwner never returns CtxErr
			// for the callout's own deadline — that ends a try as NoAnswer or
			// NoHandOff instead, and CtxErr stays nil.
			if r.TriesUsed > len(r.Attempts) {
				p.stats.Tries = append(p.stats.Tries, contract.CalloutOutcomeAbandoned)
			}
			return none, ended(cctx, r.CtxErr)
		case r.OK():
			p.stats.Tries = append(p.stats.Tries, contract.CalloutOutcomeOK)
			return r.Result, nil
		case r.TriesUsed == 0:
			p.noTry(r.Failure)
		default:
			p.lastTried = r.Failure
			if done, err := p.verdict(call.RepeatSafe); done {
				return none, err
			}
		}

		if c.peers != nil {
			result, done, err := c.askPeers(cctx, call, number, p)
			if done {
				return result, err
			}
		}

		if r.TriedEndpoint {
			// With the ready budget used up no endpoint would be tried again,
			// and the callout ends with what its tries reported.
			if ready.Left() <= 0 {
				return none, p.stop(cctx)
			}
			pauses++
			pause := pauseBefore(pauses)
			slog.Debug("callout pauses before it tries its endpoints again", "pkg", "callout", "kind", call.Kind.String(), "name", call.Name,
				"requestId", call.RequestID, "tags", call.Tags, "pauseMs", pause.Milliseconds(), "triesLeft", p.triesLeft)
			paused, full := sleep(cctx, pause)
			p.paused += paused
			if !full {
				return none, p.stop(cctx)
			}
			continue
		}

		// No cnode anywhere took the work in this pass. A pass that made tries
		// may still wait: a cnode that dropped and is coming back is the case
		// the patience exists for.
		if patienceLeft <= 0 || cctx.Err() != nil {
			return none, p.stop(cctx)
		}
		slog.Debug("callout waits for a compute member", "pkg", "callout", "kind", call.Kind.String(), "name", call.Name,
			"requestId", call.RequestID, "tags", call.Tags, "patienceLeftMs", patienceLeft.Milliseconds())
		waited, changed := waitForChange(cctx, localChanged, peersChanged, patienceLeft)
		patienceLeft -= waited
		p.stats.Waited += waited
		// A wait the patience or the context ended starts no further pass:
		// nothing changed, so the same cnodes would only be tried again.
		if !changed {
			return none, p.stop(cctx)
		}
		// A new pass: every peer may be asked again.
	}
}

// askPeers hands the callout over to one peer after another, each at most once
// in this pass. A peer that cannot be connected to, or that has no cnode for
// the work, uses no try. done is false when no peer took the work and the
// callout may go on.
func (c *Coordinator) askPeers(cctx context.Context, call internalgrpc.Callout, number *majorCounter, p *progress) (result internalgrpc.CalloutResult, done bool, err error) {
	none := internalgrpc.CalloutResult{}
	asked := make(map[string]struct{})
	for cctx.Err() == nil {
		peer, ok := nextPeer(c.peers.Peers(string(call.TenantID), call.Tags), asked)
		if !ok {
			return none, false, nil
		}
		asked[peer.NodeID] = struct{}{}

		// The same counter RunOwner draws from: the cnode that held the work
		// is shut out before the work goes to another pnode.
		major, _ := number.Next()
		// Raising the number waits for the callbacks of the earlier passes,
		// and a joined write in progress can run past the callout's deadline. No
		// hand-over starts after that: the loop's tail hands the callout to
		// stop, which reports what is on record.
		if cctx.Err() != nil {
			break
		}
		wait := time.Duration(p.triesLeft)*call.AnswerLimit + c.cfg.HandoverAllowance
		hctx, cancel := context.WithDeadlineCause(cctx, time.Now().Add(wait), contract.ErrCalloutDeadline) // realtime: callout wait and deadline
		slog.Debug("callout hand-over", "pkg", "callout", "kind", call.Kind.String(), "name", call.Name,
			"requestId", call.RequestID, "peer", peer.NodeID, "triesLeft", p.triesLeft, "major", major)
		a := c.peers.HandOver(hctx, peer, call, p.triesLeft, major)
		cancel()
		// Recorded before anything below may return: a hand-over the caller
		// walked away from may still have reached a cnode.
		if mayHaveHandedOff(a, call.RepeatSafe) {
			p.handedOff = true
		}

		// The hand-over does not report the owner's own context ending, so the
		// owner reads it here: the callout's own deadline is not the end of the
		// callout's story — what it recorded is — but the caller going away,
		// the fence's release and a backend that could not be asked about the
		// scope the callout was begun from are.
		if err := cctx.Err(); err != nil && !calloutDeadlinePassed(cctx) {
			p.stats.HandOvers = append(p.stats.HandOvers, contract.CalloutOutcomeAbandoned)
			return none, true, ended(cctx, err)
		}
		for _, w := range a.Warnings {
			common.AddWarning(cctx, w)
		}
		if notAsked(a) {
			p.stats.HandOvers = append(p.stats.HandOvers, contract.CalloutOutcomeUnreachable)
			continue
		}
		p.triesLeft -= a.TriesUsed
		p.attempts = append(p.attempts, a.Attempts...)
		for _, at := range a.Attempts {
			p.stats.Tries = append(p.stats.Tries, at.Kind.String())
		}
		if a.Failure == nil {
			p.stats.Tries = append(p.stats.Tries, contract.CalloutOutcomeOK)
			p.stats.HandOvers = append(p.stats.HandOvers, contract.CalloutOutcomeOK)
			return *a.Result, true, nil
		}
		p.stats.HandOvers = append(p.stats.HandOvers, a.Failure.Kind.String())
		p.lastTried = a.Failure
		if done, err := p.verdict(call.RepeatSafe); done {
			return none, true, err
		}
	}
	return none, false, nil
}

// notAsked reports whether an answer means the peer was never asked, so that
// the callout may be offered to the next one: the connection could not be
// opened, the peer's address failed validation, or the peer answered that it has
// no cnode for the work. A hand-over that was not connected is not enough on its
// own — one this pnode proved it cannot make at all is Terminal, and would fail
// identically for every peer.
func notAsked(a dispatch.HandOverAnswer) bool {
	return !a.Connected && (a.Failure == nil || a.Failure.Kind != contract.Terminal)
}

// mayHaveHandedOff reports whether a hand-over may have put the work on a
// cnode. Two answers prove it did not. One that is not Connected: the request
// could not be built or signed, the connection could not be opened, or the
// peer answered no_handoff having tried no cnode. And an authenticated
// no_handoff answer to a callout that is not repeat-safe: such a peer stops at
// its first try that is not NoHandOff (RunLocal, MayTryAnother), so no_handoff
// says that every try it made failed before its send. A repeat-safe peer may
// go on past a try that reached a cnode, so its no_handoff proves nothing.
func mayHaveHandedOff(a dispatch.HandOverAnswer, repeatSafe bool) bool {
	if !a.Connected {
		return false
	}
	noHandOff := a.Failure != nil && a.Failure.Kind == contract.NoHandOff
	return !noHandOff || repeatSafe
}

// nextPeer is the first of peers that was not asked yet in this pass.
func nextPeer(peers []contract.NodeInfo, asked map[string]struct{}) (contract.NodeInfo, bool) {
	for _, peer := range peers {
		if _, done := asked[peer.NodeID]; !done {
			return peer, true
		}
	}
	return contract.NodeInfo{}, false
}

// noTry records what a pass that made no try reported. A pass the callout's
// deadline stopped before it could look does not replace what a pass that did
// look found: whenever no try was ever made the answer is the absence of a
// compute member, not the deadline.
func (p *progress) noTry(failure *contract.CalloutFailure) {
	if p.noCnode != nil && errors.Is(failure, contract.ErrCalloutDeadline) {
		return
	}
	p.noCnode = failure
}

// verdict decides what a failed try means for the callout: done with the
// failure itself when its kind forbids another cnode, done with the attempts
// when no try is left, not done otherwise.
func (p *progress) verdict(repeatSafe bool) (bool, error) {
	if !p.lastTried.Kind.MayTryAnother(repeatSafe) {
		return true, withAttempts(p.lastTried, p.attempts)
	}
	if p.triesLeft <= 0 {
		return true, attemptsFailure(p.attempts, p.lastTried)
	}
	return false, nil
}

// stop is the error when nothing more can be done: the patience is spent, the
// ready budget of a callout that tried an endpoint is used up, the callout's
// deadline has passed, or its context ended for another reason.
// Attempts on record beat "no cnode": NO_COMPUTE_MEMBER_FOR_TAG is returned
// only when no try was ever made.
func (p *progress) stop(cctx context.Context) error {
	if err := cctx.Err(); err != nil && !calloutDeadlinePassed(cctx) {
		return ended(cctx, err)
	}
	if len(p.attempts) > 0 {
		return attemptsFailure(p.attempts, p.lastTried)
	}
	return p.noCnode
}

// waitForChange blocks until a cnode or a pnode came or went, the rest of the
// patience is spent, or ctx ends. It reports the time spent and whether a
// change ended the wait. The wait is on a signal, never a poll. A nil
// peersChanged — a Coordinator with no peers — never fires.
//
// A change and the timer can both be ready, and select then picks either: the
// time a change-ended wait reports is capped at the patience it was given, so
// the callout is never charged more patience than it has. A wait that ended on
// a change starts a new pass even when that leaves no patience at all — the
// change is what the patience was being spent on.
func waitForChange(ctx context.Context, localChanged, peersChanged <-chan struct{}, patienceLeft time.Duration) (time.Duration, bool) {
	start := time.Now() // realtime: callout wait and deadline
	timer := time.NewTimer(patienceLeft)
	defer timer.Stop()
	select {
	case <-localChanged:
		return min(time.Since(start), patienceLeft), true // realtime: callout wait and deadline
	case <-peersChanged:
		return min(time.Since(start), patienceLeft), true // realtime: callout wait and deadline
	case <-timer.C:
		return patienceLeft, false
	case <-ctx.Done():
		return min(time.Since(start), patienceLeft), false // realtime: callout wait and deadline
	}
}

// sleep waits for d. It reports the time spent and whether that was all of d:
// false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) (time.Duration, bool) {
	start := time.Now() // realtime: callout wait and deadline
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return d, true
	case <-ctx.Done():
		return min(time.Since(start), d), false // realtime: callout wait and deadline
	}
}

// calloutDeadlinePassed reports whether ctx ended because the callout's own
// deadline passed.
func calloutDeadlinePassed(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), contract.ErrCalloutDeadline)
}

// ended is the error for a callout whose context ended for a reason other than
// its own deadline. context.Cause tells the reasons apart:
//
//   - released by the fence — the callback this callout was made from belongs
//     to a cnode that was replaced — is CALLOUT_SUPERSEDED;
//   - stopped because the backend that coordinates the transaction could not
//     be asked (txcoord.ErrScopeInfra) is that failure;
//   - the caller going away, or its transactionTimeoutMillis, is ctxErr,
//     marked as the caller's departure.
//
// This is one of the two places that KNOW an error is the caller's own context
// ending rather than a failure that happens to carry a cancellation, so it says
// so: a door's error funnel logs a departed client quietly and without a
// ticket, and it does that on this marker alone. The marker leaves the context
// error itself intact, so a transactionTimeoutMillis that expired is still
// classified 408 upstream before any funnel sees it.
func ended(cctx context.Context, ctxErr error) error {
	cause := context.Cause(cctx)
	switch {
	case errors.Is(cause, txcoord.ErrSuperseded):
		return txcoord.NewSupersededError()
	case errors.Is(cause, txcoord.ErrScopeInfra):
		// The backend that coordinates the transaction could not be asked
		// whether the scope may go on: the callout fails closed.
		return cause
	}
	return common.ClientGone(ctxErr)
}
