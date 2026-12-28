package postgres

import (
	"fmt"

	spi "github.com/cyoda/cyoda-go-spi"
)

// pitLivenessFilter drops an entity whose version at the instant is a deletion.
// It names no document column.
const pitLivenessFilter = `WHERE change_type <> 'DELETED'`

// pitVersionAt is the lateral that picks the version of an entity e at the
// instant $4, projecting cols: one probe of idx_ev_bitemporal per entity.
//
// version DESC is the final key, so the order is total. Committed versions
// of one entity do not tie on the two time keys: a transaction records at
// most one version of an entity, and commit stamps strictly increase
// (cyoda_stamp).
//
// The version can be a deletion. A caller drops it with pitLivenessFilter
// after the lateral has chosen it: filtering inside would return the version
// before the delete.
//
// Every version of an entity is of the entity's own model: a save under
// another is refused (spi.ErrEntityModelMismatch, entity_store.go's saveOn).
func pitVersionAt(cols string) string {
	return `SELECT ` + cols + `
                  FROM entity_versions ev
                  WHERE ev.tenant_id = e.tenant_id AND ev.entity_id = e.entity_id
                    AND ev.model_name = $2 AND ev.model_version = $3
                    AND ev.valid_time <= $4
                  ORDER BY ev.valid_time DESC, ev.transaction_time DESC, ev.version DESC
                  LIMIT 1`
}

