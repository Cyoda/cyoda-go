package sqlite

import (
	"context"
	"fmt"
	"sort"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
)

// Search implements spi.EntityStore.Search for the SQLite entity store. The
// compile-time check that *entityStore implements spi.EntityStore lives in
// entity_store.go.
//
// Search is bounded-or-fail: opts.Limit >= 1 is REQUIRED, a cap on the matched
// set, not a page size. A matched set larger than Limit is
// spi.ErrSearchResultLimitExceeded, never a truncated prefix; exactly-at-limit
// succeeds. opts.Limit <= 0 is a contract violation — Search returns an error
// rather than treating it as "unbounded" or substituting a default of its own
// (see spi.EntityStore.Search's doc comment; the engine resolves the direct-search
// default before calling, so Search itself never needs to guess a bound).
//
// Three branches, all producing the same result set that
// GetPage + spi.Prepare(filter).Match would for the same transaction state:
//   - non-tx (or in-tx point-in-time): committed pushdown via searchCommitted —
//     the query planner pushes pushable predicates to SQL and post-filters the
//     residual in Go; the bound is enforced in SQL (LIMIT limit+1, so the extra
//     row is the proof of overflow) when no residual exists, or by counting
//     matches as they stream in Go when a residual post-filter is active. In-tx
//     PIT is committed-only (no buffer overlay, no read-set).
//   - in-tx, PointInTime==nil: read-your-own-writes overlay via searchTxOverlay —
//     a bounded streaming merge (spi.MergeBounded) of the committed snapshot (at
//     tx.SnapshotTime, suppressing tx.Deletes and buffered ids) with the matching
//     buffer entries. Returned committed ids enter tx.ReadSet only when
//     opts.TrackingRead is set — under bounded-or-fail that is exactly the
//     matched set, since there is no page smaller than it.
func (s *entityStore) Search(ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	if opts.Limit <= 0 {
		return nil, fmt.Errorf("search: limit must be >= 1, got %d", opts.Limit)
	}
	if err := validateFilterPaths(filter); err != nil {
		return nil, err
	}
	if err := validateOrderSpecs(opts.OrderBy); err != nil {
		return nil, err
	}

	tx := spi.GetTransaction(ctx)
	if tx != nil && opts.PointInTime == nil {
		return s.searchTxOverlay(ctx, tx, filter, opts)
	}
	// Non-tx (committed pushdown) or in-tx point-in-time (committed-only, unchanged).
	return s.searchCommitted(ctx, filter, opts)
}

// searchCommitted runs the committed pushdown: plan the filter (committedPlan,
// which adds a unique-key lookup where one applies), push the pushable portion
// to SQL, post-filter the residual in Go, and enforce the bounded-or-fail cap.
// Used by the non-tx path and the in-tx point-in-time path (committed-only).
//
// The result bound (opts.Limit) is the only bound over the streamed rows. The
// residual scan itself is unmetered: time-unbounded work is the caller's to
// bound, via the direct-search timeout or async job cancellation, never the
// backend's.
func (s *entityStore) searchCommitted(ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	plan, err := s.committedPlan(filter, opts)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}

	baseQuery, baseArgs, err := s.committedSearchQuery(plan, opts)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, baseQuery, baseArgs...)
	if err != nil {
		return nil, fmt.Errorf("search query: %w", err)
	}
	defer rows.Close()

	var results []*spi.Entity
	scanned := 0

	for rows.Next() {
		// Amortized cancellation check (spec D5): checked every 1024 rows
		// (scanned&1023==0, true at scanned==0 too) so an already-expired or
		// since-expired ctx aborts the scan deterministically instead of
		// depending on database/sql's/the driver's own cancellation timing.
		if scanned&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("Search: %w", err)
			}
		}
		scanned++

		e, scanErr := scanEntity(rows)
		if scanErr != nil {
			return nil, scanErr
		}

		if plan.residual != nil && !evaluateFilter(*plan.residual, e) {
			continue
		}

		results = append(results, e)
		if len(results) > opts.Limit {
			return nil, fmt.Errorf("search: more than %d matches: %w", opts.Limit, spi.ErrSearchResultLimitExceeded)
		}
	}

	if err := rows.Err(); err != nil {
		// Prefer ctx.Err() over the raw driver error when the row stream
		// ended because the deadline fired: the sqlite driver's own
		// interrupt mechanism can surface a driver-specific error (e.g.
		// "sqlite3: interrupted") that does not chain to
		// context.DeadlineExceeded/Canceled on its own. Checking ctx here
		// guarantees the caller always gets a deterministic, chainable
		// error when cancellation is the actual cause.
		if cErr := ctx.Err(); cErr != nil {
			return nil, fmt.Errorf("Search: %w", cErr)
		}
		return nil, fmt.Errorf("row iteration: %w", err)
	}

	return results, nil
}

