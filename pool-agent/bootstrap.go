// Package poolagent implements the pool agent: its boot contract, its identity, and its channel to the control plane.
package poolagent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/controlplane"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/poolauth"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/pkg/wire"
)

const (
	EnvControlPlaneURL = "DISCOBOX_CONTROL_PLANE_URL"
	EnvProjectID       = "DISCOBOX_PROJECT_ID"
	EnvPoolID          = "DISCOBOX_POOL_ID"
	EnvControlPlaneKey = "DISCOBOX_CONTROL_PLANE_PUBLIC_KEY"
	// EnvAgentListenURL is the transport URL the pool-agent HTTP server binds.
	// The scheme selects the transport, so a backend that terminates the agent
	// API on VSOCK or a Unix socket needs no separate port variable.
	EnvAgentListenURL  = "DISCOBOX_AGENT_LISTEN_URL"
	EnvHostMountPrefix = "DISCOBOX_POOL_HOST_MOUNT_PREFIX"
	// EnvHostStateRoot is where the Docker daemon sees layout.ContainerRoot. It
	// is empty when the daemon sees the same path the container does; a backend
	// sets it when it must place state elsewhere, as wslc does to reach the only
	// disk it persists.
	EnvHostStateRoot = "DISCOBOX_POOL_HOST_STATE_ROOT"
	// EnvRuntime and EnvDriver name the pool's sandbox runtime and, for the
	// machine runtime, the disco-vm driver its sandboxes' machines run on
	// (ADR 26-10-23-551 §3).
	EnvRuntime = "DISCOBOX_POOL_RUNTIME"
	EnvDriver  = "DISCOBOX_POOL_DRIVER"
	// EnvBootstrapFile names a file holding the bootstrap as JSON, which a
	// pool's maker places beside the pool bundle rather than rendering it into
	// an environment (ADR 26-10-24-953 §2). It is root's alone: it says which
	// control plane the agent trusts.
	EnvBootstrapFile = "DISCOBOX_POOL_BOOTSTRAP_FILE"
)

// Runtime is the kind of sandbox runtime a pool agent composes.
type Runtime string

const (
	// RuntimeDocker is sandboxes as containers on the Docker daemon beside the
	// agent: a Docker pool's runtime, and a bootstrap's that names none.
	RuntimeDocker Runtime = "docker"
	// RuntimeMachine is sandboxes as disco-vm machines on the pool's own
	// engine (ADR 26-10-23-551 §3): the runtime of a pool machine booted from
	// the pool-agent bundle, which names its driver.
	RuntimeMachine Runtime = "machine"
)

