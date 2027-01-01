-- Reverse of 000019_entity_meta_columns.up.sql: the metadata columns go back
-- into a "_meta" block in each document.
--
-- Refused when any document has a top-level "_meta" key of its own: merging the
-- metadata back would replace that field of the entity's data.
--
-- A deleted version's data is not restored: 000019 does not keep it. Its
-- document comes back as the "_meta" block alone.
DO $$
DECLARE
  user_entities bigint;
  user_versions bigint;
BEGIN
  SELECT count(*) INTO user_entities FROM entities WHERE doc ? '_meta';
  SELECT count(*) INTO user_versions FROM entity_versions WHERE doc ? '_meta';
  IF user_entities > 0 OR user_versions > 0 THEN
    RAISE EXCEPTION 'cannot restore the _meta document layout: % entities row(s) and % entity_versions row(s) hold data with a top-level _meta field',
      user_entities, user_versions;
  END IF;
END $$;

DROP INDEX IF EXISTS entities_state_idx;

-- The block has the keys version 18 wrote; the attribution kind and executor
-- are left out when empty, as version 18 did. jsonb_strip_nulls applies to the
-- block only, never to the domain data.
UPDATE entities SET doc = doc || jsonb_build_object('_meta', jsonb_strip_nulls(jsonb_build_object(
  'id', entity_id, 'tenant_id', tenant_id, 'model_name', model_name, 'model_version', model_version,
  'version', version, 'state', state, 'change_type', change_type, 'change_user', change_user,
  'change_user_kind', NULLIF(change_user_kind, ''),
  'change_executor_id', NULLIF(change_executor_id, ''),
  'change_executor_kind', NULLIF(change_executor_kind, ''),
  'transaction_id', transaction_id, 'transition', transition, 'deleted', deleted)));

UPDATE entity_versions SET doc = COALESCE(doc, '{}'::jsonb) || jsonb_build_object('_meta', jsonb_strip_nulls(jsonb_build_object(
  'id', entity_id, 'tenant_id', tenant_id, 'model_name', model_name, 'model_version', model_version,
  'version', version, 'state', state, 'change_type', change_type, 'change_user', change_user,
  'change_user_kind', NULLIF(change_user_kind, ''),
  'change_executor_id', NULLIF(change_executor_id, ''),
  'change_executor_kind', NULLIF(change_executor_kind, ''),
  'transaction_id', transaction_id, 'transition', transition, 'deleted', change_type = 'DELETED')));

ALTER TABLE entity_versions
  ALTER COLUMN doc SET NOT NULL,
  DROP COLUMN state,
  DROP COLUMN transition,
  DROP COLUMN change_type,
  DROP COLUMN change_user,
  DROP COLUMN change_user_kind,
  DROP COLUMN change_executor_id,
  DROP COLUMN change_executor_kind;

ALTER TABLE entities
  DROP COLUMN state,
  DROP COLUMN transition,
  DROP COLUMN change_type,
  DROP COLUMN change_user,
  DROP COLUMN change_user_kind,
  DROP COLUMN change_executor_id,
  DROP COLUMN change_executor_kind,
  DROP COLUMN transaction_id;

CREATE INDEX entities_state_idx
    ON entities (tenant_id, model_name, model_version, (doc->'_meta'->>'state'))
    WHERE NOT deleted;
