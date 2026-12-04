package dockerworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

type nopDriver struct{}

func (nopDriver) Close() error                { return nil }
func (nopDriver) Check(context.Context) error { return nil }
func (nopDriver) EnsureVM(context.Context, string, VMSpec) (*VMInfo, error) {
	return &VMInfo{ID: "local", Status: sandbox.StatusRunning}, nil
}
func (nopDriver) StopVM(context.Context, string) error   { return nil }
func (nopDriver) DeleteVM(context.Context, string) error { return nil }
func (nopDriver) InspectVM(context.Context, string) (*VMInfo, error) {
	return &VMInfo{ID: "local", Status: sandbox.StatusRunning}, nil
}
func (nopDriver) AcquireDockerClient(context.Context, string) (*DockerClientLease, error) {
	return nil, errors.New("no docker in unit tests")
}
func (nopDriver) AcquirePoolAgentClient(context.Context, string) (*transport.HTTPClientLease, error) {
	return nil, errors.New("no worker agent in unit tests")
}
func (nopDriver) AcquirePoolAgentChannelClient(context.Context, string) (*transport.HTTPClientLease, error) {
	return nil, errors.New("no worker agent in unit tests")
}
func (nopDriver) GuestImageBuildSpec() (GuestImageBuildSpec, error) {
	return GuestImageBuildSpec{}, sandbox.ErrGuestImageBuildUnsupported
}

func (nopDriver) PoolLogs(context.Context, string, sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	return nil, errors.New("no host log in unit tests")
}

type lifecycleDriver struct {
	nopDriver
	status       sandbox.Status
	hostedHere   bool
	stopCalls    int
	deleteCalls  int
	ensureCalled bool
}

func (d *lifecycleDriver) InspectVM(context.Context, string) (*VMInfo, error) {
	return &VMInfo{ID: "local", Status: d.status, HostedHere: d.hostedHere}, nil
}

func (d *lifecycleDriver) StopVM(context.Context, string) error {
	d.stopCalls++
	return nil
}

func (d *lifecycleDriver) DeleteVM(context.Context, string) error {
	d.deleteCalls++
	return nil
}

func (d *lifecycleDriver) EnsureVM(context.Context, string, VMSpec) (*VMInfo, error) {
	d.ensureCalled = true
	return &VMInfo{ID: "local", Status: sandbox.StatusRunning}, nil
}

func newTestEngine(t *testing.T, cfg Config) *Engine {
	t.Helper()
	if cfg.SandboxBaseImage == "" {
		cfg.SandboxBaseImage = "worker-image"
	}
	engine, err := New(cfg, nopDriver{})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return engine
}

// hostStops records each cause a repair said it stopped the pool's host for,
// and whether the new VM had been asked for yet when it said so.
type hostStops struct {
	ensured       func() bool
	causes        []string
	afterEnsureVM bool
}

func (h *hostStops) record(_ context.Context, cause string) {
	h.causes = append(h.causes, cause)
	if h.ensured != nil && h.ensured() {
		h.afterEnsureVM = true
	}
}

func TestRepairStopsUnhealthyVMWithoutDeletingPersistentState(t *testing.T) {
	driver := &lifecycleDriver{status: sandbox.StatusStopped}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stops := &hostStops{ensured: func() bool { return driver.ensureCalled }}
	err = engine.RepairPool(
		ctx,
		nil,
		&model.SandboxProviderInstance{ID: "provider-1"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1"},
		nil,
		"",
		func(context.Context) error { return nil },
		stops.record,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RepairPool error = %v, want canceled after VM lifecycle", err)
	}
	// The VM was replaced before the repair failed: its boxes are stopped
	// all the same, and said so before the new VM was asked for
	// (ADR 26-12-02-200 §1).
	if want := []string{"the pool's VM was stopped"}; !slices.Equal(stops.causes, want) || stops.afterEnsureVM {
		t.Fatalf("host stopped for %q (after EnsureVM: %t), want %q before it", stops.causes, stops.afterEnsureVM, want)
	}
	if driver.stopCalls != 1 || driver.deleteCalls != 0 || !driver.ensureCalled {
		t.Fatalf(
			"lifecycle calls = stop:%d delete:%d ensure:%v, want stop:1 delete:0 ensure:true",
			driver.stopCalls,
			driver.deleteCalls,
			driver.ensureCalled,
		)
	}
}

// A VM the hypervisor calls running can still be a guest nothing answers in —
// storage that never mounted, a kernel wedged — and repair is the only thing
// that would ever restart it, so a silent Docker daemon replaces a VM hosted
// here.
func TestRepairRestartsARunningVMWhoseDockerDoesNotAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver := &lifecycleDriver{status: sandbox.StatusRunning, hostedHere: true}
		engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
		if err != nil {
			t.Fatal(err)
		}
		stops := &hostStops{ensured: func() bool { return driver.ensureCalled }}
		err = engine.RepairPool(
			context.Background(),
			nil,
			&model.SandboxProviderInstance{ID: "provider-1"},
			&model.Pool{ID: "pool-1", ProjectID: "project-1"},
			nil,
			"", nil, stops.record,
		)
		if err == nil || !strings.Contains(err.Error(), "docker daemon not ready") {
			t.Fatalf("RepairPool error = %v, want the rebooted VM's Docker wait to fail", err)
		}
		if want := []string{"the pool's VM did not answer: its Docker daemon did not answer within 15s"}; !slices.Equal(stops.causes, want) || stops.afterEnsureVM {
			t.Fatalf("host stopped for %q (after EnsureVM: %t), want %q before it", stops.causes, stops.afterEnsureVM, want)
		}
		if driver.stopCalls != 1 || driver.deleteCalls != 0 || !driver.ensureCalled {
			t.Fatalf(
				"lifecycle calls = stop:%d delete:%d ensure:%v, want stop:1 delete:0 ensure:true",
				driver.stopCalls,
				driver.deleteCalls,
				driver.ensureCalled,
			)
		}
	})
}

// A daemon behind a network can be silent because of the network — a bad SSH
// key, a firewall — and restarting the VM for that would kill a healthy pool on
// every retry, so a VM not hosted here is left running.
func TestRepairKeepsARunningVMReachedOverANetwork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver := &lifecycleDriver{status: sandbox.StatusRunning}
		engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
		if err != nil {
			t.Fatal(err)
		}
		stops := &hostStops{}
		err = engine.RepairPool(
			context.Background(),
			nil,
			&model.SandboxProviderInstance{ID: "provider-1"},
			&model.Pool{ID: "pool-1", ProjectID: "project-1"},
			nil,
			"", nil, stops.record,
		)
		if err == nil || !strings.Contains(err.Error(), "docker daemon not ready") {
			t.Fatalf("RepairPool error = %v, want the Docker wait to fail", err)
		}
		if len(stops.causes) != 0 {
			t.Fatalf("host stopped for %q, want the VM left running to stop no box", stops.causes)
		}
		if driver.stopCalls != 0 || driver.deleteCalls != 0 || !driver.ensureCalled {
			t.Fatalf(
				"lifecycle calls = stop:%d delete:%d ensure:%v, want stop:0 delete:0 ensure:true",
				driver.stopCalls,
				driver.deleteCalls,
				driver.ensureCalled,
			)
		}
	})
}

// answeringDriver is a running VM whose Docker daemon answers pings and
// nothing else.
type answeringDriver struct {
	lifecycleDriver
	url string
}

