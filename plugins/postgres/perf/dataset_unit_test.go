//go:build perf

package perf

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestDatasetReuseRequiresTheCurrentPlugin: a kept dataset made by another
// generator, or with other parameters, measures another row shape or
// profile, so its reuse is refused with the way out. One migrated to an
// older migration is reused after migrating it; one migrated past the
// plugin's latest is refused.
func TestDatasetReuseRequiresTheCurrentPlugin(t *testing.T) {
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want, err := paramsOf(c)
	if err != nil {
		t.Fatal(err)
	}
	if want.MigrationVersion == 0 || len(want.GeneratorSHA256) != 64 {
		t.Fatalf("params do not identify the plugin: migration %d, generator %q", want.MigrationVersion, want.GeneratorSHA256)
	}
	if migrate, err := checkReuse("c", want, want); err != nil || migrate {
		t.Fatalf("same parameters: migrate %v, err %v", migrate, err)
	}
	older := want
	older.MigrationVersion--
	if migrate, err := checkReuse("c", older, want); err != nil || !migrate {
		t.Errorf("older migration: migrate %v, err %v; want a migration", migrate, err)
	}
	newer := want
	newer.MigrationVersion++
	otherGen := want
	otherGen.GeneratorSHA256 = strings.Repeat("0", 64)
	otherGenOlder := otherGen
	otherGenOlder.MigrationVersion--
	other := want
	other.Seed++
	otherMode := want
	otherMode.EntityPeriods = !want.EntityPeriods
	for name, tc := range map[string]struct {
		stored datasetParams
		want   []string
	}{
		"newer migration":                  {newer, []string{"past the plugin's latest", "CYODA_PERF_ACTION=drop"}},
		"other generator":                  {otherGen, []string{"generator", "CYODA_PERF_ACTION=drop"}},
		"other generator, older migration": {otherGenOlder, []string{"generator", "CYODA_PERF_ACTION=drop"}},
		"other installation mode":          {otherMode, []string{"entityPeriods", "CYODA_PERF_ACTION=drop"}},
		"other parameters":                 {other, []string{"other parameters", "CYODA_PERF_ACTION=drop"}},
	} {
		_, err := checkReuse("c", tc.stored, want)
		if err == nil {
			t.Errorf("%s: reuse not refused", name)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %q does not contain %q", name, err, w)
			}
		}
	}
}

// TestDropAtEnd: a run without CYODA_PERF_KEEP removes the dataset only when
// it created it; a reused dataset is the operator's to drop.
func TestDropAtEnd(t *testing.T) {
	for _, tc := range []struct {
		action  string
		keep    bool
		created bool
		want    bool
	}{
		{"run", false, true, true},
		{"run", false, false, false},
		{"run", true, true, false},
		{"generate", false, true, false},
	} {
		c := Config{Action: tc.action, Keep: tc.keep}
		if got := dropAtEnd(c, tc.created); got != tc.want {
			t.Errorf("action %s keep %v created %v: drop %v, want %v", tc.action, tc.keep, tc.created, got, tc.want)
		}
	}
}

// TestKeptDatasetIsMigrated: a kept dataset recorded at an older migration
// is migrated on reuse, checked again and recorded at the plugin's latest
// migration; one made by another generator is refused. (The recorded version
// is set back by hand: the schema itself is already at the latest, so the
// migration step runs and finds nothing to apply.)
func TestKeptDatasetIsMigrated(t *testing.T) {
	ctx := context.Background()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = "cyoda-perf-migrate-test"
	c.Entities, c.Models, c.SearchJobs = 40, allModels[:1], 1
	pc, err := ensureContainer(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pc.drop(context.Background()); err != nil {
			t.Errorf("drop container: %v", err)
		}
	})
	info, err := prepareDataset(ctx, pc, c, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	latest := info.Params.MigrationVersion
	owner, err := ownerConn(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close(context.Background()) }()
	setStored := func(key string, value any) {
		t.Helper()
		if _, err := owner.Exec(ctx, `UPDATE perf_harness.dataset SET params = jsonb_set(params, ARRAY[$1], to_jsonb($2::text::jsonb)),
			info = jsonb_set(info, ARRAY['params', $1], to_jsonb($2::text::jsonb)) WHERE id = 1`, key, fmt.Sprint(value)); err != nil {
			t.Fatal(err)
		}
	}

	setStored("migrationVersion", latest-1)
	got, err := prepareDataset(ctx, pc, c, t.Logf)
	if err != nil {
		t.Fatalf("reuse of a dataset at an older migration: %v", err)
	}
	if !got.Reused || got.Params.MigrationVersion != latest || got.GeneratedAtMigration != latest-1 {
		t.Errorf("reused %v at migration %d (generated at %d), want reused at %d (generated at %d)",
			got.Reused, got.Params.MigrationVersion, got.GeneratedAtMigration, latest, latest-1)
	}
	stored, _, err := readDataset(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	var params uint
	if err := owner.QueryRow(ctx, `SELECT (params->>'migrationVersion')::int FROM perf_harness.dataset`).Scan(&params); err != nil {
		t.Fatal(err)
	}
	if stored.Params.MigrationVersion != latest || params != latest {
		t.Errorf("recorded migration %d / %d, want %d", stored.Params.MigrationVersion, params, latest)
	}

	setStored("generatorSha256", `"`+strings.Repeat("0", 64)+`"`)
	if _, err := prepareDataset(ctx, pc, c, t.Logf); err == nil || !strings.Contains(err.Error(), "generator") {
		t.Errorf("dataset of another generator: err %v, want a refusal", err)
	}
}