// committedSearchQuery returns the statement searchCommitted runs: the
// committed rows plan's WHERE admits, at opts.PointInTime when it is set.
//
// With no residual the bound is in the SQL. It asks for limit+1: the extra row
// is the proof that the matched set does not fit, which is what
// bounded-or-fail must report instead of truncating to limit. With a residual
// there is no bound, because the re-check may drop any of the rows.
func (s *entityStore) committedSearchQuery(plan sqlPlan, opts spi.SearchOptions) (string, []any, error) {
	limit := -1
	if plan.residual == nil {
		limit = opts.Limit + 1
	}
	if opts.PointInTime != nil {
		return s.snapshotRowsQuery(opts, timeToMicro(*opts.PointInTime), plan, opts.OrderBy, limit, 0)
	}
	return s.currentRowsQuery(opts, plan, opts.OrderBy, limit)
}

// currentRowsQuery returns the statement selecting full rows (scanEntity's
// shape) of the current version of each live entity of the model that plan's
// WHERE admits, ordered by order (orderKeys's order), at most limit of
// them (-1: no bound). Current-state Search and Iterate run it.
//
// When the order is entity_id alone, in either direction (no order given, or
// an explicit id order), idx_entities_model_id serves it: the statement sorts
// nothing and reads each row's data once, for output. Any other order needs a
// sort, so the statement is late-materialised (lateRowsQuery).
func (s *entityStore) currentRowsQuery(opts spi.SearchOptions, plan sqlPlan, order []spi.OrderSpec, limit int) (string, []any, error) {
	base := func(projection string) (string, []any) {
		return `SELECT ` + projection + `
		        FROM entities
		        WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND deleted = 0`,
			[]any{string(s.tenantID), opts.ModelName, opts.ModelVersion}
	}
	keys, err := orderKeys(order, "")
	if err != nil {
		return "", nil, err
	}
	if !entityIDOrder(keys) {
		return lateRowsQuery(base, "", "rowid", "entities", plan, order, limit, 0)
	}
	query, args := base(entityColumnList)
	if plan.where != "" {
		query += " AND (" + plan.where + ")"
		args = append(args, plan.args...)
	}
	query += orderByClause(keys)
	if limit >= 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	return query, args, nil
}

// entityIDOrder reports whether keys (orderKeys's keys, built with no table
// prefix) order by entity_id alone, in either direction, in its stored
// (binary) collation: the order an index ending in entity_id serves.
func entityIDOrder(keys []orderKey) bool {
	return len(keys) == 1 && (keys[0].expr == "entity_id" || keys[0].expr == "entity_id COLLATE BINARY")
}

// snapshotBase selects projection from the latest non-deleted version of
// each entity of the model as of snapshotMicro. The derived table ev carries
// versionColumns (versionAsEntity or versionMetaAsEntity) under the entities
// column names; the data, where present, is the stored JSONB BLOB, which
// filter, sort, group and aggregate expressions read directly. A caller
// appends " AND (...)" to the WHERE.
//
// Uses submit_time <= ? (non-strict) matching the memory plugin's convention
// (!v.submitTime.After(snapshotTime)) and all other snapshot queries in this
// package (getSnapshot, GetAsAt, the tx overlay in tx_overlay.go, DeleteAll
// tx).
func (s *entityStore) snapshotBase(projection, versionColumns string, opts spi.SearchOptions, snapshotMicro int64) (string, []any) {
	query := latestVersions(projection, versionColumns,
		"tenant_id = ? AND model_name = ? AND model_version = ? AND submit_time <= ?") +
		" WHERE ev.change_type != 'DELETED'"
	args := []any{string(s.tenantID), opts.ModelName, opts.ModelVersion, snapshotMicro, string(s.tenantID)}
	return query, args
}

