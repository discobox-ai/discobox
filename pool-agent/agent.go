package poolagent

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/x/id"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/poolassets"
	"github.com/discobox-ai/discobox/pkg/poolauth"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/pprofserve"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/pkg/wire"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/buildkitagent"
	poolbundle "github.com/discobox-ai/discobox/pool-agent/bundle"
	"github.com/discobox-ai/discobox/pool-agent/childproc"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/handover"
	"github.com/discobox-ai/discobox/pool-agent/pooltelemetry"
	"github.com/discobox-ai/discobox/pool-agent/poolunits"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	poolserver "github.com/discobox-ai/discobox/pool-agent/server"
	agentsystemd "github.com/discobox-ai/discobox/pool-agent/systemd"
)

// RunProxy runs the pool-scoped proxy server. It is the entrypoint for the
// proxy systemd unit inside the pool container.
func RunProxy(ctx context.Context, logger *slog.Logger) error {
	return proxyagent.RunProxy(ctx, layout.Container(), logger)
}

// RunAgent registers the pool, marks it ready, and serves the pool-agent HTTP
// endpoints over the sandbox runtime its bootstrap names.
func RunAgent(ctx context.Context, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	bootstrap, err := Load()
	if err != nil {
		return err
	}
	// Refused before anything is written: a bootstrap naming a runtime this
	// agent cannot compose must not leave a proxy configured for a pool that
	// never comes up.
	if err := bootstrap.Validate(); err != nil {
		return err
	}
	// Asked for before anything slow: a drain asked of this agent before is
	// lost, since Go ignores the signal it is until it is asked for. A drain
	// is taken only with this agent's draining mark held: one it cannot mark
	// is refused, and the agent serves on.
	drain := handover.DrainRequested(ctx, layout.Container().System(handover.AgentDraining), func(err error) {
		logger.Warn("pool agent refused a drain it could not mark; it serves on", "error", err)
	})
	defer drain.Release()
	drainRequested := drain.Requested()
	// The sockets systemd holds for the pool, when it runs this agent in a
	// slot (poolunits): the agent serves them rather than binding its own, so
	// a new agent beside it can serve them too (ADR 26-11-26-536 §4).
	sockets, err := handover.Listeners()
	if err != nil {
		return err
	}
	runtimeKind := bootstrap.EffectiveRuntime()
	// This agent runs in the pool container, or as root on a pool machine on
	// the same paths, so its state is the container's (ADR 0144 §1, ADR
	// 26-10-23-551 §1).
	root := layout.Container()
	// A pool container's state trees are made by its driver, a pool VM's by
	// its storage unit; a pool machine's by nothing else, so they are made
	// here, at their modes, before any writer below can make one of them
	// first at its own.
	if runtimeKind == RuntimeMachine {
		if err := root.PreparePoolTrees(bootstrap.ProjectID, bootstrap.PoolID); err != nil {
			return err
		}
	}
	// Publish the host-mount prefix for the proxy systemd unit, then prepare the
	// proxy certificate bundle before the proxy unit starts so it and the
	// per-sandbox client certificates share a consistent CA without racing on
	// first-time generation.
	//
	// How the sandboxes reach this pool is settled first: the proxy unit
	// serves the tunnels of a pool reached through an edge (ADR 26-10-29-481
	// §2).
	hop, err := resolvePoolHop(bootstrap)
	if err != nil {
		return err
	}
	if err := proxyagent.WriteUnitEnvironment(root, bootstrap.HostMountPrefix, bootstrap.ControlPlaneURL, bootstrap.ProjectID, bootstrap.PoolID, hop.tunnelURL, bootstrap.Profiling); err != nil {
		return err
	}
	// Before anything builds or fetches: the rules a restart of this box
	// cleared (ADR 26-12-14-049 §6).
	if err := proxyagent.FenceDestinations(ctx, root, bootstrap.ProjectID, bootstrap.PoolID); err != nil {
		return err
	}
	bundle, err := proxyagent.PrepareBundle(root, bootstrap.ProjectID, bootstrap.PoolID)
	if err != nil {
		return err
	}
	// The proxy control key is created here for the same reason as the CA: the
	// proxy unit trusts its public half and this process signs with it, so it
	// must exist before systemd starts the unit that reads it.
	if _, err := proxyagent.PrepareControlKey(root, bootstrap.ProjectID, bootstrap.PoolID); err != nil {
		return fmt.Errorf("prepare proxy control key: %w", err)
	}
	// The pool's own services name it as the proxy's server name, which this
	// host is given here, at every start, since an image may rewrite
	// /etc/hosts at boot. Before the builder's units, which start after this.
	if err := ensurePoolName(root.System("/etc/hosts")); err != nil {
		return err
	}
	// A driver that can authenticate as this machine has an endpoint here
	// that mints its credential for any process: kept from all but the
	// engine (ADR 26-11-11-080 §9). Each unit that carries a sandbox's
	// traffic loads it again before it starts; this load fails the pool's
	// start on a machine that cannot, where it is reported.
	if runtimeKind == RuntimeMachine {
		auth, _, err := inMachineAuth(bootstrap)
		if err != nil {
			return err
		}
		if auth != nil {
			if err := fenceInMachine(ctx, auth, root.System("/proc/net/route")); err != nil {
				return err
			}
		}
	}
	// A pool whose key file holds a sentinel for its driver's key registers
	// it with its proxy now, before the proxy unit starts and reads
	// SecretsFile, so the engine's first call finds it (ADR 26-11-11-080 §9).
	var sentinel *proxyagent.EngineSentinel
	if runtimeKind == RuntimeMachine && bootstrap.KeySentinel {
		keys := provisioningKeys(poolbundle.ProvisioningKeyFile, bootstrap.Driver)
		if sentinel, err = proxyagent.NewEngineSentinel(ctx, root, bootstrap.ProjectID, bootstrap.PoolID, bootstrap.Driver, bootstrap.DriverConfig, keys); err != nil {
			return err
		}
		if err := sentinel.Register(ctx, keys); err != nil {
			// Its first use registers it.
			logger.Warn("the provisioning key's sentinel is not registered with the pool's proxy yet", "error", err)
		}
	}
	// Render the shared builder's and its registry's configuration for the
	// same reason and at the same point: both run as systemd units with a
	// clean environment, and every path they own is pool-scoped (ADR 0044).
	// Every pool runs them, a machine pool's included (ADR 26-10-27-767).
	if err := buildkitagent.Prepare(root, bootstrap.ProjectID, bootstrap.PoolID, bundle.MITMCAPath); err != nil {
		return err
	}
	// Only PID 1 in a pool container boots systemd itself; on a pool machine
	// systemd is already the init and this starts nothing.
	systemd, err := agentsystemd.StartNamespace(ctx, logger)
	if err != nil {
		return err
	}
	stopReaper := childproc.StartReaper(ctx, logger, agentsystemd.ManagedChildProcesses(systemd))
	defer stopReaper()
	defer agentsystemd.Stop(systemd)
	// The control plane URL's scheme selects the transport; nothing here knows
	// whether that is IP, VSOCK, or a Unix socket served by a guest helper.
	baseURL, controlPlaneHTTPClient, err := wire.HTTPClient(bootstrap.ControlPlaneURL, 0)
	if err != nil {
		return fmt.Errorf("resolve control plane transport: %w", err)
	}
	// From here the URL is only ever used to address requests, and the dialer
	// already fixes the peer. Keeping the transport URL would send requests to
	// "unix:///run/...sock/api/..." — a path net/http rejects, since "unix" is
	// not an HTTP scheme. The transport URL has already been consumed above, and
	// by the proxy unit's environment written before this point.
	bootstrap.ControlPlaneURL = baseURL
	client := NewHTTPClient(baseURL, WithHTTPClient(controlPlaneHTTPClient))
	// The identity key lives on the pool's durable storage, where its maker
	// had it made and recorded its public half before this agent started (ADR
	// 26-10-24-953 §4, ADR 0063): nothing registers it, and an agent with none
	// cannot be this pool.
	identity, err := LoadIdentity(root.PoolIdentityKey(bootstrap.ProjectID, bootstrap.PoolID))
	if err != nil {
		return err
	}
	logger.Info("pool identity ready", "poolID", bootstrap.PoolID, "runtime", runtimeKind)
	// The agent's own telemetry (ADR 26-12-30-975), on ctx: a draining agent
	// still serves, and still takes a change of the settings.
	measure, err := pooltelemetry.Start(ctx, pooltelemetry.Config{
		Service:      telemetry.ServicePoolAgent,
		PoolID:       bootstrap.PoolID,
		OutboundFile: root.System(pooloutbound.RuntimeFile),
		VersionFile:  root.System(poolbundle.VersionFile),
		Fetch: func(ctx context.Context) (telemetry.PoolSettings, error) {
			return client.TelemetrySettings(ctx, bootstrap.ProjectID, bootstrap.PoolID, identity.PrivateKey)
		},
		Logger: logger,
	})
	if err != nil {
		return err
	}
	defer pooltelemetry.Stop(ctx, logger, measure)

	// The agent's own listener, served once this agent is active, before the
	// first report: a pool reached over a control-plane channel cannot report
	// until the server has opened one to it (ADR 26-10-30-875 §2). The listen
	// URL's scheme selects the transport, so a VSOCK-only or socket-only pool
	// needs no special case here. It, the channel and the front are made
	// before the agent says it is ready: a standby that is ready has nothing
	// left that can fail before it serves, so the agent before it is told to
	// drain only once this one can take over (ADR 26-11-26-536 §4).
	listener, ok := sockets[poolunits.IngressSocket]
	if !ok {
		if listener, err = wire.Listen(bootstrap.AgentListenURL); err != nil {
			return fmt.Errorf("listen on pool-agent endpoint %q: %w", bootstrap.AgentListenURL, err)
		}
	}
	defer func() { _ = listener.Close() }()
	channel, channelListener, err := prepareControlPlaneChannel(logger, bootstrap, identity, sockets[poolunits.ControlPlaneSocket])
	if err != nil {
		return err
	}
	front, err := poolserver.NewFront(logger, listener, poolserver.Identity{ProjectID: bootstrap.ProjectID, PoolID: bootstrap.PoolID}, bootstrap.ControlPlaneKey, channelHandler(channel))
	if err != nil {
		return err
	}
	// On a pool machine the agent is a unit the proxy's is ordered after, and
	// this is the start systemd waits for: the proxy's environment, CA and
	// control key are all written (ADR 26-10-23-551 §1). Anywhere else nothing
	// is listening, and it does nothing.
	if err := agentsystemd.NotifyReady(); err != nil {
		return fmt.Errorf("tell systemd the agent has started: %w", err)
	}
	_ = agentsystemd.NotifyStatus(handover.StatusStandby)
	// One agent of a pool accepts at a time (ADR 26-11-26-536 §3). This one
	// is prepared; it waits here, accepting nothing, for the agent before it,
	// if one is draining, to stop accepting.
	active, tookOver, err := becomeActive(ctx, logger, root)
	if err != nil {
		return err
	}
	defer func() { _ = active.Release() }()
	if err := proxyagent.UpgradeStoredPolicies(root, bootstrap.ProjectID, bootstrap.PoolID); err != nil {
		return fmt.Errorf("upgrade stored proxy policies: %w", err)
	}
	// The agent's own profiling listener, on a pool that asked for one (ADR
	// 26-11-24-418 §2), held by the active agent alone: its address and token
	// file are fixed, so an agent taking over binds them only once this one
	// has let go, which it does before it lets go of the active lock (ADR
	// 26-11-26-536 §3: a draining agent accepts nothing new).
	_, stopPprof, err := pprofserve.Start(ctx, agentPprofConfig(root, bootstrap))
	if err != nil {
		return err
	}
	defer stopPprof()

	if channel != nil {
		serveControlPlaneSocket(ctx, logger, channel, channelListener)
	}
	front.Start()
	// What runs once per pool runs in the active agent alone: a drain ends it
	// while what was accepted is still served.
	loops := untilDrained(ctx, drainRequested)
	lifecycle := Lifecycle{
		Drain:   drainRequested,
		Sockets: sockets,
		StoppedAccepting: func() {
			if channelListener != nil {
				_ = channelListener.Close()
			}
			// Its profiling listener and token go before the active lock,
			// so the agent taking over can bind them.
			stopPprof()
			// The draining mark (drain) is held until this process exits,
			// from before the agent taking over can accept: it sweeps
			// nothing this one still holds until then (sweepsAfterDrain).
			_ = active.Release()
			_ = agentsystemd.NotifyStatus(handover.StatusDraining)
			logger.Info("pool agent stopped accepting; the agent that took over serves what arrives")
			if channel != nil {
				go func() {
					wait, cancel := context.WithTimeout(ctx, channelHandOver)
					defer cancel()
					channel.Drain(wait)
				}()
			}
		},
	}
	if channel != nil && !tookOver {
		if err := awaitControlPlaneChannel(ctx, logger, channel); err != nil {
			return err
		}
	}

	// A machine pool's sandboxes are machines of its own engine (ADR
	// 26-10-23-551 §3), opened before the first report: the pool's status is
	// its driver's.
	status := dockerPoolStatus()
	// The pool's Git cache, made before the first report: the runtime uses
	// it, and every report says whether it keeps its refs packed.
	gitCache := gitcache.New(root.PoolGitCache(bootstrap.ProjectID, bootstrap.PoolID))
	var machines *engine.Engine
	var sandboxEdge *poolEdge
	if runtimeKind == RuntimeMachine {
		if machines, err = openMachineEngine(root, bootstrap, poolbundle.ProvisioningKeyFile, sentinel); err != nil {
			return err
		}
		// Refused before the first report: a pool whose sandboxes could
		// reach around its proxy must never be scheduled (ADR 26-10-29-481
		// §4).
		capabilities := machines.Driver.Capabilities()
		var fencing sandboxruntime.Fencing
		if fencing, err = sandboxruntime.PoolFencing(bootstrap.Driver, capabilities); err != nil {
			return err
		}
		if hop, err = hop.fencedBy(bootstrap.Driver, fencing); err != nil {
			return err
		}
		status = machinePoolStatus(bootstrap.Driver, capabilities, fencing, hop.form, bootstrap.HostedMaxMachines())
		if sandboxEdge = sandboxPoolEdge(hop, capabilities); sandboxEdge != nil {
			status.sandboxEdge = sandboxEdge
			go sandboxEdge.watch(loops)
		}
	}

	// A first report the control plane refuses is a pool whose key it does
	// not hold — a restored database, a recreated pool row — which the
	// pool's maker mends by enrolling the box again, as a repair does; this
	// agent fails its start and systemd tries it again.
	//
	// An agent that took over from one draining makes it once the server has
	// dialed it a channel, which it does once the draining agent closes its
	// own; meanwhile it serves (serveTakingOver).
	firstReport := func() error {
		if channel != nil && tookOver {
			// loops: a drain ends the wait, rather than holding the
			// report for its bound.
			if err := awaitControlPlaneChannel(loops, logger, channel); err != nil {
				return err
			}
		}
		if err := startStatusReporter(loops, logger, root, bootstrap, identity, client, status, gitCache, filesystemUsage, statusReportInterval); err != nil {
			return err
		}
		startResolveTokenRefresher(loops, logger, root, bootstrap, identity)
		return nil
	}
	if !tookOver {
		if err := firstReport(); err != nil {
			return err
		}
	}

	// The bundles its sandboxes are pinned to, fetched from the control plane
	// as this pool and over the transport its URL names (ADR 26-10-16-423 §13).
	assetClient := &poolassets.Client{
		BaseURL:   baseURL,
		HTTP:      controlPlaneHTTPClient,
		ProjectID: bootstrap.ProjectID,
		PoolID:    bootstrap.PoolID,
		Key:       identity.PrivateKey,
	}
	assets := assetcache.New(assetcache.Config{
		Dir:       filepath.Join(root.PoolBuild(bootstrap.ProjectID, bootstrap.PoolID), "assets"),
		Sandboxes: root.PoolSandboxes(bootstrap.ProjectID, bootstrap.PoolID),
		Snapshots: root.PoolSnapshots(bootstrap.ProjectID, bootstrap.PoolID),
		Fetch:     assetClient.Fetch,
	})
	// The proxy's control client, built once: the runtime purges a deleted
	// sandbox's audit trail through it (ADR 26-11-14-896 §5), and Serve
	// relays audit reads through it. It reads the key PrepareControlKey made
	// or repaired above, so a key it cannot read fails the start as that
	// would have: a pool that could not purge would confirm deletes that
	// left the sandbox's recorded traffic behind.
	audit, err := proxyagent.NewAuditClient(root, bootstrap.ProjectID, bootstrap.PoolID)
	if err != nil {
		return fmt.Errorf("proxy audit client: %w", err)
	}
	var runtime sandboxruntime.Runtime
	if machines != nil {
		if runtime, err = newMachineSandboxRuntime(root, bootstrap, hop, machines, sandboxEdge, identity.PrivateKey, assets, client, audit, gitCache); err != nil {
			return err
		}
	} else {
		docker, err := newDockerSandboxRuntime(root, bootstrap, hop, identity.PrivateKey, assets, client, audit, gitCache)
		if err != nil {
			return err
		}
		// Image reclamation is the Docker pool's alone: the images are its
		// daemon's, and a runtime that boots no OCI image has none to reclaim
		// (ADR 0040).
		go sweepsAfterDrain(loops, logger, root, func() { docker.WatchImages(loops, logger) })
		runtime = docker
	}
	// One call for either runtime: the first report is made once, here or
	// before (firstReport).
	// It says it is active only now, with everything it serves with built:
	// one that fails before this never says so, and the apply that started
	// it stops it while the slot before it has not begun to drain, or leaves
	// it to systemd's restarts while that slot drains (poolunits).
	_ = agentsystemd.NotifyStatus(handover.StatusActive)
	return serveTakingOver(ctx, tookOver, drainRequested, firstReport, func(ctx context.Context) error {
		return Serve(ctx, logger, root, bootstrap, identity, runtime, client, assets, front, audit, lifecycle, measure)
	})
}

