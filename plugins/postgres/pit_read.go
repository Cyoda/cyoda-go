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
//     at T is in entity_versions.
//
// An entity created after T is in neither. The split rests on what every
// commit writes: entities.last_modified is the commit instant of the entity's
// current version, creation_date that of its version 1.
//
// Placeholders, in every statement here: $1 tenant, $2 model name, $3 model
// version, $4 the instant. In a two-part statement the filter's follow the
// base's: once for both parts where no document is read (pitMetaRows), and
// once per part where one is (pitDocRows).

// pitUnchanged is the condition of the unchanged part on the entities row.
const pitUnchanged = `last_modified <= $4`

// pitCols is the projection of a read at an instant that returns no document.
type pitCols int

const (
	pitStateOnly pitCols = iota // entity_id, version, state
	pitMeta                     // entityMetaColumnList
)

// lists are the projection as column names, and as the version lateral
// projects them. change_type is in every lateral: pitLivenessFilter reads it.
func (c pitCols) lists() (names, lateral string) {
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

// pitUnchangedMeta is the unchanged part. where names bare columns, those of
// the entities row.
func pitUnchangedMeta(cols pitCols, where string) string {
	names, _ := cols.lists()
	return `SELECT ` + names + ` FROM entities
             WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3 AND NOT deleted
               AND ` + pitUnchanged + andFilter(where)
}

// pitChanged is the changed part: the entities changed since the instant,
// found through idx_entities_model_modified, and one probe of the history for
// each. version is the lateral that gives the version of an entity e, and
// where the WHERE clause above it. cols and where name bare columns: only the
// lateral's are in scope there, so state, version and last_modified are those
// at the instant, never the entity's current ones.
func pitChanged(cols, version, where string) string {
	return `SELECT ` + cols + ` FROM (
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

// pitChangedMeta is the changed part without documents, filtered by where.
func pitChangedMeta(cols pitCols, where string) string {
	names, lateral := cols.lists()
	return pitChanged(names, pitVersionAt(lateral), pitLivenessFilter+andFilter(where))
}

// pitMetaRows is the model's entities at the instant without their documents:
// both parts, each filtered by where, whose placeholders are numbered after
// the base's. With pitStateOnly, where may name only state.
func pitMetaRows(cols pitCols, where string) string {
	return pitUnchangedMeta(cols, where) + `
             UNION ALL
             ` + pitChangedMeta(cols, where)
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
	decompress bool   // whether cols, tail or plan reads the decompressed document
	tail       string // the part's own ORDER BY and LIMIT, or ""
}

// pitDocRows is the model's entities at the instant, both parts, each reading
// every row's document once, and the arguments of their filters. baseArgs is
// the number of placeholders the statement consumes before them.
func pitDocRows(unchanged, changed pitPart, baseArgs int) (string, []any) {
	args := append([]any{}, unchanged.plan.args...)
	sql := `(` + docOnceScanQuery(unchanged.cols, pitUnchanged, unchanged.plan, unchanged.decompress, baseArgs) + unchanged.tail + `)
             UNION ALL
             (` + pitChangedDocs(changed, baseArgs+len(args)) + `)`
	return sql, append(args, changed.plan.args...)
}

// pitChangedDocs is the changed part with documents.
//
// The decompression sits inside the version lateral, after the liveness filter
// and plan.metaWhere, behind OFFSET 0 so the planner neither pulls it up nor
// memoizes the lateral on the stored document. plan.docWhere applies above it.
// Pulled up, the decompression would run on every version, including those a
// metadata conjunct rejects. metaWhere's bare columns resolve to the version
// row y, never to the entity's current row e, because every metaFieldColumn
// column is a column of versionMetaColumnList
// (TestMetaFieldColumns_AreVersionColumns).
func pitChangedDocs(p pitPart, baseArgs int) string {
	version := pitVersionAt(versionMetaColumnList + ", ev.doc AS stored_doc")
	live := pitLivenessFilter + andFilter(shiftPlaceholders(p.plan.metaWhere, baseArgs))
	if !p.decompress {
		return pitChanged(p.cols, version, live) + p.tail
	}
	where := ""
	if p.plan.docWhere != "" {
		where = `WHERE ` + shiftPlaceholders(p.plan.docWhere, baseArgs)
	}
	return pitChanged(p.cols, `SELECT y.*, `+decompressedDoc("y.stored_doc")+` AS doc FROM (
                  `+version+`
                  ) y
                  `+live+`
                  OFFSET 0`, where) + p.tail
}

// pitScanQuery is the statement Search and Iterate run at an instant: both
// parts, filtered by plans and merged in order. limit 0 is no limit. With one,
// each part is ordered and cut on its own, so that an index in the order stops
// it early, and $5 is the limit. The row is entityColumnList's, in its order.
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
	var merged []orderTerm // the same for both parts
	part := func(plan sqlPlan) (pitPart, error) {
		d := &docReader{root: plan.root}
		terms, err := orderTerms(order, d)
		if err != nil {
			return pitPart{}, err
		}
		p := pitPart{cols: entityMetaColumnList + ", stored_doc", plan: plan, decompress: plan.reads.or(d.reads).decompressed}
		merged = make([]orderTerm, len(terms))
		for i, t := range terms {
			key := fmt.Sprintf("sk_%d", i)
			p.cols += ", " + t.expr + " AS " + key
			merged[i] = orderTerm{expr: key, direction: t.direction}
		}
		if limit > 0 {
			p.tail = orderByClause(terms) + limitClause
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
	rows, filterArgs := pitDocRows(unchanged, changed, len(args))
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
// alone, so that an unchanged entity's row costs no probe of the history.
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
