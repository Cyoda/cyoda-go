-- idx_entities_model (tenant_id, model_name, model_version) WHERE NOT deleted
-- serves no statement entities_state_idx does not: that index has the same
-- leading columns and the same predicate. It is one more index that leads
-- with tenant_id, through which a point statement of a tenant ANALYZE has
-- not sampled can be planned (see 000024_entity_versions_point_keys.up.sql),
-- and one more index every write of an entity maintains.
--
-- Lock profile: the drop takes ACCESS EXCLUSIVE on entities for a moment,
-- with nothing built, in a file of its own.

DROP INDEX idx_entities_model;
