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
// Run by hand: go test -tags perf -run '^TestShapeCheck' -timeout 0 -v .
func TestShapeCheckDetectsWrongBulkRows(t *testing.T) {
	ctx := context.Background()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = envStr("CYODA_PERF_CONTAINER", "cyoda-perf-shapecheck")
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
	sdb, err := prepareShapeDB(ctx, pc, c, 60, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sdb.close)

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
	}{
		{"missing _meta key",
			`UPDATE entity_versions SET doc = jsonb_set(doc, '{_meta}', (doc->'_meta') - 'change_user_kind')
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "meta_keys"},
		{"wrong change_type",
			`UPDATE entity_versions SET doc = jsonb_set(doc, '{_meta,change_type}', '"CREATED"')
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "meta_values"},
		{"_meta number stored as string",
			`UPDATE entity_versions SET doc = jsonb_set(doc, '{_meta,version}', '"2"')
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "meta_types"},
		{"transaction_id column differs from the document",
			`UPDATE entity_versions SET transaction_id = '00000000-0000-1000-8000-000000000000'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "meta_tx_is_column"},
		{"valid_time differs from transaction_time",
			`UPDATE entity_versions SET valid_time = valid_time - interval '1 second'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "valid_eq_tx_time"},
		{"creation_date is not the first stamp",
			`UPDATE entity_versions SET creation_date = transaction_time
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "creation_eq_first_stamp"},
		{"wall clock after the stamp",
			`UPDATE entity_versions SET wall_clock_time = transaction_time + interval '1 millisecond'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "wall_before_stamp"},
		{"stamps out of version order",
			`UPDATE entity_versions SET transaction_time = transaction_time - interval '400 days',
			        valid_time = valid_time - interval '400 days'
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "stamp_after_prev"},
		{"version number gap",
			`UPDATE entities SET version = version + 1 WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + `;
			 UPDATE entity_versions SET version = version + 1, doc = jsonb_set(doc, '{_meta,version}', to_jsonb(version + 1))
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = (
			    SELECT max(version) FROM entity_versions WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + `)`, "missing"},
		{"domain field type changed",
			`UPDATE entity_versions SET doc = jsonb_set(doc, '{amount}', to_jsonb((doc->>'amount')))
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "domain_md5"},
		{"current row not the latest version",
			`UPDATE entities SET doc = jsonb_set(doc, '{priority}', '0')
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "doc_eq_last_version_doc"},
		{"last_modified not the last stamp",
			`UPDATE entities SET last_modified = creation_date
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "last_modified_eq_last_stamp"},
		{"deleted flag disagrees with the document",
			`UPDATE entities SET deleted = true WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "deleted"},
		{"transaction id not a v1 uuid",
			`UPDATE entity_versions SET transaction_id = 'tx-1', doc = jsonb_set(doc, '{_meta,transaction_id}', '"tx-1"')
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "tx_uuid_v1"},
		{"unique claim missing",
			`DELETE FROM unique_claims WHERE tenant_id = 'gen-sample' AND entity_id = ` + one, "claim"},
		{"compressed document",
			`UPDATE entity_versions SET doc = jsonb_set(doc, '{notes}', to_jsonb(repeat('a', length(doc->>'notes'))))
			  WHERE tenant_id = 'gen-sample' AND entity_id = ` + one + ` AND version = 2`, "doc_compressed"},
	}
	for _, tc := range cases {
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
			if tag.RowsAffected() == 0 {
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
