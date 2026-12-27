-- The point keys of sm_audit_events lead with entity_id or transaction_id, for
-- the reason 000024_entity_versions_point_keys.up.sql gives for
-- entity_versions. The reads bind entity_id; the commit stamp binds
-- transaction_id. The primary key and idx_sm_events_tx lead with entity_id;
-- idx_sm_events_tenant_tx (tenant_id, transaction_id) is replaced by
-- idx_sm_events_transaction (transaction_id, tenant_id).
--
-- Lock profile. This file runs as one implicit transaction and locks
-- sm_audit_events alone: the primary-key rebuild and the index drops take
-- ACCESS EXCLUSIVE on it until the file commits, so its readers and writers,
-- every committing transaction among them (the commit stamp), wait for the
-- rebuild of its indexes. CREATE INDEX CONCURRENTLY cannot run here: see the
-- grandfather entry for this file in migration_index_guard_test.go.

ALTER TABLE sm_audit_events
    DROP CONSTRAINT sm_audit_events_pkey,
    ADD CONSTRAINT sm_audit_events_pkey PRIMARY KEY (entity_id, tenant_id, event_id);
DROP INDEX idx_sm_events_tx;
CREATE INDEX idx_sm_events_tx
    ON sm_audit_events (entity_id, tenant_id, transaction_id);
DROP INDEX idx_sm_events_tenant_tx;
CREATE INDEX idx_sm_events_transaction
    ON sm_audit_events (transaction_id, tenant_id);
