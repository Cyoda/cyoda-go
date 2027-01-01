//go:build perf

package perf

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestWriteResultsCreatesAPrivateRunDirectory: the run directory is new and
// private, and the files are created, never opened through something already
// there: a directory or link planted at the run's predictable path is
// refused, and its target is left alone.
func TestWriteResultsCreatesAPrivateRunDirectory(t *testing.T) {
	base := t.TempDir()
	r := &runResult{RunID: "run"}

	// The run directory is created when the run starts, so a second run
	// with the same id fails before it does any work.
	dir := filepath.Join(base, "fresh", "run")
	if err := createRunDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := createRunDir(dir); err == nil {
		t.Error("a second run with the same id got the run directory")
	}
	if err := writeResults(dir, r); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil {
		t.Errorf("run directory: %v", err)
	} else if st.Mode().Perm() != 0o700 {
		t.Errorf("run directory mode %v, want 0700", st.Mode().Perm())
	}
	for _, f := range []string{"results.json", "report.md", "summary.md"} {
		if st, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		} else if st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v, want 0600", f, st.Mode().Perm())
		}
	}
	if err := writeResults(dir, r); err == nil {
		t.Error("existing result files were overwritten")
	}

	target := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(base, "planted")
	if err := os.Symlink(target, planted); err != nil {
		t.Fatal(err)
	}
	if err := createRunDir(planted); err == nil {
		t.Error("a link planted at the run directory was accepted")
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("the planted link's target was written: %v", entries)
	}
}

// TestDefaultOutputIsTheUsersOwn: results go to a directory of the user's
// own by default, not a shared temporary directory.
func TestDefaultOutputIsTheUsersOwn(t *testing.T) {
	t.Setenv("CYODA_PERF_OUT", "")
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cache, "cyoda-perf"); c.OutDir != want {
		t.Errorf("default output %s, want %s", c.OutDir, want)
	}
}

// summaryFixture is a run with two layouts and one failed entry.
func summaryFixture() *runResult {
	stmt := []stmtResult{{Index: 1, Generic: 5, SQL: "SELECT plan_text_marker FROM entities",
		Plans: []planResult{{Mode: "custom", Analyzed: true, Summary: "Seq Scan on entities plan_summary_marker"}}}}
	return &runResult{
		RunID: "20261226T100000Z-single-s", Scenario: "single", Tier: "S", Reps: 5,
		Container: "cyoda-perf-single-s",
		ColdMode: "container restart: shared_buffers empty, the Docker VM's page cache NOT evicted " +
			"(CYODA_PERF_DROP_CACHES=1 evicts it)",
		OtherContainers: 3,
		Build:           &buildInfo{Commit: "0123456789abcdef0123456789abcdef01234567", Dirty: true},
		Settings:        map[string]string{"server_version": "18.7", "shared_buffers": "256MB"},
		Layouts: []layoutInfo{{Name: "current"},
			{Name: "documented-indexes", Overlay: "/a/long/absolute/path/to/the/repository/checkout/plugins/postgres/perf/overlays/documented-indexes.sql",
				Down: "/a/long/absolute/path/to/the/repository/checkout/plugins/postgres/perf/overlays/documented-indexes.down.sql", ApplySec: 2.5}},
		Dataset: &datasetInfo{
			Params:        datasetParams{Entities: 7500, Models: []string{"order", "customer", "shipment"}, EntityPeriods: true},
			GeneratedAt:   time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC),
			GenerateSecs:  120,
			Shape:         shapeResult{VersionPairs: 3322, EntityPairs: 600, ProfileKeys: 16},
			Stats:         map[string]int64{"liveEntities": 22000, "versions": 124000},
			DatabaseBytes: 3 << 29, // 1.50 GiB
		},
		Results: []entryResult{
			{Layout: "current", TenantRole: "single", Entry: "get", MethodMs: 2, MethodMinMs: 1.5, MethodMaxMs: 3, First: timing{4, 3, 5}, Statements: stmt},
			{Layout: "current", TenantRole: "single", Entry: "search_due_range", MethodMs: 100, MethodMinMs: 90, MethodMaxMs: 110, First: timing{4, 3, 5}, Statements: stmt},
			{Layout: "documented-indexes", TenantRole: "single", Entry: "get", MethodMs: 1, MethodMinMs: 0.8, MethodMaxMs: 1.2, First: timing{4, 3, 5}, Statements: stmt},
			{Layout: "documented-indexes", TenantRole: "single", Entry: "search_due_range", Failed: true,
				MethodError: "search failed: boom"},
		},
	}
}

