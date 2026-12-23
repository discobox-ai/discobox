package sandboxruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pkg/tarsums"
	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"
	"github.com/discobox-ai/discobox/pool-agent/boxvolumes"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/x/id"
	"github.com/discobox-ai/x/pkg/sharedrun"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/buildkitagent"
	"github.com/discobox-ai/discobox/pool-agent/childproc"
	"github.com/discobox-ai/discobox/pool-agent/execidentity"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/imagereap"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

const (
	// SandboxAgentPort is the port the sandbox-agent's HTTP API listens on
	// inside every sandbox, which callers of SandboxDialer name to reach it.
	SandboxAgentPort = 3003
	// A pass is one container inspect and one loopback GET, so the interval is
	// what actually bounds how late a ready sandbox is noticed. It is short
	// because this is create latency a person waits through, and because a pass
	// lists no containers and costs well under a millisecond.
	sandboxAgentPollInterval = 25 * time.Millisecond
	// A boot still not answering after sandboxAgentFastPollWindow is a slow
	// one, on a host that is likely loaded, and is polled at
	// sandboxAgentSlowPollInterval from then on: the wait can run for minutes
	// (agentReadyBound), and forty Docker inspects and health checks a second
	// for all of it would add to the load that is slowing it.
	sandboxAgentFastPollWindow   = 10 * time.Second
	sandboxAgentSlowPollInterval = 250 * time.Millisecond
	// sandboxAgentInspectTimeout bounds one pass's container inspect, so a
	// daemon that hangs is seen as one that does not answer before the wait
	// ends. It is long because a daemon on a loaded host is slow too.
	sandboxAgentInspectTimeout = 30 * time.Second

	// The pool host provisions host-backed roots and mounts them at these
	// fixed container paths. The sandbox-agent (running as PID 1) wires
	// everything else from these primary volumes; see ADR 0007.
	sandboxDataMount    = "/.discobox/data"
	sandboxCacheMount   = "/.discobox/cache"
	sandboxConfigMount  = "/.discobox/config"
	sandboxSourcesMount = "/.discobox/sources"
	// Source data is not a primary volume mounted whole. Each source with a
	// resolved data key gets its pool-shared backing directory bound beneath
	// this root by its sandbox-local slug.
	sandboxSourceDataMount = "/.discobox/data-per-source"

	// sandboxSecretsMount is bound outside /run: systemd (PID 1 inside the
	// sandbox) mounts a fresh tmpfs over /run early in boot, which would
	// shadow a Docker bind mount placed directly at /run/discobox/secrets.
	// sandbox-agent's boot process rebinds this onto /run/discobox/secrets
	// after that tmpfs is up, the same way it already does for
	// /.discobox/config -> /etc/discobox. It is a separate mount from the
	// config volume (not nested under it) because it is live-refreshed
	// independently of sandbox.json — a resolved sentinel can change
	// (rotation, grant approval, OAuth refresh) without touching the
	// sandbox's static config (ADR 0012 §3).
	sandboxSecretsMount = "/.discobox/secrets" //nolint:gosec // Filesystem path, not a credential.

	sandboxLabelSandbox = "discobox.sandbox_id"
	// sandboxLabelSpec records the spec fingerprint the container was built
	// from (ADR 0017 §5). Comparing it is how the runtime decides drift: one
	// check covers the image pin, resources, sources, and anything added to the
	// spec later, because the control plane hashes the whole manifest.
	sandboxLabelSpec = "discobox.spec_fingerprint"
)

var (
	ErrNotFound = errors.New("sandbox not found")
	// ErrNoContainer is a sandbox this pool holds the tree of and has no
	// container for: one being rebuilt, or one whose container was lost and
	// that nothing is rebuilding. Separate from ErrNotFound because the sandbox
	// is not missing, and the answer the caller can act on is repair.
	ErrNoContainer = errors.New("sandbox has no container on this pool: it is being rebuilt, or it needs repair")
	// ErrRepositoryNotFound is the sandbox being there and the repository asked
	// of it not being. Separate from ErrNotFound because the two send a client
	// somewhere completely different: one means the sandbox is gone, the other
	// that this slug names no source on it.
	ErrRepositoryNotFound = errors.New("sandbox git repository not found")
	ErrAlreadyExists      = errors.New("sandbox already exists")
	// ErrImageUnavailable is the pool having nothing to build a sandbox's
	// container from: a sandbox base image neither it nor its registry has,
	// or a sandbox pinned to no platform (ErrUndelivered). It is not
	// transient, so the way forward is a change — the pool's image setting, or
	// an upgrade that re-pins the sandbox — not another attempt.
	ErrImageUnavailable = errors.New("sandbox image is not available")
	// ErrUndelivered is a sandbox from before bundles, pinned to the runnable
	// harness image it ran and to no platform, needing a container: no
	// harness is an image any more (ADR 26-10-16-423 §10), and the re-pin
	// that moves it onto its bundles is the control plane's.
	ErrUndelivered = fmt.Errorf("%w: it is pinned to no platform bundle, and no harness runs as an image any more; upgrade or repair it to move it onto its bundles", ErrImageUnavailable)
	// ErrPowerDownRefused is a power-down the sandbox did not confirm, or one
	// for a sandbox that was not running to confirm it. Nothing changed.
	ErrPowerDownRefused = errors.New("the sandbox does not confirm the power-down")
	// ErrNotRunning is an instruction that needs the sandbox running — a
	// suspend — finding it not. Nothing changed.
	ErrNotRunning = errors.New("the sandbox is not running")
	// ErrUnsupported is an operation this pool's runtime cannot carry out
	// for any sandbox, such as exporting a machine's disk. Nothing changed.
	ErrUnsupported = errors.New("this pool's sandbox runtime does not support it")
)

// PowerDownReason is why the control plane is powering a sandbox down: it
// reported itself idle, it asked to sleep (ADR 26-10-16-337 §5), or its
// primary terminal's shell exited (ADR 26-11-16-372 §2), or it was idle while
// waiting on a person (ADR 26-12-02-054). Only sleep and blocked may freeze
// (Freezes); every other reason stops.
type PowerDownReason string

const (
	PowerDownIdle  PowerDownReason = "idle"
	PowerDownSleep PowerDownReason = "sleep"
	PowerDownExit  PowerDownReason = "exit"
	// PowerDownBlocked is idle while waiting on a person: frozen where the
	// runtime can, as a sleep is, so the wait carries on when the answer
	// thaws it (ADR 26-12-02-054 §3).
	PowerDownBlocked PowerDownReason = "blocked"
)

// Freezes reports whether a runtime that can freeze freezes for the reason
// rather than stopping: a sleep keeps what the agent asked to keep, and a
// blocked sandbox keeps the wait the answer comes back to.
func (r PowerDownReason) Freezes() bool {
	return r == PowerDownSleep || r == PowerDownBlocked
}

// Wake is a sandbox's earliest pending wake, as its confirmation of a
// power-down carried it; zero when it has none. Unconfirmed is a power-down
// carried out without a confirmation, its agent unreachable, which carries no
// wake (ADR 26-12-09-943).
type Wake struct {
	At          time.Time
	Name        string
	Unconfirmed bool
}

// Sandbox is the pool-local runtime view of a sandbox instance.
type Sandbox struct {
	ID        string
	SandboxID string
	Status    Status
	// stateHeld is a machine's Status that was not read from its driver: the
	// one last seen when the driver could not be asked (MachineSandboxRuntime
	// status, through sandbox), or the one last seen or recorded where the
	// driver is never asked (recordedSandbox).
	stateHeld bool
	Image     string
	CreatedAt time.Time
	StartedAt *time.Time
	StoppedAt *time.Time
	Error     string
	Metadata  map[string]string
	Ports     []AssignedPort
	Env       map[string]string
	// StartedFrom is what its container or machine was made from, nil when
	// the pool cannot say (ADR 26-11-17-316 §5).
	StartedFrom *StartedFrom
	// SourceDeliveries is what a create's source pull delivered (WithSourcePull);
	// only a create's answer carries it.
	SourceDeliveries map[string]sourcecache.Delivery
}

// GitRepositoryLocation is the on-host location of a source's origin
// repository, together with the OS identity that owns it: the sandbox user
// for the bare origin made for one sandbox, and the pool agent itself for a
// cache. The git CGI backend must run as this identity, or it trips git's
// dubious-ownership check against the repository.
type GitRepositoryLocation struct {
	Path string
	// UID and GID are the owning user. A negative value means the caller
	// should not attempt to change identity — used by the in-memory runtime,
	// whose repository paths are simply owned by whichever user is running
	// the process (there is no sandbox container user to impersonate).
	UID int
	GID int
	// Namespace is the Git namespace the repository is served in: a source's
	// namespace of this pool's cache (ADR 26-10-10-545). Empty for a
	// repository served whole.
	Namespace string
	// FetchOnly serves the repository as a sandbox reaches its own origin in
	// a shared cache: upload-pack alone, confined to what the namespace
	// advertises (githttp.ServeBackend).
	FetchOnly bool
	// Release, when set, is called once the request has been served: a cache
	// is held against collection for as long as something reads it.
	Release func()
}

// AssignedPort describes a runtime-assigned port mapping.
type AssignedPort struct {
	ContainerPort int
	HostPort      int
	HostIP        string
	Protocol      string
}

// Status is the pool-local runtime status.
type Status string

const (
	StatusCreated Status = "created"
	StatusRunning Status = "running"
	// StatusSuspended is a container frozen whole (ADR 26-10-16-420 §1), or
	// a machine the pool froze (ADR 26-11-21-395 §4): it holds its memory and
	// every process, and nothing in it runs or answers. Docker calls it
	// running; nothing that reaches into a sandbox may.
	StatusSuspended Status = "suspended"
	// StatusPaused is a machine its provider paused, which the pool did not
	// freeze (Archil at a session's limit; ADR 26-11-16-619 §5): not
	// running, so a start resumes it (engine.Start), and the machine state
	// poll resumes it too (resumePaused). It holds its memory and runs
	// nothing, as a frozen container does, so it is reported as that pause:
	// `suspended` on the state channel (stateFromStatus), in the pool API's
	// runtime status and on a read refused for it (pool-agent/server).
	StatusPaused  Status = "paused"
	StatusStopped Status = "stopped"
	StatusFailed  Status = "failed"
	StatusRemoved Status = "removed"
)

// Runtime performs local sandbox operations for one pool agent.
type Runtime interface {
	ObserveAgentReachability(sandboxID string, observedAt time.Time, observation AgentObservation)
	PublishSandboxProgress(context.Context, SandboxProgressObservation)
	// ListSandboxes is every sandbox with a container on this pool, running or
	// stopped. It is the runtime half of a sandbox, and an archived one has
	// none — see StoredSandboxIDs for the durable half.
	ListSandboxes(ctx context.Context) ([]*Sandbox, error)
	// StoredSandboxIDs is every sandbox whose durable tree this pool holds,
	// container or not.
	//
	// It is a superset of ListSandboxes and exists because the two halves of a
	// sandbox do not end together: archiving drops the container and keeps the
	// tree by intent (ADR 0022 §6), and a sandbox whose container was lost out
	// of band keeps one too until the reaper's retention expires. Both are
	// still occupying the disk they occupied while running, so anything
	// accounting for storage has to see them (ADR 0071 resource accounting §7).
	StoredSandboxIDs(ctx context.Context) ([]string, error)
	// RecordSend records that a send was relayed to the sandbox's terminal at
	// at, and LastSend reads the latest, zero for a sandbox never sent to: a
	// task is the sandbox's model responses since its latest send (ADR
	// 26-12-01-953 §6). It outlives the agent, and goes with the sandbox's
	// tree.
	RecordSend(ctx context.Context, sandboxID string, at time.Time) error
	LastSend(ctx context.Context, sandboxID string) (time.Time, error)
	GetSandbox(ctx context.Context, sandboxID string) (*Sandbox, error)
	// FenceDestinations records req's sandbox's destination rule and loads the
	// pool's rules for it, so that what the pool does for the sandbox before
	// its box exists (fetching its Git sources) is held to the rule from the
	// first request. CreateSandbox does the same, later.
	FenceDestinations(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) error
	// CancelOperations ends the context of every power operation the runtime
	// accepted and still runs, which leaves each stalled, and waits until ctx
	// ends for them to finish: what an exiting agent does rather than leave
	// them for its exit to kill (ADR 26-12-12-825 §6).
	CancelOperations(ctx context.Context)
	// CreateSandbox is an operation the runtime owns once it accepts it: it runs
	// to its end whether or not ctx does, and a source pull marked on ctx
	// (WithSourcePull) runs beside it from then on (ADR 26-12-12-825 §1).
	CreateSandbox(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) (*Sandbox, error)
	UpdateSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxUpdateRequest) (*Sandbox, error)
	// ArchiveSandbox drops the sandbox's container and disposable state and
	// keeps its durable tree, so it can be reinstantiated by a later create
	// (ADR 0022 §6).
	ArchiveSandbox(ctx context.Context, sandboxID string) error
	// DeleteSandbox removes the container AND the durable tree, and the
	// sandbox's audit trail in the pool proxy, and returns only once the data
	// is gone: the control plane's delete is confirmed rather than accepted
	// (ADR 0022 §3, ADR 26-11-14-896 §5).
	DeleteSandbox(ctx context.Context, sandboxID string) error
	// DiskUsage is what the runtime's own store holds for this pool, which
	// the pool's storage sweep cannot walk: each box's writable layer, and
	// the images and other layers (ADR 26-11-14-896 §§1-3). It is called on
	// the sweep's schedule, never on the reporting tick, since it costs
	// about what a walk does.
	DiskUsage(ctx context.Context) (DiskUsage, error)
	// Snapshots is the snapshots the pool holds, the builds under way and
	// the plans that failed to build, as its resource report carries them
	// on every report (ADR 26-11-17-316 §§1-2).
	Snapshots(ctx context.Context) (*SnapshotReport, error)
	// SnapshotBuildLogs writes the feature logs of the build keyed key: read
	// through its box while it runs, or what its failure kept (ADR
	// 26-11-23-004 §§4, 6).
	SnapshotBuildLogs(ctx context.Context, key string, req SnapshotLogsRequest, w io.Writer) error
	// SnapshotBuildExec starts a command in the box of the build keyed key,
	// which keeps the build from being committed (ADR 26-11-23-004 §5). The
	// context it returns ends when the build does.
	SnapshotBuildExec(ctx context.Context, key string, req machine.ExecRequest) (machine.Process, context.Context, error)
	// ExportTree streams the sandbox's durable tree as a tar archive, and
	// ImportTree restores one for a sandbox this pool does not hold yet. They
	// are the two halves of moving a discobox between servers (ADR 0123), and
	// they deal only in the tree: neither touches a container.
	//
	// An export reads `data` and `sources` with the sandbox's own image, which
	// is why it is told the image (ADR 0129 §1).
	ExportTree(ctx context.Context, sandboxID string, delivered assetcache.Delivery) (io.ReadCloser, error)
	ImportTree(ctx context.Context, sandboxID string, tree io.Reader) error
	// SyncKnownPools reaps the agent-created footprint (sandbox containers and
	// host data/proxy subtrees) of any pool on this shared host daemon whose ID
	// is not in knownPoolIDs. It is how a shared-daemon (local docker) setup
	// reclaims whole orphaned pools; the caller is the control plane, which owns
	// the authoritative pool set.
	//
	// listedAt is when, on this agent's clock, the control plane began reading
	// that set: a pool whose row committed after it is missing through no fault
	// of its own, so anything made since is spared. Zero spares nothing.
	SyncKnownPools(ctx context.Context, knownPoolIDs []string, listedAt time.Time) error
	// ClearCache stops every running sandbox on this pool, empties the pool's
	// caches — the sandbox cache, the build cache, the registry, the proxy's
	// response cache and unused images — and returns the sandboxes it stopped.
	// It answers once they are empty and starts nothing again afterwards (see
	// clearcache.go).
	ClearCache(ctx context.Context) ([]string, error)
	// Power operations instruct and report acceptance only; the resulting state
	// is published by the state reporter (ADR 0017 §§9-10, see power.go).
	StartSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error
	StopSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error
	RestartSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error
	// SuspendSandbox freezes a running sandbox whole (ADR 26-10-16-420 §3).
	// It never stops it instead: a runtime that cannot freeze it errors and
	// changes nothing. A suspended sandbox is accepted as it is, and one that
	// is not running is ErrNotRunning. Every start thaws it.
	SuspendSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error
	// PowerDownSandbox powers a sandbox down on its own request
	// (ADR 26-10-16-337 §5): under the power lock it asks the sandbox to
	// confirm reason, fresh, and refuses with ErrPowerDownRefused when the
	// sandbox is not running or does not confirm. A confirmed idle stops it; a
	// confirmed sleep freezes it where the runtime can and stops it otherwise.
	// It returns the sandbox's earliest pending wake.
	PowerDownSandbox(ctx context.Context, sandboxID string, reason PowerDownReason) (Wake, error)
	// EnsureSandboxRunning starts a stopped sandbox, or thaws a suspended
	// one, on demand, for the
	// sandbox-directed routes and the control plane's own ensure
	// (ADR 0017 §12, ADR 26-10-12-711 §2), and returns once its agent answers.
	// A sandbox this pool holds without a container is answered at once with
	// ErrNoContainer: whether a rebuild is coming is the control plane's to
	// know.
	EnsureSandboxRunning(ctx context.Context, sandboxID string) error
	// SandboxBooting reports whether the sandbox's container is up but its
	// sandbox agent has not answered yet: Docker calls it running, and nothing
	// in it can be reached.
	SandboxBooting(sandboxID string) bool
	// AwaitSandboxBoot waits out a boot of the sandbox that is under way and
	// starts nothing: it returns at once for a sandbox that is not booting.
	// A boot can end without the sandbox up, so a caller that waited looks at
	// the sandbox again.
	AwaitSandboxBoot(ctx context.Context, sandboxID string) error
	// AwaitBackground waits, until ctx ends, for every boot and snapshot
	// build this process began to end: a draining agent's last wait (ADR
	// 26-11-26-536 §3).
	AwaitBackground(ctx context.Context) error
	// GitOriginPath is the repository behind a source's origin route, as the
	// sandbox itself reaches it: its namespace of this pool's cache, served
	// fetch-only (ADR 26-10-10-545 §7), or the bare origin repository an
	// earlier pool made for the sandbox, which a client pushes into (ADR
	// 0058 §3).
	GitOriginPath(ctx context.Context, sandboxID, slug string) (GitRepositoryLocation, error)
	// GitCache is this pool's cache of Git, which clients deliver sources
	// into (ADR 26-10-10-545 §2).
	GitCache() *gitcache.Store
	// BindSourcePull decides how a source of the sandbox is pulled from
	// remote, the URL the pull fetches (ADR 26-12-21-520 §§2–3), from the
	// sandbox's bindings as the pool's proxy holds them: through the proxy
	// with the one git route binding for it, not at all when more than one
	// is, and anonymously, as before, when none is. Within a create's source
	// pull it first waits for the create to stage that policy. The caller
	// closes what it returns once the pull has ended.
	BindSourcePull(ctx context.Context, sandboxID string, remote *url.URL) (SourcePullBinding, error)
	// SandboxDialer resolves how to reach port inside the sandbox — its agent
	// on SandboxAgentPort, or a port something in it listens on — and returns
	// the dial for it (ADR 0126 §5). A sandbox that cannot be reached at all
	// is an error here, so a caller can answer it before sending anything.
	SandboxDialer(ctx context.Context, sandboxID string, port int) (*Dialer, error)
	// ConvergeRuntimeConfig delivers the sandbox's runtime-config document when
	// the revision its agent reports having applied is older than the one the
	// pool has decided (ADR 0126 §3). The status poll calls it with what each
	// sandbox reports, so a delivery that did not land is repaired rather than
	// assumed, and a changed idle timeout or renewed credential reaches a
	// sandbox that is already running. advertised is what the sandbox's
	// status says its agent takes: the document carries a field only to an
	// agent that does, because one that predates it refuses a whole delivery
	// over it.
	ConvergeRuntimeConfig(ctx context.Context, sandboxID string, applied int64, advertised Advertised) error

	// The rest run until ctx ends, and the agent starts each once.
	//
	// WatchSandboxStates is the state channel (ADR 0017 §10, statereport.go):
	// what the runtime observes about power state, as deltas and as a complete
	// sync on start and on an interval, from whatever source it watches.
	WatchSandboxStates(ctx context.Context, logger *slog.Logger, publish func(context.Context, SandboxStateBatch) error)
	// WatchSandboxProgress holds the sink provisioning progress is reported to
	// by whatever is doing the work (ADR 0039).
	WatchSandboxProgress(ctx context.Context, publish func(context.Context, SandboxProgressObservation) error)
	// WatchSandboxVolumes reaps the durable trees of sandboxes the control
	// plane no longer holds (ADR 26-10-01-876).
	WatchSandboxVolumes(ctx context.Context, logger *slog.Logger, held HeldSandboxes)
	// WatchProxyMaterial reclaims the pool proxy's per-sandbox material for
	// sandboxes this runtime no longer has.
	WatchProxyMaterial(ctx context.Context, logger *slog.Logger)
}

var (
	_ Runtime = (*DockerSandboxRuntime)(nil)
	_ Runtime = (*MemorySandboxRuntime)(nil)
)

// DockerSandboxRuntime launches sandboxes as Docker containers inside a pool.
type DockerSandboxRuntime struct {
	sandboxCore
	client *client.Client
	// sharedMemoryBytes sizes each sandbox container's /dev/shm; zero is
	// Docker's 64 MiB default.
	sharedMemoryBytes int64
	// hostStateRoot is where the daemon sees root's state; empty means it
	// sees the paths root itself names. It is applied, through root, only where a path is
	// handed to the daemon (daemonPath), so root and its translation are one.
	hostStateRoot string
	// agentInspectTimeout bounds one container inspect of the wait for a
	// sandbox agent; zero is sandboxAgentInspectTimeout. Only a test sets it.
	agentInspectTimeout time.Duration
	// starts holds every operation that can start a container, so a cache
	// clear can keep sandboxes down while it empties the caches; clearRuns
	// runs the clear under way, which concurrent requests share (see
	// clearcache.go).
	starts    startGate
	clearRuns sharedrun.Group[[]string]
	// sandboxBaseImage is the provider's sandbox base image, which every
	// sandbox delivered its platform runs (ADR 26-10-16-423 §10).
	sandboxBaseImage string
	// dedicatedDaemon is whether the daemon is this pool's alone
	// (DockerSandboxRuntimeConfig.DedicatedDaemon).
	dedicatedDaemon bool
}

type DockerSandboxRuntimeConfig struct {
	GetRuntimeIntent      func(context.Context, string, int64) (sandboxconfig.PublishedSandboxRuntime, error)
	CompleteSuspend       func(context.Context, string, string, int64) error
	AuthorizeStart        func(context.Context, string, int64) error
	ProjectID             string
	PoolID                string
	ControlPlanePublicKey string
	// AgentTLS has every sandbox made from now on serve its agent's API over
	// TLS, the pool's setting (ADR 26-10-29-481 §3).
	AgentTLS bool
	// Root is where the runtime reads and writes pool state: the pool
	// container's, layout.Container().
	Root layout.Root
	// HostStateRoot is where this pool's Docker daemon sees Root's state.
	// Empty means it sees the paths Root itself names.
	HostStateRoot string
	// SandboxIdleTimeout is how long a sandbox runs idle before it powers
	// itself off (ADR 0108). Zero leaves the sandbox-agent's default.
	SandboxIdleTimeout time.Duration
	// PoolEndpoints is where the pool serves its sandboxes, as their
	// bootstraps name it (proxyagent.PoolEndpoints).
	PoolEndpoints sandboxconfig.PoolEndpoints
	// IdentityKey is the pool's identity key, which signs the runtime-config
	// documents the pool delivers its sandboxes (ADR 26-10-08-127 §3).
	IdentityKey ed25519.PrivateKey
	// SharedMemoryBytes is the size of every sandbox container's /dev/shm.
	// Zero leaves Docker's default of 64 MiB.
	SharedMemoryBytes int64
	// Platform is the one platform the pool hosts, which every sandbox it
	// runs is (ADR 0145 §1), and so the one every path inside them is judged
	// by.
	Platform platform.Platform
	// SandboxBaseImage is the provider's sandbox base image
	// (EnvSandboxBaseImage), which a sandbox delivered its platform runs.
	SandboxBaseImage string
	// AgentLayers is the pool's asset cache, which a delivered sandbox's
	// agent layer is read from.
	AgentLayers AgentLayers
	// Audit is the pool proxy's audit, which a purge takes the sandbox's
	// trail from. It is required: a purge that could not take it would
	// report the sandbox's data gone while its recorded traffic is not.
	Audit AuditPurger
	// GitCache is the pool's Git cache. It is required, and is the one the
	// agent's status report reads its gitCache health condition from: a
	// cache's locks are held in process, so the pool has one Store.
	GitCache *gitcache.Store
	// DedicatedDaemon says the Docker daemon is this pool's own, on the
	// pool's data disk: every image and container on it is there for this
	// pool. Otherwise it is shared, with other pools or with the host's own
	// use, and only what is Discobox's is counted (DiskUsage).
	DedicatedDaemon bool
}

