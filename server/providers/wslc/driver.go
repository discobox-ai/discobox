package wslc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"github.com/discobox-ai/discobox/server/providers/vmsize"
	"github.com/discobox-ai/discobox/server/providers/wslc/internal/wslcsession"
)

const (
	guestDockerSocket = "/var/run/docker.sock"
	bootTimeout       = 2 * time.Minute

	// minVCPUs and minMemoryMiB are the floor a resolved size is clamped to.
	// wslc publishes no range of its own, so the floor is the smallest VM that
	// boots a dockerd and the pool agent; above it, the service is left to
	// refuse what it cannot run, with an error that names the call.
	minVCPUs     = 1
	minMemoryMiB = 1024
)

var validPoolID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// DriverConfig configures the wslc VM driver.
type DriverConfig struct {
	// StorageDir is the root under which each pool gets a persistent
	// /var/lib/docker VHD at <StorageDir>/<poolID>. Empty means ephemeral.
	StorageDir string
	// CPUCount and MemoryMiB size every pool VM this driver starts, and zero
	// leaves each to the host (see vmsize). A pool's own size overrides
	// either for that pool.
	CPUCount  int
	MemoryMiB int
	// MaxStorageMiB sizes each pool's /var/lib/docker disk. Raising it grows
	// an existing pool on a VM start whose disk no VM still holds - in
	// practice the next server start after a clean shutdown (see growDisk);
	// lowering it never shrinks.
	MaxStorageMiB int64
	AgentPort     int
	// ControlPlaneStreams receives control-plane connections opened by guests.
	// When nil the relay still runs, but the agent cannot register.
	ControlPlaneStreams StreamSink
	// WSLCCommand is the server's override of the WSL Containers program
	// (wslcCommandSetting), which the provider check looks for as the
	// server's startup check does. Empty is the default program.
	WSLCCommand string
}

// Driver owns one wslc VM session per pool. Sessions are held for the lifetime
// of the discobox-server process and torn down on StopVM/DeleteVM or Close;
// they cannot be re-adopted across a server restart, which is intended on
// Windows (the VM is meant to die with the server).
type Driver struct {
	storageDir    string
	size          vmsize.Size // this provider's size for its pools, already defaulted from the host
	maxStorageMiB int64
	agentPort     int

	streams     StreamSink
	wslcCommand string

	mu       sync.Mutex
	sessions map[string]*wslcsession.Session
	relays   map[string]*relaySession
	// sizes records what each running VM was started with, so EnsureVM can
	// tell a VM whose pool now wants a different size from one that is fine.
	sizes map[string]vmsize.Size
}

// NewDriver validates configuration and creates a wslc driver. It does not
// start any VM; EnsureVM does that on demand.
func NewDriver(cfg DriverConfig) (*Driver, error) {
	if cfg.CPUCount < 0 || cfg.MemoryMiB < 0 || cfg.MaxStorageMiB < 0 {
		return nil, fmt.Errorf("wslc VM sizing values must not be negative")
	}
	storageDir := strings.TrimSpace(cfg.StorageDir)
	if storageDir != "" {
		if !filepath.IsAbs(storageDir) {
			return nil, fmt.Errorf("wslc storage directory must be an absolute path")
		}
		storageDir = filepath.Clean(storageDir)
	}
	return &Driver{
		storageDir:    storageDir,
		size:          vmsize.Resolve(vmsize.Size{VCPUs: cfg.CPUCount, MemoryMiB: cfg.MemoryMiB}).Clamp(minVCPUs, 0, minMemoryMiB, 0),
		maxStorageMiB: effectiveInt64(cfg.MaxStorageMiB, defaultMaxStgMiB),
		agentPort:     effectiveInt(cfg.AgentPort, defaultAgentPort),
		streams:       cfg.ControlPlaneStreams,
		wslcCommand:   cfg.WSLCCommand,
		sessions:      map[string]*wslcsession.Session{},
		relays:        map[string]*relaySession{},
		sizes:         map[string]vmsize.Size{},
	}, nil
}

// Check reports whether this host has WSL Containers, which every pool's VM
// runs in: EnsureInstalled, with the program the server's own startup check
// looks for. There is no service to reach, so it never answers unreachable.
func (d *Driver) Check(ctx context.Context) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("WSL Containers runs only on Windows, and this server runs on %s", runtime.GOOS)
	}
	return EnsureInstalled(ctx, d.wslcCommand)
}