// TestSummaryShowsMetadataAndTimings: the summary names the run, its build,
// setup and dataset, and gives each entry's median and range per layout, of
// its first and its settled calls, with the ratio to the first layout; a failed entry reads FAILED; the plans
// and SQL stay in report.md; the last lines are the paths of the other two
// files.
func TestSummaryShowsMetadataAndTimings(t *testing.T) {
	r := summaryFixture()
	dir := filepath.Join("/out", r.RunID)
	s := summaryText(r, dir)
	for _, want := range []string{
		"20261226T100000Z-single-s",
		"0123456789ab", "uncommitted changes",
		"scenario single, tier S, 5 repetitions",
		"installed with the period table",
		r.ColdMode,
		"3 other containers",
		"PostgreSQL 18.7",
		"7500 entities per model, 3 models (order, customer, shipment)",
		"22000 live entities, 124000 versions, 1.50 GiB on disk",
		"generated in 120 s",
		"shape check: 0 mismatches (3322 version rows, 600 current rows, 16 keys each)",
		"documented-indexes: documented-indexes.sql applied in 2.5 s, reverted by documented-indexes.down.sql",
		"from call 3 on (2 unrecorded calls precede them), custom plans forced",
		"always timed second, on buffers the first calls have warmed",
		"search failed: boom",
	} {
		// A long value wraps onto the next line.
		if !strings.Contains(strings.Join(strings.Fields(s), " "), want) {
			t.Errorf("summary lacks %q:\n%s", want, s)
		}
	}
	rows := map[string]*regexp.Regexp{
		"first calls":  regexp.MustCompile(`(?m)^get\s+4\.00 \(3\.00-5\.00\)\s+4\.00 \(3\.00-5\.00\)\s+1\.00$`),
		"ratio header": regexp.MustCompile(`(?m)^settled\s+current\s+documented-indexes\s+ratio$`),
		"get":          regexp.MustCompile(`(?m)^get\s+2\.00 \(1\.50-3\.00\) generic\s+1\.00 \(0\.80-1\.20\) generic\s+0\.50$`),
		"failed":       regexp.MustCompile(`(?m)^search_due_range\s+100\.00 \(90\.00-110\.00\) generic\s+FAILED\s*$`),
	}
	for name, re := range rows {
		if !re.MatchString(s) {
			t.Errorf("summary lacks the %s row:\n%s", name, s)
		}
	}
	for _, unwanted := range []string{"plan_text_marker", "plan_summary_marker", "Seq Scan"} {
		if strings.Contains(s, unwanted) {
			t.Errorf("summary carries plan or SQL text %q", unwanted)
		}
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for _, l := range lines {
		if n := len([]rune(l)); n > 120 {
			t.Errorf("line of %d columns: %q", n, l)
		}
	}
	if got := lines[len(lines)-2:]; got[0] != "report:  "+filepath.Join(dir, "report.md") ||
		got[1] != "results: "+filepath.Join(dir, "results.json") {
		t.Errorf("last lines %q, want the report and results paths", got)
	}
}

// TestSummaryOneLayoutHasNoRatio: with one layout there is nothing to compare.
func TestSummaryOneLayoutHasNoRatio(t *testing.T) {
	r := summaryFixture()
	r.Layouts = r.Layouts[:1]
	r.Results = r.Results[:2]
	if s := summaryText(r, "/out/run"); strings.Contains(s, "ratio") {
		t.Errorf("a one-layout summary has a ratio column:\n%s", s)
	}
}

// TestSummaryOfAReusedDatasetFitsTheTerminal: a reused dataset says when it
// was generated, and the longer lines that brings still fit 120 columns.
func TestSummaryOfAReusedDatasetFitsTheTerminal(t *testing.T) {
	r := summaryFixture()
	d := r.Dataset
	d.Reused, d.GenerateSecs, d.Params.Entities = true, 4080, 250000
	d.Stats = map[string]int64{"liveEntities": 742590, "versions": 4140420}
	d.Shape = shapeResult{VersionPairs: 33220, EntityPairs: 6000, ProfileKeys: 16}
	s := summaryText(r, "/out/run")
	if !strings.Contains(s, "reused (generated 2026-12-26T09:00:00Z in 4080 s)") {
		t.Errorf("summary does not say the dataset was reused and when it was generated:\n%s", s)
	}
	for _, l := range strings.Split(s, "\n") {
		if n := len([]rune(l)); n > 120 {
			t.Errorf("line of %d columns: %q", n, l)
		}
	}
}

// TestReadBuildNamesTheCommit: in a git work tree the build is its commit;
// outside one it is omitted rather than guessed.
func TestReadBuildNamesTheCommit(t *testing.T) {
	bi := readBuild(context.Background(), ".")
	if bi == nil || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(bi.Commit) {
		t.Errorf("build in the checkout: %+v, want a commit", bi)
	}
	if bi := readBuild(context.Background(), t.TempDir()); bi != nil {
		t.Errorf("build outside a work tree: %+v, want none", bi)
	}

	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=perf", "-c", "user.email=perf@example.invalid",
			"-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "f")
	git("commit", "-q", "-m", "c")
	if bi := readBuild(context.Background(), repo); bi == nil || bi.Dirty {
		t.Errorf("build of a clean work tree: %+v, want clean", bi)
	}
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if bi := readBuild(context.Background(), repo); bi == nil || !bi.Dirty {
		t.Errorf("build of a modified work tree: %+v, want dirty", bi)
	}
}
