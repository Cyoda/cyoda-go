-- Restores the tenant-first keys of sm_audit_events.

DROP INDEX idx_sm_events_transaction;
CREATE INDEX idx_sm_events_tenant_tx
    ON sm_audit_events (tenant_id, transaction_id);
DROP INDEX idx_sm_events_tx;
CREATE INDEX idx_sm_events_tx
    ON sm_audit_events (tenant_id, entity_id, transaction_id);
ALTER TABLE sm_audit_events
    DROP CONSTRAINT sm_audit_events_pkey,
    ADD CONSTRAINT sm_audit_events_pkey PRIMARY KEY (tenant_id, entity_id, event_id);