// Close tears down every live session. Unlike libkrun, wslc VMs cannot outlive
// the process, so leaving them running for re-adoption is not an option.
func (d *Driver) Close() error {
	d.mu.Lock()
	sessions := d.sessions
	relays := d.relays
	d.sessions = map[string]*wslcsession.Session{}
	d.relays = map[string]*relaySession{}
	d.sizes = map[string]vmsize.Size{}
	d.mu.Unlock()
	// Relays first: each one owns a guest process reachable only through its
	// session, so tearing the VM down first would strand it.
	for _, r := range relays {
		r.close()
	}
	for _, s := range sessions {
		_ = s.Close()
	}
	return nil
}

func (d *Driver) EnsureVM(ctx context.Context, poolID string, spec dockerworker.VMSpec) (*dockerworker.VMInfo, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, err
	}
	if _, err := d.PoolOutbound(ctx, poolID, spec.Outbound); err != nil {
		return nil, err
	}
	want := d.sizeFor(spec)

	d.mu.Lock()
	defer d.mu.Unlock()
	if session, ok := d.sessions[poolID]; ok {
		relayHealthy := d.relays[poolID].healthy()
		running := d.sizes[poolID]
		if relayHealthy && running == want {
			return runningVM(poolID), nil
		}
		// EnsureVM is the only lifecycle call an ordinary pool reconcile makes:
		// RepairPool, which would stop the VM first, runs only when that
		// reconcile fails, and with the agent's container still up it does not.
		// So anything that makes a running VM the wrong one is dealt with here,
		// by the same replacement a repair would make.
		//
		// A VM whose relay has ended is not running in any sense the engine can
		// use; reporting it running is what left a condemned pool unreachable
		// and never replaced. A VM of the wrong size is the pool or provider
		// size having changed: a VM cannot be resized in place, and a size that
		// only took effect on some later restart would not be a setting anyone
		// could rely on.
		reason := "its control-plane relay has ended"
		if relayHealthy {
			reason = fmt.Sprintf("it was started with %d vCPUs and %d MiB and the pool now wants %d vCPUs and %d MiB",
				running.VCPUs, running.MemoryMiB, want.VCPUs, want.MemoryMiB)
		}
		if relay := d.relays[poolID]; relay != nil {
			relay.close()
		}
		if err := session.Close(); err != nil {
			return nil, fmt.Errorf("replace wslc VM for %s, because %s: %w", poolID, reason, err)
		}
		delete(d.sessions, poolID)
		delete(d.relays, poolID)
		delete(d.sizes, poolID)
		slog.WarnContext(ctx, "replacing wslc VM", "pool_id", poolID, "reason", reason)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	opts := wslcsession.Options{
		DisplayName: "discobox-" + poolID,
		// The name is this pool's, and only one server owns a data directory
		// (server.lock), so a session already registered under it is a VM an
		// earlier server left behind - in development, every restart, since
		// task dev stops the server with a forced kill that never closes its
		// VM. Ending it lets the restart boot at once instead of waiting on
		// the service to notice the old process is gone.
		ReplaceExisting: true,
		CPUCount:        uint32(want.VCPUs),
		MemoryMB:        uint32(want.MemoryMiB),
		BootTimeout:     bootTimeout,
	}
	var growth *storageGrowth
	if d.storageDir != "" {
		storagePath := filepath.Join(d.storageDir, poolID)
		if err := os.MkdirAll(storagePath, 0o700); err != nil {
			return nil, fmt.Errorf("create wslc storage dir for %s: %w", poolID, err)
		}
		opts.StoragePath = storagePath
		opts.MaxStorageSizeMB = uint64(d.maxStorageMiB)
		growth = newStorageGrowth(poolID, storagePath, d.maxStorageMiB)
		growth.growDisk(ctx)
	}

	session, err := newSessionAfterStale(ctx, wslcsession.NewSession, opts, staleSessionGrace, staleSessionPoll)
	if err != nil {
		return nil, fmt.Errorf("start wslc VM for %s: %w", poolID, err)
	}
	if session.ReplacedExisting() {
		slog.InfoContext(ctx, "ended a wslc VM an earlier server left running under this pool's name",
			"pool_id", poolID)
	}
	if growth != nil {
		growth.growFilesystem(ctx, session)
	}

	// The relay carries every control-plane byte, in both directions, so a VM
	// without one is useless: fail here rather than hand back a pool whose agent
	// can never register.
	relay, err := startRelay(ctx, session, poolID, d.streams)
	if err != nil {
		// The VM has to actually go here, not just be dropped: it holds the
		// name, and a VM left running under it makes every retry of this
		// function fail with ErrSessionExists for the life of the process,
		// with no handle left to close it by. Close ending the VM is what
		// makes the next attempt a fresh one rather than a wedge.
		if closeErr := session.Close(); closeErr != nil {
			return nil, fmt.Errorf("start control-plane relay for %s: %w (the VM could not be torn down either: %w)",
				poolID, err, closeErr)
		}
		return nil, fmt.Errorf("start control-plane relay for %s: %w", poolID, err)
	}

	d.sessions[poolID] = session
	d.relays[poolID] = relay
	d.sizes[poolID] = want
	slog.InfoContext(ctx, "started wslc pool VM", "pool_id", poolID, "vcpus", want.VCPUs, "memory_mib", want.MemoryMiB)
	info := runningVM(poolID)
	info.Started = true
	return info, nil
}

