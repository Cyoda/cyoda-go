-- Restores the version-14 layout: entity metadata in the meta BLOB, written
-- from the columns in the shape version 14 stores (a DELETED version's BLOB
-- holds only the delete's attribution kind and executor), then the columns
-- are dropped.
BEGIN;

DROP VIEW entities_readable;
DROP VIEW entity_versions_readable;
DROP INDEX idx_entities_state;

ALTER TABLE entities ADD COLUMN meta BLOB;
ALTER TABLE entity_versions ADD COLUMN meta BLOB;

UPDATE entities SET meta = jsonb_object(
    'id', entity_id, 'tenant_id', tenant_id, 'model_name', model_name, 'model_version', model_version,
    'state', state, 'version', version, 'creation_date', created_at, 'last_modified_date', updated_at,
    'transaction_id', transaction_id, 'change_type', change_type, 'change_user', change_user,
    'change_user_kind', change_user_kind, 'change_executor_id', change_executor_id,
    'change_executor_kind', change_executor_kind, 'transition_for_latest_save', transition);

UPDATE entity_versions SET meta = CASE
    WHEN change_type = 'DELETED' THEN jsonb_object(
        'change_user_kind', change_user_kind, 'change_executor_id', change_executor_id,
        'change_executor_kind', change_executor_kind)
    ELSE jsonb_object(
        'id', entity_id, 'tenant_id', tenant_id, 'model_name', model_name, 'model_version', model_version,
        'state', state, 'version', version, 'creation_date', created_at, 'last_modified_date', submit_time,
        'transaction_id', transaction_id, 'change_type', change_type, 'change_user', user_id,
        'change_user_kind', change_user_kind, 'change_executor_id', change_executor_id,
        'change_executor_kind', change_executor_kind, 'transition_for_latest_save', transition)
    END;

ALTER TABLE entities DROP COLUMN state;
ALTER TABLE entities DROP COLUMN transition;
ALTER TABLE entities DROP COLUMN change_type;
ALTER TABLE entities DROP COLUMN change_user;
ALTER TABLE entities DROP COLUMN change_user_kind;
ALTER TABLE entities DROP COLUMN change_executor_id;
ALTER TABLE entities DROP COLUMN change_executor_kind;
ALTER TABLE entities DROP COLUMN transaction_id;

ALTER TABLE entity_versions DROP COLUMN created_at;
ALTER TABLE entity_versions DROP COLUMN state;
ALTER TABLE entity_versions DROP COLUMN transition;
ALTER TABLE entity_versions DROP COLUMN change_user_kind;
ALTER TABLE entity_versions DROP COLUMN change_executor_id;
ALTER TABLE entity_versions DROP COLUMN change_executor_kind;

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
