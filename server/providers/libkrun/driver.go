package libkrun

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	guestvsock "github.com/discobox-ai/discobox/pkg/vsock"
	"github.com/discobox-ai/discobox/pkg/wire"

	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"github.com/discobox-ai/discobox/server/providers/guestimage"
	"github.com/discobox-ai/discobox/server/providers/libkrun/internal/krunvm"
	"github.com/discobox-ai/discobox/server/providers/vmsize"
)

const (
	launcherIdleTimeout = 30 * time.Second
	gracefulStopTimeout = 30 * time.Second
	forcedStopTimeout   = 15 * time.Second

	// maxUnixSocketPath is sun_path minus its NUL. A runtime directory deep
	// enough to overflow it produces a VM whose sockets silently never appear,
	// so it is checked where the paths are built.
	maxUnixSocketPath = 103

	// consoleLogName is where the launcher appends the guest's serial console,
	// in the pool's runtime directory.
	consoleLogName  = "console.log"
	launcherLogName = "launcher.log"
	manifestName    = "config.json"

	passtSocketName     = "passt.sock"
	agentSocketName     = "pool-agent.sock"
	lifecycleSocketName = "lifecycle.sock"
	dockerSocketName    = "docker.sock"
)

// errDriverClosed refuses a VM start on a closed driver. It is the pool not
// taking traffic yet, so the caller retries, and a retry resolves the
// provider that replaced this one.
var errDriverClosed = fmt.Errorf("libkrun: the VM driver is closed: %w", sandbox.ErrPoolNotReachable)

var validPoolID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// DriverConfig configures the local libkrun VM driver.
type DriverConfig struct {
	// Guest resolves the shared VM guest image; Kernel resolves the
	// libkrunfw-patched kernel, which is a separate artifact on its own release
	// line because it is the one thing libkrun cannot take from a guest image
	// every backend shares.
	Guest  *guestimage.Resolver
	Kernel *guestimage.Resolver

	// StateDir roots each pool's durable disks at <StateDir>/<poolID>.
	// RuntimeDir roots the sockets, manifest, and logs of a running VM, and is
	// expected to be tmpfs: nothing under it outlives a reboot, and nothing
	// under it needs to.
	StateDir   string
	RuntimeDir string
	// ControlPlaneSocket is the server's own listening socket, which libkrun
	// terminates the guest's outbound control-plane port at.
	ControlPlaneSocket string
	// PasstPath and LibraryPath override the two host binaries this backend
	// needs. Both are resolved by the launcher, not here, because the launcher
	// is the process that uses them.
	PasstPath   string
	LibraryPath string

	VCPUs        int
	MemoryMiB    int
	DataDiskGiB  int64
	CacheDiskGiB int64

	// ProgressReporter says what bringing a VM up is doing. What only this
	// driver knows is that the first pool on a machine downloads and extracts a
	// guest image before there is a VM to start at all.
	ProgressReporter sandbox.PoolProgressReporter
}

// Driver owns one libkrun microVM per pool.
//
// Each VM is a child process of this server, kept alive by nothing else: the
// launcher dies with its parent (see watchServerProcess), so the VMs belong to
// this process exactly as vz's in-process VMs belong to theirs (ADR 0062 §9).
// Only the disks under StateDir survive, which is sufficient — the guest keeps
// all image, container, and volume state on them.
type Driver struct {
	guest              *guestimage.Resolver
	kernel             *guestimage.Resolver
	stateDir           string
	runtimeDir         string
	controlPlaneSocket string
	passtPath          string
	libraryPath        string
	size               vmsize.Size // as configured; unset fields fall to the host in sizeFor
	dataDiskBytes      int64
	cacheDiskBytes     int64
	progress           sandbox.PoolProgressReporter

	mu  sync.Mutex
	vms map[string]*guestVM
	// closed is set by Close, which stops the VMs it finds then; a VM started
	// after it would outlive its driver on disks a replacement now owns.
	closed bool
}

// guestVM is one launcher process plus the pipe that binds its life to this
// one. The pipe's write end is held here and nowhere else, so it is closed
// exactly when this process exits or this driver lets the VM go.
type guestVM struct {
	outbound       pooloutbound.Resolved
	outboundCancel context.CancelFunc
	cmd            *exec.Cmd
	watchdog       *os.File
	runtimeDir     string
	// sockets are the Unix sockets this launcher creates. The driver deletes
	// them before starting it, so their presence means this process bound them.
	sockets []string

	// size is what the VM was started with, compared on every EnsureVM so a
	// pool or provider size change replaces it rather than waiting for a
	// restart nobody asked for.
	size vmsize.Size

	startupLiveness *os.File
	alive           <-chan struct{}
	exited          chan struct{}
	stopOnce        sync.Once

	// agent is the pool agent's keep-alive client, made on the first lease.
	// Every connection to the agent's socket is a new VSOCK connection into
	// the guest, so it belongs to the VM, not to a lease, and closes with it
	// (#1335).
	agentMu     sync.Mutex
	agent       *dockerworker.PoolAgentClient
	agentClosed bool
}