// sizeFor resolves the size a pool's VM should have: the pool's own size,
// then this provider's size, then the host.
func (d *Driver) sizeFor(spec dockerworker.VMSpec) vmsize.Size {
	return vmsize.Resolve(vmsize.FromPool(spec.CPUVCPUs, spec.MemoryBytes), d.size).
		Clamp(minVCPUs, 0, minMemoryMiB, 0)
}

// StopVM tears the VM down but preserves its /var/lib/docker VHD under
// StorageDir so a later EnsureVM keeps the pool's images and volumes.
func (d *Driver) StopVM(_ context.Context, poolID string) error {
	if err := validatePoolID(poolID); err != nil {
		return err
	}
	d.mu.Lock()
	session := d.sessions[poolID]
	relay := d.relays[poolID]
	size := d.sizes[poolID]
	delete(d.sessions, poolID)
	delete(d.relays, poolID)
	delete(d.sizes, poolID)
	d.mu.Unlock()
	if relay != nil {
		relay.close()
	}
	if session == nil {
		// Nothing here holds this pool's VM. Saying so is not pedantry: a bare
		// nil reads as "stopped it", and a repair that believes that goes on to
		// create a VM whose name may still be taken by one this process cannot
		// see. ErrNotFound is what RepairPool already tolerates, so the caller
		// keeps its behavior and stops being told something untrue.
		return fmt.Errorf("wslc VM for %s: %w", poolID, sandbox.ErrNotFound)
	}
	if err := session.Close(); err != nil {
		// The handle goes back: a session that would not close is the one thing
		// that must not be forgotten, since it is holding the pool's name and
		// this is the only reference to it left.
		d.mu.Lock()
		if _, taken := d.sessions[poolID]; !taken {
			d.sessions[poolID] = session
			d.sizes[poolID] = size
		}
		d.mu.Unlock()
		return err
	}
	return nil
}

// DeleteVM stops the VM and removes its persistent storage directory.
//
// A VM this process never held is not an obstacle to deleting the storage --
// the usual way to reach here is a pool being removed after a restart, when
// nothing is running for it at all. StopVM reports that as ErrNotFound, the
// same thing RepairPool passes over.
func (d *Driver) DeleteVM(ctx context.Context, poolID string) error {
	if err := d.StopVM(ctx, poolID); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	if d.storageDir == "" {
		return nil
	}
	storagePath := filepath.Join(d.storageDir, poolID)
	if err := os.RemoveAll(storagePath); err != nil {
		return fmt.Errorf("remove wslc storage %s: %w", storagePath, err)
	}
	return nil
}

func (d *Driver) InspectVM(_ context.Context, poolID string) (*dockerworker.VMInfo, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, err
	}
	d.mu.Lock()
	_, ok := d.sessions[poolID]
	relay := d.relays[poolID]
	d.mu.Unlock()
	if !ok {
		return nil, sandbox.ErrNotFound
	}
	if !relay.healthy() {
		// Report the VM unhealthy rather than running: the engine replaces it,
		// which is the only way to get a working control-plane channel back.
		return &dockerworker.VMInfo{ID: "wslc-" + poolID, Status: sandbox.StatusStopped, HostedHere: true}, nil
	}
	return runningVM(poolID), nil
}

