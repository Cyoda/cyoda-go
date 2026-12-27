-- The table entity_periods, which exists in one of the two installation modes.
-- The migration connection names the mode in the setting cyoda.entity_periods:
-- 'on' creates the objects below, 'off' creates nothing, and anything else, a
-- missing setting included, is an error, so that no mode is chosen by accident.
-- The table's existence is the only record of the mode.
--
-- One row per version that is not a deletion and has been replaced: its period
-- runs from its valid_time to its successor's, the end excluded. The current
-- version is in entities and has no row. Rows are inserted once and never
-- updated.
--
-- model_key is one integer for the tenant and the model, so that the GiST index
-- compares an integer. Two models can share a key: every statement also
-- compares tenant_id, model_name and model_version. The index needs the
-- extension btree_gist, which is installed before the migrator starts, because
-- a refusal here would leave the schema version dirty. cyoda_model_key casts
-- each length to text: integer || text is only STABLE, and a function that is
-- declared IMMUTABLE is then not inlined.
--
-- The rows of the stored history are written in the order of their period's
-- end, the order in which commits write later ones.
--
-- Lock profile: entity_versions is read under ACCESS SHARE, which blocks no
-- writer. The table and its index are new, so nobody waits for them.

DO $migration$
DECLARE
  mode text := current_setting('cyoda.entity_periods', true);
BEGIN
  IF mode = 'off' THEN
    RETURN;
  ELSIF mode IS DISTINCT FROM 'on' THEN
    RAISE EXCEPTION 'the setting cyoda.entity_periods must be on or off, not "%"', coalesce(mode, '');
  END IF;

  EXECUTE $ddl$
    CREATE FUNCTION cyoda_model_key(tenant text, name text, version text) RETURNS bigint
        LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
        RETURN ('x' || substr(md5(length(tenant)::text || ':' || tenant
                                  || length(name)::text || ':' || name
                                  || length(version)::text || ':' || version), 1, 16))::bit(64)::bigint
  $ddl$;

  EXECUTE $ddl$
    CREATE TABLE entity_periods (
        entity_id     text        NOT NULL,
        tenant_id     text        NOT NULL,
        version       bigint      NOT NULL,
        model_name    text        NOT NULL,
        model_version text        NOT NULL,
        state         text        NOT NULL,
        model_key     bigint      NOT NULL,
        period        tstzrange   NOT NULL CHECK (NOT isempty(period)),
        PRIMARY KEY (entity_id, tenant_id, version)
    )
  $ddl$;

  EXECUTE 'ALTER TABLE entity_periods ENABLE ROW LEVEL SECURITY';
  EXECUTE $ddl$
    CREATE POLICY tenant_isolation_entity_periods ON entity_periods
        USING (tenant_id = current_setting('app.current_tenant', true))
  $ddl$;

  EXECUTE $ddl$
    INSERT INTO entity_periods (entity_id, tenant_id, version, model_name, model_version, state, model_key, period)
    SELECT p.entity_id, p.tenant_id, p.version, p.model_name, p.model_version, p.state,
           cyoda_model_key(p.tenant_id, p.model_name, p.model_version),
           tstzrange(p.valid_time, n.valid_time, '[)')
      FROM entity_versions p
      JOIN entity_versions n
        ON n.entity_id = p.entity_id AND n.tenant_id = p.tenant_id AND n.version = p.version + 1
     WHERE p.change_type <> 'DELETED'
     ORDER BY n.valid_time
  $ddl$;

  EXECUTE 'CREATE INDEX idx_entity_periods_model_period ON entity_periods USING gist (model_key, period)';
  EXECUTE 'ANALYZE entity_periods';
END $migration$;
