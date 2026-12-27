//go:build perf

package perf

import (
	"math"
	"strings"
)

// SQL of the bulk generator. It lives in the perf_harness schema, apart from
// the plugin's tables, and is dropped with the dataset.
//
// Determinism: every value is drawn from perf_harness.u(seed, a, b, c), a hash
// of its arguments, so a plan is a pure function of its parameters. The
// "structure seed" fixes the documents and the version history; the tenant id
// fixes the identities (entity and transaction ids). The shape check relies on
// this: it writes one tenant through the plugin's API and generates a twin
// tenant with the same structure seed, so the two must agree row for row.
//
// Row shape: every column below mirrors what the plugin's entity store writes
// (plugins/postgres/entity_store.go, entity_columns.go): the document holds the
// domain data only, and each metadata field is a column. The
// shape check (shape_test.go) is what proves it, against rows the store wrote.
const harnessSchemaSQL = `
CREATE SCHEMA IF NOT EXISTS perf_harness;

CREATE OR REPLACE FUNCTION perf_harness.h(s bigint, a bigint, b bigint, c bigint) RETURNS bigint
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT hashint8extended(c # hashint8extended(b # hashint8extended(a, s), s), s)
$$;

CREATE OR REPLACE FUNCTION perf_harness.u(s bigint, a bigint, b bigint, c bigint) RETURNS float8
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT (perf_harness.h(s, a, b, c) & 9007199254740991)::float8 / 9007199254740992.0
$$;

-- A version-1 (time-based) UUID for an instant in microseconds, as the
-- plugin's and the engine's id generators produce; r supplies clock sequence
-- and node.
CREATE OR REPLACE FUNCTION perf_harness.uuid_v1(ts_us bigint, r bigint) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT lpad(to_hex(t & 4294967295), 8, '0') || '-' ||
         lpad(to_hex((t >> 32) & 65535), 4, '0') || '-' ||
         lpad(to_hex(((t >> 48) & 4095) | 4096), 4, '0') || '-' ||
         lpad(to_hex(((r >> 48) & 16383) | 32768), 4, '0') || '-' ||
         lpad(to_hex(r & 281474976710655), 12, '0')
  FROM (SELECT ts_us * 10 + 122192928000000000 AS t) x
$$;

-- The instant, in microseconds, of a version-1 UUID.
CREATE OR REPLACE FUNCTION perf_harness.uuid_v1_us(id text) RETURNS bigint
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE WHEN id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-1[0-9a-f]{3}-' THEN
    (('x' || substr(id, 16, 3) || substr(id, 10, 4) || substr(id, 1, 8))::bit(60)::bigint - 122192928000000000) / 10
  END
$$;

CREATE OR REPLACE FUNCTION perf_harness.ts(us bigint) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT 'epoch'::timestamptz + us * interval '1 microsecond'
$$;

-- Incompressible text of length len: base64 of SHA-512 digests (64 symbols,
-- so neither pglz nor lz4 finds repeats worth encoding), '+' and '/' mapped to
-- letters so the text needs no JSON escaping.
CREATE OR REPLACE FUNCTION perf_harness.filler(s bigint, a bigint, b bigint, len int) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT left(string_agg(translate(encode(sha512(int8send(perf_harness.h(s, a, b, g))), 'base64'), E'+/\n=', 'yz'), '' ORDER BY g),
              greatest(len, 1))
    FROM generate_series(1, greatest(1, (len + 85) / 86)) g
$$;

-- The domain document (no _meta) of version k of entity i of model m. size is
-- the target size in bytes of its JSON text.
CREATE OR REPLACE FUNCTION perf_harness.domain(s bigint, m int, i bigint, k int, size int, prefix text) RETURNS jsonb
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  WITH p AS (SELECT 1 + floor(perf_harness.u(s, m, i, 27 + k * 1000) * 5)::int AS nl)
  SELECT jsonb_build_object(
    'ref', prefix || '-' || lpad(i::text, 9, '0'),
    'customer', jsonb_build_object(
       'id', 'C-' || lpad(floor(perf_harness.u(s, m, i, 11) * 5000)::int::text, 6, '0'),
       'name', perf_harness.filler(s, m * 1000003 + i, 12, 24),
       'tier', (ARRAY['gold','silver','bronze','basic'])[1 + floor(perf_harness.u(s, m, i, 13 + k * 1000) * 4)::int],
       'address', jsonb_build_object(
          'line1', perf_harness.filler(s, m * 1000003 + i, 14, 32),
          'city', 'city-' || floor(perf_harness.u(s, m, i, 15) * 300)::int,
          'country', (ARRAY['DE','FR','GB','US','PL','NL','ES','IT'])[1 + floor(perf_harness.u(s, m, i, 16) * 8)::int])),
    'amount', round((perf_harness.u(s, m, i, 17 + k * 1000) * 10000)::numeric, 2),
    'priority', 1 + floor(perf_harness.u(s, m, i, 18 + k * 1000) * 5)::int,
    'region', 'r-' || lpad(floor(perf_harness.u(s, m, i, 19 + k * 1000) * 20)::int::text, 2, '0'),
    'category', 'cat-' || floor(perf_harness.u(s, m, i, 20) * 10)::int,
    'active', perf_harness.u(s, m, i, 21 + k * 1000) < 0.8,
    'dueDate', to_char(date '2025-01-01' + floor(perf_harness.u(s, m, i, 28 + k * 1000) * 730)::int, 'YYYY-MM-DD'),
    'tags', jsonb_build_array('t' || floor(perf_harness.u(s, m, i, 22) * 50)::int,
                              't' || floor(perf_harness.u(s, m, i, 23 + k * 1000) * 50)::int),
    'lines', (SELECT jsonb_agg(jsonb_build_object(
                 'sku', 'SKU-' || lpad(floor(perf_harness.u(s, m * 100 + g, i, 24 + k * 1000) * 100000)::int::text, 6, '0'),
                 'qty', 1 + floor(perf_harness.u(s, m * 100 + g, i, 25 + k * 1000) * 20)::int,
                 'price', round((perf_harness.u(s, m * 100 + g, i, 26 + k * 1000) * 500)::numeric, 2),
                 'desc', perf_harness.filler(s, m * 100 + g, i * 1000 + k, 64)) ORDER BY g)
                FROM generate_series(1, p.nl) g),
    'notes', perf_harness.filler(s, m * 1000003 + i, 100000 + k, size - 1095 - 150 * p.nl))
  FROM p
$$;

-- The workflow state drawn for version k (Zipf over states via thresholds).
CREATE OR REPLACE FUNCTION perf_harness.z(s bigint, m int, i bigint, k int, states text[], thr float8[]) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT states[width_bucket(perf_harness.u(s, m, i, 100 + k), thr)]
$$;

-- The version history of entities [i_from, i_to) of one model of one tenant:
-- one row per version, with the operation (S save, D delete), the metadata
-- values and the commit-stamp times in microseconds. A delete is either the
-- entity's last version or, for a recreated entity, followed by saves.
CREATE OR REPLACE FUNCTION perf_harness.plan(
    s bigint, tenant text, m int, model text, states text[], thr float8[],
    mean float8, del float8, rec float8, i_from bigint, i_to bigint, t0_us bigint, t1_us bigint)
RETURNS TABLE (tenant_id text, entity_id text, model_name text, i bigint, k int, n int, op text,
               state text, transition text, change_type text, change_user text, executor_id text,
               tx_id text, stamp_us bigint, wall_us bigint, created_us bigint, data_k int, size int)
LANGUAGE sql STABLE PARALLEL SAFE AS $$
  WITH e AS (
    SELECT g AS i,
           least(1 + floor(-ln(1 - perf_harness.u(s, m, g, 1)) * (mean - 1))::int, greatest(1, (mean * 5)::int)) AS n0,
           perf_harness.u(s, m, g, 2) < del AS has_del,
           perf_harness.u(s, m, g, 3) < rec AS recreated,
           perf_harness.u(s, m, g, 4) AS uc,
           perf_harness.u(s, m, g, 5) AS ud,
           perf_harness.h(hashtext(tenant), m, g, 6) AS idr,
           2048 + floor(8192 * perf_harness.u(s, m, g, 30) ^ 2)::int AS size
      FROM generate_series(i_from, i_to - 1) g
  ), e2 AS (
    SELECT e.*, CASE WHEN NOT has_del THEN n0 WHEN recreated THEN greatest(n0, 3) ELSE greatest(n0, 2) END AS n
      FROM e
  ), e3 AS (
    SELECT e2.*,
           CASE WHEN NOT has_del THEN 0 WHEN recreated THEN 2 + floor(ud * (n - 2))::int ELSE n END AS d,
           t0_us + floor((t1_us - t0_us) * 0.85 * uc)::bigint AS c_us
      FROM e2
  ), v AS (
    SELECT e3.*, k,
           perf_harness.z(s, m, e3.i, k, states, thr) AS zk,
           perf_harness.z(s, m, e3.i, k - 1, states, thr) AS zk1,
           perf_harness.z(s, m, e3.i, k - 2, states, thr) AS zk2,
           e3.c_us + floor((t1_us - e3.c_us) * ((k - 1) + 0.5 * perf_harness.u(s, m, e3.i, 200 + k)) / e3.n)::bigint AS st,
           e3.c_us + floor((t1_us - e3.c_us) * (0.5 * perf_harness.u(s, m, e3.i, 201)) / e3.n)::bigint AS cr,
           200 + floor(perf_harness.u(s, m, e3.i, 600 + k) * 10000)::bigint AS d2,
           500 + floor(perf_harness.u(s, m, e3.i, 700 + k) * 30000)::bigint AS d1
      FROM e3 CROSS JOIN LATERAL generate_series(1, e3.n) k
  ), w AS (
    SELECT v.*,
           CASE WHEN k = d THEN zk1 ELSE zk END AS st_name,
           CASE WHEN k = 1 THEN NULL WHEN k - 1 = d THEN zk2 ELSE zk1 END AS prev
      FROM v
  )
  SELECT tenant,
         perf_harness.uuid_v1(cr - 2000 - floor(perf_harness.u(s, m, i, 9) * 5000)::bigint, idr),
         model, i, k, n,
         CASE WHEN k = d THEN 'D' ELSE 'S' END,
         st_name,
         CASE WHEN k = 1 THEN 'loopback' WHEN k = d THEN '' WHEN st_name = prev THEN 'loopback' ELSE 'to_' || st_name END,
         CASE WHEN k = 1 THEN 'CREATED' WHEN k = d THEN 'DELETED' ELSE 'UPDATED' END,
         'user-' || lpad(floor(perf_harness.u(s, m, i, 400 + k) * 500)::int::text, 3, '0'),
         'client-' || floor(perf_harness.u(s, m, i, 500 + k) * 5)::int,
         perf_harness.uuid_v1(st - d2 - d1, perf_harness.h(hashtext(tenant), m, i, 800 + k)),
         st, st - d2, cr,
         CASE WHEN k = d THEN k - 1 ELSE k END,
         size
    FROM w
$$;

CREATE UNLOGGED TABLE IF NOT EXISTS perf_harness.plan_rows (
    tenant_id text, entity_id text, model_name text, i bigint, k int, n int, op text,
    state text, transition text, change_type text, change_user text, executor_id text,
    tx_id text, stamp_us bigint, wall_us bigint, created_us bigint, data_k int, size int,
    struct_seed bigint, model_idx int, prefix text);

CREATE TABLE IF NOT EXISTS perf_harness.dataset (
    id int PRIMARY KEY CHECK (id = 1),
    params jsonb NOT NULL,
    complete boolean NOT NULL DEFAULT false,
    info jsonb);
`

