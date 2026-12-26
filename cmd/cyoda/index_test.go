package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// TestParseIndexArgs pins the command line: exactly one statement, an
// optional --timeout defaulting to 30 minutes, and -h for the usage.
func TestParseIndexArgs(t *testing.T) {
	cfg, err := parseIndexArgs([]string{"REINDEX"})
	if err != nil {
		t.Fatalf("parseIndexArgs: %v", err)
	}
	if cfg.Statement != "REINDEX" || cfg.Timeout != 30*time.Minute {
		t.Errorf("cfg = %+v; want statement REINDEX, timeout 30m", cfg)
	}
	cfg, err = parseIndexArgs([]string{"--timeout", "10m", "ANALYZE"})
	if err != nil {
		t.Fatalf("parseIndexArgs: %v", err)
	}
	if cfg.Statement != "ANALYZE" || cfg.Timeout != 10*time.Minute {
		t.Errorf("cfg = %+v; want statement ANALYZE, timeout 10m", cfg)
	}
	if _, err := parseIndexArgs([]string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("parseIndexArgs(-h) = %v; want flag.ErrHelp", err)
	}
	for _, args := range [][]string{nil, {"REINDEX", "ANALYZE"}, {"--timeout", "10m"}, {"--timeout", "soon", "REINDEX"}} {
		if _, err := parseIndexArgs(args); err == nil {
			t.Errorf("parseIndexArgs(%q) succeeded; want an error", args)
		}
	}
}

// TestRunIndex_UsageExitCodes: a command line the command does not take exits
// 2 before any configuration is read; -h exits 0.
func TestRunIndex_UsageExitCodes(t *testing.T) {
	isolateEnvFiles(t)
	t.Setenv("CYODA_STORAGE_BACKEND", "no-such-backend")
	for _, c := range []struct {
		args []string
		want int
	}{
		{nil, 2},
		{[]string{"REINDEX", "ANALYZE"}, 2},
		{[]string{"--notaflag", "REINDEX"}, 2},
		{[]string{"-h"}, 0},
		{[]string{"--help"}, 0},
	} {
		if code := runIndex(c.args, &bytes.Buffer{}); code != c.want {
			t.Errorf("runIndex(%q) = %d; want %d", c.args, code, c.want)
		}
	}
}

// TestRunIndex_OtherBackends: only the sqlite backend runs the statement; the
// others exit 1 and say why.
func TestRunIndex_OtherBackends(t *testing.T) {
	for _, c := range []struct{ backend, want string }{
		{"memory", "the memory backend has no indexes"},
		{"postgres", "psql"},
		{"cassandra", "unknown storage backend"},
	} {
		t.Run(c.backend, func(t *testing.T) {
			isolateEnvFiles(t)
			t.Setenv("CYODA_STORAGE_BACKEND", c.backend)
			var code int
			records := captureLog(t, slog.LevelInfo, func() { code = runIndex([]string{"REINDEX"}, &bytes.Buffer{}) })
			if code != 1 {
				t.Errorf("exit code = %d; want 1", code)
			}
			if !strings.Contains(fmt.Sprint(records), c.want) {
				t.Errorf("the log does not say %q: %v", c.want, records)
			}
		})
	}
}

// TestRunIndex_SQLite: on the sqlite backend the statement runs on the
// configured file. Success exits 0 and prints a statement's report; a refused
// statement exits 2 and a missing file 1.
func TestRunIndex_SQLite(t *testing.T) {
	isolateEnvFiles(t)
	path := filepath.Join(t.TempDir(), "cyoda.db")
	f, err := sqlite.NewStoreFactoryForTest(context.Background(), path)
	if err != nil {
		t.Fatalf("create the database: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	t.Setenv("CYODA_STORAGE_BACKEND", "sqlite")
	t.Setenv("CYODA_SQLITE_PATH", path)

	const create = `CREATE INDEX ix_sort ON entities (tenant_id, model_name, model_version, cyoda_number_order(data -> '$.n')) WHERE deleted = 0`
	var code int
	records := captureLog(t, slog.LevelInfo, func() { code = runIndex([]string{create}, &bytes.Buffer{}) })
	if code != 0 {
		t.Fatalf("CREATE INDEX exit code = %d; want 0; log %v", code, records)
	}
	logged := fmt.Sprint(records)
	if !strings.Contains(logged, "CREATE INDEX") {
		t.Errorf("the log does not name the statement's kind: %v", records)
	}
	if strings.Contains(logged, "cyoda_number_order") {
		t.Errorf("the log carries the statement's text: %v", records)
	}

	var out bytes.Buffer
	if code := runIndex([]string{"PRAGMA integrity_check"}, &out); code != 0 {
		t.Errorf("PRAGMA integrity_check exit code = %d; want 0", code)
	}
	if out.String() != "ok\n" {
		t.Errorf("integrity_check printed %q; want \"ok\\n\"", out.String())
	}

	if code := runIndex([]string{"DROP TABLE entities"}, &bytes.Buffer{}); code != 2 {
		t.Errorf("DROP TABLE exit code = %d; want 2", code)
	}

	t.Setenv("CYODA_SQLITE_PATH", filepath.Join(t.TempDir(), "missing.db"))
	if code := runIndex([]string{"REINDEX"}, &bytes.Buffer{}); code != 1 {
		t.Errorf("missing file exit code = %d; want 1", code)
	}
}
