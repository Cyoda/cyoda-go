package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
)

// An entity is stored as columns plus a data BLOB. The data column holds the
// entity's domain data and nothing else; every metadata field is a column of
// its own, on entities (the current version) and on entity_versions (each
// version). A deleted version is change_type = 'DELETED' and stores no data
// (NULL). entities.deleted marks a deleted entity, and every write sets it
// together with change_type.
//
// entity_versions names two fields differently from entities: the last
// modified instant is submit_time (updated_at on entities) and the change
// user is user_id (change_user on entities).

// metaColumns are the text metadata columns a write sets, in the form they
// are stored.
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

// tombstoneColumns are the metadata columns of a delete: the DELETED change
// type, no transition, the deleting transaction and its attribution, and the
// state the entity had when it was deleted.
func tombstoneColumns(state, txID string, a spi.WriteAttribution) metaColumns {
	return metaColumns{
		State:              state,
		ChangeType:         "DELETED",
		ChangeUser:         a.Attributed.ID,
		ChangeUserKind:     string(a.Attributed.Kind),
		ChangeExecutorID:   a.Executor.ID,
		ChangeExecutorKind: string(a.Executor.Kind),
		TransactionID:      txID,
	}
}

// entityColumnList is the select list every read of an entity uses, in the
// order scanEntity scans it, under the names the entities table uses; the
// data BLOB is read as JSON text. A version base (versionAsEntity) projects
// entity_versions under the same names, so one scanner and one name→column
// table (metaFieldColumn) serve the current-state and the version reads.
const entityColumnList = entityMetaColumns + `, json(data) AS data`

// entityMetaColumns is entityColumnList without the data.
const entityMetaColumns = `entity_id, tenant_id, model_name, model_version, version, state, transition, change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id, created_at, updated_at`

// qualifiedColumns is columns (a list of names, as entityMetaColumns) with
// each name qualified by alias.
func qualifiedColumns(alias, columns string) string {
	names := strings.Split(columns, ", ")
	for i, n := range names {
		names[i] = alias + "." + n
	}
	return strings.Join(names, ", ")
}

// evEntityColumnList is entityColumnList qualified with the alias ev, for a
// version base.
const evEntityColumnList = `ev.entity_id, ev.tenant_id, ev.model_name, ev.model_version, ev.version, ev.state, ev.transition, ev.change_type, ev.change_user, ev.change_user_kind, ev.change_executor_id, ev.change_executor_kind, ev.transaction_id, ev.created_at, ev.updated_at, json(ev.data) AS data`

// versionMetaAsEntity projects the metadata of an entity_versions row (alias
// ev) under the names of entityColumnList; versionAsEntity adds the data as
// stored (JSONB). A version base selects one of them in a derived table
// aliased ev, so filter, sort and scan see the same names on both bases.
const versionMetaAsEntity = `ev.entity_id, ev.tenant_id, ev.model_name, ev.model_version, ev.version, ev.state, ev.transition, ev.change_type, ev.user_id AS change_user, ev.change_user_kind, ev.change_executor_id, ev.change_executor_kind, ev.transaction_id, ev.created_at, ev.submit_time AS updated_at`

const versionAsEntity = versionMetaAsEntity + `, ev.data`

// entityVersionsAt selects, for latestVersions, one entity's versions at or
// before an instant; it binds tenant, entity id, instant. The index is named
// because SQLite takes a tenant that has grown since an ANALYZE for a few rows
// and then reads all of the tenant's versions through
// idx_entity_versions_model.
const entityVersionsAt = `INDEXED BY idx_entity_versions_submit_time
	                WHERE tenant_id = ? AND entity_id = ? AND submit_time <= ?`

// latestVersionBase selects, as evEntityColumnList, one entity's latest version
// at or before an instant; it binds tenant, entity id, instant, tenant. The
// derived table is aliased ev, so a caller appends " WHERE ev...."; a deleted
// version is included, for the caller to exclude or decide on.
func latestVersionBase() string {
	return latestVersions(evEntityColumnList, versionAsEntity, entityVersionsAt)
}

// latestVersionMetaBase is latestVersionBase without the document: the
// derived table ev carries every metadata column under its entity name, and
// projection selects from them. A statement built on it reads no data.
func latestVersionMetaBase(projection string) string {
	return latestVersions(projection, versionMetaAsEntity, entityVersionsAt)
}

// latestVersions is the one latest-version join the version bases share. The
// CROSS JOIN fixes the order: SQLite finds the latest version numbers first
// and fetches each row by primary key. Left to choose, and without planner
// statistics, it reads every version of the tenant instead.
//
// selection follows "FROM entity_versions": the WHERE clause that admits the
// versions, after an INDEXED BY where one is needed. It names entity_versions'
// own columns and binds its own arguments, which precede one more for the
// tenant.
func latestVersions(projection, versionColumns, selection string) string {
	return `SELECT ` + projection + `
	        FROM (
	            SELECT ` + versionColumns + `
	            FROM (
	                SELECT entity_id, MAX(version) AS max_ver
	                FROM entity_versions ` + selection + `
	                GROUP BY entity_id
	            ) latest
	            CROSS JOIN entity_versions ev ON ev.entity_id = latest.entity_id AND ev.version = latest.max_ver
	            WHERE ev.tenant_id = ?
	        ) ev`
}

