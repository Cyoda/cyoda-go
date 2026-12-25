//go:build perf

package perf

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The harness drives Docker through testcontainers-go, which the plugin's
// tests already use. Each dataset lives in one container and one named
// volume, both named after CYODA_PERF_CONTAINER, so a later run reuses them by
// name. The data directory is on the volume — on disk in the Docker VM, not
// tmpfs. Ryuk (testcontainers' reaper) is disabled for the harness: it would
// remove a dataset the moment the run ends, and the harness removes what it
// created itself (pgContainer.drop) unless asked to keep it.

const (
	ownerRole  = "cyoda" // non-superuser owner of the database, as production connects
	dbName     = "cyoda"
	labelOwner = "cyoda.perf.owner-password"
	labelSuper = "cyoda.perf.super-password"
	labelPerf  = "cyoda.perf"
	dataMount  = "/var/lib/postgresql"
)

// pgContainer is a running harness container.
type pgContainer struct {
	Name    string
	Volume  string
	Created bool // this run created it
	dropped bool // already removed; a second drop is a no-op
	c       testcontainers.Container
	image   string
}

func randomSecret() string {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// disableReaper keeps testcontainers from starting Ryuk. It must run before
// the first testcontainers call of the process, which reads its config once.
func disableReaper() {
	_ = os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
}

// preflight runs before anything is created or started. It refuses a
// container of the dataset's name that the harness did not make (no
// cyoda.perf label): starting it, or running a command in it, would run
// someone else's container. It also refuses the dataset's volume when its
// container is gone: the volume then holds an initialised data directory,
// PostgreSQL would skip initdb and keep the earlier run's passwords, not the
// ones this run is about to set. The harness never removes either on its
// own.
func preflight(ctx context.Context, name, volume string) error {
	cli, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		return fmt.Errorf("docker client: %w", err)
	}
	defer func() { _ = cli.Close() }()
	cs, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: nameFilter(name)})
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, c := range cs.Items {
		if c.Labels[labelPerf] != "1" {
			return fmt.Errorf("container %s exists and is not a perf-harness container; refusing to use it", name)
		}
	}
	if len(cs.Items) > 0 {
		return nil
	}
	vs, err := cli.VolumeList(ctx, client.VolumeListOptions{
		Filters: make(client.Filters).Add("name", volume)})
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	for _, v := range vs.Items {
		if v.Name == volume {
			return fmt.Errorf("volume %s exists but container %s does not: the volume was left by an earlier run and keeps that run's passwords, so a new container could not connect to it; remove it with `docker volume rm %s` and run again", volume, name, volume)
		}
	}
	return nil
}

// nameFilter is the Docker list filter that matches the container named
// name and no other: Docker matches the filter as a regular expression, so
// the name is quoted.
func nameFilter(name string) client.Filters {
	return make(client.Filters).Add("name", "^/"+regexp.QuoteMeta(name)+"$")
}