// newDockerSandboxRuntime is this pool's runtime: sandboxes as containers on
// the Docker daemon beside the agent, with pool state under root.
//
// The pool's identity key signs the runtime-config documents it delivers, which
// is why the runtime is built only once the key is known to be this pool's.
// Its asset cache is where the agent layer it places in a delivered sandbox
// comes from.
func newDockerSandboxRuntime(root layout.Root, bootstrap Bootstrap, hop poolHop, identityKey ed25519.PrivateKey, assets *assetcache.Cache, client *HTTPClient, audit sandboxruntime.AuditPurger, gitCache *gitcache.Store) (*sandboxruntime.DockerSandboxRuntime, error) {
	idleTimeout, err := sandboxruntime.ConfiguredSandboxIdleTimeout()
	if err != nil {
		return nil, err
	}
	return sandboxruntime.NewDockerSandboxRuntime(sandboxruntime.DockerSandboxRuntimeConfig{
		GetRuntimeIntent: func(ctx context.Context, id string, known int64) (sandboxconfig.PublishedSandboxRuntime, error) {
			return client.GetRuntimeIntent(ctx, bootstrap.ProjectID, bootstrap.PoolID, identityKey, id, known)
		},
		CompleteSuspend: func(ctx context.Context, id, requestID string, epoch int64) error {
			return client.CompleteSuspend(ctx, bootstrap.ProjectID, bootstrap.PoolID, identityKey, id, requestID, epoch)
		},
		AuthorizeStart: func(ctx context.Context, id string, epoch int64) error {
			return client.AuthorizeStart(ctx, bootstrap.ProjectID, bootstrap.PoolID, identityKey, id, epoch)
		},
		PoolEndpoints:         hop.endpoints,
		AgentTLS:              hop.agentTLS,
		ProjectID:             bootstrap.ProjectID,
		PoolID:                bootstrap.PoolID,
		ControlPlanePublicKey: bootstrap.ControlPlaneKey,
		Root:                  root,
		HostStateRoot:         bootstrap.HostStateRoot,
		SandboxIdleTimeout:    idleTimeout,
		IdentityKey:           identityKey,
		SharedMemoryBytes:     sandboxSharedMemoryBytes(poolCgroupRoot),
		Platform:              bootstrap.HostedPlatform(),
		SandboxBaseImage:      os.Getenv(sandboxruntime.EnvSandboxBaseImage),
		AgentLayers:           assets,
		Audit:                 audit,
		GitCache:              gitCache,
		DedicatedDaemon:       bootstrap.DedicatedDaemon,
	})
}