// snapshotRowsQuery returns the statement selecting full rows (scanEntity's
// shape) of the latest non-deleted version of each entity of the model as of
// snapshotMicro that plan's WHERE admits, ordered by order (orderKeys's
// order), at most limit of them (-1: no bound) after skipping offset. Every
// point-in-time and in-transaction full-row read runs it, so they all agree
// with getSnapshot. No index serves any order of the latest-version join, not
// even entity_id order (the join is driven by the submit-time index and
// sorts), so the statement is always late-materialised (lateRowsQuery).
func (s *entityStore) snapshotRowsQuery(opts spi.SearchOptions, snapshotMicro int64, plan sqlPlan, order []spi.OrderSpec, limit, offset int) (string, []any, error) {
	base := func(projection string) (string, []any) {
		return s.snapshotBase(projection, versionAsEntity+", ev.rowid AS rid", opts, snapshotMicro)
	}
	return lateRowsQuery(base, "ev", "ev.rid", "entity_versions", plan, order, limit, offset)
}

// lateRowsQuery returns a full-row statement whose data is read late. A
// subquery k applies plan's filter, the ORDER BY and the LIMIT/OFFSET over the
// metadata columns, each sort key (ok_N) and the row's rowid in table; the
// outer query fetches the data of k's rows by rowid and renders it as JSON
// text. A sort therefore orders keys, not documents, and a page reads the data
// of its own rows only. A row whose data a filter or sort key also reads has
// it read twice: once in k, once for output.
//
// base(projection) selects projection from the candidate rows, with a WHERE
// the filter is appended to; its columns carry the entities column names
// (qualified by prefix when prefix is not empty), and ridExpr names the row's
// rowid in table. The outer ORDER BY repeats k's order over k's columns:
// SQLite takes it from the subquery and does not sort again. The subquery
// always has a LIMIT (-1 when unbounded), which keeps SQLite from flattening
// it into the outer query; CROSS JOIN keeps k the outer loop.
func lateRowsQuery(base func(projection string) (string, []any), prefix, ridExpr, table string, plan sqlPlan, order []spi.OrderSpec, limit, offset int) (string, []any, error) {
	keys, err := orderKeys(order, prefix)
	if err != nil {
		return "", nil, err
	}
	columns := entityMetaColumns
	if prefix != "" {
		columns = qualifiedColumns(prefix, entityMetaColumns)
	}
	projection := columns + ", " + ridExpr + " AS rid"
	outerKeys := make([]orderKey, len(keys))
	for i, k := range keys {
		projection += fmt.Sprintf(", %s AS ok_%d", k.expr, i)
		outerKeys[i] = orderKey{expr: fmt.Sprintf("k.ok_%d", i), suffix: k.suffix}
	}
	query, args := base(projection)
	if plan.where != "" {
		query += " AND (" + plan.where + ")"
		args = append(args, plan.args...)
	}
	query += orderByClause(keys) + " LIMIT ? OFFSET ?"
	args = append(args, limit, offset)
	query = `SELECT ` + qualifiedColumns("k", entityMetaColumns) + `, json(d.data) AS data
	         FROM (` + query + `) k
	         CROSS JOIN ` + table + ` d ON d.rowid = k.rid` +
		orderByClause(outerKeys)
	return query, args, nil
}

// sortEntitiesByOrder sorts entities in place by the canonical spi.LessByOrder
// comparator (a strict total order with an entity_id ascending tiebreaker), so
// the buffer `adds` slice is ordered identically to the SQL ORDER BY stream
// before the merge.
//
// A single ctx check gates the O(n log n) sort itself (spec D5's pre-sort
// check): the buffer-match loop that built rows already pays for its own
// amortized checks over the scan, but the sort is a separate unit of Go-only
// work worth gating on its own before it runs.
func sortEntitiesByOrder(ctx context.Context, rows []*spi.Entity, order []spi.OrderSpec) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("Search: %w", err)
	}
	sort.Slice(rows, func(i, j int) bool {
		return spi.LessByOrder(rows[i], rows[j], order)
	})
	return nil
}

