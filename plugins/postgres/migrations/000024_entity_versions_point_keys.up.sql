-- The point keys of entity_versions lead with entity_id or transaction_id,
-- and idx_ev_model, which no statement uses, is dropped.
--
-- Why. Every tenant shares this table. PostgreSQL estimates a tenant from the
-- most-common-values list of tenant_id. When every tenant ANALYZE sampled is
-- in that list, a tenant that is not in it (a new one, or one that has grown
-- since the last ANALYZE) is estimated at one row. Every index that leads with
-- tenant_id then looks equally cheap for that tenant, and PostgreSQL can pick
-- one that reads all of the tenant's rows to find one. An index that leads
-- with entity_id or transaction_id is estimated from that column, which does
-- not depend on the tenant, so it wins.
--
-- Every statement on this table binds entity_id or transaction_id (a version
-- read, the version history, the point-in-time probe, the commit stamp). The
-- primary key and idx_ev_bitemporal lead with entity_id, idx_ev_transaction
-- with transaction_id; each keeps tenant_id second, so the tenant still
-- bounds the lookup. idx_ev_model (tenant_id, model_name, model_version)
-- serves no statement: no statement filters this table by model.
--
-- Why a new key order here, and the tenant written as a subquery on
-- entities, unique_claims, scheduled_tasks and models (tenant_param.go):
-- this table, like sm_audit_events (000025), keeps no index that must lead
-- with tenant_id, so leading with the selective column removes the tenant's
-- estimate from every plan, including those of statements PostgreSQL writes
-- itself, such as the check of the foreign key from this table to entities
-- when an entities row is deleted; and it needs no form in any statement.
-- Those four tables keep indexes that lead with tenant_id for the tenant's
-- listings, so a key order cannot take the tenant out of their plans.
--
-- Lock profile. This file runs as one implicit transaction and locks
-- entity_versions alone: the primary-key rebuild and the index drops take
-- ACCESS EXCLUSIVE on it until the file commits, so its readers and writers
-- wait for the rebuild of its indexes. CREATE INDEX CONCURRENTLY cannot run
-- here: see the grandfather entry for this file in
-- migration_index_guard_test.go. Each table re-keyed or trimmed for the same
-- reason has a file of its own (000025 to 000027), so the migration never
-- holds one table while it waits for another's lock.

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