const (
	resolveTokenTTL     = 30 * time.Minute
	resolveTokenRefresh = 20 * time.Minute
	// resolveTokenCheck is how often the refresher reads the wall clock to see
	// whether the token is due. It bounds how long after the machine wakes, or
	// its clock is stepped, the proxy unit holds a token the control plane
	// refuses, and how soon a failed write is tried again.
	resolveTokenCheck = 5 * time.Second
)

const (
	// statusReportInterval paces the pool's status heartbeat.
	statusReportInterval = 30 * time.Second
	// statusReportTimeout bounds one report. The control-plane client is built
	// without a timeout, so an unbounded report against a wedged control plane
	// would stall every later beat and silently strand the pool.
	statusReportTimeout = 15 * time.Second
)

// poolStatus is what a pool's composition says of itself on every status
// report: whether it can be scheduled, the kind of image it runs, the runtime
// condition saying what runs its sandboxes, and whether its own host's CPU and
// memory are its capacity.
type poolStatus struct {
	schedulable bool
	imageKind   platform.ImageKind
	runtime     map[string]any
	// hostCapacity reports the agent's own CPU and memory as the pool's: its
	// sandboxes are containers on this host. A machine pool's run on its
	// driver, and reports none of the pool machine's.
	hostCapacity bool
	// sandboxEdge is the edge a machine pool's sandboxes are handed a
	// credential for, whose verdict each report carries as its sandboxEdge
	// condition (ADR 26-12-01-339 §4); nil on any other pool.
	sandboxEdge *poolEdge
}

