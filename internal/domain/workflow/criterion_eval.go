package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"

	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
	"github.com/cyoda/cyoda-go/internal/txcoord"
)

// criterionOutcome is the result of evaluating one criterion.
type criterionOutcome struct {
	matched bool
	// functions holds one record per function condition the evaluation
	// reached, in evaluation order. nil when the criterion holds none.
	functions []functionRecord
	// whole reports that the criterion is a single function condition.
	whole bool
}

// functionRecord is what happened to one function condition.
type functionRecord struct {
	path            string // JSON Pointer in the criterion; "" for a whole-criterion function
	name            string
	hasPreCheck     bool
	preCheck        any // the pre-check as written
	preCheckMatched bool
	called          bool
	matches         bool
	reason          string // the member's reason, capped
}

// auditValue is the record's entry in an audit event's `functions` list.
func (r functionRecord) auditValue() map[string]any {
	v := map[string]any{"path": r.path, "name": r.name, "called": r.called}
	if r.hasPreCheck {
		v["preCheck"] = r.preCheck
		v["preCheckMatched"] = r.preCheckMatched
	}
	if r.called {
		v["matches"] = r.matches
		if r.reason != "" {
			v["reason"] = r.reason
		}
	}
	return v
}

// auditFunctions is the `functions` list of an audit event: one entry per
// function condition the evaluation reached, in evaluation order.
func (o criterionOutcome) auditFunctions() []any {
	list := make([]any, len(o.functions))
	for i, r := range o.functions {
		list[i] = r.auditValue()
	}
	return list
}

// addFunctions adds `functions` to an event's data when the criterion holds
// a function condition.
func (o criterionOutcome) addFunctions(data map[string]any) {
	if o.functions != nil {
		data["functions"] = o.auditFunctions()
	}
}

// notMatchedReason explains a criterion that did not match. A criterion
// without a function condition, and a called whole-criterion function, keep
// the member's reason or the default. Otherwise every function condition
// reached is listed in order with what happened to it; no answer is singled
// out as the cause, because under NOT a true answer can refuse.
func (o criterionOutcome) notMatchedReason() string {
	if o.functions == nil {
		return defaultCriterionReason
	}
	if o.whole && o.functions[0].called {
		if r := o.functions[0].reason; r != "" {
			return r
		}
		return defaultCriterionReason
	}
	if len(o.functions) == 0 {
		return defaultCriterionReason
	}
	clauses := make([]string, 0, len(o.functions))
	for _, r := range o.functions {
		var b strings.Builder
		b.WriteString(r.name)
		b.WriteString(atPointer(r.path))
		if !r.called {
			b.WriteString(": pre-check did not match, not called")
		} else {
			fmt.Fprintf(&b, ": answered %t", r.matches)
			if r.reason != "" {
				b.WriteString(": ")
				b.WriteString(r.reason)
			}
		}
		clauses = append(clauses, b.String())
	}
	return capReason(strings.Join(clauses, "; "))
}

// eval matches the entity against the unit's prepared condition. It makes
// no callout and adds no record.
func (l *critLocal) eval(_ *Engine, _ *criterionContext, entity *spi.Entity, _ *[]functionRecord) (bool, error) {
	return l.match(entity)
}

// match reports whether entity matches the unit. A unit prepareLocalUnits has
// not prepared is refused, never matched: the zero spi.PreparedFilter matches
// every entity, so the unit holds a pointer and nil fails closed.
func (l *critLocal) match(entity *spi.Entity) (bool, error) {
	if l.prepared == nil {
		return false, fmt.Errorf("criterion condition%s was evaluated before it was prepared", atPointer(l.ptr))
	}
	return l.prepared.Match(entity.Data, entity.Meta), nil
}

// eval evaluates the members in declaration order and stops as soon as the
// group's value is known: AND at the first false member, OR at the first
// true one. Criteria and functions have no effects, so stopping changes
// which callouts are made, never the value.
func (g *critGroup) eval(e *Engine, cc *criterionContext, entity *spi.Entity, rec *[]functionRecord) (bool, error) {
	if g.op == "NOT" {
		v, err := g.members[0].eval(e, cc, entity, rec)
		if err != nil {
			return false, err
		}
		return !v, nil
	}
	stopOn := g.op == "OR"
	for _, m := range g.members {
		v, err := m.eval(e, cc, entity, rec)
		if err != nil {
			return false, err
		}
		if v == stopOn {
			return stopOn, nil
		}
	}
	return !stopOn, nil
}

