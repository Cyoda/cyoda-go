-- Restores the version-14 layout: entity metadata in the meta BLOB, written
-- from the columns in the shape version 14 stores (a DELETED version's BLOB
-- holds only the delete's attribution kind and executor). Both tables are
-- rebuilt as the up migration rebuilds them, to the version-14 column order
-- and definitions, with their version-14 indexes and views.
BEGIN;

DROP VIEW entities_readable;
DROP VIEW entity_versions_readable;

CREATE TABLE entities_v14 (
    tenant_id     TEXT    NOT NULL,
    entity_id     TEXT    NOT NULL,
    model_name    TEXT    NOT NULL,
    model_version TEXT    NOT NULL,
    version       INTEGER NOT NULL,
    data          BLOB    NOT NULL,
    meta          BLOB,
    deleted       INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, entity_id)
) STRICT;

INSERT INTO entities_v14
    (tenant_id, entity_id, model_name, model_version, version, data, meta,
     deleted, created_at, updated_at)
SELECT tenant_id, entity_id, model_name, model_version, version, data,
       jsonb_object(
           'id', entity_id, 'tenant_id', tenant_id, 'model_name', model_name, 'model_version', model_version,
           'state', state, 'version', version, 'creation_date', created_at, 'last_modified_date', updated_at,
           'transaction_id', transaction_id, 'change_type', change_type, 'change_user', change_user,
           'change_user_kind', change_user_kind, 'change_executor_id', change_executor_id,
           'change_executor_kind', change_executor_kind, 'transition_for_latest_save', transition),
       deleted, created_at, updated_at
FROM entities;

CREATE TABLE entity_versions_v14 (
    tenant_id      TEXT    NOT NULL,
    entity_id      TEXT    NOT NULL,
    model_name     TEXT    NOT NULL,
    model_version  TEXT    NOT NULL,
    version        INTEGER NOT NULL,
    data           BLOB,
    meta           BLOB,
    change_type    TEXT    NOT NULL,
    transaction_id TEXT    NOT NULL,
    submit_time    INTEGER NOT NULL,
    user_id        TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, entity_id, version)
) STRICT, WITHOUT ROWID;

INSERT INTO entity_versions_v14
    (tenant_id, entity_id, model_name, model_version, version, data, meta,
     change_type, transaction_id, submit_time, user_id)
SELECT tenant_id, entity_id, model_name, model_version, version, data,
       CASE WHEN change_type = 'DELETED' THEN jsonb_object(
                'change_user_kind', change_user_kind, 'change_executor_id', change_executor_id,
                'change_executor_kind', change_executor_kind)
            ELSE jsonb_object(
                'id', entity_id, 'tenant_id', tenant_id, 'model_name', model_name, 'model_version', model_version,
                'state', state, 'version', version, 'creation_date', created_at, 'last_modified_date', submit_time,
                'transaction_id', transaction_id, 'change_type', change_type, 'change_user', user_id,
                'change_user_kind', change_user_kind, 'change_executor_id', change_executor_id,
                'change_executor_kind', change_executor_kind, 'transition_for_latest_save', transition)
       END,
       change_type, transaction_id, submit_time, user_id
FROM entity_versions;

-- Dropping a table drops its indexes, idx_entities_state among them.
DROP TABLE entities;
DROP TABLE entity_versions;
ALTER TABLE entities_v14 RENAME TO entities;
ALTER TABLE entity_versions_v14 RENAME TO entity_versions;

CREATE INDEX idx_entities_model
    ON entities (tenant_id, model_name, model_version)
    WHERE NOT deleted;

CREATE INDEX idx_entities_model_id ON entities (tenant_id, model_name, model_version, entity_id);

CREATE INDEX idx_entity_versions_submit_time
    ON entity_versions (tenant_id, entity_id, submit_time);

CREATE INDEX idx_entity_versions_model
    ON entity_versions (tenant_id, model_name, model_version);

CREATE VIEW entities_readable AS
SELECT tenant_id, entity_id, model_name, model_version, version,
       json(data) AS data, json(meta) AS meta,
       deleted, created_at, updated_at
FROM entities;

CREATE VIEW entity_versions_readable AS
SELECT tenant_id, entity_id, model_name, model_version, version,
       json(data) AS data, json(meta) AS meta,
       change_type, transaction_id, submit_time, user_id
FROM entity_versions;

COMMIT;