// ensureContainer starts the dataset's container, creating it and its volume
// when they do not exist. A container of that name that the harness did not
// make is refused, and so is a volume left without its container.
func ensureContainer(ctx context.Context, c Config) (*pgContainer, error) {
	disableReaper()
	pc := &pgContainer{Name: c.Container, Volume: c.Container + "-data", image: c.Image}
	if err := preflight(ctx, pc.Name, pc.Volume); err != nil {
		return nil, err
	}
	superPW, ownerPW := randomSecret(), randomSecret()
	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Name:         pc.Name,
			Image:        c.Image,
			Env:          map[string]string{"POSTGRES_PASSWORD": superPW},
			Labels:       map[string]string{labelPerf: "1", labelOwner: ownerPW, labelSuper: superPW},
			ExposedPorts: []string{"5432/tcp"},
			Mounts:       testcontainers.ContainerMounts{testcontainers.VolumeMount(pc.Volume, dataMount)},
			Cmd: []string{
				"-c", "shared_buffers=" + c.SharedBuffers,
				"-c", "effective_cache_size=" + c.EffectiveCache,
				"-c", "max_wal_size=1GB",
			},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.Memory = parseBytes(c.Memory)
				hc.ShmSize = 512 << 20
				// Loopback only: the harness database is never reachable from
				// the network.
				hc.PortBindings = network.PortMap{network.MustParsePort("5432/tcp"): {
					{HostIP: netip.MustParseAddr("127.0.0.1")}}}
			},
			WaitingFor: wait.ForExec([]string{"pg_isready", "-q", "-U", "postgres", "-h", "127.0.0.1"}).
				WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
		Reuse:   true,
	}
	tc, err := testcontainers.GenericContainer(ctx, req)
	if tc != nil {
		pc.c = tc
	}
	if err != nil {
		err = fmt.Errorf("start container %s: %w", pc.Name, err)
		return nil, pc.withCleanup(err, pc.removeIfCreated(ctx, ownerPW))
	}
	fail := func(err error) (*pgContainer, error) {
		return nil, pc.withCleanup(err, pc.removeIfCreated(ctx, ownerPW))
	}
	info, err := tc.Inspect(ctx)
	if err != nil {
		return fail(err)
	}
	if info.Config.Labels[labelPerf] != "1" {
		return nil, fmt.Errorf("container %s exists and is not a perf-harness container; refusing to use it", pc.Name)
	}
	// A reused container keeps the passwords it was created with; when they are
	// this run's, this run created it.
	pc.Created = info.Config.Labels[labelOwner] == ownerPW
	if err := pc.waitReady(ctx); err != nil {
		return fail(err)
	}
	if pc.Created {
		// The owner role and database: a non-superuser that owns the
		// database, as production connects. The password is random hex, so it
		// needs no quoting.
		admin, err := pc.connectAdmin(ctx, "postgres")
		if err != nil {
			return fail(err)
		}
		defer func() { _ = admin.Close(context.Background()) }()
		if _, err := admin.Exec(ctx, "CREATE ROLE "+ownerRole+" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '"+ownerPW+"'"); err != nil {
			return fail(errors.New("create owner role failed"))
		}
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName+" OWNER "+ownerRole); err != nil {
			return fail(fmt.Errorf("create database: %w", err))
		}
	}
	return pc, nil
}

// removeIfCreated removes the container and volume of a setup that failed,
// when this run created them (the container carries this run's owner
// password). A reused container, or one the harness did not make, is left
// alone. It returns why they could not be removed, if so.
func (pc *pgContainer) removeIfCreated(ctx context.Context, ownerPW string) error {
	if pc.c == nil {
		return nil
	}
	info, err := pc.c.Inspect(ctx)
	if err != nil {
		return fmt.Errorf("inspect container %s: %w", pc.Name, err)
	}
	if info.Config.Labels[labelPerf] != "1" || info.Config.Labels[labelOwner] != ownerPW {
		return nil
	}
	if err := pc.drop(context.Background()); err != nil {
		return fmt.Errorf("remove container %s and volume %s: %w", pc.Name, pc.Volume, err)
	}
	return nil
}

// withCleanup joins a failed removal to the setup error, so the operator
// learns a container or volume may be left.
func (pc *pgContainer) withCleanup(err, cleanupErr error) error {
	if cleanupErr == nil {
		return err
	}
	return fmt.Errorf("%w (cleanup also failed, a container or volume may be left: %v)", err, cleanupErr)
}

func parseBytes(s string) int64 {
	s = strings.ToLower(strings.TrimSpace(s))
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int64(n * float64(mult))
}

// exec runs cmd in the container and returns its output.
func (pc *pgContainer) exec(ctx context.Context, cmd ...string) (string, error) {
	code, r, err := pc.c.Exec(ctx, cmd, tcexec.Multiplexed())
	if err != nil {
		return "", err
	}
	out, _ := io.ReadAll(r)
	if code != 0 {
		return string(out), fmt.Errorf("%s exited %d", cmd[0], code)
	}
	return strings.TrimSpace(string(out)), nil
}