func (d *Driver) AcquireDockerClient(ctx context.Context, poolID string) (*dockerworker.DockerClientLease, error) {
	session, err := d.session(poolID)
	if err != nil {
		return nil, err
	}
	cli, err := dockerworker.NewDockerClientForDialer(func(_ context.Context, _, _ string) (net.Conn, error) {
		conn, dialErr := dialGuest(session, "unix:"+guestDockerSocket)
		if dialErr != nil {
			d.condemnOnGuestExecFailure(poolID, dialErr)
		}
		return conn, dialErr
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = cli.Close()
		return nil, err
	}
	// The daemon is in the WSL Containers VM on this machine.
	return dockerworker.NewDockerClientLease(cli, dockerworker.DaemonOnThisMachine, func() { _ = cli.Close() }), nil
}

func (d *Driver) AcquirePoolAgentClient(_ context.Context, poolID string) (*transport.HTTPClientLease, error) {
	relay, err := d.relay(poolID)
	if err != nil {
		return nil, err
	}
	// Control-plane traffic rides the multiplexed session rather than spawning a
	// guest process per connection. Docker traffic deliberately does not: it
	// carries image loads and build contexts, which would head-of-line block the
	// agent behind a single session.
	guestTarget := "tcp:" + net.JoinHostPort("127.0.0.1", strconv.Itoa(d.agentPort))
	httpTransport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return relay.dial(ctx, guestTarget)
		},
	}
	client := &http.Client{Transport: httpTransport}
	return transport.NewHTTPClientLeaseWithBaseURL(client, "http://pool.local", httpTransport.CloseIdleConnections), nil
}

// AcquirePoolAgentChannelClient is AcquirePoolAgentClient's lease, which does
// not wait for the agent to be ready.
func (d *Driver) AcquirePoolAgentChannelClient(ctx context.Context, poolID string) (*transport.HTTPClientLease, error) {
	return d.AcquirePoolAgentClient(ctx, poolID)
}

// PoolLogs reads the guest's own account of itself, by running a log command
// inside it.
//
// A wslc VM has no serial console the host can capture — the WSL Containers
// platform owns the guest's boot — so the log is read from inside, over the
// same session that starts every other guest process. That means it answers
// only for a VM that came up far enough to run a shell; a VM that never got
// that far is a session failure, reported as such by EnsureVM. Whether the
// guest keeps a journal at all is not known here, so the command falls back to
// the kernel ring buffer, which it always has.
func (d *Driver) PoolLogs(_ context.Context, poolID string, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	session, err := d.session(poolID)
	if err != nil {
		return nil, err
	}
	// stderr is folded into stdout because a guest process exposes only the two
	// standard handles here, and the reason a journal is missing is written to
	// stderr.
	command := strings.Join(dockerworker.JournalCommand(opts), " ") + " 2>&1 || dmesg 2>&1"
	conn, err := session.StartProcess("/bin/sh", []string{"/bin/sh", "-c", command})
	if err != nil {
		return nil, err
	}
	return &sandbox.PoolLogStream{
		Source:     "wslc guest journal (docker), or its kernel ring buffer",
		ReadCloser: conn,
	}, nil
}

// condemnOnGuestExecFailure marks a VM for replacement when its guest could not
// start the relay at all.
//
// Every dial runs the relay as a fresh guest process, so a guest that cannot
// exec it has no Docker path left - and nothing above would notice on its own.
// InspectVM and EnsureVM answer for the control-plane mux, which is a different
// process and keeps running perfectly well while dials fail, so every reconcile
// would be handed the session it already has: the same broken guest, retried
// on a backoff forever.
//
// Only a failure the guest itself reported condemns: a *GuestExecError whose
// errno is positive, which the service fills in from the guest's failed exec.
// Every other failure of the call comes back as a *GuestExecError too, with the
// errno still at the -1 the service starts it at - an RPC error, a service
// hiccup, a failed QueryInterface - and none of those says anything about the
// guest, so one of them is not worth what replacement costs.
//
// Closing the relay is the condemnation: healthy() goes false, InspectVM reports
// the VM stopped, and the next EnsureVM - the pool's own reconcile, or a repair
// after StopVM - replaces it with one whose relay was installed fresh. Replacement restarts the VM, which stops every sandbox container
// running in the pool; images and volumes survive only when a StorageDir keeps
// /var/lib/docker on a persistent VHD. That is the cost weighed here, against a
// pool that can never start a container again.
func (d *Driver) condemnOnGuestExecFailure(poolID string, err error) {
	var execErr *wslcsession.GuestExecError
	if !errors.As(err, &execErr) || execErr.Errno <= 0 {
		return
	}
	d.mu.Lock()
	relay := d.relays[poolID]
	d.mu.Unlock()
	if !relay.healthy() {
		return
	}
	slog.Warn("guest could not start the relay; condemning the VM so it is replaced",
		"pool_id", poolID, "guest_errno", execErr.Errno, "error", err)
	relay.close()
}

