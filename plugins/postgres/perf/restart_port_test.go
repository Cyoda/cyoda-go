//go:build perf

package perf

import (
	"context"
	"net"
	"testing"
	"time"
)

// TestRestartPublishesThePortBeforeItReturns is a smoke check of the readiness
// contract: after restart returns, the host port is published and accepts a
// connection, so the next dsn() resolves. Docker Desktop's real failure (a
// start that leaves the ephemeral port unpublished for good, cured only by
// another start, which waitReady then performs) cannot be induced, so this
// test cannot go RED and does not exercise the retry.
func TestRestartPublishesThePortBeforeItReturns(t *testing.T) {
	ctx := context.Background()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = "cyoda-perf-restart-port-test"
	pc, err := ensureContainer(ctx, c)
	if pc != nil && pc.c != nil {
		t.Cleanup(func() { _ = pc.drop(context.Background()) })
	}
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if err := pc.restart(ctx, false); err != nil {
			t.Fatalf("restart %d: %v", i, err)
		}
		dsn, err := pc.dsn(ctx, "postgres", "postgres")
		if err != nil {
			t.Fatalf("restart %d: dsn right after restart: %v", i, err)
		}
		port, err := pc.c.MappedPort(ctx, "5432/tcp")
		if err != nil {
			t.Fatalf("restart %d: %v", i, err)
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port.Port()), 2*time.Second)
		if err != nil {
			t.Fatalf("restart %d: published port %s refuses a connection (dsn %d bytes): %v", i, port.Port(), len(dsn), err)
		}
		_ = conn.Close()
	}
}