// NewDriver validates configuration without starting anything.
func NewDriver(cfg DriverConfig) (*Driver, error) {
	if err := krunvm.Supported(); err != nil {
		return nil, err
	}
	if cfg.Guest == nil || cfg.Kernel == nil {
		return nil, errors.New("libkrun: a guest image and a kernel image resolver are required")
	}
	if cfg.VCPUs < 0 || cfg.MemoryMiB < 0 || cfg.DataDiskGiB < 0 || cfg.CacheDiskGiB < 0 {
		return nil, errors.New("libkrun: sizing values must not be negative")
	}
	stateDir, err := absoluteDir(cfg.StateDir, "state directory")
	if err != nil {
		return nil, err
	}
	runtimeDir, err := absoluteDir(cfg.RuntimeDir, "runtime directory")
	if err != nil {
		return nil, err
	}
	controlPlaneSocket := strings.TrimSpace(cfg.ControlPlaneSocket)
	if !filepath.IsAbs(controlPlaneSocket) {
		return nil, errors.New("libkrun: control plane socket must be an absolute path")
	}
	dataBytes, err := gibibytes(effectiveInt64(cfg.DataDiskGiB, defaultDataDiskGiB))
	if err != nil {
		return nil, fmt.Errorf("libkrun data disk size: %w", err)
	}
	cacheBytes, err := gibibytes(effectiveInt64(cfg.CacheDiskGiB, defaultCacheDiskGiB))
	if err != nil {
		return nil, fmt.Errorf("libkrun cache disk size: %w", err)
	}
	return &Driver{
		guest:              cfg.Guest,
		kernel:             cfg.Kernel,
		stateDir:           stateDir,
		runtimeDir:         runtimeDir,
		controlPlaneSocket: filepath.Clean(controlPlaneSocket),
		passtPath:          strings.TrimSpace(cfg.PasstPath),
		libraryPath:        strings.TrimSpace(cfg.LibraryPath),
		size:               vmsize.Size{VCPUs: cfg.VCPUs, MemoryMiB: cfg.MemoryMiB},
		dataDiskBytes:      dataBytes,
		cacheDiskBytes:     cacheBytes,
		progress:           cfg.ProgressReporter,
		vms:                map[string]*guestVM{},
	}, nil
}

// Check runs the host check a pool's VM boot needs (CheckHost with KVM): the
// configured libkrun and passt, and the KVM device, probed in a disposable
// launcher. There is no service to reach, so it never answers unreachable.
func (d *Driver) Check(ctx context.Context) error {
	return CheckHost(ctx, Config{LibkrunPath: d.libraryPath, PasstPath: d.passtPath}, true)
}

