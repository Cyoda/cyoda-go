//go:build perf

package perf

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
)

// TestDiskRefusalRemovesWhatTheRunCreated: a run that created its container and
// volume and is then refused by the disk check must not leave them behind.
func TestDiskRefusalRemovesWhatTheRunCreated(t *testing.T) {
	ctx := context.Background()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = "cyoda-perf-disk-refusal-test"
	c.DiskReserve = 1 << 50 // cannot be met
	pc, err := ensureContainer(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.drop(context.Background()) }) // no-op once removed
	if !pc.Created {
		t.Fatal("test container was not created by this run")
	}

	_, err = checkBudget(ctx, pc, c, 1000)
	if err == nil || !strings.Contains(err.Error(), "reserved for other work") {
		t.Fatalf("expected the disk refusal, got %v", err)
	}

	// The run's own cleanup drops again; that must not fail.
	if derr := pc.drop(ctx); derr != nil {
		t.Errorf("second drop failed: %v", derr)
	}

	cli, cerr := testcontainers.NewDockerClientWithOpts(ctx)
	if cerr != nil {
		t.Fatal(cerr)
	}
	defer func() { _ = cli.Close() }()
	cs, cerr := cli.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("name", "^/"+c.Container+"$")})
	if cerr != nil {
		t.Fatal(cerr)
	}
	if len(cs.Items) != 0 {
		t.Errorf("container %s still exists after the refusal", c.Container)
	}
	vs, cerr := cli.VolumeList(ctx, client.VolumeListOptions{
		Filters: make(client.Filters).Add("name", pc.Volume)})
	if cerr != nil {
		t.Fatal(cerr)
	}
	for _, v := range vs.Items {
		if v.Name == pc.Volume {
			t.Errorf("volume %s still exists after the refusal", pc.Volume)
		}
	}
}