// planInsertSQL materialises the plan of one (tenant, model, entity range)
// into perf_harness.plan_rows. $1 structure seed, $2 tenant, $3 model index,
// $4 model name, $5 states, $6 thresholds, $7 mean versions, $8 delete rate,
// $9 recreate rate, $10 i_from, $11 i_to, $12 t0 µs, $13 t1 µs, $14 prefix.
const planInsertSQL = `INSERT INTO perf_harness.plan_rows
  SELECT p.*, $1::bigint, $3::int, $14::text
    FROM perf_harness.plan($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) p`

// domainExpr is the stored document of a plan row: the domain document of its
// data version, with no metadata (that is in columns).
const domainExpr = `perf_harness.domain(p.struct_seed, p.model_idx, p.i, p.data_k, p.size, p.prefix)`

// docExpr is the document a plan row stores in entity_versions: a deletion has
// no data, so its version row holds NULL (the entities row keeps the last
// document).
const docExpr = `CASE WHEN p.op = 'D' THEN NULL ELSE ` + domainExpr + ` END`

// metaColNames and metaColExprs are the metadata columns (migration 000019)
// of a plan row and the expressions that fill them, in the same order. The
// attribution kinds are constants of the plan.
const metaColNames = `state, transition, change_type, change_user, change_user_kind,
                         change_executor_id, change_executor_kind`
