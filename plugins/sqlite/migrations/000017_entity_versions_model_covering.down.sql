BEGIN;
DROP INDEX idx_entity_versions_model;
CREATE INDEX idx_entity_versions_model
    ON entity_versions (tenant_id, model_name, model_version);
COMMIT;
