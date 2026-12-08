-- Entity metadata moves out of the meta BLOB into columns of its own, on
-- entities and on entity_versions; the BLOB is dropped. The data column holds
-- the entity's domain data only.
--
-- A deleted version is change_type = 'DELETED' (entity_versions has no
-- deleted column). entities.deleted marks a deleted entity; every write sets
-- it together with change_type.

-- A meta BLOB that is NULL is a corrupt row, which the readers of this
-- version refuse. json() rejects the substituted text, so the migration fails
-- here. The check runs before the transaction below opens: a failure inside
-- it would leave the migration's connection in an open transaction.
SELECT count(json(COALESCE(meta, 'missing-meta'))) FROM entities;
SELECT count(json(COALESCE(meta, 'missing-meta'))) FROM entity_versions;

-- Explicit BEGIN/COMMIT: the conversion is several statements and must not be
-- left half done (see migrate.go's NoTxWrap doc).
BEGIN;

-- The views read meta, and a column a view reads cannot be dropped.
DROP VIEW entities_readable;
DROP VIEW entity_versions_readable;

ALTER TABLE entities ADD COLUMN state                TEXT NOT NULL DEFAULT '';
ALTER TABLE entities ADD COLUMN transition           TEXT NOT NULL DEFAULT '';
ALTER TABLE entities ADD COLUMN change_type          TEXT NOT NULL DEFAULT '';
ALTER TABLE entities ADD COLUMN change_user          TEXT NOT NULL DEFAULT '';
ALTER TABLE entities ADD COLUMN change_user_kind     TEXT NOT NULL DEFAULT '';
ALTER TABLE entities ADD COLUMN change_executor_id   TEXT NOT NULL DEFAULT '';
ALTER TABLE entities ADD COLUMN change_executor_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE entities ADD COLUMN transaction_id       TEXT NOT NULL DEFAULT '';

-- change_type, transaction_id, submit_time (last modified) and user_id
-- (change user) are already columns of entity_versions.
ALTER TABLE entity_versions ADD COLUMN created_at           INTEGER NOT NULL DEFAULT 0;
ALTER TABLE entity_versions ADD COLUMN state                TEXT    NOT NULL DEFAULT '';
ALTER TABLE entity_versions ADD COLUMN transition           TEXT    NOT NULL DEFAULT '';
ALTER TABLE entity_versions ADD COLUMN change_user_kind     TEXT    NOT NULL DEFAULT '';
ALTER TABLE entity_versions ADD COLUMN change_executor_id   TEXT    NOT NULL DEFAULT '';
ALTER TABLE entity_versions ADD COLUMN change_executor_kind TEXT    NOT NULL DEFAULT '';

-- A key the BLOB omitted (its text keys are omitempty) is ''.
UPDATE entities SET
    state                = COALESCE(json_extract(meta, '$.state'), ''),
    transition           = COALESCE(json_extract(meta, '$.transition_for_latest_save'), ''),
    change_type          = COALESCE(json_extract(meta, '$.change_type'), ''),
    change_user          = COALESCE(json_extract(meta, '$.change_user'), ''),
    change_user_kind     = COALESCE(json_extract(meta, '$.change_user_kind'), ''),
    change_executor_id   = COALESCE(json_extract(meta, '$.change_executor_id'), ''),
    change_executor_kind = COALESCE(json_extract(meta, '$.change_executor_kind'), ''),
    transaction_id       = COALESCE(json_extract(meta, '$.transaction_id'), '');

UPDATE entity_versions SET
    created_at           = json_extract(meta, '$.creation_date'),
    state                = COALESCE(json_extract(meta, '$.state'), ''),
    transition           = COALESCE(json_extract(meta, '$.transition_for_latest_save'), ''),
    change_user_kind     = COALESCE(json_extract(meta, '$.change_user_kind'), ''),
    change_executor_id   = COALESCE(json_extract(meta, '$.change_executor_id'), ''),
    change_executor_kind = COALESCE(json_extract(meta, '$.change_executor_kind'), '')
WHERE change_type <> 'DELETED';

-- A DELETED version's BLOB holds only the delete's attribution kind and
-- executor. Its state and creation date are the entity's when it was deleted:
-- those of the latest live version before it, or, for a version-1 tombstone
-- (a create and a delete in one transaction), those the entities row holds.
UPDATE entity_versions SET
    change_user_kind     = COALESCE(json_extract(meta, '$.change_user_kind'), ''),
    change_executor_id   = COALESCE(json_extract(meta, '$.change_executor_id'), ''),
    change_executor_kind = COALESCE(json_extract(meta, '$.change_executor_kind'), ''),
    state = COALESCE(
        (SELECT p.state FROM entity_versions p
          WHERE p.tenant_id = entity_versions.tenant_id AND p.entity_id = entity_versions.entity_id
            AND p.version < entity_versions.version AND p.change_type <> 'DELETED'
          ORDER BY p.version DESC LIMIT 1),
        (SELECT e.state FROM entities e
          WHERE e.tenant_id = entity_versions.tenant_id AND e.entity_id = entity_versions.entity_id)),
    created_at = COALESCE(
        (SELECT p.created_at FROM entity_versions p
          WHERE p.tenant_id = entity_versions.tenant_id AND p.entity_id = entity_versions.entity_id
            AND p.version < entity_versions.version AND p.change_type <> 'DELETED'
          ORDER BY p.version DESC LIMIT 1),
        (SELECT e.created_at FROM entities e
          WHERE e.tenant_id = entity_versions.tenant_id AND e.entity_id = entity_versions.entity_id))
WHERE change_type = 'DELETED';

-- A delete left the entities row's BLOB as the last save wrote it. A deleted
-- row records its delete: the change type, no transition, and the
-- transaction and attribution of its latest tombstone. Its state stays.
UPDATE entities SET
    change_type = 'DELETED',
    transition  = '',
    transaction_id = (SELECT t.transaction_id FROM entity_versions t
        WHERE t.tenant_id = entities.tenant_id AND t.entity_id = entities.entity_id AND t.change_type = 'DELETED'
        ORDER BY t.version DESC LIMIT 1),
    change_user = (SELECT t.user_id FROM entity_versions t
        WHERE t.tenant_id = entities.tenant_id AND t.entity_id = entities.entity_id AND t.change_type = 'DELETED'
        ORDER BY t.version DESC LIMIT 1),
    change_user_kind = (SELECT t.change_user_kind FROM entity_versions t
        WHERE t.tenant_id = entities.tenant_id AND t.entity_id = entities.entity_id AND t.change_type = 'DELETED'
        ORDER BY t.version DESC LIMIT 1),
    change_executor_id = (SELECT t.change_executor_id FROM entity_versions t
        WHERE t.tenant_id = entities.tenant_id AND t.entity_id = entities.entity_id AND t.change_type = 'DELETED'
        ORDER BY t.version DESC LIMIT 1),
    change_executor_kind = (SELECT t.change_executor_kind FROM entity_versions t
        WHERE t.tenant_id = entities.tenant_id AND t.entity_id = entities.entity_id AND t.change_type = 'DELETED'
        ORDER BY t.version DESC LIMIT 1)
WHERE deleted;

ALTER TABLE entities DROP COLUMN meta;
ALTER TABLE entity_versions DROP COLUMN meta;

-- Readable views for CLI inspection of JSONB columns.
CREATE VIEW entities_readable AS
SELECT tenant_id, entity_id, model_name, model_version, version,
       json(data) AS data, deleted, state, transition, change_type,
       change_user, change_user_kind, change_executor_id, change_executor_kind,
       transaction_id, created_at, updated_at
FROM entities;

CREATE VIEW entity_versions_readable AS
SELECT tenant_id, entity_id, model_name, model_version, version,
       json(data) AS data, change_type, state, transition, transaction_id,
       created_at, submit_time, user_id, change_user_kind,
       change_executor_id, change_executor_kind
FROM entity_versions;

-- Count and statistics by state read this index and no row.
CREATE INDEX idx_entities_state
    ON entities (tenant_id, model_name, model_version, state)
    WHERE NOT deleted;

COMMIT;
