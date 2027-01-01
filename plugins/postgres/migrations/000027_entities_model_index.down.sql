CREATE INDEX idx_entities_model ON entities (tenant_id, model_name, model_version)
    WHERE NOT deleted;