func (d *answeringDriver) AcquireDockerClient(context.Context, string) (*DockerClientLease, error) {
	cli, err := testDockerClient(d.url)
	if err != nil {
		return nil, err
	}
	return NewDockerClientLease(cli, DaemonOnThisMachine, func() { _ = cli.Close() }), nil
}

// A VM whose Docker answers keeps running through a repair: the containers and
// images on it survive, and only the pool container is replaced.
func TestRepairKeepsARunningVMWhoseDockerAnswers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if stripDockerAPIVersion(request.URL.Path) == "/_ping" {
			w.Header().Set("Api-Version", "1.51")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "not faked", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	driver := &answeringDriver{lifecycleDriver: lifecycleDriver{status: sandbox.StatusRunning, hostedHere: true}, url: server.URL}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatal(err)
	}
	stops := &hostStops{}
	err = engine.RepairPool(
		context.Background(),
		nil,
		&model.SandboxProviderInstance{ID: "provider-1"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1"},
		nil,
		"", nil, stops.record,
	)
	if err == nil {
		t.Fatal("RepairPool succeeded against a daemon that only answers pings")
	}
	if len(stops.causes) != 0 {
		t.Fatalf("host stopped for %q, want the VM kept running to stop no box", stops.causes)
	}
	if driver.stopCalls != 0 || driver.deleteCalls != 0 || !driver.ensureCalled {
		t.Fatalf(
			"lifecycle calls = stop:%d delete:%d ensure:%v, want stop:0 delete:0 ensure:true",
			driver.stopCalls,
			driver.deleteCalls,
			driver.ensureCalled,
		)
	}
}

// A repair abandoned while it checks the daemon has learned nothing about the
// guest, and must not reboot it on the way out.
func TestRepairCanceledWhileCheckingDockerKeepsTheVM(t *testing.T) {
	driver := &lifecycleDriver{status: sandbox.StatusRunning, hostedHere: true}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stops := &hostStops{}
	err = engine.RepairPool(
		ctx,
		nil,
		&model.SandboxProviderInstance{ID: "provider-1"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1"},
		nil,
		"", nil, stops.record,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RepairPool error = %v, want canceled", err)
	}
	if len(stops.causes) != 0 {
		t.Fatalf("host stopped for %q, want a repair abandoned before the VM to stop no box", stops.causes)
	}
	if driver.stopCalls != 0 || driver.ensureCalled {
		t.Fatalf("lifecycle calls = stop:%d ensure:%v, want neither", driver.stopCalls, driver.ensureCalled)
	}
}

// silentDriver is a running VM hosted here whose Docker daemon takes every
// connection and never says a word on it: a guest wedged in its kernel.
type silentDriver struct {
	lifecycleDriver
}

func (d *silentDriver) AcquireDockerClient(context.Context, string) (*DockerClientLease, error) {
	cli, err := NewDockerClientForDialer(func(context.Context, string, string) (net.Conn, error) {
		conn, _ := net.Pipe()
		return conn, nil
	})
	if err != nil {
		return nil, err
	}
	return NewDockerClientLease(cli, DaemonOnThisMachine, func() { _ = cli.Close() }), nil
}

// A guest wedged in its kernel can accept a connection and never answer it.
// Bringing the pool up must still give up once its readiness budget is spent,
// whatever the caller's context, or the reconciler never reaches repair.
func TestEnsurePoolGivesUpOnADockerDaemonThatNeverAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver := &silentDriver{lifecycleDriver: lifecycleDriver{status: sandbox.StatusRunning, hostedHere: true}}
		engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		err = engine.EnsurePool(
			context.Background(),
			nil,
			&model.SandboxProviderInstance{ID: "provider-1"},
			&model.Pool{ID: "pool-1", ProjectID: "project-1"},
			nil,
			func(context.Context) error { return nil },
		)
		if err == nil || !strings.Contains(err.Error(), "docker daemon not ready") {
			t.Fatalf("EnsurePool error = %v, want docker daemon not ready", err)
		}
		if elapsed := time.Since(start); elapsed > defaultDockerReadyWait {
			t.Fatalf("EnsurePool took %v, want at most %v", elapsed, defaultDockerReadyWait)
		}
	})
}

// refusingDriver is a VM whose Docker socket refuses every connection, and
// which, like the drivers, reports an ended context in place of acquiring.
type refusingDriver struct {
	lifecycleDriver
}

func (d *refusingDriver) AcquireDockerClient(ctx context.Context, _ string) (*DockerClientLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("connection refused")
}

// A daemon that refuses connections is reported by its own error when the
// readiness wait runs out, not by the deadline that ended the wait.
func TestDockerReadyReportsTheDaemonsOwnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine, err := New(Config{SandboxBaseImage: "worker-image"}, &refusingDriver{})
		if err != nil {
			t.Fatal(err)
		}
		for _, timeout := range []time.Duration{dockerAnswerWait, defaultDockerReadyWait, dockerReadyPollDelay / 2} {
			_, _, err := engine.acquireDockerReady(context.Background(), "pool-1", timeout)
			if err == nil || !strings.Contains(err.Error(), "connection refused") || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("acquireDockerReady(%v) error = %v, want the daemon's connection refused", timeout, err)
			}
		}
	})
}

// Repair checks a silent daemon within its short answer wait, restarts the VM,
// and gives the rebooted one its readiness budget, each bounded although the
// caller's context never ends.
func TestRepairRestartsARunningVMWhoseDockerNeverAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver := &silentDriver{lifecycleDriver: lifecycleDriver{status: sandbox.StatusRunning, hostedHere: true}}
		engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		stops := &hostStops{ensured: func() bool { return driver.ensureCalled }}
		err = engine.RepairPool(
			context.Background(),
			nil,
			&model.SandboxProviderInstance{ID: "provider-1"},
			&model.Pool{ID: "pool-1", ProjectID: "project-1"},
			nil,
			"", nil, stops.record,
		)
		if err == nil || !strings.Contains(err.Error(), "docker daemon not ready") {
			t.Fatalf("RepairPool error = %v, want the rebooted VM's Docker wait to fail", err)
		}
		if want := []string{"the pool's VM did not answer: its Docker daemon did not answer within 15s"}; !slices.Equal(stops.causes, want) || stops.afterEnsureVM {
			t.Fatalf("host stopped for %q (after EnsureVM: %t), want %q before it", stops.causes, stops.afterEnsureVM, want)
		}
		if driver.stopCalls != 1 || driver.deleteCalls != 0 || !driver.ensureCalled {
			t.Fatalf(
				"lifecycle calls = stop:%d delete:%d ensure:%v, want stop:1 delete:0 ensure:true",
				driver.stopCalls,
				driver.deleteCalls,
				driver.ensureCalled,
			)
		}
		if elapsed, budget := time.Since(start), dockerAnswerWait+defaultDockerReadyWait; elapsed > budget {
			t.Fatalf("RepairPool took %v, want at most %v", elapsed, budget)
		}
	})
}

func TestNewDefaults(t *testing.T) {
	engine := newTestEngine(t, Config{})
	if engine.cfg.AgentPort != defaultAgentPort {
		t.Fatalf("agentPort = %d", engine.cfg.AgentPort)
	}
	if engine.cfg.DockerSocket != dockerSocketPath {
		t.Fatalf("dockerSocket = %q", engine.cfg.DockerSocket)
	}
	// The pool-agent container always runs systemd as PID 1, so it is
	// privileged unless the caller overrides it.
	if !engine.privileged() {
		t.Fatalf("privileged default = false, want true")
	}
}