// dockerPoolStatus is a Docker pool's: its sandboxes are containers on the
// agent's own host, so it runs OCI images (ADR 26-10-09-106 §4) and its
// capacity is the host's.
func dockerPoolStatus() poolStatus {
	return poolStatus{schedulable: true, imageKind: platform.OCI, hostCapacity: true}
}

// startStatusReporter reports this pool's scheduling status and capacity to the
// control plane: once synchronously, so a pool that cannot mark itself ready
// fails its boot loudly, then on statusReportInterval for as long as the agent
// runs.
//
// The repeat is not merely a liveness signal. Ready/Schedulable are
// agent-reported fields that the control plane clears on its own whenever a
// reconcile fails (see the server's pool reconciler), and nothing there ever
// sets them back. A pool that reported ready only at boot therefore stayed
// unschedulable until its agent restarted, with every sandbox route under it
// answering 409. Re-reporting makes readiness self-healing, and keeps the
// pool's last-seen timestamp fresh enough to distinguish a live pool from an
// agent that died.
//
// Capacity is measured per report rather than captured at boot, so what the
// control plane shows is current free space rather than whatever was free when
// the pool started. Nothing places against it (ADR 0029 §2).
//
// What the agent checks of its own host is reported as typed health
// conditions (ADR 26-11-26-003), each with its own status and message, and
// the pool's schedulable flag is derived from them here, never on the
// server. Two are checked on every report: the host can write its disk
// (`host`; ADR 26-12-01-798 §4), and its disk is not nearly full (`disk`,
// measureDisk: statfs in production). A host that cannot write has failed:
// the pool is unschedulable and degraded, and the server repairs it. A
// nearly full disk holds the pool: unschedulable until space is freed, and
// not degraded, since nothing is broken. Either way the pool stays ready, so
// the boxes already on it can still be reached. A third, `gitCache`, says
// whether gitCache keeps its refs packed: a cache that keeps failing to is
// impaired, which is reported and holds nothing (ADR 26-12-10-928).
func startStatusReporter(ctx context.Context, logger *slog.Logger, root layout.Root, bootstrap Bootstrap, identity *Identity, client StatusClient, status poolStatus, gitCache *gitcache.Store, measureDisk func(path string) (FilesystemUsage, bool), interval time.Duration) error {
	conditions := map[string]any{
		"agent": map[string]any{
			"version": "dev",
			"status":  "ready",
		},
	}
	if status.runtime != nil {
		conditions["runtime"] = status.runtime
	}
	// The host's own disk is checked by a write, on every report, where the
	// agent keeps its state and where its project's data is (ADR
	// 26-12-01-798 §4).
	host := newHostCheck(bootstrap.PoolID, root.Dir(), root.ProjectData(bootstrap.ProjectID))
	// health keeps each condition's status across reports, so its since is
	// when the status last changed and the log says when it changes rather
	// than on every beat. Reports run one at a time.
	health := healthTracker{logger: logger, poolID: bootstrap.PoolID}
	// first marks the report sent at start, and only it (ADR 26-11-15-602
	// §2): a first report that fails fails the start, so this process
	// sends at most one that is accepted.
	report := func(ctx context.Context, first bool) error {
		// Checked before the report's own bound starts, which the host
		// check does not share.
		now := time.Now()
		hostCondition := host.condition(now)
		ctx, cancel := context.WithTimeout(ctx, statusReportTimeout)
		defer cancel()
		// Stat this project's own data tree. Its parent belongs to the pool
		// container's root filesystem and would report the wrong backing
		// filesystem.
		usage, measured := measureDisk(root.ProjectData(bootstrap.ProjectID))
		// A pool whose capacity is its host's runs its boxes as containers
		// here, so their trees are on this disk.
		diskCondition, diskFigures := diskCondition(usage, measured, status.hostCapacity)
		healthConditions := health.observe(now, hostCondition, diskCondition, gitCacheCondition(gitCache.PackFailures()))
		reported := maps.Clone(conditions)
		if status.sandboxEdge != nil {
			if edge := status.sandboxEdge.condition(); edge != nil {
				reported["sandboxEdge"] = edge
			}
		}
		if diskFigures != nil {
			reported["disk"] = diskFigures
		}
		var freeBytes int64
		if measured {
			freeBytes = usage.FreeBytes
		}
		var cpus float64
		var memory int64
		if status.hostCapacity {
			cpus, memory = availableCPUVCPUs(), availableMemoryBytes()
		}
		return client.UpdatePoolStatus(ctx, StatusRequest{
			ControlPlaneURL:       bootstrap.ControlPlaneURL,
			ProjectID:             bootstrap.ProjectID,
			PoolID:                bootstrap.PoolID,
			PrivateKey:            identity.PrivateKey,
			Platform:              bootstrap.HostedPlatform(),
			ImageKind:             status.imageKind,
			SentinelGrants:        true,
			SentinelGenerations:   true,
			SentinelBodyPlaces:    true,
			SourceDefaultBranch:   true,
			SourceSSH:             true,
			SentinelSSH:           true,
			PoolSyncListAge:       true,
			UsageRoutes:           true,
			DestinationRules:      true,
			SentinelWebSocket:     true,
			SentinelGit:           true,
			SentinelFormPlaces:    true,
			SentinelStrictMethods: true,
			SecretMetadata:        true,
			SignIns:               true,
			WakeStarts:            true,
			SentinelGrantMarks:    true,
			FirstReport:           first,
			Ready:                 true,
			Schedulable:           status.schedulable && len(poolhealth.Unhealthy(healthConditions)) == 0,
			Degraded:              !hostCondition.Healthy(),
			HealthConditions:      healthConditions,
			AvailableCPUVCPUs:     cpus,
			AvailableMemoryBytes:  memory,
			// The space an unprivileged writer can still use, for display:
			// nothing places against it (ADR 0029 §2), and the disk check
			// above reads its own measurement. What the pool holds, broken
			// down by sandbox, rides the resource report instead (ADR 0071).
			AvailableStorageBytes: freeBytes,
			Conditions:            reported,
		})
	}
	if err := report(ctx, true); err != nil {
		return err
	}
	logger.Info("pool marked ready", "poolID", bootstrap.PoolID)

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// A failed beat is transient by assumption: the next tick
				// re-reports, and that retry is exactly what recovers a pool
				// whose readiness was cleared while the control plane was down.
				if err := report(ctx, false); err != nil && ctx.Err() == nil {
					logger.Warn("report pool status", "poolID", bootstrap.PoolID, "error", err)
				}
			}
		}
	}()
	return nil
}

