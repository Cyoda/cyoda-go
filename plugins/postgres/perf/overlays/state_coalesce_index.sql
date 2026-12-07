-- Example candidate layout: an index whose expression is the one
-- CountByState groups and filters by, COALESCE(doc->'_meta'->>'state', ''),
-- rather than entities_state_idx's doc->'_meta'->>'state'. Apply with
-- CYODA_PERF_OVERLAYS=overlays/state_coalesce_index.sql; the .down.sql next
-- to it removes it after the layout is measured.
CREATE INDEX IF NOT EXISTS perf_entities_state_coalesce_idx
    ON entities (tenant_id, model_name, model_version, (COALESCE(doc->'_meta'->>'state', '')))
    WHERE NOT deleted;
