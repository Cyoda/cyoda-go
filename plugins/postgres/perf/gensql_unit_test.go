//go:build perf

package perf

import (
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

// metaColumns are the metadata columns of migration 000019.
var entityMetaColumns = []string{"state", "transition", "change_type", "change_user", "change_user_kind",
	"change_executor_id", "change_executor_kind", "transaction_id"}

var versionMetaColumns = []string{"state", "transition", "change_type", "change_user", "change_user_kind",
	"change_executor_id", "change_executor_kind", "transaction_id"}

func insertColumns(t *testing.T, stmt string) string {
	t.Helper()
	i := strings.Index(stmt, "(")
	j := strings.Index(stmt, ")")
	if i < 0 || j < i {
		t.Fatalf("no column list in %q", stmt)
	}
	return stmt[i : j+1]
}

func TestGenSQL_WritesMetaColumns(t *testing.T) {
	for name, tc := range map[string]struct {
		stmt string
		cols []string
	}{
		"entities":        {insertEntitiesSQL, entityMetaColumns},
		"entity_versions": {insertVersionsSQL, versionMetaColumns},
	} {
		list := insertColumns(t, tc.stmt)
		for _, c := range tc.cols {
			if !regexp.MustCompile(`\b` + c + `\b`).MatchString(list) {
				t.Errorf("%s insert does not name metadata column %s: %s", name, c, list)
			}
		}
	}
	if strings.Contains(docExpr, "_meta") {
		t.Errorf("doc expression still writes _meta: %s", docExpr)
	}
	if strings.Contains(harnessSchemaSQL, "_meta") && strings.Contains(harnessSchemaSQL, "FUNCTION perf_harness.meta(") {
		t.Errorf("generator still defines the _meta block builder")
	}
}

func TestLiterals_EmptyStringIsNotNull(t *testing.T) {
	m := pgtype.NewMap()
	out, err := literals(m, []uint32{pgtype.TextOID}, []string{"text"}, []any{""})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0] != "''::text" {
		t.Fatalf("empty string rendered as %v, want ''::text", out)
	}
	out, err = literals(m, []uint32{pgtype.TextOID}, []string{"text"}, []any{nil})
	if err != nil {
		t.Fatal(err)
	}
	if out[0] != "NULL::text" {
		t.Fatalf("nil rendered as %v, want NULL::text", out)
	}
}

func TestShapeProfile_NoWallBound(t *testing.T) {
	if !strings.Contains(versionProfilesSQL, "'wall_before_stamp'") {
		t.Errorf("version profile lacks wall_before_stamp")
	}
	if strings.Contains(versionProfilesSQL, "wall_within") ||
		regexp.MustCompile(`transaction_time\s*-\s*wall_clock_time`).MatchString(versionProfilesSQL) {
		t.Errorf("version profile bounds the gap between transaction_time and wall_clock_time")
	}
}