// Close powers off every VM this driver started. There is nothing to leave
// running for the next process to adopt: a launcher whose server has exited
// kills itself, so leaving one behind would only produce a VM nothing can
// reach.
//
// Each VM is stopped the way StopVM stops it, not killed: a guest's Docker may
// be writing to its disks when the server shuts down (a first box's pulled
// layers, an unpacked bundle), and a kill is a dirty unmount of both that every
// later box in the pool inherits. The VMs stop all at once, so a slow guest
// costs the shutdown its own wait rather than one per pool, and StopVM's
// escalation to SIGKILL bounds that wait.
func (d *Driver) Close() error {
	d.mu.Lock()
	d.closed = true
	poolIDs := slices.Collect(maps.Keys(d.vms))
	d.mu.Unlock()
	errs := make([]error, len(poolIDs))
	var wg sync.WaitGroup
	for i, poolID := range poolIDs {
		wg.Go(func() { errs[i] = d.StopVM(context.Background(), poolID) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (d *Driver) EnsureVM(ctx context.Context, poolID string, spec dockerworker.VMSpec) (*dockerworker.VMInfo, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, err
	}
	want := d.sizeFor(spec)
	if guest := d.runningVM(poolID); guest != nil {
		if guest.size == want {
			return runningInfo(poolID), nil
		}
		// A VM cannot be resized in place, and a size that only took effect on
		// some later restart would not be a setting anyone could rely on. The
		// stop is StopVM's, which shuts the guest down in order so neither disk
		// is unmounted dirty; the disks are kept.
		slog.WarnContext(ctx, "replacing libkrun pool VM whose size changed", "pool_id", poolID,
			"running_vcpus", guest.size.VCPUs, "running_memory_mib", guest.size.MemoryMiB,
			"vcpus", want.VCPUs, "memory_mib", want.MemoryMiB)
		if err := d.StopVM(ctx, poolID); err != nil {
			return nil, fmt.Errorf("replace libkrun VM for pool %s for a size change: %w", poolID, err)
		}
	}

	// Resolved outside the lock: the first pool on a machine pulls the guest
	// image and the kernel, and no other pool should block on that.
	//
	// The phase is reported and not held: a fetch that moves bytes restates
	// itself twice a second with its byte counts. Through its quiet stretches —
	// the unpack between the two images — the engine's starting_vm hold this
	// runs inside restates the last of these reports, until the VM starting is
	// reported again once both are here.
	d.progress.Report(ctx, poolID, sandbox.PoolPhaseFetchingVMImage)
	root, kernel, err := d.resolveArtifacts(ctx, poolID)
	if err != nil {
		return nil, err
	}
	d.progress.Report(ctx, poolID, sandbox.PoolPhaseStartingVM)

	guest, started, err := d.launch(ctx, poolID, root, kernel, want, spec.Outbound)
	if err != nil {
		return nil, err
	}
	if !started {
		return runningInfo(poolID), nil
	}

	// Waited on outside the lock, for the reason the resolve is: a live startup
	// can take minutes, and it happens on every pool start rather than only the
	// first one on a machine, and every other operation on this driver — an
	// InspectVM, another pool's AcquireDockerClient — would queue behind it.
	if err := d.waitForLauncher(ctx, guest); err != nil {
		d.forget(poolID, guest)
		return nil, err
	}
	slog.InfoContext(ctx, "started libkrun pool VM",
		"pool_id", poolID, "guest_image", root.Source, "kernel_image", kernel.Source,
		"vcpus", want.VCPUs, "memory_mib", want.MemoryMiB, "pid", guest.cmd.Process.Pid)
	info := runningInfo(poolID)
	info.Started = true
	return info, nil
}

// launch creates the pool's disks and starts its launcher, and is the whole of
// what needs the driver's lock: it reserves the map entry so a second EnsureVM
// for this pool joins the first rather than starting a second VM.
//
// started is false when the VM was already running, which is the only case
// where the caller has nothing to wait for.
func (d *Driver) launch(ctx context.Context, poolID string, root, kernel *guestimage.Bundle, size vmsize.Size, outbound pooloutbound.Resolved) (*guestVM, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, false, errDriverClosed
	}
	// A VM that died while this call was resolving is replaced, not reused.
	if existing, ok := d.vms[poolID]; ok {
		if existing.running() {
			return existing, false, nil
		}
		delete(d.vms, poolID)
		existing.close()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	stateDir := d.poolStateDir(poolID)
	runtimeDir := d.poolRuntimeDir(poolID)
	if err := makePrivateDir(stateDir); err != nil {
		return nil, false, err
	}
	if err := makePrivateDir(runtimeDir); err != nil {
		return nil, false, err
	}
	dataDisk, cacheDisk, err := d.ensureDisks(stateDir)
	if err != nil {
		return nil, false, err
	}

	relayCtx, cancel := context.WithCancel(context.Background())
	relayOwned := false
	defer func() {
		if !relayOwned {
			cancel()
		}
	}()
	resolved, err := outbound.ResolveLocalForwarder()
	if err != nil {
		return nil, false, err
	}
	manifest := d.manifest(poolID, root, kernel, dataDisk, cacheDisk, size)
	for i, raw := range []string{resolved.HTTP, resolved.HTTPS} {
		if raw == "" {
			continue
		}
		port := []uint32{pooloutbound.HTTPPort, pooloutbound.HTTPSPort}[i]
		name := []string{"outbound-http", "outbound-https"}[i]
		socket := filepath.Join(runtimeDir, name+".sock")
		_ = os.Remove(socket)
		listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", socket)
		if err != nil {
			return nil, false, err
		}
		go func() { _ = pooloutbound.ServeRelay(relayCtx, listener, pooloutbound.UpstreamDialer(raw)) }()
		manifest.VSOCK = append(manifest.VSOCK, krunvm.VSOCKMapping{Name: name, Port: port, Socket: socket, Direction: krunvm.GuestConnects})
	}
	if err := manifest.Validate(); err != nil {
		return nil, false, fmt.Errorf("libkrun VM %s: %w", poolID, err)
	}
	for _, path := range manifestSocketPaths(manifest) {
		if len(path) > maxUnixSocketPath {
			return nil, false, fmt.Errorf("libkrun VM socket path %s is too long; shorten runtimeDir", path)
		}
	}
	// Before the launcher, not after: the runtime directory outlives a server
	// process, libkrun does not unlink its sockets when it is killed — which is
	// how every launcher dies — and the readiness check below is their
	// reappearance. Left in place, a previous VM's sockets make the next start
	// look finished the instant it began, and a launcher that then fails takes
	// its reason to a log nobody is sent to.
	if err := krunvm.RemoveOwnedSockets(manifest); err != nil {
		return nil, false, fmt.Errorf("libkrun VM %s: %w", poolID, err)
	}
	manifestPath := filepath.Join(runtimeDir, manifestName)
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, false, err
	}
	if err := fsdurable.WriteFile(manifestPath, append(manifestData, '\n'), 0o600); err != nil {
		return nil, false, err
	}

	guest, err := d.startLauncher(manifest, manifestPath)
	if err != nil {
		return nil, false, err
	}
	guest.size = size
	guest.outbound = outbound
	guest.outboundCancel = cancel
	relayOwned = true
	d.vms[poolID] = guest
	return guest, true, nil
}

// forget drops a VM this driver started and could not bring up. It is a no-op
// when something else already replaced the entry, so a slow failing start
// cannot remove a newer VM's registration.
func (d *Driver) forget(poolID string, guest *guestVM) {
	d.mu.Lock()
	if d.vms[poolID] == guest {
		delete(d.vms, poolID)
	}
	d.mu.Unlock()
	guest.close()
}

// resolveArtifacts fetches the root filesystem and the kernel. They are two
// images because they change on unrelated clocks: the guest moves when Debian
// or Docker does, the kernel when libkrunfw or upstream Linux does.
func (d *Driver) resolveArtifacts(ctx context.Context, poolID string) (*guestimage.Bundle, *guestimage.Bundle, error) {
	report := func(fetch guestimage.Progress) {
		d.progress.ReportProgress(ctx, poolID, sandbox.PoolProvisionProgress{
			Phase: sandbox.PoolPhaseFetchingVMImage,
			Pull:  fetch.PoolPull(),
		})
	}
	// Both artifacts are published and pinned by digest
	// (guestimage.DefaultVMImage, DefaultKernelImage), so a failure is first a
	// pull of a named image — the resolver's error names it — and most who read
	// it installed a release and have no checkout to build from. A local build
	// is still a way past a registry problem for whoever does, so the hint
	// stays, addressed to them.
	root, err := d.guest.Resolve(ctx, report)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve the VM guest image: %w (from a source checkout, `task build:vm-guest` builds one locally)", err)
	}
	kernel, err := d.kernel.Resolve(ctx, report)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve the VM kernel image: %w (from a source checkout, `task build:vm-kernel` builds one locally)", err)
	}
	return root, kernel, nil
}