// startResolveTokenRefresher mints the scoped token the proxy unit uses and
// writes it, with the control-plane URL, to this pool's own resolve-context
// file, refreshing it before expiry.
//
// It carries four scopes. The proxy unit does three things on a sandbox's
// behalf: resolve sentinels it sees in traffic, broker agent credential
// requests (ADR 0031), and forward the sandbox's calls to the discobox API
// (ADR 0140). The fourth, telemetry:read, is for the unit itself: it reads the
// pool's telemetry settings, the collector's credential included (ADR
// 26-12-30-975 §2). They stay separate scopes so a future split of those
// roles across processes is a change of who holds which token, not a change of
// what a token means.
//
// The token's expiry is a wall-clock time the control plane checks, so its age
// is read off the wall clock too, every resolveTokenCheck, and never timed by a
// ticker's period. A ticker runs on the monotonic clock, which stands still
// while the machine is suspended (a laptop's sleep, or the Mac under a vz
// pool's VM): timed by one, a token that lapsed across a nap was kept for up to
// resolveTokenRefresh of waking time, and every resolve in that window was
// refused (#1282).
func startResolveTokenRefresher(ctx context.Context, logger *slog.Logger, root layout.Root, bootstrap Bootstrap, identity *Identity) {
	write := func() error {
		token, err := poolauth.CreateTokenWithTTL(identity.PrivateKey, poolauth.Claims{
			ProjectID: bootstrap.ProjectID,
			PoolID:    bootstrap.PoolID,
			Scopes:    []string{poolauth.ScopeSecretResolve, poolauth.ScopeCredentialBroker, poolauth.ScopeSandboxForward, poolauth.ScopeTelemetryRead},
		}, resolveTokenTTL)
		if err != nil {
			return err
		}
		return proxyagent.WriteResolveContext(root, bootstrap.ProjectID, bootstrap.PoolID, bootstrap.ControlPlaneURL, token)
	}
	// minted is when the token on disk was minted, by the wall clock: the
	// zero time until one is written. A failed write leaves it as it was, so
	// the token stays due and the write is tried again at the next check.
	var minted time.Time
	mint := func(now time.Time) {
		if err := write(); err != nil {
			logger.Warn("write proxy resolve token", "error", err)
			return
		}
		if !minted.IsZero() && now.Sub(minted) >= resolveTokenTTL {
			// The token on disk had expired: the machine slept, or its clock
			// was stepped forward. Resolves were refused until now.
			logger.Info("replaced an expired proxy resolve token", "minted", minted, "expiredFor", now.Sub(minted)-resolveTokenTTL)
		}
		minted = now
	}
	// Round(0) strips the monotonic reading, so every age below is measured
	// on the wall clock.
	mint(time.Now().Round(0))
	go func() {
		ticker := time.NewTicker(resolveTokenCheck)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if now := time.Now().Round(0); resolveTokenDue(minted, now) {
					mint(now)
				}
			}
		}
	}()
}