// staleSessionGrace is how long EnsureVM keeps trying a name that is still
// taken before calling the collision an error, and staleSessionPoll how often
// it tries again.
//
// The ordinary collision never reaches this: a VM an earlier server left behind
// is ended by NewSession itself (Options.ReplaceExisting), and the name is free
// well under a second after a forced kill. What is left is a VM that could not
// be ended, or a name taken again before it could be claimed - worth a short
// wait, since either may be the service still settling, and no longer than
// that, since the wait holds the driver mutex. One that outlasts it is left to
// the reconcile's own backoff, with the error saying so.
const (
	staleSessionGrace = 5 * time.Second
	staleSessionPoll  = 250 * time.Millisecond
)

// newSessionAfterStale starts a session, waiting out a name that stays taken.
//
// wslc refuses a second session under a name still held (see
// wslcsession.ErrSessionExists). Reporting that the instant it happens told the
// operator to kill a VM by hand for what was, every time in development, a VM a
// moment from going away. NewSession now ends such a VM itself; a collision
// that survives that is retried for up to grace, and only one that outlasts it
// is an error - with the diagnosis for a VM that really has been abandoned.
func newSessionAfterStale(ctx context.Context, newSession func(wslcsession.Options) (*wslcsession.Session, error),
	opts wslcsession.Options, grace, poll time.Duration) (*wslcsession.Session, error) {
	deadline := time.Now().Add(grace)
	waited := false
	for {
		session, err := newSession(opts)
		if !errors.Is(err, wslcsession.ErrSessionExists) {
			if err == nil && waited {
				slog.InfoContext(ctx, "started wslc VM after an earlier process's VM of the same name was cleaned up",
					"name", opts.DisplayName)
			}
			return session, err
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w; it could not be ended and has not gone away after %s. A server "+
				"that stops without closing its VM leaves it running until WSL notices and ends it, which "+
				"usually takes seconds and can take longer, so a later attempt may succeed. If it persists, "+
				"the VM was abandoned: find its id with `hcsdiag list` and end it with `hcsdiag kill <id>`, "+
				"both from an elevated prompt", err, grace)
		}
		if !waited {
			slog.InfoContext(ctx, "a wslc VM of the same name is still running; waiting for it to be cleaned up",
				"name", opts.DisplayName, "grace", grace)
			waited = true
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (d *Driver) session(poolID string) (*wslcsession.Session, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, err
	}
	d.mu.Lock()
	session := d.sessions[poolID]
	d.mu.Unlock()
	if session == nil {
		return nil, fmt.Errorf("wslc VM %s: %w", poolID, sandbox.ErrNotFound)
	}
	return session, nil
}

func (d *Driver) relay(poolID string) (*relaySession, error) {
	if err := validatePoolID(poolID); err != nil {
		return nil, err
	}
	d.mu.Lock()
	relay := d.relays[poolID]
	d.mu.Unlock()
	if !relay.healthy() {
		return nil, fmt.Errorf("wslc pool %s control-plane relay: %w", poolID, sandbox.ErrNotFound)
	}
	return relay, nil
}

func runningVM(poolID string) *dockerworker.VMInfo {
	return &dockerworker.VMInfo{ID: "wslc-" + poolID, Status: sandbox.StatusRunning, HostedHere: true}
}

func validatePoolID(poolID string) error {
	if !validPoolID.MatchString(poolID) || poolID == "." || poolID == ".." || strings.Contains(poolID, "..") {
		return fmt.Errorf("invalid pool ID %q", poolID)
	}
	return nil
}

// GuestImageBuildSpec reports that there is nothing here to build: the guest is a WSL distribution the platform installs and updates.
func (d *Driver) GuestImageBuildSpec() (dockerworker.GuestImageBuildSpec, error) {
	return dockerworker.GuestImageBuildSpec{}, fmt.Errorf("the wslc backend has no guest image to build: %w", sandbox.ErrGuestImageBuildUnsupported)
}