// StopVM powers the guest down but keeps its data and cache disks, so a repair
// or a later start finds the pool's images, volumes, and containers intact.
func (d *Driver) StopVM(ctx context.Context, poolID string) error {
	if err := validatePoolID(poolID); err != nil {
		return err
	}
	d.mu.Lock()
	guest := d.vms[poolID]
	delete(d.vms, poolID)
	d.mu.Unlock()
	if guest == nil {
		return nil
	}

	// Ask systemd to shut down in order first: the guest owns filesystems that
	// Docker is writing to, and a hard stop is a dirty unmount of both disks.
	d.requestGuestShutdown(ctx, guest)
	if guest.waitExited(gracefulStopTimeout) {
		guest.close()
		return nil
	}
	guest.signal(syscall.SIGTERM)
	if guest.waitExited(forcedStopTimeout) {
		guest.close()
		return nil
	}
	guest.close()
	if !guest.waitExited(forcedStopTimeout) {
		return fmt.Errorf("libkrun VM %s did not stop after SIGKILL", poolID)
	}
	return nil
}

// DeleteVM stops the VM and removes its disks and runtime state. It is reserved
// for an authorized pool deletion; StopVM is what repair uses.
func (d *Driver) DeleteVM(ctx context.Context, poolID string) error {
	if err := d.StopVM(ctx, poolID); err != nil {
		return err
	}
	if err := validatePoolID(poolID); err != nil {
		return err
	}
	for _, path := range []string{d.poolRuntimeDir(poolID), d.poolStateDir(poolID)} {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove libkrun VM path %s: %w", path, err)
		}
	}
	return nil
}

func (d *Driver) InspectVM(_ context.Context, poolID string) (*dockerworker.VMInfo, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, err
	}
	d.mu.Lock()
	guest, ok := d.vms[poolID]
	d.mu.Unlock()
	if ok && guest.running() {
		return runningInfo(poolID), nil
	}
	if ok || regularFileExists(filepath.Join(d.poolStateDir(poolID), "data.raw")) {
		// Reported unhealthy rather than absent so the engine replaces the VM
		// in place and the pool keeps its disks.
		return &dockerworker.VMInfo{ID: vmID(poolID), Status: sandbox.StatusStopped, HostedHere: true}, nil
	}
	return nil, sandbox.ErrNotFound
}