const metaColExprs = `p.state, p.transition, p.change_type, p.change_user, 'user', p.executor_id, 'service'`

// insertEntitiesSQL inserts the current-state row of every entity whose last
// version's stamp falls in [$1, $2), in stamp order: a row is rewritten on
// every update, so the table's physical order follows the last update.
const insertEntitiesSQL = `INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, doc, creation_date, last_modified,
                      ` + metaColNames + `, transaction_id)
  SELECT p.tenant_id, p.entity_id, p.model_name, '1', p.k, p.op = 'D', ` + domainExpr + `,
         perf_harness.ts(p.created_us), perf_harness.ts(p.stamp_us),
         ` + metaColExprs + `, p.tx_id
    FROM perf_harness.plan_rows p
   WHERE p.k = p.n AND p.stamp_us >= $1 AND p.stamp_us < $2 AND p.tenant_id = ANY($3::text[])
   ORDER BY p.stamp_us`

// insertVersionsSQL inserts every version row whose stamp falls in [$1, $2),
// in stamp order, as commits would append them. valid_time and
// transaction_time are the commit stamp; wall_clock_time the physical
// insertion time a little before it; creation_date the entity's first stamp.
const insertVersionsSQL = `INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, valid_time, transaction_time, wall_clock_time, transaction_id, creation_date, doc,
                              ` + metaColNames + `)
  SELECT p.tenant_id, p.entity_id, p.model_name, '1', p.k,
         perf_harness.ts(p.stamp_us), perf_harness.ts(p.stamp_us), perf_harness.ts(p.wall_us),
         p.tx_id, perf_harness.ts(p.created_us), ` + docExpr + `,
         ` + metaColExprs + `
    FROM perf_harness.plan_rows p
   WHERE p.stamp_us >= $1 AND p.stamp_us < $2 AND p.tenant_id = ANY($3::text[])
   ORDER BY p.stamp_us`

