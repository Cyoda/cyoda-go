package postgres

import (
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// pitLivenessFilter drops an entity whose version at the instant is a deletion.
// It names no document column.
const pitLivenessFilter = `WHERE change_type <> 'DELETED'`

// The point-in-time base SELECT is built by pitBaseQuery below and held in
// package-level values (pitBaseQueryTemplate, pitMetaBaseQuery) for the same
// reason getPageCurrentQuery is a constant: a later EXPLAIN assertion needs to
// plan the query that ACTUALLY runs, not a copy that drifts from it.
//
// Shape: one index probe per entity via idx_ev_bitemporal, instead of
// DISTINCT ON walking every revision of every entity up to the instant.
//
// The inner subquery projects the lateral's columns only (v.*). The caller's
// pushdown condition and ORDER BY are generated with BARE column names
// (query_planner.go metaLeafSQL, searcher.go orderByTerms, through
// metaFieldColumn) — `doc`, `entity_id`, `state`, `last_modified`. Exposing
// both `entities` and the lateral to those expressions would make them
// ambiguous and would silently resolve `state` or `version` against the
// entity's CURRENT row rather than its row at the instant.
//
// The model predicate is repeated inside the lateral: model membership is a
// property of the version row, and filtering only the entities row would move
// that axis onto the entity's current model.
//
// version DESC is the final key, so the order is total. Committed versions
// of one entity do not tie on the two time keys: a transaction records at
// most one version of an entity, and commit stamps strictly increase
// (cyoda_stamp).
//
// $1 tenant, $2 entity name, $3 model version, $4 instant.
//
// The lateral projects the version through versionColumnList: the columns of
// entities, under the same names and in the same order (entityColumnList), so
// currentModelQuery and pitModelQuery are interchangeable to every caller —
// scanEntity, the row scanners built on it and metaFieldColumn all read this
// result set through that one shared shape. A version's last_modified is its
// transaction_time; versionColumnList's comment gives the reason, which
// GetAsAt and GetVersionByTransaction share.
//
// A deletion is a version with change_type = 'DELETED'. The outer filter
// drops an entity whose version at the instant is one, after the lateral has
// chosen that version — filtering inside would return the version before the
// delete.
//
// pitBaseQuery is the one point-in-time base: outerCols is the projection of the
// outer SELECT, lateralCols the projection inside the lateral. The pair is
// (entityColumnList, versionColumnList) for a read that returns documents and
// (entityMetaColumnList, versionMetaColumnList) for one that does not; the
// lateral, the model predicates and the liveness filter exist only here.
func pitBaseQuery(outerCols, lateralCols string) string {
	return pitLatest(outerCols, pitVersionAt(lateralCols)) + `
             ` + pitLivenessFilter
}

// pitVersionAt is the lateral that picks each entity's version at the instant,
// projecting cols.
func pitVersionAt(cols string) string {
	return `SELECT ` + cols + `
                  FROM entity_versions ev
                  WHERE ev.tenant_id = e.tenant_id AND ev.entity_id = e.entity_id
                    AND ev.model_name = $2 AND ev.model_version = $3
                    AND ev.valid_time <= $4
                  ORDER BY ev.valid_time DESC, ev.transaction_time DESC, ev.version DESC
                  LIMIT 1`
}

// pitLatest is the derived table `latest`: one row per entity of the model,
// the lateral's row, under outerCols.
func pitLatest(outerCols, lateral string) string {
	return `SELECT ` + outerCols + ` FROM (
                SELECT v.*
                FROM entities e
                CROSS JOIN LATERAL (
                  ` + lateral + `
                ) v
                WHERE e.tenant_id = $1 AND e.model_name = $2 AND e.model_version = $3
             ) latest`
}

// pitBaseQueryTemplate is the point-in-time base with the document.
var pitBaseQueryTemplate = pitBaseQuery(entityColumnList, versionColumnList)

// pitMetaBaseQuery is the point-in-time base without the document: the same
// rows and bind arguments, the columns of entityMetaColumnList. A statement that
// reads metadata only (Count, CountByState, a grouping by state) is built over
// it, so the plan never reads a document. The outer SELECT alone would not do:
// the lateral projects none either.
func pitMetaBaseQuery() string { return pitBaseQuery(entityMetaColumnList, versionMetaColumnList) }

// currentModelQuery and pitModelQuery build the base SELECT over a model for
// current-state and point-in-time reads. The outer projection is
// always entityColumnList, in its order — the invariant scanEntity
// (entity_columns.go) depends on, shared by every other query built from the
// same shape (getPageCurrentQuery, Get, GetAsAt). pgx.Rows.Scan has no
// column-name cross-check against its destination arguments, so the list is
// one constant rather than a copy per query.
//
// Positional args: $1 tenant, $2 entityName, $3 modelVersion, and for PIT
// $4 the snapshot time. entityScanQuery (Search, Iterate) and getPageAsAt
// build on it.
//
// PIT uses the canonical inclusive bound valid_time <= $4 (no rounding), and
// follows entities: one lateral probe per row in `entities` rather than a
// DISTINCT ON over all of entity_versions. The equivalence to the old,
// revision-walking form rests on entities holding a row for every entity
// that ever existed (Save/Delete never remove it) and a tombstone version
// being filtered by the same deletion check either way — plus one property
// this file does not itself provide: an entity's model reference never
// changing after it is first set. That invariant belongs to Save's
// model-reference handling, not to this query, and IS now enforced there:
// the entities upsert's WHERE guard refuses to change model_name/
// model_version on an existing row, returning spi.ErrEntityModelMismatch
// instead (entity_store.go's saveOn). This lateral repeats the model
// predicate against every version it probes (see below) relying on that
// enforcement — a version written under a DIFFERENT model than the entity's
// current one is unreachable by construction, not merely by convention.
//
// A statement that evaluates the document is built by docOnceScanQuery
// instead, which keeps this base's rows and placeholders.
func (s *entityStore) currentModelQuery(entityName, modelVersion string, byKey bool) (string, []any) {
	baseQuery := `SELECT ` + entityColumnList + `
		             FROM entities
		             WHERE ` + currentTenantTerm(byKey) + ` AND model_name = $2 AND model_version = $3 AND NOT deleted`
	return baseQuery, []any{string(s.tenantID), entityName, modelVersion}
}

// pitModelQuery is the point-in-time base: see currentModelQuery. A plan that
// finds its rows by a unique key never reads at an instant (searchPlan uses
// the key only for the current state), so its tenant is always the bare
// placeholder.
func (s *entityStore) pitModelQuery(entityName, modelVersion string, pit time.Time) (string, []any) {
	return pitBaseQueryTemplate, []any{string(s.tenantID), entityName, modelVersion, pit}
}

// currentTenantTerm is the tenant predicate of a statement over the model's
// current entities. A listing of the model writes the bare placeholder; a
// statement that finds its rows by a unique key (byKey) addresses them by a
// key below the tenant, so it writes tenantParam, whose documentation gives
// the rule.
func currentTenantTerm(byKey bool) string {
	if byKey {
		return "tenant_id = " + tenantParam("$1")
	}
	return "tenant_id = $1"
}

// entityScanQuery is the statement Search and Iterate run: the model's
// entities, current (pit == nil) or as of *pit, with the plan's pushed filter
// and the order's ORDER BY, rendered over plan's root. The row is
// entityColumnList's, in its order. Placeholders: the base's ($1 tenant, $2
// entity name, $3 model version, $4 instant at a point in time), then the
// filter's.
func (s *entityStore) entityScanQuery(entityName, modelVersion string, pit *time.Time, plan sqlPlan, order []spi.OrderSpec) (string, []any, error) {
	d := &docReader{root: plan.root}
	orderBy, err := orderByClause(order, d)
	if err != nil {
		return "", nil, err
	}
	reads := plan.reads.or(d.reads)
	var query string
	var args []any
	if pit != nil {
		query, args = s.pitModelQuery(entityName, modelVersion, *pit)
	} else {
		query, args = s.currentModelQuery(entityName, modelVersion, plan.byKey)
	}
	switch {
	case reads.any():
		// The stored document is the output column; the statement evaluates
		// the decompressed one. A sort therefore carries the stored value
		// (for an out-of-line document, a pointer) and the computed keys.
		query = docOnceScanQuery(entityMetaColumnList+", stored_doc", pit != nil, plan, reads.decompressed, len(args))
	case plan.where != "":
		query += " AND (" + shiftPlaceholders(plan.where, len(args)) + ")"
	}
	args = append(args, plan.args...)
	return query + orderBy, args, nil
}

// docRoot names the document for the fragments of one statement, which read
// it through a docReader. The statement's shape chooses it (statementRoot,
// entityStore.currentRoot).
//
// stored is the stored column of the entities table, which an expression an
// index on the table serves reads, so that the index can match it.
//
// served reports whether an index on entities serves an index-matchable
// expression (indexColumns.serves); nil where none does, and at a point in
// time, where the stored column is not in scope and stored is "". An
// expression no index serves reads the decompressed document like every
// other: read from the stored column, it would detoast the document again for
// every row tested.
//
// decompressed is the document decompressed once per row (decompressedDoc).
// The two are one jsonb value, so an expression gives the same result over
// either.
type docRoot struct {
	stored, decompressed string
	served               func(indexable) bool
}

// statementRoot is the document root of a statement over the current state
// (pit false) that no index on entities serves, or of one at an instant. Every
// expression reads doc: over the current state the document decompressed in
// the entities-level FROM (docOnceScanQuery), at an instant the one at the
// level of the derived table latest, where the entities row is not in scope.
func statementRoot(pit bool) docRoot {
	if pit {
		return docRoot{decompressed: "doc"}
	}
	return docRoot{stored: "e.stored_doc", decompressed: "doc"}
}

// currentRoot is the document root of a statement: at an instant (pit set)
// statementRoot's, and over the current state one whose index-matchable
// expressions read e.stored_doc where an index on entities serves them, by the
// factory's latest answer (indexLookup).
func (s *entityStore) currentRoot(pit bool) docRoot {
	root := statementRoot(pit)
	if !pit {
		root.served = s.indexes.columns().serves
	}
	return root
}

// docReads is which of a root's two documents a fragment reads.
type docReads struct {
	stored, decompressed bool
}

func (r docReads) any() bool { return r.stored || r.decompressed }

func (r docReads) or(o docReads) docReads {
	return docReads{stored: r.stored || o.stored, decompressed: r.decompressed || o.decompressed}
}

// docReader names the document for the fragments it renders, over root, and
// records which of its two documents they read.
type docReader struct {
	root  docRoot
	reads docReads
}

// indexed renders an index-matchable expression: over the stored column
// where an index serves it, else over the decompressed document.
func (d *docReader) indexed(e indexable) string {
	if d.root.served != nil && d.root.served(e) {
		d.reads.stored = true
		return e.render(d.root.stored)
	}
	return e.render(d.whole())
}

// whole is the document every other expression reads: the decompressed one.
func (d *docReader) whole() string {
	d.reads.decompressed = true
	return d.root.decompressed
}

// decompressedDoc is the expression that reads a stored document once and
// yields it whole. jsonb_concat with an empty object returns its first
// argument unchanged, after detoasting it; the paths a statement then reads
// from the result read memory, not the stored value. PostgreSQL detoasts a
// compressed or out-of-line value again for every expression that names the
// column, so a statement whose filter, sort keys, group keys and aggregates
// name the document N times would otherwise read it N times per row.
//
// Precondition: the stored value is an object. jsonb_concat of a scalar or an
// array with '{}' would wrap it in an array instead of returning it. Every
// entity document is an object: validateEntityData (entity_columns.go) refuses
// anything else before a write.
func decompressedDoc(stored string) string { return "jsonb_concat(" + stored + ", '{}'::jsonb)" }

// docOnceScanQuery is the model's rows, current or at the instant ($4),
// filtered by plan, with each row's document read once: `stored_doc` is the
// stored column and `doc` the decompressed value the statement's filter, sort,
// group and aggregate expressions read where no index serves them. cols is the
// projection, over the bare column names of entityColumnList with stored_doc
// in place of doc. baseArgs is the number of placeholders the base consumes;
// the filter's are shifted past them.
//
// Current-state: the entities row is e, whose stored_doc the expressions an
// index on the table serves read (currentRoot), so the index can match them.
// When decompress is set, a function lateral decompresses each candidate row
// into d.doc. It stays parallel-safe (a lateral subquery would not), and the
// conjuncts that read no decompressed value — those on metadata columns and
// those an index serves — are applied at the entities scan, below it.
// Without decompress no expression reads the decompressed value and there is
// no lateral.
//
// At an instant: the decompression sits inside the version lateral, after the
// liveness filter and plan.metaWhere, behind OFFSET 0 so the planner neither
// pulls it up nor memoizes the lateral on the stored document. plan.docWhere
// applies at the `latest` level. Pulled up, the decompression would run on
// every entity's version, including those a metadata conjunct rejects.
// metaWhere's unqualified columns resolve to the version row y, never to the
// entity's current row e, because every metaFieldColumn column is a column of
// versionMetaColumnList (TestMetaFieldColumns_AreVersionColumns).
func docOnceScanQuery(cols string, pit bool, plan sqlPlan, decompress bool, baseArgs int) string {
	if !pit {
		q := `SELECT ` + cols + `
		             FROM (SELECT ` + entityMetaColumnList + `, deleted, doc AS stored_doc FROM entities) e`
		if decompress {
			q += `
		             CROSS JOIN LATERAL ` + decompressedDoc("e.stored_doc") + ` AS d(doc)`
		}
		q += `
		             WHERE ` + currentTenantTerm(plan.byKey) + ` AND model_name = $2 AND model_version = $3 AND NOT deleted`
		if plan.where != "" {
			q += " AND (" + shiftPlaceholders(plan.where, baseArgs) + ")"
		}
		return q
	}
	live := pitLivenessFilter
	if plan.metaWhere != "" {
		live += " AND (" + shiftPlaceholders(plan.metaWhere, baseArgs) + ")"
	}
	lateral := `SELECT y.*, ` + decompressedDoc("y.stored_doc") + ` AS doc FROM (
                  ` + pitVersionAt(versionMetaColumnList+", ev.doc AS stored_doc") + `
                  ) y
                  ` + live + `
                  OFFSET 0`
	q := pitLatest(cols, lateral)
	if plan.docWhere != "" {
		q += `
             WHERE ` + shiftPlaceholders(plan.docWhere, baseArgs)
	}
	return q
}

// committedQuerier is the querier EVERY point-in-time read runs through:
// GetAsAt, GetPage(asAt), and Search/Iterate with a PointInTime.
//
// A point-in-time read is committed-only — it ignores any ambient transaction
// and answers from committed state as of the requested instant. s.q would
// resolve the caller's pgx.Tx and hand back that transaction's own uncommitted
// writes. Pinning the pool is what reads committed state: the queries carry no
// wall-clock guard of their own (the stamp floor can run ahead of the database
// clock, so one would hide committed rows). What makes an instant FINAL — no
// later commit can land at or below it — is the consistency-time fence the
// engine takes the instant from (TransactionManager.ConsistencyTime), not
// anything in these queries.
//
// Classification is the plain funnel rather than ctxQuerier's transaction-scoped
// one, for the same reason: the statement does not belong to the caller's
// transaction, so an error it raises must not reclaim that transaction's
// bookkeeping.
//
// No app.current_tenant GUC is set here, and none is needed: set_config's
// is_local flag scopes that setting to a transaction, so NO non-transactional
// statement this plugin issues has ever carried it — every pool-routed read
// (which is what a read outside a transaction already is) is in exactly this
// position. Tenant isolation on this path is the `WHERE tenant_id = $1`
// predicate the PIT queries all carry, which migration 000001 names as the
// isolation; row-level security is not supported, and its policies take no
// effect for the owning role.
//
// Not joining the caller's transaction makes an in-transaction read hold two
// connections at once, so the acquire is bounded: see unjoinedQuerier, which is
// the shared mechanism this and the async-search job store both take.
func (s *entityStore) committedQuerier() Querier {
	return unjoinedQuerier{pool: s.pool, acquireTimeout: s.acquireTimeout, what: "committed-only"}
}
