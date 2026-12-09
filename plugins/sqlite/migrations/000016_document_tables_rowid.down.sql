-- Restores the version-15 layout: the five tables are WITHOUT ROWID again,
-- rebuilt as the up migration rebuilds them, with their version-15 columns,
-- primary keys and indexes.
BEGIN;

CREATE TABLE models_v15 (
    tenant_id     TEXT NOT NULL,
    model_name    TEXT NOT NULL,
    model_version TEXT NOT NULL,
    doc           BLOB NOT NULL,
    PRIMARY KEY (tenant_id, model_name, model_version)
) STRICT, WITHOUT ROWID;

INSERT INTO models_v15 (tenant_id, model_name, model_version, doc)
SELECT tenant_id, model_name, model_version, doc FROM models;

DROP TABLE models;
ALTER TABLE models_v15 RENAME TO models;

CREATE TABLE kv_store_v15 (
    tenant_id TEXT NOT NULL,
    namespace TEXT NOT NULL,
    key       TEXT NOT NULL,
    value     BLOB NOT NULL,
    PRIMARY KEY (tenant_id, namespace, key)
) STRICT, WITHOUT ROWID;

INSERT INTO kv_store_v15 (tenant_id, namespace, key, value)
SELECT tenant_id, namespace, key, value FROM kv_store;

DROP TABLE kv_store;
ALTER TABLE kv_store_v15 RENAME TO kv_store;

CREATE TABLE messages_v15 (
    tenant_id  TEXT NOT NULL,
    message_id TEXT NOT NULL,
    header     BLOB NOT NULL,
    metadata   BLOB NOT NULL,
    payload    BLOB NOT NULL,
    PRIMARY KEY (tenant_id, message_id)
) STRICT, WITHOUT ROWID;

INSERT INTO messages_v15 (tenant_id, message_id, header, metadata, payload)
SELECT tenant_id, message_id, header, metadata, payload FROM messages;

DROP TABLE messages;
ALTER TABLE messages_v15 RENAME TO messages;

CREATE TABLE sm_audit_events_v15 (
    tenant_id      TEXT    NOT NULL,
    entity_id      TEXT    NOT NULL,
    event_id       TEXT    NOT NULL,
    transaction_id TEXT,
    timestamp      INTEGER NOT NULL,
    doc            BLOB    NOT NULL,
    PRIMARY KEY (tenant_id, entity_id, event_id)
) STRICT, WITHOUT ROWID;

INSERT INTO sm_audit_events_v15 (tenant_id, entity_id, event_id, transaction_id, timestamp, doc)
SELECT tenant_id, entity_id, event_id, transaction_id, timestamp, doc FROM sm_audit_events;

DROP TABLE sm_audit_events;
ALTER TABLE sm_audit_events_v15 RENAME TO sm_audit_events;

CREATE INDEX idx_sm_events_tx
    ON sm_audit_events (tenant_id, entity_id, transaction_id);

CREATE INDEX idx_sm_events_tenant_tx
    ON sm_audit_events (tenant_id, transaction_id);

CREATE TABLE search_jobs_v15 (
    tenant_id      TEXT    NOT NULL,
    job_id         TEXT    NOT NULL,
    status         TEXT    NOT NULL DEFAULT 'RUNNING',
    model_name     TEXT    NOT NULL,
    model_version  TEXT    NOT NULL,
    condition      BLOB,
    point_in_time  INTEGER NOT NULL,
    search_opts    BLOB,
    result_count   INTEGER NOT NULL DEFAULT 0,
    error          TEXT    NOT NULL DEFAULT '',
    create_time    INTEGER NOT NULL,
    finish_time    INTEGER,
    calc_time_ms   INTEGER NOT NULL DEFAULT 0,
    heartbeat_time INTEGER,
    epoch          INTEGER NOT NULL DEFAULT 1,
    released       INTEGER NOT NULL DEFAULT 0,
    stale_claims   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, job_id)
) STRICT, WITHOUT ROWID;

INSERT INTO search_jobs_v15
    (tenant_id, job_id, status, model_name, model_version, condition,
     point_in_time, search_opts, result_count, error, create_time, finish_time,
     calc_time_ms, heartbeat_time, epoch, released, stale_claims)
SELECT tenant_id, job_id, status, model_name, model_version, condition,
       point_in_time, search_opts, result_count, error, create_time, finish_time,
       calc_time_ms, heartbeat_time, epoch, released, stale_claims
FROM search_jobs;

DROP TABLE search_jobs;
ALTER TABLE search_jobs_v15 RENAME TO search_jobs;

COMMIT;
