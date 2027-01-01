-- Entity metadata moves out of the meta BLOB into columns of its own, on
-- entities and on entity_versions; the BLOB is dropped. The data column holds
-- the entity's domain data only.
--
-- A deleted version is change_type = 'DELETED' (entity_versions has no
-- deleted column). entities.deleted marks a deleted entity; every write sets
-- it together with change_type.
--
-- Both tables are rebuilt (SQLite's documented table-rebuild procedure:
-- create the new table, copy, drop the old one, rename, recreate its indexes
-- and views) so that data is their LAST column. A reader of a column stored
-- after a large data BLOB walks the BLOB's overflow pages to reach it; with
-- data last, reading metadata never reads the document.
--
-- entity_versions becomes a rowid table (it was WITHOUT ROWID), its primary
-- key a unique index. A WITHOUT ROWID table stores whole records in its
-- b-tree's interior cells: with a document larger than a cell, every key
-- comparison of a primary-key seek reads the document's overflow pages, and
-- each reference to data in a statement reads them again. A rowid table keeps
-- records in its leaves only, and SQLite reads a large column once per row.
--
-- No table has a foreign key to either table, and neither has a trigger, so
-- the rebuild needs no foreign-key or trigger handling.

-- The migration fails, and both tables stay as version 14 left them, when a
-- row cannot be converted:
--   - A meta BLOB that is NULL or not valid JSON. Such a row is corrupt, and
--     the readers of version 14 refuse it. The two checks below reject it
--     (json() rejects the text substituted for NULL) before the transaction
--     opens, so nothing has run.
--   - A row the copy cannot fill: a value a NOT NULL or STRICT column of the
--     new tables refuses. These rows are corrupt too: a live version whose
--     meta has no integer creation_date; a DELETED version whose entity has
--     neither an entities row nor an earlier live version, so it has no state
--     or creation date; a deleted entity with no DELETED version, so there is
--     no delete to record. The copy fails inside the transaction, which stays
--     open, with nothing committed, on the migration's connection; SQLite
--     discards it when that connection closes, which the store does when a
--     migration fails.
-- Either way golang-migrate has already recorded version 15 as dirty.
SELECT count(json(COALESCE(meta, 'missing-meta'))) FROM entities;
SELECT count(json(COALESCE(meta, 'missing-meta'))) FROM entity_versions;

