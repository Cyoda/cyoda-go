-- idx_search_jobs_tenant (tenant_id) serves no statement: every statement on
-- search_jobs that binds a tenant binds the job id with it, which the primary
-- key (tenant_id, id) serves, and those that bind no tenant (expiry, the scan
-- of running jobs) cannot use it. It was the index PostgreSQL chose for a
-- job of a tenant ANALYZE had not sampled (see
-- 000024_entity_versions_point_keys.up.sql), reading every job of the tenant.
--
-- Lock profile: the drop takes ACCESS EXCLUSIVE on search_jobs for a moment,
-- with nothing built, in a file of its own.

DROP INDEX idx_search_jobs_tenant;
