package app_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/cyoda/cyoda-go/app"
)

// A gRPC request can reach the HTTP port after the gRPC server has drained. It
// is refused, and that is no error of this node.
func TestApp_GRPCOnTheHTTPPortAfterTheDrain(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	cfg := app.DefaultConfig()
	cfg.HTTP.ServeGRPC = true
	a := app.New(cfg)
	t.Cleanup(func() { _ = a.Close() })
	t.Cleanup(a.Shutdown)
	srv := httptest.NewUnstartedServer(a.Handler())
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: &http.Transport{Protocols: srv.Config.Protocols}}
	t.Cleanup(client.CloseIdleConnections)
	check := func() string {
		resp, err := client.Post(srv.URL+grpc_health_v1.Health_Check_FullMethodName, "application/grpc", strings.NewReader("\x00\x00\x00\x00\x00"))
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		defer resp.Body.Close()
		_, _ = new(bytes.Buffer).ReadFrom(resp.Body)
		return resp.Trailer.Get("Grpc-Status")
	}

	if got := check(); got != "0" {
		t.Errorf("status %q, want 0, OK", got)
	}
	a.StopGRPC()
	if got := check(); got != "14" {
		t.Errorf("status %q after the drain, want 14, Unavailable", got)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("logged at ERROR: %s", logs.String())
	}
}
