package memory

import (
	"context"
	"fmt"
	"sort"

	spi "github.com/cyoda/cyoda-go-spi"
)

// Compile-time check that *EntityStore implements spi.EntityStore.
var _ spi.EntityStore = (*EntityStore)(nil)

// Search implements spi.EntityStore.Search for the in-memory entity store. It produces
// the same result set that GetPage + spi.Prepare(filter).Match would for the
// same transaction state, but filters/orders/bounds with the canonical SPI
// helpers (spi.Prepare/PreparedFilter.Match, spi.LessByOrder,
// spi.MergeBounded) so every backend agrees. Search is bounded-or-fail:
// opts.Limit >= 1 is REQUIRED and caps the matched set; a matched set larger
// than the limit is spi.ErrSearchResultLimitExceeded, never a truncated
// prefix. opts.Limit <= 0 is a contract violation, rejected up front.
//
// Two branches:
//   - outside a transaction, or with PointInTime set, which ignores an
//     ambient transaction as GetPage does: the committed entities
//     (committedRows). No read-set.
//   - in a transaction without PointInTime: the transaction's view
//     (liveInTx), its own writes included. Returned committed ids enter
//     tx.ReadSet ONLY when opts.TrackingRead is set (unlike GetPage, which
//     records every read unconditionally).
//
// Both filter, sort and bound in matchSortBounded.
func (s *EntityStore) Search(ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	if opts.Limit <= 0 {
		return nil, fmt.Errorf("search: limit must be >= 1")
	}
	// Same path checks the sqlite and postgres backends run at their Search
	// boundary, in the same order, so a malformed filter path, an unknown
	// meta sort path or a malformed data sort path is classified identically
	// on every backend rather than degrading to an empty page here.
	if err := validateFilterPaths(filter); err != nil {
		return nil, err
	}
	if err := validateOrderSpecs(opts.OrderBy); err != nil {
		return nil, err
	}

	modelRef := spi.ModelRef{EntityName: opts.ModelName, ModelVersion: opts.ModelVersion}
	tx := spi.GetTransaction(ctx)

	// Prepare once per query. A leaf spi.Prepare genuinely
	// cannot evaluate (a malformed pattern, an unrecognized meta path, ...)
	// fails the search outright rather than degrading to an empty page — see
	// .claude/rules/correctness-over-availability.md.
	pf, err := spi.Prepare(filter)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}

	if tx == nil || opts.PointInTime != nil {
		// Committed only; an instant ignores any ambient transaction, as on
		// GetPage. The candidates (committedRows), then filter/sort/bound
		// outside the store's lock.
		committed, err := s.committedRows(ctx, modelRef, filter, opts)
		if err != nil {
			return nil, fmt.Errorf("Search: %w", err)
		}
		return matchSortBounded(ctx, pf, committed, opts.OrderBy, opts.Limit)
	}

	// In-transaction: hold tx.OpMu.RLock for the whole operation so Commit/
	// Rollback (which take tx.OpMu.Lock) cannot race with our reads of
	// tx.Buffer / tx.Deletes and our write to tx.ReadSet. Lock order:
	// tx.OpMu before factory.entityMu (matches Save/GetPage and txmanager.Commit).
	tx.OpMu.RLock()
	defer tx.OpMu.RUnlock()
	if tx.RolledBack {
		return nil, fmt.Errorf("Search: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
	}
	if tx.Closed {
		return nil, fmt.Errorf("Search: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
	}

	// The transaction's own writes are in the view already, so its matches
	// are filtered, sorted and bounded like committed ones.
	live, err := s.liveInTx(ctx, tx, modelRef)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}
	rows, err := live.rows(ctx)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}
	page, err := matchSortBounded(ctx, pf, rows, opts.OrderBy, opts.Limit)
	if err != nil {
		return nil, err
	}

	// Read-set recording is CONDITIONAL on TrackingRead (GetPage records
	// unconditionally). Only committed rows (not in the buffer — those are
	// own-writes already in the write-set) enter the read-set. Bounded-or-fail
	// means page is exactly the matched set — there is no smaller page to
	// under-record against. Still under tx.OpMu.RLock (held via defer for the
	// whole function).
	if opts.TrackingRead {
		for _, e := range page {
			if _, buffered := tx.Buffer[e.Meta.ID]; !buffered {
				tx.ReadSet[e.Meta.ID] = true
			}
		}
	}
	return page, nil
}

// matchSortBounded filters rows with a prepared filter, orders with
// spi.LessByOrder, and enforces the bounded-or-fail cap: the whole matched
// set must fit within limit (>= 1, validated by the caller), or the result
// is spi.ErrSearchResultLimitExceeded rather than a truncated prefix.
//
// It takes an already-prepared filter so the caller pays the operand parse,
// type bucketing and regex compilation once per query rather than once per row.
func matchSortBounded(ctx context.Context, pf spi.PreparedFilter, rows []*spi.Entity, order []spi.OrderSpec, limit int) ([]*spi.Entity, error) {
	filtered := make([]*spi.Entity, 0, len(rows))
	for i, e := range rows {
		// Amortized cancellation check (spec D5): checked every 1024 rows
		// (i&1023==0, true at i==0 too) so an already-expired or
		// since-expired ctx aborts the scan instead of returning a full
		// result set computed past the client's deadline.
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("Search: %w", err)
			}
		}
		if pf.Match(e.Data, e.Meta) {
			filtered = append(filtered, copyEntity(e))
			// Short-circuit before sorting: the result is an error either way.
			if len(filtered) > limit {
				return nil, fmt.Errorf("search: more than %d matches: %w", limit, spi.ErrSearchResultLimitExceeded)
			}
		}
	}
	if err := sortByOrder(ctx, filtered, order); err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}
	return filtered, nil
}

// sortByOrder sorts entities in place by the canonical spi.LessByOrder
// comparator. LessByOrder is a strict total order (entity_id ascending
// tiebreaker), so a plain sort is deterministic across backends. A single
// ctx check gates the O(n log n) sort itself — the filter loop that built
// rows already paid for amortized checks over the scan, but the sort is a
// separate unit of work worth gating on its own before it runs.
func sortByOrder(ctx context.Context, rows []*spi.Entity, order []spi.OrderSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sort.Slice(rows, func(i, j int) bool {
		return spi.LessByOrder(rows[i], rows[j], order)
	})
	return nil
}