func TestNewHonorsPrivilegedOverride(t *testing.T) {
	privileged := false
	engine := newTestEngine(t, Config{Privileged: &privileged})
	if engine.privileged() {
		t.Fatalf("privileged override ignored")
	}
}

// The engine validates the transport URLs it will hand the agent, so a
// misconfigured backend fails at construction rather than at pool boot.
func TestNewRejectsUnusableTransportURLs(t *testing.T) {
	for _, cfg := range []Config{
		{SandboxBaseImage: "worker-image", AgentListenURL: "ftp://nope"},
		{SandboxBaseImage: "worker-image", AgentListenURL: "vsock://2"},
		{SandboxBaseImage: "worker-image", ControlPlaneURL: "ftp://nope"},
	} {
		if _, err := New(cfg, nopDriver{}); err == nil {
			t.Fatalf("New(%#v) succeeded with an unusable transport URL", cfg)
		}
	}
}

// A VSOCK-only pool is now expressed purely as URLs.
func TestNewAcceptsVSOCKTransportURLs(t *testing.T) {
	if _, err := New(Config{
		SandboxBaseImage: "worker-image",
		AgentListenURL:   "vsock://:3002",
		ControlPlaneURL:  "vsock://2:3001",
	}, nopDriver{}); err != nil {
		t.Fatalf("New with VSOCK transport URLs: %v", err)
	}
}

