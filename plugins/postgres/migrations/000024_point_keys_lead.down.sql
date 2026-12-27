-- Restores the tenant-first keys and the indexes 000024 dropped.

CREATE INDEX idx_entities_model ON entities (tenant_id, model_name, model_version)
    WHERE NOT deleted;
CREATE INDEX idx_search_jobs_tenant ON search_jobs (tenant_id);

DROP INDEX idx_sm_events_transaction;
CREATE INDEX idx_sm_events_tenant_tx
    ON sm_audit_events (tenant_id, transaction_id);
DROP INDEX idx_sm_events_tx;
CREATE INDEX idx_sm_events_tx
    ON sm_audit_events (tenant_id, entity_id, transaction_id);
ALTER TABLE sm_audit_events
    DROP CONSTRAINT sm_audit_events_pkey,
    ADD CONSTRAINT sm_audit_events_pkey PRIMARY KEY (tenant_id, entity_id, event_id);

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