// Bootstrap is the VM boot contract used by the control plane and pool agent.
//
// Both directions are addressed by a single URL each, and the scheme alone
// decides the transport (see the root wire package). A backend is therefore
// expressed entirely in the URLs it renders — http:// for a pool that shares the
// host network, vsock://2:3001 for a libkrun microVM, unix:///... for a guest
// whose helper terminates the socket — with no transport-specific field here.
type Bootstrap struct {
	// ControlPlaneURL is where the agent reaches the control plane. A pool
	// reached over a control-plane channel names ControlPlaneChannelURL.
	ControlPlaneURL string `json:"controlPlaneUrl,omitempty"`
	// ControlPlaneChannel says the control plane opens a channel to this pool
	// rather than the pool dialing it (ADR 26-10-30-875 §§1–2): the agent
	// accepts it on its own listener and serves it to the pool's processes at
	// ControlPlaneChannelURL, which ControlPlaneURL then names.
	ControlPlaneChannel bool   `json:"controlPlaneChannel,omitempty"`
	ProjectID           string `json:"projectId,omitempty"`
	PoolID              string `json:"poolId,omitempty"`
	ControlPlaneKey     string `json:"controlPlanePublicKey,omitempty"`
	// AgentListenURL is where the agent's own HTTP server binds.
	AgentListenURL  string `json:"agentListenUrl,omitempty"`
	HostMountPrefix string `json:"hostMountPrefix,omitempty"`
	// HostStateRoot is where the pool's Docker daemon sees layout.ContainerRoot.
	// Empty means no relocation. Only paths handed to the daemon are translated;
	// everything the agent reads and writes stays in container terms.
	HostStateRoot string `json:"hostStateRoot,omitempty"`
	// DedicatedDaemon says the Docker daemon the pool runs on is its own, on
	// the pool's data disk, as a VM provider's daemon in the pool's own VM
	// is; false is a daemon shared with other pools or with the host, or an
	// older server that does not say. It decides which of the daemon's
	// images and layers are the pool's, and whether they are on the same
	// filesystem as its trees (ADR 26-11-14-896 §4).
	DedicatedDaemon bool `json:"dedicatedDaemon,omitempty"`
	// Runtime is the pool's sandbox runtime; empty is RuntimeDocker.
	Runtime Runtime `json:"runtime,omitempty"`
	// Driver is the disco-vm driver a RuntimeMachine pool's sandboxes run on,
	// such as boxd. Only that runtime has one.
	Driver string `json:"driver,omitempty"`
	// MachinePool is the disco-vm pool a RuntimeMachine pool makes its
	// sandboxes' machines in: the pool's own, which its provider derives from
	// the pool (ADR 26-10-23-551 §3).
	MachinePool string `json:"machinePool,omitempty"`
	// MachineBase is the driver's base a sandbox's machine is made fresh
	// from, as the driver's configuration names it (machine.Config.Base);
	// empty is the driver's default.
	MachineBase string `json:"machineBase,omitempty"`
	// DriverConfig is the driver's own configuration, the provider's, so the
	// pool's engine calls the same endpoints and region as the provider's
	// (ADR 26-11-11-080 §6): machine.Config.DriverConfig. It holds no secret,
	// which the provisioning key file carries apart. Empty is the driver's
	// defaults. Where it turns on the field the driver's in-machine auth
	// names (disco-vm's Definition.InMachine; boxd's inMachine), the engine
	// authenticates as its machine and is given no key (§9): it is the one
	// place the bootstrap says so.
	DriverConfig json.RawMessage `json:"driverConfig,omitempty"`
	// KeySentinel says the provisioning key file holds a sentinel for the
	// driver's key, not a key: a driver that neither authenticates as its
	// machine nor issues keys (archil). The engine then calls the hosts its
	// driver sends the key to through the pool's proxy, as its own client,
	// which swaps the provider's key in at the place the driver declares
	// (ADR 26-11-11-080 §9; proxyagent.EngineSentinel).
	KeySentinel bool `json:"keySentinel,omitempty"`
	// MachineNetwork is the provider's network the pool's machine is on,
	// which every sandbox's machine is made isolated on (ADR 26-10-23-551
	// §4). A driver that isolates machines needs one.
	MachineNetwork string `json:"machineNetwork,omitempty"`
	// MaxMachines is the driver's cap on the VMs of each guest OS that may
	// exist at once (machine.Capabilities.MaxMachines), as the server read it
	// at the driver's Check with the provider's key, which the pool's own
	// credential may not be allowed to (ADR 26-11-15-831 §3). It is the
	// provider's count, not the pool's: boxd's counts every machine billed to
	// the org. The agent reports it and acts on nothing by it. Empty is no
	// cap, or one the provider would not say.
	MaxMachines map[machine.OS]int `json:"maxMachines,omitempty"`
	// IngressURL and PoolURL are where the pool's own machine is reached,
	// named by who reaches it as its driver gives them (disco-vm ADR
	// 26-11-14-610 §1): the ingress URL by the pool's controller, this
	// server, and the pool URL by the pool's sandboxes' machines, its peers.
	// A RuntimeMachine pool derives its sandboxes' endpoints from them (ADR
	// 26-10-29-481 §2): a pool URL that differs from the ingress one is a
	// direct path, one that does not is an edge. Neither stands in for the
	// other.
	IngressURL string `json:"ingressUrl,omitempty"`
	PoolURL    string `json:"poolUrl,omitempty"`
	// DisableAgentEndpointTLS has the pool reach its sandboxes' agents over
	// plain HTTP rather than TLS its CA issues, the pool's own setting (ADR
	// 26-10-29-481 §3). The pool tells each sandbox in its bootstrap.
	DisableAgentEndpointTLS bool `json:"disableAgentEndpointTls,omitempty"`
	// Profiling has the agent, the proxy and the BuildKit mediator each serve
	// Go's pprof endpoints on their fixed loopback address, the pool's own
	// setting (ADR 26-11-24-418 §2). The agent serves its own and tells the
	// two units theirs through proxy.env. Left out when off, so a pool that
	// never set it keeps the placement it was made with, and an agent from
	// before the field still starts. An agent that old refuses a bootstrap
	// that turns it on (pool-agent/REVIEW.md "Bootstrap fields reach older
	// agents"): turning profiling on for a pool whose agent bundle is pinned
	// or overridden to one that old stops the pool until it is turned off.
	Profiling bool `json:"profiling,omitempty"`
	// SandboxOS is the operating system the pool's sandboxes run, which the
	// pool named when it was created and its provider writes here (ADR
	// 26-11-11-963 §1) unless it is linux. The agent declares it, with its
	// own architecture, as the platform the pool hosts. Empty is linux, or a
	// bootstrap from a server before pools named one: the agent declares its
	// own platform, which is linux.
	SandboxOS string `json:"sandboxOs,omitempty"`
}

