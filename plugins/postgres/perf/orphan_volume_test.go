//go:build perf

package perf

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
)

// TestEnsureContainerRefusesOrphanVolume: a data volume that outlived its
// container holds an initialised data directory, so PostgreSQL would skip
// initdb and keep the earlier run's passwords while the harness sets fresh
// ones. ensureContainer must refuse it, not start a container on it.
func TestEnsureContainerRefusesOrphanVolume(t *testing.T) {
	ctx := context.Background()
	cli, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	name := "cyoda-perf-orphan-volume-test"
	vol := name + "-data"
	if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: vol}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = cli.VolumeRemove(context.Background(), vol, client.VolumeRemoveOptions{Force: true})
	})

	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = name
	pc, err := ensureContainer(ctx, c)
	if pc != nil && pc.c != nil {
		t.Cleanup(func() { _ = pc.drop(context.Background()) })
	}
	if err == nil {
		t.Fatal("ensureContainer started on a volume left without its container")
	}
	for _, want := range []string{vol, "docker volume rm " + vol} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}