// insertPeriodsSQL fills entity_periods from the loaded versions, as migration
// 000029 fills it from a stored history: a row per version that is not a
// deletion and has been replaced, in the order of the period's end, which is
// the order commits write them in. The table's indexes exist, as they do when
// commits write it. $1 the tenants.
const insertPeriodsSQL = `INSERT INTO entity_periods (entity_id, tenant_id, version, model_name, model_version, state, model_key, period)
  SELECT p.entity_id, p.tenant_id, p.version, p.model_name, p.model_version, p.state,
         cyoda_model_key(p.tenant_id, p.model_name, p.model_version),
         tstzrange(p.valid_time, n.valid_time, '[)')
    FROM entity_versions p
    JOIN entity_versions n
      ON n.entity_id = p.entity_id AND n.tenant_id = p.tenant_id AND n.version = p.version + 1
   WHERE p.change_type <> 'DELETED' AND p.tenant_id = ANY($1::text[])
   ORDER BY n.valid_time`

// claimColumns are the unique_claims columns loadClaims writes.
var claimColumns = []string{"tenant_id", "model_name", "model_version", "key_id", "signature", "entity_id"}

// bulkColumns are the plugin tables the bulk generator writes and the columns
// it writes in each, read off its INSERT statements.
func bulkColumns() map[string][]string {
	return map[string][]string{
		"entities":        insertColumnList(insertEntitiesSQL),
		"entity_versions": insertColumnList(insertVersionsSQL),
		"entity_periods":  insertColumnList(insertPeriodsSQL),
		"unique_claims":   claimColumns,
	}
}

// insertColumnList returns the column names of an INSERT statement's column
// list: its first parenthesised list.
func insertColumnList(stmt string) []string {
	i := strings.Index(stmt, "(")
	j := strings.Index(stmt, ")")
	if i < 0 || j < i {
		return nil
	}
	var out []string
	for _, c := range strings.Split(stmt[i+1:j], ",") {
		if c = strings.TrimSpace(c); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// Disk model of a dataset, calibrated on generated datasets (README.md). Per
// stored document: its JSON text plus TOAST chunk overhead. Per version row:
// heap tuple, TOAST pointer and the entity_versions indexes. Per replaced
// version, with the period table: its row there and the two indexes. Per
// entity: the entities heap tuple and its indexes, plus a claim row.
const (
	docOverheadFactor = 1.06
	perVersionBytes   = 620
	perPeriodBytes    = 415
	perEntityBytes    = 950
	estimateSafety    = 1.15
	walHeadroomBytes  = int64(1536) << 20 // max_wal_size plus a margin
	meanDocBytes      = 2048 + 8192.0/3   // size = 2048 + 8192*u^2
)

// expectedVersions is the plan's mean versions per entity for a mean m:
// 1 + E[floor(X)] with X exponential of mean m-1, capped, plus the deletes'
// minimum lengths (small).
func expectedVersions(c Config) float64 {
	if c.VersionsMean <= 1 {
		return 1 + c.DeleteRate
	}
	lambda := 1 / (c.VersionsMean - 1)
	efloor := 1 / math.Expm1(lambda)
	return 1 + efloor + c.DeleteRate*0.5
}

// estimateDatasetBytes estimates the dataset's on-disk size (tables, TOAST and
// indexes; not WAL).
func estimateDatasetBytes(c Config, entitiesPerModel int) int64 {
	v := expectedVersions(c)
	perEntity := (v+1)*meanDocBytes*docOverheadFactor + v*perVersionBytes + perEntityBytes
	if c.EntityPeriods {
		perEntity += (v - 1) * perPeriodBytes
	}
	total := float64(entitiesPerModel*len(c.Models)) * perEntity * estimateSafety
	return int64(total)
}