// resolveTokenDue reports whether the resolve token minted at minted needs
// replacing at now, both wall-clock times: none has been written, it is
// resolveTokenRefresh old, or it was minted in what is now the future, a clock
// stepped back since, which leaves its expiry further off than its TTL says.
func resolveTokenDue(minted, now time.Time) bool {
	if minted.IsZero() {
		return true
	}
	age := now.Sub(minted)
	return age < 0 || age >= resolveTokenRefresh
}

// ExecSystemdChildIfRequested starts the child systemd process when requested by the systemd helper.
func ExecSystemdChildIfRequested() error {
	return agentsystemd.ExecSystemdChildIfRequested()
}

// Serve runs the pool's sandbox runtime loops and serves the pool-agent HTTP
// endpoints, over pool state under root, until ctx ends. It knows the runtime
// only as sandboxruntime.Runtime; what kind it is, and anything only that kind
// needs, is the caller's.
//
// measure takes the spans and metrics of the API calls it serves.
//
// A nil reporter runs no loop that reports to the control plane: no state
// channel, tree reaper, status poll or resource report. A nil assets serves
// no assets.discobox.internal.
func Serve(ctx context.Context, logger *slog.Logger, root layout.Root, bootstrap Bootstrap, identity *Identity, runtime sandboxruntime.Runtime, reporter SandboxStateClient, assets *assetcache.Cache, front *poolserver.Front, audit poolserver.AuditReader, lifecycle Lifecycle, measure *telemetry.Pool) error {
	// The loops are this pool's alone, so they end once it drains; what the
	// listeners accepted is still served, on ctx.
	serving := ctx
	ctx = untilDrained(ctx, lifecycle.Drain)
	// Nil where nothing reports to the control plane.
	var poller *sandboxAgentStatusPoller
	if reporter != nil {
		if identity == nil {
			return errors.New("the pool's identity is required for sandbox state reporting")
		}
		// One boot ID per agent process, and a sequence within it. The control
		// plane uses the pair to drop a delayed delta that would otherwise
		// overwrite a newer complete sync (ADR 0017 §10).
		bootID := id.NewString(id.PrefixPoolAgentBoot)
		var sequence atomic.Int64
		// reporter's concrete client (HTTPClient in production) also implements
		// SandboxAgentStatusClient; test doubles that only implement
		// SandboxStateClient simply skip starting the poller.
		if statusClient, ok := reporter.(SandboxAgentStatusClient); ok {
			poller = startSandboxAgentStatusPoller(ctx, logger, bootstrap, identity, runtime, statusClient)
		}
		go runtime.WatchSandboxStates(ctx, logger, func(reportCtx context.Context, batch sandboxruntime.SandboxStateBatch) error {
			states := make([]SandboxState, 0, len(batch.States))
			for _, observed := range batch.States {
				// A sandbox seen starting or stopping has its status waited on
				// from that moment, not from the next status tick
				// (ADR 26-11-03-815 §3). A machine state poll can also
				// observe a transition on the tick that sends a complete sync.
				if !batch.Complete || observed.Transition {
					poller.sandboxStateChanged(ctx, observed.SandboxID, observed.State)
				}
				states = append(states, SandboxState{
					SandboxID:   observed.SandboxID,
					State:       observed.State,
					Error:       observed.Error,
					StartedFrom: sandboxStartedFrom(observed.StartedFrom),
				})
			}
			if err := reporter.ReportSandboxStates(reportCtx, SandboxStateRequest{
				ControlPlaneURL: bootstrap.ControlPlaneURL,
				ProjectID:       bootstrap.ProjectID,
				PoolID:          bootstrap.PoolID,
				PrivateKey:      identity.PrivateKey,
				BootID:          bootID,
				Sequence:        sequence.Add(1),
				ReportedAt:      batch.ReportedAt,
				Complete:        batch.Complete,
				States:          states,
				Unread:          batch.Unread,
			}); err != nil {
				return err
			}
			poller.statesAccepted(states, batch.Complete)
			return nil
		})
		// Provisioning progress rides the same channel, reported by whoever is
		// doing the work rather than derived from what the runtime observes, so it
		// is a sink to hold rather than a stream to watch (ADR 0039). It shares
		// the boot id and sequence, so the control plane orders progress and
		// state against each other exactly as it already orders state.
		go runtime.WatchSandboxProgress(ctx, func(reportCtx context.Context, observed sandboxruntime.SandboxProgressObservation) error {
			progress := SandboxProgress{SandboxID: observed.SandboxID, Phase: observed.Phase}
			if observed.Pull != nil {
				progress.Pull = &SandboxPullProgress{
					Image:          observed.Pull.Image,
					Layers:         observed.Pull.Layers,
					LayersComplete: observed.Pull.LayersComplete,
					Current:        observed.Pull.Current,
					Total:          observed.Pull.Total,
					Done:           observed.Pull.Done,
				}
			}
			if observed.Clone != nil {
				progress.Clone = &SandboxCloneProgress{
					Source:       observed.Clone.Source,
					Stage:        observed.Clone.Stage,
					Objects:      observed.Clone.Objects,
					ObjectsTotal: observed.Clone.ObjectsTotal,
					Bytes:        observed.Clone.Bytes,
				}
			}
			return reporter.ReportSandboxStates(reportCtx, SandboxStateRequest{
				ControlPlaneURL: bootstrap.ControlPlaneURL,
				ProjectID:       bootstrap.ProjectID,
				PoolID:          bootstrap.PoolID,
				PrivateKey:      identity.PrivateKey,
				BootID:          bootID,
				Sequence:        sequence.Add(1),
				ReportedAt:      time.Now().UTC(),
				// A progress report carries no state observation, so States is
				// empty and Complete is false: a complete sync's "every sandbox
				// I host" claim is about States, and marking this one complete
				// would read as "this pool hosts nothing".
				States:   []SandboxState{},
				Progress: []SandboxProgress{progress},
			})
		})
		// The control plane, not this pool, decides which sandboxes exist, so the
		// tree reaper runs only where it can be asked (ADR 26-10-01-876). An agent
		// with no channel to it reaps no sandbox tree.
		go sweepsAfterDrain(ctx, logger, root, func() {
			runtime.WatchSandboxVolumes(ctx, logger, func(listCtx context.Context) ([]string, error) {
				return reporter.ListHeldSandboxes(listCtx, HeldSandboxesRequest{
					ControlPlaneURL: bootstrap.ControlPlaneURL,
					ProjectID:       bootstrap.ProjectID,
					PoolID:          bootstrap.PoolID,
					PrivateKey:      identity.PrivateKey,
				})
			})
		})
		if poller != nil {
			// The resource reporter reads the counters that poll already
			// collected rather than polling every sandbox a second time, so it
			// only runs where the poller does (ADR 0071 resource accounting §2).
			if resourceClient, ok := reporter.(PoolResourceClient); ok {
				startPoolResourceReporter(ctx, logger, root, bootstrap, identity, runtime, poller, resourceClient, audit)
			}
		}
	}
	go sweepsAfterDrain(ctx, logger, root, func() { runtime.WatchProxyMaterial(ctx, logger) })
	// The git-origins route verifies the tokens this pool issues its sandboxes
	// against its own identity key (ADR 0126 §4).
	var sandboxTokenKey ed25519.PublicKey
	if identity != nil {
		// An ed25519.PrivateKey's public half is always an ed25519.PublicKey.
		sandboxTokenKey, _ = identity.PrivateKey.Public().(ed25519.PublicKey)
	}
	// The sandboxes' own fetches of their origins arrive through the pool
	// proxy, on loopback (ADR 26-10-08-561). Without the pool's key there is
	// no token to accept, so nothing listens.
	var originListener net.Listener
	var err error
	if sandboxTokenKey != nil {
		var ok bool
		if originListener, ok = lifecycle.Sockets[poolunits.OriginsSocket]; !ok {
			var listenConfig net.ListenConfig
			if originListener, err = listenConfig.Listen(ctx, "tcp", proxyagent.OriginsListenAddress); err != nil {
				return fmt.Errorf("listen for sandbox origins on %s: %w", proxyagent.OriginsListenAddress, err)
			}
		}
		defer func() { _ = originListener.Close() }()
	}
	// The sandboxes' fetches of their bundles arrive through the pool proxy
	// too, on a socket of their own that no box can name (ADR 26-10-16-423
	// §13, proxyagent.AssetsHost).
	var assetListener net.Listener
	var assetHandler http.Handler
	if assets != nil {
		socket := root.ProxyAssetsSocket(bootstrap.ProjectID, bootstrap.PoolID)
		var ok bool
		if assetListener, ok = lifecycle.Sockets[poolunits.AssetsSocket]; !ok {
			if assetListener, err = listenProxySocket(socket); err != nil {
				return fmt.Errorf("listen for sandbox assets on %s: %w", socket, err)
			}
		}
		defer func() { _ = assetListener.Close() }()
		assetHandler = assets.Handler()
		go sweepsAfterDrain(ctx, logger, root, func() { assets.StartSweeping(ctx, logger) })
	}
	// A machine pool reached only through an edge is reached at this
	// listener alone, so its sandboxes' tunnels arrive here too (ADR
	// 26-10-29-481 §2).
	var tunnels http.Handler
	if bootstrap.reachedThroughEdge() {
		tunnels = proxyagent.TunnelForwarder()
	}
	return poolserver.Serve(serving, logger, poolserver.Config{
		Identity: poolserver.Identity{
			ProjectID: bootstrap.ProjectID,
			PoolID:    bootstrap.PoolID,
		},
		Registration:          serverRegistration(identity),
		Runtime:               runtime,
		MetaEdited:            poller.metaEdited,
		Audit:                 audit,
		ControlPlanePublicKey: bootstrap.ControlPlaneKey,
		SandboxTokenKey:       sandboxTokenKey,
		Front:                 front,
		OriginListener:        originListener,
		AssetListener:         assetListener,
		Assets:                assetHandler,
		Tunnels:               tunnels,
		Drain:                 lifecycle.Drain,
		StoppedAccepting:      lifecycle.StoppedAccepting,
		Pprof:                 pprofTargets(root, bootstrap),
		TracerProvider:        measure.TracerProvider(),
		MeterProvider:         measure.MeterProvider(),
	})
}

