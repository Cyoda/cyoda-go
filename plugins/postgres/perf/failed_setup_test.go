//go:build perf

package perf

import (
	"context"
	"testing"

	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
)

// TestFailedSetupRemovesWhatTheRunCreated: a setup that fails after the
// container was created (here: the server refuses to start on an invalid
// setting) must not leave the container or its volume behind.
func TestFailedSetupRemovesWhatTheRunCreated(t *testing.T) {
	ctx := context.Background()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = "cyoda-perf-failed-setup-test"
	c.SharedBuffers = "not-a-size" // postgres exits at start-up
	pc, err := ensureContainer(ctx, c)
	if err == nil {
		_ = pc.drop(context.Background())
		t.Fatal("ensureContainer succeeded on a server that cannot start")
	}

	cli, cerr := testcontainers.NewDockerClientWithOpts(ctx)
	if cerr != nil {
		t.Fatal(cerr)
	}
	defer func() { _ = cli.Close() }()
	vol := c.Container + "-data"
	t.Cleanup(func() { // belt and braces for a red run
		_, _ = cli.ContainerRemove(context.Background(), c.Container, client.ContainerRemoveOptions{Force: true})
		_, _ = cli.VolumeRemove(context.Background(), vol, client.VolumeRemoveOptions{Force: true})
	})
	cs, cerr := cli.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("name", "^/"+c.Container+"$")})
	if cerr != nil {
		t.Fatal(cerr)
	}
	if len(cs.Items) != 0 {
		t.Errorf("container %s still exists after the failed setup", c.Container)
	}
	vs, cerr := cli.VolumeList(ctx, client.VolumeListOptions{Filters: make(client.Filters).Add("name", vol)})
	if cerr != nil {
		t.Fatal(cerr)
	}
	for _, v := range vs.Items {
		if v.Name == vol {
			t.Errorf("volume %s still exists after the failed setup", vol)
		}
	}
}