// With no listen URL configured the engine defaults to TCP on the agent port,
// so existing Docker pools keep their published port unchanged.
func TestNewDefaultsAgentListenToTCP(t *testing.T) {
	engine, err := New(Config{SandboxBaseImage: "worker-image", AgentPort: 3002}, nopDriver{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, want := engine.cfg.AgentListenURL, "http://0.0.0.0:3002"; got != want {
		t.Fatalf("default agent listen URL = %q, want %q", got, want)
	}
}

func TestContainerLabelsIdentifyPool(t *testing.T) {
	engine := newTestEngine(t, Config{Labels: map[string]string{"discobox.provider_type": "docker"}})
	labels := engine.containerLabels(
		&model.SandboxProviderInstance{ID: "provider-1"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1"},
	)
	for key, want := range map[string]string{
		LabelManaged:                 "true",
		LabelPoolAgent:               "true",
		agentcontainers.LabelProject: "project-1",
		LabelProviderInstanceID:      "provider-1",
		agentcontainers.LabelPool:    "pool-1",
		"discobox.provider_type":     "docker",
	} {
		if labels[key] != want {
			t.Fatalf("labels[%q] = %q, want %q", key, labels[key], want)
		}
	}
	if labels[LabelPoolConfig] != engine.ConfigRevision() {
		t.Fatalf("config revision label = %q, want %q", labels[LabelPoolConfig], engine.ConfigRevision())
	}
}

func TestContainerMountsBindDockerSocket(t *testing.T) {
	engine := newTestEngine(t, Config{DockerSocket: "/custom/docker.sock"})
	mounts := engine.containerMounts()

	if !hasMountWithReadOnly(mounts, "/custom/docker.sock", dockerSocketPath, false) {
		t.Fatalf("mounts = %#v, missing Docker socket bind mount", mounts)
	}
}

// The host's socket sits at docker.socket's listen path, so the pool's
// container masks the unit the sandbox base image enables.
func TestContainerMountsMaskDockerSocketUnit(t *testing.T) {
	engine := newTestEngine(t, Config{})
	mounts := engine.containerMounts()

	if !hasMountWithReadOnly(mounts, "/dev/null", dockerSocketUnitPath, true) {
		t.Fatalf("mounts = %#v, missing /dev/null mask over %s", mounts, dockerSocketUnitPath)
	}
}

func TestContainerMountsBindConfiguredHostMounts(t *testing.T) {
	engine := newTestEngine(t, Config{HostMounts: []HostMount{
		{Source: "/home", ReadOnly: true},
		{Source: "/Users", ReadOnly: true},
	}})
	mounts := engine.containerMounts()

	if !hasMountWithReadOnly(mounts, "/home", "/host/home", true) {
		t.Fatalf("mounts = %#v, missing readonly /home host mount", mounts)
	}
	if !hasMountWithReadOnly(mounts, "/Users", "/host/Users", true) {
		t.Fatalf("mounts = %#v, missing readonly /Users host mount", mounts)
	}
}

// Every state tree is bound at the very path the container addresses it by, so
// code inside the pool never has to know where the host keeps it.
func TestContainerMountsBindEveryStateTreeAtItsContainerPath(t *testing.T) {
	engine := newTestEngine(t, Config{})
	mounts := engine.containerMounts()

	for _, tree := range layout.Container().MountRoots() {
		if !hasMountWithReadOnly(mounts, tree, tree, false) {
			t.Fatalf("mounts = %#v, missing bind mount for state tree %q", mounts, tree)
		}
		m := findMount(mounts, tree, tree)
		if m == nil || m.BindOptions == nil || !m.BindOptions.CreateMountpoint {
			t.Fatalf("mounts = %#v, state tree %q should create its mountpoint", mounts, tree)
		}
	}
}

// A driver whose daemon keeps state somewhere else relocates only the host
// side; the container path is unchanged.
func TestContainerMountsRelocateOnlyTheHostSideOfStateTrees(t *testing.T) {
	engine := newTestEngine(t, Config{HostStateRoot: "/var/lib/docker/discobox"})
	mounts := engine.containerMounts()

	for _, tree := range layout.Container().MountRoots() {
		host := "/var/lib/docker/discobox" + strings.TrimPrefix(tree, layout.ContainerRoot)
		if !hasMountWithReadOnly(mounts, host, tree, false) {
			t.Fatalf("mounts = %#v, state tree %q should bind from %q", mounts, tree, host)
		}
	}
}

func TestConfiguredDockerSocketIsSeparateFromHostMountTargeting(t *testing.T) {
	engine := newTestEngine(t, Config{
		DockerSocket: "/run/user/1000/docker.sock",
		HostMounts:   []HostMount{{Source: dockerSocketPath}},
	})
	mounts := engine.containerMounts()

	if !hasMountWithReadOnly(mounts, "/run/user/1000/docker.sock", dockerSocketPath, false) {
		t.Fatalf("mounts = %#v, missing configured Docker socket bind", mounts)
	}
	if !hasMountWithReadOnly(mounts, dockerSocketPath, "/host/var/run/docker.sock", false) {
		t.Fatalf("mounts = %#v, hostMounts Docker socket path should still mount under /host", mounts)
	}
}

// A pool container mounts no volume at all: no daemon runs in it (its agent
// drives the hosting daemon through the bound socket, and BuildKit keeps its
// state in the cache tree), and Discobox state is bound, not a volume.
func TestContainerMountsHaveNoVolume(t *testing.T) {
	engine := newTestEngine(t, Config{})
	mounts := engine.containerMounts()
	for _, m := range mounts {
		if m.Type == mount.TypeVolume {
			t.Fatalf("mounts = %#v, want no volume; %s is one", mounts, m.Target)
		}
		if m.Target == "/var/lib/docker" {
			t.Fatalf("mounts = %#v, nothing in a pool container uses /var/lib/docker", mounts)
		}
	}
}

func TestHostMountsAreNormalized(t *testing.T) {
	engine := newTestEngine(t, Config{HostMounts: []HostMount{
		{Source: "relative", ReadOnly: true},
		{Source: "/home/../home/", ReadOnly: true},
		{Source: "/home", ReadOnly: false},
	}})

	if len(engine.cfg.HostMounts) != 1 {
		t.Fatalf("host mounts = %#v, want one normalized mount", engine.cfg.HostMounts)
	}
	if engine.cfg.HostMounts[0].Source != "/home" || !engine.cfg.HostMounts[0].ReadOnly {
		t.Fatalf("host mount = %#v, want readonly /home", engine.cfg.HostMounts[0])
	}
}

func TestHostMountJSONAcceptsDockerStyleStrings(t *testing.T) {
	var mounts []HostMount
	if err := json.Unmarshal([]byte(`["/home:ro","/var/lib/discobox:rw","/var/run/docker.sock"]`), &mounts); err != nil {
		t.Fatalf("decode host mounts: %v", err)
	}
	engine := newTestEngine(t, Config{HostMounts: mounts})
	containerMounts := engine.containerMounts()

	if !hasMountWithReadOnly(containerMounts, "/home", "/host/home", true) {
		t.Fatalf("mounts = %#v, missing readonly /home mount", containerMounts)
	}
	if !hasMountWithReadOnly(containerMounts, "/var/lib/discobox", "/host/var/lib/discobox", false) {
		t.Fatalf("mounts = %#v, missing read-write /var/lib/discobox mount", containerMounts)
	}
	if !hasMountWithReadOnly(containerMounts, dockerSocketPath, "/host/var/run/docker.sock", false) {
		t.Fatalf("mounts = %#v, missing read-write host mount for Docker socket path", containerMounts)
	}

	data, err := json.Marshal([]HostMount{{Source: "/home", ReadOnly: true}, {Source: dockerSocketPath}})
	if err != nil {
		t.Fatalf("encode host mounts: %v", err)
	}
	if string(data) != `["/home:ro","/var/run/docker.sock:rw"]` {
		t.Fatalf("encoded host mounts = %s, want [\"/home:ro\",\"/var/run/docker.sock:rw\"]", data)
	}
}

func TestContainerNameUsesPoolID(t *testing.T) {
	if got := ContainerName("worker:one"); got != "discobox-vm-worker-one" {
		t.Fatalf("container name = %q", got)
	}
	if got := ContainerName(""); got != "discobox-vm-vm" {
		t.Fatalf("fallback container name = %q", got)
	}
}

func TestScopedVolumeNames(t *testing.T) {
	if got := legacyPoolVolumeName("worker:one"); got != "discobox-pool-worker-one-docker" {
		t.Fatalf("pool volume name = %q", got)
	}
	if got := projectScopedVolumeName("project:one", "discobox"); got != "discobox-project-project-one-discobox" {
		t.Fatalf("project volume name = %q", got)
	}
	if got := legacyPoolVolumeName(""); got != "discobox-pool-unknown-docker" {
		t.Fatalf("worker fallback volume name = %q", got)
	}
}

func TestConfigRevisionChangesWithContainerConfig(t *testing.T) {
	base := newTestEngine(t, Config{})
	if base.ConfigRevision() == "" {
		t.Fatalf("config revision is empty")
	}
	withMount := newTestEngine(t, Config{HostMounts: []HostMount{{Source: "/home", ReadOnly: true}}})
	if base.ConfigRevision() == withMount.ConfigRevision() {
		t.Fatalf("config revision did not change after host mount change")
	}
	withImage := newTestEngine(t, Config{SandboxBaseImage: "other-image"})
	if base.ConfigRevision() == withImage.ConfigRevision() {
		t.Fatalf("config revision did not change after image change")
	}
}

func TestShouldRemoveExistingContainerDetectsDrift(t *testing.T) {
	existing := container.InspectResponse{
		Config: &container.Config{
			Image:  "worker-image",
			Labels: map[string]string{LabelPoolConfig: "old"},
		},
		State: &container.State{Running: true},
	}
	desired := map[string]string{LabelPoolAgent: "true", LabelPoolConfig: "new"}

	if !shouldRemoveExistingContainer(existing, "worker-image", desired) {
		t.Fatalf("shouldRemoveExistingContainer = false, want true for stale worker config")
	}
	existing.Config.Labels[LabelPoolConfig] = "new"
	existing.Config.Labels[LabelPoolAgent] = "true"
	if shouldRemoveExistingContainer(existing, "worker-image", desired) {
		t.Fatalf("shouldRemoveExistingContainer = true, want false for matching config")
	}
	// Stopped is not drift: whether a stopped container is started or rebuilt
	// is ensurePoolContainer's to decide (ADR 26-11-17-503 §1).
	existing.State.Running = false
	if shouldRemoveExistingContainer(existing, "worker-image", desired) {
		t.Fatalf("shouldRemoveExistingContainer = true, want false for a stopped container that has not drifted")
	}
}

func TestShouldReconcileWorkerContainer(t *testing.T) {
	engine := newTestEngine(t, Config{})
	if engine.ShouldReconcileWorkerContainer("worker-image", map[string]string{LabelPoolConfig: engine.ConfigRevision()}) {
		t.Fatalf("ShouldReconcileWorkerContainer = true, want false for matching container")
	}
	if !engine.ShouldReconcileWorkerContainer("other-image", map[string]string{LabelPoolConfig: engine.ConfigRevision()}) {
		t.Fatalf("ShouldReconcileWorkerContainer = false, want true for image drift")
	}
	if !engine.ShouldReconcileWorkerContainer("worker-image", map[string]string{LabelPoolConfig: "old"}) {
		t.Fatalf("ShouldReconcileWorkerContainer = false, want true for config drift")
	}
}

func TestDecodeRuntimeState(t *testing.T) {
	if _, err := DecodeRuntimeState(nil); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("empty state error = %v, want ErrNotFound", err)
	}
	if _, err := DecodeRuntimeState([]byte(`{}`)); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("identity-less state error = %v, want ErrNotFound", err)
	}
	state, err := DecodeRuntimeState([]byte(`{"instanceId":"vm-1","containerId":"container-1"}`))
	if err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if state.InstanceID != "vm-1" || state.ContainerID != "container-1" {
		t.Fatalf("state = %#v", state)
	}
}

func TestContainerReadyErrorTreatsRunningWithoutHealthcheckAsReady(t *testing.T) {
	inspect := container.InspectResponse{
		ID:    "1234567890abcdef",
		State: &container.State{Running: true},
	}
	if err := containerReadyError(inspect); err != nil {
		t.Fatalf("ready error = %v", err)
	}
	if containerHasHealth(inspect) {
		t.Fatalf("containerHasHealth = true")
	}
}

func TestContainerReadyErrorReportsHealthStates(t *testing.T) {
	starting := container.InspectResponse{
		ID:    "1234567890abcdef",
		State: &container.State{Running: true, Health: &container.Health{Status: "starting"}},
	}
	if err := containerReadyError(starting); err == nil || !strings.Contains(err.Error(), "starting") {
		t.Fatalf("starting error = %v", err)
	}
	if !containerHealthStarting(starting) {
		t.Fatalf("containerHealthStarting = false")
	}

	unhealthy := container.InspectResponse{
		ID: "1234567890abcdef",
		State: &container.State{
			Running: true,
			Health: &container.Health{
				Status: "unhealthy",
				Log:    []*container.HealthcheckResult{{Output: "harness did not answer\n"}},
			},
		},
	}
	err := containerReadyError(unhealthy)
	if err == nil || !strings.Contains(err.Error(), "harness did not answer") {
		t.Fatalf("unhealthy error = %v", err)
	}
}

func TestContainerReadyErrorReportsStoppedContainer(t *testing.T) {
	err := containerReadyError(container.InspectResponse{
		ID:    "1234567890abcdef",
		State: &container.State{Status: "exited", Error: "process failed"},
	})
	if err == nil || err.Error() != "process failed" {
		t.Fatalf("stopped error = %v", err)
	}
}

func hasMountWithReadOnly(mounts []mount.Mount, source, target string, readOnly bool) bool {
	for _, m := range mounts {
		if m.Type == mount.TypeBind && m.Source == source && m.Target == target && m.ReadOnly == readOnly {
			return true
		}
	}
	return false
}

func findMount(mounts []mount.Mount, source, target string) *mount.Mount {
	for _, m := range mounts {
		if m.Type == mount.TypeBind && m.Source == source && m.Target == target {
			return &m
		}
	}
	return nil
}

// deadDaemonDriver owns a VM whose Docker daemon cannot be reached: a guest
// that booted but never brought dockerd up, which is the case the pool host
// console exists for.
type deadDaemonDriver struct {
	nopDriver
	deleteCalls int
}

func (d *deadDaemonDriver) AcquireDockerClient(context.Context, string) (*DockerClientLease, error) {
	cli, err := NewDockerClientForHost("unix:///nonexistent/discobox-dead-daemon.sock")
	if err != nil {
		return nil, err
	}
	return NewDockerClientLease(cli, DaemonOnThisMachine, func() { _ = cli.Close() }), nil
}

func (d *deadDaemonDriver) DeleteVM(context.Context, string) error {
	d.deleteCalls++
	return nil
}

// refusingDaemonDriver reaches a daemon that answers and then refuses.
type refusingDaemonDriver struct {
	nopDriver
	host        string
	deleteCalls int
}

func (d *refusingDaemonDriver) AcquireDockerClient(context.Context, string) (*DockerClientLease, error) {
	// Built the way the other daemon fakes here are, so the client talks plain
	// HTTP to the test server instead of negotiating TLS.
	cli, err := testDockerClient(d.host)
	if err != nil {
		return nil, err
	}
	return NewDockerClientLease(cli, DaemonOnThisMachine, func() { _ = cli.Close() }), nil
}

func (d *refusingDaemonDriver) DeleteVM(context.Context, string) error {
	d.deleteCalls++
	return nil
}

// A pool whose daemon cannot be reached must still delete. Nothing about
// retrying makes a daemon reachable, so refusing here strands the pool row and
// its disks forever. Skipping the removal leaks nothing on a VM backend, the
// only kind that tolerates it: DeleteVM destroys the guest and everything in
// it.
func TestRemovePoolDeletesTheVMWhenItsDaemonIsUnreachable(t *testing.T) {
	driver := &deadDaemonDriver{}
	engine, err := New(Config{SandboxBaseImage: "worker-image", DedicatedDaemon: true}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pool := &model.Pool{ID: "pool-1", Ready: true, Schedulable: true, Degraded: true}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, pool); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	if driver.deleteCalls != 1 {
		t.Errorf("DeleteVM calls = %d, want 1", driver.deleteCalls)
	}
	if pool.Ready || pool.Schedulable || pool.Degraded {
		t.Errorf("pool runtime flags survived removal: %+v", pool)
	}
	if pool.RuntimeState != nil {
		t.Error("pool runtime state survived removal")
	}
}

// A daemon shared with other pools is not skipped when it cannot be reached:
// DeleteVM is a no-op there, so the agent's containers would be left running
// with nothing to remove them. The delete fails, and the reconciler retries it
// until the daemon is back (ADR 26-11-19-441).
func TestRemovePoolFailsWhenASharedDaemonIsUnreachable(t *testing.T) {
	driver := &deadDaemonDriver{}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pool := &model.Pool{ID: "pool-1", ProjectID: "prj", Ready: true}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, pool); err == nil {
		t.Fatal("RemovePool succeeded without reaching the shared daemon")
	}
	if driver.deleteCalls != 0 {
		t.Errorf("DeleteVM calls = %d, want 0", driver.deleteCalls)
	}
	if !pool.Ready {
		t.Error("a failed removal cleared the pool's runtime flags")
	}
}

