package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// Compile-time check that *entityStore implements spi.EntityStore.
var _ spi.EntityStore = (*entityStore)(nil)

// Search implements spi.EntityStore.Search for the PostgreSQL entity store. Pushable
// predicates go into the SQL WHERE (planFor); when the WHERE does not decide the
// filter on its own, the rows it selects are matched again in Go (postgresIter).
//
// Bounding: Search is bounded-or-fail. opts.Limit >= 1 is REQUIRED: it is a
// cap on the matched set, not a page size. A matched set larger than Limit is
// spi.ErrSearchResultLimitExceeded, never a truncated prefix; exactly-at-limit
// succeeds. opts.Limit <= 0 is a contract violation — Search returns an error
// rather than treating it as "unbounded" or substituting a default of its own
// (see spi.EntityStore.Search's doc comment; the engine resolves the direct-search
// default before calling, so Search itself never needs to guess a bound).
// When there is no residual, the bound is pushed into SQL as "LIMIT limit+1":
// the extra row, if returned, is the proof that the matched set does not fit,
// which Search reports instead of truncating to limit. With a residual, rows
// are streamed and post-filtered in Go, and Search raises the moment the
// running count exceeds Limit — there is no page to gather, so it stops as
// soon as the matched set is known not to fit.
//
// No scan budget — no backend has one: bounding search TIME is the caller's,
// via the direct-search timeout or async job cancellation. What the engine
// bounds is memory: it streams in SQL order and uses the limit+1 probe /
// early-raise above. An unbounded
// request with a residual is O(n) memory — the same profile as the in-memory
// fallback it replaces. Time is bounded server-side by statement_timeout, and
// on the async-search scan by that workload's own ceiling — see searchCommitted.
//
// Transaction awareness (read-your-own-writes). Unlike the memory and sqlite
// backends — which stage a transaction's writes in an in-process buffer
// (spi.TransactionState.Buffer/.Deletes) and must overlay that buffer onto a
// committed snapshot to serve RYW — the postgres backend runs every transaction
// as a real pgx.Tx under REPEATABLE READ. The query below executes through the
// context-resolving Querier (s.q), which resolves the active pgx.Tx from ctx, so
// it already observes the transaction's own uncommitted creates/updates/deletes:
// RYW is provided by the database, and the committed pushdown IS the RYW result.
// No buffer overlay, no spi.MergeBounded, and no tx.OpMu are involved (postgres
// never populates Buffer/Deletes/DeleteAttribution or any other
// TransactionState bookkeeping field; Get/GetPage don't take tx.OpMu either).
// Search adds two tx-specific behaviours over the committed pushdown: a key
// lookup also selects the entities the transaction wrote, whose claims it has
// not committed (keyLookupSQL), and read-set recording — see the TrackingRead
// block at the end of the function.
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

	results, err := s.searchCommitted(ctx, filter, opts)
	if err != nil {
		return nil, err
	}

	// Read-set recording. Only in-transaction, current-state (PointInTime==nil),
	// and only when TrackingRead is requested. Each returned entity's observed
	// version enters the tx read-set so commit-time first-committer-wins
	// validates it (mirroring Get/GetPage, which record via recordReadIfInTx —
	// but they record unconditionally; Search records only when asked).
	//
	// Recording the matched set, which under bounded-or-fail is everything the
	// search returns, matches the sqlite overlay: a search "reads" exactly the
	// rows it returns. recordReadIfInTx → RecordRead no-ops for ids already in
	// the tx write-set, so an in-tx UPDATE's row never enters the read-set (it's
	// in the write-set).
	// A fresh in-tx INSERT is NOT tracked in the write-set (see Save's isNew
	// comment), so a TrackingRead search returning it DOES add it to the
	// read-set — harmless: ValidateReadSet runs inside the same pgx.Tx at
	// commit and sees the own write at the recorded version, so it matches and
	// never false-conflicts. In-tx point-in-time search is committed-only and
	// records nothing (consistent with GetAsAt, which deliberately
	// skip read-set tracking for historical reads).
	if opts.TrackingRead && opts.PointInTime == nil && s.tm != nil {
		for _, e := range results {
			s.tm.recordReadIfInTx(ctx, e.Meta.ID, e.Meta.Version)
		}
	}
	return results, nil
}