// currentModelQuery is the base SELECT over a model's current entities for a
// read that evaluates no document. Its projection is entityColumnList, in its
// order, which scanEntity (entity_columns.go) depends on: pgx.Rows.Scan has no
// column-name cross-check against its destinations.
//
// Positional args: $1 tenant, $2 entityName, $3 modelVersion.
//
// A statement that evaluates the document is built by docOnceScanQuery
// instead, which keeps this base's rows and placeholders.
func (s *entityStore) currentModelQuery(entityName, modelVersion string, byKey bool) (string, []any) {
	baseQuery := `SELECT ` + entityColumnList + `
		             FROM entities
		             WHERE ` + currentTenantTerm(byKey) + ` AND model_name = $2 AND model_version = $3 AND NOT deleted`
	return baseQuery, []any{string(s.tenantID), entityName, modelVersion}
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

// entityScanQuery is the statement Iterate runs over the current state, and
// Search where it has no LIMIT (limitedScanQuery is the one with it): the
// model's entities with the plan's pushed filter and the order's ORDER BY,
// rendered over plan's root. The row is entityColumnList's, in its order.
// Placeholders: the base's ($1 tenant, $2 entity name, $3 model version), then
// the filter's. At an instant they run pitScanQuery.
func (s *entityStore) entityScanQuery(entityName, modelVersion string, plan sqlPlan, order []spi.OrderSpec) (string, []any, error) {
	d := &docReader{root: plan.root}
	terms, err := orderTerms(order, d)
	if err != nil {
		return "", nil, err
	}
	query, args := s.currentModelQuery(entityName, modelVersion, plan.byKey)
	if reads := plan.reads.or(d.reads); reads.any() {
		// The stored document is the output column; the statement evaluates
		// the decompressed one. A sort therefore carries the stored value
		// (for an out-of-line document, a pointer) and the computed keys.
		query = docOnceScanQuery(entityMetaColumnList+", stored_doc", "", plan, reads.decompressed, len(args))
	} else {
		query += andFilter(shiftPlaceholders(plan.where, len(args)))
	}
	return query + orderByClause(terms), append(args, plan.args...), nil
}

// scanPart is a query over a model's entities that a statement orders and
// limits above it: one of the two parts of a read at an instant, or a search
// of the current state.
type scanPart struct {
	cols       string // the projection: docOnceScanQuery's cols
	plan       sqlPlan
	decompress bool   // whether cols or plan reads the decompressed document
	order      string // the part's own ORDER BY, or ""
	limit      string // the LIMIT clause at which the part stops, or ""
}

// newScanPart is the part that plan filters, for a statement that returns the
// rows in order, and the terms of that order over the part. limit is the
// statement's LIMIT clause, "" where it has none.
//
// The part projects its sort keys as sk_i, and the terms name those. The byte
// order of a text key is part of its expression (COLLATE "C"), and a column of
// a subquery keeps the collation of its expression.
//
// With a limit, the part is ordered on its own only where the first sort key
// is a data field, which an operator's index can serve (sortsByData). In the
// order of the id or of a metadata field the planner could walk
// idx_entities_model_entity_id or idx_entities_model_modified, which hold every
// entity the model ever had. An unordered part gives the same result: with
// limit matches or more its rows need not be the first in the order, but then
// only their number counts, since limit is one more than Search may return, and
// Search refuses the result.
func newScanPart(plan sqlPlan, order []spi.OrderSpec, limit string) (scanPart, []orderTerm, error) {
	d := &docReader{root: plan.root}
	terms, err := orderTerms(order, d)
	if err != nil {
		return scanPart{}, nil, err
	}
	p := scanPart{cols: entityMetaColumnList + ", stored_doc", plan: plan,
		decompress: plan.reads.or(d.reads).decompressed, limit: limit}
	if limit != "" && sortsByData(order) {
		p.order = orderByClause(terms)
	}
	keys := make([]orderTerm, len(terms))
	for i, t := range terms {
		key := fmt.Sprintf("sk_%d", i)
		p.cols += ", " + t.expr + " AS " + key
		keys[i] = orderTerm{expr: key, direction: t.direction}
	}
	return p, keys, nil
}

// sortsByData reports whether the first sort key of order is a data field.
func sortsByData(order []spi.OrderSpec) bool {
	return len(order) > 0 && order[0].Source == spi.SourceData
}

// cut is the part's query sql, ordered and stopped at its limit.
//
// Without an order, the query is a materialized CTE, which runs only as far as
// its rows are fetched and which the planner plans for all of them. With the
// LIMIT in the query itself the planner expects to stop early, and can read a
// whole table to find the first matches; a search that is answered has fewer
// matches than the limit, and reads it to the end. A search that is refused
// stops early only where the plan of the query streams its rows: a sort or a
// hash in it reads its whole input first.
func (p scanPart) cut(sql string) string {
	if p.limit == "" || p.order != "" {
		return sql + p.order + p.limit
	}
	return `WITH part AS MATERIALIZED (` + sql + `) SELECT * FROM part` + p.limit
}

// orderedRows is the statement that returns rows, a query of parts, in the
// order of keys, with the LIMIT clause limit.
func orderedRows(rows string, keys []orderTerm, limit string) string {
	return `SELECT ` + entityMetaColumnList + `, stored_doc FROM (` + rows + `) u` + orderByClause(keys) + limit
}

// limitedScanQuery is the statement a search with a limit runs over the current
// state: entityScanQuery's rows, in the same order, stopped at limit. Its
// placeholder follows the filter's.
func (s *entityStore) limitedScanQuery(entityName, modelVersion string, plan sqlPlan, order []spi.OrderSpec, limit int) (string, []any, error) {
	args := append([]any{string(s.tenantID), entityName, modelVersion}, plan.args...)
	args = append(args, limit)
	limitClause := fmt.Sprintf(" LIMIT $%d", len(args))
	if sortsByData(order) {
		query, _, err := s.entityScanQuery(entityName, modelVersion, plan, order)
		return query + limitClause, args, err
	}
	part, keys, err := newScanPart(plan, order, limitClause)
	if err != nil {
		return "", nil, err
	}
	const baseArgs = 3
	return orderedRows(part.cut(docOnceScanQuery(part.cols, "", plan, part.decompress, baseArgs)), keys, limitClause), args, nil
}

// docRoot names the document for the fragments of one statement, which read
// it through a docReader. The shape of the statement, or of its part at an
// instant, chooses it (statementRoot, entityStore.currentRoot).
//
// stored is the stored column of the entities table, which an expression an
// index on the table serves reads, so that the index can match it.
//
// served reports whether an index on entities serves an index-matchable
// expression (indexColumns.serves); nil where none does, and over the history,
// where the stored column is not in scope and stored is "". An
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

// statementRoot is the document root of a statement over entities (history
// false) that no index serves, or of the changed part of a read at an instant,
// which reads the history. Every expression reads doc: over entities the
// document decompressed in the entities-level FROM (docOnceScanQuery), over
// the history the one at the level of the derived table latest (pitChanged),
// where the entities row is not in scope.
func statementRoot(history bool) docRoot {
	if history {
		return docRoot{decompressed: "doc"}
	}
	return docRoot{stored: "e.stored_doc", decompressed: "doc"}
}

// currentRoot is the document root of a statement over entities, the unchanged
// part of a read at an instant included: its index-matchable expressions read
// e.stored_doc where an index on entities serves them, by the factory's latest
// answer (indexLookup).
func (s *entityStore) currentRoot() docRoot {
	root := statementRoot(false)
	root.served = s.indexes.columns().serves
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

// docOnceScanQuery is the model's rows of entities that meet cond, a condition
// on their columns ("" is none), filtered by plan, with each row's document
// read once: `stored_doc` is the stored column and `doc` the decompressed value
// the statement's filter, sort, group and aggregate expressions read where no
// index serves them. cols is the projection, over the bare column names of
// entityColumnList with stored_doc in place of doc. baseArgs is the number of
// placeholders the base consumes; the filter's are shifted past them.
//
// The entities row is e, whose stored_doc the expressions an index on the
// table serves read (currentRoot), so the index can match them. When
// decompress is set, a function lateral decompresses each candidate row into
// d.doc. It stays parallel-safe (a lateral subquery would not), and the
// conjuncts that read no decompressed value — those on metadata columns and
// those an index serves — are applied at the entities scan, below it.
// Without decompress no expression reads the decompressed value and there is
// no lateral.
//
// It serves the current state and the unchanged part of a read at an instant;
// pitChangedDocs is its counterpart over the history.
func docOnceScanQuery(cols, cond string, plan sqlPlan, decompress bool, baseArgs int) string {
	q := `SELECT ` + cols + `
		             FROM (SELECT ` + entityMetaColumnList + `, deleted, doc AS stored_doc FROM entities) e`
	if decompress {
		q += `
		             CROSS JOIN LATERAL ` + decompressedDoc("e.stored_doc") + ` AS d(doc)`
	}
	return q + `
		             WHERE ` + currentTenantTerm(plan.byKey) + ` AND model_name = $2 AND model_version = $3 AND NOT deleted` +
		andFilter(cond) + andFilter(shiftPlaceholders(plan.where, baseArgs))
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