// searchTxOverlay implements the in-transaction read-your-own-writes overlay for
// PointInTime==nil: a bounded streaming merge (spi.MergeBounded) of the committed
// snapshot at tx.SnapshotTime with the tx's matching buffered writes.
//
// Committed candidates are streamed in ORDER BY order WITHOUT SQL LIMIT (the
// bound is enforced by MergeBounded over the merged committed+buffered
// sequence, not by SQL alone, since a buffered own-write can itself be what
// pushes the total over the cap). The residual post-filter still applies to the
// committed stream, so a filter whose pushable part narrows the candidate set
// does not full-scan. The scan itself is unmetered and opts.Limit is the only
// bound, exactly as in searchCommitted.
//
// The whole operation runs under tx.OpMu.RLock (fail fast on tx.RolledBack or
// tx.Closed) so Commit/Rollback (which take tx.OpMu.Lock) cannot race our
// reads of tx.Buffer/tx.Deletes or our write to tx.ReadSet. Lock order:
// tx.OpMu before the sql.DB query — identical to Save/GetPage in this package.
func (s *entityStore) searchTxOverlay(ctx context.Context, tx *spi.TransactionState, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	modelRef := spi.ModelRef{EntityName: opts.ModelName, ModelVersion: opts.ModelVersion}
	plan, err := planFor(filter)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}
	// The transaction's own writes never pass through plan.where, so they are
	// matched with the whole filter even where plan.residual is nil. planFor
	// has prepared the same filter, so this call cannot fail.
	pf, _ := spi.Prepare(filter)

	// Committed candidate SQL: snapshot at tx.SnapshotTime, ORDER BY, no LIMIT.
	baseQuery, baseArgs, err := s.snapshotRowsQuery(opts, timeToMicro(tx.SnapshotTime), plan, opts.OrderBy, -1, 0)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}

	var results []*spi.Entity
	err = func() error {
		tx.OpMu.RLock()
		defer tx.OpMu.RUnlock()
		if tx.RolledBack {
			return fmt.Errorf("Search: %w (txID=%s)", spi.ErrTxRolledBack, tx.ID)
		}
		if tx.Closed {
			return fmt.Errorf("Search: %w (txID=%s)", spi.ErrTxAlreadyCommitted, tx.ID)
		}

		rows, err := s.db.QueryContext(ctx, baseQuery, baseArgs...)
		if err != nil {
			return fmt.Errorf("search query: %w", err)
		}
		defer rows.Close()

		// Lazy committed source: scan one row per call, apply the residual
		// post-filter. Never drains into a slice.
		scanned := 0
		next := func() (*spi.Entity, bool, error) {
			for rows.Next() {
				// Amortized cancellation check (spec D5): same shape as
				// searchCommitted's row loop — checked every 1024 rows so an
				// expired ctx aborts the streamed merge deterministically.
				if scanned&1023 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, false, fmt.Errorf("Search: %w", err)
					}
				}
				scanned++
				e, scanErr := scanEntity(rows)
				if scanErr != nil {
					return nil, false, scanErr
				}
				if plan.residual != nil && !evaluateFilter(*plan.residual, e) {
					continue
				}
				return e, true, nil
			}
			if err := rows.Err(); err != nil {
				// Prefer ctx.Err() over the raw driver error — see the
				// matching comment in searchCommitted.
				if cErr := ctx.Err(); cErr != nil {
					return nil, false, fmt.Errorf("Search: %w", cErr)
				}
				return nil, false, fmt.Errorf("row iteration: %w", err)
			}
			return nil, false, nil
		}

		// adds = matching buffered own-writes for this model, excluding staged
		// deletes. copyEntity so no store-internal pointer escapes the lock.
		adds := make([]*spi.Entity, 0, len(tx.Buffer))
		addI := 0
		for id, e := range tx.Buffer {
			// Amortized cancellation check (spec D5): this loop is pure Go
			// (no SQL), so it has no other cancellation signal — checked
			// every 1024 entries so a large buffer under an expiring ctx
			// aborts promptly instead of scanning to completion regardless
			// of the deadline.
			if addI&1023 == 0 {
				if err := ctx.Err(); err != nil {
					return fmt.Errorf("Search: %w", err)
				}
			}
			addI++
			if tx.Deletes[id] {
				continue
			}
			if e.Meta.ModelRef != modelRef {
				continue
			}
			if pf.Match(e.Data, e.Meta) {
				adds = append(adds, copyEntity(e))
			}
		}
		if err := sortEntitiesByOrder(ctx, adds, opts.OrderBy); err != nil {
			return err
		}

		// A committed row is suppressed if staged for delete OR shadowed by a
		// buffered own-write (the buffered version, if matching, arrives via adds).
		deleted := func(id string) bool {
			if tx.Deletes[id] {
				return true
			}
			_, buffered := tx.Buffer[id]
			return buffered
		}

		page, mErr := spi.MergeBounded(next, adds, deleted, opts.OrderBy, opts.Limit)
		if mErr != nil {
			return mErr
		}

		// Read-set recording is CONDITIONAL on TrackingRead (unlike GetPage, which
		// records unconditionally). Only returned committed rows (not buffered —
		// those are own-writes already in the write-set) enter the read-set.
		// Under bounded-or-fail, page IS the whole matched committed+buffered
		// set (MergeBounded fails rather than truncating it), so this records
		// every matching committed row, not an arbitrary window of them — a
		// transaction that reads a predicate now has the entire matched set
		// validated at commit under first-committer-wins.
		if opts.TrackingRead {
			for _, e := range page {
				if _, buffered := tx.Buffer[e.Meta.ID]; !buffered {
					tx.ReadSet[e.Meta.ID] = true
				}
			}
		}
		results = page
		return nil
	}()
	if err != nil {
		return nil, err
	}
	return results, nil
}

