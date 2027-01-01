//go:build perf

package perf

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
)

// createStopped creates (does not start) a container that is not the
// harness's: no cyoda.perf label. It is removed when the test ends.
func createStopped(t *testing.T, cli *client.Client, name string) string {
	t.Helper()
	ctx := context.Background()
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Image: "postgres:18-alpine"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.Background(), res.ID, client.ContainerRemoveOptions{Force: true})
	})
	return res.ID
}

func dockerClient(t *testing.T) *client.Client {
	t.Helper()
	cli, err := testcontainers.NewDockerClientWithOpts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli.Client
}

// TestForeignContainerIsRefusedBeforeStart: a container of the dataset's
// name that the harness did not make is refused before anything starts it
// or runs a command in it.
func TestForeignContainerIsRefusedBeforeStart(t *testing.T) {
	ctx := context.Background()
	cli := dockerClient(t)
	name := "cyoda-perf-foreign-test"
	id := createStopped(t, cli, name)

	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Container = name
	pc, err := ensureContainer(ctx, c)
	if err == nil {
		_ = pc.drop(context.Background())
		t.Fatal("ensureContainer accepted a container the harness did not make")
	}
	if !strings.Contains(err.Error(), "not a perf-harness container") {
		t.Errorf("error %q does not say why", err)
	}
	info, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st := info.Container.State; st == nil || st.Status != "created" {
		t.Errorf("foreign container state %+v, want it never started", st)
	}
}

// TestContainerNameIsMatchedLiterally: a name is matched as itself, not as
// a pattern: "." in a dataset name does not match a foreign container whose
// name has another character there.
func TestContainerNameIsMatchedLiterally(t *testing.T) {
	ctx := context.Background()
	cli := dockerClient(t)
	createStopped(t, cli, "cyoda-perf-literalXtest")
	if err := preflight(ctx, "cyoda-perf-literal.test", "cyoda-perf-literal.test-data"); err != nil {
		t.Errorf("preflight matched another container's name: %v", err)
	}
}
