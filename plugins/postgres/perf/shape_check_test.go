//go:build perf

package perf

import (
	"context"
	"strings"
	"testing"
)

// TestShapeCheckDetectsWrongBulkRows proves the bulk generator's gate: the
// shape check passes on the generator's twin of an API-written sample, and
// fails on each deliberately wrong bulk row. Each corruption runs in a
// transaction that is rolled back, so they do not stack.
//
// Run by hand: go test -tags perf -run '^TestShapeCheck' -count=1 -timeout 0 -v .
func TestShapeCheckDetectsWrongBulkRows(t *testing.T) {
	requireExplicitCount(t)
	ctx := context.Background()
	c, _, sdb := sampleDB(t, envStr("CYODA_PERF_CONTAINER", "cyoda-perf-shapecheck"), 60)

	res, err := compareShape(ctx, sdb.conn, apiSampleTenant, genSampleTenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Mismatches) != 0 {
		t.Fatalf("shape check fails on the untouched twin:\n%s", strings.Join(res.Mismatches, "\n"))
	}
	if res.VersionPairs == 0 || res.EntityPairs == 0 {
		t.Fatalf("shape check compared nothing: %+v", res)
	}
	t.Logf("untouched twin: %d version rows and %d current rows equal on %d profile keys each",
		res.VersionPairs, res.EntityPairs, res.ProfileKeys)

	// Each corruption targets one bulk row (or one claim) of the twin and
	// names the profile key the check must report.
	one := `(SELECT entity_id FROM entities WHERE tenant_id = 'gen-sample' AND model_name = 'order' AND NOT deleted
	          AND version >= 3 ORDER BY entity_id LIMIT 1)`
	cases := []struct {
		name, sql, want string
		ddl             bool // a schema change: it touches no row
	}{
		{"wrong change_type",
			`UPDATE entity_versions SET change_type = 'CREATED'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "meta_values", false},
		{"wrong state",
			`UPDATE entity_versions SET state = state || 'x'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "meta_values", false},
		{"version document keeps the deleted tombstone's data",
			`UPDATE entity_versions SET doc = '{}'::jsonb
			  WHERE tenant_id = 'gen-sample' AND change_type = 'DELETED'`, "doc_null_iff_deleted", false},
		{"entities transaction_id differs from the last version's",
			`UPDATE entities SET transaction_id = '00000000-0000-1000-8000-000000000000'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "tx_is_last_version_tx", false},
		{"valid_time differs from transaction_time",
			`UPDATE entity_versions SET valid_time = valid_time - interval '1 second'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "valid_eq_tx_time", false},
		{"creation_date is not the first stamp",
			`UPDATE entity_versions SET creation_date = transaction_time
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "creation_eq_first_stamp", false},
		{"wall clock after the stamp",
			`UPDATE entity_versions SET wall_clock_time = transaction_time + interval '1 millisecond'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "wall_before_stamp", false},
		{"stamps out of version order",
			`UPDATE entity_versions SET transaction_time = transaction_time - interval '400 days',
			        valid_time = valid_time - interval '400 days'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "stamp_after_prev", false},
		{"version number gap",
			`UPDATE entities SET version = version + 1 WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + `;
			 UPDATE entity_versions SET version = version + 1
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = (
			    SELECT max(version) FROM entity_versions WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + `)`, "missing", false},
		{"domain field type changed",
			`UPDATE entity_versions SET doc = jsonb_set(doc, '{amount}', to_jsonb((doc->>'amount')))
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "domain_md5", false},
		{"current row not the latest version",
			`UPDATE entities SET doc = jsonb_set(doc, '{priority}', '0')
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "doc_eq_last_version_doc", false},
		{"last_modified not the last stamp",
			`UPDATE entities SET last_modified = creation_date
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "last_modified_eq_last_stamp", false},
		{"deleted flag disagrees with the change type",
			`UPDATE entities SET deleted = true WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "deleted", false},
		{"transaction id not a v1 uuid",
			`UPDATE entity_versions SET transaction_id = 'tx-1'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "tx_uuid_v1", false},
		{"unique claim missing",
			`DELETE FROM unique_claims WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "claim", false},
		// The largest document: a small one stays under the TOAST threshold
		// and is not compressed however repetitive it is.
		{"compressed document",
			`UPDATE entity_versions SET doc = jsonb_set(doc, '{notes}', to_jsonb(repeat('a', length(doc->>'notes'))))
			  WHERE tenant_id = 'gen-sample' AND (entity_id, version) = (
			    SELECT entity_id, version FROM entity_versions WHERE tenant_id = 'gen-sample' AND doc IS NOT NULL
			     ORDER BY octet_length(doc::text) DESC, entity_id LIMIT 1)`, "doc_compressed", false},
		{"period row missing",
			`DELETE FROM entity_periods WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 1`, "periods:", false},
		{"period ends a microsecond late",
			`UPDATE entity_periods SET period = tstzrange(lower(period), upper(period) + interval '1 microsecond', '[)')
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 1`, "periods:", false},
		{"period row with another state",
			`UPDATE entity_periods SET state = state || 'x'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 1`, "periods:", false},
		// A column the plugin fills that the bulk rows leave to its default
		// or NULL: no profile key names it.
		{"entities column the bulk rows do not write",
			`ALTER TABLE entities ADD COLUMN perf_probe text`, "entities.perf_probe", true},
		{"entity_versions column the bulk rows do not write",
			`ALTER TABLE entity_versions ADD COLUMN perf_probe text NOT NULL DEFAULT ''`, "entity_versions.perf_probe", true},
		{"unique_claims column the bulk rows do not write",
			`ALTER TABLE unique_claims ADD COLUMN perf_probe text`, "unique_claims.perf_probe", true},
		// A tenant table the plugin's writes fill that the generator does not.
		{"tenant table the API sample has rows in and the bulk tenant has none",
			`INSERT INTO kv_store (tenant_id, namespace, key, value) VALUES ('api-sample', 'perf', 'probe', '\x00')`, "kv_store", false},
	}
	for _, tc := range cases {
		if strings.HasPrefix(tc.want, "periods:") && !c.EntityPeriods {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			tx, err := sdb.conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			tag, err := tx.Exec(ctx, tc.sql)
			if err != nil {
				t.Fatalf("corrupt: %v", err)
			}
			if tag.RowsAffected() == 0 && !tc.ddl {
				t.Fatalf("corruption touched no row")
			}
			res, err := compareShape(ctx, tx, apiSampleTenant, genSampleTenant)
			if err != nil {
				t.Fatal(err)
			}
			got := res.Mismatches
			if len(got) == 0 {
				t.Fatalf("shape check passed a wrong bulk row (%s)", tc.name)
			}
			if !strings.Contains(strings.Join(got, "\n"), tc.want) {
				t.Fatalf("shape check did not name %q:\n%s", tc.want, strings.Join(got, "\n"))
			}
			t.Logf("caught: %s", got[0])
		})
	}
}

// sampleDB starts a harness container named name (removed when the test ends
// unless CYODA_PERF_KEEP=1) and prepares the shape check's scratch database in
// it: perModel entities per model written through the plugin's API as
// apiSampleTenant, and their bulk twin as genSampleTenant.
func sampleDB(t *testing.T, name string, perModel int) (Config, *pgContainer, *shapeDB) {
	t.Helper()
	ctx := context.Background()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = name
	pc, err := ensureContainer(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Keep {
		t.Cleanup(func() {
			if err := pc.drop(context.Background()); err != nil {
				t.Errorf("drop container: %v", err)
			}
		})
	}
	sdb, err := prepareShapeDB(ctx, pc, c, perModel, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sdb.close)
	return c, pc, sdb
}
