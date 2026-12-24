//go:build perf

package perf

import (
	"os"
	"path/filepath"
	"testing"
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
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("run directory mode %v (%v), want 0700", st.Mode().Perm(), err)
	}
	for _, f := range []string{"results.json", "report.md"} {
		if st, err := os.Stat(filepath.Join(dir, f)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v (%v), want 0600", f, st.Mode().Perm(), err)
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