// ControlPlaneChannelSocket is where a pool reached over a control-plane
// channel serves it to its own processes: the agent and the proxy unit, which
// share this filesystem on every pool.
const ControlPlaneChannelSocket = "/run/discobox/control-plane.sock"

// ControlPlaneChannelURL is ControlPlaneChannelSocket as the URL the pool's
// processes dial with pkg/wire.
const ControlPlaneChannelURL = "unix://" + ControlPlaneChannelSocket

// EffectiveRuntime is the runtime the bootstrap names, RuntimeDocker when it
// names none.
func (b Bootstrap) EffectiveRuntime() Runtime {
	if b.Runtime == "" {
		return RuntimeDocker
	}
	return b.Runtime
}

// reachedThroughEdge reports a machine pool whose sandboxes reach it only at
// its ingress URL, an edge: its driver gives its machines no other path to
// each other, so its pool URL is its ingress URL (ADR 26-10-29-481 §2,
// disco-vm ADR 26-11-14-610 §1).
func (b Bootstrap) reachedThroughEdge() bool {
	return b.EffectiveRuntime() == RuntimeMachine && b.PoolURL == b.IngressURL
}

// Validate checks the required pool bootstrap fields.
func (b Bootstrap) Validate() error {
	if strings.TrimSpace(b.ControlPlaneURL) == "" {
		return errors.New("control plane URL is required")
	}
	if strings.TrimSpace(b.PoolID) == "" {
		return errors.New("pool ID is required")
	}
	// Validating here means an unreachable transport is rejected at boot with a
	// clear message, rather than at the first request.
	if _, err := wire.Parse(b.ControlPlaneURL); err != nil {
		return fmt.Errorf("control plane URL: %w", err)
	}
	if b.ControlPlaneChannel && b.ControlPlaneURL != ControlPlaneChannelURL {
		return fmt.Errorf("a pool reached over a control-plane channel reaches it at %s, not %s", ControlPlaneChannelURL, b.ControlPlaneURL)
	}
	if listen := strings.TrimSpace(b.AgentListenURL); listen != "" {
		if _, err := wire.Parse(listen); err != nil {
			return fmt.Errorf("agent listen URL: %w", err)
		}
	}
	if b.SandboxOS != "" {
		sandboxOS, err := platform.ParseSandboxOS(b.SandboxOS)
		if err != nil || sandboxOS != b.SandboxOS {
			return fmt.Errorf("sandbox OS %q is neither %s nor %s", b.SandboxOS, platform.Linux, platform.Darwin)
		}
		// A container shares its pool agent's Linux kernel.
		if sandboxOS != platform.Linux && b.EffectiveRuntime() != RuntimeMachine {
			return fmt.Errorf("the %s runtime runs only %s sandboxes, not %s", b.EffectiveRuntime(), platform.Linux, sandboxOS)
		}
	}
	switch b.EffectiveRuntime() {
	case RuntimeDocker:
		if b.Driver != "" {
			return fmt.Errorf("driver %q is for the %s runtime; this pool's is %s", b.Driver, RuntimeMachine, RuntimeDocker)
		}
		if b.MachinePool != "" || b.MachineBase != "" || len(b.DriverConfig) > 0 || b.KeySentinel || b.MachineNetwork != "" || len(b.MaxMachines) > 0 || b.IngressURL != "" || b.PoolURL != "" {
			return fmt.Errorf("a machine pool, base, network, key sentinel, machine limit and URLs are for the %s runtime; this pool's is %s", RuntimeMachine, RuntimeDocker)
		}
	case RuntimeMachine:
		if strings.TrimSpace(b.Driver) == "" {
			return fmt.Errorf("the %s runtime needs a driver", RuntimeMachine)
		}
		if err := machine.ValidatePool(b.MachinePool); err != nil {
			return fmt.Errorf("the %s runtime's machine pool: %w", RuntimeMachine, err)
		}
		for os, n := range b.MaxMachines {
			if n <= 0 {
				return fmt.Errorf("the %s runtime's machine limit for %s is %d; a limit is positive, and no cap is no entry", RuntimeMachine, os, n)
			}
		}
		if len(b.DriverConfig) > 0 {
			if err := machine.Validate(b.Driver, b.DriverConfig); err != nil {
				return fmt.Errorf("the %s runtime's driver configuration: %w", RuntimeMachine, err)
			}
		}
		// The server reaches the agent at its ingress URL, and a driver with
		// no pool URL cannot carry a machine pool: its sandboxes could not
		// reach it (ADR 26-10-29-481 §1).
		for _, u := range []struct{ name, value string }{{"ingress", b.IngressURL}, {"pool", b.PoolURL}} {
			if err := validateMachineURL(u.value); err != nil {
				return fmt.Errorf("the %s runtime's %s URL: %w", RuntimeMachine, u.name, err)
			}
		}
	default:
		return fmt.Errorf("unknown pool runtime %q", b.Runtime)
	}
	return nil
}

