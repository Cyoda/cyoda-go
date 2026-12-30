BEGIN;
CREATE INDEX idx_entity_versions_model
    ON entity_versions (tenant_id, model_name, model_version, entity_id, submit_time, version);
DROP INDEX idx_entities_state;
CREATE INDEX idx_entities_state
    ON entities (tenant_id, model_name, model_version, state)
    WHERE deleted = 0;
DROP INDEX idx_entities_model_id;
CREATE INDEX idx_entities_model_id ON entities (tenant_id, model_name, model_version, entity_id);
DROP INDEX idx_entities_model_changed;
COMMIT;
