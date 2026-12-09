-- The tables whose rows hold a document become rowid tables: models (the
-- model descriptor and its schema), kv_store (workflows and key records),
-- messages (message payloads), sm_audit_events (event documents, which carry
-- the reasons compute nodes give) and search_jobs (the client's condition).
--
-- A WITHOUT ROWID table is an index b-tree. A record larger than about a
-- quarter of a page (1002 bytes with 4096-byte pages) spills to overflow
-- pages, the interior cells hold whole records, and every key comparison of a
-- seek or a range scan reads the compared record's overflow pages. A rowid
-- table keeps a record of up to 4061 bytes in its leaf, its primary key is a
-- unique index of the key columns alone, and a seek compares short keys.
--
-- search_job_results, submit_times, scheduled_task_marks and scheduler_owners
-- stay WITHOUT ROWID: their rows are a few short keys and integers, the case
-- WITHOUT ROWID is made for.
--
-- Each table is rebuilt (create the new table, copy, drop the old one,
-- rename, recreate its indexes) with the same columns, the same primary key,
-- every index it had (000001, 000008) and STRICT. The BLOB columns come after
-- every other column, the one expected to be largest last: a reader of a
-- column stored after a large BLOB walks the BLOB's overflow pages to reach
-- it. Only search_jobs had a column after a BLOB; its condition and
-- search_opts move to the end. Every statement names its columns, so the
-- order changes no statement. No table has a foreign key to these tables,
-- and none has a trigger or a view.
--
-- Explicit BEGIN/COMMIT: the rebuild is several statements and must not be
-- left half done (see migrate.go's NoTxWrap doc).
BEGIN;

CREATE TABLE models_v16 (
    tenant_id     TEXT NOT NULL,
    model_name    TEXT NOT NULL,
    model_version TEXT NOT NULL,
    doc           BLOB NOT NULL,
    PRIMARY KEY (tenant_id, model_name, model_version)
) STRICT;

INSERT INTO models_v16 (tenant_id, model_name, model_version, doc)
SELECT tenant_id, model_name, model_version, doc FROM models;

DROP TABLE models;
ALTER TABLE models_v16 RENAME TO models;

CREATE TABLE kv_store_v16 (
    tenant_id TEXT NOT NULL,
    namespace TEXT NOT NULL,
    key       TEXT NOT NULL,
    value     BLOB NOT NULL,
    PRIMARY KEY (tenant_id, namespace, key)
) STRICT;

INSERT INTO kv_store_v16 (tenant_id, namespace, key, value)
SELECT tenant_id, namespace, key, value FROM kv_store;

DROP TABLE kv_store;
ALTER TABLE kv_store_v16 RENAME TO kv_store;

CREATE TABLE messages_v16 (
    tenant_id  TEXT NOT NULL,
    message_id TEXT NOT NULL,
    header     BLOB NOT NULL,
    metadata   BLOB NOT NULL,
    payload    BLOB NOT NULL,
    PRIMARY KEY (tenant_id, message_id)
) STRICT;

INSERT INTO messages_v16 (tenant_id, message_id, header, metadata, payload)
SELECT tenant_id, message_id, header, metadata, payload FROM messages;

DROP TABLE messages;
ALTER TABLE messages_v16 RENAME TO messages;

CREATE TABLE sm_audit_events_v16 (
    tenant_id      TEXT    NOT NULL,
    entity_id      TEXT    NOT NULL,
    event_id       TEXT    NOT NULL,
    transaction_id TEXT,
    timestamp      INTEGER NOT NULL,
    doc            BLOB    NOT NULL,
    PRIMARY KEY (tenant_id, entity_id, event_id)
) STRICT;

INSERT INTO sm_audit_events_v16 (tenant_id, entity_id, event_id, transaction_id, timestamp, doc)
SELECT tenant_id, entity_id, event_id, transaction_id, timestamp, doc FROM sm_audit_events;

DROP TABLE sm_audit_events;
ALTER TABLE sm_audit_events_v16 RENAME TO sm_audit_events;

CREATE INDEX idx_sm_events_tx
    ON sm_audit_events (tenant_id, entity_id, transaction_id);

CREATE INDEX idx_sm_events_tenant_tx
    ON sm_audit_events (tenant_id, transaction_id);

-- The client's condition, of any size, is the last column; the small
-- search options come before it.
CREATE TABLE search_jobs_v16 (
    tenant_id      TEXT    NOT NULL,
    job_id         TEXT    NOT NULL,
    status         TEXT    NOT NULL DEFAULT 'RUNNING',
    model_name     TEXT    NOT NULL,
    model_version  TEXT    NOT NULL,
    point_in_time  INTEGER NOT NULL,
    result_count   INTEGER NOT NULL DEFAULT 0,
    error          TEXT    NOT NULL DEFAULT '',
    create_time    INTEGER NOT NULL,
    finish_time    INTEGER,
    calc_time_ms   INTEGER NOT NULL DEFAULT 0,
    heartbeat_time INTEGER,
    epoch          INTEGER NOT NULL DEFAULT 1,
    released       INTEGER NOT NULL DEFAULT 0,
    stale_claims   INTEGER NOT NULL DEFAULT 0,
    search_opts    BLOB,
    condition      BLOB,
    PRIMARY KEY (tenant_id, job_id)
) STRICT;

INSERT INTO search_jobs_v16
    (tenant_id, job_id, status, model_name, model_version, point_in_time,
     result_count, error, create_time, finish_time, calc_time_ms,
     heartbeat_time, epoch, released, stale_claims, search_opts, condition)
SELECT tenant_id, job_id, status, model_name, model_version, point_in_time,
       result_count, error, create_time, finish_time, calc_time_ms,
       heartbeat_time, epoch, released, stale_claims, search_opts, condition
FROM search_jobs;

DROP TABLE search_jobs;
ALTER TABLE search_jobs_v16 RENAME TO search_jobs;

COMMIT;