// validateMachineURL checks a URL a driver gives a pool's machine: http or
// https, naming a host, and nothing after it but a root path.
func validateMachineURL(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("is required: the provider writes it from its driver")
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%q is neither http nor https", value)
	}
	if parsed.Hostname() == "" {
		return fmt.Errorf("%q names no host", value)
	}
	if strings.Trim(parsed.Path, "/") != "" || parsed.RawQuery != "" || parsed.User != nil {
		return fmt.Errorf("%q names more than a host and port", value)
	}
	return nil
}

type StatusClient interface {
	UpdatePoolStatus(ctx context.Context, req StatusRequest) error
}

// SandboxStateClient is the pool's channel to the control plane about which
// sandboxes exist. Reporting observed states is what makes power state knowable
// at all: operations answer with acceptance only, and the transitions that
// matter most — a container dying, a host rebooting — have no request to answer
// (ADR 0017 §10). Listing the held sandboxes is the other direction: the
// control plane, not this pool, decides which sandboxes exist, and the volume
// reaper collects only the trees it does not hold (ADR 26-10-01-876).
type SandboxStateClient interface {
	ReportSandboxStates(ctx context.Context, req SandboxStateRequest) error
	ListHeldSandboxes(ctx context.Context, req HeldSandboxesRequest) ([]string, error)
	// ReportSandboxDiagnostic sends one diagnostic snapshot of a power
	// operation that failed or stalled (ADR 26-12-12-243 §4).
	ReportSandboxDiagnostic(ctx context.Context, req SandboxDiagnosticRequest) error
}

// SandboxAgentStatusClient mints scoped sandbox-agent tokens and pushes
// polled sandbox-agent status batches (ADR 0030) and inventories
// (ADR 26-10-11-657) to the control plane.
type SandboxAgentStatusClient interface {
	MintSandboxAgentStatusTokens(ctx context.Context, req MintSandboxAgentStatusTokensRequest) (*MintSandboxAgentStatusTokensResponse, error)
	ReportSandboxAgentStatus(ctx context.Context, req SandboxAgentStatusReportRequest) error
	ReportSandboxInventories(ctx context.Context, req SandboxInventoryReportRequest) (*SandboxInventoryReportResponse, error)
}

// HostedPlatform is the one platform this pool hosts, which its agent declares
// at registration and on every status report (ADR 0145 §1): the OS the pool
// names for its sandboxes, on the agent's own architecture, which on every
// driver is its sandboxes' too (ADR 26-11-11-963 §1). A bootstrap that names
// no OS is a linux pool's, or from a server before pools named one: either
// way its sandboxes are on the agent's own platform, which is linux.
func (b Bootstrap) HostedPlatform() platform.Platform {
	current := platform.Current()
	if b.SandboxOS == "" {
		return current
	}
	return platform.Platform{OS: b.SandboxOS, Arch: current.Arch}
}

// HostedMaxMachines is the driver's machine limit for the OS of the platform
// this pool hosts (HostedPlatform), the one its runtime condition reports;
// zero is none (ADR 26-11-15-831 §3).
func (b Bootstrap) HostedMaxMachines() int {
	return b.MaxMachines[machine.OS(b.HostedPlatform().OS)]
}

