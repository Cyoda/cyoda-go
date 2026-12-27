//go:build perf

package perf

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The bulk generator is allowed only behind the shape check. The check runs
// in a scratch database of the dataset's container:
//
//  1. apiSampleTenant is written through the plugin's own API — the entity
//     store and transaction manager, one transaction per version, with saves,
//     deletes and re-creates — from a plan.
//  2. genSampleTenant is generated from the SAME plan structure by the bulk
//     SQL (gensql_test.go), as a dataset's tenants are.
//  3. compareShape pairs the two tenants' rows by (model, ref, version) and
//     compares them column by column and document key by key.
//
// Equal tenant-id lengths keep stored sizes comparable.
const (
	apiSampleTenant = "api-sample"
	genSampleTenant = "gen-sample"
	shapeDBName     = "cyoda_shapecheck"
)

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// shapeDB is the scratch database the check runs in.
type shapeDB struct {
	conn *pgx.Conn
	sess *session
	drop func()
}

func (s *shapeDB) close() {
	if s.sess != nil {
		s.sess.close()
	}
	if s.conn != nil {
		_ = s.conn.Close(context.Background())
	}
	if s.drop != nil {
		s.drop()
	}
}

// prepareShapeDB creates the scratch database, migrates it with the plugin's
// migrations, writes the API sample of perModel entities per model and
// generates its twin. The sample deletes and re-creates at a higher rate than
// a dataset so that every kind of row is present.
func prepareShapeDB(ctx context.Context, pc *pgContainer, c Config, perModel int, log logf) (*shapeDB, error) {
	adminDSN, err := pc.dsn(ctx, "postgres", "postgres")
	if err != nil {
		return nil, err
	}
	admin, err := connect(ctx, adminDSN)
	if err != nil {
		return nil, err
	}
	defer func() { _ = admin.Close(context.Background()) }()
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+shapeDBName+" WITH (FORCE)"); err != nil {
		return nil, err
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+shapeDBName+" OWNER "+ownerRole); err != nil {
		return nil, err
	}
	sdb := &shapeDB{drop: func() {
		dctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		dsn, err := pc.dsn(dctx, "postgres", "postgres")
		if err != nil {
			return
		}
		a, err := connect(dctx, dsn)
		if err != nil {
			return
		}
		defer func() { _ = a.Close(dctx) }()
		_, _ = a.Exec(dctx, "DROP DATABASE IF EXISTS "+shapeDBName+" WITH (FORCE)")
	}}
	ok := false
	defer func() {
		if !ok {
			sdb.close()
		}
	}()

	dsn, err := pc.dsn(ctx, ownerRole, shapeDBName)
	if err != nil {
		return nil, err
	}
	if err := migrateDatabase(ctx, dsn, c.EntityPeriods); err != nil {
		return nil, fmt.Errorf("migrate scratch database: %w", err)
	}
	if sdb.sess, err = openSession(ctx, dsn, 16); err != nil {
		return nil, err
	}
	if sdb.conn, err = connect(ctx, dsn); err != nil {
		return nil, err
	}
	if err := installHarness(ctx, sdb.conn); err != nil {
		return nil, err
	}

	p := paramsFrom(c, time.Now()) // realtime: the bulk twin's history ends at the run's wall clock
	p.Del, p.Rec = 0.1, 0.5
	seed := structSeed(c.Seed, apiSampleTenant)
	for _, tenant := range []string{apiSampleTenant, genSampleTenant} {
		if err := planTenant(ctx, sdb.conn, tenant, seed, c.Models, perModel, p); err != nil {
			return nil, err
		}
		if err := saveModels(ctx, sdb.sess, tenant, c.Models); err != nil {
			return nil, err
		}
	}
	start := time.Now() // realtime: progress report
	if err := writePlanViaAPI(ctx, sdb.sess, sdb.conn, apiSampleTenant, 8); err != nil {
		return nil, fmt.Errorf("write API sample: %w", err)
	}
	log("shape check: API sample written in %s", time.Since(start).Round(time.Millisecond)) // realtime: progress report
	if err := loadFromPlan(ctx, sdb.conn, []string{genSampleTenant}, nil); err != nil {
		return nil, err
	}
	if err := loadClaims(ctx, sdb.conn, genSampleTenant, c.Models); err != nil {
		return nil, err
	}
	if _, err := sdb.conn.Exec(ctx, "ANALYZE"); err != nil {
		return nil, err
	}
	ok = true
	return sdb, nil
}