func (d *Driver) AcquireDockerClient(ctx context.Context, poolID string) (*dockerworker.DockerClientLease, error) {
	_, socket, err := d.runningSocket(poolID, dockerSocketName)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{}
	cli, err := dockerworker.NewDockerClientForDialer(func(dialCtx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(dialCtx, "unix", socket)
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = cli.Close()
		return nil, err
	}
	// The daemon is in a microVM this server booted here.
	return dockerworker.NewDockerClientLease(cli, dockerworker.DaemonOnThisMachine, func() { _ = cli.Close() }), nil
}

// AcquirePoolAgentClient reaches the agent over its VSOCK socket. A VM that
// is running but has not bound that socket yet is still booting, which every
// pool's VM is for a while after a server start (#893): that is the pool not
// reachable yet, for a caller that can wait to wait out, and not a failure.
// The Docker socket keeps its plain error: the engine's readiness wait owns
// what a daemon that never comes up means.
//
// The lease is the VM's own keep-alive client, so sequential requests reuse a
// connection rather than opening a VSOCK connection into the guest for each.
// Releasing the lease leaves the client to the VM, which closes it on stop.
func (d *Driver) AcquirePoolAgentClient(_ context.Context, poolID string) (*transport.HTTPClientLease, error) {
	guest, socket, err := d.runningSocket(poolID, agentSocketName)
	if errors.Is(err, errSocketNotBound) {
		return nil, fmt.Errorf("%w: %w", sandbox.ErrPoolNotReachable, err)
	}
	if err != nil {
		return nil, err
	}
	client, ok := guest.agentClient(socket)
	if !ok {
		return nil, fmt.Errorf("libkrun VM %s: %w", poolID, sandbox.ErrNotFound)
	}
	return transport.NewHTTPClientLeaseWithBaseURL(client, "http://pool.local", nil), nil
}

// AcquirePoolAgentChannelClient is AcquirePoolAgentClient's lease, which does
// not wait for the agent to be ready.
func (d *Driver) AcquirePoolAgentChannelClient(ctx context.Context, poolID string) (*transport.HTTPClientLease, error) {
	return d.AcquirePoolAgentClient(ctx, poolID)
}

// PoolLogs reads the guest's serial console, which the launcher appends to a
// file in the pool's runtime directory.
//
// The console is what a microVM has instead of a place to log in: a guest that
// never brings its Docker daemon up has no socket to reach and no agent to ask,
// and the kernel messages here are the only account of why.
func (d *Driver) PoolLogs(ctx context.Context, poolID string, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, err
	}
	path := filepath.Join(d.poolRuntimeDir(poolID), consoleLogName)
	stream, err := dockerworker.TailFile(ctx, path, opts)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("pool %s has no libkrun console log yet: its VM has not been started by this server, which on a cold start means the guest image is still being fetched; --follow waits for the boot instead of failing here", poolID)
		}
		return nil, err
	}
	return &sandbox.PoolLogStream{Source: "libkrun guest serial console", ReadCloser: stream}, nil
}

// GuestImageBuildSpec points the engine at the shared guest image Dockerfile
// and at the directory this driver's resolver prefers.
//
// A Linux developer usually has a Docker daemon of their own and can run
// `task build:vm-guest` instead. This exists for the case that made it
// necessary on macOS (ADR 0062 §7) and is not macOS-specific at all: a host
// with no daemon, or one whose only useful builder is the one inside a pool VM.
// It is reached through the driver, so it answers on a pool whose agent never
// started — which is the pool a broken guest image produces, and therefore the
// only pool anybody would be rebuilding a guest from.
//
// The kernel is not buildable this way. It has its own image, and it changes on
// its own clock; a guest rebuild is the loop worth closing.
func (d *Driver) GuestImageBuildSpec() (dockerworker.GuestImageBuildSpec, error) {
	destination := d.guest.LocalDir()
	if destination == "" {
		return dockerworker.GuestImageBuildSpec{}, fmt.Errorf("this libkrun provider instance has no local guest image directory configured: %w", sandbox.ErrGuestImageBuildUnsupported)
	}
	return dockerworker.GuestImageBuildSpec{
		Dockerfile:  guestImageDockerfile,
		Platform:    guestImagePlatform,
		Destination: destination,
	}, nil
}

// manifest renders one VM for the launcher.
func (d *Driver) manifest(poolID string, root, kernel *guestimage.Bundle, dataDisk, cacheDisk string, size vmsize.Size) krunvm.Config {
	runtimeDir := d.poolRuntimeDir(poolID)
	return krunvm.Config{
		Version:     krunvm.ConfigVersion,
		PoolID:      poolID,
		RuntimeDir:  runtimeDir,
		KernelImage: kernel.Path(kernelArtifact),
		RootDisk:    root.Path(rootArtifact),
		DataDisk:    dataDisk,
		CacheDisk:   cacheDisk,
		PasstSocket: filepath.Join(runtimeDir, passtSocketName),
		PasstPath:   d.passtPath,
		LibraryPath: d.libraryPath,
		ConsoleLog:  filepath.Join(runtimeDir, consoleLogName),
		VCPUs:       size.VCPUs,
		MemoryMiB:   size.MemoryMiB,
		MACAddress:  macAddress(poolID),
		VSOCK: []krunvm.VSOCKMapping{
			{Name: "control-plane", Port: controlPlaneVSOCKPort, Socket: d.controlPlaneSocket, Direction: krunvm.GuestConnects},
			{Name: "pool-agent", Port: agentVSOCKPort, Socket: filepath.Join(runtimeDir, agentSocketName), Direction: krunvm.HostConnects},
			{Name: "lifecycle", Port: lifecycleVSOCKPort, Socket: filepath.Join(runtimeDir, lifecycleSocketName), Direction: krunvm.HostConnects},
			{Name: "docker", Port: dockerVSOCKPort, Socket: filepath.Join(runtimeDir, dockerSocketName), Direction: krunvm.HostConnects},
		},
	}
}