// stoppedVMDriver has a VM that is stopped with its disks — a libkrun guest
// after its server restarted — so there is no daemon to reach at all.
type stoppedVMDriver struct {
	nopDriver
	deleteCalls int
}

func (d *stoppedVMDriver) InspectVM(context.Context, string) (*VMInfo, error) {
	return &VMInfo{ID: "vm-1", Status: sandbox.StatusStopped, HostedHere: true}, nil
}

func (d *stoppedVMDriver) AcquireDockerClient(_ context.Context, poolID string) (*DockerClientLease, error) {
	return nil, fmt.Errorf("VM %s: %w", poolID, sandbox.ErrNotFound)
}

func (d *stoppedVMDriver) DeleteVM(context.Context, string) error {
	d.deleteCalls++
	return nil
}

// A pool whose VM is stopped deletes too: its containers are in the guest
// DeleteVM destroys, and no retry starts the VM to reach them first.
func TestRemovePoolDeletesAStoppedVM(t *testing.T) {
	driver := &stoppedVMDriver{}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1"}); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	if driver.deleteCalls != 1 {
		t.Errorf("DeleteVM calls = %d, want 1", driver.deleteCalls)
	}
}

// A daemon that answers and refuses is reporting something a retry can fix, so
// that error must keep driving the reconcile rather than being swallowed
// alongside the unreachable case.
func TestRemovePoolSurfacesAReachableDaemonsFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"device or resource busy"}`))
	}))
	t.Cleanup(server.Close)

	driver := &refusingDaemonDriver{host: server.URL}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pool := &model.Pool{ID: "pool-1"}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, pool); err == nil {
		t.Fatal("RemovePool succeeded against a daemon that refused the removal")
	}
	if driver.deleteCalls != 0 {
		t.Errorf("DeleteVM was called %d times despite a live daemon refusing", driver.deleteCalls)
	}
}

// Removing a pool removes the named volume that holds its inner Docker store.
// ContainerRemove's RemoveVolumes drops only anonymous volumes, and on the
// local Docker driver DeleteVM is a no-op, so nothing else ever would.
func TestRemovePoolRemovesItsInnerDockerVolume(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deleted = append(deleted, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json") {
			// The pool's console containers: none left behind.
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	t.Cleanup(server.Close)

	driver := &refusingDaemonDriver{host: server.URL}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1"}); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := "/volumes/" + legacyPoolVolumeName("pool-1")
	for _, p := range deleted {
		if strings.HasSuffix(p, want) {
			return
		}
	}
	t.Fatalf("RemovePool never removed volume %s; DELETE requests: %v", legacyPoolVolumeName("pool-1"), deleted)
}

// poolRemovalDaemon fakes a shared daemon holding one running pool container,
// and records each request RemovePool makes, in order.
type poolRemovalDaemon struct {
	// noPoolContainer is a daemon whose pool container is already gone, as
	// after a retry, holding the configured image instead.
	noPoolContainer bool
	// containers is the body of a container listing, none when empty.
	containers string
	// refuseRemove is the ID of a container whose removal the daemon
	// refuses.
	refuseRemove string

	mu       sync.Mutex
	requests []string
	created  *struct {
		container.Config
		HostConfig container.HostConfig
	}
}

func (d *poolRemovalDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := stripDockerAPIVersion(r.URL.Path)
	d.mu.Lock()
	d.requests = append(d.requests, r.Method+" "+path)
	d.mu.Unlock()
	switch {
	case d.noPoolContainer && r.Method == http.MethodGet && path == "/images/worker-image/json":
		_, _ = w.Write([]byte(`{"Id":"sha256:worker-image"}`))
	case !d.noPoolContainer && r.Method == http.MethodGet && path == "/containers/"+ContainerName("pool-1")+"/json":
		_, _ = w.Write([]byte(`{"Id":"pool-container","Image":"sha256:pool-image","State":{"Running":true}}`))
	case r.Method == http.MethodPost && path == "/containers/create":
		var body struct {
			container.Config
			HostConfig container.HostConfig
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		d.created = &body
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"state-removal"}`))
	case r.Method == http.MethodPost && path == "/containers/state-removal/wait":
		_, _ = w.Write([]byte(`{"StatusCode":0}`))
	case r.Method == http.MethodGet && path == "/containers/json" && strings.Contains(r.URL.Query().Get("filters"), LabelPoolConsole):
		// The pool's console containers: none left behind.
		_, _ = w.Write([]byte(`[]`))
	case r.Method == http.MethodGet && path == "/containers/json":
		w.Header().Set("Content-Type", "application/json")
		if d.containers == "" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(d.containers))
	case d.refuseRemove != "" && r.Method == http.MethodDelete && path == "/containers/"+d.refuseRemove:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"device or resource busy"}`))
	case r.Method == http.MethodPost || r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}
}

func (d *poolRemovalDaemon) index(request string) int {
	for i, got := range d.requests {
		if got == request {
			return i
		}
	}
	return -1
}

// On a daemon shared with other pools, nothing removes a deleted pool's state
// trees but RemovePool: the agent's reaper of unknown pools runs only in a live
// agent of the same project, and none reaps identity keys. They are removed by
// a container on the pool's own image, after the pool's agent is stopped and
// before its container goes.
func TestRemovePoolRemovesItsStateTreesOnASharedDaemon(t *testing.T) {
	daemon := &poolRemovalDaemon{}
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)

	engine, err := New(Config{SandboxBaseImage: "worker-image", HostStateRoot: "/srv/discobox"}, &refusingDaemonDriver{host: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1", ProjectID: "prj"}); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.created == nil {
		t.Fatalf("no state removal container was created; requests: %v", daemon.requests)
	}
	state := layout.Container()
	if daemon.created.Image != "sha256:pool-image" {
		t.Errorf("state removal image = %q, want the pool container's own image", daemon.created.Image)
	}
	got := append(append([]string{}, daemon.created.Entrypoint...), daemon.created.Cmd...)
	want := append([]string{"rm", "-rf", "--"}, state.PoolTrees("prj", "pool-1")...)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("state removal runs %q, want %q", got, want)
	}
	for _, tree := range state.MountRoots() {
		source := "/srv/discobox" + strings.TrimPrefix(tree, layout.ContainerRoot)
		found := false
		for _, m := range daemon.created.HostConfig.Mounts {
			found = found || m.Type == mount.TypeBind && m.Source == source && m.Target == tree
		}
		if !found {
			t.Errorf("state removal does not mount %s at %s; mounts: %+v", source, tree, daemon.created.HostConfig.Mounts)
		}
	}
	stop := daemon.index("POST /containers/pool-container/stop")
	create := daemon.index("POST /containers/create")
	wait := daemon.index("POST /containers/state-removal/wait")
	remove := daemon.index("DELETE /containers/" + ContainerName("pool-1"))
	volume := daemon.index("DELETE /volumes/" + legacyPoolVolumeName("pool-1"))
	if stop < 0 || create < stop || wait < create || remove < wait || volume < remove {
		t.Errorf("want stop < create < wait < remove container < remove volume, got %d %d %d %d %d; requests: %v", stop, create, wait, remove, volume, daemon.requests)
	}
}

// agentContainers is a shared daemon's listing for project prj: pool-1's
// sandbox and snapshot build, a sibling pool's of each, and a container that
// carries pool-1's labels but is of no kind its agent makes. The daemon's own
// label filter is not faked, so the engine sees every one of them.
const agentContainers = `[
	{"Id":"sandbox-1","Names":["/sandbox-1"],"State":"running","Labels":{"discobox.sandbox.managed":"true","discobox.project_id":"prj","discobox.pool_id":"pool-1"}},
	{"Id":"build-1","Names":["/discobox-snapshot-pool-1-abc"],"State":"exited","Labels":{"discobox.project_id":"prj","discobox.pool_id":"pool-1"}},
	{"Id":"sandbox-2","Names":["/sandbox-2"],"State":"running","Labels":{"discobox.sandbox.managed":"true","discobox.project_id":"prj","discobox.pool_id":"pool-2"}},
	{"Id":"build-2","Names":["/discobox-snapshot-pool-2-abc"],"State":"running","Labels":{"discobox.project_id":"prj","discobox.pool_id":"pool-2"}},
	{"Id":"other-1","Names":["/someone-elses"],"State":"running","Labels":{"discobox.project_id":"prj","discobox.pool_id":"pool-1"}},
	{"Id":"other-project","Names":["/discobox-snapshot-pool-1-abc2"],"State":"running","Labels":{"discobox.project_id":"prj-2","discobox.pool_id":"pool-1"}}
]`

// On a daemon shared with other pools, deleting a pool removes the sandbox and
// snapshot build containers its agent made, whether or not any agent of the
// project is alive: nothing else would for a project's last pool (#1404). Its
// agent is stopped first, so it starts nothing more, and they go before the
// state trees they bind and the network they are on. A sibling pool's
// containers, and a container of no agent kind, stay.
func TestRemovePoolRemovesItsAgentContainersOnASharedDaemon(t *testing.T) {
	daemon := &poolRemovalDaemon{containers: agentContainers}
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)

	engine, err := New(Config{SandboxBaseImage: "worker-image"}, &refusingDaemonDriver{host: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1", ProjectID: "prj"}); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	stop := daemon.index("POST /containers/pool-container/stop")
	sandbox := daemon.index("DELETE /containers/sandbox-1")
	build := daemon.index("DELETE /containers/build-1")
	trees := daemon.index("POST /containers/create")
	network := daemon.index("GET /networks/" + proxyagent.SandboxNetworkName("pool-1"))
	if stop < 0 || sandbox < stop || build < stop || trees < sandbox || trees < build || network < trees {
		t.Errorf("want stop < remove sandbox, build < state removal < network, got %d %d %d %d %d; requests: %v", stop, sandbox, build, trees, network, daemon.requests)
	}
	for _, kept := range []string{"sandbox-2", "build-2", "other-1", "other-project"} {
		if daemon.index("DELETE /containers/"+kept) >= 0 {
			t.Errorf("RemovePool removed %s, which is not pool-1's agent's; requests: %v", kept, daemon.requests)
		}
	}
}

// A removal the shared daemon refuses fails the delete, before the trees and
// runtime go, so the reconciler's retry repeats the cleanup.
func TestRemovePoolFailsWhenAnAgentContainerCannotBeRemoved(t *testing.T) {
	daemon := &poolRemovalDaemon{containers: agentContainers, refuseRemove: "build-1"}
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)

	driver := &refusingDaemonDriver{host: server.URL}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1", ProjectID: "prj"}); err == nil {
		t.Fatal("RemovePool succeeded although a snapshot build was left")
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.index("DELETE /containers/sandbox-1") < 0 {
		t.Errorf("one refused removal stopped the others; requests: %v", daemon.requests)
	}
	if daemon.created != nil || daemon.index("DELETE /containers/"+ContainerName("pool-1")) >= 0 {
		t.Errorf("the trees or pool container went although a build was left; requests: %v", daemon.requests)
	}
	if driver.deleteCalls != 0 {
		t.Errorf("DeleteVM calls = %d, want 0", driver.deleteCalls)
	}
}

func TestRemovePoolRemovesItsSnapshotBuildContainer(t *testing.T) {
	const poolID = "pool-1"
	const buildName = "discobox-snapshot-pool-1-build"
	const buildID = "build-container"
	var buildRemoved sync.Once
	removed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			select {
			case <-removed:
				_, _ = w.Write([]byte(`[]`))
			default:
				_, _ = w.Write([]byte(`[{"Id":"build-container","Names":["/discobox-snapshot-pool-1-build"],"State":"running","Labels":{"discobox.pool_id":"pool-1","discobox.project_id":"project-1"}}]`))
			}
		case r.Method == http.MethodDelete && (strings.HasSuffix(r.URL.Path, "/containers/"+buildID) ||
			strings.HasSuffix(r.URL.Path, "/containers/"+buildName)):
			buildRemoved.Do(func() { close(removed) })
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	t.Cleanup(server.Close)

	driver := &refusingDaemonDriver{host: server.URL}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	project := &model.Project{ID: "project-1"}
	pool := &model.Pool{ID: poolID, ProjectID: project.ID}
	if err := engine.RemovePool(t.Context(), project, &model.SandboxProviderInstance{}, pool); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	select {
	case <-removed:
	default:
		t.Fatalf("pool %s was removed but snapshot build container %s is still running", poolID, buildName)
	}
}

// With the pool container already gone, as on a retry, the trees are removed
// with the image the engine would launch that is on the daemon, never pulled.
func TestRemovePoolRemovesTheTreesWithALocalImageWhenItsContainerIsGone(t *testing.T) {
	daemon := &poolRemovalDaemon{noPoolContainer: true}
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)

	engine, err := New(Config{SandboxBaseImage: "worker-image"}, &refusingDaemonDriver{host: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1", ProjectID: "prj"}); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.created == nil || daemon.created.Image != "worker-image" {
		t.Fatalf("state removal container = %+v, want one on worker-image; requests: %v", daemon.created, daemon.requests)
	}
	for _, request := range daemon.requests {
		if strings.Contains(request, "/images/create") {
			t.Errorf("RemovePool pulled an image: %s", request)
		}
	}
}

// A pool on its own VM's daemon keeps its trees on the disk DeleteVM destroys,
// so no state removal container runs there.
func TestRemovePoolLeavesTheTreesOfADedicatedDaemonToDeleteVM(t *testing.T) {
	daemon := &poolRemovalDaemon{}
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)

	driver := &refusingDaemonDriver{host: server.URL}
	engine, err := New(Config{SandboxBaseImage: "worker-image", DedicatedDaemon: true}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1", ProjectID: "prj"}); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.created != nil {
		t.Errorf("a state removal container ran on a dedicated daemon; requests: %v", daemon.requests)
	}
	if driver.deleteCalls != 1 {
		t.Errorf("DeleteVM calls = %d, want 1", driver.deleteCalls)
	}
}

// A state removal that fails keeps the pool's container, so the retry the
// error drives still has the image to run on.
func TestRemovePoolKeepsThePoolContainerWhenItsTreesCannotBeRemoved(t *testing.T) {
	daemon := &poolRemovalDaemon{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/state-removal/wait") {
			_, _ = w.Write([]byte(`{"StatusCode":1}`))
			return
		}
		daemon.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	driver := &refusingDaemonDriver{host: server.URL}
	engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := engine.RemovePool(t.Context(), &model.Project{}, &model.SandboxProviderInstance{}, &model.Pool{ID: "pool-1", ProjectID: "prj"}); err == nil {
		t.Fatal("RemovePool succeeded although its state trees were not removed")
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.index("DELETE /containers/"+ContainerName("pool-1")) >= 0 {
		t.Errorf("the pool container was removed although its trees were not; requests: %v", daemon.requests)
	}
	if driver.deleteCalls != 0 {
		t.Errorf("DeleteVM calls = %d, want 0", driver.deleteCalls)
	}
}

// The pool's size is for the VM layer, so it has to reach the driver: a driver
// that runs one VM per pool sizes that VM from it.
func TestVMSpecCarriesThePoolSize(t *testing.T) {
	engine := newTestEngine(t, Config{})
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1"}
	pool.CPUVCPUs = 3.5
	pool.MemoryBytes = 6 << 30
	spec := engine.vmSpec(&model.SandboxProviderInstance{ID: "provider-1"}, pool)
	if spec.CPUVCPUs != 3.5 || spec.MemoryBytes != 6<<30 {
		t.Fatalf("VMSpec size = %v vCPUs, %d bytes; want the pool's 3.5 vCPUs and %d bytes", spec.CPUVCPUs, spec.MemoryBytes, int64(6<<30))
	}
}

func (nopDriver) PoolOutbound(_ context.Context, _ string, r pooloutbound.Resolved) (pooloutbound.Delivery, error) {
	return pooloutbound.Delivery{Runtime: r, AppliedRevision: r.Revision()}, nil
}

// agentDriver answers AcquirePoolAgentClient with err.
type agentDriver struct {
	nopDriver
	err error
}

func (d agentDriver) AcquirePoolAgentClient(context.Context, string) (*transport.HTTPClientLease, error) {
	return nil, d.err
}

// A pool whose host the driver cannot find (its container removed for a
// replacement, its VM not started yet by a new server) is a pool the reconciler
// brings back, not a sandbox with no runtime: the first start after an upgrade
// waits for it rather than being told to repair the sandbox (#893). Any other
// driver error is passed on as it is.
func TestAcquirePoolAgentClientReportsAMissingHostAsNotReachable(t *testing.T) {
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1"}
	for _, tt := range []struct {
		name      string
		driverErr error
		wantWait  bool
	}{
		{name: "no host", driverErr: fmt.Errorf("pool container: %w", sandbox.ErrNotFound), wantWait: true},
		{name: "host coming up", driverErr: fmt.Errorf("%w: container abc is created", sandbox.ErrPoolNotReachable), wantWait: true},
		{name: "other", driverErr: errors.New("pool does not expose a harness URL")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			engine, err := New(Config{SandboxBaseImage: "worker-image"}, agentDriver{err: tt.driverErr})
			if err != nil {
				t.Fatal(err)
			}
			_, err = engine.AcquirePoolAgentClient(t.Context(), pool)
			if err == nil {
				t.Fatal("AcquirePoolAgentClient succeeded")
			}
			if got := errors.Is(err, sandbox.ErrPoolNotReachable); got != tt.wantWait {
				t.Fatalf("errors.Is(%v, ErrPoolNotReachable) = %t, want %t", err, got, tt.wantWait)
			}
			if errors.Is(err, sandbox.ErrNotFound) {
				t.Fatalf("error %v still reads as the sandbox not found", err)
			}
		})
	}
}

// slowDockerDriver is a running VM whose Docker daemon refuses the first
// refusals connections, as one does while its guest boots, and then answers.
// started is whether EnsureVM says it started the VM.
type slowDockerDriver struct {
	lifecycleDriver
	url      string
	refusals int
	started  bool
}

func (d *slowDockerDriver) EnsureVM(context.Context, string, VMSpec) (*VMInfo, error) {
	return &VMInfo{ID: "local", Status: sandbox.StatusRunning, Started: d.started}, nil
}

func (d *slowDockerDriver) AcquireDockerClient(context.Context, string) (*DockerClientLease, error) {
	if d.refusals > 0 {
		d.refusals--
		return nil, errors.New("connection refused")
	}
	cli, err := testDockerClient(d.url)
	if err != nil {
		return nil, err
	}
	return NewDockerClientLease(cli, DaemonOnThisMachine, func() { _ = cli.Close() }), nil
}

// A pass that starts the pool's VM, or waits for its Docker daemon, is
// bringing its host up, so the log says when its VM ran and when Docker
// answered, at info; a pass that does neither is a re-check, and says neither
// at info.
func TestEnsurePoolLogsTheHostStepsOfAHostComingUp(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if stripDockerAPIVersion(request.URL.Path) == "/_ping" {
			w.Header().Set("Api-Version", "1.51")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "not faked", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, tc := range []struct {
		refusals int
		started  bool
		info     bool
	}{{refusals: 1, info: true}, {started: true, info: true}, {info: false}} {
		var logged bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo})))
		driver := &slowDockerDriver{lifecycleDriver: lifecycleDriver{status: sandbox.StatusRunning, hostedHere: true}, url: server.URL, refusals: tc.refusals, started: tc.started}
		engine, err := New(Config{SandboxBaseImage: "worker-image"}, driver)
		if err != nil {
			t.Fatal(err)
		}
		// The fake daemon answers only pings, so the pass fails after them.
		_ = engine.EnsurePool(context.Background(), nil, &model.SandboxProviderInstance{ID: "provider-1"},
			&model.Pool{ID: "pool-1", ProjectID: "project-1"}, nil, func(context.Context) error { return nil })

		for _, msg := range []string{`msg="the pool's VM is running" pool=pool-1 duration=`, `msg="the pool's Docker daemon is ready" pool=pool-1 duration=`} {
			if got := strings.Contains(logged.String(), "level=INFO "+msg); got != tc.info {
				t.Errorf("refusals %d, started %v: %s logged at info = %v, want %v; log:\n%s", tc.refusals, tc.started, msg, got, tc.info, logged.String())
			}
		}
	}
}

// fetchingDriver is a VM driver whose EnsureVM fetches its guest image first,
// reporting the fetch from inside the call as the vz and libkrun drivers do.
type fetchingDriver struct {
	lifecycleDriver
	progress sandbox.PoolProgressReporter
}

func (d *fetchingDriver) EnsureVM(ctx context.Context, poolID string, _ VMSpec) (*VMInfo, error) {
	d.ensureCalled = true
	d.progress.Report(ctx, poolID, sandbox.PoolPhaseFetchingVMImage)
	// A registry slow to answer, then two images with an unpack between them,
	// as libkrun fetches its guest and its kernel: every stretch long enough
	// for the engine's starting_vm hold to fire several times.
	time.Sleep(20 * time.Second)
	for _, image := range []string{"guest", "kernel"} {
		for current := int64(1); current <= 5; current++ {
			d.progress.ReportProgress(ctx, poolID, sandbox.PoolProvisionProgress{
				Phase: sandbox.PoolPhaseFetchingVMImage,
				Pull:  &sandbox.PoolPullProgress{Image: image, Current: current, Total: 5, Done: current == 5},
			})
			time.Sleep(20 * time.Second)
		}
	}
	d.progress.Report(ctx, poolID, sandbox.PoolPhaseStartingVM)
	// The boot.
	time.Sleep(20 * time.Second)
	return &VMInfo{ID: "local", Status: sandbox.StatusRunning}, nil
}

// The engine holds starting_vm around EnsureVM, and a VM driver fetching its
// guest image reports the fetch from inside that call. Both places that start
// the VM run it under the hold's context, so the hold's heartbeat yields to the
// fetch instead of blanking its byte counts, and says the VM is starting once
// the driver says the fetch is over.
func TestStartingVMHoldYieldsToTheGuestImageFetch(t *testing.T) {
	for _, path := range []string{"ensure", "repair"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var phases []sandbox.PoolProvisionPhase
				reporter := sandbox.PoolProgressReporter(func(_ context.Context, _ string, progress sandbox.PoolProvisionProgress) {
					mu.Lock()
					defer mu.Unlock()
					phases = append(phases, progress.Phase)
				})
				driver := &fetchingDriver{lifecycleDriver: lifecycleDriver{status: sandbox.StatusStopped}, progress: reporter}
				engine, err := New(Config{SandboxBaseImage: "worker-image", ProgressReporter: reporter}, driver)
				if err != nil {
					t.Fatal(err)
				}
				// Ended by the Docker wait, which this driver cannot satisfy.
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
				defer cancel()
				provider := &model.SandboxProviderInstance{ID: "provider-1"}
				pool := &model.Pool{ID: "pool-1", ProjectID: "project-1"}
				if path == "ensure" {
					err = engine.EnsurePool(ctx, nil, provider, pool, nil, nil)
				} else {
					err = engine.RepairPool(ctx, nil, provider, pool, nil, "", nil, func(context.Context, string) {})
				}
				if err == nil {
					t.Fatal("want the Docker wait to fail")
				}
				synctest.Wait()
				if !driver.ensureCalled {
					t.Fatal("EnsureVM was not called")
				}

				mu.Lock()
				defer mu.Unlock()
				first, last := slices.Index(phases, sandbox.PoolPhaseFetchingVMImage), -1
				for i, phase := range phases {
					if phase == sandbox.PoolPhaseFetchingVMImage {
						last = i
					}
				}
				for i := first; i <= last; i++ {
					if phases[i] != sandbox.PoolPhaseFetchingVMImage {
						t.Fatalf("phases %v: %q at %d interrupts the guest image fetch", phases, phases[i], i)
					}
				}
				// Once the fetch is over the VM boots, and the hold says so.
				if n := slices.Index(phases[last:], sandbox.PoolPhaseWaitingForDocker); n < 3 || slices.ContainsFunc(phases[last+1:last+n], func(phase sandbox.PoolProvisionPhase) bool { return phase != sandbox.PoolPhaseStartingVM }) {
					t.Fatalf("phases %v: want %q restated through the boot after the fetch", phases, sandbox.PoolPhaseStartingVM)
				}
			})
		})
	}
}