// pprofTargets is where each of the pool's processes serves its profiles, on
// a pool with profiling on, for the relay; nothing on one with it off.
func pprofTargets(root layout.Root, bootstrap Bootstrap) map[string]poolserver.PprofTarget {
	if !bootstrap.Profiling {
		return nil
	}
	targets := map[string]poolserver.PprofTarget{}
	for _, process := range []string{proxyagent.PprofAgent, proxyagent.PprofProxy, proxyagent.PprofMediator} {
		address, _ := proxyagent.PprofAddress(process)
		targets[process] = poolserver.PprofTarget{Address: address, TokenFile: root.PoolPprofToken(bootstrap.ProjectID, bootstrap.PoolID, process)}
	}
	return targets
}

func serverRegistration(identity *Identity) *poolserver.Registration {
	if identity == nil {
		return nil
	}
	return &poolserver.Registration{PublicKey: identity.PublicKey}
}

func availableCPUVCPUs() float64 {
	return float64(runtime.NumCPU())
}

// totalMemoryBytes is how much memory the host has, which is what a usage
// figure is read against. It is the denominator to availableMemoryBytes's
// remainder.
func totalMemoryBytes() int64 {
	return meminfoBytes("MemTotal:")
}

// sandboxSharedMemoryBytes is the /dev/shm every sandbox gets: half the memory
// the pool can use, which is what the kernel sizes a tmpfs at by default and so
// what /dev/shm is on an ordinary Linux machine. What the pool can use is its
// container's cgroup limit when it has one, and the host's memory otherwise. The
// size is a cap on the tmpfs, not memory set aside, so every sandbox gets the
// same half rather than a share of it. Zero when neither is known, which leaves
// Docker's default.
func sandboxSharedMemoryBytes(cgroupRoot string) int64 {
	memory := totalMemoryBytes()
	if limit, ok := readCgroupInt(filepath.Join(cgroupRoot, "memory.max")); ok && limit > 0 && (memory <= 0 || limit < memory) {
		memory = limit
	}
	if memory <= 0 {
		return 0
	}
	return memory / 2
}

func availableMemoryBytes() int64 {
	return meminfoBytes("MemAvailable:")
}

func meminfoBytes(key string) int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == key {
			kib, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0
			}
			return kib * 1024
		}
	}
	return 0
}

