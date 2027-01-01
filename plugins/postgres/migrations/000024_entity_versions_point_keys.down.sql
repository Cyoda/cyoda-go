-- Restores the tenant-first keys of entity_versions and idx_ev_model.

CREATE INDEX idx_ev_model ON entity_versions (tenant_id, model_name, model_version);
DROP INDEX idx_ev_transaction;
CREATE INDEX idx_ev_transaction
    ON entity_versions (tenant_id, transaction_id, entity_id, version);
DROP INDEX idx_ev_bitemporal;
CREATE INDEX idx_ev_bitemporal
    ON entity_versions (tenant_id, entity_id, valid_time DESC, transaction_time DESC);
ALTER TABLE entity_versions
    DROP CONSTRAINT entity_versions_pkey,
    ADD CONSTRAINT entity_versions_pkey PRIMARY KEY (tenant_id, entity_id, version);