// startLauncher re-executes this binary as a pool VM.
//
// Two mechanisms bind the child's life to this process, and both are needed.
// Pdeathsig is armed by the kernel and survives anything this process does
// afterwards, including being killed with SIGKILL; it cannot cover the window
// between fork and the prctl call. The pipe covers exactly that window and
// closes with the process rather than with a thread. Between them there is no
// way to leave a VM behind (ADR 0062 §9).
func (d *Driver) startLauncher(manifest krunvm.Config, manifestPath string) (*guestVM, error) {
	runtimeDir := manifest.RuntimeDir
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate this server binary: %w", err)
	}
	logPath := filepath.Join(runtimeDir, launcherLogName)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // Path is derived from validated provider configuration.
	if err != nil {
		return nil, fmt.Errorf("open launcher log: %w", err)
	}
	defer func() { _ = logFile.Close() }()

	watchdogRead, watchdogWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create launcher watchdog: %w", err)
	}
	defer func() { _ = watchdogRead.Close() }()

	// context.Background, deliberately: the VM outlives the request that created
	// it and is bound to this *process* instead, by the two mechanisms below. A
	// request context here would tear the pool's VM down the moment its create
	// call returned.
	//nolint:gosec // The command is this binary and the manifest is one it wrote.
	cmd := exec.CommandContext(context.Background(), self, launcherCommand, "--config", manifestPath)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	aliveRead, aliveWrite, err := os.Pipe()
	if err != nil {
		_ = watchdogWrite.Close()
		return nil, fmt.Errorf("create launcher liveness pipe: %w", err)
	}
	defer func() { _ = aliveWrite.Close() }()
	cmd.ExtraFiles = []*os.File{watchdogRead, aliveWrite}
	cmd.SysProcAttr = launcherSysProcAttr()
	if err := cmd.Start(); err != nil {
		_ = watchdogWrite.Close()
		_ = aliveRead.Close()
		return nil, fmt.Errorf("start the pool VM launcher: %w", err)
	}

	alive := make(chan struct{}, 1)
	guest := &guestVM{
		startupLiveness: aliveRead,
		alive:           alive,
		cmd:             cmd,
		watchdog:        watchdogWrite,
		runtimeDir:      runtimeDir,
		// The sockets this launcher must create, taken from the manifest it was
		// handed rather than from a list spelled again here: readiness is
		// exactly "the paths launch cleared have come back".
		sockets: manifest.OwnedSockets(),
		exited:  make(chan struct{}),
	}
	go func() {
		var buf [64]byte
		for {
			n, err := aliveRead.Read(buf[:])
			if n > 0 {
				select {
				case alive <- struct{}{}:
				default:
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		_ = cmd.Wait()
		close(guest.exited)
	}()
	return guest, nil
}

// waitForLauncher includes early guest boot: libkrun binds its host VSOCK
// listeners only when the guest activates the device. Heartbeats and new log
// output keep a slow boot alive; elapsed startup time alone is not a failure.
func (d *Driver) waitForLauncher(ctx context.Context, guest *guestVM) error {
	if guest.startupLiveness != nil {
		defer func() { _ = guest.startupLiveness.Close() }()
	}
	lastActivity := time.Now()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	var logSizes [2]int64
	logPaths := []string{filepath.Join(guest.runtimeDir, launcherLogName), filepath.Join(guest.runtimeDir, consoleLogName)}
	for i, path := range logPaths {
		if info, err := os.Stat(path); err == nil {
			logSizes[i] = info.Size()
		}
	}
	for {
		// Recheck termination, queued heartbeats, output and readiness before
		// declaring inactivity. A timer selected alongside fresh activity must
		// never kill a live boot.
		select {
		case <-guest.exited:
			return fmt.Errorf("the pool VM launcher exited during startup: %s", guest.launcherLogTail())
		case <-ctx.Done():
			return fmt.Errorf("waiting for pool VM startup: %w: %s", ctx.Err(), guest.launcherLogTail())
		default:
		}
		select {
		case <-guest.alive:
			lastActivity = time.Now()
		default:
		}
		for i, path := range logPaths {
			if info, err := os.Stat(path); err == nil && info.Size() != logSizes[i] {
				logSizes[i] = info.Size()
				lastActivity = time.Now()
			}
		}
		if guest.socketsReady() {
			return nil
		}
		if time.Since(lastActivity) >= launcherIdleTimeout {
			var missing []string
			for _, path := range guest.sockets {
				if !isUnixSocket(path) {
					missing = append(missing, path)
				}
			}
			return fmt.Errorf("the pool VM launcher reported no liveness or log progress for %s; waiting for sockets %v: %s", launcherIdleTimeout, missing, guest.launcherLogTail())
		}
		select {
		case <-ctx.Done():
		case <-guest.exited:
		case <-guest.alive:
			lastActivity = time.Now()
		case <-poll.C:
		}
	}
}

// requestGuestShutdown asks the guest's lifecycle service to power off. The
// same service serves vz, so the guest side is one implementation.
func (d *Driver) requestGuestShutdown(ctx context.Context, guest *guestVM) {
	socket := filepath.Join(guest.runtimeDir, lifecycleSocketName)
	dialer := &net.Dialer{Timeout: time.Second}
	httpTransport := &http.Transport{DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(dialCtx, "unix", socket)
	}}
	defer httpTransport.CloseIdleConnections()
	client := &http.Client{Transport: httpTransport, Timeout: 5 * time.Second}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://lifecycle.local/shutdown", nil)
	if err != nil {
		return
	}
	response, err := client.Do(request)
	if err == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
}

// ensureDisks creates the pool's durable and disposable disks if they are
// absent, and grows them when the configured size is raised.
//
// They are created empty and sparse: the guest formats them on first boot and
// runs resize2fs on every mount, so the sizes are ceilings the guest grows into
// rather than space taken from the developer's disk up front — and no mkfs.ext4
// is needed on the host. Shrinking is never attempted; a smaller number costs
// nothing to leave alone, while truncating would discard the pool's data.
func (d *Driver) ensureDisks(stateDir string) (string, string, error) {
	dataDisk := filepath.Join(stateDir, "data.raw")
	cacheDisk := filepath.Join(stateDir, "cache.raw")
	for _, disk := range []struct {
		path string
		size int64
	}{
		{dataDisk, d.dataDiskBytes},
		{cacheDisk, d.cacheDiskBytes},
	} {
		if err := ensureSparseImage(disk.path, disk.size); err != nil {
			return "", "", err
		}
	}
	return dataDisk, cacheDisk, nil
}

// errSocketNotBound is a running VM whose launcher has not bound one of its
// sockets yet: libkrun binds them as the guest activates its devices.
var errSocketNotBound = errors.New("socket is not bound yet")

func (d *Driver) runningSocket(poolID, name string) (*guestVM, string, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, "", err
	}
	guest := d.runningVM(poolID)
	if guest == nil {
		return nil, "", fmt.Errorf("libkrun VM %s: %w", poolID, sandbox.ErrNotFound)
	}
	path := filepath.Join(guest.runtimeDir, name)
	if !isUnixSocket(path) {
		return nil, "", fmt.Errorf("libkrun VM %s %s: %w", poolID, name, errSocketNotBound)
	}
	return guest, path, nil
}

