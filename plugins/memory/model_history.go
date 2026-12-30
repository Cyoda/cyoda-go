package memory

import (
	"context"
	"sort"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// modelHistory is one model's live entities at every instant, derived from
// the version history in StoreFactory.entityData. appendVersion keeps the two
// together. Submit times strictly increase from one write to the next (see
// nextSubmitTime), so both lists below are in time order, and the entries of
// one submit time belong to one commit or one DeleteAll.
//
// A write keeps the tree nodes on the path to its entity, some 32 bytes for
// each doubling of the model's size, for as long as the version it records.
type modelHistory struct {
	// versions holds the live entities from each instant at which they
	// changed until the next. A published tree never changes, so a reader
	// needs entityMu only to find it.
	versions []modelVersion
	// states holds, for each state, the number of live entities in it from
	// each instant at which that number changed until the next.
	states map[string][]stateCount
}

type modelVersion struct {
	from time.Time
	live *entityTree
}

type stateCount struct {
	from time.Time
	n    int64
}

// lastFrom returns the entry in force at the given instant, the newest when
// at is nil: the last of entries that starts at or before it. The zero value
// when there is none.
func lastFrom[E any](entries []E, from func(E) time.Time, at *time.Time) E {
	n := len(entries)
	if at != nil {
		n = sort.Search(n, func(i int) bool { return from(entries[i]).After(*at) })
	}
	if n == 0 {
		var none E
		return none
	}
	return entries[n-1]
}

// setFrom appends entry, or puts it in place of the last one when that starts
// at the same instant.
func setFrom[E any](entries []E, from func(E) time.Time, entry E) []E {
	if n := len(entries); n > 0 && from(entries[n-1]).Equal(from(entry)) {
		entries[n-1] = entry
		return entries
	}
	return append(entries, entry)
}

func (v modelVersion) start() time.Time { return v.from }
func (c stateCount) start() time.Time   { return c.from }

// liveAt returns the entities live at the given instant, or now when at is
// nil. A nil history has none.
func (h *modelHistory) liveAt(at *time.Time) *entityTree {
	if h == nil {
		return nil
	}
	return lastFrom(h.versions, modelVersion.start, at).live
}

// stateCountsAt returns the number of entities live at the given instant, or
// now when at is nil, by state. A state may be there with a count of 0.
func (h *modelHistory) stateCountsAt(at *time.Time) map[string]int64 {
	counts := make(map[string]int64)
	if h == nil {
		return counts
	}
	for state, entries := range h.states {
		counts[state] = lastFrom(entries, stateCount.start, at).n
	}
	return counts
}

// record makes next, live from the given instant, take the place of prev.
// prev is nil for an entity that was not live, next for one that is deleted.
func (h *modelHistory) record(from time.Time, prev, next *spi.Entity) {
	live := h.liveAt(nil)
	if next != nil {
		live = live.with(next)
	} else {
		live = live.without(prev.Meta.ID)
	}
	h.versions = setFrom(h.versions, modelVersion.start, modelVersion{from: from, live: live})

	if prev != nil && next != nil && prev.Meta.State == next.Meta.State {
		return
	}
	if prev != nil {
		h.addToState(from, prev.Meta.State, -1)
	}
	if next != nil {
		h.addToState(from, next.Meta.State, 1)
	}
}

func (h *modelHistory) addToState(from time.Time, state string, delta int64) {
	entries := h.states[state]
	n := lastFrom(entries, stateCount.start, nil).n + delta
	h.states[state] = setFrom(entries, stateCount.start, stateCount{from: from, n: n})
}

// appendVersion appends v to the history of entity id and brings the history
// of its model up to date. Every version is written here. Caller must hold
// entityMu for writing.
func (f *StoreFactory) appendVersion(tid spi.TenantID, id string, v entityVersion) {
	if f.entityData[tid] == nil {
		f.entityData[tid] = make(map[string][]entityVersion)
		f.modelHistories[tid] = make(map[spi.ModelRef]*modelHistory)
	}
	versions := f.entityData[tid][id]
	var prev *spi.Entity // nil when the entity is new or deleted
	if len(versions) > 0 {
		prev = versions[len(versions)-1].entity
	}
	// invariant: appended versions are immutable post-publish; see entityVersion godoc.
	f.entityData[tid][id] = append(versions, v)

	// Every write path refuses to change an entity's model (see
	// modelRefOfLocked), so prev and v are of one model.
	var ref spi.ModelRef
	switch {
	case v.entity != nil:
		ref = v.entity.Meta.ModelRef
	case prev != nil:
		ref = prev.Meta.ModelRef
	default:
		return // created and deleted in one transaction: never live
	}
	h := f.modelHistories[tid][ref]
	if h == nil {
		h = &modelHistory{states: make(map[string][]stateCount)}
		f.modelHistories[tid][ref] = h
	}
	h.record(v.submitTime, prev, v.entity)
}

// liveAt returns ref's committed entities live at the given instant, or now
// when at is nil. The tree and its entities never change, so the caller reads
// them without a lock; it copies an entity before returning it to a client of
// the store that may change it.
func (s *EntityStore) liveAt(ctx context.Context, ref spi.ModelRef, at *time.Time) (*entityTree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()
	return s.factory.modelHistories[s.tenant][ref].liveAt(at), nil
}

// liveInTx returns the transaction's view of ref: the entities live at its
// snapshot, with its own writes and deletes applied. A buffered entity is
// replaced by a later write, never changed, so the view keeps its pointer.
// Caller holds tx.OpMu.RLock.
func (s *EntityStore) liveInTx(ctx context.Context, tx *spi.TransactionState, ref spi.ModelRef) (*entityTree, error) {
	live, err := s.liveAt(ctx, ref, &tx.SnapshotTime)
	if err != nil {
		return nil, err
	}
	for id := range tx.Deletes {
		live = live.without(id)
	}
	for _, e := range tx.Buffer {
		if e.Meta.ModelRef == ref {
			live = live.with(e)
		}
	}
	return live, nil
}

// stateCountsAt returns the number of ref's committed entities live at the
// given instant, or now when at is nil, by state.
func (s *EntityStore) stateCountsAt(ctx context.Context, ref spi.ModelRef, at *time.Time) (map[string]int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()
	return s.factory.modelHistories[s.tenant][ref].stateCountsAt(at), nil
}

// stateCountsInTx is stateCountsAt for the transaction's view of ref (see
// liveInTx). Caller holds tx.OpMu.RLock.
func (s *EntityStore) stateCountsInTx(ctx context.Context, tx *spi.TransactionState, ref spi.ModelRef) (map[string]int64, error) {
	counts, err := s.stateCountsAt(ctx, ref, &tx.SnapshotTime)
	if err != nil {
		return nil, err
	}
	live, err := s.liveAt(ctx, ref, &tx.SnapshotTime)
	if err != nil {
		return nil, err
	}
	leave := func(id string) {
		if e := live.get(id); e != nil {
			counts[e.Meta.State]--
		}
	}
	for id := range tx.Deletes {
		leave(id)
	}
	for id, e := range tx.Buffer { // no id is in both Deletes and Buffer
		if e.Meta.ModelRef == ref {
			leave(id)
			counts[e.Meta.State]++
		}
	}
	return counts, nil
}

// rows returns the tree's entities in id order, not copied. It gives up when
// ctx is done, which it checks every 1024 entities.
func (t *entityTree) rows(ctx context.Context) ([]*spi.Entity, error) {
	rows := make([]*spi.Entity, 0, t.len())
	var err error
	t.walk(func(e *spi.Entity) bool {
		if len(rows)&1023 == 0 {
			if err = ctx.Err(); err != nil {
				return false
			}
		}
		rows = append(rows, e)
		return true
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}
