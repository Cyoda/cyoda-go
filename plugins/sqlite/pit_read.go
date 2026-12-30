package sqlite

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
)

// How the entities of a model at an instant T are read.
//
// A committed write strictly increases the submit time, so an entity's
// versions are ordered alike by version and by submit_time, and its entities
// row carries the submit time of version 1 (created_at) and of its current
// version (updated_at), a delete's included. At T an entity therefore does not
// exist yet when created_at > T, is its current row when updated_at <= T
// (absent when that is deleted), and is otherwise its latest version at or
// before T (absent when that is a deletion).
//
// A model-wide read takes the unchanged entities from entities and the changed
// ones from entity_versions, in one statement (snapshotRows). A page walks the
// model in entity_id order instead (getPageAsAtQuery). Neither reads a version that
// was replaced before T, or an entity deleted before T, except that the walk
// passes over the index entries of the latter.

// candidatePart is one part of the rows a full-row read selects from: rows of
// table that already satisfy the read's filter.
type candidatePart struct {
	// from is the FROM and WHERE clauses. Its columns carry the entities
	// column names, unqualified.
	from string
	// rowid names the row's rowid in table.
	rowid, table string
}

// candidateRows are the rows a read selects from, in disjoint parts, and the
// arguments of all their placeholders.
type candidateRows struct {
	parts []candidatePart
	args  []any
}

// union selects projection(i), whose columns must have the same names for
// every i, from part i of the candidates, all parts together, at most limit
// rows of each (-1: no bound).
//
// Several parts are each a subquery with a LIMIT, also when it bounds nothing.
// It keeps SQLite from pushing an ORDER BY of the statement above into the
// parts, where it reads the model in entity_id order, deleted entities
// included, to save the sort.
func (c candidateRows) union(projection func(i int) string, limit int) string {
	if len(c.parts) == 1 {
		return "SELECT " + projection(0) + " " + c.parts[0].from
	}
	parts := make([]string, len(c.parts))
	for i, p := range c.parts {
		parts[i] = "SELECT * FROM (SELECT " + projection(i) + " " + p.from + " LIMIT " + strconv.Itoa(limit) + ")"
	}
	return strings.Join(parts, " UNION ALL ")
}

// same is a projection that is alike for every part.
func same(projection string) func(int) string { return func(int) string { return projection } }

// currentRows are the live entities of the model that plan's WHERE admits.
func (s *entityStore) currentRows(opts spi.SearchOptions, plan sqlPlan) candidateRows {
	return candidateRows{
		parts: []candidatePart{{
			from: `FROM entities
		        WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND ` + liveRowTerm + plan.andWhere(0),
			rowid: "rowid", table: "entities",
		}},
		args: append([]any{string(s.tenantID), opts.ModelName, opts.ModelVersion}, plan.args...),
	}
}

// latestVersionOfX is the rowid of the latest version at or before the instant
// ?4 of the entity x. idx_entity_versions_submit_time answers it alone; it is
// named because SQLite takes a tenant that has grown since an ANALYZE for a
// few rows.
const latestVersionOfX = `(SELECT v.rowid FROM entity_versions v INDEXED BY idx_entity_versions_submit_time
	             WHERE v.tenant_id = x.tenant_id AND v.entity_id = x.entity_id AND v.submit_time <= ?4
	             ORDER BY v.submit_time DESC LIMIT 1)`

// snapshotRows are the entities of the model at the instant snapshotMicro that
// plan's WHERE admits: in the first part those unchanged since, from entities,
// in the second those changed since, from entity_versions.
//
//   - The indexes on live rows, an operator's included, serve the first part.
//     Its date is spelled as idx_entities_state holds it.
//   - The second part finds its entities through idx_entities_model_changed,
//     which holds the two dates as the expressions written here. The index is
//     named, for a tenant that has grown since an ANALYZE, unless the condition
//     tests the entity id: that is the id of x, so SQLite can seek the entity
//     itself. deleted is 0 in every row, so that the live-row term a condition
//     repeats (joinOr) holds.
//   - The parameters are numbered, and a filter's arguments bound once for both
//     parts: a condition may have thousands, and SQLite limits their number.
func (s *entityStore) snapshotRows(opts spi.SearchOptions, snapshotMicro int64, plan sqlPlan) candidateRows {
	const base = 4
	where := plan.andWhere(base)
	changed := "INDEXED BY idx_entities_model_changed"
	if strings.Contains(where, "entity_id") {
		changed = ""
	}
	return candidateRows{
		parts: []candidatePart{{
			from: `FROM entities
	        WHERE tenant_id = ?1 AND model_name = ?2 AND model_version = ?3 AND ` + liveRowTerm + ` AND 0 + updated_at <= ?4` + where,
			rowid: "rowid", table: "entities",
		}, {
			from: `FROM (
	          SELECT x.entity_id, ` + versionOfXAsEntity + `, 0 AS deleted, ev.rowid AS rid
	          FROM entities x ` + changed + `
	          CROSS JOIN entity_versions ev ON ev.rowid = ` + latestVersionOfX + `
	          WHERE x.tenant_id = ?1 AND x.model_name = ?2 AND x.model_version = ?3
	            AND x.updated_at + 0 > ?4 AND x.created_at + 0 <= ?4 AND ev.change_type <> 'DELETED'
	        ) ev WHERE 1` + where,
			rowid: "rid", table: "entity_versions",
		}},
		args: append([]any{string(s.tenantID), opts.ModelName, opts.ModelVersion, snapshotMicro}, plan.args...),
	}
}