// sizeFor resolves the size a pool's VM should have - the pool's own size, then
// this provider's size, then the host - clamped to what libkrun accepts.
func (d *Driver) sizeFor(spec dockerworker.VMSpec) vmsize.Size {
	resolved := vmsize.Resolve(vmsize.FromPool(spec.CPUVCPUs, spec.MemoryBytes), d.size)
	return krunvm.ClampSize(resolved).Size()
}

func (d *Driver) runningVM(poolID string) *guestVM {
	d.mu.Lock()
	defer d.mu.Unlock()
	guest := d.vms[poolID]
	if guest == nil || !guest.running() {
		return nil
	}
	return guest
}

func (d *Driver) poolStateDir(poolID string) string {
	return filepath.Join(d.stateDir, poolID)
}

func (d *Driver) poolRuntimeDir(poolID string) string {
	return filepath.Join(d.runtimeDir, poolID)
}

func (g *guestVM) running() bool {
	select {
	case <-g.exited:
		return false
	default:
		return true
	}
}

// agentClient returns the VM's keep-alive client to its agent's socket,
// making it on first use. It is false once the VM is closed, so a lease that
// races close cannot make a client nothing will close.
func (g *guestVM) agentClient(socket string) (*http.Client, bool) {
	g.agentMu.Lock()
	defer g.agentMu.Unlock()
	if g.agentClosed {
		return nil, false
	}
	if g.agent == nil {
		dialer := &net.Dialer{}
		g.agent = dockerworker.NewPoolAgentClient(func(ctx context.Context) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		})
	}
	return g.agent.Client, true
}

