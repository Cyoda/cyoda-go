-- A read of a model at an instant takes an entity's current row when its last
-- change (updated_at) is not after the instant, and finds the entities changed
-- since then through idx_entities_model_changed. That holds only for a history
-- in which every entity has versions 1 to entities.version, each dated later
-- than the one before and of the entity's model, created_at is version 1's
-- submit_time, updated_at the current version's, and deleted says whether that
-- version is a deletion. A database that holds any other history is refused:
-- the trigger aborts the statement that reports it, inside the transaction,
-- which stays open, with nothing committed, on the migration's connection.
-- SQLite discards it when that connection closes, which the store does when a
-- migration fails. golang-migrate has already recorded version 18 as dirty.
--
-- idx_entities_state gains the last update time, so that it alone answers a count, or a
-- count by state, of the entities unchanged since an instant.
--
-- idx_entities_model_id gains the three columns that say whether an entity
-- exists, now or at an instant.
--
-- idx_entity_versions_model goes: no statement selects the versions of a model.
BEGIN;

CREATE TEMP TABLE history_check (broken INTEGER NOT NULL);
CREATE TEMP TRIGGER history_check_refuses BEFORE INSERT ON history_check WHEN NEW.broken > 0
BEGIN
    SELECT RAISE(ABORT, 'entities hold history from before v0.9.0: this database cannot answer a read at an instant and must be created anew');
END;

-- In a history whose dates increase with the version, the earliest date is
-- version 1's and the latest the current version's.
INSERT INTO history_check (broken)
SELECT count(*)
FROM entities e
LEFT JOIN (
    SELECT tenant_id, entity_id,
           count(*) AS versions, min(version) AS first_version, max(version) AS last_version,
           max(submit_time <= previous) AS unordered,
           min(submit_time) AS created, max(submit_time) AS modified,
           max(CASE WHEN next IS NULL THEN change_type = 'DELETED' END) AS deletion
    FROM (SELECT tenant_id, entity_id, version, submit_time, change_type,
                 lag(submit_time) OVER w AS previous, lead(version) OVER w AS next
          FROM entity_versions
          WINDOW w AS (PARTITION BY tenant_id, entity_id ORDER BY version))
    GROUP BY tenant_id, entity_id
) h ON h.tenant_id = e.tenant_id AND h.entity_id = e.entity_id
WHERE h.versions IS NULL
   OR h.first_version <> 1
   OR h.last_version <> h.versions
   OR h.last_version <> e.version
   OR h.unordered
   OR h.created <> e.created_at
   OR h.modified <> e.updated_at
   OR e.deleted <> h.deletion;

INSERT INTO history_check (broken)
SELECT count(*)
FROM entity_versions v
LEFT JOIN entities e ON e.tenant_id = v.tenant_id AND e.entity_id = v.entity_id
WHERE e.model_name IS NOT v.model_name OR e.model_version IS NOT v.model_version;

DROP TABLE history_check;

-- This index and idx_entities_model_id hold deleted entities too. Both hold the
-- columns that tell them apart as expressions, which only the statements that
-- spell them so can use. By the bare columns SQLite would prefer them to the
-- indexes on live entities, also for a condition or sort on the last update or
-- creation time, and pass over every deleted entity.
CREATE INDEX idx_entities_model_changed
    ON entities (tenant_id, model_name, model_version, updated_at + 0, created_at + 0, entity_id);

-- The WHERE is spelled deleted = 0, as every statement on live entities spells
-- it. The date is an expression here too, or a condition on the state and the
-- last update time would search by it and lose the entity-id order. It is
-- spelled unlike the one in idx_entities_model_changed, which the read of the
-- unchanged entities would otherwise take.
DROP INDEX idx_entities_state;
CREATE INDEX idx_entities_state
    ON entities (tenant_id, model_name, model_version, state, 0 + updated_at)
    WHERE deleted = 0;

-- The walk of a page passes over deleted entities, and at an instant over those
-- that did not exist then, without reading their rows.
DROP INDEX idx_entities_model_id;
CREATE INDEX idx_entities_model_id
    ON entities (tenant_id, model_name, model_version, entity_id, deleted + 0, updated_at + 0, created_at + 0);

-- Created again as it was, to be the newest: between indexes it rates alike
-- SQLite takes the newest, and in a database without ANALYZE it rates this one
-- and idx_entities_model_id alike for a condition no index serves.
DROP INDEX idx_entities_model;
CREATE INDEX idx_entities_model
    ON entities (tenant_id, model_name, model_version)
    WHERE deleted = 0;

DROP INDEX idx_entity_versions_model;

COMMIT;