// orderByClause returns " ORDER BY " and keys, each followed by its suffix.
func orderByClause(keys []orderKey) string {
	clauses := make([]string, len(keys))
	for i, k := range keys {
		clauses[i] = k.expr + k.suffix
	}
	return " ORDER BY " + strings.Join(clauses, ", ")
}

// orderKey is one ORDER BY key: its expression and what follows it
// (direction and NULLS LAST).
type orderKey struct{ expr, suffix string }

// orderKeys returns the ORDER BY keys of a full-row read in order (the
// OrderBy of Search and of Iterate, the same []spi.OrderSpec type), for
// currentRowsQuery and lateRowsQuery.
//
//   - When order is empty, the one key is entity_id. For Search this is the
//     documented canonical default; for Iterate an empty OrderBy means
//     "unspecified" per the Iterate doc, and a deterministic order is a
//     conformant (if stronger-than-required) choice within "unspecified".
//   - Every term gets NULLS LAST so absent/null values sort after real
//     values regardless of ASC/DESC.
//   - An entity_id tiebreaker is appended unless the last OrderSpec already
//     resolves to entity_id (Source=SourceMeta, Path="id"), avoiding duplicates.
//   - tablePrefix qualifies column references (e.g., "ev" for the
//     point-in-time base).
func orderKeys(order []spi.OrderSpec, tablePrefix string) ([]orderKey, error) {
	idCol := "entity_id"
	if tablePrefix != "" {
		idCol = tablePrefix + ".entity_id"
	}
	if len(order) == 0 {
		return []orderKey{{expr: idCol}}, nil
	}
	keys := make([]orderKey, 0, len(order)+1)
	for _, spec := range order {
		terms, err := orderByTerms(spec, tablePrefix)
		if err != nil {
			return nil, err
		}
		keys = append(keys, terms...)
	}
	// Append entity_id tiebreaker unless the last spec already IS entity_id.
	if last := order[len(order)-1]; !(last.Source == spi.SourceMeta && last.Path == "id") {
		keys = append(keys, orderKey{expr: idCol})
	}
	return keys, nil
}