-- Explicit BEGIN/COMMIT: the conversion is several statements and must not be
-- left half done (see migrate.go's NoTxWrap doc).
BEGIN;

-- The views read the tables being replaced.
DROP VIEW entities_readable;
DROP VIEW entity_versions_readable;

-- change_type, transaction_id, submit_time (last modified) and user_id
-- (change user) were already columns of entity_versions, and keep their
-- definitions. The new metadata columns have no default: every writer names
-- every column, so a write that leaves one out fails instead of storing ''.
CREATE TABLE entity_versions_new (
    tenant_id            TEXT    NOT NULL,
    entity_id            TEXT    NOT NULL,
    model_name           TEXT    NOT NULL,
    model_version        TEXT    NOT NULL,
    version              INTEGER NOT NULL,
    change_type          TEXT    NOT NULL,
    state                TEXT    NOT NULL,
    transition           TEXT    NOT NULL,
    transaction_id       TEXT    NOT NULL,
    user_id              TEXT    NOT NULL DEFAULT '',
    change_user_kind     TEXT    NOT NULL,
    change_executor_id   TEXT    NOT NULL,
    change_executor_kind TEXT    NOT NULL,
    created_at           INTEGER NOT NULL,
    submit_time          INTEGER NOT NULL,
    data                 BLOB,
    PRIMARY KEY (tenant_id, entity_id, version)
) STRICT;

-- A key the BLOB omitted (its text keys are omitempty) is ''. A DELETED
-- version's BLOB holds only the delete's attribution kind and executor. Its
-- state and creation date are the entity's when it was deleted: those of the
-- latest live version before it, or, for a version-1 tombstone (a create and
-- a delete in one transaction), those the entities row holds.
INSERT INTO entity_versions_new
    (tenant_id, entity_id, model_name, model_version, version, change_type,
     state, transition, transaction_id, user_id, change_user_kind,
     change_executor_id, change_executor_kind, created_at, submit_time, data)
SELECT v.tenant_id, v.entity_id, v.model_name, v.model_version, v.version, v.change_type,
       CASE WHEN v.change_type = 'DELETED' THEN COALESCE(
                (SELECT COALESCE(json_extract(p.meta, '$.state'), '') FROM entity_versions p
                  WHERE p.tenant_id = v.tenant_id AND p.entity_id = v.entity_id
                    AND p.version < v.version AND p.change_type <> 'DELETED'
                  ORDER BY p.version DESC LIMIT 1),
                (SELECT COALESCE(json_extract(e.meta, '$.state'), '') FROM entities e
                  WHERE e.tenant_id = v.tenant_id AND e.entity_id = v.entity_id))
            ELSE COALESCE(json_extract(v.meta, '$.state'), '') END,
       COALESCE(json_extract(v.meta, '$.transition_for_latest_save'), ''),
       v.transaction_id,
       v.user_id,
       COALESCE(json_extract(v.meta, '$.change_user_kind'), ''),
       COALESCE(json_extract(v.meta, '$.change_executor_id'), ''),
       COALESCE(json_extract(v.meta, '$.change_executor_kind'), ''),
       CASE WHEN v.change_type = 'DELETED' THEN COALESCE(
                (SELECT json_extract(p.meta, '$.creation_date') FROM entity_versions p
                  WHERE p.tenant_id = v.tenant_id AND p.entity_id = v.entity_id
                    AND p.version < v.version AND p.change_type <> 'DELETED'
                  ORDER BY p.version DESC LIMIT 1),
                (SELECT e.created_at FROM entities e
                  WHERE e.tenant_id = v.tenant_id AND e.entity_id = v.entity_id))
            ELSE json_extract(v.meta, '$.creation_date') END,
       v.submit_time,
       v.data
FROM entity_versions v;

CREATE TABLE entities_new (
    tenant_id            TEXT    NOT NULL,
    entity_id            TEXT    NOT NULL,
    model_name           TEXT    NOT NULL,
    model_version        TEXT    NOT NULL,
    version              INTEGER NOT NULL,
    deleted              INTEGER NOT NULL DEFAULT 0,
    state                TEXT    NOT NULL,
    transition           TEXT    NOT NULL,
    change_type          TEXT    NOT NULL,
    change_user          TEXT    NOT NULL,
    change_user_kind     TEXT    NOT NULL,
    change_executor_id   TEXT    NOT NULL,
    change_executor_kind TEXT    NOT NULL,
    transaction_id       TEXT    NOT NULL,
    created_at           INTEGER NOT NULL,
    updated_at           INTEGER NOT NULL,
    data                 BLOB    NOT NULL,
    PRIMARY KEY (tenant_id, entity_id)
) STRICT;

-- A delete left the entities row's BLOB as the last save wrote it. A deleted
-- row records its delete: the change type, no transition, and the
-- transaction and attribution of its latest tombstone (t). Its state stays.
INSERT INTO entities_new
    (tenant_id, entity_id, model_name, model_version, version, deleted,
     state, transition, change_type, change_user, change_user_kind,
     change_executor_id, change_executor_kind, transaction_id,
     created_at, updated_at, data)
SELECT e.tenant_id, e.entity_id, e.model_name, e.model_version, e.version, e.deleted,
       COALESCE(json_extract(e.meta, '$.state'), ''),
       CASE WHEN e.deleted THEN '' ELSE COALESCE(json_extract(e.meta, '$.transition_for_latest_save'), '') END,
       CASE WHEN e.deleted THEN 'DELETED' ELSE COALESCE(json_extract(e.meta, '$.change_type'), '') END,
       CASE WHEN e.deleted THEN t.user_id ELSE COALESCE(json_extract(e.meta, '$.change_user'), '') END,
       CASE WHEN e.deleted THEN t.change_user_kind ELSE COALESCE(json_extract(e.meta, '$.change_user_kind'), '') END,
       CASE WHEN e.deleted THEN t.change_executor_id ELSE COALESCE(json_extract(e.meta, '$.change_executor_id'), '') END,
       CASE WHEN e.deleted THEN t.change_executor_kind ELSE COALESCE(json_extract(e.meta, '$.change_executor_kind'), '') END,
       CASE WHEN e.deleted THEN t.transaction_id ELSE COALESCE(json_extract(e.meta, '$.transaction_id'), '') END,
       e.created_at, e.updated_at, e.data
FROM entities e
LEFT JOIN entity_versions_new t
       ON e.deleted AND t.tenant_id = e.tenant_id AND t.entity_id = e.entity_id
      AND t.version = (SELECT MAX(x.version) FROM entity_versions_new x
                        WHERE x.tenant_id = e.tenant_id AND x.entity_id = e.entity_id
                          AND x.change_type = 'DELETED');

DROP TABLE entities;
DROP TABLE entity_versions;
ALTER TABLE entities_new RENAME TO entities;
ALTER TABLE entity_versions_new RENAME TO entity_versions;

-- Every index the two tables had (000001, 000006), and the state index. The
-- partial indexes on entities spell their WHERE deleted = 0, as every
-- statement on live entities does: SQLite uses a partial index only for a
-- statement whose WHERE contains the index's term as written.
CREATE INDEX idx_entities_model
    ON entities (tenant_id, model_name, model_version)
    WHERE deleted = 0;

CREATE INDEX idx_entities_model_id ON entities (tenant_id, model_name, model_version, entity_id);

CREATE INDEX idx_entity_versions_submit_time
    ON entity_versions (tenant_id, entity_id, submit_time);

CREATE INDEX idx_entity_versions_model
    ON entity_versions (tenant_id, model_name, model_version);

-- Count by state reads this index alone. Its WHERE is spelled deleted = 0,
-- the spelling the count statement uses (countByStateSQL): SQLite treats the
-- column as known from an equality in the index's WHERE, so the index covers
-- the statement; with NOT deleted it would read every row to check it.
CREATE INDEX idx_entities_state
    ON entities (tenant_id, model_name, model_version, state)
    WHERE deleted = 0;

-- Readable views for CLI inspection of JSONB columns.
CREATE VIEW entities_readable AS
SELECT tenant_id, entity_id, model_name, model_version, version, deleted,
       state, transition, change_type, change_user, change_user_kind,
       change_executor_id, change_executor_kind, transaction_id,
       created_at, updated_at, json(data) AS data
FROM entities;

CREATE VIEW entity_versions_readable AS
SELECT tenant_id, entity_id, model_name, model_version, version, change_type,
       state, transition, transaction_id, user_id, change_user_kind,
       change_executor_id, change_executor_kind, created_at, submit_time,
       json(data) AS data
FROM entity_versions;

COMMIT;
