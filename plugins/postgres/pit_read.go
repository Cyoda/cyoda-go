package postgres

import spi "github.com/cyoda/cyoda-go-spi"

// A read of a model at an instant T that names no document is two disjoint
// parts, joined by UNION ALL in one statement and so on one snapshot:
//
//   - unchanged: an entity whose last change is not after T. Its row in
//     entities is its version at T; a deleted row is no entity at T.
//   - changed: an entity created at or before T and changed since. Its version
//     at T is in entity_versions.
//
// An entity created after T is in neither. The split rests on what every
// commit writes: entities.last_modified is the commit instant of the entity's
// current version, creation_date that of its version 1.
//
// Placeholders, in every statement here: $1 tenant, $2 model name, $3 model
// version, $4 the instant. A filter's follow them, and both parts read the
// same ones.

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
               AND last_modified <= $4` + andFilter(where)
}

// pitChangedMeta is the changed part: the entities changed since the instant,
// found through idx_entities_model_modified, and one probe of the history for
// each. where names bare columns; it stands above the probe, where only the
// version's columns are in scope, so state, version and last_modified are
// those at the instant.
func pitChangedMeta(cols pitCols, where string) string {
	names, lateral := cols.lists()
	return `SELECT ` + names + ` FROM (
                SELECT v.*
                FROM entities e
                CROSS JOIN LATERAL (
                  ` + pitVersionAt(lateral) + `
                ) v
                WHERE e.tenant_id = ` + tenantParam("$1") + ` AND e.model_name = $2 AND e.model_version = $3
                  AND e.last_modified > $4 AND e.creation_date <= $4
             ) latest
             ` + pitLivenessFilter + andFilter(where)
}

// pitMetaRows is the model's entities at the instant without their documents:
// both parts, each filtered by where, whose placeholders are numbered after
// the base's. With pitStateOnly, where may name only state.
func pitMetaRows(cols pitCols, where string) string {
	return pitUnchangedMeta(cols, where) + `
             UNION ALL
             ` + pitChangedMeta(cols, where)
}

// stateOnlyFilter reports whether f reads nothing but the state: it is the
// zero filter, or its every leaf is the metadata field state.
func stateOnlyFilter(f spi.Filter) bool {
	switch f.Op {
	case "":
		return true
	case spi.FilterAnd, spi.FilterOr, spi.FilterNot:
		for _, c := range f.Children {
			if !stateOnlyFilter(c) {
				return false
			}
		}
		return true
	}
	return f.Source == spi.SourceMeta && f.Path == "state"
}