// RunBuildkitMediator serves the pool's BuildKit mediator, and the registry
// front beside it. It is the entrypoint for the mediator systemd unit inside
// the pool container.
//
// The mediator is the only route from a sandbox to buildkitd, and it
// terminates mTLS with the same certificate bundle the proxy uses, so a build
// is attributed to the sandbox whose client certificate opened the connection
// (ADR 0044 decision 2). The front is the only route from a sandbox to the
// registry those builds push to, as the sandbox the proxy names (ADR
// 26-10-29-160 §2); the two are the builder's, and stand and fall with it.
func RunBuildkitMediator(ctx context.Context, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	projectID := strings.TrimSpace(os.Getenv("DISCOBOX_PROJECT_ID"))
	poolID := strings.TrimSpace(os.Getenv("DISCOBOX_POOL_ID"))
	if projectID == "" || poolID == "" {
		return fmt.Errorf("mediator unit environment names no pool")
	}
	// The mediator's own profiling listener, which the agent's relay reaches
	// it on (ADR 26-11-24-418 §§1–2).
	pprofConfig, err := proxyagent.UnitPprofConfig(layout.Container(), projectID, poolID, proxyagent.PprofMediator, proxyagent.EnvMediatorPprofListen)
	if err != nil {
		return err
	}
	_, stopPprof, err := pprofserve.Start(ctx, pprofConfig)
	if err != nil {
		return err
	}
	defer stopPprof()
	bundle, err := proxyagent.PrepareBundle(layout.Container(), projectID, poolID)
	if err != nil {
		return fmt.Errorf("prepare mediator certificates: %w", err)
	}
	tlsConfig, err := buildkitagent.ClientTLSConfig(bundle.ServerCertPath, bundle.ServerKeyPath, bundle.MTLSCAPath)
	if err != nil {
		return err
	}
	mediator, err := buildkitagent.NewMediator(logger)
	if err != nil {
		return err
	}
	defer mediator.Close()

	// The sockets systemd holds for the mediator queue a build that arrives
	// while it restarts, rather than refusing it (ADR 26-11-26-536 §2); one
	// not passed is bound here.
	sockets, err := handover.Listeners()
	if err != nil {
		return err
	}
	listener, ok := sockets[poolunits.MediatorSocket]
	if !ok {
		var listenConfig net.ListenConfig
		if listener, err = listenConfig.Listen(ctx, "tcp", buildkitagent.MediatorListen); err != nil {
			return fmt.Errorf("listen on %s: %w", buildkitagent.MediatorListen, err)
		}
	}
	socket := layout.Container().ProxyRegistrySocket(projectID, poolID)
	frontListener, ok := sockets[poolunits.RegistryFrontSocket]
	if !ok {
		if frontListener, err = listenProxySocket(socket); err != nil {
			_ = listener.Close()
			return fmt.Errorf("listen for the registry front on %s: %w", socket, err)
		}
	}
	registryTLS, err := buildkitagent.RegistryClientTLS(layout.Container(), projectID, poolID)
	if err != nil {
		_ = listener.Close()
		_ = frontListener.Close()
		return err
	}
	front := &http.Server{
		Handler: buildkitagent.NewRegistryFront(&url.URL{Scheme: "https", Host: buildkitagent.RegistryHost},
			&http.Transport{Proxy: nil, TLSClientConfig: registryTLS, ForceAttemptHTTP2: false}, logger),
		ReadHeaderTimeout: 30 * time.Second,
	}
	frontDone := make(chan error, 1)
	go func() {
		logger.Info("registry front serving", "socket", socket)
		frontDone <- front.Serve(frontListener)
	}()
	mediatorDone := make(chan error, 1)
	go func() {
		logger.Info("buildkit mediator serving", "addr", buildkitagent.MediatorListen)
		mediatorDone <- mediator.Serve(ctx, listener, tlsConfig)
	}()
	select {
	case err := <-mediatorDone:
		_ = front.Close()
		return err
	case err := <-frontDone:
		// The mediator drains on ctx alone, so a front that stopped first takes
		// the unit down hard, and systemd brings both back.
		_ = listener.Close()
		return fmt.Errorf("registry front stopped: %w", err)
	}
}

// ensurePoolName names the pool's own host by its server name
// (proxyagent.ServerName) in hostsFile, unless a line there already does: a
// build step's forwarder dials the pool proxy by that name, which listens on
// every interface of this host. It never asks DNS: a resolver that answered
// the name would be handed every build's egress, with its sandbox's
// certificate. A pool machine's network has no alias for it; a Docker pool's
// container has one, and loopback reaches the same services.
func ensurePoolName(hostsFile string) error {
	data, err := os.ReadFile(hostsFile) //nolint:gosec // G304: the host's /etc/hosts
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("name the pool in %s: %w", hostsFile, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(strings.SplitN(line, "#", 2)[0]); len(fields) > 1 && slices.Contains(fields[1:], proxyagent.ServerName) {
			return nil
		}
	}
	f, err := os.OpenFile(hostsFile, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644) //nolint:gosec // G302: /etc/hosts is world-readable by design
	if err != nil {
		return fmt.Errorf("name the pool in %s: %w", hostsFile, err)
	}
	_, werr := fmt.Fprintf(f, "\n# The pool's own services, by the name they serve under (discobox).\n127.0.0.1 %s\n", proxyagent.ServerName)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("name the pool in %s: %w", hostsFile, werr)
	}
	return nil
}

// listenProxySocket binds a socket the pool proxy forwards a pool host to (the
// asset cache's, the registry front's), replacing one an earlier process left,
// readable and writable by root alone: the proxy unit is root, and nothing else
// in the pool has a reason to reach it.
func listenProxySocket(socket string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return nil, err
	}
	if err := os.Remove(socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	listener, err := wire.Listen(wire.UnixURL(socket))
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

// sandboxStartedFrom is the wire form of what the runtime observed.
func sandboxStartedFrom(from *sandboxruntime.StartedFrom) *SandboxStartedFrom {
	switch {
	case from == nil:
		return nil
	case from.Snapshot == "":
		return &SandboxStartedFrom{From: "base", Reason: from.Reason}
	default:
		return &SandboxStartedFrom{From: "snapshot", Snapshot: from.Snapshot}
	}
}

// agentPprofConfig is the agent's own profiling listener: its fixed loopback
// address on a pool with profiling on, and nothing otherwise.
func agentPprofConfig(root layout.Root, bootstrap Bootstrap) pprofserve.Config {
	addr := ""
	if bootstrap.Profiling {
		addr = proxyagent.PprofAgentAddress
	}
	return proxyagent.PprofConfig(root, bootstrap.ProjectID, bootstrap.PoolID, proxyagent.PprofAgent, "profiling", addr)
}