const (
	publishWait     = 15 * time.Second // the host port normally appears within about a second of a start
	publishAttempts = 3                // starts tried before the harness gives up on Docker publishing the port
	readyBudget     = 6 * time.Minute  // bounds waitReady as a whole, restarts included
)

// waitReady waits until the container is usable from the host: the server
// answers a query (pg_isready alone can pass while the image's init script runs
// its temporary server) and the host port is published and accepts a TCP
// connection. Docker Desktop occasionally starts a container without
// publishing its ephemeral port, and then never does; waiting does not help,
// only another start does. So when the port is not published within
// publishWait, the container is stopped and started again, up to
// publishAttempts starts in all.
func (pc *pgContainer) waitReady(ctx context.Context) error {
	overall := time.Now().Add(readyBudget) // realtime: container start-up wait
	for attempt := 1; ; attempt++ {
		if err := pc.waitServer(ctx, overall); err != nil {
			return err
		}
		err := pc.waitPublished(ctx, publishWait)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt >= publishAttempts || time.Now().After(overall) { // realtime: container start-up wait
			return fmt.Errorf("container %s: Docker did not publish its host port 5432 on 127.0.0.1 after %d starts: %w", pc.Name, attempt, err)
		}
		if err := pc.stopStart(ctx, false); err != nil {
			return err
		}
	}
}

