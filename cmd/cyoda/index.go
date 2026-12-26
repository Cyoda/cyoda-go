package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

type indexConfig struct {
	Timeout   time.Duration
	Statement string
}

func parseIndexArgs(args []string) (*indexConfig, error) {
	fs := flag.NewFlagSet("cyoda index", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: cyoda index [--timeout <duration>] '<statement>'")
		fs.PrintDefaults()
	}
	timeout := fs.Duration("timeout", 30*time.Minute, "maximum duration of the statement's run")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 1 {
		err := fmt.Errorf("takes exactly one statement, got %d arguments", fs.NArg())
		fmt.Fprintf(os.Stderr, "cyoda index: %v\n", err)
		return nil, err
	}
	return &indexConfig{Timeout: *timeout, Statement: fs.Arg(0)}, nil
}

// runIndex is the entry point for `cyoda index`. It runs one statement that
// creates, drops or maintains an index on the configured SQLite database file,
// on a connection with cyoda-go's SQL functions, and prints the rows the
// statement returns (PRAGMA integrity_check's report) to stdout. Returns the
// exit code: 0 on success; 1 on a runtime error; 2 on a flag or argument
// error, or a statement of a kind it does not run. -h/--help prints the usage
// and returns 0.
//
// It loads the configuration the server does (app.LoadEnvFiles, then
// app.DefaultConfig) and dispatches on CYODA_STORAGE_BACKEND: sqlite runs the
// statement (sqlite.RunIndexStatement); postgres, memory and any other
// backend exit 1.
func runIndex(args []string, stdout io.Writer) int {
	cfg, err := parseIndexArgs(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0 // the flag package printed the usage to stderr
	}
	if err != nil {
		return 2 // parseIndexArgs, or the flag package, wrote the error to stderr
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()

	app.LoadEnvFiles()
	appCfg := app.DefaultConfig()

	switch appCfg.StorageBackend {
	case "sqlite":
		return runSQLiteIndex(ctx, cfg.Statement, stdout)
	case "postgres":
		slog.Error("the postgres backend keeps cyoda-go's key functions in the PostgreSQL database: run index statements with any PostgreSQL client, e.g. psql")
		return 1
	case "memory":
		slog.Error("the memory backend has no indexes")
		return 1
	default:
		slog.Error("unknown storage backend", "backend", appCfg.StorageBackend)
		return 1
	}
}

func runSQLiteIndex(ctx context.Context, statement string, stdout io.Writer) int {
	start := time.Now() // realtime: statement duration log
	res, err := sqlite.RunIndexStatement(ctx, os.Getenv, statement)
	for _, line := range res.Output {
		fmt.Fprintln(stdout, line)
	}
	switch {
	case errors.Is(err, sqlite.ErrStatementNotAccepted):
		slog.Error("statement refused", "err", err)
		return 2
	case err != nil:
		slog.Error("index statement failed", "kind", res.Kind, "err", err)
		return 1
	}
	slog.Info("index statement ran", "kind", res.Kind, "duration", time.Since(start)) // realtime: statement duration log
	return 0
}