// orderByTerms returns the ORDER BY terms of an OrderSpec, each with its
// direction and NULLS LAST.
//
// SourceMeta → the field's column (metaFieldColumn); a meta name with no
// column is an error. validateOrderSpecs refuses one at the Search()/Iterate()
// boundary, so the error is a planning failure, never a fallback.
// A metadata column sorts as it is stored, whatever Kind: an instant in whole
// microseconds, a text in byte order, an empty text as the absent value it
// stands for. entity_id is never empty, and descending the empty text is last
// by itself: there the column stays bare, so that an index can serve it.
//
// A data field sorts as spi.LessByOrder does: its own values first, by the
// key of its class, then the values of another kind (a stray, which only a
// stale schema lets in), grouped by kind, then absent and JSON null. The
// requested direction applies inside each group; the groups keep their order.
// v is the stored value's JSON text, data -> '$.p':
//
//  1. The class's key, NULL for anything but the class's own values:
//     OrderNumeric  cyoda_number_order(v), the kernel's spi.NumberSortValue;
//     OrderText     cyoda_string_key(v) COLLATE BINARY, in byte order;
//     OrderBool     cyoda_bool_key(v);
//     OrderTemporal cyoda_date_key(v, 'T'), the instant of a value of the
//     spec's type T.
//  2. The strays: the rank of the stray's kind by json_type (1 number, 2
//     string, 3 boolean, 4 object or array) ascending in both directions, then
//     the stray number by its sort value, the stray string by its bytes and
//     the stray boolean. Each is NULL for an own value, so two own values
//     equal on the key (5 and 5.0, two spellings of one date) tie here too,
//     and a term that is NULL for every value of the field (the own kind's)
//     is left out.
//
// The key is written as an operator indexes it, so an index serves the sort;
// the strays' terms order only what the key leaves tied or NULL.
//
// Safety invariant: a data spec.Path is interpolated into a JSON-path literal
// and MUST have been validated by validateOrderSpecs at the Search() boundary
// (see path_validation.go). Adding a new caller that bypasses Search() re-
// introduces SQL injection.
func orderByTerms(spec spi.OrderSpec, tablePrefix string) ([]orderKey, error) {
	direction := " NULLS LAST"
	if spec.Desc {
		direction = " DESC NULLS LAST"
	}
	qualify := func(col string) string {
		if tablePrefix != "" {
			return tablePrefix + "." + col
		}
		return col
	}
	if spec.Source == spi.SourceMeta {
		col, err := metaColumnFor(spec.Path)
		mf, _ := spi.ResolveMetaField(spec.Path)
		switch {
		case err != nil:
			return nil, err
		case mf.Type == spi.ZonedDateTime:
			col = qualify(col)
		case spec.Path == "id" || spec.Desc:
			col = qualify(col) + " COLLATE BINARY"
		default:
			col = "NULLIF(" + qualify(col) + ", '') COLLATE BINARY"
		}
		return []orderKey{{expr: col, suffix: direction}}, nil
	}

	v := fmt.Sprintf("%s -> '$.%s'", qualify("data"), spec.Path)
	number := "cyoda_number_order(" + v + ")"
	text := "cyoda_string_key(" + v + ") COLLATE BINARY"
	boolean := "cyoda_bool_key(" + v + ")"
	// The rank of each kind of stray, by its name in json_type.
	ranks := map[string]string{"integer": "1", "real": "1", "text": "2", "true": "3", "false": "3", "object": "4", "array": "4"}
	strays := []string{number, text, boolean}

	var key string
	switch spec.Kind {
	case spi.OrderNumeric:
		key = number
		delete(ranks, "integer")
		delete(ranks, "real")
		strays = []string{text, boolean}
	case spi.OrderBool:
		key = boolean
		delete(ranks, "true")
		delete(ranks, "false")
		strays = []string{number, text}
	case spi.OrderTemporal:
		// The type's name is one of spi.DataType's own. A string that is no
		// value of the type is a stray.
		key = dateKeySQL(v, spec.Type)
		ranks["text"] = "CASE WHEN " + key + " IS NULL THEN 2 END"
		text = "CASE WHEN " + key + " IS NULL THEN cyoda_string_key(" + v + ") END COLLATE BINARY"
		strays = []string{number, text, boolean}
	default: // OrderText (zero value)
		key = text
		delete(ranks, "text")
		strays = []string{number, boolean}
	}

	rank := fmt.Sprintf("CASE json_type(%s, '$.%s')", qualify("data"), spec.Path)
	for _, kind := range []string{"integer", "real", "text", "true", "false", "object", "array"} {
		if r, ok := ranks[kind]; ok {
			rank += " WHEN '" + kind + "' THEN " + r
		}
	}
	rank += " END"

	terms := []orderKey{{expr: key, suffix: direction}, {expr: rank, suffix: " NULLS LAST"}}
	for _, t := range strays {
		terms = append(terms, orderKey{expr: t, suffix: direction})
	}
	return terms, nil
}