// scanEntity reads one row of entityColumnList. A deleted version has no data:
// its NULL data column reads as nil. No row is spi.ErrNotFound.
func scanEntity(row interface{ Scan(...any) error }) (*spi.Entity, error) {
	var (
		m                                    spi.EntityMeta
		tenantID, userKind, execID, execKind string
		createdAt, updatedAt                 int64
		data                                 []byte
	)
	if err := row.Scan(&m.ID, &tenantID, &m.ModelRef.EntityName, &m.ModelRef.ModelVersion, &m.Version,
		&m.State, &m.TransitionForLatestSave, &m.ChangeType, &m.ChangeUser, &userKind,
		&execID, &execKind, &m.TransactionID, &createdAt, &updatedAt, &data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, spi.ErrNotFound
		}
		return nil, fmt.Errorf("scan entity: %w", err)
	}
	m.TenantID = spi.TenantID(tenantID)
	m.ChangeUserKind = spi.PrincipalKind(userKind)
	m.ChangeExecutor = spi.Principal{ID: execID, Kind: spi.PrincipalKind(execKind)}
	m.CreationDate = microToTime(createdAt)
	m.LastModifiedDate = microToTime(updatedAt)
	return &spi.Entity{Meta: m, Data: data}, nil
}

// metaFieldColumn maps each meta field name a filter or sort may name to its
// column. Both bases expose these names: entities directly, a version base
// through versionAsEntity. It is also the allow-list validateOrderSpecs
// applies to meta sort paths. A meta name not in it has no column, and
// planning a filter or sort on it is an error.
var metaFieldColumn = map[string]string{
	"id":                      "entity_id",
	"state":                   "state",
	"creationDate":            "created_at",
	"lastUpdateTime":          "updated_at",
	"transitionForLatestSave": "transition",
	"transactionId":           "transaction_id",
}

// metaColumnFor resolves a meta field name to its column.
func metaColumnFor(path string) (string, error) {
	col, ok := metaFieldColumn[path]
	if !ok {
		return "", fmt.Errorf("%w: meta field %q has no column", ErrInvalidFilterPath, path)
	}
	return col, nil
}

// upsertEntityRow writes e as the live current version of its entity: every
// column, data and metadata, in one statement. createdAt and updatedAt are
// the creation and last-modified instants in microseconds.
func upsertEntityRow(ctx context.Context, tx *sql.Tx, tid string, e *spi.Entity, createdAt, updatedAt int64) error {
	c := metaColumnsOf(e.Meta)
	_, err := tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO entities
		 (tenant_id, entity_id, model_name, model_version, version, data, deleted,
		  state, transition, change_type, change_user, change_user_kind,
		  change_executor_id, change_executor_kind, transaction_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, jsonb(?), 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tid, e.Meta.ID, e.Meta.ModelRef.EntityName, e.Meta.ModelRef.ModelVersion, e.Meta.Version, string(e.Data),
		c.State, c.Transition, c.ChangeType, c.ChangeUser, c.ChangeUserKind,
		c.ChangeExecutorID, c.ChangeExecutorKind, c.TransactionID, createdAt, updatedAt)
	return err
}

// insertVersionRow records one version of an entity. data is nil for a
// deleted version, which stores none (NULL); submitTime is the version's
// last-modified instant in microseconds.
func insertVersionRow(ctx context.Context, tx *sql.Tx, tid, entityID string, model spi.ModelRef, version int64,
	data []byte, c metaColumns, createdAt, submitTime int64) error {
	var d any
	if data != nil {
		d = string(data)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO entity_versions
		 (tenant_id, entity_id, model_name, model_version, version, data,
		  state, transition, change_type, user_id, change_user_kind,
		  change_executor_id, change_executor_kind, transaction_id, created_at, submit_time)
		 VALUES (?, ?, ?, ?, ?, jsonb(?), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tid, entityID, model.EntityName, model.ModelVersion, version, d,
		c.State, c.Transition, c.ChangeType, c.ChangeUser, c.ChangeUserKind,
		c.ChangeExecutorID, c.ChangeExecutorKind, c.TransactionID, createdAt, submitTime)
	return err
}

// markEntityRowDeleted turns an existing entities row into its deleted
// version: the version number, the delete's metadata columns (c, from
// tombstoneColumns) and its instant. The data stays as it was; no reader
// returns a deleted entity's data.
func markEntityRowDeleted(ctx context.Context, tx *sql.Tx, tid, entityID string, version int64, c metaColumns, updatedAt int64) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE entities SET deleted = 1, version = ?, updated_at = ?,
		   state = ?, transition = ?, change_type = ?, change_user = ?, change_user_kind = ?,
		   change_executor_id = ?, change_executor_kind = ?, transaction_id = ?
		 WHERE tenant_id = ? AND entity_id = ?`,
		version, updatedAt,
		c.State, c.Transition, c.ChangeType, c.ChangeUser, c.ChangeUserKind,
		c.ChangeExecutorID, c.ChangeExecutorKind, c.TransactionID,
		tid, entityID)
	return err
}
