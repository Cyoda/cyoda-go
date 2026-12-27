-- A read at an instant takes an entity's current row when its last change is
-- not after the instant, and finds the entities changed since then through
-- idx_entities_model_modified. That holds only for a history in which every
-- entity has versions 1 to entities.version, each dated later than the one
-- before, creation_date is version 1's valid_time and last_modified the current
-- version's. A database that holds any other history is refused and left
-- unchanged.
--
-- idx_entities_model_entity_id, which a page of a model walks in id order, is
-- rebuilt with the model before the tenant. A page binds all three columns, so
-- their order does not matter to it.
--
-- Neither index leads with tenant_id. PostgreSQL's check of the foreign key
-- from entity_versions, whose SQL cannot be changed, binds the tenant and the
-- entity id. For a tenant ANALYZE has not sampled it can be planned through an
-- index that leads with tenant_id, and then every saved version reads all of
-- that tenant's entities (see 000024_entity_versions_point_keys.up.sql).
--
-- Lock profile: the check reads entities and entity_versions under ACCESS SHARE,
-- which blocks no writer. The two index builds take SHARE on entities: writers
-- of entities wait until the file commits, readers do not wait for the builds.
-- The old index is dropped and the new one renamed after both builds. Those two
-- statements change the catalog only, but take ACCESS EXCLUSIVE on entities:
-- they wait for every open transaction that has read entities, and new readers
-- queue behind them. A transaction that has read entities and then writes it
-- can deadlock with this file. The upgrade therefore runs with all nodes
-- stopped. The table entity_periods requires that in any case: a node of an
-- older version would write no rows to it.

DO $$
DECLARE
  broken bigint;
BEGIN
  -- In a history whose dates increase with the version, the earliest date is
  -- version 1's and the latest is the current version's.
  SELECT count(*) INTO broken
    FROM entities e
    LEFT JOIN (
      SELECT tenant_id, entity_id,
             count(*) AS versions, min(version) AS first_version, max(version) AS last_version,
             bool_or(valid_time <= previous) AS unordered,
             min(valid_time) AS created, max(valid_time) AS modified
        FROM (SELECT tenant_id, entity_id, version, valid_time,
                     lag(valid_time) OVER (PARTITION BY entity_id, tenant_id ORDER BY version) AS previous
                FROM entity_versions) v
       GROUP BY tenant_id, entity_id
    ) h ON h.tenant_id = e.tenant_id AND h.entity_id = e.entity_id
   WHERE h.versions IS NULL
      OR h.first_version <> 1
      OR h.last_version <> h.versions
      OR h.last_version <> e.version
      OR h.unordered
      OR h.created <> e.creation_date
      OR h.modified <> e.last_modified;
  IF broken > 0 THEN
    RAISE EXCEPTION '% entities hold history from before v0.9.0: this database cannot answer a read at an instant and must be created anew', broken;
  END IF;
END $$;

CREATE INDEX idx_entities_model_modified
    ON entities (model_name, model_version, tenant_id, last_modified, creation_date);

CREATE INDEX idx_entities_model_entity_id_rebuild
    ON entities (model_name, model_version, tenant_id, entity_id COLLATE "C");

DROP INDEX idx_entities_model_entity_id;

ALTER INDEX idx_entities_model_entity_id_rebuild RENAME TO idx_entities_model_entity_id;
