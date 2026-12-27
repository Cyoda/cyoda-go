-- The old index is built before anything is dropped: the build takes SHARE on
-- entities, and only the catalog changes after it take ACCESS EXCLUSIVE.
CREATE INDEX idx_entities_model_entity_id_rebuild
    ON entities (tenant_id, model_name, model_version, entity_id COLLATE "C");

DROP INDEX idx_entities_model_entity_id;

ALTER INDEX idx_entities_model_entity_id_rebuild RENAME TO idx_entities_model_entity_id;

DROP INDEX idx_entities_model_modified;