// searchCommitted routes the committed pushdown to the querier it should run
// through, which is the context-resolving one for every search except the
// async-search scan.
//
// That scan gets a transaction of its own so it can raise its statement ceiling
// (searchUnderOwnCeiling). The two conditions are both required: the context
// must be one the AsyncSearchStore marked, AND there must be no transaction
// already active — opening a second transaction under a caller who is already in
// one would run the scan outside the transaction whose writes it is supposed to
// see, losing read-your-own-writes and holding a second pooled connection. An
// async job never runs in a transaction, so this is a guard, not a branch the
// production path takes.
//
// A point-in-time search is the other exception, and the opposite one: it is
// committed-only, so it deliberately runs OFF any ambient transaction, through
// committedQuerier (search_base.go). The ceiling branch above already satisfies
// that by construction — it opens a transaction of its own — so the routing only
// needs stating on the ordinary path.
func (s *entityStore) searchCommitted(ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	if ceiling, ok := searchScanCeiling(ctx); ok && s.pool != nil && spi.GetTransaction(ctx) == nil {
		return s.searchUnderOwnCeiling(ctx, ceiling, filter, opts)
	}
	if opts.PointInTime != nil {
		return s.runSearch(ctx, s.committedQuerier(), filter, opts)
	}
	return s.runSearch(ctx, s.q, filter, opts)
}

// searchUnderOwnCeiling runs the scan in a transaction whose first statement
// replaces the interactive statement ceiling with the async-search one.
//
// SET LOCAL, never SET: the ceiling has to die with the transaction. A session
// SET would ride the pooled connection back into the pool and cap — or uncap —
// every interactive statement that borrowed it next.
//
// The transaction is read-only in effect and always rolled back: there is
// nothing to commit, and a rollback returns the connection just as cleanly.
func (s *entityStore) searchUnderOwnCeiling(ctx context.Context, ceiling time.Duration, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	// Acquire-only deadline, cancelled the moment Begin has returned — see
	// newAcquireContext. A deadline that reached the transaction handle would
	// cancel the scan when the acquire window closed, which is the opposite of
	// giving it room to run.
	acquireCtx, cancelAcquire := newAcquireContext(ctx, s.acquireTimeout)
	tx, err := s.pool.Begin(acquireCtx)
	cancelAcquire()
	if err != nil {
		// classifyAcquireErr rather than classifyError alone: an acquire that hit
		// this plugin's own deadline never reached the server, so it carries no
		// SQLSTATE and no torn socket for classifyError to recognise, and would
		// fall through unmarked. classifyAcquireErr adds that case and runs
		// classifyError for the rest, so the torn-socket shape keeps its marker
		// too. The caller-visible job record is unchanged either way —
		// jobFailureMessage collapses anything it does not recognise to a fixed
		// string — but the classification is what the store's own contract is
		// judged on, and it now matches the other two acquires.
		return nil, classifyAcquireErr(ctx, acquireCtx, "begin async search scan", err)
	}
	// Rollback on a context derived WithoutCancel: on the cancellation path the
	// caller's context may itself be the thing that expired, and a rollback on an
	// expired context destroys the pooled connection instead of returning it.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// The tenant RLS policies read, matching what TransactionManager.Begin does
	// for every other transaction this plugin opens. set_config rather than SET
	// LOCAL because PostgreSQL's SET takes no bound parameters.
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_tenant', $1, true)", string(s.tenantID)); err != nil {
		return nil, fmt.Errorf("set tenant for async search scan: %w", classifyError(err))
	}

	// pgDurationMillis, never a Go duration string: PostgreSQL's time units are
	// us/ms/s/min/h/d — "m" is not among them — and Go renders 30 minutes as
	// "30m0s", which is invalid twice over.
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = "+pgDurationMillis(ceiling)); err != nil {
		return nil, fmt.Errorf("set search statement ceiling: %w", classifyError(err))
	}

	results, err := s.runSearch(ctx, tx, filter, opts)
	if err != nil {
		return nil, s.classifyScanError(err)
	}
	return results, nil
}