// v1UUIDPattern is the text form of a version-1 UUID, which both id
// generators the plugin's writes see (the transaction manager's and the
// engine's) produce.
const v1UUIDPattern = `^[0-9a-f]{8}-[0-9a-f]{4}-1[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`

// metaProfileSQL is the part of a row's profile that its stored columns and
// document give: every metadata column that is not an identity
// (transaction_id is checked as a relation), the document's top-level key
// types, a digest of the document, and its stored size and compression. $t
// stands for the table alias prefix ("" or "e."); the document column is
// $t"doc", NULL for a deleted version.
const metaProfileSQL = `
  'meta_values', jsonb_build_object('state', $tstate, 'transition', $ttransition, 'change_type', $tchange_type,
      'change_user', $tchange_user, 'change_user_kind', $tchange_user_kind,
      'change_executor_id', $tchange_executor_id, 'change_executor_kind', $tchange_executor_kind),
  'top_types', (SELECT jsonb_object_agg(k, jsonb_typeof(v)) FROM jsonb_each($tdoc) e(k, v)),
  'domain_md5', md5($tdoc::text),
  'doc_compressed', pg_column_size($tdoc) < 0.9 * octet_length($tdoc::text),
  'doc_bytes', pg_column_size($tdoc)`

func metaProfile(prefix string) string {
	return strings.ReplaceAll(metaProfileSQL, "$t", prefix)
}

// versionProfilesSQL pairs the entity_versions rows of the two tenants by
// (model, ref, version) and returns each side's profile. $1 API tenant, $2
// bulk tenant.
var versionProfilesSQL = `
WITH ev AS (
  SELECT v.*, (SELECT e.doc->>'ref' FROM entities e WHERE e.tenant_id = v.tenant_id AND e.entity_id = v.entity_id) AS ref,
         first_value(v.transaction_time) OVER w AS first_stamp,
         lag(v.transaction_time) OVER w AS prev_stamp,
         row_number() OVER w AS rn,
         count(*) OVER (PARTITION BY v.tenant_id, v.entity_id, v.transaction_id) AS tx_rows
    FROM entity_versions v
   WHERE v.tenant_id IN ($1, $2)
  WINDOW w AS (PARTITION BY v.tenant_id, v.entity_id ORDER BY v.version)
), prof AS (
  SELECT tenant_id, model_name, ref, version, jsonb_build_object(` +
	metaProfile("") + `,
    'model_version', model_version,
    'tx_uuid_v1', transaction_id ~ '` + v1UUIDPattern + `',
    'tx_unique_in_entity', tx_rows = 1,
    'tx_time_near_stamp', abs(extract(epoch FROM transaction_time) * 1000000 - perf_harness.uuid_v1_us(transaction_id)) < 60000000,
    'entity_uuid_v1', entity_id ~ '` + v1UUIDPattern + `',
    'version_is_row_number', version = rn,
    'valid_eq_tx_time', valid_time = transaction_time,
    'creation_eq_first_stamp', creation_date = first_stamp,
    'stamp_after_prev', prev_stamp IS NULL OR transaction_time > prev_stamp,
    'wall_before_stamp', wall_clock_time <= transaction_time,
    'doc_null_iff_deleted', (doc IS NULL) = (change_type = 'DELETED')
  ) AS p
  FROM ev
)
SELECT coalesce(a.model_name, b.model_name) || ' ' || coalesce(a.ref, b.ref) || ' v' || coalesce(a.version, b.version),
       a.p, b.p
  FROM (SELECT * FROM prof WHERE tenant_id = $1) a
  FULL JOIN (SELECT * FROM prof WHERE tenant_id = $2) b USING (model_name, ref, version)
 ORDER BY 1`