func NewDockerSandboxRuntime(cfg DockerSandboxRuntimeConfig) (*DockerSandboxRuntime, error) {
	if cfg.Audit == nil {
		return nil, errors.New("a Docker runtime needs the pool proxy's audit, which a purge takes a sandbox's trail from")
	}
	if cfg.GitCache == nil {
		return nil, errors.New("a Docker runtime needs the pool's Git cache")
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	r := &DockerSandboxRuntime{
		sandboxCore: sandboxCore{
			paths:                 sandboxpath.For(cfg.Platform),
			projectID:             cfg.ProjectID,
			poolID:                cfg.PoolID,
			controlPlanePublicKey: cfg.ControlPlanePublicKey,
			authorizeStart:        cfg.AuthorizeStart,
			getRuntimeIntent:      cfg.GetRuntimeIntent,
			completeSuspend:       cfg.CompleteSuspend,
			agentTLS:              cfg.AgentTLS,
			sandboxIdleTimeout:    cfg.SandboxIdleTimeout,
			poolEndpoints:         cfg.PoolEndpoints,
			identityKey:           cfg.IdentityKey,
			root:                  cfg.Root,
			gitCache:              cfg.GitCache,
			agentLayers:           cfg.AgentLayers,
			audit:                 cfg.Audit,
		},
		client:            cli,
		sharedMemoryBytes: cfg.SharedMemoryBytes,
		hostStateRoot:     cfg.HostStateRoot,
		sandboxBaseImage:  strings.TrimSpace(cfg.SandboxBaseImage),
		dedicatedDaemon:   cfg.DedicatedDaemon,
	}
	r.boxes = r
	return r, nil
}

func (r *DockerSandboxRuntime) ListSandboxes(ctx context.Context) ([]*Sandbox, error) {
	containers, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: r.filters("")})
	if err != nil {
		return nil, err
	}
	out := make([]*Sandbox, 0, len(containers.Items))
	for _, ctr := range containers.Items {
		inspect, err := r.client.ContainerInspect(ctx, ctr.ID, client.ContainerInspectOptions{})
		if err != nil {
			return nil, err
		}
		out = append(out, r.sandboxFromInspect(ctx, inspect.Container))
	}
	return out, nil
}

// StoredSandboxIDs reads the per-sandbox volume root, which is the same tree
// the volume reaper scans and is scoped to this pool — so it can never see
// another pool's data even on a shared daemon.
func (r *sandboxCore) StoredSandboxIDs(context.Context) ([]string, error) {
	return storedSandboxIDs(r.sandboxesRoot())
}

