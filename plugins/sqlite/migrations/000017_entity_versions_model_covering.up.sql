-- idx_entity_versions_model gains entity_id, submit_time and version, so it
-- alone answers "the latest version of each entity of a model at an instant"
-- (latestVersions in entity_columns.go): it finds the model's versions, in
-- entity order, and reads no version row. On the three model columns only, and
-- without planner statistics, SQLite preferred an index in entity order and
-- read every version row of the tenant.
--
-- Explicit BEGIN/COMMIT: the index must not be left dropped (see migrate.go's
-- NoTxWrap doc).
BEGIN;
DROP INDEX idx_entity_versions_model;
CREATE INDEX idx_entity_versions_model
    ON entity_versions (tenant_id, model_name, model_version, entity_id, submit_time, version);
COMMIT;
