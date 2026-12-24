package memory

import (
	"context"

	spi "github.com/cyoda/cyoda-go-spi"
)

// committedRows returns the committed entities of modelRef a search outside a
// transaction applies filter to: the model's entities at opts.PointInTime
// when it is set; at the current state, when filter's EQUALS leaves cover one
// of opts.UniqueKeys (spi.PlanKeyLookup), the holders of the lookup's claims
// (claimHoldersUnlocked); and its live entities otherwise. The pointers are
// the store's own; the caller copies what it returns.
//
// The holders are a superset of the entities filter matches, and the caller
// still applies filter to them, so the lookup changes only how rows are found.
// The claim map and the entities are read under one hold of entityMu, so the
// holders are the claims' current holders. A search inside a transaction never
// comes here: it reads the committed entities as of its snapshot, and a value
// a later commit moved would have the claims name its new holder and miss the
// one the snapshot holds.
func (s *EntityStore) committedRows(ctx context.Context, modelRef spi.ModelRef, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	var l spi.KeyLookup
	lookup := false
	if opts.PointInTime == nil {
		l, lookup = spi.PlanKeyLookup(filter, opts.UniqueKeys)
	}
	s.factory.entityMu.RLock()
	defer s.factory.entityMu.RUnlock()
	switch {
	case opts.PointInTime != nil:
		return s.getAllSnapshotPointersUnlocked(ctx, modelRef, *opts.PointInTime)
	case lookup:
		return s.claimHoldersUnlocked(modelRef, l), nil
	default:
		return s.currentStatePointersUnlocked(ctx, modelRef)
	}
}

// claimHoldersUnlocked returns the current version of each entity of modelRef
// that holds a claim of l.KeyID with one of l.Signatures. Caller must hold
// entityMu.
//
// A claim is inserted and released in the same critical section as the write
// that saves or deletes its holder, so its holder is a live entity of the
// claim's model; and an entity holds one claim of a key, so each holder is
// returned once.
func (s *EntityStore) claimHoldersUnlocked(modelRef spi.ModelRef, l spi.KeyLookup) []*spi.Entity {
	out := make([]*spi.Entity, 0, len(l.Signatures))
	for _, sig := range l.Signatures {
		id, ok := s.factory.uniqueClaims[claimKey{
			tenant: string(s.tenant), model: modelRef.EntityName, version: modelRef.ModelVersion,
			keyID: l.KeyID, signature: sig,
		}]
		if !ok {
			continue
		}
		versions := s.factory.entityData[s.tenant][id]
		out = append(out, versions[len(versions)-1].entity)
	}
	return out
}
