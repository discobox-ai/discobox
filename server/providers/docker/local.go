package docker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
)

// localVMID is the static instance identity the local driver reports: every
// pool resolves to the host Docker daemon, so there is no per-pool VM.
const localVMID = "local"

// LocalDriver is the local Docker VM driver. VM CRUD is a no-op because all
// pools share the host daemon; connectivity resolves to the host socket and
// the pool-agent container's published loopback port.
type LocalDriver struct {
	client    *client.Client
	agentPort int

	watcherMu     sync.Mutex
	watcherCancel context.CancelFunc
	// watchers tracks the loops startBackgroundWatchers launched, so Close
	// returns only once they are off the daemon client and off the database.
	watchers sync.WaitGroup
}

// NewLocalDriver creates a local Docker driver and verifies API connectivity.
func NewLocalDriver(ctx context.Context, host string, agentPort int) (*LocalDriver, error) {
	cli, err := daemonClient(host)
	if err != nil {
		return nil, err
	}
	driver := &LocalDriver{client: cli, agentPort: agentPort}
	if err := driver.Check(ctx); err != nil {
		_ = cli.Close()
		return nil, err
	}
	return driver, nil
}

func daemonClient(host string) (*client.Client, error) {
	opts := []client.Opt{client.FromEnv}
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}
	return client.New(opts...)
}

// DaemonHost resolves the provider's Docker endpoint without contacting it.
func DaemonHost(host string) (string, error) {
	cli, err := daemonClient(host)
	if err != nil {
		return "", err
	}
	defer cli.Close()
	return cli.DaemonHost(), nil
}

// CheckHost verifies that the default Docker endpoint answers without
// initializing a pool runtime.
func CheckHost(ctx context.Context) error {
	driver, err := NewLocalDriver(ctx, "", defaultAgentPort)
	if err != nil {
		return err
	}
	return driver.Close()
}

// Check pings the Docker daemon the provider is pointed at: every pool's
// container runs there. A daemon that does not answer is unreachable; one
// that answers and refuses, or a socket this process may not open, is a
// refusal, fixed by the provider's host or the socket's permissions. It is
// the one place the ping is read: NewLocalDriver pings through it too, so a
// provider built while its daemon is down says the same (ADR 26-11-15-089
// §3). It is marked sandbox.ErrProviderNotReachable, never
// ErrPoolNotReachable: a build error reaches every resolver, and a sandbox
// call must fail on a daemon that is down, not wait for a pool to return.
func (d *LocalDriver) Check(ctx context.Context) error {
	_, err := d.client.Ping(ctx, client.PingOptions{})
	if err == nil {
		return nil
	}
	host := d.DaemonHost()
	if client.IsErrConnectionFailed(err) {
		denied, hint := probeSocketAccess(ctx, unixSocketPath(host))
		if !denied && !errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("the Docker daemon at %s does not answer: %w: %w", host, err, sandbox.ErrProviderNotReachable)
		}
		if hint != "" {
			err = fmt.Errorf("%w (%s)", err, hint)
		}
	}
	return fmt.Errorf("the Docker daemon at %s refuses: %w", host, err)
}

// DaemonHost returns the resolved Docker daemon endpoint. It is the configured
// host when one was given, and otherwise whatever the environment selected, so
// callers reasoning about where containers actually run must consult this
// rather than the provider's configuration.
func (d *LocalDriver) DaemonHost() string {
	if d == nil || d.client == nil {
		return ""
	}
	return d.client.DaemonHost()
}

func (d *LocalDriver) Close() error {
	if d == nil {
		return nil
	}
	d.watcherMu.Lock()
	cancel := d.watcherCancel
	d.watcherCancel = nil
	d.watcherMu.Unlock()
	if cancel != nil {
		cancel()
	}
	// The watchers query the store and the daemon on every pass, so closing
	// the client or letting the caller tear down its database while one is
	// mid-pass would race it.
	d.watchers.Wait()
	if d.client == nil {
		return nil
	}
	return d.client.Close()
}

func (d *LocalDriver) EnsureVM(context.Context, string, dockerworker.VMSpec) (*dockerworker.VMInfo, error) {
	return d.hostVM(), nil
}

func (d *LocalDriver) StopVM(context.Context, string) error {
	return nil
}

func (d *LocalDriver) DeleteVM(context.Context, string) error {
	return nil
}

func (d *LocalDriver) InspectVM(context.Context, string) (*dockerworker.VMInfo, error) {
	return d.hostVM(), nil
}

func (d *LocalDriver) hostVM() *dockerworker.VMInfo {
	return &dockerworker.VMInfo{ID: localVMID, Status: sandbox.StatusRunning, Address: "127.0.0.1"}
}

func (d *LocalDriver) AcquireDockerClient(context.Context, string) (*dockerworker.DockerClientLease, error) {
	// The shared client outlives leases; releasing a lease is a no-op. Where
	// the daemon is depends on the configured host: this provider runs pools on
	// whichever daemon it was pointed at, which may be another machine.
	return dockerworker.NewDockerClientLease(d.client, dockerworker.DaemonLocalityForHost(d.DaemonHost()), nil), nil
}

func (d *LocalDriver) AcquirePoolAgentClient(ctx context.Context, poolID string) (*transport.HTTPClientLease, error) {
	return d.agentLease(ctx, poolID, dockerworker.PoolAgentUnreachable)
}

// AcquirePoolAgentChannelClient reaches a running pool container's agent
// whatever its healthcheck says: the agent answers it only once the server
// has opened the channel this lease dials, so a lease that waited for the
// check to pass would never be handed out (#2265).
func (d *LocalDriver) AcquirePoolAgentChannelClient(ctx context.Context, poolID string) (*transport.HTTPClientLease, error) {
	return d.agentLease(ctx, poolID, dockerworker.PoolContainerNotRunning)
}

// agentLease reaches the agent in pool poolID's container, which refused
// says is not reachable yet, or nil.
func (d *LocalDriver) agentLease(ctx context.Context, poolID string, refused func(container.InspectResponse) error) (*transport.HTTPClientLease, error) {
	if strings.TrimSpace(poolID) == "" {
		return nil, fmt.Errorf("pool ID is required")
	}
	inspect, err := d.client.ContainerInspect(ctx, dockerworker.ContainerName(poolID), client.ContainerInspectOptions{})
	if err != nil {
		return nil, mapDockerNotFound(err)
	}
	// Placement can hand out a pool whose container is being replaced or has
	// stopped, and a create waits for it to come back, so say which it is: a
	// container that is not running publishes no ports, and reading that as a
	// missing harness URL misreports a pool that is on its way up.
	if err := refused(inspect.Container); err != nil {
		return nil, fmt.Errorf("pool %q: %w", poolID, err)
	}
	host, port := dockerworker.AssignedAgentEndpoint(inspect.Container.NetworkSettings.Ports, d.agentPort)
	if host == "" || port <= 0 {
		return nil, fmt.Errorf("pool %q does not expose a harness URL", poolID)
	}
	baseURL := "http://" + net.JoinHostPort(host, strconv.Itoa(port))
	return transport.NewHTTPClientLeaseWithBaseURL(http.DefaultClient, baseURL, nil), nil
}