// eval makes the callout unless the pre-check does not match, in which case
// the function condition is false.
func (f *critFunction) eval(e *Engine, cc *criterionContext, entity *spi.Entity, rec *[]functionRecord) (bool, error) {
	r := functionRecord{path: f.ptr, name: f.fn.Name}
	if f.preCheck != nil {
		r.hasPreCheck, r.preCheck = true, f.preCheckValue
		matched, err := f.preCheck.match(entity)
		if err != nil {
			return false, err
		}
		r.preCheckMatched = matched
		if !r.preCheckMatched {
			*rec = append(*rec, r)
			return false, nil
		}
	}
	matches, reason, err := e.dispatchCriterionFunction(cc, entity, f.raw)
	if err != nil {
		return false, err
	}
	r.called, r.matches, r.reason = true, matches, capReason(reason)
	*rec = append(*rec, r)
	return matches, nil
}

// dispatchCriterionFunction makes one criterion callout with the function
// condition's own JSON.
func (e *Engine) dispatchCriterionFunction(cc *criterionContext, entity *spi.Entity, raw json.RawMessage) (bool, string, error) {
	// The transaction holds the anchor as it is before the callout,
	// in the chain's scope, before Pause releases the gate. A read
	// passes no transaction id and saves nothing.
	if err := e.saveAnchorBeforeCallout(cc.ctx, entity, cc.txID); err != nil {
		return false, "", err
	}
	// Pause this chain's scope across the blocking FUNCTION-criterion
	// dispatch — same rationale as executeSyncProcessor: the callout can
	// re-enter with a descendant joined callback on the same txID. No-op for
	// the owner and for calls that joined no transaction. The explicit resume
	// retakes the gate and checks the chain's scope before the chain carries
	// on; the deferred one covers a panicking dispatch.
	resume := txcoord.Pause(cc.ctx)
	defer resume()
	callCtx, stop := runCallCtx(cc.ctx)
	defer stop()
	matches, reason, err := e.extProc.DispatchCriteria(callCtx, entity, raw, cc.target, cc.workflowName, cc.transitionName, "", cc.txID)
	stop()
	if rerr := resume(); rerr != nil {
		return false, "", rerr
	}
	return matches, reason, err
}

// prepareLocalUnits checks every local unit of a criterion against the
// entity's model and prepares it, before any callout: a fault in any unit —
// also one evaluation would not reach — fails the criterion.
//
// The checks that depend on the criterion alone (operators, operand shapes,
// patterns, built-in fields) ran at import, the only path that stores a
// workflow. The checks that depend on the model run here, on the sequence a
// search condition gets (search.ValidateConditionsOnModel): every data path
// is declared and every operand has a type of its field, decided after one
// refresh when the schema this node holds refuses. A model may be declared or
// widened after the workflow that names it, so import cannot decide them.
//
// A refusal matches ErrCriterionRefused, and the save answers it as 400 WORKFLOW_FAILED
// with the refusal as its detail: the client asked to save an entity and did
// not send the criterion. A model that cannot be read or refreshed wraps
// ErrCriterionTypingInfra. It is checked first, so an outage is never
// reported as a fault of the criterion, and the criterion never evaluates
// without the types a correct answer needs.
func (e *Engine) prepareLocalUnits(ctx context.Context, entity *spi.Entity, units []*critLocal) error {
	if len(units) == 0 {
		return nil
	}
	ref := entity.Meta.ModelRef
	conds := make([]predicate.Condition, len(units))
	namesData := false
	for i, u := range units {
		conds[i] = u.cond
		namesData = namesData || len(search.ConditionFieldPaths(u.cond)) > 0
	}

	// A criterion on built-in fields alone needs no model, so it does not
	// depend on the model store.
	var modelStore spi.ModelStore
	if namesData {
		var err error
		if modelStore, err = e.factory.ModelStore(ctx); err != nil {
			return fmt.Errorf("%w: model store unavailable: %w", ErrCriterionTypingInfra, err)
		}
	}
	fields, err := search.ValidateConditionsOnModel(ctx, modelStore, ref, conds, nil,
		func() (map[string]schema.FieldDescriptor, error) {
			fields, err := search.LoadFieldsMap(ctx, modelStore, ref)
			if err != nil {
				return nil, fmt.Errorf("%w: model %s/%s: %w", ErrCriterionTypingInfra, ref.EntityName, ref.ModelVersion, err)
			}
			return fields, nil
		})
	if errors.Is(err, ErrCriterionTypingInfra) {
		return err
	}
	if errors.Is(err, search.ErrPathRefreshInfra) {
		return fmt.Errorf("%w: %w", ErrCriterionTypingInfra, err)
	}
	if err != nil {
		return &criterionRefusedError{err}
	}

	// Typed by the fields the conditions were accepted on.
	for _, u := range units {
		filter, err := spi.ConditionToFilter(u.cond, fields)
		if err != nil {
			return &criterionRefusedError{err}
		}
		prepared, err := spi.Prepare(filter)
		if err != nil {
			return &criterionRefusedError{err}
		}
		u.prepared = &prepared
	}
	return nil
}