// StatusRequest updates pool scheduling status using a signed pool assertion.
type StatusRequest struct {
	ControlPlaneURL string             `json:"-"`
	ProjectID       string             `json:"-"`
	PoolID          string             `json:"-"`
	PrivateKey      ed25519.PrivateKey `json:"-"`
	// Platform is declared on every report, not only at registration: an
	// agent whose key survives a restart does not register again, and the
	// control plane learns what a pool from before platforms hosts from this.
	Platform  platform.Platform  `json:"platform"`
	ImageKind platform.ImageKind `json:"imageKind"`
	// SentinelGrants declares that this agent holds each sentinel to grants
	// and takes them as sentinelGrants (ADR 26-11-03-329 §3). Always true
	// from an agent that has them; one from before sends none.
	SentinelGrants bool `json:"sentinelGrants"`
	// SentinelGenerations declares that this agent takes each sentinel's
	// value generation as sentinelGenerations, and drops a value its proxy
	// holds of another (#1022). Always true from an agent that has them; one
	// from before sends none.
	SentinelGenerations bool `json:"sentinelGenerations"`
	// SentinelBodyPlaces declares that this agent takes a sentinel route's
	// body block, and its proxy swaps a sentinel at the body places it names
	// (#1012). Always true from an agent that has them; one from before sends
	// none, and is sent no route with one, which its decoder would refuse.
	SentinelBodyPlaces bool `json:"sentinelBodyPlaces"`
	// SourceDefaultBranch declares that this agent takes a git source's
	// defaultBranch and hands it to the sandbox for its origin/HEAD (#245).
	// Always true from an agent that has it; one from before sends none, and
	// is sent no defaultBranch, which its decoder would refuse.
	SourceDefaultBranch bool `json:"sourceDefaultBranch"`
	// SourceSSH declares that this agent takes a git source's ssh block (its
	// SSH alias and the client's known host keys, ADR 26-12-12-398 §3).
	// Always true from an agent that has it; one from before sends none, and
	// is sent no ssh block, which its decoder would refuse.
	SourceSSH bool `json:"sourceSSH"`
	// SentinelSSH declares that this agent takes a sandbox's SSH identities
	// (sshIdentities) and a sentinel route's ssh block, and its proxy
	// authenticates with a bound SSH key when it terminates the sandbox's SSH
	// (ADR 26-12-12-398 §§4-5). Always true from an agent that has them; one
	// from before sends none, and is sent neither, which its decoder would
	// refuse.
	SentinelSSH bool `json:"sentinelSSH"`
	// PoolSyncListAge declares that this agent takes a pool-sync's
	// knownPoolsAgeMs and spares what was made on its host after the pool set
	// was read (#1643). Always true from an agent that has it; one from before
	// sends none, and is sent the bare set, as its decoder refuses the age.
	PoolSyncListAge bool `json:"poolSyncListAge"`
	// UsageRoutes declares that this agent takes a sandbox's usage routes,
	// and its proxy reads the tokens of each model response on them (ADR
	// 26-12-01-953 §3). Always true from an agent that has them; one from
	// before sends none, and is sent none, which its decoder would refuse.
	UsageRoutes bool `json:"usageRoutes"`
	// DestinationRules declares that this agent takes a limit on the
	// addresses its proxy connects to (ADR 26-12-14-049 §6).
	DestinationRules bool `json:"destinationRules"`
	// SentinelWebSocket declares that this agent takes a sentinel route's
	// WebSocket block, and its proxy swaps a sentinel at the message places
	// it names (ADR 26-11-06-442). Always true from an agent that has them;
	// one from before sends none, and is sent no route with one, which its
	// decoder would refuse.
	SentinelWebSocket bool `json:"sentinelWebSocket"`
	// SentinelFormPlaces declares that this agent takes a body block's form
	// places (form:NAME, #1577), and its proxy swaps a sentinel at the form
	// fields they name. Always true from an agent that has them; one from
	// before sends none, and is sent its body routes without them, which it
	// would read as routes it cannot hold.
	SentinelFormPlaces    bool `json:"sentinelFormPlaces"`
	SentinelStrictMethods bool `json:"sentinelStrictMethods,omitempty"`
	// SecretMetadata declares that this agent takes each secret-bound
	// variable's recorded scopes and plan as secretMetadata (ADR
	// 26-12-03-730). Always true from an agent that has it; one from before
	// sends none, and is sent none, which its decoder would refuse.
	SecretMetadata bool `json:"secretMetadata"`
	// SignIns declares that this agent takes what that metadata says of a
	// sign-in, and hands it only to a sandbox whose agent takes it (ADR
	// 26-12-15-359 §5). One from before sends none, and is sent the metadata
	// without it.
	SignIns bool `json:"signIns"`
	// WakeStarts declares that this agent takes a scheduled wake's start with
	// the wake's time (wakeAt), and tells a sandbox it boots or thaws which
	// wake the start was for (ADR 26-12-05-903 §1). Always true from an agent
	// that has it; one from before sends none, and is sent no wakeAt, which
	// its decoder would refuse.
	WakeStarts bool `json:"wakeStarts"`
	// SentinelGrantMarks declares that this agent takes each sentinel
	// grant's binding and revision, and its credentials broker reports a
	// granted credential as delivered only once its proxy holds that binding
	// at that revision (ADR 26-12-04-514 §2). Always true from an agent that
	// has them; one from before sends none, and is sent grants without them,
	// which its decoder would refuse.
	SentinelGrantMarks bool `json:"sentinelGrantMarks"`
	// FirstReport marks the one report this agent process sends at start,
	// before it serves; its heartbeats leave it out. A server upgrading the
	// pool counts a marked report received after it recorded the agent's
	// in-place restart as the new agent's, though it lands before the
	// restart returns (ADR 26-11-15-602 §2).
	FirstReport bool `json:"firstReport,omitempty"`
	Ready       bool `json:"ready"`
	Schedulable bool `json:"schedulable"`
	// HealthConditions is what the agent checked of its own host, one typed
	// condition per check, each with its own status and message (ADR
	// 26-11-26-003). Schedulable is derived from them here; the server reads
	// them only as signals: to repair a failed host, and to tell a create
	// why the pool takes none.
	HealthConditions      []poolhealth.Condition `json:"healthConditions,omitempty"`
	Degraded              bool                   `json:"degraded"`
	AvailableCPUVCPUs     float64                `json:"availableCpuVcpus"`
	AvailableMemoryBytes  int64                  `json:"availableMemoryBytes"`
	AvailableStorageBytes int64                  `json:"availableStorageBytes"`
	Conditions            any                    `json:"conditions,omitempty"`
}