// RecordSend writes the time into the sandbox's tree, beside what is mounted
// into it. A sandbox with no tree has nothing to count a task against.
func (r *sandboxCore) RecordSend(_ context.Context, sandboxID string, at time.Time) error {
	if err := sendSandboxID(sandboxID); err != nil {
		return err
	}
	path := r.root.SandboxLastSend(r.projectID, r.poolID, sandboxID)
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return fsdurable.WriteFile(path, []byte(at.UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}

// sendSandboxID refuses an ID that would name a path outside the pool's
// sandbox trees.
func sendSandboxID(sandboxID string) error {
	if sandboxID == "" || sandboxID == "." || sandboxID == ".." || strings.ContainsAny(sandboxID, `/\`) {
		return fmt.Errorf("invalid sandbox ID %q", sandboxID)
	}
	return nil
}

// LastSend reads what RecordSend wrote; zero when it never ran.
func (r *sandboxCore) LastSend(_ context.Context, sandboxID string) (time.Time, error) {
	if err := sendSandboxID(sandboxID); err != nil {
		return time.Time{}, err
	}
	data, err := os.ReadFile(r.root.SandboxLastSend(r.projectID, r.poolID, sandboxID))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
}

// storedSandboxIDs is the pool-scoped core of the above, split out the way the
// reaper's is: root is the caller's, so it is testable without the absolute
// container path the runtime addresses its disk by.
//
// Every directory under it is a sandbox that has taken disk here, whatever
// became of its container. The names are deliberately not filtered against the
// control plane's list: the agent reports what is on its disk, and which of
// those still answer to a sandbox is the control plane's judgement to make,
// against the rows it holds.
func storedSandboxIDs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			// A pool that has never created a sandbox has no root yet, which
			// is no sandboxes rather than a failure.
			return nil, nil
		}
		return nil, err
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			ids = append(ids, entry.Name())
		}
	}
	return ids, nil
}

// AwaitSnapshot answers where CreateSandbox would build a container for a box
// its own egress restricts and its plan's snapshot is not built: a new one, or
// one whose spec changed. A container the create keeps, or settles in place,
// never waits. It is the common case, not all of them: a container rebuilt
// for its sources, its pins or its agent is asked about where it is built, so
// the create waits there, and only the early answer is missed.
func (r *DockerSandboxRuntime) AwaitSnapshot(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) error {
	if req == nil || !ownRestricted(req) {
		return nil
	}
	sandboxID := strings.TrimSpace(req.SandboxId)
	normalizeSandboxConfig(r.paths, &req.Config)
	existing, err := r.GetSandbox(ctx, sandboxID)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return nil //nolint:nilerr // the create reports what it cannot read
	default:
		if drifted, err := r.containerSpecDrifted(ctx, existing, req); err != nil || !drifted {
			return nil //nolint:nilerr // a container the create keeps is not a wait
		}
	}
	imageName, err := r.resolveImage(ctx, sandboxID, r.sandboxBaseImage)
	if err != nil {
		return nil //nolint:nilerr // the create reports an image it cannot get
	}
	_, _, _, err = r.deliveredImage(ctx, imageName, req)
	if errors.Is(err, ErrSnapshotPending) {
		return err
	}
	return nil
}

func (r *DockerSandboxRuntime) CreateSandbox(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) (*Sandbox, error) {
	sandboxID := ""
	if req != nil {
		sandboxID = strings.TrimSpace(req.SandboxId)
	}
	if sandboxID == "" {
		return nil, fmt.Errorf("sandbox ID is required")
	}
	// Validated before any container work, so a malformed request costs nothing
	// and fails saying what was wrong with it.
	if err := validateCreateRequest(sandboxID, req); err != nil {
		return nil, err
	}
	if delivery(req).Delivered() && r.sandboxBaseImage == "" {
		return nil, fmt.Errorf("sandbox %s is pinned to a platform, and this pool names no sandbox base image to run it on (%s)", sandboxID, EnvSandboxBaseImage)
	}
	// A create is an operation the agent owns once it accepts it (ADR
	// 26-12-12-825 §1): a server restart that ends the request does not cut
	// it, and the control plane's next create of the same admission joins it
	// or reads its outcome. It is accepted once it holds the start gate and
	// the sandbox's power lock and its plan's snapshot, if it waits for one,
	// is built.
	return runOp(ctx, &r.sandboxCore, opRun[*Sandbox]{
		id: sandboxID, kind: opCreate, admission: createAdmission(req),
		// A create can start a container, so it waits out a cache clear and
		// holds one off until it is done (see clearcache.go).
		//
		// Replacing a container is a power operation on this sandbox as much
		// as a start or a stop is, and it reads the power state it is
		// preserving (ADR 0021 §3). Taking the same per-sandbox lock is what
		// stops an auto-start (ADR 0017 §12) from racing the replacement.
		lock: func(ctx context.Context) (func(), error) { return r.lockGated(ctx, sandboxID, "create") },
		fence: func(ctx context.Context) error {
			if err := r.finishSuspend(ctx, sandboxID); err != nil {
				return err
			}
			if err := r.harnessCreateAllowed(sandboxID, req.HarnessChangeId.Or("")); err != nil {
				return err
			}
			if err := r.authorizeCreateStart(ctx, sandboxID, req); err != nil {
				return err
			}
			// The bundles it is pinned to, which are all
			// assets.discobox.internal answers it (ADR 26-10-16-423 §13).
			// Decided before the record is written, under the sandbox's
			// lock: every start reads its pins from the record, so one
			// written for a create that then waits would place its bundles
			// on the old container's root.
			return r.AwaitSnapshot(ctx, req)
		},
		joinFence: func(ctx context.Context) error { return r.authorizeCreateStart(ctx, sandboxID, req) },
		stands: func(ctx context.Context) bool {
			_, err := r.GetSandbox(ctx, sandboxID)
			return err == nil
		},
		body: func(ctx context.Context) (*Sandbox, error) {
			return withSourcePull(ctx, func(ctx context.Context) (*Sandbox, error) { return r.createAccepted(ctx, sandboxID, req) })
		},
	})
}

// createAccepted is a create from the point it was accepted, run on the
// agent's own context with the start gate and the sandbox's power lock held.
func (r *DockerSandboxRuntime) createAccepted(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest) (result *Sandbox, resultErr error) {
	defer func() {
		if resultErr == nil {
			resultErr = r.finishHarnessChange(sandboxID, req.HarnessChangeId.Or(""))
		}
	}()
	// The decision is made again where the container is built, and a wait
	// there leaves the sandbox as it found it, so the record is put back: every start reads its pins from it.
	prior, priorErr := assetcache.ReadRecord(r.sandboxRoot(sandboxID))
	if err := assetcache.WriteRecord(r.sandboxRoot(sandboxID), delivery(req)); err != nil {
		return nil, fmt.Errorf("record sandbox %s's bundles: %w", sandboxID, err)
	}
	defer func() {
		if errors.Is(resultErr, ErrSnapshotPending) && priorErr != nil {
			slog.WarnContext(ctx, "the bundle record before a waiting create was unreadable; the new one stays", "sandboxId", sandboxID, "error", priorErr)
		}
		if errors.Is(resultErr, ErrSnapshotPending) && priorErr == nil {
			if err := assetcache.WriteRecord(r.sandboxRoot(sandboxID), prior); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("restore sandbox %s's bundles: %w", sandboxID, err))
			}
		}
	}()
	// Before anything reads a source path: a sandbox from before the slug was
	// sent holds its sources under their old names, and every check below --
	// what is materialized, what is mounted, what the git route serves --
	// asks by slug.
	if err := r.adoptSourcePaths(ctx, sandboxID, sandboxSources(r.paths, req)); err != nil {
		return nil, err
	}
	// A container this create replaces takes its power state with it: an upgrade
	// restarts a running sandbox into the new image and leaves a stopped one
	// stopped (ADR 0021 §3).
	//
	// One the pool removed itself, for this create to rebuild, left a record of
	// its power state (rebuildRunningName).
	replacedRunning, err := r.rebuildsRunning(sandboxID)
	if err != nil {
		return nil, err
	}
	var replaced *Sandbox
	if existing, err := r.GetSandbox(ctx, sandboxID); err == nil {
		drifted, err := r.containerSpecDrifted(ctx, existing, req)
		if err != nil {
			return nil, err
		}
		// The control plane changed this sandbox's spec — an image upgrade
		// (ADR 0021 §1) or any other manifest edit.
		reason := "a spec change"
		if !drifted {
			// The container already exists, but a push-delivered source is only
			// materialized once the client has pushed, which necessarily happens
			// after the container was created and parked. This create is that
			// resume, so settle those sources rather than returning a sandbox
			// whose workspace is still empty.
			rebuild, err := r.settleSources(ctx, existing, req)
			if err != nil {
				return nil, err
			}
			// A delivered box applies its pins at every start, so pins that
			// moved while nothing its container is built from did restart it
			// rather than rebuild it (ADR 26-10-16-423 §7, as amended).
			moved, err := r.deliveredMoved(ctx, existing, req)
			if err != nil {
				return nil, err
			}
			// A container keeps its sandbox.json when its pins move in place,
			// and its agent pin can move with them or alone (deliveredMoved
			// compares the bundles), so an agent that does not read the file,
			// running or stopped, takes a new container, which writes one it
			// reads (ADR 26-11-24-519 §3).
			readsWritten := true
			if moved != movedBase && delivery(req).PlacesAgent() {
				if readsWritten, err = r.agentReadsWritten(ctx, sandboxID); err != nil {
					return nil, err
				}
			}
			switch {
			case rebuild:
				reason = "the project configuration its delivered source declares"
			case moved == movedBase:
				// The sandbox base image moved with them, which only a new
				// container takes.
				reason = "its pins and the sandbox base image moved"
			case !readsWritten:
				reason = "its agent pin moved to an agent that does not read its sandbox.json"
			case moved == movedPins && existing.Status == StatusRunning:
				// Restarted into them, keeping its store and what it
				// provisioned. An upgrade restarts a running sandbox and
				// leaves a stopped one stopped (ADR 0021 §3): a stopped one
				// boots on them next, and a suspended one when it is next
				// stopped and started.
				slog.InfoContext(ctx, "restarting sandbox into its moved bundles", "sandboxId", sandboxID)
				if err := r.stopLocked(ctx, sandboxID); err != nil {
					return nil, err
				}
				if err := r.startLocked(ctx, sandboxID, time.Time{}); err != nil {
					return nil, err
				}
				return r.observedSandbox(ctx, sandboxID)
			case replacedRunning && existing.Status != StatusRunning && existing.Status != StatusSuspended:
				// The record stands, so nothing has started since the pool
				// took the running container down: this is that container, its
				// removal cut short, or one an earlier create made and did not
				// start.
				reason = "the pool took it down for a rebuild that did not finish"
			case createStarts(req) && existing.Status == StatusCreated:
				// A create asked to start that finds the container built and
				// never started is finishing one whose request was lost in
				// between: the control plane sends a create again when the
				// agent it went to was replaced under it. It is rebuilt the
				// way the first attempt would have gone on to, started and
				// settled, rather than returned as done.
				//
				// Only a container that never started. A parked sandbox is
				// asked to start on every reconcile until its source is
				// pushed, and one that was stopped — by a person, by idling,
				// by its pool restarting — stays stopped until something acts
				// on it (ADR 26-10-12-711). A create lost after its container
				// booted is finished by that same next action.
				reason = "an earlier create of it that did not start it"
			default:
				return existing, nil
			}
		}
		// The container is replaced below, once the image the new one needs is
		// in hand; the sandbox's state lives in the pool-host binds prepared
		// below, not in the container, so it survives.
		replaced = existing
		// A suspended container is replaced by a running one: what it held
		// in memory goes with the container either way.
		replacedRunning = replacedRunning || existing.Status == StatusRunning || existing.Status == StatusSuspended
		slog.InfoContext(ctx, "replacing sandbox container",
			"sandboxId", sandboxID,
			"reason", reason,
			"specFingerprint", strings.TrimSpace(optString(req.Config.SpecFingerprint)),
			"running", replacedRunning)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	// A container is built at most twice per create: once from the project
	// layer recorded so far, and once more when the sandbox, having cloned its
	// primary source, reads a different one from it (settleSources). The
	// rebuild records the layer it read, so a third would mean the layer
	// changed under the create, which is answered as a failure rather than a
	// loop.
	for builds := 0; ; builds++ {
		sb, rebuild, err := r.buildSandboxContainer(ctx, sandboxID, req, replaced, replacedRunning)
		if err != nil || !rebuild {
			return sb, err
		}
		if builds > 0 {
			return nil, fmt.Errorf("sandbox %s: its project layer changed again after the container was rebuilt for it", sandboxID)
		}
		slog.InfoContext(ctx, "replacing sandbox container", "sandboxId", sandboxID,
			"reason", "the project configuration its delivered source declares", "running", true)
		replaced, replacedRunning = sb, sb.Status == StatusRunning
	}
}

// createStarts reports whether a create asks for the sandbox to be started.
// Only an explicit ask counts here: a create that finds the container already
// built starts it on nothing less (ADR 0017 §13).
func createStarts(req *workerapimodel.PoolSandboxCreateRequest) bool {
	start, ok := req.Config.Start.Get()
	return ok && start
}

// buildSandboxContainer builds the sandbox's container, replacing replaced
// when there is one, and starts it when the create asks for that or the
// container it replaces was running. A container that started is settled on
// its sources before this returns (settleSources); it reports a rebuild when
// the project layer its primary source declares is not the one it was built
// with, and returns that container for the caller to replace.
func (r *DockerSandboxRuntime) buildSandboxContainer(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest, replaced *Sandbox, replacedRunning bool) (*Sandbox, bool, error) {
	// No harness is an image (ADR 26-10-16-423 §10): every container is the
	// provider's sandbox base image with its bundles applied, so one pinned
	// to no platform has nothing to be built from. A sandbox from before
	// bundles keeps a container it has as long as its spec does not move
	// (CreateSandbox), and is built again once it is pinned to its bundles.
	if !delivery(req).Delivered() {
		return nil, false, fmt.Errorf("sandbox %s: %w", sandboxID, ErrUndelivered)
	}
	normalizeSandboxConfig(r.paths, &req.Config)
	config := req.Config
	imageName, err := r.resolveImage(ctx, sandboxID, r.sandboxBaseImage)
	if err != nil {
		return nil, false, err
	}
	// The snapshot of its plan when there is one (ADR 26-10-16-423 §8).
	imageName, snapshot, startedReason, err := r.deliveredImage(ctx, imageName, req)
	if err != nil {
		return nil, false, err
	}
	// What its sandbox.json is written as, settled before the container it
	// replaces is removed: an agent that reads nothing this pool writes is
	// refused with the sandbox keeping that container (ADR 26-11-24-519 §2).
	bootstrapVersion, err := r.sandboxConfigFor(ctx, sandboxID)
	if err != nil {
		return nil, false, err
	}
	if replaced != nil {
		// Only now, with the new image on the host: obtaining it is the step a
		// re-pin fails at, and a sandbox that cannot get its new image keeps the
		// container it had rather than being left with none (ADR 26-10-01-876 §4).
		if replacedRunning {
			// Stop it the way a stop would, so the sandbox-agent tears its execs
			// down and flushes their logs instead of being killed outright.
			r.publishSandboxState(ctx, sandboxID, StateStopping, replaced.StartedFrom)
			if err := r.stopContainer(ctx, sandboxID, replaced.ID); err != nil && !cerrdefs.IsNotFound(err) {
				return nil, false, fmt.Errorf("stop sandbox container for a spec change: %w", err)
			}
		}
		// What a container from before ADR 26-11-14-302 kept at the working
		// root is in its own layer, which removing it deletes (§3).
		if err := r.stashWorkingRoot(ctx, sandboxID, replaced.ID); err != nil {
			return nil, false, err
		}
		if _, err := r.client.ContainerRemove(ctx, replaced.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return nil, false, fmt.Errorf("remove sandbox container for a spec change: %w", err)
		}
	}
	user := resolveSandboxUser(r.paths, req)
	r.publishSandboxPhase(ctx, sandboxID, PhasePreparingVolumes)
	mounts, err := r.prepareSandboxVolumes(ctx, sandboxID, req, user)
	if err != nil {
		return nil, false, err
	}
	// The bootstrap is built from the project layer recorded for the sandbox:
	// none until it has cloned its primary source, and from then on the one
	// settling read from it (settleSources).
	project, err := r.readProjectLayerRecord(sandboxID)
	if err != nil {
		return nil, false, err
	}
	primary := ""
	if _, hasPrimary := req.Config.Source.Get(); hasPrimary {
		// The primary source is always first when present (sandboxSources).
		primary = sandboxSources(r.paths, req)[0].slug
	} else {
		// Only the primary source carries a project layer.
		project.Project = nil
	}
	project.Source = &primary
	if err := r.writeProjectLayerRecord(sandboxID, project); err != nil {
		return nil, false, err
	}
	proxyEnv, err := r.stageSandbox(ctx, sandboxID, req)
	if err != nil {
		return nil, false, err
	}
	// The bootstrap: placed before the container exists, and the one thing the
	// pool ever writes into the sandbox's config volume (ADR 0126 §3).
	if err := r.writeSandboxHarnessConfig(ctx, sandboxID, imageName, bootstrapVersion, req, proxyEnv, project.Project); err != nil {
		return nil, false, err
	}
	baseEnv := mergeEnv(map[string]string(optSandboxConfigEnv(config.Env)), proxyEnv)
	name := sandboxContainerName(r.poolID, sandboxID)
	cfg := &container.Config{
		Image:    imageName,
		Hostname: sandboxconfig.Hostname(sandboxID),
		Labels:   r.labels(sandboxID, strings.TrimSpace(optString(config.SpecFingerprint)), projectLayerDigest(project.Project), snapshot, startedReason),
		Env:      envList(envWithSandboxUser(baseEnv, user)),
		// No WorkingDir. Its PID 1 is systemd, which runs from /, and every
		// exec is the sandbox agent's own; where the harness starts reaches it
		// through sandbox.json (sourceStartDirectory, ADR 26-10-15-664 §3). A
		// WorkingDir the image lacks is only a path Docker creates root-owned
		// in the container's layer, under home for a checkout kept at its host
		// path, where the sandbox user then cannot write and nothing in boot
		// hands it over (#234, ADR 26-10-15-417).
		AttachStdout: true,
		AttachStderr: true,
		Tty:          true,
	}
	// systemd is PID 1 on every sandbox (ADR 26-10-10-767 §1). The sandbox
	// base image is the provider's, like any machine image, and is told (ADR
	// 26-10-16-423 §§7, 10).
	cfg.Entrypoint = []string{"/sbin/init"}
	cfg.Cmd = []string{}
	hostCfg, netCfg := r.boxConfig(mounts, requestedSize(req))
	r.publishSandboxPhase(ctx, sandboxID, PhaseCreatingContainer)
	created, err := r.client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg, NetworkingConfig: netCfg, Name: name})
	if err != nil {
		return nil, false, err
	}
	// Before anything starts it, whether or not this create does: the
	// working root a removed container had in its layer, for boot to move
	// onto the data root (ADR 26-11-14-302 §3).
	if err := r.restoreWorkingRoot(ctx, sandboxID, created.ID); err != nil {
		return nil, false, err
	}
	// A create that is not asked to start leaves the container built and down.
	// That is what makes rebuilding a sandbox whose container was lost a
	// restoration rather than a resurrection: the sandbox exists again, and
	// whoever wants it running starts it (ADR 0017 §13).
	//
	// Replacing a running container is the exception, and the flag cannot veto
	// it: Start is first-create intent, not a desired power state for a sandbox
	// that already exists, so the two inputs only ever add a start (ADR 0021 §4).
	if !config.Start.Or(true) && !replacedRunning {
		sb, err := r.observedSandbox(ctx, sandboxID)
		return sb, false, err
	}
	r.publishSandboxState(ctx, sandboxID, StateStarting, startedFromLabels(cfg.Labels))
	r.publishSandboxPhase(ctx, sandboxID, PhaseStartingContainer)
	if err := r.placeAgent(ctx, sandboxID, created.ID); err != nil {
		return nil, false, err
	}
	boot := r.beginBoot(sandboxID)
	if _, err := r.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		r.endBoot(sandboxID, boot, err)
		return nil, false, err
	}
	r.rebuildStarted(ctx, sandboxID)
	// The container is up and the agent inside it is not yet answering. This is
	// the last phase the pool agent can see: what happens after it is the
	// sandbox agent's own boot, which reports on no channel this one owns
	// (ADR 0060).
	r.publishSandboxPhase(ctx, sandboxID, PhaseWaitingForAgent)
	if err := r.finishBoot(ctx, sandboxID, boot, time.Time{}); err != nil {
		return nil, false, err
	}
	// The sandbox clones its sources now that its agent has the document
	// naming them, and the create settles on them before it returns, as a
	// pool that cloned them itself used to before the container existed.
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil {
		return nil, false, err
	}
	rebuild, err := r.settleSources(ctx, sb, req)
	if err != nil || rebuild {
		return sb, rebuild, err
	}
	sb, err = r.observedSandbox(ctx, sandboxID)
	return sb, false, err
}

// stageSandbox writes what the pool keeps for a sandbox before its box
// exists: its proxy material, and its sentinels, egress policy and gateways,
// which the proxy reads before the sandbox's first request, and its
// runtime-config document's secrets and sources, delivered once its agent
// answers (finishBoot). It returns the proxy environment the sandbox's
// bootstrap carries.
func (r *sandboxCore) stageSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest) (map[string]string, error) {
	// The origins its runtime-config document names, before the box exists,
	// whatever runtime boots it: the sandbox fetches every source from this
	// pool's git-origins route, which serves what is set up here.
	if err := r.prepareSourceOrigins(ctx, sandboxID, req); err != nil {
		return nil, err
	}
	proxyMaterial, err := proxyagent.EnsureSandboxMaterial(r.root, r.projectID, r.poolID, sandboxID)
	if err != nil {
		return nil, err
	}
	sentinels, _ := req.Sentinels.Get()
	rawSecrets, _ := req.RawSecrets.Get()
	sentinelGrants, _ := req.SentinelGrants.Get()
	sentinelRoutes, _ := req.SentinelRoutes.Get()
	sentinelGenerations, _ := req.SentinelGenerations.Get()
	sshIdentities, _ := req.SshIdentities.Get()
	// The credential environment is decided from the pool's records of which
	// harness secrets are read from a file and of the secrets' metadata, so
	// both are recorded first.
	if err := r.recordFileSecrets(sandboxID, requestHarnessSecrets(req)); err != nil {
		return nil, err
	}
	secretEnv, _ := req.SecretEnv.Get()
	secretMetadata, _ := req.SecretMetadata.Get()
	if err := r.recordSecretMetadata(sandboxID, secretMetadata); err != nil {
		return nil, err
	}
	credentialEnv, err := r.credentialEnvironment(sandboxID, secretEnv)
	if err != nil {
		return nil, err
	}
	gateways, _ := req.Gateways.Get()
	usage, _ := req.UsageRoutes.Get()
	// One write holds all of it. The sentinels and the egress policy are
	// recorded before the box exists, so the proxy has them before the
	// sandbox's first request (ADR 26-10-01-032 §5); an absent policy is
	// unrestricted. A create that finds its container already built returns
	// before this; a change reaches that sandbox through UpdateSandbox, which
	// the control plane sends after every create attempt. Its project's
	// gateways go with them for the same reason (ADR 26-10-16-470 §5), and its
	// harness's usage routes, so its first model response is counted (ADR
	// 26-12-01-953 §3).
	egressRule := egressPolicy(req.Egress)
	destinations := destinationRule(req.Destinations)
	gatewaySet := gatewayRoutes(gateways)
	usageSet := usageRoutes(usage)
	if err := proxyagent.UpdateSandboxPolicy(ctx, r.root, r.projectID, r.poolID, sandboxID, proxyagent.SandboxPolicy{
		Sentinels: &proxyagent.SandboxSentinels{
			Sentinels:   sentinels,
			Raw:         proxyRawSentinels(rawSecrets),
			Grants:      proxySentinelGrants(sentinelGrants, sentinelRoutes),
			Generations: sentinelGenerations,
			SSH:         sandboxSSHIdentities(sshIdentities),
		},
		Egress:       &egressRule,
		Destinations: &destinations,
		Gateways:     &gatewaySet,
		Usage:        &usageSet,
		Environment:  &credentialEnv,
	}); err != nil {
		return nil, err
	}
	// Everything else the sandbox is told is its runtime-config document,
	// delivered once its agent answers (finishBoot). The secrets the control
	// plane sends a create are the sandbox's whole set. Each source is named
	// with where its origin is, which the sandbox clones it from; it stays
	// undelivered until settling has read its project layer.
	if err := r.recordSecretEnv(sandboxID, secretEnv); err != nil {
		return nil, err
	}
	if err := r.recordRuntimeConfig(sandboxID, func(doc *sandboxconfig.RuntimeConfig) {
		doc.Sources = r.runtimeSources(sandboxID, sandboxSources(r.paths, req), doc.Sources)
	}); err != nil {
		return nil, err
	}
	// The sandbox's sentinels, their routes and its client certificate are
	// written: a bound pull of its source may decide from them now.
	markStaged(ctx)
	return proxyMaterial.Env, nil
}

// boxConfig is the host and network config of every box this runtime boots,
// a sandbox's or a snapshot build's (ADR 26-10-16-423 §8), with mounts and
// its size: the one place a box's container is described, so a build is
// never a box of another kind.
func (r *DockerSandboxRuntime) boxConfig(mounts []mount.Mount, size boxSize) (*container.HostConfig, *network.NetworkingConfig) {
	hostCfg := &container.HostConfig{
		// The box's own cgroup: on the docker provider a sibling of the pool
		// container on the host daemon, and on a pool VM a container of the
		// VM's daemon, never a slice nested in the pool's (ADR 26-11-23-445
		// §4). An unset size sets no limit, so nothing is restricted by
		// default. The /dev/shm tmpfs counts against a memory limit.
		Resources: size.dockerResources(),
		// Its container-runtime state is in labeled anonymous volumes, so one
		// left behind can be swept (WatchImages).
		Mounts:     boxvolumes.WithRuntimeState(mounts),
		Privileged: true,
		// Docker's 64 MiB /dev/shm is too small for what a sandbox runs:
		// Chromium and Electron put their shared pixel buffers there, and on
		// the desktop's 3840x2432 display one frame is ~37 MiB, so VS Code's
		// renderer dies on start. The size is a tmpfs cap, not a reservation.
		ShmSize: r.sharedMemoryBytes,
		// Docker's embedded resolver answers container names itself and
		// forwards every other name here. On an internal network it forwards
		// nowhere else, so without this no external name resolves. The
		// address is the sandbox's own: its DNS stub claims it on loopback
		// and carries each query to the pool over mTLS.
		DNS: []netip.Addr{proxyagent.SandboxDNSAddress},
	}
	// Attach the sandbox to the per-pool internal network only: it reaches the
	// pool proxy (resolved as discobox-pool-proxy via Docker embedded DNS)
	// and the pool's DNS forwarder, but has no route off-box, so all egress is
	// forced through the proxy.
	netCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			proxyagent.SandboxNetworkName(r.poolID): {},
		},
	}
	return hostCfg, netCfg
}

// observedSandbox reads the sandbox back and reports what it sees before
// returning it.
//
// Every create ends here, including the one that was not asked to start
// anything. That create is the case the Docker event stream cannot cover: no
// container transition happens, so an unarchive or a rebuild after the
// container was lost would produce no observation at all and the control plane
// would carry its previous belief until the next complete sync, up to a full
// interval later (ADR 0034 §4).
//
// A create that did start the container publishes a state the `start` event
// already reported. That duplicate is harmless — the report is idempotent and
// carries a newer sequence — and it is worth more than the alternative, which
// is a create path where whether an observation gets published depends on which
// branch it took.
func (r *DockerSandboxRuntime) observedSandbox(ctx context.Context, sandboxID string) (*Sandbox, error) {
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	r.publishSandboxState(ctx, sandboxID, stateFromStatus(sb.Status), sb.StartedFrom)
	return sb, nil
}

// resolveImage obtains the image a sandbox's container is built from — the
// provider's sandbox base image — and returns its image ID. It is unpinned:
// what a box runs is its bundles, pinned by digest and applied at every start
// (ADR 26-10-16-423 §§7, 10), and a moved base image is followed by the next
// container (deliveredMoved).
func (r *DockerSandboxRuntime) resolveImage(ctx context.Context, sandboxID, imageName string) (string, error) {
	if err := r.ensureImageAvailable(ctx, sandboxID, imageName); err != nil {
		return "", err
	}
	inspected, err := r.client.ImageInspect(ctx, imageName)
	if err != nil {
		return "", fmt.Errorf("inspect image %q: %w", imageName, err)
	}
	return inspected.ID, nil
}

// containerSpecDrifted reports whether the existing container was built from a
// different spec than the one this request describes (ADR 0017 §5).
//
// The comparison is against the fingerprint label, not against any individual
// field. That is the point of hashing the whole manifest in the control plane:
// a spec field added later is covered here for free, where a per-field check
// would silently keep serving a stale container until somebody remembered to
// extend it.
//
// An empty fingerprint in the request means the caller does not pin a spec, so
// nothing has drifted: run what you have.
func (r *DockerSandboxRuntime) containerSpecDrifted(ctx context.Context, existing *Sandbox, req *workerapimodel.PoolSandboxCreateRequest) (bool, error) {
	if req == nil {
		return false, nil
	}
	inspect, err := r.client.ContainerInspect(ctx, existing.ID, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	// A container built from a bootstrap that names no pool key cannot take
	// the pool's runtime-config documents, so it runs on whatever was staged
	// for it before; the create that reaches it is what moves it onto the
	// bootstrap that can (ADR 26-10-08-127).
	if r.poolPublicKey() != "" && inspect.Container.Config != nil && inspect.Container.Config.Labels[sandboxLabelRuntimeConfig] == "" {
		return true, nil
	}
	fingerprint := strings.TrimSpace(optString(req.Config.SpecFingerprint))
	if fingerprint == "" {
		return false, nil
	}
	// A container with no fingerprint predates fingerprinting, and the runnable
	// image it was built from with it, so it has drifted from any spec.
	return strings.TrimSpace(inspect.Container.Config.Labels[sandboxLabelSpec]) != fingerprint, nil
}

// ensureImageAvailable pulls the sandbox base image if the host does not have
// it, reporting progress as it goes.
//
// An image pull is the longest thing an attach can end up waiting behind, so it
// is also the one that most needs to be visible: a multi-gigabyte pull and a
// hung control plane look identical to a client watching a silent socket
// (ADR 0039). Progress is reported per sandbox because that is what a waiting
// client asked about; the pull itself is per image and may well be feeding
// several sandboxes at once.
func (r *DockerSandboxRuntime) ensureImageAvailable(ctx context.Context, sandboxID, imageName string) error {
	if _, err := r.client.ImageInspect(ctx, imageName); err == nil {
		return nil
	} else if !cerrdefs.IsNotFound(err) {
		return err
	}
	pull, err := r.client.ImagePull(ctx, imageName, client.ImagePullOptions{})
	if err != nil {
		// The daemon answers a reference no registry has -- no such repository
		// or tag, which is also what it reports for "pull access denied ...
		// repository does not exist" -- as not found, before any progress. That
		// is an answer about the image, not a failed attempt, and it is the one
		// a locally built image nobody pushed always gets.
		//
		// Unauthorized and forbidden are not: they are this pool's credentials
		// for an image that may well exist, and fixing the credentials is what
		// helps.
		if cerrdefs.IsNotFound(err) {
			return fmt.Errorf("%w: %q is not on this pool and its registry does not have it: %w", ErrImageUnavailable, imageName, err)
		}
		return fmt.Errorf("pull image %q: %w", imageName, err)
	}
	defer pull.Close()
	// JSONMessages rather than Wait: Wait drains the daemon's progress stream
	// and discards it, which is exactly the information a waiting client needs.
	// Draining is what runs the pull, so this replaces Wait rather than adding
	// to it.
	err = consumePullProgress(ctx, pull.JSONMessages(ctx), imageName, func(progress PullProgress) {
		r.publishSandboxPullProgress(ctx, sandboxID, progress)
	}, nil)
	if err != nil {
		return fmt.Errorf("pull image %q: %w", imageName, err)
	}
	// A pull on the classic image store leaves the image no arrival time, so
	// it is given one here, before anything can take it for unused
	// (ADR 26-11-13-655 §2).
	if err := imagereap.Stamp(ctx, r.client, imageName); err != nil {
		slog.WarnContext(ctx, "could not start the age of a pulled image", "image", imageName, "error", err)
	}
	return nil
}

// prepareSandboxVolumes provisions the host-backed roots and returns their
// container mounts. The pool host does not decide in-sandbox paths (home,
// /var/lib/discobox, sources targets); it only supplies the primary volumes. The
// sandbox-agent wires everything else from the image's declarative volume list
// and the manifest's source list (ADR 0007).
//
// Each source gets an empty directory and nothing more: the sandbox clones it
// there itself, as the user boot gives the directory to, from the origin its
// runtime-config document names (ADR 0126 §4). Nothing here runs git in it,
// chowns what is in it, or binds an origin beside it.
func (r *DockerSandboxRuntime) prepareSandboxVolumes(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest, user sandboxuser.User) ([]mount.Mount, error) {
	// Creating a container against this tree is what unarchiving is: the tree is
	// reused as it stands, and clearing the marker is the whole of what makes it
	// a live sandbox again (ADR 0022 §6). Clearing it first means a create that
	// fails part way leaves the tree unmarked and container-less, which the
	// reaper handles as the ordinary failed-create case.
	if err := clearSandboxArchiveMarker(r.sandboxRoot(sandboxID)); err != nil {
		return nil, fmt.Errorf("clear sandbox archive marker: %w", err)
	}
	// Only the root itself. What lives under it is the sandbox's home, written
	// by the sandbox user, and this agent never writes a byte of it -- so the
	// create path has nothing to assert there and taking ownership away is a
	// correctness bug, not merely a slow one. Unarchiving is a create against a
	// tree that is already full (above), which is exactly when a recursive chown
	// here reached files: it handed everything the sandbox had ever written to
	// root, and the only thing that gave it back was the sandbox's own boot-time
	// walk -- which covers home's own filesystem and nothing mounted under it.
	dataHostPath := r.sandboxDataRootPath(sandboxID)
	if err := prepareOwnedMountpoint(dataHostPath, 0, 0); err != nil {
		return nil, fmt.Errorf("prepare sandbox data volume: %w", err)
	}
	cacheHostPath := r.poolCacheRoot()
	if err := prepareOwnedMountpoint(cacheHostPath, 0, 0); err != nil {
		return nil, fmt.Errorf("prepare pool cache volume: %w", err)
	}
	configHostPath := r.sandboxConfigRoot(sandboxID)
	if err := prepareOwnedTree(ctx, configHostPath, 0, 0); err != nil {
		return nil, fmt.Errorf("prepare sandbox config volume: %w", err)
	}
	// Only the root itself: what is under it is each source's checkout, which
	// the sandbox writes as its own user, and this agent never writes a byte
	// of it.
	sourcesHostPath := r.sandboxSourcesRoot(sandboxID)
	if err := prepareOwnedMountpoint(sourcesHostPath, 0, 0); err != nil {
		return nil, fmt.Errorf("prepare sandbox sources volume: %w", err)
	}
	secretsHostPath := r.sandboxSecretsRoot(sandboxID)
	if err := prepareOwnedTree(ctx, secretsHostPath, 0, 0); err != nil {
		return nil, fmt.Errorf("prepare sandbox secrets volume: %w", err)
	}
	sources := sandboxSources(r.paths, req)
	_, hasPrimary := req.Config.Source.Get()
	for _, source := range sources {
		// The directory boot binds onto the source's target, which it gives to
		// the sandbox user. It exists from the start, even for a source still
		// on its way, because the resume that fills it does not rebuild the
		// container, and a bind skipped at boot is never made at all.
		if err := os.MkdirAll(r.sandboxSourcePath(sandboxID, source.slug), 0o755); err != nil {
			return nil, fmt.Errorf("prepare source %q: %w", source.slug, err)
		}
		if dataKey := optString(source.git.DataKey); dataKey != "" {
			if !validSourceDataKey(dataKey) {
				return nil, fmt.Errorf("source %q has invalid data key", source.slug)
			}
			if err := prepareOwnedMountpoint(r.sourceDataPath(dataKey), chownID(user.UID), chownID(user.GID)); err != nil {
				return nil, fmt.Errorf("prepare source data %q: %w", source.slug, err)
			}
		}
	}
	// These sources are resolved by the Docker daemon, so they are the only
	// place a container path has to become a daemon path.
	mounts := []mount.Mount{
		{Type: mount.TypeBind, Source: r.daemonPath(dataHostPath), Target: sandboxDataMount},
		{Type: mount.TypeBind, Source: r.daemonPath(cacheHostPath), Target: sandboxCacheMount},
		{Type: mount.TypeBind, Source: r.daemonPath(configHostPath), Target: sandboxConfigMount},
		{Type: mount.TypeBind, Source: r.daemonPath(sourcesHostPath), Target: sandboxSourcesMount},
		{Type: mount.TypeBind, Source: r.daemonPath(secretsHostPath), Target: sandboxSecretsMount},
	}
	for _, data := range sourceDataPlan(sources, hasPrimary) {
		hostPath := r.sourceDataPath(data.key)
		if data.key == "" {
			hostPath = r.sandboxSourceDataPath(sandboxID, data.slug)
			// A keyed source's mountpoint was prepared with the source above.
			if err := prepareOwnedMountpoint(hostPath, chownID(user.UID), chownID(user.GID)); err != nil {
				return nil, fmt.Errorf("prepare private source data %q: %w", data.slug, err)
			}
		}
		mounts = append(mounts, mount.Mount{
			Type:   mount.TypeBind,
			Source: r.daemonPath(hostPath),
			Target: path.Join(sandboxSourceDataMount, data.slug),
		})
	}
	return mounts, nil
}

// sourceData is one `/.discobox/data-per-source/<slug>` mount: the pool-local
// data shared under key, or, when key is empty, data private to the sandbox.
type sourceData struct {
	slug string
	key  string
}

// sourceDataPlan lays out a sandbox's source-data mounts. The contents are
// opaque to the pool and sandbox agents; consumers such as harnesses own
// everything below each mount.
//
// Every sandbox has primary source data, at sandboxconfig.PrimarySourceSlug
// whatever the primary's own slug, because that fixed path is what harness
// images read. It is shared by key when the primary has one; a primary the
// control plane could give no key -- the sandbox has no origin -- and a sandbox
// with no primary source at all get a private one instead of none. No source
// is a private source. A source code reference's data is mounted under its own
// slug, and only when it has a key.
//
// The control plane has reserved the primary's name since this layout began,
// but a sandbox created before then may have a reference that holds it. That
// reference keeps its mount, and the primary's data stays under the primary's
// own slug -- or, with no primary, there is none -- exactly as it was laid out.
func sourceDataPlan(sources []sandboxSource, hasPrimary bool) []sourceData {
	var referenceHoldsPrimary bool
	for i, source := range sources {
		// The primary source is always first when present (sandboxSources).
		if (i > 0 || !hasPrimary) && source.slug == sandboxconfig.PrimarySourceSlug {
			referenceHoldsPrimary = true
		}
	}
	var plan []sourceData
	for i, source := range sources {
		key := optString(source.git.DataKey)
		if i == 0 && hasPrimary {
			slug := sandboxconfig.PrimarySourceSlug
			if referenceHoldsPrimary {
				slug = source.slug
			}
			plan = append(plan, sourceData{slug: slug, key: key})
			continue
		}
		if key != "" {
			plan = append(plan, sourceData{slug: source.slug, key: key})
		}
	}
	if !hasPrimary && !referenceHoldsPrimary {
		plan = append(plan, sourceData{slug: sandboxconfig.PrimarySourceSlug})
	}
	return plan
}

func validSourceDataKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, char := range key {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func (r *DockerSandboxRuntime) writeSandboxHarnessConfig(ctx context.Context, sandboxID, resolvedImage string, version sandboxConfigRecord, req *workerapimodel.PoolSandboxCreateRequest, proxyEnv map[string]string, project *sandboxconfig.ProjectLayer) error {
	configDir := r.sandboxConfigRoot(sandboxID)
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return err
	}
	doc, err := buildSandboxDocument(r.paths, r.projectID, sandboxID, r.poolID, r.controlPlanePublicKey, r.poolPublicKey(), resolvedImage, r.poolEndpoints, req, proxyEnv, project)
	if err != nil {
		return err
	}
	doc.Runtime.AgentRuntime.TLS = r.agentTLS
	data, err := marshalSandboxDocument(doc, version.APIVersion)
	if err != nil {
		return err
	}
	if err := writeSandboxManifest(configDir, data); err != nil {
		return err
	}
	if err := r.recordSandboxConfig(sandboxID, version); err != nil {
		return err
	}
	// What the bootstrap told the agent is how the pool reaches it, whatever
	// the pool's setting is later; the keypair it serves with is placed at
	// every start (placeAgent).
	if err := r.recordAgentTLS(sandboxID, r.agentTLS); err != nil {
		return err
	}
	// A readiness marker left in the volume by an earlier container — or by
	// the pool, before the intake wrote it — would open this container's gate
	// before its agent has applied anything. The agent puts back what its own
	// kept document grants when it starts.
	if err := os.Remove(filepath.Join(configDir, sandboxconfig.SourcesReadyFileName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear readiness from before this container: %w", err)
	}
	return chownRecursive(ctx, configDir, 0, 0)
}

// sandboxDocumentName is the sandbox's effective configuration — its static
// bootstrap — in the config volume the sandbox sees at /etc/discobox.
const sandboxDocumentName = "sandbox.json"

// sandboxDocumentFile is the on-disk sandbox.json shape (ADR 0012 §8): the
// effective config's fields sit at the top level, with a diagnostic
// _provenance sibling carrying the raw per-layer inputs. sandbox-agent
// decodes the embedded Config fields and ignores _provenance entirely.
type sandboxDocumentFile struct {
	sandboxconfig.Config
	Provenance sandboxconfig.Provenance `json:"_provenance"`
}

// marshalSandboxDocument renders doc as sandbox.json under apiVersion, one the
// sandbox's agent reads (sandboxConfigFor).
func marshalSandboxDocument(doc sandboxconfig.Document, apiVersion string) ([]byte, error) {
	cfg, provenance := sandboxconfig.Effective(doc, apiVersion)
	return json.MarshalIndent(&sandboxDocumentFile{Config: cfg, Provenance: provenance}, "", "  ")
}

// writeSandboxManifest writes sandbox.json into the sandbox's config volume
// on this side, configDir: public, since the sandbox user reads it. The
// volume is the sandbox's to write while it runs, and is reused when its
// container is replaced, so it is written through a root (writeRootFile).
func writeSandboxManifest(configDir string, data []byte) error {
	root, err := os.OpenRoot(configDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeRootFile(root, sandboxDocumentName, data, 0o644)
}

// writeRootFile writes data to name in root at mode, as root on the host,
// into a directory a sandbox can write: staged beside the target and renamed
// over it, so a link the sandbox planted at either name is replaced rather
// than followed, and root refuses one on the way to it that leaves it.
func writeRootFile(root *os.Root, name string, data []byte, mode os.FileMode) error {
	f, err := fsdurable.CreateIn(root, name, mode)
	if err != nil {
		return err
	}
	defer func() { _ = f.Discard() }()
	if _, err := f.Write(data); err != nil {
		return err
	}
	// The create's mode is masked by the umask.
	if err := f.Chmod(mode); err != nil {
		return err
	}
	// Synced, so a hard stop of the pool's host leaves the file whole.
	return f.Commit()
}

// requestHarnessSecrets are the harness's declared credentials a create sends,
// as the sandbox document carries them.
func requestHarnessSecrets(req *workerapimodel.PoolSandboxCreateRequest) []harness.Secret {
	resolved, ok := req.ResolvedHarnessConfig.Get()
	if !ok {
		return nil
	}
	secrets, ok := resolved.Secrets.Get()
	if !ok {
		return nil
	}
	return documentHarnessSecrets(secrets)
}

// documentHarnessSecrets carries the harness's declared credentials onto the
// image layer. The sandbox reads them for Delivery alone: a file-delivered
// secret must not also be exported as an environment variable, and only this
// declaration says which (harness.SecretDeliveryFile).
func documentHarnessSecrets(secrets []workerapimodel.HarnessSecret) []harness.Secret {
	if len(secrets) == 0 {
		return nil
	}
	out := make([]harness.Secret, 0, len(secrets))
	for _, secret := range secrets {
		out = append(out, harness.Secret{
			Name:       secret.Name,
			Required:   secret.Required.Or(false),
			OneOfGroup: secret.OneOfGroup.Or(""),
			Delivery:   secret.Delivery.Or(""),
		})
	}
	return out
}

func documentFiles(files []workerapimodel.HarnessConfigFile) []sandboxconfig.File {
	if len(files) == 0 {
		return nil
	}
	out := make([]sandboxconfig.File, 0, len(files))
	for _, file := range files {
		out = append(out, sandboxconfig.File{
			Path:       file.Path,
			Content:    file.Content,
			CreateOnly: file.CreateOnly.Or(false),
		})
	}
	return out
}

func documentVolumes(volumes []workerapimodel.HarnessVolume) []harness.Volume {
	if len(volumes) == 0 {
		return nil
	}
	out := make([]harness.Volume, 0, len(volumes))
	for _, v := range volumes {
		out = append(out, harness.Volume{
			Path:              v.Path,
			Volume:            harness.VolumeKind(v.Volume),
			Scope:             harness.VolumeScope(v.Scope.Or("")),
			ExcludeFromExport: v.ExcludeFromExport.Or(false),
			UID:               harness.ScalarToken(optString(v.UID)),
			GID:               harness.ScalarToken(optString(v.Gid)),
			Mode:              optString(v.Mode),
		})
	}
	return out
}

// buildSandboxDocument assembles the three attribute-owned layers (ADR 0012)
// for one sandbox: RuntimeLayer from the create request, ImageLayer from the
// harness config the control plane already resolved and snapshotted from the
// image's OCI label, and the caller-supplied ProjectLayer (read once from the
// resolved source repository at clone time; nil when the project supplies
// nothing).
//
// It is the sandbox's static bootstrap (ADR 26-10-08-127 §1): public keys to
// trust — the control plane's, and the pool's for runtime-config deliveries —
// where the pool serves it, and the create-time config, and no private key or
// secret.
func buildSandboxDocument(paths sandboxpath.Paths, projectID, sandboxID, poolID, controlPlanePublicKey, poolPublicKey, resolvedImage string, pool sandboxconfig.PoolEndpoints, req *workerapimodel.PoolSandboxCreateRequest, proxyEnv map[string]string, project *sandboxconfig.ProjectLayer) (sandboxconfig.Document, error) {
	publicKeys := map[string]string{sandboxconfig.ControlPlanePublicKeyName: controlPlanePublicKey}
	if poolPublicKey != "" {
		publicKeys[sandboxconfig.PoolPublicKeyName] = poolPublicKey
	}
	doc := sandboxconfig.Document{
		Runtime: sandboxconfig.RuntimeLayer{
			SandboxID: sandboxID,
			Image:     resolvedImage,
			Provider: sandboxconfig.Provider{
				Kind:       "discobox-pool",
				ProjectID:  projectID,
				PoolID:     poolID,
				PublicKeys: publicKeys,
				Pool:       &pool,
			},
			AgentRuntime: sandboxconfig.AgentRuntime{
				ListenAddress:          fmt.Sprintf(":%d", SandboxAgentPort),
				WorkingRoot:            paths.WorkingRoot(),
				RuntimeDir:             "/run/discobox/agent-terminals",
				DatabasePath:           "/var/lib/discobox/sandbox-agent.db",
				ResourceSampleInterval: time.Second.String(),
				ResourceRetentionCount: 300,
			},
		},
		Project: project,
	}
	if req != nil {
		config := req.Config
		doc.Runtime.Model = optString(config.Model)
		doc.Runtime.ModelReasoningLevel = optString(config.ModelReasoningLevel)
		doc.Runtime.ModelServiceTier = optString(config.ModelServiceTier)
		doc.Runtime.Prompt = append([]string{}, config.Prompt...)
		doc.Runtime.Description = optString(config.Description)
		if tags, ok := config.Tags.Get(); ok && len(tags) > 0 {
			doc.Runtime.Tags = maps.Clone(map[string]string(tags))
		}
		doc.Runtime.MetaName = optString(config.MetaName)
		if env, ok := config.Env.Get(); ok {
			doc.Runtime.Env = map[string]string(env)
		}
		// Authorship, forwarded verbatim. Unlike the run user below there is
		// nothing here for the pool to resolve or complete: git identity is
		// whatever the caller said it was, and boot writes exactly that
		// (ADR 0042 §3).
		if git, ok := config.Git.Get(); ok {
			doc.Runtime.Git = sandboxconfig.GitIdentity{
				UserName:  optString(git.UserName),
				UserEmail: optString(git.UserEmail),
			}
		}
		// Skills, forwarded verbatim into the bootstrap; the sandbox installs
		// them on its first launch (ADR 26-10-09-395 §2).
		if skills, ok := config.Skills.Get(); ok {
			doc.Runtime.Skills = sandboxSkills(skills)
		}
		// The run user is the request's config.user, trimmed and passed through
		// sandboxuser.Merge as its only layer. The pool resolves nothing further:
		// what the request left unset stays unset here, for the sandbox-agent to
		// resolve against the image (ADR 0033 §5). It is the same value the
		// create path uses for the home mount and container environment.
		user := resolveSandboxUser(paths, req)
		doc.Runtime.User = user
		// The sandbox-agent bind-mounts each source's directory from
		// /.discobox/sources/<slug> onto its target as this same user (ADR
		// 0007), and clones the source into it (ADR 0126 §4).
		sources := sandboxSources(paths, req)
		for _, source := range sources {
			var ssh *sandboxconfig.SourceSSH
			if meta, ok := source.git.SSH.Get(); ok {
				ssh = &sandboxconfig.SourceSSH{
					Alias: meta.Alias, Hostname: meta.Hostname.Or(""), Port: meta.Port.Or(0),
					User: meta.User.Or(""), KnownHosts: meta.KnownHosts,
				}
			}
			doc.Runtime.Sources = append(doc.Runtime.Sources, sandboxconfig.Source{
				Slug:   source.slug,
				Target: source.target,
				// Where the harness starts, when the create named a directory
				// inside the source (ADR 26-10-15-664 §3).
				WorkingDirectory: sourceStartDirectory(paths, source),
				// Absent when the request gave no ids: boot then chowns with
				// the identity it resolved, which it has in hand and which is
				// the better answer anyway (ADR 0033 §5).
				UID: user.UID,
				GID: user.GID,
				// Where the agent's reported diff stat measures from: the
				// commit the source was spawned at, forwarded to the merge
				// base with the upstream tracking ref once the sandbox has
				// fetched.
				BaseCommit:  sourceBaseCommit(source.git),
				UpstreamRef: sourceUpstreamRef(source.git),
				// How the sandbox agent checks the source out when it clones
				// it from the origin the runtime-config document names (ADR
				// 0126 §4).
				RefName:       sourceRefName(source.git),
				RefType:       sourceRefType(source.git),
				UpstreamURL:   strings.TrimSpace(optString(source.git.UpstreamUrl)),
				SSH:           ssh,
				DefaultBranch: strings.TrimSpace(optString(source.git.DefaultBranch)),
				PoolRemote:    sourcePoolRemote(source.git),
				// A remote URL's submodules are never delivered, and the
				// sandbox says so of each (ADR 26-12-01-215 §5).
				RemoteURLSource: gitSourceIsRemoteURL(source.git),
				Workspace:       sourceWorkspace(source.git),
				// The client still owes this one: the sandbox holds its harness
				// launch until the delivery lands and this pool agent reports
				// the sandbox settled.
				AwaitsDelivery: gitSourceClientDelivers(source.git),
			})
		}
		doc.Runtime.SkillsSources = sandboxSkillsSources(sources, req.Config.SkillsSources)
		for name, feature := range req.Config.Features.Value {
			if doc.Runtime.Features == nil {
				doc.Runtime.Features = map[string]sandboxconfig.Feature{}
			}
			doc.Runtime.Features[name] = sandboxconfig.Feature{Enabled: feature.Enabled}
		}
		if resolved, ok := req.ResolvedHarnessConfig.Get(); ok {
			doc.Image = sandboxconfig.ImageLayer{
				HarnessID:          resolved.ID,
				HarnessName:        resolved.Name,
				HarnessDescription: optString(resolved.Description),
			}
			if runCommand, ok := resolved.RunCommand.Get(); ok {
				doc.Image.RunCommand = runCommand
			}
			if relaunchCommand, ok := resolved.RelaunchCommand.Get(); ok {
				doc.Image.RelaunchCommand = relaunchCommand
			}
			if files, ok := resolved.Files.Get(); ok {
				doc.Image.Files = documentFiles(files)
			}
			// The runtime layer overlays the bundle's files by path, and a
			// later entry wins over an earlier one at the same path
			// (sandboxconfig.mergeFiles), so a person's files follow the
			// saved ones and win over them (ADR 26-11-04-028 §2).
			doc.Runtime.Files = append(documentFiles(resolved.ConfiguredFiles.Or(nil)), documentFiles(resolved.FileOverrides.Or(nil))...)
			doc.Image.Secrets = requestHarnessSecrets(req)
			if env, ok := resolved.Env.Get(); ok {
				doc.Image.Env = harness.ExpandEnvHomeTokens(map[string]string(env), user.HomeDirectory)
			}
			if volumes, ok := resolved.Volumes.Get(); ok {
				doc.Image.Volumes = documentVolumes(volumes)
			}
			if groups, ok := resolved.AdditionalGroups.Get(); ok {
				doc.Image.AdditionalGroups = groups
			}
		}
	}
	// Inject the pool-proxy environment so sandbox-agent-spawned terminals and
	// execs route outbound traffic through the local forwarder and trust the
	// MITM CA.
	if len(proxyEnv) > 0 {
		env := map[string]string{}
		for key, value := range doc.Runtime.Env {
			env[key] = value
		}
		for key, value := range proxyEnv {
			env[key] = value
		}
		doc.Runtime.Env = env
		// ProxyEnvs names which of the keys just merged into Env are
		// proxy-trust vars, so sandbox-agent's runc wrapper knows which names
		// to republish into a nested Docker container without hardcoding
		// them itself. See docs/adr/0015.
		proxyEnvNames := make([]string, 0, len(proxyEnv))
		for key := range proxyEnv {
			proxyEnvNames = append(proxyEnvNames, key)
		}
		sort.Strings(proxyEnvNames)
		doc.Runtime.ProxyEnvs = proxyEnvNames
	}
	if resolved, ok := req.ResolvedHarnessConfig.Get(); ok {
		// The harness's credential documents (ADR 26-12-18-506 §2): only
		// these resolve a {"$secret": NAME} leaf in the box. A declaration
		// that does not validate is refused rather than delivered, since the
		// box would install its documents as literal files.
		doc.Image.CredentialFiles = resolved.CredentialFiles.Or(nil)
		doc.Image.CredentialRestoreCommand = resolved.CredentialRestoreCommand.Or(nil)
		for _, setting := range resolved.CredentialSettings.Or(nil) {
			doc.Image.CredentialSettings = append(doc.Image.CredentialSettings, harnesscred.Setting{
				Path: setting.Path, Format: setting.Format, Fields: map[string]string(setting.Fields.Or(nil)),
				Exclude: setting.Exclude, CreateOnly: setting.CreateOnly.Or(false),
				Competing: setting.Competing, Derived: setting.Derived,
			})
		}
		if err := doc.Image.Validate(); err != nil {
			return doc, fmt.Errorf("harness credentials: %w", err)
		}
	}

	return doc, nil
}

// prepareOwnedTree creates dir and asserts ownership over everything inside it.
// Use it only for roots this agent itself materializes end to end and whose size
// one sandbox bounds -- the per-sandbox config and secrets trees, and a pushed
// source's bare origin. A tree the sandbox writes is not one of them, no
// matter how small: ownership there is the sandbox's answer, not this agent's.
func prepareOwnedTree(ctx context.Context, dir string, uid, gid int) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	return chownRecursive(ctx, dir, uid, gid)
}

// prepareOwnedMountpoint creates dir and owns the directory itself, never what
// is inside it. A bind-mount source only needs its own ownership to be right:
// the contents belong to whoever legitimately wrote them.
//
// This is what the shared pool cache needs. Asserting root ownership over that
// whole tree was both unbounded and pointless: it grows without limit (tens of
// gigabytes and ~10^6 inodes on a working machine, so ~37s of every create on a
// cold page cache), and sandbox-agent's seedHome immediately chowned the cache
// back to the sandbox user on the way up. The two passes fought over the same
// inodes on every single start.
//
// It is also what the sandbox's data root needs, for the stronger reason: that
// tree is the sandbox's home, and a create that walks it takes files away from
// the user who wrote them. Being repaired on the way back up is not a defense --
// the repair is a different component's walk, with its own limits, and a rule
// that only holds while two passes agree exactly is not a rule.
func prepareOwnedMountpoint(dir string, uid, gid int) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	if uid == unsetID && gid == unsetID {
		return nil
	}
	//nolint:gosec // dir is a pool-owned root path, not attacker-controlled.
	return os.Lchown(dir, uid, gid)
}

// recordedSandbox is GetSandbox: the pool's own engine answers while a
// container is starting.
func (r *DockerSandboxRuntime) recordedSandbox(ctx context.Context, sandboxID string) (*Sandbox, error) {
	return r.GetSandbox(ctx, sandboxID)
}

func (r *DockerSandboxRuntime) GetSandbox(ctx context.Context, sandboxID string) (*Sandbox, error) {
	containers, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: r.filters(sandboxID)})
	if err != nil {
		return nil, err
	}
	if len(containers.Items) == 0 {
		return nil, ErrNotFound
	}
	inspect, err := r.client.ContainerInspect(ctx, containers.Items[0].ID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	return r.sandboxFromInspect(ctx, inspect.Container), nil
}

// proxySentinelGrants are the grants the control plane sent with a
// sandbox's sentinels (ADR 26-11-03-329 §3), as the proxy enforces them. This
// agent declares sentinelGrants, so a control plane that knows grants sends
// them; one from before sends route lists, each sentinel's read as one grant
// with no expiry, which is what they meant.
func proxySentinelGrants(grants map[string][]workerapimodel.SentinelGrant, routes map[string][][]workerapimodel.SentinelRoute) map[string][]secretroute.Grant {
	if grants != nil {
		out := make(map[string][]secretroute.Grant, len(grants))
		for sentinel, held := range grants {
			converted := make([]secretroute.Grant, 0, len(held))
			for _, grant := range held {
				item := secretroute.Grant{Lists: proxyRouteLists(grant.Lists), Binding: grant.Binding.Or(""), Revision: grant.Revision.Or("")}
				if expires, ok := grant.ExpiresAt.Get(); ok {
					expires := expires.UTC()
					item.ExpiresAt = &expires
				}
				converted = append(converted, item)
			}
			out[sentinel] = converted
		}
		return out
	}
	out := make(map[string][]secretroute.Grant, len(routes))
	for sentinel, lists := range routes {
		out[sentinel] = []secretroute.Grant{{Lists: proxyRouteLists(lists)}}
	}
	return out
}

// proxyRouteLists are route lists the control plane sent, field for field.
func proxyRouteLists(lists [][]workerapimodel.SentinelRoute) [][]secretroute.Route {
	converted := make([][]secretroute.Route, 0, len(lists))
	for _, list := range lists {
		routes := make([]secretroute.Route, 0, len(list))
		for _, route := range list {
			routes = append(routes, sentinelRoute(route))
		}
		converted = append(converted, routes)
	}
	return converted
}

// sentinelRoute is one route the control plane sent, field for field. The
// proxy normalizes it where it is written (proxyagent.UpdateSandboxPolicy).
func sentinelRoute(in workerapimodel.SentinelRoute) secretroute.Route {
	route := secretroute.Route{
		Hosts:   in.Hosts,
		Methods: in.Methods,
		Paths:   in.Paths,
	}
	if graphql, ok := in.Graphql.Get(); ok {
		route.GraphQL = &secretroute.GraphQL{Fields: graphql.Fields}
		for _, operation := range graphql.Operations {
			route.GraphQL.Operations = append(route.GraphQL.Operations, string(operation))
		}
	}
	if mcp, ok := in.Mcp.Get(); ok {
		route.MCP = &secretroute.MCP{Tools: mcp.Tools}
	}
	if body, ok := in.Body.Get(); ok {
		route.Body = &secretroute.Body{Places: body.Places}
	}
	if block, ok := in.SSH.Get(); ok {
		route.SSH = &secretroute.SSH{Ports: block.Ports}
	}
	if ws, ok := in.Websocket.Get(); ok {
		route.WebSocket = &secretroute.WebSocket{Places: make([]secretroute.MessagePlace, 0, len(ws.Places))}
		for _, place := range ws.Places {
			next := secretroute.MessagePlace{At: place.At}
			if when, ok := place.When.Get(); ok && len(when) > 0 {
				next.When = make(map[string]json.RawMessage, len(when))
				for name, value := range when {
					next.When[name] = json.RawMessage(value)
				}
			}
			route.WebSocket.Places = append(route.WebSocket.Places, next)
		}
	}
	if git, ok := in.Git.Get(); ok {
		route.Git = &secretroute.Git{Operations: make([]string, 0, len(git.Operations))}
		for _, operation := range git.Operations {
			route.Git.Operations = append(route.Git.Operations, string(operation))
		}
	}
	return route
}

func sandboxSSHIdentities(in map[string]workerapimodel.SSHIdentity) map[string]sandboxconfig.SSHIdentity {
	out := make(map[string]sandboxconfig.SSHIdentity, len(in))
	for handle, identity := range in {
		out[handle] = sandboxconfig.SSHIdentity{
			PublicKey: identity.PublicKey,
			RawFile:   identity.RawFile.Or(""), BindingID: identity.BindingId.Or(""),
		}
	}
	return out
}

// proxyRawSentinels are the raw bindings' sentinels the control plane sent
// with a sandbox's sentinels (ADR 26-10-27-840), as the proxy holds them.
func proxyRawSentinels(in map[string]workerapimodel.RawSentinel) map[string]proxyagent.RawSentinel {
	out := make(map[string]proxyagent.RawSentinel, len(in))
	for sentinel, raw := range in {
		out[sentinel] = proxyagent.RawSentinel{EnvName: raw.EnvName, Delivery: string(raw.Delivery)}
	}
	return out
}

func (r *sandboxCore) UpdateSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxUpdateRequest) (*Sandbox, error) {
	if req != nil && req.ReserveHarnessChange.IsSet() {
		return r.reserveHarnessChange(ctx, sandboxID, req.ReserveHarnessChange.Value)
	}
	if req != nil {
		if err := r.pushSandboxProxyPolicy(ctx, sandboxID, req); err != nil {
			return nil, err
		}
		// The document names the raw secrets the sentinel set now holds (ADR
		// 26-10-27-840), and carries the secret environment: delivered now to a
		// sandbox that is up, and at its next start to one that is not.
		if req.Sentinels.IsSet() || req.SecretEnv.IsSet() {
			if err := r.redeliverRuntimeConfig(ctx, sandboxID); err != nil {
				return nil, err
			}
		}
	}
	return r.boxes.recordedSandbox(ctx, sandboxID)
}

// pushSandboxProxyPolicy records the parts of an update the pool's proxy
// record holds, under the sandbox's proxy-record lock (ADR 26-12-10-861) and in
// one write of SecretsFile: the egress
// policy, destination rule, gateways and usage routes, the sentinel set and the
// credential environment. It also records the secret environment and metadata
// the sandbox's runtime-config document is decided from (secret-env.json,
// secret-metadata.json). The caller then delivers the document
// (redeliverRuntimeConfig).
//
// A sandbox with no container — archived, or between containers — is answered
// ErrNotFound for a policy or a sentinel set. A push of the secret environment
// alone is left alone instead: the create that gives it a container sends its
// whole secret set.
func (r *sandboxCore) pushSandboxProxyPolicy(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxUpdateRequest) error {
	var policy proxyagent.SandboxPolicy
	if req.Egress.IsSet() {
		rule := egressPolicy(req.Egress)
		policy.Egress = &rule
	}
	if req.Destinations.IsSet() {
		rule := destinationRule(req.Destinations)
		policy.Destinations = &rule
	}
	if gateways, ok := req.Gateways.Get(); ok {
		routes := gatewayRoutes(gateways)
		policy.Gateways = &routes
	}
	if usage, ok := req.UsageRoutes.Get(); ok {
		routes := usageRoutes(usage)
		policy.Usage = &routes
	}
	// The sandbox's sentinel set is registered again so newly bound secrets
	// resolve without a restart. Its sentinels' routes travel with it, and are
	// replaced with it.
	if sentinels, ok := req.Sentinels.Get(); ok {
		rawSecrets, _ := req.RawSecrets.Get()
		sentinelGrants, _ := req.SentinelGrants.Get()
		sentinelRoutes, _ := req.SentinelRoutes.Get()
		sentinelGenerations, _ := req.SentinelGenerations.Get()
		sshIdentities, _ := req.SshIdentities.Get()
		policy.Sentinels = &proxyagent.SandboxSentinels{
			Sentinels:   sentinels,
			Raw:         proxyRawSentinels(rawSecrets),
			Grants:      proxySentinelGrants(sentinelGrants, sentinelRoutes),
			Generations: sentinelGenerations,
			SSH:         sandboxSSHIdentities(sshIdentities),
		}
	}
	pushed := policy != (proxyagent.SandboxPolicy{})
	secretEnv, hasSecretEnv := req.SecretEnv.Get()
	if !pushed && !hasSecretEnv {
		return nil
	}
	err := r.updateSandboxProxyPolicy(ctx, sandboxID, func() error {
		// An environment that cannot be decided leaves the published one and
		// fails the push, after the rest of it is written: a failure here must
		// not hold back a narrower egress policy or a withdrawn sentinel.
		var envErr error
		if hasSecretEnv {
			var published map[string]string
			// Left out, the metadata is kept: a control plane from before it
			// sends none.
			if metadata, sent := req.SecretMetadata.Get(); sent {
				envErr = r.recordSecretMetadata(sandboxID, metadata)
			}
			if envErr == nil {
				published, envErr = r.credentialEnvironment(sandboxID, secretEnv)
			}
			if envErr == nil {
				policy.Environment = &published
			}
		}
		err := proxyagent.UpdateSandboxPolicy(ctx, r.root, r.projectID, r.poolID, sandboxID, policy)
		if err := errors.Join(envErr, err); err != nil || !hasSecretEnv {
			return err
		}
		return r.recordSecretEnv(sandboxID, cloneStringMap(secretEnv))
	})
	if !pushed && errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// redeliverRuntimeConfig decides the sandbox's document again, with nothing
// changed by the caller, and delivers it when the sandbox is running: what it
// reads from elsewhere — the raw secrets SecretsFile holds, the secret
// environment and metadata records — reaches the sandbox.
//
// It steps aside for anything holding the sandbox's power lock rather than
// waiting on it (ADR 26-12-10-861 §4): a power operation, the status poll's
// own convergence, a reaper, another push's delivery. It steps aside too for a
// boot under way, which may hold no lock once its caller has left, and whose
// agent does not answer yet. Whether the box runs is read from it now, never
// from the status last seen: a request to a box its provider paused may resume
// it. The read and the delivery share pushDeliveryTimeout, so a box or agent
// that does not answer holds the push no longer, and a delivery cut off there
// is left to convergence. A create or start ends in its own delivery, which
// decides again, and a delete or archive in no sandbox. Otherwise the status poll's convergence decides again once the
// lock is free and delivers what was missed, so the sandbox's document can
// lag the push by up to one poll.
func (r *sandboxCore) redeliverRuntimeConfig(ctx context.Context, sandboxID string) error {
	bounded, cancel := context.WithTimeout(ctx, pushDeliveryTimeout)
	defer cancel()
	err := r.redeliverIfFree(bounded, sandboxID)
	if err != nil && ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
		slog.WarnContext(ctx, "leave a push's runtime-config delivery to convergence", "sandboxId", sandboxID, "error", err)
		return nil
	}
	return err
}

// pushDeliveryTimeout bounds what a push waits to deliver the runtime-config
// document. A variable so tests can shorten it.
var pushDeliveryTimeout = 10 * time.Second

func (r *sandboxCore) redeliverIfFree(ctx context.Context, sandboxID string) error {
	unlock, locked, err := r.tryLockPower(sandboxID, "runtime-config delivery")
	if err != nil || !locked {
		return err
	}
	defer unlock()
	if r.SandboxBooting(sandboxID) {
		return nil
	}
	sb, err := r.boxes.GetSandbox(ctx, sandboxID)
	if errors.Is(err, ErrNotFound) || (err == nil && r.isArchived(sandboxID)) {
		return nil
	}
	if err != nil {
		return err
	}
	if sb.Status != StatusRunning {
		return r.recordRuntimeConfig(sandboxID, nil)
	}
	return logRuntimeConfigFailure(ctx, sandboxID, r.deliverRuntimeConfig(ctx, sandboxID, nil))
}

// credentialEnvironment is what the pool's credentials broker is told of which
// variables this sandbox's credentials are delivered in, and the sentinel in
// each (proxyagent.SandboxPolicy.Environment): its secret environment less the
// harness secrets the pool's own record says are read from a file
// (fileSecretsRecord), whose sentinel is kept out of the harness's environment
// (harness.SecretDeliveryFile) and so must not be put back into it by a process
// asking for its variables, and less what a sign-in displaces, by the metadata
// recorded before this (ADR 26-12-15-359 §3). A sandbox with no record — one a pool that predates
// it created — is published none until a create writes one: which of its
// secrets are file-delivered is not known, and sandbox.json, which says, is the
// sandbox's to write and never read back.
func (r *sandboxCore) credentialEnvironment(sandboxID string, secretEnv map[string]string) (map[string]string, error) {
	record, ok, err := r.readFileSecretsRecord(sandboxID)
	if err != nil {
		return nil, err
	}
	metadata, err := r.readSecretMetadata(sandboxID)
	if err != nil {
		return nil, err
	}
	var env map[string]string
	if ok {
		env = cloneStringMap(secretEnv)
		for _, name := range record.FileSecrets {
			delete(env, name)
		}
		for _, name := range sandboxconfig.DisplacedVariables(metadata) {
			delete(env, name)
		}
	}
	return env, nil
}

// fileSecretsRecordName is the pool's record of which of a sandbox's harness
// secrets are delivered in a file rather than its environment, in the
// sandbox's tree root beside — not inside — the volumes it mounts, as
// runtime-config.json and project-layer.json are.
const fileSecretsRecordName = "file-secrets.json"

type fileSecretsRecord struct {
	FileSecrets []string `json:"fileSecrets"`
}

func (r *sandboxCore) fileSecretsRecordPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), fileSecretsRecordName)
}

// recordFileSecrets writes which of the harness secrets a create sent are
// read from a file.
func (r *sandboxCore) recordFileSecrets(sandboxID string, secrets []harness.Secret) error {
	record := fileSecretsRecord{FileSecrets: []string{}}
	for _, secret := range secrets {
		if secret.Delivery == harness.SecretDeliveryFile {
			record.FileSecrets = append(record.FileSecrets, secret.Name)
		}
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.sandboxRoot(sandboxID), 0o755); err != nil {
		return fmt.Errorf("record file secrets: %w", err)
	}
	path := r.fileSecretsRecordPath(sandboxID)
	if err := fsdurable.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("record file secrets: %w", err)
	}
	return nil
}

// readFileSecretsRecord is the sandbox's file secrets record, and false when
// none has been written.
func (r *sandboxCore) readFileSecretsRecord(sandboxID string) (fileSecretsRecord, bool, error) {
	data, err := os.ReadFile(r.fileSecretsRecordPath(sandboxID))
	if errors.Is(err, fs.ErrNotExist) {
		return fileSecretsRecord{}, false, nil
	}
	if err != nil {
		return fileSecretsRecord{}, false, err
	}
	var record fileSecretsRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return fileSecretsRecord{}, false, fmt.Errorf("parse %s: %w", fileSecretsRecordName, err)
	}
	return record, true, nil
}

// updateSandboxProxyPolicy records a pushed part of a sandbox's proxy record —
// its egress policy, its gateways, its sentinels or its credential
// environment — for a sandbox whose container exists, under its proxy-record
// lock, which every removal of the record also takes (removeProxyRecord), and
// never its power lock, so a push is not held up by a start (ADR
// 26-12-10-861). A sandbox with no container is answered ErrNotFound and
// nothing is written: its create carries the policy (ADR 26-10-01-032 §5, ADR
// 26-10-16-470 §5), and a push that raced a delete must not leave an entry
// nothing would ever remove.
func (r *sandboxCore) updateSandboxProxyPolicy(ctx context.Context, sandboxID string, write func() error) error {
	unlock, err := r.lockProxyRecord(ctx, sandboxID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := r.boxes.recordedSandbox(ctx, sandboxID); err != nil {
		return err
	}
	if r.isArchived(sandboxID) {
		return ErrNotFound
	}
	return write()
}

// removeProxyRecord removes the sandbox's proxy record and its proxy material
// under its proxy-record lock. The caller holds its power lock and has
// removed its box, or found none, first: a push that looked for the box
// before has finished writing, and one that looks after finds none and
// writes nothing (ADR 26-12-10-861 §2).
func (r *sandboxCore) removeProxyRecord(ctx context.Context, sandboxID string) error {
	unlock, err := r.lockProxyRecord(ctx, sandboxID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := proxyagent.RemoveSandboxPolicy(ctx, r.root, r.projectID, r.poolID, sandboxID); err != nil {
		return err
	}
	return proxyagent.RemoveSandboxMaterial(r.root, r.projectID, r.poolID, sandboxID)
}

// usageRoutes is a sandbox's usage routes as the proxy holds them.
func usageRoutes(in []workerapimodel.UsageRoute) []modelusage.Route {
	var out []modelusage.Route
	for _, route := range in {
		paths, _ := route.Paths.Get()
		out = append(out, modelusage.Route{Hosts: route.Hosts, Paths: paths, Format: route.Format})
	}
	return out
}

// gatewayRoutes reads the control plane's gateways as the proxy applies them.
func gatewayRoutes(in []workerapimodel.Gateway) []gateway.Route {
	var out []gateway.Route
	for _, route := range in {
		headers, _ := route.RequestHeaders.Get()
		out = append(out, gateway.Route{
			Name:   route.Name,
			Match:  route.Match,
			Target: route.Target,
			RequestHeaders: gateway.HeaderModifier{
				Remove: headers.Remove,
				Set:    gatewayHeaders(headers.Set),
				Add:    gatewayHeaders(headers.Add),
			},
		})
	}
	return out
}

func gatewayHeaders(in []workerapimodel.GatewayHeader) []gateway.Header {
	var out []gateway.Header
	for _, header := range in {
		out = append(out, gateway.Header{Name: header.Name, Value: header.Value.Or(""), Env: header.Env.Or("")})
	}
	return out
}

// destinationRule reads the limit on destinations a sandbox's policy carries;
// absent is unrestricted.
func destinationRule(opt workerclient.OptDestinations) egress.Destinations {
	rule, ok := opt.Get()
	if !ok {
		return egress.Destinations{}
	}
	return egress.Destinations{PublicOnly: rule.PublicOnly.Or(false), Allowed: rule.Allowed, CheckUpstream: rule.CheckUpstream.Or(false)}
}

// egressPolicy reads the control plane's effective egress policy; absent is
// unrestricted.
func egressPolicy(opt workerclient.OptEgressPolicy) egress.Policy {
	policy, ok := opt.Get()
	if !ok {
		return egress.Policy{}
	}
	allow, _ := policy.Allow.Get()
	passthrough, _ := policy.Passthrough.Get()
	return egress.Policy{Allow: allow, DenyByDefault: policy.DenyByDefault.Or(false), Passthrough: passthrough}
}

// DeleteSandbox removes the sandbox's container, its audit trail in the pool
// proxy (ADR 26-11-14-896 §5), its proxy material, and its durable tree, and
// returns only once all of them are gone.
//
// The durable removal is the point: the control plane's delete is synchronous
// and reports success to the user on the strength of this call returning
// (ADR 0022 §3). Until it did, the tree was left to the volume reaper's
// 24-hour retention, so a sandbox could be absent from the API and present on
// disk — including its resolved secrets — for a day.
func (r *DockerSandboxRuntime) DeleteSandbox(ctx context.Context, sandboxID string) error {
	return r.removeSandbox(ctx, sandboxID, true)
}

// reapSandbox removes what a delete does but the sandbox's audit trail, for
// the reapers: a sandbox the control plane no longer holds, or a container
// no tree names, is not the owner's word that its data should go, and its
// trail is left to the proxy's age sweep and budget (ADR 26-11-14-896 §5).
func (r *DockerSandboxRuntime) reapSandbox(ctx context.Context, sandboxID string) error {
	return r.removeSandbox(ctx, sandboxID, false)
}

func (r *DockerSandboxRuntime) removeSandbox(ctx context.Context, sandboxID string, purge bool) (resultErr error) {
	unlock, err := r.lockPowerOp(ctx, sandboxID, "removal")
	if err != nil {
		return err
	}
	defer unlock()
	// Before the lock is let go of, and only once the sandbox is gone: a
	// removal that failed leaves it, and a boot of it, to be seen by
	// another process of the pool.
	defer func() {
		if resultErr == nil {
			r.forgetLocks(sandboxID)
		}
	}()

	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil {
		if _, err := r.client.ContainerRemove(ctx, sb.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			return err
		}
	}
	// Once the container is gone, so nothing records more, and before the
	// tree, so a purge the proxy could not take is retried with the
	// sandbox still on the pool.
	if purge {
		if err := r.purgeAudit(ctx, sandboxID); err != nil {
			return err
		}
	}
	// Clean up proxy material even if the container was already gone, so a
	// repeated delete still reclaims the client certificate and staged files.
	if err := r.removeProxyRecord(ctx, sandboxID); err != nil {
		return err
	}
	// Before the tree goes, since the tree holds the namespace an older pool
	// minted: every image this sandbox published into the pool registry to
	// build from (ADR 0047), and every build's result, is removed with it.
	if err := r.removePublishedImages(sandboxID); err != nil {
		return err
	}
	if err := os.RemoveAll(r.sandboxRoot(sandboxID)); err != nil {
		return fmt.Errorf("remove sandbox data for %s: %w", sandboxID, err)
	}
	return nil
}

// legacyRegistryNamespaceFile is where a pool before ADR 26-10-29-160 kept the
// unguessable namespace it minted a sandbox, in the sandbox's durable tree.
const legacyRegistryNamespaceFile = "registry-namespace"

// removePublishedImages drops the sandbox's registry namespace, which is its
// ID (ADR 26-10-29-160 §2), and everything under it; and the namespace an
// older pool minted it, if its tree still names one, since nothing else ever
// will. A sandbox that never built has nothing there, which is not an error.
func (r *sandboxCore) removePublishedImages(sandboxID string) error {
	if err := buildkitagent.RemoveRegistryNamespace(r.root, r.projectID, r.poolID, sandboxID); err != nil {
		return err
	}
	legacy, err := os.ReadFile(filepath.Join(r.sandboxRoot(sandboxID), legacyRegistryNamespaceFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return buildkitagent.RemoveRegistryNamespace(r.root, r.projectID, r.poolID, strings.TrimSpace(string(legacy)))
}

const (
	// proxyMaterialGracePeriod spares material first staged this recently
	// from the reaper. It is a backstop: what protects a create in flight is
	// the sandbox's lock, which the reaper takes (reapSandboxMaterial). The
	// age is the record directory's, which only the first stage sets.
	proxyMaterialGracePeriod = 15 * time.Minute
	// proxyMaterialEventDebounce coalesces a burst of container-destroy events
	// into a single reconcile pass.
	proxyMaterialEventDebounce = 5 * time.Second
	// proxyMaterialWatchBackoff paces reconnection to the Docker event stream.
	proxyMaterialWatchBackoff = 5 * time.Second
	// proxyMaterialBackstopInterval rechecks persisted material so removals that
	// happened while the pool was down are reported after the creation grace
	// period, even when the Docker event stream remains healthy.
	proxyMaterialBackstopInterval = time.Minute
	// sandboxVolumeRetention is how long a sandbox tree
	// (data/config/sources/secrets) is kept once the control plane no longer
	// holds its sandbox, and how long an orphaned pool's data subtree is kept.
	//
	// It is not how long a sandbox without a container survives: one the
	// control plane holds keeps its tree indefinitely (ADR 26-10-01-876). The
	// window is the margin against a wrong answer from the control plane — a
	// restored database, a bad query — and covers an import whose tree is
	// restored before its row exists.
	sandboxVolumeRetention = 24 * time.Hour
	// gitCacheSweepInterval paces the care of this pool's Git caches: the
	// namespaces of sandboxes that are gone removed, and every cache
	// collected, with the cache to itself while it is (ADR 26-10-10-545 §5).
	// A delivery to a remote waits out its cache's collection, so it is rare.
	gitCacheSweepInterval = 24 * time.Hour
	// gitCacheRetention is how long a cache no sandbox uses is kept after its
	// last delivery. It is what makes the next sandbox from a remote a delta
	// after the last one was deleted, so it is long.
	gitCacheRetention = 30 * 24 * time.Hour
	// sandboxVolumeReapInterval paces the sandbox tree reaper. Each pass asks
	// the control plane, and nothing it collects is younger than a day.
	sandboxVolumeReapInterval = 10 * time.Minute
	// sandboxVolumeHeldTimeout bounds one ask for the held set. A request that
	// connects and never answers would otherwise stop the reaper for good, with
	// nothing logged; timing out is a pass that reaps nothing, and the next one
	// asks again.
	sandboxVolumeHeldTimeout = 30 * time.Second
	// sandboxVolumeUnheldMarker records, inside a sandbox's tree, when the tree
	// was first seen outside the control plane's held set. The tree is reaped
	// once it predates sandboxVolumeRetention.
	sandboxVolumeUnheldMarker = ".discobox-unheld-at"
	// legacySandboxVolumeTombstone is the clock the reaper kept when it judged a
	// tree by its container alone. It is removed, never read: a clock started by
	// container absence says nothing about whether the sandbox is held.
	legacySandboxVolumeTombstone = ".discobox-orphaned-at"
	// poolDataTombstone records, inside an orphaned pool's data subtree, when
	// pool-sync first found the pool outside the known set.
	poolDataTombstone = ".discobox-orphaned-at"
)

func (r *sandboxCore) liveSandboxIDs(ctx context.Context) ([]string, error) {
	sandboxes, err := r.boxes.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	live := make([]string, 0, len(sandboxes))
	for _, sb := range sandboxes {
		if sb.SandboxID != "" {
			live = append(live, sb.SandboxID)
		}
	}
	return live, nil
}

// WatchProxyMaterial reclaims orphaned pool-local proxy material after
// establishing a Docker event subscription, on managed sandbox destroy events,
// and on a slow level-triggered backstop.
//
// It reports nothing to the control plane: a sandbox whose container is gone
// is an observation, and observations travel on the state channel
// (statereport.go). This is only about reclaiming disk.
func (r *DockerSandboxRuntime) WatchProxyMaterial(ctx context.Context, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	for ctx.Err() == nil {
		if err := r.watchProxyMaterialEvents(ctx, logger); err != nil && ctx.Err() == nil {
			logger.Warn("watch sandbox container events", "error", err)
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(proxyMaterialWatchBackoff):
		}
	}
}

// reconcileSandboxMaterial reclaims the proxy material of sandboxes that no
// longer have a container here. It is the recovery path for containers deleted
// out of band or while the pool was down, which never run through
// DeleteSandbox, run on each burst of destroy events and on a slow backstop.
//
// A sandbox's container is missing for a moment in every replacement, between
// removing the old one and creating the new, after the create has already
// registered the new one's sentinels and policy. The create holds the
// sandbox's lock across that gap, so a candidate is reaped only under that
// lock, and only once a look taken under it still finds no container. A lock
// someone holds is skipped rather than waited for: whatever holds it is
// operating on the sandbox, and a create can hold it for minutes, which would
// stall the event stream this runs from. The next pass looks again.
func (r *sandboxCore) reconcileSandboxMaterial(ctx context.Context, logger *slog.Logger) {
	live, err := r.liveSandboxIDs(ctx)
	if err != nil {
		logger.Warn("list sandbox containers", "error", err)
		return
	}
	orphans, err := proxyagent.OrphanedSandboxIDs(r.root, r.projectID, r.poolID, live, proxyMaterialGracePeriod)
	if err != nil {
		logger.Warn("scan orphaned sandbox material", "error", err)
	}
	for _, sandboxID := range orphans {
		// A snapshot build has no sandbox container to be found by, and its
		// material outlives an agent that restarted under it: it is the
		// snapshot sweep's, which removes it only once its container is gone,
		// since an identity with no egress entry is unrestricted.
		if layout.IsSnapshotID(sandboxID) {
			continue
		}
		r.reapSandboxMaterial(ctx, logger, sandboxID)
	}
	r.reapLockFiles(logger, live)
}

// reapSandboxMaterial removes one orphan candidate's proxy material and policy
// when nothing holds its power lock or its proxy-record lock and it still has
// no container. Either held is skipped until the next pass.
func (r *sandboxCore) reapSandboxMaterial(ctx context.Context, logger *slog.Logger, sandboxID string) {
	unlock, locked, err := r.tryLockPower(sandboxID, "material reap")
	if err != nil {
		logger.Warn("lock a sandbox before reaping its proxy material", "sandboxID", sandboxID, "error", err)
		return
	}
	if !locked {
		return
	}
	defer unlock()
	unlockRecord, locked, err := r.tryLockProxyRecord(sandboxID)
	if err != nil {
		logger.Warn("lock a sandbox's proxy record before reaping it", "sandboxID", sandboxID, "error", err)
		return
	}
	if !locked {
		return
	}
	defer unlockRecord()
	// The look a push takes, so no push writes back what this removes, and
	// the driver is not waited on under the proxy-record lock.
	if _, err := r.boxes.recordedSandbox(ctx, sandboxID); !errors.Is(err, ErrNotFound) {
		if err != nil {
			logger.Warn("look up sandbox container before reaping its proxy material", "sandboxID", sandboxID, "error", err)
		}
		return
	}
	if err := proxyagent.RemoveSandboxPolicy(ctx, r.root, r.projectID, r.poolID, sandboxID); err != nil {
		logger.Warn("remove sandbox proxy sentinels", "sandboxID", sandboxID, "error", err)
	}
	if err := proxyagent.RemoveSandboxMaterial(r.root, r.projectID, r.poolID, sandboxID); err != nil {
		logger.Warn("remove sandbox proxy material", "sandboxID", sandboxID, "error", err)
	}
}

// HeldSandboxes answers which sandboxes the control plane holds on this pool,
// in any state. An error is no answer, and is never read as an empty set.
type HeldSandboxes func(ctx context.Context) ([]string, error)

// WatchSandboxVolumes reaps the durable trees
// (pools/{poolID}/sandboxes/{sandboxID}) of sandboxes the control plane no
// longer holds, on a slow interval (ADR 26-10-01-876), with all else this pool
// keeps for them, their containers first; removes the sandbox containers of
// this pool that neither a tree nor a sandbox the control plane holds names,
// as a machine pool removes its orphan machines; and on a slower interval
// reaps their namespaces of this pool's Git caches, collecting each cache as
// it goes (ADR 26-10-10-545 §5).
//
// Whether a container exists plays no part in which trees go. A sandbox the
// control plane holds — failed and awaiting repair, archived, or on its way
// out — keeps its tree however long it has had no container; deletion
// removes the tree itself, through DeleteSandbox, and confirms it (ADR 0022
// §3). What the reaper collects is what a delete that never reached this pool
// left: its container, too, which would otherwise pin its image for good.
func (r *DockerSandboxRuntime) WatchSandboxVolumes(ctx context.Context, logger *slog.Logger, held HeldSandboxes) {
	if logger == nil {
		logger = slog.Default()
	}
	ticker := time.NewTicker(sandboxVolumeReapInterval)
	defer ticker.Stop()
	for {
		r.reapUnheldSandboxes(ctx, logger, held, time.Now())
		// When the last sweep ran is the store's to remember, on disk: a pool
		// agent that restarts often neither repacks every cache each time it
		// does nor goes without ever collecting one.
		r.gitCache.SweepIfDue(ctx, gitCacheSweepInterval, gitcache.Held(held), gitcache.SweepOptions{
			NamespaceRetention: sandboxVolumeRetention,
			CacheRetention:     gitCacheRetention,
		}, time.Now(), logger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// WatchImages reclaims unused Discobox images, and orphaned box volumes, from
// this pool's Docker daemon on a slow interval (ADR 0040).
//
// The pool agent owns this daemon, so it is the thing that reclaims it: images
// land here by sync and by pull, they persist on this daemon across pool
// container replacement (the pool container runs no daemon of its own), and
// nothing else is in a position to clean them up when the control plane cannot
// be reached.
func (r *DockerSandboxRuntime) WatchImages(ctx context.Context, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	retention, err := imagereap.RetentionFromEnv()
	if err != nil {
		// A bad value must not take the pool down, and refusing to reclaim is
		// the safe direction, so fall back to the default and say so.
		logger.Warn("invalid image retention, using default", "error", err, "retention", imagereap.DefaultRetention)
		retention = imagereap.DefaultRetention
	}
	// Derived from the window, so a development pool — which is handed a short
	// retention by the control plane and has no other way to know it is one —
	// reclaims on a development cadence too.
	ticker := time.NewTicker(imagereap.ReclaimInterval(retention))
	defer ticker.Stop()
	for {
		r.reclaimImages(ctx, logger, retention)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// imageKeepReferences names the images this pool's daemon must keep whether or
// not a container runs one: the sandbox base image, which every box it starts
// runs. Naming it also keeps the newest image of its repository, and only of
// that one (ADR 26-11-13-655 §3). Every other image this daemon still needs
// is one a container refers to, which imagereap counts whether the container
// runs or not.
func (r *DockerSandboxRuntime) imageKeepReferences() []string {
	if r.sandboxBaseImage == "" {
		return nil
	}
	return []string{r.sandboxBaseImage}
}

func (r *DockerSandboxRuntime) reclaimImages(ctx context.Context, logger *slog.Logger, retention time.Duration) {
	// An image synced or pulled but not yet run is covered by retention, and
	// re-synced or re-pulled on demand if it does age out.
	if _, err := imagereap.Reclaim(ctx, r.client, imagereap.Options{Retention: retention, Keep: r.imageKeepReferences(), Logger: logger}); err != nil {
		logger.Warn("reclaim unused Discobox images", "error", err)
	}
	// The agents extracted for delivered sandboxes go on the same pace, once
	// no sandbox's platform reaches their layer.
	ids, err := r.StoredSandboxIDs(ctx)
	if err == nil {
		err = r.sweepAgents(ctx, ids)
	}
	if err != nil {
		logger.Warn("remove unused sandbox agents", "error", err)
	}
	// And the runtime-state volumes of containers that are gone.
	if err := boxvolumes.Sweep(ctx, r.client, logger); err != nil {
		logger.Warn("remove orphaned box volumes", "error", err)
	}
	// And whatever a snapshot build left when its pool agent stopped.
	if err := r.sweepSnapshotBuilds(ctx); err != nil {
		logger.Warn("remove what snapshot builds left", "error", err)
	}
}

// SyncKnownPools reaps whole orphaned pools on this shared host daemon: any pool
// whose ID is not in knownPoolIDs (and is not this agent's own pool) has its
// sandbox containers removed and its data/proxy subtrees reclaimed. Sandbox
// containers are ephemeral and removed immediately; the persistent data subtree
// is kept for the retention window (via a tombstone), as an unheld sandbox tree
// is.
//
// The set was read before this scan, so a sibling pool created in between is
// missing from it while already owning containers and directories here. What
// was made since listedAt is spared (madeSinceList); the next sync, with a
// newer list, judges it.
func (r *DockerSandboxRuntime) SyncKnownPools(ctx context.Context, knownPoolIDs []string, listedAt time.Time) error {
	logger := slog.Default()
	known := make(map[string]struct{}, len(knownPoolIDs)+1)
	for _, id := range knownPoolIDs {
		if id = strings.TrimSpace(id); id != "" {
			known[id] = struct{}{}
		}
	}
	// Never reap this agent's own pool, even if the caller omitted it.
	known[r.poolID] = struct{}{}

	containers, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: r.projectFilters()})
	if err != nil {
		return err
	}
	for _, ctr := range containers.Items {
		poolID := ctr.Labels[agentcontainers.LabelPool]
		if _, ok := known[poolID]; ok || !agentcontainers.OwnedBy(r.projectID, poolID, ctr.Labels, ctr.Names) {
			continue
		}
		if madeSinceList(time.Unix(ctr.Created, 0), listedAt) {
			continue
		}
		if _, err := r.client.ContainerRemove(ctx, ctr.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			logger.Warn("remove orphan pool sandbox container", "poolID", poolID, "container", ctr.ID, "error", err)
		}
	}
	// And a snapshot build its pool left, which is no sandbox container.
	builds, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: r.snapshotBuildFilters()})
	if err != nil {
		return err
	}
	for _, ctr := range builds.Items {
		poolID := ctr.Labels[agentcontainers.LabelPool]
		if _, ok := known[poolID]; ok || !agentcontainers.OwnedBy(r.projectID, poolID, ctr.Labels, ctr.Names) {
			continue
		}
		if madeSinceList(time.Unix(ctr.Created, 0), listedAt) {
			continue
		}
		if _, err := r.client.ContainerRemove(ctx, ctr.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			logger.Warn("remove orphan pool snapshot build", "poolID", poolID, "container", ctr.ID, "error", err)
		}
	}

	reapUnknownPools(
		r.poolsRoot(),
		r.cachePoolsRoot(),
		proxyagent.PoolsRoot(r.root, r.projectID),
		known, listedAt, sandboxVolumeRetention, time.Now(), logger,
	)
	return nil
}

// poolSyncListMargin widens "made since the list was read" backwards. It
// covers the request's transit, which the control plane's age cannot include,
// a container's creation time being whole seconds, and file timestamps taken
// from a coarse kernel clock. Sparing an orphan made just before the read
// costs only a wait for the next sync.
const poolSyncListMargin = 10 * time.Second

// madeSinceList reports whether something made at t may postdate the read of
// the known set listed at listedAt, so that its pool's absence from the set
// says nothing. A zero listedAt (a control plane that sends no age) spares
// nothing. A container's time is its daemon's clock: pool-sync reaps only on
// a shared daemon, the agent's own host's, so that clock is the agent's.
func madeSinceList(t, listedAt time.Time) bool {
	return !listedAt.IsZero() && t.After(listedAt.Add(-poolSyncListMargin))
}

// dirMadeSinceList is madeSinceList for a pool directory, judged by its
// modification time: a directory made after the read was modified after it.
func dirMadeSinceList(dir string, listedAt time.Time) bool {
	if listedAt.IsZero() {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && madeSinceList(info.ModTime(), listedAt)
}

// reapUnknownPools reclaims the data, cache, and proxy subtrees of pools not in the
// known set. Data subtrees hold persistent sandbox data, so they get the same
// retention as an unheld sandbox tree; cache and proxy material
// are regenerable, so their subtrees are reaped once no retained data subtree
// remains. A subtree made since listedAt is spared (SyncKnownPools).
//
// A known pool's data subtree loses any tombstone an earlier sync left: the
// pool was missing then and is not now, so if it is ever missed again its
// retention starts afresh rather than having already run out.
func reapUnknownPools(dataPoolsRoot, cachePoolsRoot, proxyPoolsRoot string, known map[string]struct{}, listedAt time.Time, retention time.Duration, now time.Time, logger *slog.Logger) {
	for poolID := range known {
		tombstone := filepath.Join(dataPoolsRoot, poolID, poolDataTombstone)
		if err := os.Remove(tombstone); err != nil && !os.IsNotExist(err) {
			logger.Warn("clear a known pool's orphan tombstone", "poolID", poolID, "error", err)
		}
	}
	for _, poolID := range unknownPoolDirs(dataPoolsRoot, known, logger) {
		dir := filepath.Join(dataPoolsRoot, poolID)
		tombstone := filepath.Join(dir, poolDataTombstone)
		diedAt, ok := readSandboxTombstone(tombstone)
		if !ok {
			// Judged by the directory only while it has no tombstone: writing
			// one modifies it, and an earlier sync already found it old enough.
			if dirMadeSinceList(dir, listedAt) {
				continue
			}
			writeSandboxTombstone(tombstone, now, logger)
			continue
		}
		if now.Sub(diedAt) < retention {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			logger.Warn("reap orphan pool data", "poolID", poolID, "error", err)
			continue
		}
		_ = os.RemoveAll(filepath.Join(cachePoolsRoot, poolID))
		_ = os.RemoveAll(filepath.Join(proxyPoolsRoot, poolID))
		logger.Info("reaped orphan pool", "poolID", poolID, "deadFor", now.Sub(diedAt).Truncate(time.Minute).String())
	}
	// Cache and proxy leftovers whose data subtree is already gone are
	// regenerable: reap them immediately.
	for _, root := range []string{cachePoolsRoot, proxyPoolsRoot} {
		for _, poolID := range unknownPoolDirs(root, known, logger) {
			if _, err := os.Stat(filepath.Join(dataPoolsRoot, poolID)); err == nil {
				continue // its retention is tracked on the data side above
			}
			if dirMadeSinceList(filepath.Join(root, poolID), listedAt) {
				continue
			}
			_ = os.RemoveAll(filepath.Join(root, poolID))
		}
	}
}

// unknownPoolDirs returns the pool-ID subdirectories under root that are not in
// the known set.
func unknownPoolDirs(root string, known map[string]struct{}, logger *slog.Logger) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("scan pools root", "root", root, "error", err)
		}
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, ok := known[entry.Name()]; ok {
			continue
		}
		out = append(out, entry.Name())
	}
	return out
}

// reapUnheldSandboxVolumes is one pass of the sandbox tree reaper. root is this
// pool's own sandboxes directory and held answers for this pool alone, so the
// set is exactly as wide as the tree it is judged against.
//
// The trees are listed before the control plane is asked. A sandbox's row is
// written before any create reaches this pool, so every tree listed here whose
// sandbox exists is in the answer that follows; an import restores its tree
// before its row (ADR 0123 §3), and the retention window covers that.
//
// release, when set, is what else goes with a tree that is reaped, before the
// tree does: a machine pool's sandbox machine. A tree whose release fails is
// kept for the next pass, so nothing it names is left without a record.
func reapUnheldSandboxVolumes(ctx context.Context, root string, held HeldSandboxes, retention time.Duration, now time.Time, logger *slog.Logger, release func(ctx context.Context, sandboxID string) error) {
	trees, err := storedSandboxIDs(root)
	if err != nil {
		logger.Warn("scan sandbox volume root", "root", root, "error", err)
		return
	}
	if len(trees) == 0 {
		return
	}
	heldCtx, cancel := context.WithTimeout(ctx, sandboxVolumeHeldTimeout)
	ids, err := held(heldCtx)
	cancel()
	if err != nil {
		logger.Warn("list the sandboxes the control plane holds; reaping no sandbox trees this pass", "error", err)
		return
	}
	heldSet := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		heldSet[strings.TrimSpace(id)] = struct{}{}
	}
	for _, sandboxID := range trees {
		dir := filepath.Join(root, sandboxID)
		_ = os.Remove(filepath.Join(dir, legacySandboxVolumeTombstone))
		marker := filepath.Join(dir, sandboxVolumeUnheldMarker)
		if _, ok := heldSet[sandboxID]; ok {
			// Held, or held again: whatever clock an earlier answer started
			// no longer applies.
			_ = os.Remove(marker)
			continue
		}
		unheldAt, ok := readSandboxTombstone(marker)
		if !ok {
			// Said out loud: this starts the only window anyone has to notice
			// a control plane that has forgotten a sandbox it should hold.
			logger.Warn("sandbox tree is not held by the control plane; reaping it after retention", "sandboxID", sandboxID, "retention", retention.String())
			writeSandboxTombstone(marker, now, logger)
			continue
		}
		if now.Sub(unheldAt) < retention {
			continue
		}
		if release != nil {
			if err := release(ctx, sandboxID); err != nil {
				logger.Warn("release an unheld sandbox's box before reaping its tree", "sandboxID", sandboxID, "error", err)
				continue
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			logger.Warn("reap unheld sandbox volume", "sandboxID", sandboxID, "error", err)
			continue
		}
		logger.Info("reaped unheld sandbox volume", "sandboxID", sandboxID, "unheldFor", now.Sub(unheldAt).Truncate(time.Minute).String())
	}
}

// reapUnheldSandboxes is one pass of the reaper over what this pool keeps for
// sandboxes the control plane no longer holds. An unheld tree goes the way a
// delete takes a sandbox, its container, proxy material and published images
// with it; then the containers no tree names.
func (r *DockerSandboxRuntime) reapUnheldSandboxes(ctx context.Context, logger *slog.Logger, held HeldSandboxes, now time.Time) {
	reapUnheldSandboxVolumes(ctx, r.sandboxesRoot(), held, sandboxVolumeRetention, now, logger, r.reapSandbox)
	r.reapOrphanContainers(ctx, logger, held, now)
}

// containerOrphanMarkersName is the directory, in the pool's durable state,
// that holds when each orphan sandbox container was first seen, by sandbox ID.
const containerOrphanMarkersName = "container-orphans"

// reapOrphanContainers removes the sandbox containers of this pool that
// neither a tree of this pool nor a sandbox the control plane holds names
// (reapOrphans): the container of a sandbox whose tree is already gone, which
// the tree reaper never sees. Each goes as DeleteSandbox takes it, under the
// sandbox's lock. Only a container labeled with a sandbox ID is considered.
func (r *DockerSandboxRuntime) reapOrphanContainers(ctx context.Context, logger *slog.Logger, held HeldSandboxes, now time.Time) {
	containers, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: r.filters("")})
	if err != nil {
		logger.Warn("list the pool's sandbox containers", "error", err)
		return
	}
	stored, err := r.StoredSandboxIDs(ctx)
	if err != nil {
		logger.Warn("list the pool's sandbox trees", "error", err)
		return
	}
	var found []string
	for _, ctr := range containers.Items {
		if sandboxID, ok := orphanContainerName(ctr.Labels[sandboxLabelSandbox]); ok {
			found = append(found, sandboxID)
		}
	}
	reapOrphans(ctx, logger, held, stored, now, orphanSweep{
		kind:    "sandbox container",
		markers: filepath.Join(r.root.PoolData(r.projectID, r.poolID), containerOrphanMarkersName),
		found:   found,
		nameOf:  orphanContainerName,
		remove:  r.reapSandbox,
	})
}

// orphanContainerName is the sandbox ID a container is judged and recorded
// by. It names a marker file, so only a sandbox's ID (`sbx_…`) with nothing a
// path could make of it is one.
func orphanContainerName(sandboxID string) (string, bool) {
	sandboxID = strings.TrimSpace(sandboxID)
	if !strings.HasPrefix(sandboxID, id.PrefixSandbox+"_") || strings.ContainsAny(sandboxID, `/\`) || sandboxID == "." || sandboxID == ".." {
		return "", false
	}
	return sandboxID, true
}

// orphanSweep is one kind of thing a runtime makes for a sandbox outside its
// tree — a container, a machine — as reapOrphans judges it.
type orphanSweep struct {
	// kind names it in the log.
	kind string
	// markers is the directory that holds when each orphan was first seen,
	// one file per name.
	markers string
	// found is the name of each one on the pool.
	found []string
	// nameOf is the name a sandbox's would have, if it can have one.
	nameOf func(sandboxID string) (string, bool)
	// remove removes the one of that name.
	remove func(ctx context.Context, name string) error
}

// reapOrphans removes each thing sweep found that neither a tree of this pool
// (stored) nor a sandbox the control plane holds names, once it has been seen
// so for sandboxVolumeRetention, as an unheld tree is kept. The listing comes
// before the control plane is asked, as reapUnheldSandboxVolumes's does, so a
// sandbox made in between is in the answer. No answer removes nothing.
func reapOrphans(ctx context.Context, logger *slog.Logger, held HeldSandboxes, stored []string, now time.Time, sweep orphanSweep) {
	heldCtx, cancel := context.WithTimeout(ctx, sandboxVolumeHeldTimeout)
	heldIDs, err := held(heldCtx)
	cancel()
	if err != nil {
		logger.Warn("list the sandboxes the control plane holds; removing no orphan "+sweep.kind+" this pass", "error", err)
		return
	}
	named := map[string]bool{}
	for _, sandboxID := range append(slices.Clone(stored), heldIDs...) {
		if name, ok := sweep.nameOf(strings.TrimSpace(sandboxID)); ok {
			named[name] = true
		}
	}
	orphans := map[string]bool{}
	for _, name := range sweep.found {
		if named[name] || orphans[name] {
			continue
		}
		orphans[name] = true
		marker := filepath.Join(sweep.markers, name)
		seen, ok := readSandboxTombstone(marker)
		if !ok {
			logger.Warn(sweep.kind+" is named by no sandbox of this pool; removing it after retention", "name", name, "retention", sandboxVolumeRetention.String())
			if err := os.MkdirAll(sweep.markers, 0o700); err != nil {
				logger.Warn("record an orphan "+sweep.kind, "name", name, "error", err)
				continue
			}
			writeSandboxTombstone(marker, now, logger)
			continue
		}
		if now.Sub(seen) < sandboxVolumeRetention {
			continue
		}
		if err := sweep.remove(ctx, name); err != nil {
			logger.Warn("remove an orphan "+sweep.kind, "name", name, "error", err)
			continue
		}
		_ = os.Remove(marker)
		logger.Info("removed an orphan "+sweep.kind, "name", name, "orphanedFor", now.Sub(seen).Truncate(time.Minute).String())
	}
	// One named again, or gone, starts no clock.
	entries, _ := os.ReadDir(sweep.markers)
	for _, entry := range entries {
		if !orphans[entry.Name()] {
			_ = os.Remove(filepath.Join(sweep.markers, entry.Name()))
		}
	}
}

func readSandboxTombstone(path string) (time.Time, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func writeSandboxTombstone(path string, at time.Time, logger *slog.Logger) {
	if err := os.WriteFile(path, []byte(at.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		logger.Warn("stamp sandbox volume tombstone", "path", path, "error", err)
	}
}

// watchProxyMaterialEvents subscribes to the Docker event stream for managed
// sandbox container destroy events, then reconciles, then blocks kicking a
// debounced reconcile for each burst. It returns when the stream ends or errors
// so the caller can reconnect.
//
// The reconcile runs after the subscription is opened, and the subscription uses
// a Since timestamp captured before opening it, so the daemon replays any
// destroy that occurs in the window between opening the stream and the reconcile
// completing. This closes the race where a container deleted just after a
// startup reconcile would otherwise be missed until the next reconnect.
func (r *DockerSandboxRuntime) watchProxyMaterialEvents(ctx context.Context, logger *slog.Logger) error {
	since := time.Now()
	filters := client.Filters{}
	filters = filters.Add("type", string(events.ContainerEventType))
	filters = filters.Add("event", string(events.ActionDestroy))
	filters = filters.Add("label", agentcontainers.LabelManaged+"=true")
	filters = filters.Add("label", agentcontainers.LabelProject+"="+r.projectID)
	filters = filters.Add("label", agentcontainers.LabelPool+"="+r.poolID)
	result := r.client.Events(ctx, client.EventsListOptions{
		Since:   fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()),
		Filters: filters,
	})

	// Reconcile once the subscription is established. Destroys from `since`
	// onward are buffered by the daemon and delivered on the stream below, so the
	// reconcile and the replayed events together cover every deletion.
	r.reconcileSandboxMaterial(ctx, logger)

	debounce := time.NewTimer(0)
	if !debounce.Stop() {
		<-debounce.C
	}
	defer debounce.Stop()
	backstop := time.NewTicker(proxyMaterialBackstopInterval)
	defer backstop.Stop()
	pending := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-result.Err:
			return err
		case <-result.Messages:
			if !pending {
				pending = true
				debounce.Reset(proxyMaterialEventDebounce)
			}
		case <-debounce.C:
			pending = false
			r.reconcileSandboxMaterial(ctx, logger)
		case <-backstop.C:
			r.reconcileSandboxMaterial(ctx, logger)
		}
	}
}

// adoptSourcePaths moves a source that was materialized under its seed-derived
// name to the slug the control plane assigned it.
//
// It exists because the pool was not told the slug at all until this change:
// every sandbox created before it holds its non-primary sources under the
// slugified reference key, which is the wrong directory for every path that
// addresses a source by slug -- the git route a client fetches from, the
// materialized marker, the mounts. Renaming is what makes those sandboxes whole
// again; materializing afresh would clone over the top of them and strand the
// work already committed there.
//
// Nothing to adopt is the overwhelmingly common case and costs one stat per
// source. A rename is only ever made into a name that is free, so a sandbox
// already holding both is left exactly as it is.
func (r *DockerSandboxRuntime) adoptSourcePaths(ctx context.Context, sandboxID string, sources []sandboxSource) error {
	for _, source := range sources {
		if source.keySlug == "" {
			continue
		}
		for _, pair := range [][2]string{
			{r.sandboxSourcePath(sandboxID, source.keySlug), r.sandboxSourcePath(sandboxID, source.slug)},
			{r.sandboxOriginPath(sandboxID, source.keySlug), r.sandboxOriginPath(sandboxID, source.slug)},
		} {
			from, to := pair[0], pair[1]
			if _, err := os.Stat(from); err != nil {
				continue
			}
			if _, err := os.Stat(to); err == nil {
				continue
			}
			if err := os.Rename(from, to); err != nil {
				return fmt.Errorf("adopt source %q from %s: %w", source.slug, filepath.Base(from), err)
			}
			slog.InfoContext(ctx, "adopted a sandbox source materialized under its old name",
				"sandboxId", sandboxID, "slug", source.slug, "from", from, "to", to)
		}
	}
	return nil
}

// GitOriginPath is where a source's origin is served from; see
// originLocation. A bare origin is probed for HEAD rather than `.git`, which
// is what every repository has and a directory does not, and it exists from
// provisioning onwards, before the source has been delivered, which is the
// whole point — it is what the client pushes into while the sandbox parks
// (ADR 0058 §4).
func (r *sandboxCore) GitOriginPath(ctx context.Context, sandboxID, slug string) (GitRepositoryLocation, error) {
	sb, err := r.boxes.GetSandbox(ctx, sandboxID)
	if err != nil {
		return GitRepositoryLocation{}, err
	}
	return r.originLocation(ctx, sandboxID, slug, sb.Env)
}

// GitCache is this pool's cache of Git.
func (r *sandboxCore) GitCache() *gitcache.Store {
	return r.gitCache
}

// SourcePullBinding is how one pull of a source goes (Runtime.BindSourcePull).
// No Bindings is an anonymous pull. One is a bound pull: Credential is the
// box's sentinel, and Via its route through the pool's proxy. More than one
// is a conflict, and the source is not pulled.
type SourcePullBinding struct {
	Bindings   []sourcecache.Binding
	Credential *sourcecache.Credential
	Via        *gitcache.ProxyRoute
	close      func()
}

// Conflict reports whether more than one git route binding covers the
// remote (ADR 26-12-21-520 §3).
func (b SourcePullBinding) Conflict() bool {
	return len(b.Bindings) > 1
}

// Close ends a bound pull's way through the pool's proxy.
func (b SourcePullBinding) Close() {
	if b.close != nil {
		b.close()
	}
}

// gitPullUsername is the username a bound pull's Git sends with the box's
// sentinel to host. GitHub and Gitea take any username with a token. GitLab
// takes `oauth2` with an OAuth token and with any access token, and Bitbucket
// Cloud takes `x-token-auth` with an access token. A self-hosted GitLab is
// sent the default, which its access tokens take and its OAuth tokens do not.
// A Bitbucket app password needs its account's name, which a binding does not
// carry.
func gitPullUsername(host string) string {
	switch strings.ToLower(host) {
	case "gitlab.com":
		return "oauth2"
	case "bitbucket.org":
		return "x-token-auth"
	}
	return "x-access-token"
}

// BindSourcePull is Runtime.BindSourcePull.
func (r *sandboxCore) BindSourcePull(ctx context.Context, sandboxID string, remote *url.URL) (SourcePullBinding, error) {
	if err := AwaitStaged(ctx); err != nil {
		return SourcePullBinding{}, err
	}
	found, err := proxyagent.GitRouteBindings(r.root, r.projectID, r.poolID, sandboxID, remote)
	if err != nil {
		return SourcePullBinding{}, fmt.Errorf("read sandbox %s's bindings for its source pull: %w", sandboxID, err)
	}
	switch len(found) {
	case 0:
		return SourcePullBinding{}, nil
	case 1:
	default:
		out := SourcePullBinding{}
		for _, binding := range found {
			out.Bindings = append(out.Bindings, binding.Binding)
		}
		return out, nil
	}
	if err := proxyagent.AwaitSecretsApplied(ctx, r.root, r.projectID, r.poolID); err != nil {
		return SourcePullBinding{}, err
	}
	through, err := proxyagent.OpenGitProxy(ctx, r.root, r.projectID, r.poolID, sandboxID, remote)
	if err != nil {
		return SourcePullBinding{}, fmt.Errorf("open sandbox %s's way through the pool's proxy for its source pull: %w", sandboxID, err)
	}
	return SourcePullBinding{
		Bindings:   []sourcecache.Binding{found[0].Binding},
		Credential: &sourcecache.Credential{Username: gitPullUsername(remote.Hostname()), Password: found[0].Sentinel},
		Via:        &through.Route,
		close:      through.Close,
	}, nil
}

// sandboxUserFromEnv recovers the sandbox's resolved user from the
// DISCOBOX_USER_UID/DISCOBOX_USER_GID env vars envWithSandboxUser stamped onto
// the container, defaulting to root (uid/gid 0) to match resolveSandboxUser.
func sandboxUserFromEnv(env map[string]string) (uid, gid int) {
	if parsed, err := strconv.Atoi(env["DISCOBOX_USER_UID"]); err == nil {
		uid = parsed
	}
	if parsed, err := strconv.Atoi(env["DISCOBOX_USER_GID"]); err == nil {
		gid = parsed
	}
	return uid, gid
}

func (r *DockerSandboxRuntime) SandboxDialer(ctx context.Context, sandboxID string, port int) (*Dialer, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid sandbox port %d", port)
	}
	containers, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: r.filters(sandboxID)})
	if err != nil {
		return nil, err
	}
	if len(containers.Items) == 0 {
		return nil, ErrNotFound
	}
	inspect, err := r.client.ContainerInspect(ctx, containers.Items[0].ID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	dial, err := containerDialer(sandboxID, inspect.Container, port)
	if err != nil || port != SandboxAgentPort {
		return dial, err
	}
	// Over TLS where its bootstrap told the agent to serve TLS (ADR
	// 26-10-29-481 §3); every other port is the sandbox's own.
	return r.agentDialer(sandboxID, dial)
}

// containerDialer reaches a port in a sandbox container at its address on the
// pool's network, the one shape of reachability a Docker pool has: the pool
// and its sandboxes share that network.
func containerDialer(sandboxID string, inspect container.InspectResponse, port int) (*Dialer, error) {
	ip := containerIPAddress(inspect)
	if ip == "" {
		return nil, fmt.Errorf("sandbox %q does not have an inspectable IP address", sandboxID)
	}
	address := net.JoinHostPort(ip, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &Dialer{DialContext: func(ctx context.Context) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp", address)
	}}, nil
}

// waitForSandboxAgent blocks until the sandbox-agent answers /healthz, and is
// on the critical path of every create: nothing the caller asked for exists
// until it returns.
//
// The container is resolved once, by ID, rather than looked up each pass.
// Finding a sandbox by label costs a ContainerList -- ~20ms against a local
// daemon, against ~0.7ms for inspecting a container already named -- and the
// previous shape paid it twice per pass, once in GetSandbox and again to
// resolve the sandbox all over again for its address. That was ~43ms of
// Docker traffic per pass on a loop whose whole job is to notice a state
// change quickly.
//
// The per-pass inspect stays. It is what detects a container that died on the
// way up, and at sub-millisecond cost there is nothing to gain by sampling the
// container's fate less often than its agent's health.
//
// This does not make a create much faster, and it was not expected to once the
// wait was measured: ~859ms of it is the sandbox genuinely booting -- ~433ms of
// PID 1 provisioning before systemd starts, ~372ms of systemd, then the agent
// binding its port. Polling overhead never had more than ~120ms to give back.
// Shortening this loop is not the lever; the boot is.
//
// The bound running out is errAgentNeverUp only if the last pass asked the
// agent while the daemon answered for the container. A daemon that stopped
// answering leaves the agent unasked, and its error is returned as it is, which
// PowerOutcome reads as stalled. An inspect or a health check that the end of
// the wait cut does not count as a pass, so the pass before it decides. A wait
// that its caller's context ended is not marked, and its outcome is unknown.
func (r *DockerSandboxRuntime) waitForSandboxAgent(callerCtx context.Context, sandboxID string) error {
	ctx, cancel := context.WithTimeout(callerCtx, r.agentReadyBound())
	defer cancel()
	containers, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: r.filters(sandboxID)})
	if err != nil {
		return err
	}
	if len(containers.Items) == 0 {
		return ErrNotFound
	}
	containerID := containers.Items[0].ID
	var lastErr error
	// seen is whether the last pass asked the agent while the daemon answered
	// for the container.
	seen := false
	started := time.Now()
	for {
		inspectCtx, cancelInspect := context.WithTimeout(ctx, r.agentInspectBound())
		inspect, err := r.client.ContainerInspect(inspectCtx, containerID, client.ContainerInspectOptions{})
		cancelInspect()
		if cerrdefs.IsNotFound(err) {
			// Removed under the boot: a delete, an archive or a rebuild. Its
			// agent is never coming, and the wait is long enough that
			// spinning on a container that is gone would hold the boot mark
			// for minutes.
			return ErrNotFound
		}
		if err != nil {
			// An inspect the end of the wait cut says nothing of the daemon,
			// so what the pass before it found stands.
			if ctx.Err() == nil {
				seen = false
			}
			if !seen {
				lastErr = err
			}
		} else {
			sb := r.sandboxFromInspect(ctx, inspect.Container)
			if err := sandboxAgentTerminalStateError(sb); err != nil {
				return err
			}
			// Dial what the same inspect that just reported the container's
			// state says, rather than asking the daemon a second time for an
			// address that cannot change while it runs. It is the dial
			// SandboxDialer hands everyone else.
			dial, dialErr := containerDialer(sandboxID, inspect.Container, SandboxAgentPort)
			if dialErr == nil {
				dial, dialErr = r.agentDialer(sandboxID, dial)
			}
			if dialErr != nil {
				seen, lastErr = true, dialErr
			} else if err := agentHealthForWait(ctx, dial); err == nil {
				return nil
			} else if ctx.Err() != nil {
				// The end of the wait cut the check, so the agent was not
				// heard, and the daemon may have gone while it ran: what the
				// pass before it found stands.
				if !seen {
					lastErr = outcomeUnknown(fmt.Errorf("the wait ended during a health check of the sandbox agent: %w", err))
				}
			} else {
				seen, lastErr = true, err
			}
		}
		interval := sandboxAgentPollInterval
		if time.Since(started) >= sandboxAgentFastPollWindow {
			interval = sandboxAgentSlowPollInterval
		}
		select {
		case <-ctx.Done():
			if callerCtx.Err() != nil {
				return fmt.Errorf("wait for sandbox-agent: %w", outcomeUnknown(lastErr))
			}
			if seen {
				return fmt.Errorf("wait for sandbox-agent: %w: %w", errAgentNeverUp, lastErr)
			}
			return fmt.Errorf("wait for sandbox-agent: %w", lastErr)
		case <-time.After(interval):
		}
	}
}

// agentInspectBound is this runtime's sandboxAgentInspectTimeout.
func (r *DockerSandboxRuntime) agentInspectBound() time.Duration {
	if r.agentInspectTimeout > 0 {
		return r.agentInspectTimeout
	}
	return sandboxAgentInspectTimeout
}

// sandboxAgentHealthTimeout bounds one health check of a boot's wait for its
// sandbox agent, on either runtime. An agent that accepts a connection and then
// goes silent, or a network that does, would otherwise hold the check to the
// end of the wait, and the box would not be read again. It is longer than the
// 56 s a starved agent was seen to take to answer (restateWaitingForAgent).
var sandboxAgentHealthTimeout = 90 * time.Second

// agentHealthForWait is one pass's health check in waitForSandboxAgent, under
// its own bound (sandboxAgentHealthTimeout).
func agentHealthForWait(ctx context.Context, dial *Dialer) error {
	ctx, cancel := context.WithTimeout(ctx, sandboxAgentHealthTimeout)
	defer cancel()
	_, err := sandboxAgentHealth(ctx, dial)
	return err
}

// sandboxAgentHealth asks the sandbox-agent's /healthz once, over dial, and
// is what it answers: an error unless it answers 2xx. A body that does not
// decode says no more than that it is healthy, as an agent too old to name
// its layer does (agentlayer.Health).
func sandboxAgentHealth(ctx context.Context, dial *Dialer) (agentlayer.Health, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, HTTPURL(SandboxAgentPort, "/healthz").String(), nil)
	if err != nil {
		return agentlayer.Health{}, err
	}
	resp, err := (&http.Client{Transport: dial.Transport()}).Do(req)
	if err != nil {
		return agentlayer.Health{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return agentlayer.Health{}, fmt.Errorf("sandbox-agent health returned %s", resp.Status)
	}
	var health agentlayer.Health
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&health); err != nil {
		health = agentlayer.Health{}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return health, nil
}

func sandboxAgentTerminalStateError(sb *Sandbox) error {
	if sb == nil {
		return nil
	}
	switch sb.Status {
	case StatusFailed, StatusStopped, StatusRemoved:
		message := fmt.Sprintf("sandbox %q reached terminal status %q before sandbox-agent became healthy", sb.SandboxID, sb.Status)
		if sb.Error != "" {
			message += ": " + sb.Error
		}
		return errors.New(message)
	default:
		return nil
	}
}

func (r *DockerSandboxRuntime) filters(sandboxID string) client.Filters {
	args := client.Filters{}
	args = args.Add("label", agentcontainers.LabelManaged+"=true")
	args = args.Add("label", agentcontainers.LabelProject+"="+r.projectID)
	args = args.Add("label", agentcontainers.LabelPool+"="+r.poolID)
	if strings.TrimSpace(sandboxID) != "" {
		args = args.Add("label", sandboxLabelSandbox+"="+sandboxID)
	}
	return args
}

// labels are a sandbox container's: snapshot is the key of the snapshot it is
// made from, empty for the sandbox base image, and startedReason why a box
// its own egress restricts started from the base.
func (r *DockerSandboxRuntime) labels(sandboxID, specFingerprint, projectLayer, snapshot, startedReason string) map[string]string {
	labels := map[string]string{
		agentcontainers.LabelManaged: "true",
		agentcontainers.LabelProject: r.projectID,
		agentcontainers.LabelPool:    r.poolID,
		sandboxLabelSandbox:          sandboxID,
		sandboxLabelStartedFrom:      startedFromLabel(snapshot),
	}
	if startedReason != "" {
		labels[sandboxLabelStartedReason] = boundText(startedReason, startedReasonLimit)
	}
	if specFingerprint != "" {
		labels[sandboxLabelSpec] = specFingerprint
	}
	if r.poolPublicKey() != "" {
		labels[sandboxLabelRuntimeConfig] = "true"
	}
	if projectLayer != "" {
		labels[sandboxLabelProjectLayer] = projectLayer
	}
	return labels
}

func (r *DockerSandboxRuntime) sandboxFromInspect(ctx context.Context, inspect container.InspectResponse) *Sandbox {
	createdAt, _ := time.Parse(time.RFC3339Nano, inspect.Created)
	sandboxID := inspect.Config.Labels[sandboxLabelSandbox]
	sb := &Sandbox{
		ID:        inspect.ID,
		SandboxID: sandboxID,
		Status:    StatusCreated,
		Image:     inspect.Config.Image,
		CreatedAt: createdAt,
		Metadata: map[string]string{
			"pool_id": r.poolID,
		},
		Env:         envMap(inspect.Config.Env),
		StartedFrom: startedFromLabels(inspect.Config.Labels),
	}
	if inspect.State != nil {
		if started, err := time.Parse(time.RFC3339Nano, inspect.State.StartedAt); err == nil && !started.IsZero() {
			sb.StartedAt = &started
		}
		if stopped, err := time.Parse(time.RFC3339Nano, inspect.State.FinishedAt); err == nil && !stopped.IsZero() {
			sb.StoppedAt = &stopped
		}
		sb.Error = inspect.State.Error
		switch {
		case inspect.State.Running && inspect.State.Paused:
			sb.Status = StatusSuspended
		case inspect.State.Running:
			sb.Status = StatusRunning
		case inspect.State.Dead || inspect.State.OOMKilled || inspect.State.Error != "":
			sb.Status = StatusFailed
		case inspect.State.Status == "created":
			sb.Status = StatusCreated
		default:
			sb.Status = StatusStopped
		}
		if sb.Status == StatusFailed || sb.Status == StatusStopped {
			sb.Error = dockerSandboxExitError(inspect, r.containerLogTail(ctx, inspect))
		}
	}
	return sb
}

func (r *DockerSandboxRuntime) containerLogTail(ctx context.Context, inspect container.InspectResponse) string {
	logs, err := r.client.ContainerLogs(ctx, inspect.ID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       "20",
	})
	if err != nil {
		return ""
	}
	defer logs.Close()

	var buf bytes.Buffer
	if inspect.Config != nil && inspect.Config.Tty {
		_, _ = io.Copy(&buf, io.LimitReader(logs, 64*1024))
	} else {
		_, _ = stdcopy.StdCopy(&buf, &buf, io.LimitReader(logs, 64*1024))
	}
	return compactLogTail(buf.String())
}

func dockerSandboxExitError(inspect container.InspectResponse, logTail string) string {
	if inspect.State == nil {
		return ""
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("container exited with status %q and exit code %d", inspect.State.Status, inspect.State.ExitCode))
	if inspect.State.OOMKilled {
		parts = append(parts, "oom killed")
	}
	if stateErr := strings.TrimSpace(inspect.State.Error); stateErr != "" {
		parts = append(parts, "state error: "+stateErr)
	}
	if logTail != "" {
		parts = append(parts, "last logs: "+logTail)
	}
	return strings.Join(parts, "; ")
}

func compactLogTail(logs string) string {
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return ""
	}
	text := strings.Join(out, " | ")
	if len(text) > 2048 {
		return text[:2048] + "..."
	}
	return text
}

// MemorySandboxRuntime is a lightweight runtime for tests and non-Docker embeds.
type MemorySandboxRuntime struct {
	stateOrder      stateOrder
	pendingSuspends map[string]suspendCompletion
	CompleteSuspend func(context.Context, string, string, int64) error
	AuthorizeStart  func(context.Context, string, int64) error
	harnessChanges  map[string]harnessChangeFence
	mu              sync.Mutex
	sandboxes       map[string]*Sandbox
	// diskUsage and diskUsageErr are what DiskUsage answers (SetDiskUsage).
	diskUsage    DiskUsage
	diskUsageErr error
	// archived stands in for the on-disk marker: an entry here has no sandbox
	// in the map (archiving drops the container) but is still held as data.
	archived map[string]struct{}
	// lastSends is each sandbox's latest send (RecordSend).
	lastSends  map[string]time.Time
	gitOrigins map[string]map[string]string
	// sourceCaches is each sandbox's cache-delivered sources, by slug, and
	// the cache each is in.
	sourceCaches map[string]map[string]string
	// gitCache is created on first use, under a temporary directory unless
	// SetGitCacheRoot named one.
	gitCache *gitcache.Store
	// trees stands in for the durable tree on disk: the tar bytes a sandbox was
	// imported with, handed back by an export.
	trees map[string][]byte
	// appliedRuntimeConfig is the revision the status poll last reported for
	// each sandbox (ConvergeRuntimeConfig).
	appliedRuntimeConfig map[string]int64
}

func NewMemorySandboxRuntime() *MemorySandboxRuntime {
	return &MemorySandboxRuntime{
		sandboxes:    map[string]*Sandbox{},
		archived:     map[string]struct{}{},
		gitOrigins:   map[string]map[string]string{},
		sourceCaches: map[string]map[string]string{},
		trees:        map[string][]byte{},
	}
}

func (r *MemorySandboxRuntime) ListSandboxes(context.Context) ([]*Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Sandbox, 0, len(r.sandboxes))
	for _, sb := range r.sandboxes {
		out = append(out, cloneSandbox(sb))
	}
	return out, nil
}

// RecordSend keeps the time in memory, which is this runtime's disk.
func (r *MemorySandboxRuntime) RecordSend(_ context.Context, sandboxID string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastSends == nil {
		r.lastSends = map[string]time.Time{}
	}
	r.lastSends[sandboxID] = at.UTC()
	return nil
}

// LastSend reads what RecordSend kept.
func (r *MemorySandboxRuntime) LastSend(_ context.Context, sandboxID string) (time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastSends[sandboxID], nil
}

// StoredSandboxIDs is the containers plus the archived entries, which is what
// this runtime has instead of a disk: an archived sandbox has no entry in the
// map and is still held as data.
func (r *MemorySandboxRuntime) StoredSandboxIDs(context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.sandboxes)+len(r.archived))
	for id := range r.sandboxes {
		ids = append(ids, id)
	}
	for id := range r.archived {
		if _, ok := r.sandboxes[id]; !ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// CancelOperations has nothing to cancel: this runtime accepts no operation to
// run past its request.
func (r *MemorySandboxRuntime) CancelOperations(context.Context) {}

func (r *MemorySandboxRuntime) CreateSandbox(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) (*Sandbox, error) {
	return withSourcePull(ctx, func(context.Context) (*Sandbox, error) { return r.createSandbox(req) })
}

// FenceDestinations does nothing: this runtime has no pool to fence.
func (r *MemorySandboxRuntime) FenceDestinations(context.Context, *workerapimodel.PoolSandboxCreateRequest) error {
	return nil
}

func (r *MemorySandboxRuntime) createSandbox(req *workerapimodel.PoolSandboxCreateRequest) (*Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req == nil {
		return nil, fmt.Errorf("sandbox create request is required")
	}
	f := r.harnessChanges[req.SandboxId]
	if f.ID != "" && f.ID != req.HarnessChangeId.Or("") {
		return nil, ErrHarnessChangeRefused
	}
	now := time.Now().UTC()
	sb := &Sandbox{ID: req.SandboxId, SandboxID: req.SandboxId, Status: StatusRunning, CreatedAt: now, StartedAt: &now, Env: copyMap(map[string]string(optSandboxConfigEnv(req.Config.Env)))}
	if req.HarnessChangeId.IsSet() {
		if r.harnessChanges == nil {
			r.harnessChanges = map[string]harnessChangeFence{}
		}
		r.harnessChanges[req.SandboxId] = harnessChangeFence{ID: req.HarnessChangeId.Value, Applied: true}
		sb.Status = StatusStopped
		if f.Applied {
			if old := r.sandboxes[req.SandboxId]; old != nil {
				sb.Status = old.Status
			}
		}
	}
	r.sandboxes[req.SandboxId] = sb
	// Creating against a retained tree is what unarchive is (ADR 0022 §6).
	delete(r.archived, req.SandboxId)
	return cloneSandbox(sb), nil
}

func (r *MemorySandboxRuntime) GetSandbox(_ context.Context, sandboxID string) (*Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sb := r.sandboxes[sandboxID]
	if sb == nil {
		return nil, ErrNotFound
	}
	return cloneSandbox(sb), nil
}

func (r *MemorySandboxRuntime) UpdateSandbox(_ context.Context, sandboxID string, req *workerapimodel.PoolSandboxUpdateRequest) (*Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sb := r.sandboxes[sandboxID]
	if sb == nil {
		return nil, ErrNotFound
	}
	if req != nil && req.ReserveHarnessChange.IsSet() {
		change := req.ReserveHarnessChange.Value
		f := r.harnessChanges[sandboxID]
		if f.ID != change {
			if (f.ID != "" && !f.Applied) || (sb.Status != StatusStopped && sb.Status != StatusCreated) {
				return nil, ErrHarnessChangeRefused
			}
			if r.harnessChanges == nil {
				r.harnessChanges = map[string]harnessChangeFence{}
			}
			r.harnessChanges[sandboxID] = harnessChangeFence{ID: change}
		}
	}
	return cloneSandbox(sb), nil
}

func (r *MemorySandboxRuntime) ArchiveSandbox(_ context.Context, sandboxID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.harnessChanges, sandboxID)
	delete(r.sandboxes, sandboxID)
	r.archived[sandboxID] = struct{}{}
	return nil
}

func (r *MemorySandboxRuntime) DeleteSandbox(_ context.Context, sandboxID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.harnessChanges, sandboxID)
	delete(r.sandboxes, sandboxID)
	delete(r.archived, sandboxID)
	delete(r.trees, sandboxID)
	return nil
}

// ExportTree hands back whatever tree this sandbox was imported with, and an
// empty archive for one that was created here: there is no disk to walk, so
// what an export means for this runtime is exactly what an import put in.
func (r *MemorySandboxRuntime) ExportTree(_ context.Context, sandboxID string, _ assetcache.Delivery) (io.ReadCloser, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sb, ok := r.sandboxes[sandboxID]; ok && sb.Status == StatusRunning {
		return nil, ErrSandboxRunning
	}
	tree, ok := r.trees[sandboxID]
	if !ok {
		if _, known := r.sandboxes[sandboxID]; !known {
			if _, archived := r.archived[sandboxID]; !archived {
				return nil, ErrNotFound
			}
		}
		tree = emptyTarArchive()
	}
	return io.NopCloser(bytes.NewReader(tree)), nil
}

func (r *MemorySandboxRuntime) ImportTree(_ context.Context, sandboxID string, tree io.Reader) error {
	data, err := io.ReadAll(tree)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.trees[sandboxID]; ok {
		return ErrTreeExists
	}
	if _, ok := r.sandboxes[sandboxID]; ok {
		return ErrTreeExists
	}
	r.trees[sandboxID] = data
	return nil
}

// emptyTarArchive is a tree archive with no files: nothing but the SHA256SUMS
// every reader of a tree requires.
func emptyTarArchive() []byte {
	var buf bytes.Buffer
	_ = tarsums.NewWriter(&buf).Close()
	return buf.Bytes()
}

func (r *MemorySandboxRuntime) SyncKnownPools(context.Context, []string, time.Time) error {
	return nil
}

// ClearCache stops every running sandbox. There is no cache on disk to empty.
func (r *MemorySandboxRuntime) ClearCache(context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var stopped []string
	now := time.Now().UTC()
	for sandboxID, sb := range r.sandboxes {
		if sb.Status != StatusRunning && sb.Status != StatusSuspended {
			continue
		}
		sb.Status = StatusStopped
		sb.StoppedAt = &now
		stopped = append(stopped, sandboxID)
	}
	sort.Strings(stopped)
	return stopped, nil
}

func (r *MemorySandboxRuntime) StartSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pending := r.pendingSuspends[sandboxID]; pending.RequestID != "" && req != nil && req.StartEpoch.IsSet() {
		if r.CompleteSuspend == nil {
			return ErrStartNotAuthorized
		}
		if err := r.CompleteSuspend(ctx, sandboxID, pending.RequestID, pending.Epoch); err != nil {
			return fmt.Errorf("%w: %w", ErrStartNotAuthorized, err)
		}
		delete(r.pendingSuspends, sandboxID)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if req != nil && req.StartEpoch.IsSet() {
		if r.AuthorizeStart == nil {
			return ErrStartNotAuthorized
		}
		if err := r.AuthorizeStart(ctx, sandboxID, req.StartEpoch.Value); err != nil {
			return fmt.Errorf("%w: %w", ErrStartNotAuthorized, err)
		}
	}

	if f := r.harnessChanges[sandboxID]; f.ID != "" && !f.Applied {
		return ErrHarnessChangeRefused
	}
	sb := r.sandboxes[sandboxID]
	if sb == nil {
		if _, archived := r.archived[sandboxID]; archived {
			return ErrArchived
		}
		return ErrNotFound
	}
	if sb.Status == StatusRunning {
		return nil
	}
	now := time.Now().UTC()
	sb.Status = StatusRunning
	sb.StartedAt = &now
	return nil
}

func (r *MemorySandboxRuntime) StopSandbox(_ context.Context, sandboxID string, _ *workerapimodel.PoolSandboxOperationRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	sb := r.sandboxes[sandboxID]
	if sb == nil {
		return ErrNotFound
	}
	now := time.Now().UTC()
	sb.Status = StatusStopped
	sb.StoppedAt = &now
	return nil
}

// SuspendSandbox marks a running memory sandbox suspended; a start runs it
// again.
func (r *MemorySandboxRuntime) SuspendSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	sb := r.sandboxes[sandboxID]
	if sb == nil {
		return ErrNotFound
	}
	if sb.Status != StatusRunning && sb.Status != StatusSuspended {
		return ErrNotRunning
	}
	if req != nil && req.SuspendId.IsSet() {
		if r.CompleteSuspend == nil {
			return fmt.Errorf("successful suspend completion is unavailable")
		}
		if r.pendingSuspends == nil {
			r.pendingSuspends = map[string]suspendCompletion{}
		}
		r.pendingSuspends[sandboxID] = suspendCompletion{RequestID: req.SuspendId.Value, Epoch: req.SuspendEpoch.Value, Frozen: true}
	}
	sb.Status = StatusSuspended
	if pending := r.pendingSuspends[sandboxID]; pending.RequestID != "" {
		if err := r.CompleteSuspend(ctx, sandboxID, pending.RequestID, pending.Epoch); err != nil {
			return err
		}
		delete(r.pendingSuspends, sandboxID)
	}
	return nil
}

// PowerDownSandbox powers down a running memory sandbox: there is no agent to
// confirm with, so it confirms itself, and has no wake. A sleep or blocked suspends it,
// as the Docker runtime's does; an idle stops it.
func (r *MemorySandboxRuntime) PowerDownSandbox(ctx context.Context, sandboxID string, reason PowerDownReason) (Wake, error) {
	r.mu.Lock()
	sb := r.sandboxes[sandboxID]
	running := sb != nil && sb.Status == StatusRunning
	r.mu.Unlock()
	if sb == nil {
		return Wake{}, ErrNotFound
	}
	if !running {
		return Wake{}, ErrPowerDownRefused
	}
	if reason.Freezes() {
		return Wake{}, r.SuspendSandbox(ctx, sandboxID, nil)
	}
	return Wake{}, r.StopSandbox(ctx, sandboxID, nil)
}

func (r *MemorySandboxRuntime) RestartSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error {
	if err := r.StopSandbox(ctx, sandboxID, req); err != nil {
		return err
	}
	return r.StartSandbox(ctx, sandboxID, req)
}

func (r *MemorySandboxRuntime) EnsureSandboxRunning(ctx context.Context, sandboxID string) error {
	return r.StartSandbox(ctx, sandboxID, nil)
}

// SandboxBooting is always false: a memory sandbox is running the moment it is
// started.
func (r *MemorySandboxRuntime) SandboxBooting(string) bool {
	return false
}

// AwaitBackground has nothing to wait for: a memory sandbox never boots.
func (r *MemorySandboxRuntime) AwaitBackground(context.Context) error { return nil }

// AwaitSandboxBoot has nothing to wait for: a memory sandbox never boots.
func (r *MemorySandboxRuntime) AwaitSandboxBoot(context.Context, string) error {
	return nil
}

func (r *MemorySandboxRuntime) GitOriginPath(ctx context.Context, sandboxID, slug string) (GitRepositoryLocation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sandboxes[sandboxID] == nil {
		return GitRepositoryLocation{}, ErrNotFound
	}
	if key := r.sourceCaches[sandboxID][slug]; key != "" {
		path, release, err := r.gitCacheLocked().Use(ctx, key)
		if err != nil {
			return GitRepositoryLocation{}, err
		}
		return GitRepositoryLocation{Path: path, UID: -1, GID: -1, Namespace: gitcache.Namespace(sandboxID, slug), FetchOnly: true, Release: release}, nil
	}
	origins := r.gitOrigins[sandboxID]
	if origins == nil || origins[slug] == "" {
		return GitRepositoryLocation{}, fmt.Errorf("%w: %s", ErrRepositoryNotFound, slug)
	}
	return GitRepositoryLocation{Path: origins[slug], UID: -1, GID: -1}, nil
}

// ConvergeRuntimeConfig records what the poll reported: a memory sandbox has no
// agent to deliver to.
func (r *MemorySandboxRuntime) ConvergeRuntimeConfig(_ context.Context, sandboxID string, applied int64, _ Advertised) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.appliedRuntimeConfig == nil {
		r.appliedRuntimeConfig = map[string]int64{}
	}
	r.appliedRuntimeConfig[sandboxID] = applied
	return nil
}

// AppliedRuntimeConfig is the revision the status poll last reported for a
// sandbox, and false when it has reported none.
func (r *MemorySandboxRuntime) AppliedRuntimeConfig(sandboxID string) (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	applied, ok := r.appliedRuntimeConfig[sandboxID]
	return applied, ok
}

// ObserveAgentReachability has no effect in the in-memory runtime.
func (r *MemorySandboxRuntime) ObserveAgentReachability(string, time.Time, AgentObservation) {}

// SandboxDialer reaches nothing: a memory sandbox has nothing in it to dial.
func (r *MemorySandboxRuntime) SandboxDialer(context.Context, string, int) (*Dialer, error) {
	return nil, ErrNotFound
}

// WatchSandboxStates publishes a complete sync on start and on the interval.
// There is no event stream behind this runtime to take deltas from, and the
// sync alone is what makes the channel correct.
func (r *MemorySandboxRuntime) WatchSandboxStates(ctx context.Context, logger *slog.Logger, publish func(context.Context, SandboxStateBatch) error) {
	if logger == nil {
		logger = slog.Default()
	}
	if publish == nil {
		return
	}
	sync := time.NewTicker(sandboxStateSyncInterval)
	defer sync.Stop()
	for {
		r.mu.Lock()
		states := make([]SandboxStateObservation, 0, len(r.sandboxes))
		for sandboxID, sb := range r.sandboxes {
			states = append(states, SandboxStateObservation{SandboxID: sandboxID, State: stateFromStatus(sb.Status)})
		}
		r.mu.Unlock()
		batch := SandboxStateBatch{Sequence: r.stateOrder.next(), Complete: true, ReportedAt: time.Now().UTC(), States: states}
		if err := publish(ctx, batch); err != nil && ctx.Err() == nil {
			logger.Warn("publish sandbox state sync", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-sync.C:
		}
	}
}

// WatchSandboxProgress holds nothing: no work done here takes long enough to
// report.
func (r *MemorySandboxRuntime) WatchSandboxProgress(ctx context.Context, _ func(context.Context, SandboxProgressObservation) error) {
	<-ctx.Done()
}

// WatchSandboxVolumes reaps nothing. The archived and imported trees this
// runtime holds stay until DeleteSandbox, whether the control plane holds them
// or not.
func (r *MemorySandboxRuntime) WatchSandboxVolumes(ctx context.Context, _ *slog.Logger, _ HeldSandboxes) {
	<-ctx.Done()
}

// WatchProxyMaterial reclaims nothing: this runtime stages no proxy material.
func (r *MemorySandboxRuntime) WatchProxyMaterial(ctx context.Context, _ *slog.Logger) {
	<-ctx.Done()
}

func (r *MemorySandboxRuntime) SetGitOriginPath(sandboxID, slug, path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gitOrigins[sandboxID] == nil {
		r.gitOrigins[sandboxID] = map[string]string{}
	}
	r.gitOrigins[sandboxID][slug] = path
}

// SetGitCacheRoot roots this runtime's Git cache at root, for a test that
// wants it somewhere it will clean up. It is called before anything uses the
// cache.
func (r *MemorySandboxRuntime) SetGitCacheRoot(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gitCache = gitcache.New(root)
}

// SetSourceCache makes slug a cache-delivered source of sandboxID, whose
// origin is its namespace of the cache named by key.
func (r *MemorySandboxRuntime) SetSourceCache(sandboxID, slug, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sourceCaches[sandboxID] == nil {
		r.sourceCaches[sandboxID] = map[string]string{}
	}
	r.sourceCaches[sandboxID][slug] = key
}

// BindSourcePull finds no git route binding: a memory runtime has no proxy.
func (r *MemorySandboxRuntime) BindSourcePull(context.Context, string, *url.URL) (SourcePullBinding, error) {
	return SourcePullBinding{}, nil
}

// GitCache is this runtime's Git cache, under a temporary directory unless
// SetGitCacheRoot named one.
func (r *MemorySandboxRuntime) GitCache() *gitcache.Store {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gitCacheLocked()
}

// gitCacheLocked is GitCache for a caller holding r.mu.
func (r *MemorySandboxRuntime) gitCacheLocked() *gitcache.Store {
	if r.gitCache == nil {
		root, err := os.MkdirTemp("", "discobox-git-cache-")
		if err != nil {
			root = filepath.Join(os.TempDir(), "discobox-git-cache")
		}
		r.gitCache = gitcache.New(root)
	}
	return r.gitCache
}
func sandboxContainerName(poolID, sandboxID string) string {
	name := "discobox-sandbox-" + poolID + "-" + sandboxID
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-' {
			return r
		}
		return '-'
	}, name)
	return strings.Trim(name, "-_.")
}

// poolCacheRoot is the shared cache directory for every sandbox this pool runs
// in this project (ADRs 0007 and 0013). Its independent top-level root lets a
// provider mount disposable storage at /var/lib/discobox/cache without moving
// durable sandbox state.
func (r *sandboxCore) poolCacheRoot() string {
	return r.root.PoolCache(r.projectID, r.poolID)
}

// sandboxesRoot is the parent of every sandbox's per-sandbox volume tree for
// this pool. The volume reaper scans only under here, which is why it can never
// touch another pool's data.
func (r *sandboxCore) sandboxesRoot() string {
	return r.root.PoolSandboxes(r.projectID, r.poolID)
}

// poolsRoot is the parent of every pool's data subtree for this project on the
// shared host. The pool-sync reaper enumerates it to find orphaned pools.
func (r *DockerSandboxRuntime) poolsRoot() string {
	return r.root.ProjectPools(r.projectID)
}

func (r *DockerSandboxRuntime) cachePoolsRoot() string {
	return r.root.ProjectCachePools(r.projectID)
}

// projectFilters matches every managed sandbox container for this project
// across all pools (unlike filters, which is scoped to this agent's own pool).
func (r *DockerSandboxRuntime) projectFilters() client.Filters {
	args := client.Filters{}
	args = args.Add("label", agentcontainers.LabelManaged+"=true")
	args = args.Add("label", agentcontainers.LabelProject+"="+r.projectID)
	return args
}

func (r *sandboxCore) sandboxDataRootPath(sandboxID string) string {
	return r.root.SandboxData(r.projectID, r.poolID, sandboxID)
}

func (r *sandboxCore) sourceDataPath(sourceKey string) string {
	return r.root.SourceData(r.projectID, r.poolID, sourceKey)
}

func (r *sandboxCore) sandboxSourceDataPath(sandboxID, slug string) string {
	return r.root.SandboxSourceData(r.projectID, r.poolID, sandboxID, slug)
}

func (r *sandboxCore) sandboxConfigRoot(sandboxID string) string {
	return r.root.SandboxConfig(r.projectID, r.poolID, sandboxID)
}

func (r *sandboxCore) sandboxSecretsRoot(sandboxID string) string {
	return r.root.SandboxSecrets(r.projectID, r.poolID, sandboxID)
}

func (r *sandboxCore) sandboxSourcesRoot(sandboxID string) string {
	return r.root.SandboxSources(r.projectID, r.poolID, sandboxID)
}

func (r *sandboxCore) sandboxSourcePath(sandboxID, slug string) string {
	return filepath.Join(r.sandboxSourcesRoot(sandboxID), slug)
}

// sandboxOriginPath is the bare repository a push-delivered source is pushed
// into and served out of, over the git-origins route the sandbox fetches from
// (ADR 0058 §1, ADR 0126 §4).
func (r *sandboxCore) sandboxOriginPath(sandboxID, slug string) string {
	return filepath.Join(r.root.SandboxOrigins(r.projectID, r.poolID, sandboxID), slug+".git")
}

func containerIPAddress(inspect container.InspectResponse) string {
	if inspect.NetworkSettings == nil {
		return ""
	}
	names := make([]string, 0, len(inspect.NetworkSettings.Networks))
	for name := range inspect.NetworkSettings.Networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if endpoint := inspect.NetworkSettings.Networks[name]; endpoint != nil && endpoint.IPAddress.IsValid() {
			return endpoint.IPAddress.String()
		}
	}
	return ""
}

func optString(opt workerclient.OptString) string {
	v, _ := opt.Get()
	return v
}

// unsetID marks an id the request did not give. It is the POSIX chown sentinel
// for "leave this field unchanged", so an unknown id is passed through rather
// than guessed at.
const unsetID = -1

// chownID renders an id for chown(2), whose own vocabulary for "leave this
// field unchanged" is -1. That is the only place -1 survives: as a value the
// syscall defines, at the moment of the call. Everywhere else absent is nil
// (ADR 0033 §3), because a sentinel is only ever as good as every conversion
// between it and the real thing -- and the conversion that turned unset into 0
// is what chowned sandbox source trees to root.
func chownID(v *int64) int {
	if v == nil {
		return -1
	}
	return int(*v)
}

// sandboxSkills is the request's skills in the bootstrap's shape. The pool
// checks nothing about them: the control plane refused what it would not
// carry, and the sandbox refuses what it will not write.
func sandboxSkills(in workerclient.SandboxConfigSkills) sandboxconfig.Skills {
	if len(in) == 0 {
		return nil
	}
	out := make(sandboxconfig.Skills, len(in))
	for name, skill := range in {
		var files []sandboxconfig.SkillFile
		for _, file := range skill.Files {
			files = append(files, sandboxconfig.SkillFile{
				Path:       file.Path,
				Content:    file.Content,
				Executable: file.Executable.Or(false),
			})
		}
		out[name] = sandboxconfig.Skill{Skill: skill.Skill, Files: files}
	}
	return out
}

// resolveSandboxUser reads the request's user without completing it.
//
// The pool agent cannot complete one: the account and the group live in the
// image, and boot may still have to create them (ADR 0025 §4). It calls
// sandboxuser.Merge, which performs no lookups, so this is enforced by the API
// it is given rather than by remembering a rule -- and it holds one layer up
// too, since this module cannot import the resolver at all.
//
// Nothing is invented. A missing gid does not become the uid, a bare name does
// not become uid 1000, an absent user does not become root, and a name does not
// become /home/<name>: that last one was written here under a comment claiming
// nothing was invented, and it is a guess about the image's own passwd file
// made from outside the image. What the request did not say stays unset, and
// the sandbox answers for it later.
func resolveSandboxUser(paths sandboxpath.Paths, req *workerapimodel.PoolSandboxCreateRequest) sandboxuser.User {
	requested := requestedSandboxUser(req)
	if requested == nil {
		return sandboxuser.User{}
	}
	requested.HomeDirectory = paths.Rooted(requested.HomeDirectory)
	return sandboxuser.Merge(sandboxuser.Layers{Request: requested})
}

// requestedSandboxUser is the request's user as the one layer the pool agent
// knows, its home directory as the request spelled it, or nil when the request
// names no user. validateCreateRequest checks it, and resolveSandboxUser roots
// its home directory and merges it.
func requestedSandboxUser(req *workerapimodel.PoolSandboxCreateRequest) *sandboxuser.User {
	if req == nil {
		return nil
	}
	user, ok := req.Config.User.Get()
	if !ok {
		return nil
	}
	requested := &sandboxuser.User{
		Name:             strings.TrimSpace(optString(user.Name)),
		GroupName:        strings.TrimSpace(optString(user.GroupName)),
		HomeDirectory:    optString(user.HomeDirectory),
		AdditionalGroups: append([]string(nil), user.AdditionalGroups...),
	}
	if uid, ok := user.UID.Get(); ok {
		requested.UID = sandboxuser.ID(uid)
	}
	if gid, ok := user.Gid.Get(); ok {
		requested.GID = sandboxuser.ID(gid)
	}
	return requested
}

// normalizeSandboxConfig applies provider-owned path defaults before the
// configuration is used for either bind mounts or the public sandbox manifest.
// This keeps manifest consumers on the documented SandboxConfig contract while
// ensuring they observe the paths the runtime actually mounted.
func normalizeSandboxConfig(paths sandboxpath.Paths, config *workerapimodel.SandboxConfig) {
	if config == nil {
		return
	}
	source, ok := config.Source.Get()
	if !ok {
		return
	}
	destination, _ := source.Destination.Get()
	directory := paths.Rooted(optString(destination.Directory))
	if directory == "" {
		directory = paths.WorkingRoot()
	}
	destination.Directory = workerclient.NewOptString(directory)
	source.Destination = workerclient.NewOptGitSourceDestination(destination)
	config.Source = workerclient.NewOptGitSource(source)
}

type sandboxSource struct {
	slug   string
	target string
	git    workerapimodel.GitSource
	// keySlug is the slug this source would have had from its seed alone. A
	// sandbox created before the control plane sent the slug at all was
	// materialized under this name, and adoptSourcePaths renames those
	// directories to the real slug rather than leaving the work behind them
	// unreachable. Empty when it is the slug already.
	keySlug string
	// key is the source's SourceCodeReferences key, which a skills source
	// directory names it by; empty for the primary source.
	key string
}

// sourceStartDirectory is the directory beneath the primary source's target
// that its create asked the harness to start in, or empty for the target
// itself. Only a clean absolute path strictly inside the target counts: the
// request is the control plane's, and a start directory elsewhere names no
// place in this source.
func sourceStartDirectory(paths sandboxpath.Paths, source sandboxSource) string {
	if source.key != "" {
		return ""
	}
	destination, ok := source.git.Destination.Get()
	if !ok {
		return ""
	}
	directory := strings.TrimSpace(optString(destination.WorkingDirectory))
	if directory == "" || !paths.IsAbs(directory) {
		return ""
	}
	if directory = paths.Clean(directory); directory == source.target {
		return ""
	}
	for parent := paths.Dir(directory); ; parent = paths.Dir(parent) {
		if parent == source.target {
			return directory
		}
		if parent == paths.Dir(parent) {
			return ""
		}
	}
}

func sandboxSources(paths sandboxpath.Paths, req *workerapimodel.PoolSandboxCreateRequest) []sandboxSource {
	if req == nil {
		return nil
	}
	var out []sandboxSource
	used := map[string]struct{}{}
	if source, ok := req.Config.Source.Get(); ok {
		out = append(out, sandboxSourceFor(paths, sandboxconfig.PrimarySourceSlug, source, paths.WorkingRoot(), used))
	}
	if refs, ok := req.Config.SourceCodeReferences.Get(); ok {
		keys := make([]string, 0, len(refs))
		for key := range refs {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			source := refs[key]
			defaultTarget := sourceDirectory(paths, key)
			if defaultTarget == "" {
				defaultTarget = paths.Join(paths.WorkingRoot(), defaultSourceSlug(source, key))
			}
			resolved := sandboxSourceFor(paths, key, source, defaultTarget, used)
			resolved.key = key
			out = append(out, resolved)
		}
	}
	return out
}

// sourceDirectory is the target a directory a create names places a source
// at: a home-relative one as written, for the sandbox to expand against its
// user's home, which the pool does not know (ADR 26-11-01-692 §2); any other
// rooted as it always has been.
func sourceDirectory(paths sandboxpath.Paths, directory string) string {
	if _, ok := sandboxpath.HomeRelative(directory); ok {
		return directory
	}
	return paths.Rooted(directory)
}

func sandboxSourceFor(paths sandboxpath.Paths, seed string, source workerapimodel.GitSource, defaultTarget string, used map[string]struct{}) sandboxSource {
	slug := sourceSlug(source, seed, used)
	target := defaultTarget
	if destination, ok := source.Destination.Get(); ok {
		if directory := sourceDirectory(paths, optString(destination.Directory)); directory != "" {
			target = directory
		}
	}
	if target == "" {
		target = paths.Join(paths.WorkingRoot(), slug)
	}
	keySlug := slugifySource(seed)
	if keySlug == slug {
		keySlug = ""
	}
	return sandboxSource{slug: slug, target: target, git: source, keySlug: keySlug}
}

func sourceSlug(source workerapimodel.GitSource, seed string, used map[string]struct{}) string {
	base := defaultSourceSlug(source, seed)
	slug := base
	for i := 2; ; i++ {
		if _, ok := used[slug]; !ok {
			used[slug] = struct{}{}
			return slug
		}
		slug = fmt.Sprintf("%s-%d", strings.TrimRight(base[:min(len(base), 61)], "-"), i)
	}
}

func defaultSourceSlug(source workerapimodel.GitSource, seed string) string {
	base := slugifySource(optString(source.Slug))
	if base == "" {
		base = slugifySource(seed)
	}
	if base == "" {
		base = "source"
	}
	return base
}

func slugifySource(value string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case b.Len() > 0 && !lastDash:
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 63 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

// daemonPath converts a path under the runtime's root into the path this pool's
// Docker daemon sees. Every mount source handed to the daemon goes through it;
// nothing else needs to, because everything else is read and written here.
func (r *DockerSandboxRuntime) daemonPath(path string) string {
	return r.root.HostMapping(r.hostStateRoot).HostPath(path)
}

// ensureOriginHead points a pushed origin repository's HEAD at a branch that
// exists in it. HEAD is what a clone resolves origin/HEAD from, and origin/HEAD
// is the upstream ref a source checked out at a bare commit or tag tracks
// (sourceUpstreamRef), so a HEAD left pointing at `git init`'s
// init.defaultBranch — a branch the client may never push — costs that source its
// diff base and makes the clone warn.
//
// A source that names its branch has HEAD pointed at it when its origin is
// made (initGitOrigin), so the sandbox, which clones as soon as the push lands,
// clones a HEAD that already resolves; this asserts it again for an origin made
// before that. The branch a source that names none lands on is the client's
// choice, which is only known once the push has landed: that HEAD is pointed at
// the first branch that arrived, by the create that resumes the source and by
// the status poll's settle, whichever comes first (headOriginAtWhatArrived).
func ensureOriginHead(ctx context.Context, originPath string, source workerapimodel.GitSource, uid, gid int) error {
	if branch := gitSourceInitialBranch(source); branch != "" {
		return runGit(ctx, originPath, uid, gid, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	}
	return headOriginAtWhatArrived(ctx, originPath, uid, gid)
}

// headOriginAtWhatArrived points a bare origin's HEAD at the first branch the
// client pushed, unless it already resolves.
func headOriginAtWhatArrived(ctx context.Context, originPath string, uid, gid int) error {
	if gitHasCommits(ctx, originPath, uid, gid) {
		return nil
	}
	ref := firstGitBranch(ctx, originPath, uid, gid)
	if ref == "" {
		return nil
	}
	return runGit(ctx, originPath, uid, gid, "symbolic-ref", "HEAD", ref)
}

// gitOriginHasRefs reports whether the client has pushed anything into a bare
// origin repository yet.
//
// HEAD is no help here, which is why this is not gitHasCommits: a bare
// repository's HEAD points at init.defaultBranch until something sets it, and
// that is a branch the client may never push — so HEAD stays unresolvable no
// matter how much has arrived.
func gitOriginHasRefs(ctx context.Context, repo string, uid, gid int) bool {
	return firstGitBranch(ctx, repo, uid, gid) != ""
}

func firstGitBranch(ctx context.Context, repo string, uid, gid int) string {
	out, err := runGitOutput(ctx, repo, uid, gid, nil, "for-each-ref", "--count=1", "--format=%(refname)", "refs/heads")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// gitSourceIsRemoteURL reports whether a source names a remote and no
// directory on any client's machine. The control plane forwards a
// cache-delivered source's directory whenever it has one, and a remote-URL
// one's URL only as its upstreamUrl, so in the cache a source with no
// directory is a remote URL; a source the sandbox clones itself is one when it
// names a URL to clone.
func gitSourceIsRemoteURL(source workerapimodel.GitSource) bool {
	if strings.TrimSpace(optString(source.LocalDirectory)) != "" {
		return false
	}
	if gitSourceCacheKey(source) != "" {
		return true
	}
	_, ok := source.URL.Get()
	return ok
}

// gitSourceClientDelivers reports whether a client delivers this source,
// rather than the sandbox fetching it from its remote: into this pool's cache
// (ADR 26-10-10-545), or into the bare repository an earlier pool made for
// the sandbox (ADR 0058).
//
// Delivery is read from the source, never inferred from a missing URL: a source
// with nothing to clone from is a malformed request, and treating it as "wait
// for a delivery" would turn that mistake into a sandbox that silently starts
// with an empty workspace.
func gitSourceClientDelivers(source workerapimodel.GitSource) bool {
	delivery, ok := source.Delivery.Get()
	return ok && (delivery == workerclient.GitSourceDeliveryPush || delivery == workerclient.GitSourceDeliveryCache)
}

// gitSourceHasOwnOrigin reports whether a source's origin is a bare
// repository made for its sandbox alone, as it was before a pool cached Git:
// a push-delivered source's (ADR 0058 §1), and a clone-delivered local
// source's. The second was served live from the developer's Git directory
// (ADR 0126 §4), which no pool does now; its sandbox gets a repository that is
// empty until a client next pushes, and its checkout is untouched (ADR
// 26-10-10-545 §8).
func gitSourceHasOwnOrigin(source workerapimodel.GitSource) bool {
	switch source.Delivery.Or(workerclient.GitSourceDeliveryClone) {
	case workerclient.GitSourceDeliveryPush:
		return true
	case workerclient.GitSourceDeliveryClone:
		return strings.TrimSpace(optString(source.LocalDirectory)) != ""
	default:
		return false
	}
}

// poolRemoteName is the remote a cache-delivered source's checkout knows this
// pool by. Its origin is the source's own remote (ADR 26-10-10-545 §6).
const poolRemoteName = "discobox"

// sandboxSkillsSources resolves each skills source directory to the checkout
// it is in, keeping their order: the sandbox links them in it, so a later one
// wins on a skill's name (ADR 26-10-14-294 §§3–4). validateCreateRequest has
// refused one that names no source.
func sandboxSkillsSources(sources []sandboxSource, in []workerapimodel.SandboxSkillsSource) []sandboxconfig.SkillsSource {
	if len(in) == 0 {
		return nil
	}
	targets := make(map[string]string, len(sources))
	for _, source := range sources {
		if source.key != "" {
			targets[source.key] = source.target
		}
	}
	out := make([]sandboxconfig.SkillsSource, 0, len(in))
	for _, skills := range in {
		if target, ok := targets[skills.Source]; ok {
			out = append(out, sandboxconfig.SkillsSource{Target: target, Directory: skills.Directory})
		}
	}
	return out
}

// sourcePoolRemote is the name of the remote the sandbox's checkout of a
// source reaches this pool through: poolRemoteName for a cache-delivered
// source, and empty — origin, as it always was — for one delivered before.
func sourcePoolRemote(source workerapimodel.GitSource) string {
	if gitSourceCacheKey(source) == "" {
		return ""
	}
	return poolRemoteName
}

// initGitOrigin creates the bare repository a client pushes a push-delivered
// source into, and which the sandbox sees as its origin (ADR 0058 §1). It is
// created at provisioning time, before the source exists, and survives every
// later create: a re-push lands in the same repository the sandbox is already
// fetching from.
//
// It is owned by the sandbox user, the identity the git-origins route serves it
// as: git http-backend runs as the repository's owner, for the client's push
// and the sandbox's fetch alike, so git's dubious-ownership check never trips.
//
// A branch the source names is HEAD from the start, so a clone made the moment
// the client's push lands resolves origin/HEAD (ensureOriginHead).
func (r *sandboxCore) initGitOrigin(ctx context.Context, repoPath, branch string, user sandboxuser.User) error {
	if _, err := os.Stat(filepath.Join(repoPath, "HEAD")); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(repoPath, 0o755); err != nil {
		return err
	}
	if err := runGit(ctx, "", -1, -1, "init", "--bare", repoPath); err != nil {
		return fmt.Errorf("initialize source origin repository: %w", err)
	}
	// Deletes are refused: nothing legitimate deletes a ref here, and it is the
	// one update whose effect the sandbox cannot see coming. Non-fast-forward is
	// allowed deliberately rather than by default — a client's branch moves by
	// rebase and amend, and refusing that would leave the sandbox with an origin
	// it could never catch up to (ADR 0058 §§1, 6).
	if err := runGit(ctx, repoPath, -1, -1, "config", "receive.denyDeletes", "true"); err != nil {
		return err
	}
	if err := runGit(ctx, repoPath, -1, -1, "config", "receive.denyNonFastForwards", "false"); err != nil {
		return err
	}
	if branch != "" {
		if err := runGit(ctx, repoPath, -1, -1, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
			return err
		}
	}
	return prepareOwnedTree(ctx, repoPath, chownID(user.UID), chownID(user.GID))
}

// gitHasCommits reports whether repo has a resolvable HEAD. A repository that
// was initialized for a push has none until the client delivers one.
func gitHasCommits(ctx context.Context, repo string, uid, gid int) bool {
	return runGit(ctx, repo, uid, gid, "rev-parse", "--verify", "--quiet", "HEAD") == nil
}

// sourceBaseCommit is the commit the create request pinned the source to,
// which the sandbox-agent's diff stat is measured against. Empty when the
// request recorded none.
func sourceBaseCommit(source workerapimodel.GitSource) string {
	checkout, ok := source.Checkout.Get()
	if !ok {
		return ""
	}
	return strings.TrimSpace(optString(checkout.Commit))
}

// sourceRefName and sourceRefType are the branch or tag the create request
// checked the source out at, empty when it named none.
func sourceRefName(source workerapimodel.GitSource) string {
	checkout, ok := source.Checkout.Get()
	if !ok {
		return ""
	}
	return strings.TrimSpace(optString(checkout.RefName))
}

func sourceRefType(source workerapimodel.GitSource) string {
	checkout, ok := source.Checkout.Get()
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(optString(checkout.RefType)))
}

// sourceWorkspace is a dirty workspace's snapshot, nil for a clean one. A
// dirty workspace missing either half is passed on as it is, for the clone
// to refuse, as restoreGitWorkspace does here.
func sourceWorkspace(source workerapimodel.GitSource) *sandboxconfig.SourceWorkspace {
	workspace, ok := source.Workspace.Get()
	if !ok || workspace.Mode.Or(workerclient.GitSourceWorkspaceModeClean) != workerclient.GitSourceWorkspaceModeDirty {
		return nil
	}
	return &sandboxconfig.SourceWorkspace{
		BaseCommit:  strings.TrimSpace(optString(workspace.BaseCommit)),
		SnapshotRef: strings.TrimSpace(optString(workspace.SnapshotRef)),
	}
}

// sourceUpstreamRef is the remote-tracking ref a sandbox's reported changes
// are measured against once it has fetched: the pool's copy of the branch the
// source was cloned at, which a client's push moves. Only a clone at a branch
// names one; anything else falls back to the pool remote's default branch,
// which the sandbox-agent verifies in the repository before using.
//
// For a cache-delivered source the pool is the discobox remote, not origin:
// origin is the source's real remote there, and a sandbox follows its client
// through what the client pushes (ADR 26-10-10-545 §6).
func sourceUpstreamRef(source workerapimodel.GitSource) string {
	remote := sourcePoolRemote(source)
	if remote == "" {
		remote = "origin"
	}
	checkout, ok := source.Checkout.Get()
	if !ok {
		return "refs/remotes/" + remote + "/HEAD"
	}
	refName := strings.TrimSpace(optString(checkout.RefName))
	if refName == "" || strings.TrimSpace(optString(checkout.RefType)) != "branch" {
		return "refs/remotes/" + remote + "/HEAD"
	}
	return "refs/remotes/" + remote + "/" + refName
}

// gitSourceInitialBranch returns the branch the client is expected to push, or
// empty when the source does not name one and git's default should stand.
func gitSourceInitialBranch(source workerapimodel.GitSource) string {
	checkout, ok := source.Checkout.Get()
	if !ok {
		return ""
	}
	if strings.TrimSpace(optString(checkout.RefType)) != "branch" {
		return ""
	}
	branch := strings.TrimSpace(optString(checkout.RefName))
	if branch == "" || strings.HasPrefix(branch, "-") {
		return ""
	}
	return branch
}

// runGit and its variants run git against dir as uid/gid, or as the calling
// process's own identity when uid is negative. A repository's dubious-ownership
// check trips whenever the running process's identity doesn't match the
// directory's owner, so callers must pass whichever identity actually owns dir.
// They only ever run in repositories this pool owns — a pushed source's bare
// origin — and never in a sandbox's checkout (ADR 0126 §4).
func runGit(ctx context.Context, dir string, uid, gid int, args ...string) error {
	return runGitWithEnv(ctx, dir, uid, gid, nil, args...)
}

func runGitWithEnv(ctx context.Context, dir string, uid, gid int, env []string, args ...string) error {
	_, err := runGitOutputWithEnv(ctx, dir, uid, gid, nil, env, args...)
	return err
}

func runGitOutput(ctx context.Context, dir string, uid, gid int, stdin []byte, args ...string) ([]byte, error) {
	return runGitOutputWithEnv(ctx, dir, uid, gid, stdin, nil, args...)
}

func runGitOutputWithEnv(ctx context.Context, dir string, uid, gid int, stdin []byte, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.SysProcAttr = execidentity.SysProcAttr(uid, gid)
	// Through childproc, like every subprocess this agent runs: a git command
	// the pool agent's reaper collected would report no exit status at all, and
	// the caller would read that as the command having failed (ADR 0087).
	out, err := childproc.CombinedOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// chownSpec renders the owner argument. An unset id is omitted rather than
// guessed at: "1000" leaves the group alone, and there is no owner to change at
// all when the uid is unset (ADR 0025 §4). The shell form cannot express -1,
// which the Lchown fallback takes directly.
func chownSpec(uid, gid int) string {
	switch {
	case uid == unsetID:
		return fmt.Sprintf(":%d", gid)
	case gid == unsetID:
		return fmt.Sprintf("%d", uid)
	default:
		return fmt.Sprintf("%d:%d", uid, gid)
	}
}

func chownRecursive(ctx context.Context, root string, uid, gid int) error {
	if uid == unsetID && gid == unsetID {
		// Nothing was given, so there is nothing to assert. Leaving ownership
		// alone is the honest answer; the sandbox sets it once it can resolve.
		return nil
	}
	if err := runChown(ctx, root, uid, gid); err == nil {
		return nil
	}
	return filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		//nolint:gosec // The tree is a pool-owned clone target; Lchown avoids following repository symlinks.
		return os.Lchown(p, uid, gid)
	})
}

func runChown(ctx context.Context, root string, uid, gid int) error {
	//nolint:gosec // root is a pool-owned source volume path and args are passed without a shell.
	cmd := exec.CommandContext(ctx, "chown", "-R", "--no-dereference", chownSpec(uid, gid), root)
	out, err := childproc.CombinedOutput(cmd)
	if err != nil {
		return fmt.Errorf("chown %s: %w: %s", root, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func optSandboxConfigEnv(opt workerclient.OptSandboxConfigEnv) workerclient.SandboxConfigEnv {
	v, _ := opt.Get()
	return v
}

func envList(values map[string]string) []string {
	out := make([]string, 0, len(values))
	for key, value := range values {
		out = append(out, key+"="+value)
	}
	return out
}

func envWithSandboxUser(values map[string]string, user sandboxuser.User) map[string]string {
	out := map[string]string{}
	for key, value := range values {
		out[key] = value
	}
	if user.UID != nil {
		out["DISCOBOX_USER_UID"] = fmt.Sprintf("%d", *user.UID)
	}
	if user.GID != nil {
		out["DISCOBOX_USER_GID"] = fmt.Sprintf("%d", *user.GID)
	}
	if user.GroupName != "" {
		out["DISCOBOX_USER_GROUP"] = user.GroupName
	}
	if user.Name != "" {
		out["DISCOBOX_USER_NAME"] = user.Name
	}
	if user.HomeDirectory != "" {
		out["DISCOBOX_USER_HOME"] = user.HomeDirectory
	}
	if _, ok := out["HOME"]; !ok && user.HomeDirectory != "" {
		out["HOME"] = user.HomeDirectory
	}
	if _, ok := out["USER"]; !ok && user.Name != "" {
		out["USER"] = user.Name
	}
	return out
}

func envMap(values []string) map[string]string {
	out := map[string]string{}
	for _, value := range values {
		key, val, ok := strings.Cut(value, "=")
		if ok {
			out[key] = val
		}
	}
	return out
}

// mergeEnv returns a new map containing base overlaid with overlay.
func mergeEnv(base, overlay map[string]string) map[string]string {
	out := copyMap(base)
	for key, value := range overlay {
		out[key] = value
	}
	return out
}

func copyMap(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func cloneSandbox(sb *Sandbox) *Sandbox {
	if sb == nil {
		return nil
	}
	clone := *sb
	clone.Metadata = copyMap(sb.Metadata)
	clone.Env = copyMap(sb.Env)
	clone.Ports = append([]AssignedPort(nil), sb.Ports...)
	return &clone
}

// delivery is what a create delivers the sandbox: the agent its pool places
// in it and the bundles it applies, in order (ADR 26-10-24-953 §§1–2).
func delivery(req *workerapimodel.PoolSandboxCreateRequest) assetcache.Delivery {
	var d assetcache.Delivery
	if agent, ok := req.Agent.Get(); ok {
		d.Agent = assetcache.Pin{Name: agent.Name, Digest: agent.Digest}
	}
	bundles, _ := req.Bundles.Get()
	for _, bundle := range bundles {
		d.Bundles = append(d.Bundles, assetcache.Pin{Name: bundle.Name, Digest: bundle.Digest})
	}
	return d
}

// validateCreateRequest refuses a create the control plane did not fully
// resolve. The pool agent runs what it is told and invents nothing. Every
// sandbox carries a harness config (ADR 0032), so a request without one is a
// control plane that failed to resolve it, not a sandbox asking for a bare
// shell.
//
// Nothing is placed below home but what a skills source names (ADR
// 26-11-01-692 §1). Every other directory is rooted as it always has been
// (sourceDirectory): the server holds a create to the rest, and a sandbox
// created before this, whose key the pool placed then, is placed again the
// same way when it is created anew.
func validateCreateRequest(sandboxID string, req *workerapimodel.PoolSandboxCreateRequest) error {
	if _, ok := req.ResolvedHarnessConfig.Get(); !ok {
		return fmt.Errorf("sandbox %s: create request has no resolved harness config", sandboxID)
	}
	// A user that contradicts itself would reach boot and stop the sandbox
	// before systemd starts, so it is refused here, before a container exists.
	if err := requestedSandboxUser(req).Validate(); err != nil {
		return fmt.Errorf("sandbox %s: user: %w", sandboxID, err)
	}
	refs, _ := req.Config.SourceCodeReferences.Get()
	skillsKeys := map[string]bool{}
	for _, skills := range req.Config.SkillsSources {
		if _, ok := refs[skills.Source]; !ok {
			return fmt.Errorf("sandbox %s: skills source %q names no source code reference", sandboxID, skills.Source)
		}
		if err := sandboxconfig.ValidateSkillsDirectory(skills.Directory); err != nil {
			return fmt.Errorf("sandbox %s: skills source %q: %w", sandboxID, skills.Source, err)
		}
		skillsKeys[skills.Source] = true
	}
	if source, ok := req.Config.Source.Get(); ok {
		if destination, ok := source.Destination.Get(); ok {
			if err := sandboxconfig.ValidateSourceDirectory(optString(destination.Directory), false); err != nil {
				return fmt.Errorf("sandbox %s: source directory %w", sandboxID, err)
			}
		}
	}
	for key, ref := range refs {
		if err := sandboxconfig.ValidateSourceDirectory(key, skillsKeys[key]); err != nil {
			return fmt.Errorf("sandbox %s: source code reference %w", sandboxID, err)
		}
		if destination, ok := ref.Destination.Get(); ok {
			if err := sandboxconfig.ValidateSourceDirectory(optString(destination.Directory), skillsKeys[key]); err != nil {
				return fmt.Errorf("sandbox %s: source code reference %q directory %w", sandboxID, key, err)
			}
		}
	}
	return nil
}

func (r *MemorySandboxRuntime) PublishSandboxProgress(context.Context, SandboxProgressObservation) {}
