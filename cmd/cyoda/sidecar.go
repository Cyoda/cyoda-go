package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/logging"
	"github.com/cyoda/cyoda-go/internal/sidecar"
)

// runSidecar is `cyoda sidecar`: it gives the callouts of a cyoda node to an
// application that speaks only HTTP. It returns the exit code: 0 after SIGINT or
// SIGTERM; 1 on a configuration error, a port that cannot be opened, a server
// that fails, or an application that is gone.
func runSidecar() int {
	app.LoadEnvFiles()
	logging.Init(os.Getenv("CYODA_LOG_LEVEL"))

	cfg, err := sidecar.ConfigFromEnv()
	if err != nil {
		slog.Error("startup failure", "phase", "config-validation", "error", err.Error())
		return 1
	}
	s, err := sidecar.New(cfg)
	if err != nil {
		slog.Error("startup failure", "phase", "config-validation", "error", err.Error())
		return 1
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	// A second signal ends the process at once.
	context.AfterFunc(ctx, stopSignals)

	callouts, callbacks, err := s.Listen()
	if err != nil {
		slog.Error("listen failed", "error", err)
		return 1
	}
	if err := s.Run(ctx, callouts, callbacks); err != nil {
		slog.Error("sidecar failed", "error", err)
		return 1
	}
	return 0
}
