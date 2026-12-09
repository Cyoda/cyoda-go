-- Entity metadata moves out of the document into columns.
--
-- Until now every entities and entity_versions document held the entity's
-- metadata under a top-level "_meta" key, merged into the domain data. That
-- replaced any "_meta" field of the entity's own data, and every statement that
-- filtered, counted or grouped on metadata had to read the document. After this
-- migration the document holds the domain data only, and each metadata field is
-- a column: state, transition, change_type, change_user, change_user_kind,
-- change_executor_id, change_executor_kind on both tables, and transaction_id on
-- entities (entity_versions already had it).
--
-- A deleted row is change_type = 'DELETED': on entities the deleted column marks
-- it, on entity_versions the block's "deleted" key. A deleted version's document
-- is NULL: a deletion has no data, and no reader returns a deleted version's
-- data.
--
-- The whole file runs as one transaction, so a database is either converted or
-- unchanged.

-- A document without a "_meta" object cannot be converted: version 18's reader
-- refuses such a row, and converting it would invent its metadata.
DO $$
DECLARE
  bad_entities bigint;
  bad_versions bigint;
BEGIN
  SELECT count(*) INTO bad_entities FROM entities
   WHERE jsonb_typeof(doc) IS DISTINCT FROM 'object'
      OR jsonb_typeof(doc->'_meta') IS DISTINCT FROM 'object';
  SELECT count(*) INTO bad_versions FROM entity_versions
   WHERE jsonb_typeof(doc) IS DISTINCT FROM 'object'
      OR jsonb_typeof(doc->'_meta') IS DISTINCT FROM 'object';
  IF bad_entities > 0 OR bad_versions > 0 THEN
    RAISE EXCEPTION 'cannot convert entity metadata: % entities row(s) and % entity_versions row(s) hold a document without a _meta block',
      bad_entities, bad_versions;
  END IF;
END $$;

-- Nullable first, filled below, then NOT NULL. No defaults: every writer names
-- every column, so a write that leaves one out fails instead of storing ''.
ALTER TABLE entities
  ADD COLUMN state                TEXT,
  ADD COLUMN transition           TEXT,
  ADD COLUMN change_type          TEXT,
  ADD COLUMN change_user          TEXT,
  ADD COLUMN change_user_kind     TEXT,
  ADD COLUMN change_executor_id   TEXT,
  ADD COLUMN change_executor_kind TEXT,
  ADD COLUMN transaction_id       TEXT;

ALTER TABLE entity_versions
  ADD COLUMN state                TEXT,
  ADD COLUMN transition           TEXT,
  ADD COLUMN change_type          TEXT,
  ADD COLUMN change_user          TEXT,
  ADD COLUMN change_user_kind     TEXT,
  ADD COLUMN change_executor_id   TEXT,
  ADD COLUMN change_executor_kind TEXT,
  ALTER COLUMN doc DROP NOT NULL;

-- The old state index reads the "_meta" block; drop it before the rewrite so
-- the UPDATE does not maintain it for every row.
DROP INDEX IF EXISTS entities_state_idx;

-- A key the block left out becomes '': version 18 omitted the attribution
-- kind and executor when they were empty. A deleted row records no
-- transition, as a delete writes it now; a v0.9.x delete kept the previous
-- version's.
--
-- Every reference to doc reads the document again, a large one from its TOAST
-- table. Each row's document is read twice, however many columns its block
-- fills: once for the "_meta" block (m) and once for the domain data without
-- it (d). The columns read m, a small value computed once per row; OFFSET 0
-- keeps the planner from folding m back into a doc->'_meta' per column. Every
-- expression reads the row as it was before this UPDATE.
UPDATE entities SET
  (state, transition, change_type, change_user, change_user_kind,
   change_executor_id, change_executor_kind, transaction_id, doc) =
  (SELECT COALESCE(c.m->>'state', ''),
          CASE WHEN deleted
               THEN ''
               ELSE COALESCE(c.m->>'transition', '') END,
          CASE WHEN deleted
               THEN 'DELETED'
               ELSE COALESCE(c.m->>'change_type', '') END,
          COALESCE(c.m->>'change_user', ''),
          COALESCE(c.m->>'change_user_kind', ''),
          COALESCE(c.m->>'change_executor_id', ''),
          COALESCE(c.m->>'change_executor_kind', ''),
          COALESCE(c.m->>'transaction_id', ''),
          c.d
     FROM (SELECT doc->'_meta' AS m, doc - '_meta' AS d OFFSET 0) c);

UPDATE entity_versions SET
  (state, transition, change_type, change_user, change_user_kind,
   change_executor_id, change_executor_kind, doc) =
  (SELECT COALESCE(c.m->>'state', ''),
          CASE WHEN COALESCE((c.m->>'deleted')::boolean, false)
               THEN ''
               ELSE COALESCE(c.m->>'transition', '') END,
          CASE WHEN COALESCE((c.m->>'deleted')::boolean, false)
               THEN 'DELETED'
               ELSE COALESCE(c.m->>'change_type', '') END,
          COALESCE(c.m->>'change_user', ''),
          COALESCE(c.m->>'change_user_kind', ''),
          COALESCE(c.m->>'change_executor_id', ''),
          COALESCE(c.m->>'change_executor_kind', ''),
          CASE WHEN COALESCE((c.m->>'deleted')::boolean, false)
               THEN NULL
               ELSE c.d END
     FROM (SELECT doc->'_meta' AS m, doc - '_meta' AS d OFFSET 0) c);

ALTER TABLE entities
  ALTER COLUMN state                SET NOT NULL,
  ALTER COLUMN transition           SET NOT NULL,
  ALTER COLUMN change_type          SET NOT NULL,
  ALTER COLUMN change_user          SET NOT NULL,
  ALTER COLUMN change_user_kind     SET NOT NULL,
  ALTER COLUMN change_executor_id   SET NOT NULL,
  ALTER COLUMN change_executor_kind SET NOT NULL,
  ALTER COLUMN transaction_id       SET NOT NULL;

ALTER TABLE entity_versions
  ALTER COLUMN state                SET NOT NULL,
  ALTER COLUMN transition           SET NOT NULL,
  ALTER COLUMN change_type          SET NOT NULL,
  ALTER COLUMN change_user          SET NOT NULL,
  ALTER COLUMN change_user_kind     SET NOT NULL,
  ALTER COLUMN change_executor_id   SET NOT NULL,
  ALTER COLUMN change_executor_kind SET NOT NULL;

-- The state index is on the column (the old one is dropped above).
--
-- Not CONCURRENTLY: golang-migrate holds one session-level advisory lock for a
-- migrator's whole Up() run, and CONCURRENTLY's build waits for every other
-- backend's in-flight statement, including a second node's migrator blocked on
-- that lock — the deadlock TestRunMigrateWithDSN_ConcurrentWithNodeBoot
-- reproduces (see 000013). The file also holds many statements under one
-- implicit transaction, in which CONCURRENTLY cannot run. The ALTER TABLEs
-- above already hold ACCESS EXCLUSIVE on entities until the file commits,
-- across the rewrite of every row, so the build adds no new lock period.
CREATE INDEX entities_state_idx
    ON entities (tenant_id, model_name, model_version, state)
    WHERE NOT deleted;

-- The rewrite changed every row: refresh the planner's statistics now rather
-- than wait for autovacuum.
ANALYZE entities;
ANALYZE entity_versions;