func (g *guestVM) socketsReady() bool {
	for _, path := range g.sockets {
		if !isUnixSocket(path) {
			return false
		}
	}
	return len(g.sockets) > 0
}

func (g *guestVM) signal(signal syscall.Signal) {
	if g.cmd.Process == nil {
		return
	}
	_ = g.cmd.Process.Signal(signal)
}

func (g *guestVM) waitExited(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-g.exited:
		return true
	case <-timer.C:
		return false
	}
}

// close kills the VM and releases the watchdog. Closing the pipe is not merely
// tidying: it is the second of the two things that tell the launcher to go, and
// the one that works when a signal does not arrive.
func (g *guestVM) close() {
	g.stopOnce.Do(func() {
		if g.startupLiveness != nil {
			_ = g.startupLiveness.Close()
		}
		if g.outboundCancel != nil {
			g.outboundCancel()
		}
		if g.cmd.Process != nil {
			_ = g.cmd.Process.Kill()
		}
		_ = g.watchdog.Close()
		g.agentMu.Lock()
		g.agentClosed = true
		if g.agent != nil {
			g.agent.Close()
		}
		g.agentMu.Unlock()
	})
}

// launcherLogTail is the last of what the launcher said before it stopped. A
// failure here is almost always one line — no KVM, no libkrun, no passt — and
// naming the log file instead would send an operator to a path that is under
// XDG_RUNTIME_DIR and gone after a reboot.
func (g *guestVM) launcherLogTail() string {
	const maxTail = 2048
	path := filepath.Join(g.runtimeDir, launcherLogName)
	data, err := os.ReadFile(path) //nolint:gosec // Path is derived from validated provider configuration.
	if err != nil {
		return fmt.Sprintf("no launcher log at %s: %v", path, err)
	}
	if len(data) > maxTail {
		data = data[len(data)-maxTail:]
	}
	tail := strings.TrimSpace(string(data))
	if tail == "" {
		return fmt.Sprintf("the launcher log %s is empty", path)
	}
	return tail
}

func manifestSocketPaths(manifest krunvm.Config) []string {
	paths := []string{manifest.PasstSocket}
	for _, mapping := range manifest.VSOCK {
		paths = append(paths, mapping.Socket)
	}
	return paths
}

// ensureSparseImage creates a disk image of the configured size, or grows an
// existing one. The file is sparse, so its length is a ceiling rather than an
// allocation.
func ensureSparseImage(path string, size int64) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil && !info.Mode().IsRegular():
		return fmt.Errorf("disk %s must be a regular file", path)
	case err == nil:
		if info.Size() >= size {
			return nil
		}
		if err := os.Truncate(path, size); err != nil {
			return fmt.Errorf("grow disk %s: %w", path, err)
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // Path is derived from validated provider configuration.
	if err != nil {
		return fmt.Errorf("create disk %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	if err := file.Truncate(size); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("size disk %s: %w", path, err)
	}
	return nil
}

func makePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must be a real directory", path)
	}
	return os.Chmod(path, 0o700)
}

func absoluteDir(path, name string) (string, error) {
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("libkrun %s must be an absolute path", name)
	}
	return filepath.Clean(path), nil
}

func gibibytes(value int64) (int64, error) {
	if value <= 0 || value > 4096 {
		return 0, errors.New("must be between 1 and 4096 GiB")
	}
	return value << 30, nil
}

func validatePoolID(poolID string) error {
	if !validPoolID.MatchString(poolID) || poolID == "." || poolID == ".." || strings.Contains(poolID, "..") {
		return fmt.Errorf("invalid pool ID %q", poolID)
	}
	return nil
}

// macAddress invents a stable locally administered unicast address per pool.
// Stability matters because the guest's DHCP lease is keyed on it.
func macAddress(poolID string) string {
	sum := sha256.Sum256([]byte(poolID))
	sum[0] = (sum[0] & 0xfc) | 0x02
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4], sum[5])
}

func regularFileExists(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func isUnixSocket(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func runningInfo(poolID string) *dockerworker.VMInfo {
	return &dockerworker.VMInfo{ID: vmID(poolID), Status: sandbox.StatusRunning, HostedHere: true}
}

func vmID(poolID string) string { return "libkrun-" + poolID }

func (d *Driver) PoolOutbound(ctx context.Context, poolID string, want pooloutbound.Resolved) (pooloutbound.Delivery, error) {
	guest := d.runningVM(poolID)
	if guest == nil {
		return pooloutbound.Delivery{}, fmt.Errorf("pool VM is not running")
	}
	lease, err := d.AcquireDockerClient(ctx, poolID)
	if err != nil {
		return pooloutbound.Delivery{}, err
	}
	defer lease.Release()
	return dockerworker.VMOutbound(ctx, lease.Client, guest.outbound, want, func(port uint32) string {
		return wire.VSOCKURL(guestvsock.HostCID, port)
	})
}
