package postgres

import (
	"fmt"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// A read of a model at an instant T is two disjoint parts, joined by UNION ALL
// in one statement and so on one snapshot:
//
//   - unchanged: an entity whose last change is not after T. Its row in
//     entities is its version at T; a deleted row is no entity at T. An index
//     an operator created on entities serves its filter and sort.
//   - changed: an entity created at or before T and changed since. Its version
//     at T is in entity_versions. Where the database has the period table
//     (entityStore.periods), the row of entity_periods whose period holds T
//     names that version; where it has not, the history of each such entity
//     is probed for it.
//
// An entity created after T is in neither. The split rests on what every
// commit writes: entities.last_modified is the commit instant of the entity's
// current version, creation_date that of its version 1, and a period ends at
// the commit instant of the version that follows. A period holds its start and
// not its end, so at that instant the entity is in the unchanged part or in
// its next period, never in two.
//
// Placeholders, in every statement here: $1 tenant, $2 model name, $3 model
// version, $4 the instant. In a two-part statement the filter's follow the
// base's: once for both parts where no document is read (pitMetaRows), and
// once per part where one is (pitDocRows).

// pitUnchanged is the condition of the unchanged part on the entities row.
const pitUnchanged = `last_modified <= $4`

// pitPeriodAt is the condition on a row p of entity_periods that p is the
// version at the instant of an entity of the model. Two models can share a
// model_key, so the tenant and the model are compared too.
const pitPeriodAt = `p.model_key = cyoda_model_key($1::pg_catalog.text, $2::pg_catalog.text, $3::pg_catalog.text)
                  AND p.tenant_id = $1 AND p.model_name = $2 AND p.model_version = $3
                  AND p.period @> $4::timestamptz`

// pitCols is the projection of a read at an instant that returns no document.
type pitCols int

const (
	pitStateOnly pitCols = iota // entity_id, version, state
	pitMeta                     // entityMetaColumnList
)

// lists are the projection as column names, and as columns of the row ev of
// entity_versions. change_type is always among the latter: pitLivenessFilter
// reads it.
func (c pitCols) lists() (names, version string) {
	if c == pitStateOnly {
		return "entity_id, version, state", "ev.entity_id, ev.version, ev.state, ev.change_type"
	}
	return entityMetaColumnList, versionMetaColumnList
}

// andFilter is a filter fragment as a further conjunct of a WHERE clause; ""
// is no filter.
func andFilter(where string) string {
	if where == "" {
		return ""
	}
	return " AND (" + where + ")"
}

// whereFilter is a filter fragment as a WHERE clause of its own; "" is no
// filter.
func whereFilter(where string) string {
	if where == "" {
		return ""
	}
	return "WHERE " + where
}

// pitUnchangedMeta is the unchanged part. where names bare columns, those of
// the entities row.
func pitUnchangedMeta(cols pitCols, where string) string {
	names, _ := cols.lists()
	return `SELECT ` + names + ` FROM entities
             WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3 AND NOT deleted
               AND ` + pitUnchanged + andFilter(where)
}

// pitVersions is what the changed part takes from the version of an entity at
// the instant.
type pitVersions struct {
	cols       string // the projection over the version's columns, and over doc
	version    string // the columns read from entity_versions ev
	metaWhere  string // the filter's conjuncts on metadata columns
	docWhere   string // those on doc, which decompress must provide
	decompress bool   // whether doc, the decompressed ev.doc AS stored_doc, is read
}

// pitChanged is the changed part that reads entity_versions. The cols and the
// filter name bare columns: only the version's are in scope there, so state,
// version and last_modified are those at the instant, never the entity's
// current ones.
//
// With the period table, the rows whose period holds the instant are joined to
// their versions by primary key; a deletion has no such row. Without it, the
// entities changed since the instant are found through
// idx_entities_model_modified, with one probe of the history for each, and
// pitLivenessFilter drops the deletions.
//
// The decompression sits directly above the choice of the version, behind
// pitDecompressed's fence. Without the period table that is inside the lateral.
func pitChanged(periods bool, v pitVersions) string {
	version, where := pitVersionAt(v.version), pitLivenessFilter+andFilter(v.metaWhere)
	if periods {
		version, where = pitPeriodVersions(v.version), whereFilter(v.metaWhere)
	}
	if v.decompress {
		version, where = pitDecompressed(version, where), whereFilter(v.docWhere)
	}
	if periods {
		return `SELECT ` + v.cols + ` FROM (
                ` + version + `
             ) latest
             ` + where
	}
	return `SELECT ` + v.cols + ` FROM (
                SELECT v.*
                FROM entities e
                CROSS JOIN LATERAL (
                  ` + version + `
                ) v
                WHERE e.tenant_id = ` + tenantParam("$1") + ` AND e.model_name = $2 AND e.model_version = $3
                  AND e.last_modified > $4 AND e.creation_date <= $4
             ) latest
             ` + where
}

// pitPeriodVersions is the versions of the model's changed entities at the
// instant, found through the period table, projecting cols of ev.
//
// A period starts at its version's valid_time. The comparison of the two rejects
// no row: it is there for idx_ev_bitemporal, which otherwise finds only the
// entity and reads its versions one by one. For a tenant the planner has not
// sampled, that index costs the same as the primary key.
func pitPeriodVersions(cols string) string {
	return `SELECT ` + cols + `
                  FROM entity_periods p
                  JOIN entity_versions ev ON ev.entity_id = p.entity_id AND ev.tenant_id = p.tenant_id AND ev.version = p.version
                    AND ev.valid_time = lower(p.period)
                  WHERE ` + pitPeriodAt
}

// pitDecompressed is the rows of version that meet the WHERE clause where, each
// with its stored_doc decompressed once, as doc.
//
// OFFSET 0 keeps the planner from pulling the decompression up, where it would
// run on every version, including those a metadata conjunct rejects, and from
// memoizing a lateral on the stored document. The bare columns of where resolve
// to the version row y, never to an entity's current row, because every
// metaFieldColumn column is a column of versionMetaColumnList
// (TestMetaFieldColumns_AreVersionColumns).
func pitDecompressed(version, where string) string {
	return `SELECT y.*, ` + decompressedDoc("y.stored_doc") + ` AS doc FROM (
                  ` + version + `
                  ) y
                  ` + where + `
                  OFFSET 0`
}

// pitChangedMeta is the changed part without documents, filtered by where. With
// the period table, pitStateOnly reads no version: the period row has the state.
func pitChangedMeta(periods bool, cols pitCols, where string) string {
	names, version := cols.lists()
	if periods && cols == pitStateOnly {
		return `SELECT ` + names + ` FROM entity_periods p
             WHERE ` + pitPeriodAt + andFilter(where)
	}
	return pitChanged(periods, pitVersions{cols: names, version: version, metaWhere: where})
}

// pitMetaRows is the model's entities at the instant without their documents:
// both parts, each filtered by where, whose placeholders are numbered after
// the base's. With pitStateOnly, where may name only state. periods is the
// installation mode.
func pitMetaRows(periods bool, cols pitCols, where string) string {
	return pitUnchangedMeta(cols, where) + `
             UNION ALL
             ` + pitChangedMeta(periods, cols, where)
}

// pitPlans are the plans of one filter for the two parts, which name the
// document differently. They come from one split of the filter, so their
// residuals are one.
type pitPlans struct{ unchanged, changed sqlPlan }

// planAt plans filter for a read at an instant. current is the document root
// of the unchanged part (currentRoot).
func planAt(filter spi.Filter, current docRoot) (pitPlans, error) {
	push, err := spi.PlanPushdown(filter, classifyLeaf)
	if err != nil {
		return pitPlans{}, err
	}
	unchanged, err := planOver(push, current)
	if err != nil {
		return pitPlans{}, err
	}
	changed, err := planOver(push, statementRoot(true))
	return pitPlans{unchanged: unchanged, changed: changed}, err
}

// pitPart is what a read at an instant takes from one of its parts.
type pitPart struct {
	cols       string // the projection: docOnceScanQuery's cols
	plan       sqlPlan
	decompress bool   // whether cols or plan reads the decompressed document
	order      string // the part's own ORDER BY, or ""
	limit      string // the LIMIT clause at which the part stops, or ""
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
func (p pitPart) cut(sql string) string {
	if p.limit == "" || p.order != "" {
		return sql + p.order + p.limit
	}
	return `WITH part AS MATERIALIZED (` + sql + `) SELECT * FROM part` + p.limit
}

// pitDocRows is the model's entities at the instant, both parts, each reading
// every row's document once, and the arguments of their filters. baseArgs is
// the number of placeholders the statement consumes before them, and periods
// the installation mode.
func pitDocRows(periods bool, unchanged, changed pitPart, baseArgs int) (string, []any) {
	args := append([]any{}, unchanged.plan.args...)
	sql := `(` + unchanged.cut(docOnceScanQuery(unchanged.cols, pitUnchanged, unchanged.plan, unchanged.decompress, baseArgs)) + `)
             UNION ALL
             (` + changed.cut(pitChangedDocs(periods, changed, baseArgs+len(args))) + `)`
	return sql, append(args, changed.plan.args...)
}

// pitChangedDocs is the changed part with documents, without its limit.
func pitChangedDocs(periods bool, p pitPart, baseArgs int) string {
	return pitChanged(periods, pitVersions{
		cols:       p.cols,
		version:    versionMetaColumnList + ", ev.doc AS stored_doc",
		metaWhere:  shiftPlaceholders(p.plan.metaWhere, baseArgs),
		docWhere:   shiftPlaceholders(p.plan.docWhere, baseArgs),
		decompress: p.decompress,
	})
}

// pitScanQuery is the statement Search and Iterate run at an instant: both
// parts, filtered by plans and merged in order. limit 0 is no limit. With one,
// $5 is the limit, and each part stops at it too. The row is
// entityColumnList's, in its order.
//
// A part is ordered on its own only where the first sort key is a data field,
// which an operator's index can serve. In the order of the id or of a metadata
// field the planner could walk idx_entities_model_entity_id or
// idx_entities_model_modified, which hold every entity the model ever had. An
// unordered part gives the same result: with limit matches or more its rows
// need not be the first in the order, but then only their number counts, since
// limit is one more than Search may return, and Search refuses the result.
//
// A part projects its sort keys as sk_i, and the merge orders by those. The
// byte order of a text key is part of its expression (COLLATE "C"), and a
// column of a subquery keeps the collation of its expression.
func (s *entityStore) pitScanQuery(entityName, modelVersion string, at time.Time, plans pitPlans, order []spi.OrderSpec, limit int) (string, []any, error) {
	args := []any{string(s.tenantID), entityName, modelVersion, at}
	limitClause := ""
	if limit > 0 {
		args = append(args, limit)
		limitClause = fmt.Sprintf(" LIMIT $%d", len(args))
	}
	ordered := limit > 0 && len(order) > 0 && order[0].Source == spi.SourceData
	var merged []orderTerm // the same for both parts
	part := func(plan sqlPlan) (pitPart, error) {
		d := &docReader{root: plan.root}
		terms, err := orderTerms(order, d)
		if err != nil {
			return pitPart{}, err
		}
		p := pitPart{cols: entityMetaColumnList + ", stored_doc", plan: plan,
			decompress: plan.reads.or(d.reads).decompressed, limit: limitClause}
		if ordered {
			p.order = orderByClause(terms)
		}
		merged = make([]orderTerm, len(terms))
		for i, t := range terms {
			key := fmt.Sprintf("sk_%d", i)
			p.cols += ", " + t.expr + " AS " + key
			merged[i] = orderTerm{expr: key, direction: t.direction}
		}
		return p, nil
	}
	unchanged, err := part(plans.unchanged)
	if err != nil {
		return "", nil, err
	}
	changed, err := part(plans.changed)
	if err != nil {
		return "", nil, err
	}
	rows, filterArgs := pitDocRows(s.periods, unchanged, changed, len(args))
	return `SELECT ` + entityMetaColumnList + `, stored_doc FROM (` + rows + `) u` + orderByClause(merged) + limitClause,
		append(args, filterArgs...), nil
}

// stateOnlyFilter reports whether f reads nothing but the state: it is the
// zero filter, or an AND or OR whose every leaf is the metadata field state. A
// NOT is never part of a pushed filter (spi.PlanPushdown).
func stateOnlyFilter(f spi.Filter) bool {
	switch f.Op {
	case "":
		return true
	case spi.FilterAnd, spi.FilterOr:
		for _, c := range f.Children {
			if !stateOnlyFilter(c) {
				return false
			}
		}
		return true
	}
	return f.Source == spi.SourceMeta && f.Path == "state"
}

// getPageAtQuery is a page of the model's entities at the instant, with their
// documents: $5 limit, $6 offset. It walks idx_entities_model_entity_id, which
// holds deleted entities too, in id order and stops at the page's end. The two
// parts are the arms of the lateral, each under a condition on the entity
// alone, so that an unchanged entity's row costs no probe of the history. It is
// the same statement in both installation modes: it finds its entities by id,
// and the period table's index finds them by period.
//
// In both arms a bare column is the one at the instant: the first has no FROM
// clause, so its names are those of e. r.* is entityColumnList, in its order.
var getPageAtQuery = `SELECT r.* FROM entities e
             CROSS JOIN LATERAL (
                SELECT ` + entityColumnList + ` WHERE e.last_modified <= $4
                UNION ALL
                SELECT ` + entityColumnList + ` FROM (
                  ` + pitVersionAt(versionColumnList) + `
                ) v
                ` + pitLivenessFilter + ` AND e.last_modified > $4
             ) r
             WHERE e.tenant_id = $1 AND e.model_name = $2 AND e.model_version = $3
               AND e.creation_date <= $4 AND NOT (e.deleted AND e.last_modified <= $4)
             ORDER BY e.entity_id COLLATE "C"
             LIMIT $5 OFFSET $6`
