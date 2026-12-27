-- Point lookups of entity versions and audit events lead with their own
-- selective column, and indexes no statement uses are dropped.
--
-- Why. Every tenant shares these tables. PostgreSQL estimates a tenant from
-- the most-common-values list of tenant_id. When every tenant ANALYZE sampled
-- is in that list, a tenant that is not in it (a new one, or one that has
-- grown since the last ANALYZE) is estimated at one row. Every index that
-- leads with tenant_id then looks equally cheap for that tenant, and
-- PostgreSQL can pick one that reads all of the tenant's rows to find one. An
-- index that leads with entity_id or transaction_id is estimated from that
-- column, which does not depend on the tenant, so it wins.
--
-- What changes, and why each one:
--
-- entity_versions. Every statement on this table binds entity_id or
-- transaction_id (a version read, the version history, the point-in-time
-- probe, the commit stamp). The primary key and idx_ev_bitemporal now lead
-- with entity_id, and idx_ev_transaction with transaction_id; each keeps
-- tenant_id second, so the tenant still bounds the lookup. idx_ev_model
-- (tenant_id, model_name, model_version) is dropped: no statement filters
-- this table by model, and it was the index PostgreSQL chose for the
-- unsampled tenant, reading every version of the tenant.
--
-- sm_audit_events. Its reads bind entity_id, and the commit stamp binds
-- transaction_id. The primary key and idx_sm_events_tx now lead with
-- entity_id. idx_sm_events_tenant_tx (tenant_id, transaction_id) is replaced
-- by idx_sm_events_transaction (transaction_id, tenant_id).
--
-- search_jobs. idx_search_jobs_tenant (tenant_id) is dropped: every statement
-- binds the job id with the tenant, which the primary key (tenant_id, id)
-- serves, and the scans that do not (expiry, reclaim) do not bind a tenant.
-- With it gone the primary key is the only index that leads with tenant_id,
-- so it is the one chosen.
--
-- entities. idx_entities_model (tenant_id, model_name, model_version)
-- WHERE NOT deleted is dropped: entities_state_idx has the same leading
-- columns and the same predicate, so it serves every statement the dropped
-- index could, and the dropped index was one more tenant-first index for a
-- point statement to be planned through.
--
-- entities, unique_claims and scheduled_tasks are not re-keyed. Each also has
-- indexes that must lead with tenant_id because they serve a tenant's
-- listings, searches and scheduler scans (idx_entities_model_entity_id,
-- entities_state_idx, unique_claims_uq, scheduled_tasks_query_idx,
-- scheduled_tasks_waiting_due_idx, ...), as do the data-field indexes an
-- operator creates on entities. Re-keying the point index of such a table
-- does not help: measured, PostgreSQL still picks a listing index for the
-- unsampled tenant, because the listing index estimates that tenant at one
-- row whatever the point index leads with. The point statements on those
-- tables state the tenant as an uncorrelated subquery instead, which the
-- planner estimates without tenant_id's most-common-values list (see the
-- package documentation of the PostgreSQL plugin, Tenant predicates and
-- indexes).
--
-- Lock profile. The whole file runs as one implicit transaction. Rebuilding a
-- primary key and dropping an index take ACCESS EXCLUSIVE on their table and
-- hold it until the file commits. Readers and writers of entity_versions and
-- sm_audit_events wait for the build of their rebuilt indexes. The drops on
-- entities and search_jobs come last, so readers and writers of those tables
-- wait only for a moment (a drop, with nothing built, then the commit).
-- CREATE INDEX CONCURRENTLY cannot run here: see the grandfather entry for
-- this file in migration_index_guard_test.go.

ALTER TABLE entity_versions
    DROP CONSTRAINT entity_versions_pkey,
    ADD CONSTRAINT entity_versions_pkey PRIMARY KEY (entity_id, tenant_id, version);
DROP INDEX idx_ev_bitemporal;
CREATE INDEX idx_ev_bitemporal
    ON entity_versions (entity_id, tenant_id, valid_time DESC, transaction_time DESC);
DROP INDEX idx_ev_transaction;
CREATE INDEX idx_ev_transaction
    ON entity_versions (transaction_id, tenant_id, entity_id, version);
DROP INDEX idx_ev_model;

ALTER TABLE sm_audit_events
    DROP CONSTRAINT sm_audit_events_pkey,
    ADD CONSTRAINT sm_audit_events_pkey PRIMARY KEY (entity_id, tenant_id, event_id);
DROP INDEX idx_sm_events_tx;
CREATE INDEX idx_sm_events_tx
    ON sm_audit_events (entity_id, tenant_id, transaction_id);
DROP INDEX idx_sm_events_tenant_tx;
CREATE INDEX idx_sm_events_transaction
    ON sm_audit_events (transaction_id, tenant_id);

DROP INDEX idx_search_jobs_tenant;
DROP INDEX idx_entities_model;