// versionOfXAsEntity is versionAsEntity without the entity id.
var versionOfXAsEntity = strings.TrimPrefix(versionAsEntity, "ev.entity_id, ")

var placeholder = regexp.MustCompile(`\?`)

// andWhere is p's condition as a further conjunct, "" when there is none. With
// base above 0 its placeholders are numbered from base+1. A condition holds no
// other question mark: its text is the plugin's own and JSON paths, whose
// grammar has none.
func (p sqlPlan) andWhere(base int) string {
	if p.where == "" {
		return ""
	}
	where := p.where
	if base > 0 {
		n := base
		where = placeholder.ReplaceAllStringFunc(where, func(string) string {
			n++
			return "?" + strconv.Itoa(n)
		})
	}
	return " AND (" + where + ")"
}

// snapshotRowsQuery returns the statement selecting full rows (scanEntity's
// shape) of the entities of the model at snapshotMicro that plan's WHERE
// admits, ordered by order (orderKeys's order). With limit >= 0 it returns at
// most limit rows, and when there are more, which ones is unspecified: the
// caller refuses such a result. Point-in-time Search and Iterate and their
// in-transaction reads run it.
func (s *entityStore) snapshotRowsQuery(opts spi.SearchOptions, snapshotMicro int64, plan sqlPlan, order []spi.OrderSpec, limit int) (string, []any, error) {
	return lateRowsQuery(s.snapshotRows(opts, snapshotMicro, plan), order, limit)
}

// snapshotIDStateQuery selects the id and the state of every entity of the
// model at snapshotMicro, in entity_id order. It reads no data.
func (s *entityStore) snapshotIDStateQuery(opts spi.SearchOptions, snapshotMicro int64) (string, []any) {
	rows := s.snapshotRows(opts, snapshotMicro, sqlPlan{})
	return "SELECT entity_id, state FROM (" + rows.union(same("entity_id, state"), -1) + ") ORDER BY entity_id", rows.args
}

// snapshotCountByStateQuery counts the entities of the model at snapshotMicro
// by state. It reads no data, and for the entities unchanged since the instant
// idx_entities_state alone.
func (s *entityStore) snapshotCountByStateQuery(opts spi.SearchOptions, snapshotMicro int64) (string, []any) {
	rows := s.snapshotRows(opts, snapshotMicro, sqlPlan{})
	return "SELECT state, COUNT(*) FROM (" + rows.union(same("state"), -1) + ") GROUP BY state", rows.args
}

// getPageAsAtQuery selects full rows (scanEntity's shape) of the entities of a
// model at an instant in entity_id order; it binds tenant, model name, model
// version, instant, limit (-1: no bound) and offset. It walks the model in that
// order, passes over the entities that do not exist at the instant, and sorts
// nothing, so a caller that stops pulling rows ends the work.
var getPageAsAtQuery = fmt.Sprintf(`SELECT %s, json(ev.data) AS data
	 FROM entities x INDEXED BY idx_entities_model_id
	 CROSS JOIN entity_versions ev ON ev.rowid = %s
	 WHERE x.tenant_id = ?1 AND x.model_name = ?2 AND x.model_version = ?3
	   AND x.created_at + 0 <= ?4 AND (x.deleted + 0 = 0 OR x.updated_at + 0 > ?4) AND ev.change_type <> 'DELETED'
	 ORDER BY x.entity_id
	 LIMIT ?5 OFFSET ?6`, versionMetaAsEntity, latestVersionOfX)
