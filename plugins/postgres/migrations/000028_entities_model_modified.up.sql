-- A read at an instant takes an entity's current row when its last change is
-- not after the instant, and finds the entities changed since then through
-- idx_entities_model_modified. That holds only for a history in which every
-- entity has versions 1 to entities.version, each dated later than the one
-- before, creation_date is version 1's valid_time and last_modified the current
-- version's. A database that holds any other history is refused and left
-- unchanged.
--
-- The index does not lead with tenant_id. PostgreSQL's check of the foreign key
-- from entity_versions, whose SQL cannot be changed, could otherwise be planned
-- through this index for a tenant ANALYZE has not sampled, and read all of that
-- tenant's entities (see 000024_entity_versions_point_keys.up.sql). It can be
-- planned through idx_entities_model_entity_id that way; this index adds no
-- further such path.
--
-- Lock profile: the check reads entities and entity_versions under ACCESS SHARE,
-- which blocks no writer. The index build takes SHARE on entities: writers of
-- entities wait for the build, readers do not.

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