// classifyScanError names the async-search ceiling when it is what fired, by
// wrapping spi.ErrSearchCeilingExceeded, and otherwise classifies the error the
// way every other statement in this plugin is classified.
//
// The ceiling is checked first and does NOT fall through to classifySQLState:
// that branch logs statement_timeout by name, which would be the wrong setting
// here and would send an operator to the wrong knob.
func (s *entityStore) classifyScanError(err error) error {
	if isStatementTimeout(err) {
		// NOT retryable, and deliberately not marked so: a scan re-run after
		// exceeding its ceiling exceeds it again. Naming the setting is the whole
		// operational benefit — the caller's own job record says only that a
		// ceiling was hit.
		slog.Warn("async search scan cancelled after exceeding the configured ceiling",
			"pkg", "postgres", "setting", "CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT", "err", err)
		return fmt.Errorf("%w: %w", spi.ErrSearchCeilingExceeded, err)
	}
	return classifyError(err)
}

// runSearch runs the committed pushdown through q: plan the filter, push the
// pushable portion to SQL, find the rows through a unique key's claims when the
// filter covers one (searchPlan), and — when there is no residual — push the
// limit+1 probe described on Search above. When there is a residual, rows
// are streamed and post-filtered in Go with no paging: Search raises the
// moment the running count exceeds the bound. With the context-resolving
// Querier, inside a transaction it observes the tx's own writes
// (read-your-own-writes) natively; outside a transaction it reads committed data.
//
// opts.Limit is guaranteed >= 1 here — Search rejects Limit <= 0 before
// runSearch is ever reached, so the LIMIT pushdown and the overflow checks
// below are unconditional.
func (s *entityStore) runSearch(ctx context.Context, q Querier, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	written := func() ([]string, bool) { return s.ownWrites(ctx) }
	baseQuery, baseArgs, residual, err := s.searchQuery(s.currentRoot(), filter, opts, written)
	if err != nil {
		return nil, fmt.Errorf("Search: %w", err)
	}

	rows, err := q.Query(ctx, baseQuery, baseArgs...)
	if err != nil {
		return nil, fmt.Errorf("search query: %w", err)
	}
	it := &postgresIter{ctx: ctx, rows: rows, residual: residual}
	defer it.Close()

	var results []*spi.Entity

	// No residual: SQL already applied the limit+1 probe; collect everything.
	if residual == nil {
		for it.Next() {
			results = append(results, it.Entity())
		}
		if err := it.Err(); err != nil {
			return nil, err
		}
		if len(results) > opts.Limit {
			return nil, fmt.Errorf("search: more than %d matches: %w", opts.Limit, spi.ErrSearchResultLimitExceeded)
		}
		return results, nil
	}

	// Residual present: postgresIter yields only post-filter matches. Stop the
	// moment the matched set is known not to fit — there is no page to gather.
	for it.Next() {
		results = append(results, it.Entity())
		if len(results) > opts.Limit {
			return nil, fmt.Errorf("search: more than %d matches: %w", opts.Limit, spi.ErrSearchResultLimitExceeded)
		}
	}
	if err := it.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// searchQuery is the statement runSearch runs and the filter its rows are
// matched against again in Go, nil when the statement decides the filter on
// its own. root is the document root of a statement over entities, and written
// is what searchPlan takes. A search at an instant never uses a unique key: the
// claims hold the current committed state. With no residual the statement asks
// for limit+1 rows: the extra row is the proof that the matched set does not
// fit, which bounded-or-fail must report instead of truncating to limit.
//
// The conditions read the stored column where an index serves them, the sort
// keys never (docRoot.unserved): a search returns every match or is refused, so
// a walk of an index in the order of the sort could not stop early. No index on
// a data field matches a key over the decompressed document.
func (s *entityStore) searchQuery(root docRoot, filter spi.Filter, opts spi.SearchOptions, written func() ([]string, bool)) (string, []any, *spi.PreparedFilter, error) {
	// Zero-value Filter means "match all".
	if opts.PointInTime != nil {
		plans, err := planAt(filter, root)
		if err != nil {
			return "", nil, nil, err
		}
		plans.unchanged.root = plans.unchanged.root.unserved()
		residual, limit := plans.unchanged.residual, 0
		if residual == nil {
			limit = opts.Limit + 1
		}
		query, args, err := s.pitScanQuery(opts.ModelName, opts.ModelVersion, *opts.PointInTime, plans, opts.OrderBy, limit)
		return query, args, residual, err
	}
	plan, err := s.searchPlan(root, filter, opts, written)
	if err != nil {
		return "", nil, nil, err
	}
	plan.root = plan.root.unserved()
	if plan.residual == nil {
		query, args, err := s.limitedScanQuery(opts.ModelName, opts.ModelVersion, plan, opts.OrderBy, opts.Limit+1)
		return query, args, nil, err
	}
	query, args, err := s.entityScanQuery(opts.ModelName, opts.ModelVersion, plan, opts.OrderBy)
	return query, args, plan.residual, err
}

// orderTerm is one term of an ORDER BY: an expression and what follows it, the
// direction and NULLS LAST.
type orderTerm struct{ expr, direction string }

// orderByClause is the ORDER BY of terms.
func orderByClause(terms []orderTerm) string {
	clauses := make([]string, len(terms))
	for i, t := range terms {
		clauses[i] = t.expr + t.direction
	}
	return " ORDER BY " + strings.Join(clauses, ", ")
}

// orderTerms are the ORDER BY terms of order, reading the document through d.
// Shared by Search (SearchOptions.OrderBy) and Iterate
// (IterateOptions.OrderBy) — both fields are the same []spi.OrderSpec type.
//
//   - Empty → the one term `entity_id COLLATE "C"` (unique, deterministic).
//     For Search this is the documented canonical default; for Iterate an
//     empty OrderBy means "unspecified" per the Iterate doc, and a
//     deterministic order is a conformant (if stronger-than-required) choice
//     within "unspecified".
//   - Every term gets NULLS LAST so absent/null values sort after real values
//     regardless of ASC/DESC.
//   - An entity_id tiebreaker is appended unless the terminal key already
//     resolves to entity_id (Path="id", Source=SourceMeta), avoiding duplicates.
//
// Both the default ORDER BY and the appended tiebreaker use COLLATE "C" for
// byte-order semantics, consistent with the explicit @id sort key and the
// sqlite/memory paths. This guards against a nondeterministic ICU database
// collation if the cluster is provisioned with a non-C default collation.
//
// entity_id and other bare column names resolve against the entities table or,
// in the changed part of a read at an instant, the derived table latest, which
// has the same names.
func orderTerms(order []spi.OrderSpec, d *docReader) ([]orderTerm, error) {
	byID := orderTerm{expr: `entity_id COLLATE "C"`}
	if len(order) == 0 {
		return []orderTerm{byID}, nil
	}
	terms := make([]orderTerm, 0, len(order)+1)
	for _, spec := range order {
		of, err := orderSpecTerms(spec, d)
		if err != nil {
			return nil, err
		}
		terms = append(terms, of...)
	}
	// Append entity_id tiebreaker unless the last spec already IS entity_id.
	// COLLATE "C": byte-order semantics consistent with @id sort key and
	// sqlite/memory paths; guards against nondeterministic ICU DB collation.
	if last := order[len(order)-1]; !(last.Source == spi.SourceMeta && last.Path == "id") {
		terms = append(terms, byID)
	}
	return terms, nil
}

// orderSpecTerms returns the ORDER BY terms of an OrderSpec, each with its
// direction and NULLS LAST.
//
// SourceMeta → the field's column (metaFieldColumn); a meta name with no
// column is an error. validateOrderSpecs refuses one at the Search()/Iterate()
// boundary, so the error is a planning failure, never a fallback.
//
// A metadata column sorts as it is stored, whatever Kind: an instant at its
// full precision, a text in byte order, an empty text as the absent value it
// stands for. entity_id is never empty and stays bare, for its index.
//
// A data field sorts as spi.LessByOrder does: its own values first, by the
// key of its class, then the values of another kind (a stray, which only a
// stale schema lets in), grouped by kind, then absent and JSON null. The
// requested direction applies inside each group; the groups keep their order.
//
//  1. The class's key, NULL for anything but the class's own values:
//     OrderNumeric  cyoda_number_order(v), the kernel's spi.NumberSortValue;
//     OrderText     cyoda_string_key(v) COLLATE "C", in byte order;
//     OrderBool     cyoda_bool_key(v);
//     OrderTemporal cyoda_date_key(v, 'T'), the instant of a value of the
//     spec's type T.
//  2. The strays: the rank of the stray's kind (1 number, 2 string, 3 boolean,
//     4 object or array) ascending in both directions, then the stray number by
//     its sort value, the stray string by its bytes and the stray boolean. Each
//     is NULL for an own value, so two own values equal on the key (5 and 5.0,
//     two spellings of one date) tie here too, and a term that is NULL for
//     every value of the field (the own kind's) is left out.
//
// The key is written as an operator indexes it, over the stored column where
// an index on entities serves it (docReader.indexed); the strays' terms
// order only what the key leaves tied or NULL, and read the decompressed
// document (docReader.whole).
//
// Safety invariant: a data spec.Path is interpolated into a JSON-key literal
// and MUST have been validated by validateOrderSpecs at the Search() boundary.
func orderSpecTerms(spec spi.OrderSpec, d *docReader) ([]orderTerm, error) {
	direction := " NULLS LAST"
	if spec.Desc {
		direction = " DESC NULLS LAST"
	}
	if spec.Source == spi.SourceMeta {
		col, err := metaColumnFor(spec.Path)
		switch {
		case err != nil:
			return nil, err
		case metaColumnIsTimestamp(col):
		case col == "entity_id":
			col += ` COLLATE "C"`
		default:
			col = "NULLIF(" + col + `, '') COLLATE "C"`
		}
		return []orderTerm{{col, direction}}, nil
	}

	// v is the field in the decompressed document, which the strays read; the
	// key reads the stored column where an index on entities serves it.
	v := jsonbExtractJSONB(d.whole(), spec.Path)
	text := func(value string) string { return "cyoda_string_key(" + value + `) COLLATE "C"` }
	boolean := func(value string) string { return "cyoda_bool_key(" + value + ")" }
	// The rank of each kind of stray, and its terms, by the kind's name in
	// jsonb_typeof.
	ranks := map[string]string{"number": "1", "string": "2", "boolean": "3", "object": "4", "array": "4"}

	var key string
	var strays []string
	switch spec.Kind {
	case spi.OrderNumeric:
		key = d.indexed(sortKeyAt(spec.Path, spec.Kind).sorted(spec.Desc))
		delete(ranks, "number")
		strays = []string{text(v), boolean(v)}
	case spi.OrderBool:
		key = d.indexed(sortKeyAt(spec.Path, spec.Kind).sorted(spec.Desc))
		delete(ranks, "boolean")
		strays = []string{numberOrderSQL(v), text(v)}
	case spi.OrderTemporal:
		// The type's name is one of spi.DataType's own. A string that is no
		// value of the type is a stray.
		key = d.indexed(dateKeyAt(spec.Path, spec.Type).sorted(spec.Desc))
		notOwn := "CASE WHEN " + dateKeySQL(v, spec.Type) + " IS NULL THEN "
		ranks["string"] = notOwn + "2 END"
		strays = []string{numberOrderSQL(v), notOwn + "cyoda_string_key(" + v + `) END COLLATE "C"`, boolean(v)}
	default: // OrderText (zero value)
		key = d.indexed(sortKeyAt(spec.Path, spec.Kind).sorted(spec.Desc))
		delete(ranks, "string")
		strays = []string{numberOrderSQL(v), boolean(v)}
	}

	rank := "CASE jsonb_typeof(" + v + ")"
	for _, kind := range []string{"number", "string", "boolean", "object", "array"} {
		if r, ok := ranks[kind]; ok {
			rank += " WHEN '" + kind + "' THEN " + r
		}
	}
	rank += " END"

	terms := []orderTerm{{key, direction}, {rank, " NULLS LAST"}}
	for _, t := range strays {
		terms = append(terms, orderTerm{t, direction})
	}
	return terms, nil
}
