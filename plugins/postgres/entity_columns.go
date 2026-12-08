package postgres

import (
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	spi "github.com/cyoda/cyoda-go-spi"
)

// An entity is stored as columns plus a document. The document (doc) holds
// the entity's domain data and nothing else; every metadata field is a column
// of its own, on entities (the current version) and on entity_versions (each
// version). A deleted version is change_type = 'DELETED' and stores no
// document (NULL). entities.deleted marks a deleted entity, and every write
// sets it together with change_type.

// metaColumns are the text metadata columns a write sets, in the form they
// are stored. change_type is not taken from here by a save: the store decides
// it (setSaveChangeType, and 'CREATED'/'UPDATED' in saveOn's upsert).
type metaColumns struct {
	State, Transition, ChangeType, ChangeUser, ChangeUserKind,
	ChangeExecutorID, ChangeExecutorKind, TransactionID string
}

// metaColumnsOf is m's text metadata as column values.
func metaColumnsOf(m spi.EntityMeta) metaColumns {
	return metaColumns{
		State:              m.State,
		Transition:         m.TransitionForLatestSave,
		ChangeType:         m.ChangeType,
		ChangeUser:         m.ChangeUser,
		ChangeUserKind:     string(m.ChangeUserKind),
		ChangeExecutorID:   m.ChangeExecutor.ID,
		ChangeExecutorKind: string(m.ChangeExecutor.Kind),
		TransactionID:      m.TransactionID,
	}
}

// validateEntityData returns the document to store for an entity's data. Data
// must be a JSON object; empty data is stored as the empty object.
//
// The JSON literal null is refused: it decodes into a nil map without error,
// and a processor returning {"data":null} produces exactly those bytes. Reads
// would otherwise return a document that is not an object.
func validateEntityData(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return []byte("{}"), nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("entity data must be a JSON object: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("entity data must be a JSON object, got null")
	}
	return data, nil
}

// entityDataOut is the Data a read returns for a stored document: the
// document with its top-level keys in Go's sorted order, each value as jsonb renders it,
// HTML-escaped by encoding/json. That form is what callers have always been
// given (entity_data_bytes_test.go pins it). The empty object is returned as
// `{}`, never as no data: a consumer decodes Data directly, and decoding a
// zero-length slice fails. Every read excludes deletions before it scans a
// row, so a document reaching here is never a deleted version's NULL.
func entityDataOut(doc []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(doc, &m); err != nil {
		return nil, fmt.Errorf("failed to decode entity document: %w", err)
	}
	if m == nil {
		return nil, fmt.Errorf("entity document is not a JSON object")
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to encode entity data: %w", err)
	}
	return out, nil
}

// entityMetaColumnList is an entity's metadata columns, in the order
// entityRow.dest scans them ahead of the document (entityColumnList). The
// point-in-time base and the version reads project entity_versions under these
// same names (versionMetaColumnList), so one scanner and one name→column table
// (metaFieldColumn) serve both.
const entityMetaColumnList = `entity_id, tenant_id, model_name, model_version, version, state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id, creation_date, last_modified`

// entityColumnList is entityMetaColumnList followed by the document, the order
// scanEntity reads.
const entityColumnList = entityMetaColumnList + `, doc`

// versionMetaColumnList projects an entity_versions row's metadata (alias ev)
// under the names of entityMetaColumnList, in the same order. A version's
// last-modified instant is its transaction_time: the instant the transaction
// that wrote it committed (spi.EntityMeta.LastModifiedDate). valid_time equals
// it for every write today and is reserved for a backdated write.
const versionMetaColumnList = `ev.entity_id, ev.tenant_id, ev.model_name, ev.model_version, ev.version, ev.state, ev.transition, ev.change_type, ev.change_user, ev.change_user_kind, ev.change_executor_id, ev.change_executor_kind, ev.transaction_id, ev.creation_date, ev.transaction_time AS last_modified`

// versionColumnList is versionMetaColumnList followed by the version's document.
const versionColumnList = versionMetaColumnList + `, ev.doc`

// entityRow receives one row of entityColumnList.
type entityRow struct {
	meta                                       spi.EntityMeta
	tenantID, userKind, executorID, executorKd string
	doc                                        []byte
}

// dest is the scan destination list for entityColumnList, in its order.
func (r *entityRow) dest() []any {
	return []any{
		&r.meta.ID, &r.tenantID, &r.meta.ModelRef.EntityName, &r.meta.ModelRef.ModelVersion,
		&r.meta.Version, &r.meta.State, &r.meta.TransitionForLatestSave, &r.meta.ChangeType,
		&r.meta.ChangeUser, &r.userKind, &r.executorID, &r.executorKd, &r.meta.TransactionID,
		&r.meta.CreationDate, &r.meta.LastModifiedDate, &r.doc,
	}
}

// entity builds the entity the row holds.
func (r *entityRow) entity() (*spi.Entity, error) {
	data, err := entityDataOut(r.doc)
	if err != nil {
		return nil, fmt.Errorf("entity %s: %w", r.meta.ID, err)
	}
	meta := r.meta
	meta.TenantID = spi.TenantID(r.tenantID)
	meta.ChangeUserKind = spi.PrincipalKind(r.userKind)
	meta.ChangeExecutor = spi.Principal{ID: r.executorID, Kind: spi.PrincipalKind(r.executorKd)}
	return &spi.Entity{Meta: meta, Data: data}, nil
}

// scanEntity reads one row of entityColumnList. pgx.Rows is a pgx.Row, so it
// serves a result set row by row as well as a single-row query.
func scanEntity(row pgx.Row) (*spi.Entity, error) {
	var r entityRow
	if err := row.Scan(r.dest()...); err != nil {
		return nil, err
	}
	return r.entity()
}

// metaFieldColumn maps each meta field name a filter or sort may name to its
// column. Both bases expose these names: entities directly, the
// point-in-time base through versionColumnList. It is also the allow-list
// validateOrderSpecs applies to meta sort paths. A meta name not in it has no
// column, and planning a filter or sort on it is an error.
var metaFieldColumn = map[string]string{
	"id":                      "entity_id",
	"state":                   "state",
	"creationDate":            "creation_date",
	"lastUpdateTime":          "last_modified",
	"transitionForLatestSave": "transition",
	"transactionId":           "transaction_id",
}

// metaColumnIsTimestamp reports whether a metaFieldColumn column is a
// TIMESTAMPTZ rather than text.
func metaColumnIsTimestamp(col string) bool {
	return col == "creation_date" || col == "last_modified"
}

// metaColumnFor resolves a meta field name to its column.
func metaColumnFor(path string) (string, error) {
	col, ok := metaFieldColumn[path]
	if !ok {
		return "", fmt.Errorf("%w: meta field %q has no column", ErrInvalidFilterPath, path)
	}
	return col, nil
}