// waitServer waits until the server in the container answers a query.
func (pc *pgContainer) waitServer(ctx context.Context, deadline time.Time) error {
	for {
		if _, err := pc.exec(ctx, "psql", "-U", "postgres", "-h", "127.0.0.1", "-qtAc", "SELECT 1"); err == nil {
			return nil
		}
		if time.Now().After(deadline) { // realtime: container start-up wait
			return fmt.Errorf("container %s not ready within the %s start-up budget (shared by all starts of this wait)", pc.Name, readyBudget)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// waitPublished waits up to d for the host port to be published and to accept
// a TCP connection on loopback. A container can answer inside before Docker
// reports the mapping (MappedPort fails with "port not found"), so readiness
// inside the container does not make a later dsn() safe.
func (pc *pgContainer) waitPublished(ctx context.Context, d time.Duration) error {
	deadline := time.Now().Add(d) // realtime: container start-up wait
	var last error
	for {
		port, err := pc.c.MappedPort(ctx, "5432/tcp")
		if err == nil {
			var conn net.Conn
			conn, err = (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port.Port()))
			if err == nil {
				_ = conn.Close()
				return nil
			}
		}
		last = err
		if time.Now().After(deadline) { // realtime: container start-up wait
			return fmt.Errorf("host port not published within %s: %w", d, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// dsn returns the connection string for user (ownerRole or "postgres") and
// database. The host port is read on every call: Docker may assign a new one
// when the container restarts.
func (pc *pgContainer) dsn(ctx context.Context, user, database string) (string, error) {
	info, err := pc.c.Inspect(ctx)
	if err != nil {
		return "", err
	}
	pw := info.Config.Labels[labelSuper]
	if user == ownerRole {
		pw = info.Config.Labels[labelOwner]
	}
	port, err := pc.c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return "", err
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, pw), Host: "127.0.0.1:" + port.Port(),
		Path: "/" + database, RawQuery: "sslmode=disable"}
	return u.String(), nil
}

func (pc *pgContainer) connectAdmin(ctx context.Context, database string) (*pgx.Conn, error) {
	dsn, err := pc.dsn(ctx, "postgres", database)
	if err != nil {
		return nil, err
	}
	return connect(ctx, dsn)
}

// restart stops and starts the container, which empties shared_buffers. The
// Docker VM's page cache survives it unless dropCaches is set.
func (pc *pgContainer) restart(ctx context.Context, dropCaches bool) error {
	if err := pc.stopStart(ctx, dropCaches); err != nil {
		return err
	}
	return pc.waitReady(ctx)
}

// stopStart stops the container (dropping the VM page cache between, if asked)
// and starts it again, without waiting for it.
func (pc *pgContainer) stopStart(ctx context.Context, dropCaches bool) error {
	timeout := time.Minute
	if err := pc.c.Stop(ctx, &timeout); err != nil {
		return err
	}
	if dropCaches {
		if err := dropVMPageCache(ctx, pc.image); err != nil {
			return err
		}
	}
	return pc.c.Start(ctx)
}

// dropVMPageCache empties the Docker VM's page cache from a privileged
// throwaway container. It affects every container on the VM (their caches
// refill), so it is opt-in.
func dropVMPageCache(ctx context.Context, image string) error {
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:              image,
			Entrypoint:         []string{"sh", "-c", "sync && echo 3 > /proc/sys/vm/drop_caches"},
			HostConfigModifier: func(hc *container.HostConfig) { hc.Privileged = true },
			WaitingFor:         wait.ForExit().WithExitTimeout(time.Minute),
		},
		Started: true,
	})
	if c != nil {
		defer func() { _ = c.Terminate(context.Background()) }()
	}
	if err != nil {
		return fmt.Errorf("drop VM page cache: %w", err)
	}
	st, err := c.State(ctx)
	if err != nil {
		return err
	}
	if st.ExitCode != 0 {
		return fmt.Errorf("drop VM page cache: exit %d", st.ExitCode)
	}
	return nil
}

// drop removes the container and its volume. It is idempotent: a run that
// removed them early (the disk check refusing it) is not failed by its own
// cleanup.
func (pc *pgContainer) drop(ctx context.Context) error {
	if pc.dropped {
		return nil
	}
	if err := pc.c.Terminate(ctx, testcontainers.RemoveVolumes(pc.Volume)); err != nil {
		return err
	}
	pc.dropped = true
	return nil
}

// freeBytes is the free space of the file system the data directory is on:
// the Docker VM's disk.
func (pc *pgContainer) freeBytes(ctx context.Context) (int64, error) {
	out, err := pc.exec(ctx, "df", "-Pk", dataMount)
	if err != nil {
		return 0, err
	}
	lines := strings.Split(out, "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(f) < 4 {
		return 0, fmt.Errorf("unexpected df output: %q", out)
	}
	kb, err := strconv.ParseInt(f[3], 10, 64)
	return kb * 1024, err
}

// connect opens one connection.
func connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(cctx, dsn)
	if err != nil {
		// pgx connect errors can render the DSN; report without its password.
		return nil, errors.New("connect to the perf database failed: " + scrubDSN(err.Error(), dsn))
	}
	return conn, nil
}

// scrubDSN removes the password of dsn from s.
func scrubDSN(s, dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "(error text withheld)"
	}
	if pw, ok := u.User.Password(); ok && pw != "" {
		s = strings.ReplaceAll(s, pw, "***")
	}
	return s
}

// otherRunningContainers counts the containers running on the Docker host
// besides own: work that competes with the measurement for the VM's CPU,
// memory and disk.
func otherRunningContainers(ctx context.Context, own string) (int, error) {
	cli, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		return 0, fmt.Errorf("docker client: %w", err)
	}
	defer func() { _ = cli.Close() }()
	cs, err := cli.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return 0, fmt.Errorf("list containers: %w", err)
	}
	n := 0
	for _, c := range cs.Items {
		if !slices.Contains(c.Names, "/"+own) {
			n++
		}
	}
	return n, nil
}

// checkpoint writes the dirty pages of a load or a layout change now, so a
// checkpoint does not run during the measurement. CHECKPOINT needs the
// superuser (or pg_checkpoint); the owner role has neither.
func (pc *pgContainer) checkpoint(ctx context.Context) error {
	admin, err := pc.connectAdmin(ctx, dbName)
	if err != nil {
		return err
	}
	defer func() { _ = admin.Close(context.Background()) }()
	if _, err := admin.Exec(ctx, "CHECKPOINT"); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	return nil
}