// entityProfilesSQL pairs the entities rows of the two tenants by (model,
// ref) and returns each side's profile, including the entity's unique claims.
var entityProfilesSQL = `
WITH prof AS (
  SELECT e.tenant_id, e.model_name, e.doc->>'ref' AS ref, jsonb_build_object(` +
	metaProfile("e.") + `,
    'model_version', e.model_version,
    'version', e.version,
    'deleted', e.deleted,
    'tx_is_last_version_tx', e.transaction_id = lv.transaction_id,
    'deleted_iff_deleted_type', e.deleted = (e.change_type = 'DELETED'),
    'entity_uuid_v1', e.entity_id ~ '` + v1UUIDPattern + `',
    'version_eq_max', e.version = (SELECT max(version) FROM entity_versions x
                                    WHERE x.tenant_id = e.tenant_id AND x.entity_id = e.entity_id),
    'doc_eq_last_version_doc', e.doc = CASE WHEN e.deleted THEN (SELECT x.doc FROM entity_versions x
                                   WHERE x.tenant_id = e.tenant_id AND x.entity_id = e.entity_id AND x.version = e.version - 1) ELSE lv.doc END,
    'creation_eq_first_stamp', e.creation_date = fv.transaction_time,
    'last_modified_eq_last_stamp', e.last_modified = lv.transaction_time,
    'claim', (SELECT jsonb_agg(jsonb_build_object('model', c.model_name || '/' || c.model_version,
                                                  'key_id', c.key_id, 'signature', c.signature) ORDER BY c.key_id)
                FROM unique_claims c WHERE c.tenant_id = e.tenant_id AND c.entity_id = e.entity_id)
  ) AS p
  FROM entities e
  LEFT JOIN entity_versions lv ON lv.tenant_id = e.tenant_id AND lv.entity_id = e.entity_id AND lv.version = e.version
  LEFT JOIN entity_versions fv ON fv.tenant_id = e.tenant_id AND fv.entity_id = e.entity_id AND fv.version = 1
  WHERE e.tenant_id IN ($1, $2)
)
SELECT coalesce(a.model_name, b.model_name) || ' ' || coalesce(a.ref, b.ref) || ' (current row)',
       a.p, b.p
  FROM (SELECT * FROM prof WHERE tenant_id = $1) a
  FULL JOIN (SELECT * FROM prof WHERE tenant_id = $2) b USING (model_name, ref)
 ORDER BY 1`

// coverageSQL reports whether the API sample has every kind of row the bulk
// generator writes: a delete that ends the history, a re-create after a
// delete, a unique claim and a state change.
const coverageSQL = `
SELECT EXISTS (SELECT 1 FROM entities WHERE tenant_id = $1 AND deleted),
       EXISTS (SELECT 1 FROM entity_versions d JOIN entity_versions r
                 ON r.tenant_id = d.tenant_id AND r.entity_id = d.entity_id AND r.version = d.version + 1
                WHERE d.tenant_id = $1 AND d.change_type = 'DELETED'),
       EXISTS (SELECT 1 FROM unique_claims WHERE tenant_id = $1),
       EXISTS (SELECT 1 FROM entity_versions WHERE tenant_id = $1 AND transition LIKE 'to\_%')`

// unfilledTenantTables are the plugin's tenant tables the generator leaves
// as the API sample's writes do not: their row counts are not compared.
//
//   - submit_times: every API commit records its submit time; the bulk rows
//     have none, and a dataset's history ends an hour before generation,
//     beyond the table's retention (README.md, Limits).
//   - consistency_tenant_keys: the API tenant's first commit registers its
//     key; a dataset tenant's first measured commit does.
var unfilledTenantTables = map[string]bool{
	"submit_times":            true,
	"consistency_tenant_keys": true,
}

// unwrittenColumnsSQL lists the writable columns of the tables the bulk
// generator writes. $1 the tables.
const unwrittenColumnsSQL = `
SELECT table_name::text, column_name::text FROM information_schema.columns
 WHERE table_schema = current_schema() AND table_name = ANY($1) AND is_generated = 'NEVER'
 ORDER BY table_name, ordinal_position`

// tenantTablesSQL lists the plugin's tables with a tenant_id column.
const tenantTablesSQL = `
SELECT table_name::text FROM information_schema.columns
 WHERE table_schema = current_schema() AND column_name = 'tenant_id'
 ORDER BY table_name`

// checkCoverage reports a column of a table the bulk generator writes that
// its rows do not (the plugin may fill it; no profile key would see it), and
// a tenant table whose row count differs between the two tenants (the
// plugin's writes fill a table the generator does not).
func checkCoverage(ctx context.Context, q querier, apiTenant, bulkTenant string) ([]string, error) {
	out, err := checkColumns(ctx, q)
	if err != nil {
		return nil, err
	}
	counts, err := checkRowCounts(ctx, q, apiTenant, bulkTenant)
	if err != nil {
		return nil, err
	}
	return append(out, counts...), nil
}