// SandboxState is one observation about one sandbox.
type SandboxState struct {
	SandboxID string `json:"sandboxId"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
	// StartedFrom is what the sandbox's container or machine was made from,
	// absent when the observation did not read it (ADR 26-11-17-316 §5).
	StartedFrom *SandboxStartedFrom `json:"startedFrom,omitempty"`
}

// SandboxStartedFrom is a sandbox's startedFrom on the state channel.
type SandboxStartedFrom struct {
	// From is "snapshot" or "base".
	From     string `json:"from"`
	Snapshot string `json:"snapshot,omitempty"`
	// Reason is, when From is "base", why a box its own egress restricts was
	// not made from its plan's snapshot.
	Reason string `json:"reason,omitempty"`
}

// SandboxProgress is provisioning progress on one sandbox: work underway that
// has no state transition to announce it, an image pull above all (ADR 0039).
//
// It rides the state channel but is deliberately not a SandboxState. A state
// observation always carries an observed state and progress has none, and a
// complete sync's "every sandbox I host" claim is about states only.
type SandboxProgress struct {
	SandboxID string `json:"sandboxId"`
	// Phase is what is being done, and is always set. Pull refines the one
	// phase that can say how far in it is (ADR 0060).
	Phase string                `json:"phase"`
	Pull  *SandboxPullProgress  `json:"pull,omitempty"`
	Clone *SandboxCloneProgress `json:"clone,omitempty"`
}

// SandboxCloneProgress is the sandbox cloning a source, refining the
// materializing_source phase: what the source is, and how far its clone has
// got when the sandbox has said. Each stage counts toward a total git knows
// before the stage starts.
type SandboxCloneProgress struct {
	Source       string `json:"source"`
	Stage        string `json:"stage,omitempty"`
	Objects      int64  `json:"objects,omitempty"`
	ObjectsTotal int64  `json:"objectsTotal,omitempty"`
	Bytes        int64  `json:"bytes,omitempty"`
}

// SandboxPullProgress is an image pull as a status line wants it: bytes against
// bytes and layers against layers. Both totals grow while the manifest is
// walked, so the pair is a ratio at a moment rather than progress toward a
// fixed target.
type SandboxPullProgress struct {
	Image          string `json:"image"`
	Layers         int    `json:"layers"`
	LayersComplete int    `json:"layersComplete"`
	Current        int64  `json:"current"`
	Total          int64  `json:"total"`
	Done           bool   `json:"done,omitempty"`
}

// SandboxStateRequest is one delivery on the state channel.
type SandboxStateRequest struct {
	ControlPlaneURL string             `json:"-"`
	ProjectID       string             `json:"-"`
	PoolID          string             `json:"-"`
	PrivateKey      ed25519.PrivateKey `json:"-"`

	// BootID identifies this run of the agent and Sequence counts batches
	// within it. Together they let the control plane drop a delayed delta that
	// would otherwise overwrite a newer full sync; across boots the sequence
	// restarts and means nothing, so ReportedAt decides.
	BootID     string    `json:"bootId"`
	Sequence   int64     `json:"sequence"`
	ReportedAt time.Time `json:"reportedAt"`
	// Complete marks the periodic full sync: States and Unread together are
	// every sandbox this agent hosts, so a sandbox the control plane thinks is
	// here and that both omit no longer has a container.
	Complete bool           `json:"complete"`
	States   []SandboxState `json:"states"`
	// Unread names the sandboxes a complete sync holds and could not read the
	// state of (ADR 26-12-05-569 §1). Omitted when empty, so a server older
	// than the field still takes every batch that has none.
	Unread []string `json:"unread,omitempty"`
	// Progress is always a delta and is unaffected by Complete, which describes
	// States only.
	Progress []SandboxProgress `json:"progress,omitempty"`
}

// HeldSandboxesRequest asks the control plane for every sandbox it holds on
// this pool, in any state.
type HeldSandboxesRequest struct {
	ControlPlaneURL string
	ProjectID       string
	PoolID          string
	PrivateKey      ed25519.PrivateKey
}

// SandboxDiagnosticRequest reports one diagnostic snapshot.
type SandboxDiagnosticRequest struct {
	ControlPlaneURL string
	ProjectID       string
	PoolID          string
	PrivateKey      ed25519.PrivateKey
	Document        sandboxdiagnostic.Document
}

// MintSandboxAgentStatusTokensRequest asks the control plane for short-lived
// sandbox-agent tokens for the sandboxes this pool hosts, good for reading
// their status and their inventory and nothing else. It carries no scope: the
// control plane always mints those two, regardless of what is requested.
type MintSandboxAgentStatusTokensRequest struct {
	ControlPlaneURL string             `json:"-"`
	ProjectID       string             `json:"-"`
	PoolID          string             `json:"-"`
	PrivateKey      ed25519.PrivateKey `json:"-"`
	SandboxIDs      []string           `json:"sandboxIds"`
}

// SandboxAgentStatusToken is one minted sandbox-agent token for the poll.
type SandboxAgentStatusToken struct {
	SandboxID string    `json:"sandboxId"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// MintSandboxAgentStatusTokensResponse is the control plane's response to a
// token mint request.
type MintSandboxAgentStatusTokensResponse struct {
	Tokens []SandboxAgentStatusToken `json:"tokens"`
}

// SandboxAgentStatusEntry is one sandbox's polled status, relayed to the
// control plane opaquely: Status is forwarded as received, never re-serialized
// from a parsed structure, so a field this agent does not model still reaches
// the control plane. (encoding/json compacts it in transit; nothing else
// changes.)
//
// Resources is the one thing read out of that payload rather than merely
// forwarded, and it is deliberately not part of it. The relay is unaffected;
// the counters are copied aside so the resource reporter can difference them
// across its tick, and they travel to the control plane in that agent-authored
// report instead (ADR 0071 resource accounting §2).
type SandboxAgentStatusEntry struct {
	SandboxID   string          `json:"sandboxId"`
	Status      json.RawMessage `json:"status,omitempty"`
	Unreachable string          `json:"unreachable,omitempty"`
	ObservedAt  time.Time       `json:"observedAt"`

	// Resources are consumed locally.
	Resources *sandboxapi.SandboxAgentResourceUsage `json:"-"`
}

// SandboxAgentStatusReportRequest pushes status samples and sustained
// reachability failures to the control plane.
type SandboxAgentStatusReportRequest struct {
	ControlPlaneURL string                    `json:"-"`
	ProjectID       string                    `json:"-"`
	PoolID          string                    `json:"-"`
	PrivateKey      ed25519.PrivateKey        `json:"-"`
	ProbeAt         time.Time                 `json:"-"`
	Sandboxes       []SandboxAgentStatusEntry `json:"sandboxes"`
}

// SandboxInventoryEntry is one sandbox's inventory as this tick read it
// (ADR 26-10-11-657 §2). Inventory is the sandbox agent's answer, relayed as
// received like a status, and is omitted when the control plane was already
// given the inventory with this digest: the entry then only says the
// inventory still stood at ObservedAt.
type SandboxInventoryEntry struct {
	SandboxID  string          `json:"sandboxId"`
	Digest     string          `json:"digest"`
	ObservedAt time.Time       `json:"observedAt"`
	Inventory  json.RawMessage `json:"inventory,omitempty"`
}

// SandboxInventoryReportRequest pushes the inventories this tick read.
type SandboxInventoryReportRequest struct {
	ControlPlaneURL string                  `json:"-"`
	ProjectID       string                  `json:"-"`
	PoolID          string                  `json:"-"`
	PrivateKey      ed25519.PrivateKey      `json:"-"`
	Sandboxes       []SandboxInventoryEntry `json:"sandboxes"`
}

// SandboxInventoryReportResponse names the sandboxes reported by digest alone
// whose inventory the control plane does not hold under that digest.
type SandboxInventoryReportResponse struct {
	Wanted []string `json:"wanted"`
}

// Identity is the pool's identity: its key, made on the pool by
// `discobox-provision identity` and recorded on the pool by its maker before
// this agent starts (ADR 26-10-24-953 §4). The private key signs every
// request to the control plane; nothing registers it.
type Identity struct {
	PublicKey  string
	PrivateKey ed25519.PrivateKey
}

// LoadIdentity reads the pool's identity key at path, on the pool's durable
// storage (layout.Root.PoolIdentityKey, ADR 0063). None is a pool its maker
// has not enrolled, which this agent cannot be, and never makes one: a key
// made here would be one the control plane has never heard of.
func LoadIdentity(path string) (*Identity, error) {
	key, err := poolauth.LoadKey(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("pool identity key %s is not there: this pool's maker enrolls it before the agent starts", path)
	}
	if err != nil {
		return nil, err
	}
	public, err := poolauth.PublicKeyOf(key)
	if err != nil {
		return nil, err
	}
	return &Identity{PublicKey: public, PrivateKey: key}, nil
}

// Load reads this agent's bootstrap: the file EnvBootstrapFile names, when
// the environment names one, with each field the environment sets taking the
// environment's value. A pool's maker places the file in its box
// (bundle.BootstrapFile) and the agent's unit names it (ADR 26-10-24-953 §2).
// A control plane URL neither gives is the local default.
func Load() (Bootstrap, error) {
	var bootstrap Bootstrap
	if path := strings.TrimSpace(os.Getenv(EnvBootstrapFile)); path != "" {
		file, err := readBootstrapFile(path)
		if err != nil {
			return Bootstrap{}, err
		}
		bootstrap = file
	}
	for _, field := range []struct {
		env   string
		value *string
	}{
		{EnvControlPlaneURL, &bootstrap.ControlPlaneURL},
		{EnvProjectID, &bootstrap.ProjectID},
		{EnvPoolID, &bootstrap.PoolID},
		{EnvControlPlaneKey, &bootstrap.ControlPlaneKey},
		{EnvAgentListenURL, &bootstrap.AgentListenURL},
		{EnvHostMountPrefix, &bootstrap.HostMountPrefix},
		{EnvHostStateRoot, &bootstrap.HostStateRoot},
		{EnvDriver, &bootstrap.Driver},
	} {
		if value := strings.TrimSpace(os.Getenv(field.env)); value != "" {
			*field.value = value
		}
	}
	if value := strings.TrimSpace(os.Getenv(EnvRuntime)); value != "" {
		bootstrap.Runtime = Runtime(value)
	}
	if strings.TrimSpace(bootstrap.ControlPlaneURL) == "" {
		bootstrap.ControlPlaneURL = controlplane.DefaultURL("localhost", controlplane.DefaultPort)
	}
	return bootstrap, nil
}

// readBootstrapFile reads the bootstrap file at path, refusing one another
// user owns or may read or write: a file another user could rewrite would
// choose the control plane, and the key, this agent trusts.
func readBootstrapFile(path string) (Bootstrap, error) {
	file, err := os.Open(path) //nolint:gosec // G304: the path is the bootstrap file the agent's unit names.
	if err != nil {
		return Bootstrap{}, fmt.Errorf("read pool bootstrap: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return Bootstrap{}, fmt.Errorf("read pool bootstrap: %w", err)
	}
	if !info.Mode().IsRegular() {
		return Bootstrap{}, fmt.Errorf("pool bootstrap %s is not a regular file", path)
	}
	if err := checkBootstrapAccess(path, info); err != nil {
		return Bootstrap{}, err
	}
	var bootstrap Bootstrap
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bootstrap); err != nil {
		return Bootstrap{}, fmt.Errorf("decode pool bootstrap %s: %w", path, err)
	}
	return bootstrap, nil
}
