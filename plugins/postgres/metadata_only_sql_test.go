package postgres_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

var docIdentifier = regexp.MustCompile(`(?i)\bdoc\b`)

// TestMetadataOnlyStatements_ReferenceNoDocument pins that a statement which
// answers from metadata names no document column at all, so its plan cannot
// read one: Count and CountByState (current and at an instant), a grouping by
// state with no aggregate (current and at an instant), the transaction-id
// compare, GetVersionMetadata and the point-in-time liveness filter.
func TestMetadataOnlyStatements_ReferenceNoDocument(t *testing.T) {
	cases := map[string]string{
		"Count/current":               postgres.CountCurrentQueryForTest,
		"Count/asAt":                  postgres.CountPITQueryForTest,
		"CountByState/current":        postgres.CountByStateCurrentQueryForTest,
		"CountByState/current+filter": postgres.CountByStateCurrentFilteredQueryForTest,
		"CountByState/asAt":           postgres.CountByStatePITQueryForTest(false),
		"CountByState/asAt+filter":    postgres.CountByStatePITQueryForTest(true),
		"GroupedStats/state/current":  postgres.GroupedStateCountQueryForTest(false),
		"GroupedStats/state/asAt":     postgres.GroupedStateCountQueryForTest(true),
		"compareTxID":                 postgres.CompareTxIDQueryForTest(false),
		"compareTxID/forUpdate":       postgres.CompareTxIDQueryForTest(true),
		"GetVersionMetadata":          postgres.VersionMetadataQueryForTest(),
		"PIT metadata rows":           postgres.PITMetaRowsForTest,
		"PIT liveness filter":         postgres.PITLivenessFilterForTest,
	}
	for name, sql := range cases {
		t.Run(name, func(t *testing.T) {
			if docIdentifier.MatchString(sql) {
				t.Errorf("statement names the document column:\n%s", sql)
			}
		})
	}
}

// TestMetadataOnlyStatements_Guard keeps the check honest: the statements that
// do need the document still name it, so the regexp is not vacuous, and the
// document-carrying base is the one that projects it.
func TestMetadataOnlyStatements_Guard(t *testing.T) {
	for name, sql := range map[string]string{
		"PIT base":                      postgres.PITBaseQueryForTest,
		"GroupedStats/dataPath/asAt":    postgres.GroupedDataPathQueryForTest(true),
		"GroupedStats/dataPath/current": postgres.GroupedDataPathQueryForTest(false),
	} {
		if !docIdentifier.MatchString(sql) {
			t.Errorf("%s: expected the statement to name the document column:\n%s", name, sql)
		}
	}
	if !strings.Contains(postgres.CountPITQueryForTest, "UNION ALL") {
		t.Error("Count asAt must run over the two parts of a read at an instant")
	}
}