// checkColumns reports a column of a table the bulk generator writes that
// its rows do not.
func checkColumns(ctx context.Context, q querier) ([]string, error) {
	var out []string
	written := bulkColumns()
	var tables []string
	for t := range written {
		tables = append(tables, t)
	}
	rows, err := q.Query(ctx, unwrittenColumnsSQL, tables)
	if err != nil {
		return nil, fmt.Errorf("table columns: %w", err)
	}
	for rows.Next() {
		var t, col string
		if err := rows.Scan(&t, &col); err != nil {
			rows.Close()
			return nil, err
		}
		if !slices.Contains(written[t], col) {
			out = append(out, fmt.Sprintf("columns: %s.%s is not written by the bulk rows", t, col))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// checkRowCounts reports a tenant table whose row count differs between the
// two tenants, unfilledTenantTables aside.
func checkRowCounts(ctx context.Context, q querier, apiTenant, bulkTenant string) ([]string, error) {
	var out []string
	rows, err := q.Query(ctx, tenantTablesSQL)
	if err != nil {
		return nil, fmt.Errorf("tenant tables: %w", err)
	}
	var tenantTables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		tenantTables = append(tenantTables, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, t := range tenantTables {
		if unfilledTenantTables[t] {
			continue
		}
		var a, b int64
		if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE tenant_id = $1), count(*) FILTER (WHERE tenant_id = $2) FROM `+
			pgx.Identifier{t}.Sanitize(), apiTenant, bulkTenant).Scan(&a, &b); err != nil {
			return nil, fmt.Errorf("row count of %s: %w", t, err)
		}
		if a != b {
			out = append(out, fmt.Sprintf("rows: %s has %d rows of the API sample and %d of the bulk tenant", t, a, b))
		}
	}
	return out, nil
}

// hasPeriodTable reports whether the schema is installed with entity_periods.
func hasPeriodTable(ctx context.Context, q querier) (bool, error) {
	var has bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('entity_periods') IS NOT NULL`).Scan(&has); err != nil {
		return false, fmt.Errorf("look for entity_periods: %w", err)
	}
	return has, nil
}

// brokenInstantsSQL counts the entities of the tenants $1 whose current row
// disagrees with their history on when they were created and last changed. A
// read at an instant decides by these two columns which part an entity is in.
const brokenInstantsSQL = `
SELECT count(*)
  FROM entities e
  LEFT JOIN entity_versions f ON f.entity_id = e.entity_id AND f.tenant_id = e.tenant_id AND f.version = 1
  LEFT JOIN entity_versions l ON l.entity_id = e.entity_id AND l.tenant_id = e.tenant_id AND l.version = e.version
 WHERE e.tenant_id = ANY($1::text[])
   AND (e.creation_date IS DISTINCT FROM f.valid_time OR e.last_modified IS DISTINCT FROM l.valid_time)`

// brokenPeriodsSQL counts the rows of entity_periods that the versions of the
// tenants $1 do not give, and the rows they give that are not there. A
// version's successor is the next one by number.
const brokenPeriodsSQL = `
WITH want AS (
  SELECT entity_id, tenant_id, version, model_name, model_version, state,
         cyoda_model_key(tenant_id, model_name, model_version) AS model_key, valid_time, next, true AS lower_inc, false AS upper_inc
    FROM (SELECT v.*, lead(valid_time) OVER (PARTITION BY entity_id, tenant_id ORDER BY version) AS next
            FROM entity_versions v WHERE tenant_id = ANY($1::text[])) v
   WHERE next IS NOT NULL AND change_type <> 'DELETED'
), got AS (
  SELECT entity_id, tenant_id, version, model_name, model_version, state, model_key,
         lower(period), upper(period), lower_inc(period), upper_inc(period)
    FROM entity_periods WHERE tenant_id = ANY($1::text[])
)
SELECT (SELECT count(*) FROM (SELECT * FROM got EXCEPT ALL SELECT * FROM want) d),
       (SELECT count(*) FROM (SELECT * FROM want EXCEPT ALL SELECT * FROM got) d)`

// checkHistory reports what a read at an instant relies on and the rows of
// tenants do not hold: the instants in entities and, where the schema has the
// table, the rows of entity_periods, compared with entity_versions.
func checkHistory(ctx context.Context, q querier, tenants []string) ([]string, error) {
	var out []string
	var broken int64
	if err := q.QueryRow(ctx, brokenInstantsSQL, tenants).Scan(&broken); err != nil {
		return nil, fmt.Errorf("instants of entities: %w", err)
	}
	if broken > 0 {
		out = append(out, fmt.Sprintf("instants: creation_date or last_modified of %d entities is not their versions'", broken))
	}
	periods, err := hasPeriodTable(ctx, q)
	if err != nil || !periods {
		return out, err
	}
	var extra, missing int64
	if err := q.QueryRow(ctx, brokenPeriodsSQL, tenants).Scan(&extra, &missing); err != nil {
		return nil, fmt.Errorf("rows of entity_periods: %w", err)
	}
	if extra+missing > 0 {
		out = append(out, fmt.Sprintf("periods: entity_periods has %d rows the versions do not give and lacks %d", extra, missing))
	}
	return out, nil
}

// requireHistory fails when checkHistory finds a difference in loaded rows.
func requireHistory(ctx context.Context, q querier, tenants []string, log logf) error {
	start := time.Now() // realtime: progress report
	broken, err := checkHistory(ctx, q, tenants)
	if err != nil {
		return err
	}
	if len(broken) > 0 {
		return fmt.Errorf("the loaded rows do not agree with entity_versions:\n%s", strings.Join(broken, "\n"))
	}
	log("  instants and periods agree with the versions (checked in %s)", time.Since(start).Round(time.Second)) // realtime: progress report
	return nil
}

// sizeTolerance is the relative difference allowed between the stored sizes
// of paired documents: their domain parts are equal and their metadata
// values have equal lengths, so only compression noise remains.
const sizeTolerance = 0.02

// shapeResult is the outcome of compareShape.
type shapeResult struct {
	Mismatches   []string `json:"mismatches"`
	VersionPairs int      `json:"versionPairs"` // entity_versions rows compared
	EntityPairs  int      `json:"entityPairs"`  // entities rows compared
	ProfileKeys  int      `json:"profileKeys"`  // keys compared per version row
}

// compareShape compares the bulk tenant's rows with the API tenant's: rows
// present on one side only, and every profile key whose value differs. The
// API tenant is the reference: what the plugin's entity store and transaction
// manager wrote.
func compareShape(ctx context.Context, q querier, apiTenant, bulkTenant string) (shapeResult, error) {
	var res shapeResult
	var out []string
	var hasDelete, hasRecreate, hasClaim, hasTransition bool
	if err := q.QueryRow(ctx, coverageSQL, apiTenant).Scan(&hasDelete, &hasRecreate, &hasClaim, &hasTransition); err != nil {
		return res, fmt.Errorf("shape coverage: %w", err)
	}
	for name, ok := range map[string]bool{"a final delete": hasDelete, "a re-create": hasRecreate,
		"a unique claim": hasClaim, "a state transition": hasTransition} {
		if !ok {
			out = append(out, "coverage: the API sample has no "+name)
		}
	}
	cov, err := checkCoverage(ctx, q, apiTenant, bulkTenant)
	if err != nil {
		return res, err
	}
	out = append(out, cov...)
	history, err := checkHistory(ctx, q, []string{apiTenant, bulkTenant})
	if err != nil {
		return res, err
	}
	out = append(out, history...)
	for qi, query := range []string{versionProfilesSQL, entityProfilesSQL} {
		rows, err := q.Query(ctx, query, apiTenant, bulkTenant)
		if err != nil {
			return res, fmt.Errorf("shape profiles: %w", err)
		}
		for rows.Next() {
			var key string
			var a, b map[string]any
			if err := rows.Scan(&key, &a, &b); err != nil {
				rows.Close()
				return res, err
			}
			if a != nil && b != nil {
				if qi == 0 {
					res.VersionPairs++
					res.ProfileKeys = len(a)
				} else {
					res.EntityPairs++
				}
			}
			out = append(out, diffProfiles(key, a, b)...)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
	}
	res.Mismatches = out
	return res, nil
}

// diffProfiles compares one pair of profiles key by key.
func diffProfiles(key string, api, bulk map[string]any) []string {
	switch {
	case api == nil:
		return []string{key + ": missing in the API sample (bulk row has no counterpart)"}
	case bulk == nil:
		return []string{key + ": missing in the bulk rows"}
	}
	keys := map[string]bool{}
	for k := range api {
		keys[k] = true
	}
	for k := range bulk {
		keys[k] = true
	}
	var out []string
	for k := range keys {
		av, bv := api[k], bulk[k]
		if k == "doc_bytes" {
			x, _ := av.(float64)
			y, _ := bv.(float64)
			if x > 0 && math.Abs(x-y)/x <= sizeTolerance {
				continue
			}
		}
		if !reflect.DeepEqual(av, bv) {
			out = append(out, fmt.Sprintf("%s: %s: API %s, bulk %s", key, k, jsonText(av), jsonText(bv)))
		}
	}
	sort.Strings(out)
	return out
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
