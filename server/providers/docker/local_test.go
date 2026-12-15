package docker

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A pool container that is not running, or whose agent has not answered its
// healthcheck yet, is a host on its way up: the driver must say so rather than
// hand out a lease to nothing, or report the port it cannot publish yet as a
// missing harness URL.
func TestLocalDriverPoolAgentClientReportsContainerState(t *testing.T) {
	port, ok := network.PortFrom(defaultAgentPort, network.TCP)
	if !ok {
		t.Fatal("invalid agent port")
	}
	published := network.PortMap{port: []network.PortBinding{{HostPort: "43210"}}}
	tests := []struct {
		name    string
		state   *container.State
		ports   network.PortMap
		wantErr string
		// wantWait is whether the refusal is one a caller that can wait must
		// wait out, rather than an answer.
		wantWait bool
		wantURL  string
	}{
		{name: "created", state: &container.State{Status: container.StateCreated}, wantErr: `pool "pool-1": pool agent is not reachable: container abc is created`, wantWait: true},
		{name: "exited", state: &container.State{Status: container.StateExited}, wantErr: `pool "pool-1": pool agent is not reachable: container abc is exited`, wantWait: true},
		{name: "agent starting", state: &container.State{Status: container.StateRunning, Running: true, Health: &container.Health{Status: container.Starting}}, ports: published, wantErr: `pool "pool-1": pool agent is not reachable: container abc health check is starting`, wantWait: true},
		{name: "unhealthy still answers", state: &container.State{Status: container.StateRunning, Running: true, Health: &container.Health{Status: container.Unhealthy}}, ports: published, wantURL: "http://127.0.0.1:43210"},
		{name: "running without a published port", state: &container.State{Status: container.StateRunning, Running: true}, wantErr: `pool "pool-1" does not expose a harness URL`},
		{name: "healthy", state: &container.State{Status: container.StateRunning, Running: true, Health: &container.Health{Status: container.Healthy}}, ports: published, wantURL: "http://127.0.0.1:43210"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := fakeDaemonDriver(t, container.InspectResponse{
				ID:              "abc",
				State:           tt.state,
				NetworkSettings: &container.NetworkSettings{Ports: tt.ports},
			})
			lease, err := driver.AcquirePoolAgentClient(t.Context(), "pool-1")
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("AcquirePoolAgentClient error = %v, want %q", err, tt.wantErr)
				}
				if got := errors.Is(err, sandbox.ErrPoolNotReachable); got != tt.wantWait {
					t.Fatalf("errors.Is(err, sandbox.ErrPoolNotReachable) = %t, want %t", got, tt.wantWait)
				}
				return
			}
			if err != nil {
				t.Fatalf("AcquirePoolAgentClient: %v", err)
			}
			defer lease.Release()
			if lease.BaseURL != tt.wantURL {
				t.Fatalf("lease base URL = %q, want %q", lease.BaseURL, tt.wantURL)
			}
		})
	}
}

// The control-plane channel is dialed on a lease to an agent its healthcheck
// does not pass yet: the agent answers that check only once the server has
// opened the channel, so a lease refused while the check is starting is
// never handed out, and every new pool container turned unhealthy and was
// repaired just as its agent came up (#2265). A container that is not running
// publishes nothing, and is refused as for any lease.
func TestLocalDriverPoolAgentChannelClientReachesAStartingAgent(t *testing.T) {
	port, ok := network.PortFrom(defaultAgentPort, network.TCP)
	if !ok {
		t.Fatal("invalid agent port")
	}
	published := network.PortMap{port: []network.PortBinding{{HostPort: "43210"}}}
	for _, health := range []container.HealthStatus{container.Starting, container.Unhealthy, container.Healthy} {
		t.Run(string(health), func(t *testing.T) {
			driver := fakeDaemonDriver(t, container.InspectResponse{
				ID:              "abc",
				State:           &container.State{Status: container.StateRunning, Running: true, Health: &container.Health{Status: health}},
				NetworkSettings: &container.NetworkSettings{Ports: published},
			})
			lease, err := driver.AcquirePoolAgentChannelClient(t.Context(), "pool-1")
			if err != nil {
				t.Fatalf("AcquirePoolAgentChannelClient: %v", err)
			}
			defer lease.Release()
			if lease.BaseURL != "http://127.0.0.1:43210" {
				t.Fatalf("lease base URL = %q, want the published agent port", lease.BaseURL)
			}
		})
	}
	t.Run("exited", func(t *testing.T) {
		driver := fakeDaemonDriver(t, container.InspectResponse{ID: "abc", State: &container.State{Status: container.StateExited}})
		_, err := driver.AcquirePoolAgentChannelClient(t.Context(), "pool-1")
		if want := `pool "pool-1": pool agent is not reachable: container abc is exited`; err == nil || err.Error() != want || !errors.Is(err, sandbox.ErrPoolNotReachable) {
			t.Fatalf("AcquirePoolAgentChannelClient error = %v, want %q, not reachable", err, want)
		}
	})
}

// fakeDaemonDriver is a local driver whose daemon answers every container
// inspect with inspect.
func fakeDaemonDriver(t *testing.T, inspect container.InspectResponse) *LocalDriver {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/json") || !strings.Contains(r.URL.Path, "/containers/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(inspect)
	}))
	t.Cleanup(daemon.Close)
	cli, err := client.New(client.WithHost("tcp://" + strings.TrimPrefix(daemon.URL, "http://")))
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return &LocalDriver{client: cli, agentPort: defaultAgentPort}
}

// Check pings the daemon the provider is pointed at: one that answers is ok,
// and one nothing answers at is unreachable, at check and at build alike.
func TestLocalDriverCheckPingsTheDaemon(t *testing.T) {
	if err := fakeDaemonDriver(t, container.InspectResponse{}).Check(t.Context()); err != nil {
		t.Fatalf("check of an answering daemon: %v", err)
	}

	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	cli, err := client.New(client.WithHost("tcp://" + strings.TrimPrefix(gone.URL, "http://")))
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	err = (&LocalDriver{client: cli}).Check(t.Context())
	if !errors.Is(err, sandbox.ErrProviderNotReachable) || errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("check err = %v, want the provider unreachable, and nothing a sandbox call waits on", err)
	}
	// Building the driver pings the same way: a daemon down at build says
	// the same as one down at check.
	if _, err := NewLocalDriver(t.Context(), "tcp://"+strings.TrimPrefix(gone.URL, "http://"), 0); !errors.Is(err, sandbox.ErrProviderNotReachable) || errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("NewLocalDriver err = %v, want the provider unreachable, and nothing a sandbox call waits on", err)
	}
}
