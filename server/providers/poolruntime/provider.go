// Package poolruntime implements the generic pool-backed sandbox provider.
//
// A pool is its own runtime host (ADR-0006): one container, VM, or pod runs
// the pool agent and hosts the pool's sandboxes. This package owns sandbox
// placement gating, capacity waits, bootstrap credential minting, and
// user-sandbox operations through the pool agent API. Runtime mechanics for
// the host itself live behind the RuntimeProvider seam (the dockerworker
// engine).
package poolruntime

import (
	"net/http"

	"github.com/discobox-ai/discobox/pkg/callbudget"
	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pool-agent/createprotocol"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/sourcecache"

	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

const (
	defaultPoolCapacityWaitTimeout  = 2 * time.Minute
	defaultPoolCapacityPollInterval = time.Second
	// defaultPoolProvisionStallTimeout is how long a pool that is visibly being
	// built gets before this gives up on it.
	//
	// It is a silence budget and not a total one. The wait's own comment always
	// said it was worth its deadline "while the runtime is still on its way up",
	// but it had no way to tell that from a pool that was stuck, so it spent one
	// fixed 30s budget on both — and a cold vz pool, which fetches a VM image,
	// boots a machine, waits for Docker and pulls the pool's image, failed
	// with "no sandbox capacity" every time while all of that was working.
	//
	// The driver now stamps what it is doing as it does it, so being on the way
	// up is a thing this can observe. Generous, because the phases are stamped
	// at transitions and a VM boot is legitimately quiet between two of them;
	// safe to be generous, because a pool that has actually failed is caught by
	// settledFailure rather than by this clock.
	defaultPoolProvisionStallTimeout = 2 * time.Minute
	// defaultPoolAgentWaitCeiling bounds how long a create waits for the host
	// it was placed on to answer. Its stall clock alone cannot end the wait:
	// every reconcile of the pool stamps progress, including the periodic
	// drift scan, so a host that reconciles cleanly and still cannot be reached
	// would renew it forever. Long enough for a container recreate that pulls a
	// new sandbox base image and provisions the pool's box again.
	defaultPoolAgentWaitCeiling = 5 * time.Minute
	// poolAgentResendMaxInterval is the longest a create waits between two
	// attempts on an agent that keeps leaving it unanswered. Each attempt is a
	// driver acquire — a cloud API call, a forked command — so a host that
	// takes minutes to come back is asked a couple of dozen times rather than
	// every second.
	poolAgentResendMaxInterval = 15 * time.Second
	// defaultPoolAgentCallDeadline bounds the server's wait for a pool agent
	// to answer a write to one of its sandboxes that cannot start it: an
	// archive or a remove (ADR 26-11-24-783 §1), an update, a stop, a suspend
	// or a power-down (ADR 26-12-05-248 §1). Each takes the sandbox's power
	// lock first; an agent, or an edge in front of it, that takes the request
	// and never answers would otherwise keep the reconcile waiting, and its
	// slot on this node taken, until the server stops. sandboxSentinels and
	// sandboxProxyPolicy run four at once, so four such updates to one hung
	// pool stopped credential re-delivery to every box on the server (#2085).
	// It is longer than a healthy answer: a write's seconds, a container's
	// force-remove or stop, a tree's removal, an archive whose working-root
	// stash fits in it. A stash that does not goes on on the agent past it,
	// and the retry finds it done. One queued on the lock behind a slow start
	// is cut and sent again.
	defaultPoolAgentCallDeadline = 5 * time.Minute
	// defaultPoolAgentStartDeadline is the same bound on a call that can start
	// the sandbox: a start, a restart, an ensure-running (ADR 26-12-05-248
	// §1). A pool agent that accepted the call goes on with it past the
	// request's end (ADR 26-12-12-825), with up to its own ten minutes for each boot
	// (pool-agent machineStartTimeout), after a stop and a root upgrade, and
	// boots it twice when the placement moved; a bound shorter than that
	// would cut a slow healthy start on every retry, and the sandbox would
	// never come up.
	defaultPoolAgentStartDeadline = 30 * time.Minute
)

var (
	poolCapacityWaitTimeout   = defaultPoolCapacityWaitTimeout
	poolCapacityPollInterval  = defaultPoolCapacityPollInterval
	poolProvisionStallTimeout = defaultPoolProvisionStallTimeout
	poolAgentWaitCeiling      = defaultPoolAgentWaitCeiling
	poolAgentCallDeadline     = defaultPoolAgentCallDeadline
	poolAgentStartDeadline    = defaultPoolAgentStartDeadline
)

// PoolManager is the control-plane surface a pool provider needs.
type PoolManager = sandbox.PoolManager

// RuntimeProvider owns pool host runtime lifecycle and agent connectivity.
// It is implemented by the dockerworker engine; this package never sees
// Docker or VM details.
type RuntimeProvider interface {
	Close() error
	// Check asks whether the runtime reaches what its first EnsurePool needs,
	// and makes nothing (ADR 26-11-15-089 §3). A service or daemon that does
	// not answer wraps sandbox.ErrProviderNotReachable (sandbox.Provider.Check
	// says why).
	Check(ctx context.Context) error
	// EnsurePool creates or drift-corrects the pool's host runtime. It is
	// idempotent and updates the pool row's runtime state and scheduling flags
	// in place; the caller persists the row as the pass settles. What the
	// host's agent may ask for before then (a key placed on it) the provider
	// saves itself, at once, through maker.RecordHost.
	//
	// maker is what a box is made with, enrolled and provisioned (ADR
	// 26-10-24-953 §§2, 4). Before replacing or creating an agent, begin must
	// succeed: the reconciler closes scheduling before preload.
	EnsurePool(ctx context.Context, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool, maker PoolMaker, begin func(context.Context) error) error
	// RepairPool replaces an unhealthy pool runtime in place, preserving pool
	// identity and pool-local state, and enrolls its box again. It calls
	// hostStopped as soon as it has stopped the host the pool's boxes run in
	// (sandbox.HostStopped), and never when it does not.
	RepairPool(ctx context.Context, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool, maker PoolMaker, reason string, begin func(context.Context) error, hostStopped sandbox.HostStopped) error
	RemovePool(ctx context.Context, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool) error
	// AcquirePoolAgentClient returns an HTTP client lease that reaches the pool
	// agent API for the pool.
	AcquirePoolAgentClient(ctx context.Context, pool *model.Pool) (*transport.HTTPClientLease, error)
	// AcquirePoolAgentChannelClient returns an HTTP client lease the
	// control-plane channel is dialed on. Unlike AcquirePoolAgentClient it
	// reaches an agent that is not ready yet: an agent reached over the
	// channel waits for it before its first report, and serves nothing else
	// until then, so a lease that waited for it to be ready would never be
	// handed out (#2265).
	AcquirePoolAgentChannelClient(ctx context.Context, pool *model.Pool) (*transport.HTTPClientLease, error)
	// OpenConsole runs one command, or a terminal (ConsoleOptions.Terminal), in
	// the pool host's administrative console. It reaches
	// the host runtime directly, not through the pool agent, so it answers on a
	// host whose agent is exactly what refuses to come up.
	OpenConsole(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.ConsoleOptions) (sandbox.Stream, error)
	// OpenLogs reads what the backend recorded about the pool's host. It is the
	// console's companion for a host that cannot be attached to at all: the
	// console needs the host's Docker daemon, and this is what says why there
	// isn't one.
	OpenLogs(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error)
	// BuildGuestImage rebuilds the guest image the backend boots, on a pool
	// host that is already running one, and publishes the artifacts where the
	// backend looks for a local build.
	BuildGuestImage(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.GuestImageBuildOptions) (*sandbox.GuestImageBuild, error)
	// ResolveDriverKey is sandbox.PoolRuntime's: what replaces the sentinel
	// the pool's host holds for its provider's key, where the driver sends it
	// to host. A runtime whose hosts hold none answers
	// sandbox.ErrDriverKeyRefused.
	ResolveDriverKey(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, sentinel, host string) (string, error)
}

// Provider is a sandbox provider backed by pool hosts.
type Provider struct {
	runtimeProvider RuntimeProvider
	definition      sandbox.ProviderDefinition
	manager         PoolManager
	// channels holds a control-plane channel open to each of this
	// provider's pools when they do not dial their control plane (ADR
	// 26-10-30-875 §1); nil when they do.
	channels *controlPlaneChannels

	// reconcileMarks is when this provider last asked each pool to reconcile
	// because its host could not be reached. See markPoolForReconcile.
	reconcileMarksMu sync.Mutex
	reconcileMarks   map[string]time.Time
}

// New creates a pool-backed sandbox provider over a runtime provider.
//
// streams is nil for a provider whose pools dial their control plane. Given
// one, the provider's pools are reached the other way (ADR 26-10-30-875):
// each one's bootstrap says the control plane opens a channel to it, the
// provider holds that channel open, and every stream the pool opens on it is
// pushed to streams as that pool's. members leases each pool's channel to one
// of the servers sharing the database, and is required with streams.
func New(runtimeProvider RuntimeProvider, definition sandbox.ProviderDefinition, manager PoolManager, streams StreamSink, members *cluster.Member) *Provider {
	p := &Provider{
		runtimeProvider: runtimeProvider,
		definition:      definition,
		manager:         manager,
		reconcileMarks:  map[string]time.Time{},
	}
	if streams != nil {
		p.channels = newControlPlaneChannels(runtimeProvider, manager, streams, members)
	}
	return p
}

// Initialize asks every pool of the provider to reconcile.
//
// It may run inside one of those pools' own reconciles: the first resolve
// after a provider update, or a retry of a resolve that failed at startup, is
// often the one the pool reconciler makes. The engine refuses that pool's mark
// (reconcile.ErrSelfMark), and the pool is already reconciling, which is all
// the mark asks for, so it is not an error. Failing on it left the provider
// uncached and every later pass failing the same way. A pool that cannot be
// marked does not stop the rest being marked.
func (p *Provider) Initialize(ctx context.Context, provider *model.SandboxProviderInstance) error {
	pools, err := p.manager.ListPoolsForProviderInstance(ctx, provider.ProjectID, provider.ID)
	if err != nil {
		return err
	}
	if p.channels != nil {
		p.channels.watch(provider.ProjectID, provider.ID)
	}
	var errs []error
	for i := range pools {
		if err := p.manager.SchedulePoolReconciliation(ctx, provider.ProjectID, pools[i].ID); err != nil && !errors.Is(err, reconcile.ErrSelfMark) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *Provider) List(context.Context) ([]*sandbox.Sandbox, error) {
	return nil, nil
}

func (p *Provider) Close() error {
	if p.channels != nil {
		p.channels.close()
	}
	return p.runtimeProvider.Close()
}

func (p *Provider) Definition() sandbox.ProviderDefinition {
	return p.definition
}

// Check is the runtime's check: what a pool's create would ask first.
func (p *Provider) Check(ctx context.Context) error {
	return p.runtimeProvider.Check(ctx)
}

func (p *Provider) Status() sandbox.ProviderStatus {
	return sandbox.ProviderStatus{Available: true, State: "ready"}
}

func (p *Provider) Reconcile(context.Context) error {
	return nil
}

func (p *Provider) RemoveProject(context.Context, string) error {
	return nil
}

func (p *Provider) ReconcilePool(ctx context.Context, manager sandbox.PoolManager, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool, begin func(context.Context) error) error {
	if manager == nil {
		return fmt.Errorf("pool manager is required")
	}
	maker, err := newPoolMaker(manager, project, pool, p.channels != nil)
	if err != nil {
		return err
	}
	p.holdChannel(pool)
	if err := p.runtimeProvider.EnsurePool(ctx, project, provider, pool, maker, begin); err != nil {
		return err
	}
	// The provider has said the host is up. An offline agent that does not
	// answer the server's own dial either is a host that does not answer,
	// which the pool reconciler repairs past its bound (ADR 26-12-01-798 §2).
	// An agent the server reaches is alive, whatever stopped its reports — a
	// server that slept, or a pool that cannot reach it — and one reached
	// over a channel it dials itself cannot tell its host from its path to
	// the server, so neither is marked.
	if p.channels == nil && pool.EverCreated() && pool.Health(time.Now()) == model.PoolHealthOffline {
		if err := p.probeAgent(ctx, pool); agentDidNotAnswer(ctx, err) {
			return fmt.Errorf("%w: %w: pool %s's agent does not answer the server: %w", sandbox.ErrPoolNotReachable, sandbox.ErrPoolHostUnresponsive, pool.ID, err)
		}
	}
	// Best-effort: hand the now-ready pool-agent the authoritative pool set so it
	// reaps any orphaned pools sharing its host daemon. A no-op on isolated
	// per-pool daemons, and never fatal to the reconcile. Its retries are the
	// last step of the pass, and can be its longest, so a sync that retried
	// says how long it took, as the host's steps do (HostSteps).
	started := time.Now()
	attempts, err := p.syncKnownPools(ctx, manager, provider, pool)
	took := time.Since(started).Round(time.Millisecond)
	if err != nil {
		slog.WarnContext(ctx, "pool-sync failed", "pool", pool.ID, "duration", took, "attempts", attempts, "error", err)
	} else if attempts > 1 {
		slog.InfoContext(ctx, "synced the pool's agent after retrying", "pool", pool.ID, "duration", took, "attempts", attempts)
	}
	return nil
}

// syncKnownPools sends the pool-agent the full set of pools in this project, so
// it can reclaim any others it observes on a shared host.
//
// The set is project-wide rather than provider-instance-wide because it is the
// authority for a reaper that scans project-scoped host trees. Narrowing it to
// this provider instance would make a sibling instance's live pools look like
// orphans, and the reaper would delete their data and proxy material.
//
// The read's start goes with it, because the retries below can hold the set for
// seconds, or minutes when the agent answers slowly (poolSyncAttemptTimeout
// bounds each attempt), while a sibling pool's row commits and that pool starts
// making things on the host. The agent spares what was made after the read (pool-sync in
// pool-agent/DESIGN.md).
func (p *Provider) syncKnownPools(ctx context.Context, manager sandbox.PoolManager, provider *model.SandboxProviderInstance, pool *model.Pool) (int, error) {
	listedAt := time.Now()
	pools, err := manager.ListPools(ctx, provider.ProjectID)
	if err != nil {
		return 0, err
	}
	known := make([]string, 0, len(pools))
	for i := range pools {
		known = append(known, pools[i].ID)
	}
	return syncWithRetry(ctx, func(ctx context.Context) error {
		// One client per attempt: a pool-agent client carries a single-use
		// transport lease that the call it is made for consumes. Hoisting this
		// out of the retry left every attempt after the first with no lease and
		// so no transport, which failed resolving the literal `https://pool` --
		// a DNS error standing in for a sync that could only ever land on its
		// first try.
		//
		// The lease is taken from the runtime directly, not through
		// agentClientForPool: that one answers a failed acquire by scheduling
		// this pool's reconcile and waiting for it, and this runs inside that
		// reconcile. The mark is rejected (reconcile.ErrSelfMark), which then
		// stands in for the real reason the agent could not be reached, on
		// every attempt.
		//
		// What the agent takes is read again each attempt, from the primary
		// (PoolManager.GetPool), not off the row this reconcile loaded: that
		// row predates the agent EnsurePool just started, and for a new pool
		// says it declares nothing. Sent the bare set, the new pool's first
		// sync would reap a sibling made in its own boot, which is when the set
		// is likeliest to be stale. A pool that has no report at all is not
		// synced, and the attempt is retried, until it has one.
		//
		// The re-read is the latest report, not necessarily the new agent's:
		// an agent replaced in place (an upgrade onto the age) may be judged
		// by its predecessor's, and sent the bare set for one more sync. That
		// is the old behavior and fails safe, so this does not wait for the
		// new agent's own report as the upgrade watch does (agentReported in
		// resources/pools), which needs the start this reconcile recorded.
		current, err := manager.GetPool(ctx, pool.ProjectID, pool.ID)
		if err != nil {
			return err
		}
		if current.StatusReportedAt == nil {
			return errPoolAgentNotReported
		}
		lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, current)
		if err != nil {
			return err
		}
		client := newPoolAgentClient(current, p.manager, lease)
		// Bounded: an agent that accepts the connection and never answers
		// (a hung or stopped process) would otherwise hold the whole pass,
		// and the pool's reconcile with it, for as long as it hangs.
		attemptCtx, cancel := context.WithTimeout(ctx, poolSyncAttemptTimeout)
		defer cancel()
		return client.SyncKnownPools(attemptCtx, provider.ProjectID, known, listedAt)
	})
}

// errPoolAgentNotReported is a pool-sync attempt that found the pool's agent
// had not yet sent its first status report, so what it takes is unknown.
var errPoolAgentNotReported = errors.New("the pool's agent has not reported its status yet")

// poolSyncAttemptTimeout bounds one pool-sync request, only so that an agent
// that never answers cannot hold the pass. The agent answers once it has
// reaped what the sync names, which lists containers on a shared Docker
// daemon and can take tens of seconds, so the bound is generous, and a sync
// that runs past it is retried and logged, never read as the agent's
// silence: that is probeAgent's.
var poolSyncAttemptTimeout = time.Minute

// poolAgentProbeTimeout bounds probeAgent: the agent's health route answers
// at once from any agent that runs.
var poolAgentProbeTimeout = 10 * time.Second

// probeAgent asks the pool's agent whether it is alive
// (poolAgentClient.Healthy), bounded by poolAgentProbeTimeout. A client that
// cannot be had is the driver's (agentNotDialedError), not the agent's
// silence.
func (p *Provider) probeAgent(ctx context.Context, pool *model.Pool) error {
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return &agentNotDialedError{err: err}
	}
	probeCtx, cancel := context.WithTimeout(ctx, poolAgentProbeTimeout)
	defer cancel()
	return newPoolAgentClient(pool, p.manager, lease).Healthy(probeCtx)
}

// poolSyncRetryBackoff is how long to keep trying a pool-sync, and how long to
// wait between attempts.
//
// EnsurePool returns once the pool-agent's container is running, which on the
// transports that cannot be health-probed — VSOCK, and the Unix socket the
// local VM backends use — is a few seconds before the agent inside it has
// bound its listener. The first pool-sync therefore lands on a port nothing is
// accepting on yet and is refused, which is not a fault: it is this call
// arriving before the thing it calls. Without a retry every pool start logged a
// connection error that meant nothing, and the reap it exists to trigger did
// not happen until some later reconcile.
var poolSyncRetryBackoff = []time.Duration{
	500 * time.Millisecond,
	time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
}

// syncWithRetry runs attempt until it succeeds or the backoff is spent, and
// answers how many attempts it made.
func syncWithRetry(ctx context.Context, attempt func(context.Context) error) (int, error) {
	attempts := 1
	err := attempt(ctx)
	for _, wait := range poolSyncRetryBackoff {
		if err == nil {
			return attempts, nil
		}
		select {
		case <-ctx.Done():
			return attempts, err
		case <-time.After(wait):
		}
		attempts++
		err = attempt(ctx)
	}
	return attempts, err
}

func (p *Provider) RepairPool(ctx context.Context, manager sandbox.PoolManager, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool, reason string, begin func(context.Context) error, hostStopped sandbox.HostStopped) error {
	if manager == nil {
		return fmt.Errorf("pool manager is required")
	}
	maker, err := newPoolMaker(manager, project, pool, p.channels != nil)
	if err != nil {
		return err
	}
	p.holdChannel(pool)
	return p.runtimeProvider.RepairPool(ctx, project, provider, pool, maker, reason, begin, hostStopped)
}

// holdChannel has the pool's control-plane channel held open, when this
// provider's pools are reached over one. It is held before the pool's box is
// made, not after: the agent the box starts cannot make its first report
// until a channel is open, and the runtime waits for that report.
func (p *Provider) holdChannel(pool *model.Pool) {
	if p.channels != nil {
		p.channels.hold(pool)
	}
}

func (p *Provider) RemovePool(ctx context.Context, _ sandbox.PoolManager, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool) error {
	if p.channels != nil {
		p.channels.release(pool.ID)
	}
	return p.runtimeProvider.RemovePool(ctx, project, provider, pool)
}

// ClearCache has the pool agent stop every running sandbox on the pool and empty
// the pool's caches, and waits for it to finish. The agent owns the whole
// operation; this only reaches it.
func (p *Provider) ClearCache(ctx context.Context, pool *model.Pool) ([]string, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	client, err := p.agentClientForPool(ctx, pool)
	if err != nil {
		return nil, err
	}
	return client.ClearCache(ctx, pool.ProjectID)
}

// ListHTTPAudit reads the pool proxy's HTTP audit through the pool agent, which
// relays it from the proxy's loopback control API (ADR 0130 §4).
func (p *Provider) ListHTTPAudit(ctx context.Context, pool *model.Pool, query sandbox.HTTPAuditQuery) ([]sandbox.HTTPAuditExchange, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	// Acquired without agentClientForPool's recovery: that path reconciles a
	// pool it cannot reach and waits for it, which is right for an operation
	// that needs the pool running (an attach, ADR 0039) and wrong for a read.
	// An audit read must not restart pools, and a pool it cannot reach is an
	// answer — the caller reports it as unavailable (ADR 0130 §1).
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	client := newPoolAgentClient(pool, p.manager, lease)
	return client.ListHTTPAudit(ctx, pool.ProjectID, query)
}

// ListDNSAudit reads the DNS queries the pool answered through the pool agent,
// without recovery for the reason ListHTTPAudit has none.
func (p *Provider) ListDNSAudit(ctx context.Context, pool *model.Pool, filter sandbox.DNSAuditFilter) ([]sandbox.DNSAuditQuery, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	client := newPoolAgentClient(pool, p.manager, lease)
	return client.ListDNSAudit(ctx, pool.ProjectID, filter)
}

// ListSOCKSAudit reads the pool proxy's SOCKS and SSH audit through the pool
// agent, without recovery for the reason ListHTTPAudit has none.
func (p *Provider) ListSOCKSAudit(ctx context.Context, pool *model.Pool, filter sandbox.SOCKSAuditFilter) ([]sandbox.SOCKSAuditEvent, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	client := newPoolAgentClient(pool, p.manager, lease)
	return client.ListSOCKSAudit(ctx, pool.ProjectID, filter)
}

// GetHTTPAudit reads one audited exchange in full through the pool agent,
// without recovery for the reason ListHTTPAudit has none.
func (p *Provider) GetHTTPAudit(ctx context.Context, pool *model.Pool, sandboxID string, id auditid.ExchangeID) (*sandbox.HTTPAuditExchangeDetail, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	client := newPoolAgentClient(pool, p.manager, lease)
	return client.GetHTTPAudit(ctx, pool.ProjectID, sandboxID, id)
}

// OpenPprof fetches a profile from one of the pool's processes through the
// pool agent's relay. Like the audit reads it reaches the agent without
// recovery: profiling a pool must not reconcile it.
func (p *Provider) OpenPprof(ctx context.Context, pool *model.Pool, process, profile string, seconds int) (*sandbox.PoolProfile, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	client := newPoolAgentClient(pool, p.manager, lease)
	return client.OpenPprof(ctx, pool.ProjectID, process, profile, seconds)
}

// OpenHTTPAuditArtifact streams a recorded body or upgraded stream through the
// pool agent. Like ListHTTPAudit it reaches the agent without recovery: a read
// must not reconcile the pool it reads.
func (p *Provider) OpenHTTPAuditArtifact(ctx context.Context, pool *model.Pool, sandboxID string, id auditid.ExchangeID, artifact string) (*sandbox.HTTPAuditArtifact, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	client := newPoolAgentClient(pool, p.manager, lease)
	return client.OpenHTTPAuditArtifact(ctx, pool.ProjectID, sandboxID, id, artifact)
}

// The registration timeout is armed by the pool reconciler, which owns the
// deadline (pools.armRegistrationTimeout). Arming it from here meant a provider
// call made on the pool's own reconcile path marking that same pool dirty,
// which the engine now rejects outright: see reconcile.ErrSelfMark.

// OpenConsole runs one command, or a terminal, in the pool host's
// administrative console. Unlike every other
// pool-scoped operation here it consults no pool state and waits for no
// capacity: a console is asked for precisely when the pool is not answering,
// so gating it on the pool being ready would withhold it exactly when it is
// needed.
func (p *Provider) OpenConsole(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.ConsoleOptions) (sandbox.Stream, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	return p.runtimeProvider.OpenConsole(ctx, provider, pool, opts)
}

// OpenLogs reads the pool host's backend log. Like OpenConsole it consults no
// pool state and waits for no capacity: the pool whose host log is worth
// reading is the one that never became ready.
func (p *Provider) OpenLogs(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	return p.runtimeProvider.OpenLogs(ctx, provider, pool, opts)
}

// BuildGuestImage rebuilds the backend's guest image on this pool's host. Like
// the console and the host log it consults no pool state: the pool has to be up
// enough to run a build, and that is the only condition, which the build itself
// reports by failing to reach Docker.
func (p *Provider) BuildGuestImage(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.GuestImageBuildOptions) (*sandbox.GuestImageBuild, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	return p.runtimeProvider.BuildGuestImage(ctx, provider, pool, opts)
}

// ResolveDriverKey is the runtime's answer for the sentinel the pool's host
// holds for its provider's key (ADR 26-11-11-080 §9).
func (p *Provider) ResolveDriverKey(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, sentinel, host string) (string, error) {
	if pool == nil {
		return "", fmt.Errorf("pool is required")
	}
	return p.runtimeProvider.ResolveDriverKey(ctx, provider, pool, sentinel, host)
}

func (p *Provider) Create(ctx context.Context, ref sandbox.SandboxRef, state []byte, opts sandbox.CreateOptions) (*sandbox.Sandbox, []byte, error) {
	if p.manager == nil {
		return nil, nil, fmt.Errorf("pool manager is required")
	}
	budget := &poolWaitBudget{allowBootstrap: true}
	if poolID, err := poolIDFromRuntimeState(state); err == nil {
		// An existing runtime already lives on a pool; a state naming a
		// different pool than the sandbox's is unplaceable.
		if opts.PoolID != "" && poolID != opts.PoolID {
			return nil, state, sandbox.ErrNoSandboxCapacity
		}
		pool, err := p.manager.GetPool(ctx, ref.ProjectID, poolID)
		if err != nil {
			return nil, state, err
		}
		return p.createOnPool(ctx, ref, state, opts, pool, budget)
	} else if len(state) > 0 && !errors.Is(err, sandbox.ErrNotFound) {
		return nil, state, err
	}
	sb := &model.Sandbox{
		ID:        ref.SandboxID,
		ProjectID: ref.ProjectID,
		PoolID:    opts.PoolID,
		Platform:  opts.Platform,
	}
	pool, err := p.schedulablePool(ctx, sb, budget)
	if err != nil {
		return nil, nil, err
	}
	return p.createOnPool(ctx, ref, nil, opts, pool, budget)
}

// createOnPool sends the create to the pool's agent, and sends it again when
// the agent went away before answering.
//
// awaitPoolAgentClient covers a host that is not there when the create
// arrives. This covers the one that leaves while the create is in it: the
// agent's container replaced under a request it had accepted. A create that
// replaces a container removes the old one before it builds the new, so that
// request can die with the sandbox holding no container at all, and its error
// says only that the connection closed. Taken as the create's answer it
// settled the sandbox as failed (ADR 0017 §4) with nothing left to rebuild it
// but a repair — and it is the common case, not a rare one: an image rebuild
// moves the harness digest, which re-pins every stopped sandbox (ADR 0082),
// and replaces the pool agent in the same breath.
//
// The agent that comes back is simply asked again. A second create for a
// sandbox finds whatever the first left, and one that arrives while the first
// is still running waits behind it on the sandbox's lock. What it finds is
// finished as the pool agent's CreateSandbox finishes any create, with one
// gap: a replace cut after stopping a running container does not know it was
// running, so it leaves the new one stopped, and the next action starts it
// (ADR 26-10-12-711).
//
// One deadline bounds all of it, set when the first request is lost: the wait
// for the host and every further attempt start before it or not at all, for
// the reason awaitPoolAgentClient has a ceiling. An agent that keeps dropping
// the create past it is a failure: on a pool that never registered it is
// recorded as one, and on one that has served before it is returned as
// sandbox.PoolComingBack, which the sandbox reconciler retries for up to its
// own cap before it records it (#2281). A create the agent has accepted is
// never cut short by it.
//
// Attempts back off, because only the local driver's acquire can see that an
// agent is not answering yet; every other driver hands out a lease at once,
// and the wait between attempts is then the only pacing there is.
func (p *Provider) createOnPool(ctx context.Context, ref sandbox.SandboxRef, state []byte, opts sandbox.CreateOptions, pool *model.Pool, budget *poolWaitBudget) (*sandbox.Sandbox, []byte, error) {
	waitCtx := ctx
	pause := poolCapacityPollInterval
	var lost error
	for {
		// One lease per attempt: the call it is made for consumes it.
		lease, err := p.awaitPoolAgentClient(waitCtx, pool, budget, func(ctx context.Context, pool *model.Pool) (*transport.HTTPClientLease, error) {
			return p.acquireCreateClient(ctx, pool, ref, opts.MemberCreate)
		})
		if err != nil {
			if lost != nil && ctx.Err() == nil && errors.Is(context.Cause(waitCtx), errPoolWaitExpired) {
				// The host never came back in time; what the create was lost
				// to is the account of it. Any other refusal — the pool
				// deleted, its intent failed — speaks for itself.
				return nil, state, comingBack(pool.ID, pool.EverCreated(), poolAgentTransportError("create sandbox on", pool.ID, lost))
			}
			return nil, state, err
		}
		client := newPoolAgentClient(pool, p.manager, lease)
		// Under the caller's context, not the recovery ceiling: an attempt
		// the agent has taken is its own until it answers. An agent whose
		// channel dropped under the first create is still running it, and
		// this one waits behind it on the sandbox's lock while a machine
		// boots; cut at the ceiling, the create was recorded failed while
		// the first finished on the pool, leaving a running sandbox with no
		// state, its workspace never delivered (#2251).
		runtimeSandbox, created, err := client.Create(ctx, ref, state, opts)
		if !poolAgentUnanswered(ctx, err) {
			return runtimeSandbox, created, err
		}
		if lost == nil {
			// Dispatched work had its own lifetime. Recovery begins at its first
			// unanswered result, retaining the admitted attempt and its outer ceiling.
			*budget = poolWaitBudget{bootstrap: budget.bootstrap, protocolRecovery: true, recoverySince: poolWaitNow()}
			slog.WarnContext(ctx, "pool agent went away during a sandbox create; sending it again once it is back",
				"sandboxId", ref.SandboxID, "poolId", pool.ID, "error", err)
			// Set once, on the first loss, so the defer runs once.
			var cancel context.CancelFunc
			waitCtx, cancel = context.WithTimeoutCause(ctx, poolAgentWaitCeiling, errPoolWaitExpired)
			defer cancel()
		}
		lost = err
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, state, ctx.Err()
			}
			return nil, state, comingBack(pool.ID, pool.EverCreated(), poolAgentTransportError("create sandbox on", pool.ID, lost))
		case <-time.After(pause):
		}
		pause = min(pause*2, poolAgentResendMaxInterval)
	}
}

// poolAgentUnanswered reports whether a call to the pool agent failed because
// the agent was not there to answer it: the connection refused, reset, or
// closed under the request, or the request refused by an edge in front of the
// agent (sandbox.ErrPoolEdgeRefused). An answer of the agent's, of any
// status, is never that.
//
// It is narrower than "http.Client returned no response". A certificate the
// client will not trust, a URL that does not parse and a redirect it will not
// follow also come back as a *url.Error, and no agent coming back fixes them;
// those fail the create at once, saying what they are. A caller that stopped
// waiting is not the agent leaving, and neither is a client-side timeout: the
// agent may still be working on that create.
func poolAgentUnanswered(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	// Refused at an edge in front of the agent, which never saw it: asked
	// again, it carries the credential the server asks for on the refusal.
	if errors.Is(err, sandbox.ErrPoolEdgeRefused) {
		return true
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || urlErr.Timeout() {
		return false
	}
	// net/http's idle-close sentinel is unexported. It occurs when an agent
	// restart races a reused connection and is the same unanswered transport
	// condition as EOF, not an application refusal.
	if urlErr.Err.Error() == "http: server closed idle connection" {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "read" || opErr.Op == "write")
}

// agentNotDialedError is a call that never reached the pool's agent: getting
// a client onto it failed, which on a driver is its own service (the
// machine's lookup, its URL) answering or not, and says nothing of the agent.
type agentNotDialedError struct{ err error }

func (e *agentNotDialedError) Error() string { return e.err.Error() }
func (e *agentNotDialedError) Unwrap() error { return e.err }

// agentDidNotAnswer reports a request to a pool's agent that the agent did
// not answer: the dial failed, the agent went away under it
// (poolAgentUnanswered), it timed out, or its health probe was answered by
// something other than the agent (errAgentUnhealthy). A request never sent
// (agentNotDialedError) was never the agent's to answer (ADR 26-12-01-798
// §2).
func agentDidNotAnswer(ctx context.Context, err error) bool {
	var notDialed *agentNotDialedError
	if errors.As(err, &notDialed) {
		return false
	}
	if errors.Is(err, errAgentUnhealthy) || poolAgentUnanswered(ctx, err) {
		return true
	}
	var urlErr *url.Error
	return ctx.Err() == nil && errors.As(err, &urlErr) && urlErr.Timeout()
}

// awaitPoolAgentClient reaches the agent of the pool a create was placed on,
// waiting out a host that is momentarily not there.
//
// Placement trusts the agent's last-reported Ready and Schedulable, which stay
// set until the agent is noticed gone (pools DESIGN.md, "Offline is a liveness
// verdict"). A pool whose container is being replaced or restarted — a drift
// recreate, a Docker daemon restart, a development image rebuild — is therefore
// handed out while there is nothing to reach, and a create is a single attempt
// that settles the sandbox as failed. So the host is reconciled and waited for.
//
// Only create waits. Every other operation reaches the pool through
// agentClientForPool, which retries once after any reconcile the pool's
// pending intent already owes and does not wait for the host: proxied traffic
// must not hang on a missing host, nor a remove or archive hold a reconcile
// slot for one.
//
// The wait polls the driver, not the pool row. The mark is drift, which bumps
// no generation, so the row reads converged both before and after the
// reconcile it asks for; waiting on convergence returns at once. The wait is
// bounded by poolAgentWaitCeiling, because progress stamps renew its stall
// clock and a pool's routine reconciles stamp progress too.
func (p *Provider) awaitPoolAgentClient(ctx context.Context, pool *model.Pool, budget *poolWaitBudget, acquire func(context.Context, *model.Pool) (*transport.HTTPClientLease, error)) (*transport.HTTPClientLease, error) {
	if p.manager == nil || pool == nil {
		return acquire(ctx, pool)
	}
	var lease *transport.HTTPClientLease
	var lastErr error
	err := p.waitForPool(ctx, pool.ProjectID, pool.ID, budget, func(probeCtx context.Context, current *model.Pool) (bool, error) {
		acquired, err := acquire(probeCtx, current)
		if err == nil {
			lease = acquired
			return true, nil
		}
		var fatal *createDiscoveryFailure
		if errors.As(err, &fatal) {
			return false, err
		}
		if probeCtx.Err() == nil {
			lastErr = err
		}
		if errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
			budget.enterProtocolRecovery(poolWaitNow())
		}
		if p.markPoolForReconcile(pool.ID) {
			if scheduleErr := p.manager.SchedulePoolReconciliation(ctx, pool.ProjectID, pool.ID); scheduleErr != nil {
				return false, scheduleErr
			}
		}
		return false, nil
	})
	if errors.Is(err, errPoolWaitExpired) {
		if lastErr == nil {
			var expired *poolWaitExpiry
			return nil, comingBack(pool.ID, errors.As(err, &expired) && expired.servedBefore, err)
		}
		return nil, withPoolFailure(pool.ID, lastErr, err)
	}
	if err != nil {
		return nil, err
	}
	return lease, nil
}

// schedulablePool waits for the sandbox's pool to accept placement, on the
// budget waitForPool gives a pool that is on its way up.
func (p *Provider) schedulablePool(ctx context.Context, sb *model.Sandbox, budget *poolWaitBudget) (*model.Pool, error) {
	pool, err := p.manager.SchedulablePoolForSandbox(ctx, sb)
	if err == nil {
		if _, _, err := budget.observe(pool, poolWaitNow()); err != nil {
			return nil, err
		}
		return pool, nil
	}
	if !errors.Is(err, apperrors.ErrNotFound) {
		return nil, err
	}
	if sb == nil || sb.PoolID == "" {
		return nil, sandbox.ErrNoSandboxCapacity
	}
	// A ready pool whose agent says why it takes no new sandboxes is not on
	// its way up: neither a reconcile nor the wait below frees a full disk.
	if pool, err := p.manager.GetPool(ctx, sb.ProjectID, sb.PoolID); err == nil {
		if err := heldUnschedulable(pool); err != nil {
			return nil, err
		}
	}
	// Kick the pool reconcile so a missing or drifted runtime is brought up,
	// then wait for the agent to report schedulable.
	if err := p.manager.SchedulePoolReconciliation(ctx, sb.ProjectID, sb.PoolID); err != nil {
		return nil, err
	}
	err = p.waitForPool(ctx, sb.ProjectID, sb.PoolID, budget, func(ctx context.Context, current *model.Pool) (bool, error) {
		if err := heldUnschedulable(current); err != nil {
			return false, err
		}
		pool, err = p.manager.SchedulablePoolForSandbox(ctx, sb)
		if errors.Is(err, apperrors.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	})
	if errors.Is(err, errPoolWaitExpired) {
		message := "timed out waiting for the pool agent to become ready"
		var expired *poolWaitExpiry
		servedBefore := false
		if errors.As(err, &expired) {
			if expired.failure != "" {
				message += "; " + expired.Error()
			}
			servedBefore = expired.servedBefore
		}
		return nil, comingBack(sb.PoolID, servedBefore, &sandbox.PoolFailure{PoolID: sb.PoolID, Message: message})
	}
	if err != nil {
		return nil, err
	}
	return pool, nil
}

// heldUnschedulable is the agent's own refusal of new sandboxes on a pool that
// is in service and ready, with the messages of the health conditions it
// refuses for (ADR 26-11-26-003 §4), or nil. Which condition it is does not
// matter here: the agent derived schedulable from them, and the server only
// says why. A pool being made or replaced is on its way up, whatever its
// previous agent last said, and is waited for.
func heldUnschedulable(pool *model.Pool) error {
	if pool == nil || pool.Schedulable || !pool.InService() || !pool.IsReady() {
		return nil
	}
	unhealthy := poolhealth.Unhealthy(pool.HealthConditions)
	if len(unhealthy) == 0 {
		return nil
	}
	return &sandbox.PoolUnschedulable{PoolID: pool.ID, Reason: poolhealth.Messages(unhealthy)}
}

// errPoolWaitExpired is waitForPool giving up on a pool that went quiet. Each
// caller turns it into the error that explains its own wait.
var errPoolWaitExpired = errors.New("pool wait expired")

// poolWaitExpiry is errPoolWaitExpired on the pool as the wait last read it.
//
// failure is the pool's recorded reconcile failure, if any. A created pool's
// failure does not end the wait (settledFailure), but once the wait runs out it
// is the likeliest reason the pool never answered, so the caller's error
// carries it.
//
// servedBefore is a pool that has registered before (model.Pool.EverCreated):
// one that is away — re-registering after a server restart, its agent being
// handed over — rather than one that never came up. A create's expired wait on
// it is retried by its caller (sandbox.PoolComingBack).
type poolWaitExpiry struct {
	failure      string
	servedBefore bool
}

func (e *poolWaitExpiry) Error() string {
	if e.failure == "" {
		return errPoolWaitExpired.Error()
	}
	return "the pool's last reconcile failed: " + e.failure
}

func (e *poolWaitExpiry) Is(target error) bool { return target == errPoolWaitExpired }

// poolWaitExpired is the expiry of a wait on pool.
func poolWaitExpired(pool *model.Pool) error {
	expiry := &poolWaitExpiry{servedBefore: pool.EverCreated()}
	if pool.ErrorMessage != nil {
		expiry.failure = *pool.ErrorMessage
	}
	return expiry
}

// withPoolFailure adds to err the pool failure a wait's expiry recorded, if
// any, and marks it as the wait on a pool coming back when the pool has served
// before.
func withPoolFailure(poolID string, err, expiry error) error {
	var expired *poolWaitExpiry
	if !errors.As(expiry, &expired) {
		return err
	}
	if expired.failure != "" {
		err = fmt.Errorf("%w; %s", err, expired.Error())
	}
	return comingBack(poolID, expired.servedBefore, err)
}

// comingBack is err, the end of a create's wait on its pool, as one its caller
// retries when the pool has served before (sandbox.PoolComingBack). A pool that
// never registered gets its bootstrap's own budget and fails as it did.
func comingBack(poolID string, servedBefore bool, err error) error {
	if !servedBefore {
		return err
	}
	return &sandbox.PoolComingBack{PoolID: poolID, Err: err}
}

// waitForPool polls attempt until it reports done, for as long as the pool is
// worth waiting for. attempt is handed the pool as just read, and ends the wait
// early by returning an error, for a failure that waiting cannot fix.
//
// A wait is only worth its deadline while the runtime is still on its way up.
// The driver stamps its progress as it works, so a stamp that moved is the pool
// saying it is alive and renews the deadline; a pool that says nothing keeps
// the plain budget. Progress is only what moved during the wait. A pool that
// has settled into failure ends the wait with
// that failure, because its recorded cause — a missing image, an unreachable
// daemon — is what the caller should see.
// poolWaitBudget belongs to one create (placement through discovery), never to
// a provider. Protocol recovery leaves initial work policy permanently.
type poolWaitBudget struct {
	allowBootstrap   bool
	bootstrap        model.BootstrapWait
	protocolRecovery bool
	recoverySince    time.Time
	deadline         time.Time
	lastProgressAt   *time.Time
	wasBootstrap     bool
}

var poolWaitNow = time.Now

func (b *poolWaitBudget) enterProtocolRecovery(now time.Time) {
	if !b.protocolRecovery {
		b.protocolRecovery = true
		b.recoverySince = now
		b.deadline = now.Add(poolProvisionStallTimeout)
	}
}

func (b *poolWaitBudget) observe(pool *model.Pool, now time.Time) (time.Time, bool, error) {
	if b.allowBootstrap && !b.protocolRecovery {
		deadline, eligible, err := b.bootstrap.Observe(pool, now)
		if err != nil {
			return deadline, eligible, err
		}
		if eligible {
			b.wasBootstrap = true
			return deadline, true, nil
		}
	} else if b.bootstrap.Attempt != "" && !b.bootstrap.Finished {
		facts := pool.BootstrapFacts()
		if facts == nil || facts.Attempt != b.bootstrap.Attempt || facts.Generation != pool.Generation {
			return time.Time{}, false, fmt.Errorf("pool %s: bootstrap attempt changed", pool.ID)
		}
	}
	if b.recoverySince.IsZero() {
		b.recoverySince = now
	}
	if b.deadline.IsZero() || b.wasBootstrap {
		b.deadline = now.Add(poolCapacityWaitTimeout)
		b.wasBootstrap = false
		b.lastProgressAt = nil
	}
	at := pool.ProvisionProgressAt
	if b.lastProgressAt == nil {
		b.lastProgressAt = &time.Time{}
		if at != nil {
			*b.lastProgressAt = *at
		}
	} else if at != nil && at.After(*b.lastProgressAt) {
		*b.lastProgressAt = *at
		b.deadline = now.Add(poolProvisionStallTimeout)
	}
	deadline := b.deadline
	if ceiling := b.recoverySince.Add(poolAgentWaitCeiling); ceiling.Before(deadline) {
		deadline = ceiling
	}
	return deadline, false, nil
}

func (p *Provider) waitForPool(ctx context.Context, projectID, poolID string, budget *poolWaitBudget, attempt func(context.Context, *model.Pool) (bool, error)) error {
	for {
		pool, err := p.manager.GetPool(ctx, projectID, poolID)
		if err != nil {
			return err
		}
		if err := settledFailure(pool); err != nil {
			return err
		}
		deadline, eligible, err := budget.observe(pool, poolWaitNow())
		if err != nil {
			return err
		}
		if poolCapacityWaitTimeout > 0 && !poolWaitNow().Before(deadline) {
			return poolWaitExpired(pool)
		}
		probeCtx, cancel := context.WithDeadline(ctx, deadline)
		done, err := attempt(probeCtx, pool)
		expired := probeCtx.Err() != nil
		cancel()
		if done && err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if eligible && expired {
			continue
		} // re-read work accepted while the probe ran
		if err != nil {
			return err
		}
		if !eligible && (!poolWaitNow().Before(deadline) || poolCapacityWaitTimeout <= 0) {
			return poolWaitExpired(pool)
		}
		timer := time.NewTimer(min(poolCapacityPollInterval, max(time.Until(deadline), time.Duration(0))))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// settledFailure returns the pool's failure once nothing can still bring the
// runtime up, and nil while a reconcile is pending or in flight. The error
// carries the pool's recorded message so the cause reaches the sandbox.
func settledFailure(pool *model.Pool) error {
	if pool.RevokedAt != nil || pool.DesiredState != model.DesiredStatePresent {
		return &sandbox.PoolFailure{PoolID: pool.ID, Message: "pool is not active"}
	}
	// A failure is settled only when the latest intent was attempted and lost;
	// a bumped generation means a retry is pending.
	if pool.ErrorMessage == nil || !pool.Converged() {
		return nil
	}
	// A created pool's reconcile failure is never terminal (server/providers
	// REVIEW.md): it keeps its state and its runtime, which goes on serving
	// what it hosts while the pool is driven back to health. A create waiting
	// on it is ended by the wait's own budget and ceiling, not by a recorded
	// message the next attempt may already disprove — taking one for the
	// box's settled failure left a box that ran listed as failed (#1300).
	if pool.EverCreated() {
		return nil
	}
	// Startup invalidates the previous runtime verdict as well as confidence
	// in health. Wait for this run to settle an attempt; a telemetry write
	// must not make an old error look current.
	if pool.HealthCheckStartedAt != nil &&
		(pool.ReconciledAt == nil || pool.ReconciledAt.Before(*pool.HealthCheckStartedAt)) {
		return nil
	}
	return &sandbox.PoolFailure{PoolID: pool.ID, Message: *pool.ErrorMessage}
}

// Update delivers a change to the sandbox on its pool: its sentinels, proxy
// policy, secret environment, or a harness change's reservation. One the agent
// takes and does not answer within poolAgentCallDeadline is the pool not being
// reachable, and its caller retries it (ADR 26-12-05-248).
//
// A sandbox with no state naming its pool is updated on the pool the control
// plane placed it in (agentClientForSandbox), as it is powered down: a create
// that failed or lost its answer after the agent made the sandbox leaves it
// running there with no state, and an egress policy, secret or harness change
// answered not-found from the empty state is settled and never reaches it
// (#2251). A pool that holds no such sandbox answers not-found itself.
func (p *Provider) Update(ctx context.Context, ref sandbox.SandboxRef, state []byte, opts sandbox.UpdateOptions) (*sandbox.Sandbox, []byte, error) {
	client, err := p.agentClientForSandbox(ctx, ref, state)
	if err != nil {
		return nil, state, err
	}
	callCtx, cancel := withCallDeadline(ctx, poolAgentCallDeadline)
	defer cancel()
	updated, rotated, err := client.Update(callCtx, ref, state, opts)
	if expired := expiredCallError(ctx, callCtx, err, "update", client.poolID, ref.SandboxID, poolAgentCallDeadline); expired != nil {
		return nil, state, expired
	}
	return updated, rotated, err
}

func (p *Provider) Start(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	return p.instruct(ctx, ref, state, "start", poolAgentStartDeadline, func(ctx context.Context, client *poolAgentClient) ([]byte, error) {
		return client.Start(ctx, ref, state)
	})
}

func (p *Provider) Stop(ctx context.Context, ref sandbox.SandboxRef, state []byte, timeout time.Duration) ([]byte, error) {
	return p.instruct(ctx, ref, state, "stop", poolAgentCallDeadline, func(ctx context.Context, client *poolAgentClient) ([]byte, error) {
		return client.Stop(ctx, ref, state, timeout)
	})
}

func (p *Provider) Suspend(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	return p.instruct(ctx, ref, state, "suspend", poolAgentCallDeadline, func(ctx context.Context, client *poolAgentClient) ([]byte, error) {
		return client.Suspend(ctx, ref, state)
	})
}

// PowerDown asks the sandbox's pool to power it down on its own request. One
// the agent takes and does not answer within poolAgentCallDeadline is the pool
// not being reachable, and the power reconciler retries it (ADR 26-12-05-248).
//
// A sandbox with no state naming its pool is asked of the pool the control
// plane placed it in (agentClientForSandbox), as an instruction is (instruct):
// a create that failed or lost its answer after the agent made the sandbox
// writes no state, yet the sandbox runs and reports through that pool, and
// not-found from the empty state settles the power reconcile while it runs for
// ever (#2251). A pool that holds no such sandbox answers not-found itself.
func (p *Provider) PowerDown(ctx context.Context, ref sandbox.SandboxRef, state []byte, reason sandbox.PowerDownReason) (sandbox.Wake, []byte, error) {
	client, err := p.agentClientForSandbox(ctx, ref, state)
	if err != nil {
		return sandbox.Wake{}, state, err
	}
	callCtx, cancel := withCallDeadline(ctx, poolAgentCallDeadline)
	defer cancel()
	wake, rotated, err := client.PowerDown(callCtx, ref, state, reason)
	if expired := expiredCallError(ctx, callCtx, err, "power-down", client.poolID, ref.SandboxID, poolAgentCallDeadline); expired != nil {
		return sandbox.Wake{}, state, expired
	}
	return wake, rotated, err
}

func (p *Provider) Restart(ctx context.Context, ref sandbox.SandboxRef, state []byte, timeout time.Duration) ([]byte, error) {
	return p.instruct(ctx, ref, state, "restart", poolAgentStartDeadline, func(ctx context.Context, client *poolAgentClient) ([]byte, error) {
		return client.Restart(ctx, ref, state, timeout)
	})
}

func (p *Provider) Get(ctx context.Context, ref sandbox.SandboxRef, state []byte) (*sandbox.Sandbox, error) {
	client, err := p.agentClientFromState(ctx, ref, state)
	if err != nil {
		return nil, err
	}
	return client.Get(ctx, ref, state)
}

func (p *Provider) EnsureRunning(ctx context.Context, ref sandbox.SandboxRef, state []byte) error {
	_, err := p.instruct(ctx, ref, state, "start", poolAgentStartDeadline, func(ctx context.Context, client *poolAgentClient) ([]byte, error) {
		return state, client.EnsureRunning(ctx, ref)
	})
	return err
}

// instruct delivers a power instruction to the agent of the sandbox's pool,
// once.
//
// An instruction the agent was not there to answer (poolAgentUnanswered) is
// not its answer, and is not reported as one. It is the pool not being
// reachable, which is a condition: the attach wait waits it out for an
// action's ensure-running, and a power instruction's caller answers it with
// "try again shortly" rather than a bare 500 (ADR 26-10-12-711 §6). A server
// upgrade does this to every pool: the new server replaces each pool's agent,
// and the first thing a person sends after the upgrade is often a start, which
// failed with only "EOF" to say why.
//
// It is not sent again here, as a create is (createOnPool). Every caller of an
// instruction would wait then, and each has its own policy for a pool that is
// not there: an explicit start waits in its request (ADR 26-11-04-167), and
// the power reconciler's wake keeps the wake and is sent again under the
// engine's backoff, fenced on its epoch so it cannot land after a stop
// (ADR 26-11-15-829), with no reconcile slot waiting on a host. A restart is
// two steps, which a resend could run twice.
//
// An instruction the agent takes and does not answer within deadline is the
// pool not being reachable too (ADR 26-12-05-248): poolAgentStartDeadline for
// one that can start the sandbox, which a pool agent that accepted it goes on
// with after the deadline (ErrPoolOperationRunning), and poolAgentCallDeadline for the rest. call runs under the
// deadline's context, never the caller's.
//
// A sandbox with no state naming its pool is instructed on the pool the
// control plane placed it in (agentClientForSandbox), which is waited on as
// one with state is: a create that failed or lost its answer after the agent
// made the sandbox leaves it running there with no state, and a stop or a
// start answered not-found from the empty state never reaches it (#2251). A
// pool that cannot be reached is then that, not not-found, so a wake is kept
// rather than spent (startNotTaken), and a pool that holds no such sandbox
// answers not-found itself.
func (p *Provider) instruct(ctx context.Context, ref sandbox.SandboxRef, state []byte, operation string, deadline time.Duration, call func(context.Context, *poolAgentClient) ([]byte, error)) ([]byte, error) {
	client, err := p.agentClientForSandbox(ctx, ref, state)
	if err != nil {
		return state, err
	}
	callCtx, cancel := withCallDeadline(ctx, deadline)
	defer cancel()
	rotated, err := call(callCtx, client)
	if expired := expiredCallError(ctx, callCtx, err, operation, client.poolID, ref.SandboxID, deadline); expired != nil {
		return state, expired
	}
	if poolAgentUnanswered(ctx, err) {
		return state, poolAgentLostError(operation+" sandbox on", client.poolID, err)
	}
	return rotated, err
}

// poolAgentLostError is a call the pool's agent went away under before
// answering: the pool not being reachable, with the transport error that lost
// the call, minus the agent's internal address.
func poolAgentLostError(operation, poolID string, lost error) error {
	return fmt.Errorf("%w: %w", sandbox.ErrPoolNotReachable, poolAgentTransportError(operation, poolID, lost))
}

// AcquireHTTPClient leases a client onto the sandbox's pool. A sandbox this
// provider has not created yet has no state to name its pool, and is reached
// at the pool the control plane placed it in: its source is delivered there
// while it is still being made (ADR 26-10-10-545 §3).
func (p *Provider) AcquireHTTPClient(ctx context.Context, ref sandbox.SandboxRef, state []byte, scopes []string, use sandbox.Use, caller execcaller.Caller) (*transport.HTTPClientLease, error) {
	client, err := p.agentClientForSandbox(ctx, ref, state)
	if err != nil {
		return nil, err
	}
	return client.AcquireHTTPClient(ctx, ref, state, scopes, use, caller)
}

// Archive drops the sandbox's container on its pool and keeps its tree.
//
// A sandbox with no state naming its pool is archived on the pool the control
// plane placed it in (agentClientForSandbox): a create superseded by the
// archive intent finishes on the pool but never writes its state, and answering
// not-found from that would settle the row archived while its container keeps
// running (#1322). Unlike Remove's fallback, that pool is waited on, and an
// unreachable one is reported as such, never as not-found: not-found is what
// the reconciler settles an archive on.
//
// An archive the agent was not there to answer (poolAgentUnanswered) is the
// pool not being reachable, as an instruction's is (instruct), which the
// sandbox reconciler retries rather than settling a failure. A libkrun pool's
// agent is a VM the server boots again after every restart, and an archive
// accepted just before a shutdown, retried there, has been seen reset with only
// "connection reset by peer" to say why (#1043).
//
// An archive the agent takes and does not answer within
// poolAgentCallDeadline is the pool not being reachable too, and is asked
// again (ADR 26-11-24-783).
func (p *Provider) Archive(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	client, err := p.agentClientForSandbox(ctx, ref, state)
	if err != nil {
		return state, err
	}
	callCtx, cancel := withCallDeadline(ctx, poolAgentCallDeadline)
	defer cancel()
	archived, err := client.Archive(callCtx, ref, state)
	if expired := expiredCallError(ctx, callCtx, err, "archive", client.poolID, ref.SandboxID, poolAgentCallDeadline); expired != nil {
		return state, expired
	}
	if poolAgentUnanswered(ctx, err) {
		return state, poolAgentLostError("archive sandbox on", client.poolID, err)
	}
	return archived, err
}

// Remove deletes the sandbox on its pool.
//
// A sandbox with no state naming its pool is still asked of the pool the
// control plane placed it in: a create that failed or went unanswered after
// the agent made the container leaves no state behind, and answering
// not-found from that would let the row go while the container stays on the
// pool, with nothing left to remove it. But its delete does not wait on that
// pool as a sandbox with state does. Such a sandbox is the one most likely to
// sit on a pool that never came up, which cannot be deleted while it holds
// sandboxes; so when the pool cannot be reached at once, the answer is
// not-found and the row goes. What the pool made is its reaper's, once the
// pool is back and holds no such sandbox for the retention (pool-agent
// DESIGN.md, the tree reaper and its orphan sweeps).
//
// A remove the agent was not there to answer is the pool not being reachable,
// as an archive's is (Archive), and the delete is retried. Not for a sandbox
// with no state: its pool was reached only if it could be at once, and one
// whose agent then does not answer is the same pool not there, so the answer
// is not-found as it is when the acquire refuses (#1095).
//
// A remove the agent takes and does not answer within
// poolAgentCallDeadline is the pool not being reachable, with or without
// state, and is retried (ADR 26-11-24-783): an agent that took it is there,
// and may still finish the work it is queued behind.
func (p *Provider) Remove(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	placed := false
	client, err := p.agentClientFromState(ctx, ref, state)
	if errors.Is(err, sandbox.ErrNotFound) && strings.TrimSpace(ref.PoolID) != "" {
		client, err = p.placedPoolClient(ctx, ref)
		placed = true
	}
	if err != nil {
		return state, err
	}
	callCtx, cancel := withCallDeadline(ctx, poolAgentCallDeadline)
	defer cancel()
	removed, err := client.Remove(callCtx, ref, state)
	if expired := expiredCallError(ctx, callCtx, err, "remove", client.poolID, ref.SandboxID, poolAgentCallDeadline); expired != nil {
		// Retried even for a sandbox with no state: unlike an agent that went
		// away, this one took the remove and is still there, most likely
		// queued behind the create that never finished. Not-found would drop
		// the row while that create may still finish and leave a box running,
		// with its proxy material, that nothing deletes.
		return state, expired
	}
	if !poolAgentUnanswered(ctx, err) {
		return removed, err
	}
	// An edge's refusal is no sign the agent is gone: it is up, and answers
	// the remove on the credential the server asks for on the refusal, so
	// the remove is waited out rather than left to the reaper.
	if placed && !errors.Is(err, sandbox.ErrPoolEdgeRefused) {
		slog.WarnContext(ctx, "pool agent did not answer the remove of a sandbox it never reported; leaving what it made to its reaper",
			"pool", client.poolID, "sandbox", ref.SandboxID, "error", err)
		return state, fmt.Errorf("%w: pool %s did not answer: %w", sandbox.ErrNotFound, client.poolID, poolAgentTransportError("remove sandbox from", client.poolID, err))
	}
	return state, poolAgentLostError("remove sandbox from", client.poolID, err)
}

// errPoolCallExpired is the cause poolAgentCallDeadline ends a call with,
// which is how its expiry is told from the caller's own context ending and
// from any other timeout.
var errPoolCallExpired = errors.New("pool agent call deadline expired")

// withCallDeadline arms a call to the pool agent with its deadline, ended
// with errPoolCallExpired, and marks it so the agent is sent the time left
// and stops waiting at the same point (callbudget, ADR 26-12-05-248 §3): a
// call the server cut is then not left queued on the agent to run after its
// retry, whether or not the server's going away reaches the agent.
func withCallDeadline(ctx context.Context, deadline time.Duration) (context.Context, context.CancelFunc) {
	callCtx, cancel := context.WithTimeoutCause(ctx, deadline, errPoolCallExpired)
	return callbudget.Tell(callCtx), cancel
}

// errAgentBudgetSpent is the agent's answer that it stopped serving a call
// because the budget withCallDeadline sent it ran out. It does so just before
// the server's own deadline would, so it is that deadline expiring.
var errAgentBudgetSpent = errors.New("the pool agent stopped at the call's budget")

// expiredCallError is what a failed call to the pool agent ended as when a
// deadline ended it, or nil when none did (the caller stopped waiting, or the
// call failed on its own). The call's own deadline ending, on the server or on
// the agent (errAgentBudgetSpent: the agent stops a margin before the server
// would), is the pool not answering in time, one error whichever side gave up
// first (ADR 26-12-05-248 §2).
//
// The agent is sent the earliest deadline on the call, which is the caller's
// when the caller's ends first (an action's attach wait gives each attempt
// its own). The agent's answer is then that deadline, a margin early, not the
// call's own: the caller's end is waited for, at most that margin, and
// reported as itself, as it would have been with no budget sent.
func expiredCallError(ctx, callCtx context.Context, err error, operation, poolID, sandboxID string, deadline time.Duration) error {
	if err == nil || errors.Is(err, sandbox.ErrPoolOperationRunning) {
		// The pool accepted the operation and goes on with it: its answer, at
		// once, not the call's deadline expiring (ADR 26-12-12-825 §3).
		return nil
	}
	select {
	case <-ctx.Done():
		// The caller stopped waiting: its own end, which the call reports.
		return nil
	default:
	}
	ownExpired := errors.Is(context.Cause(callCtx), errPoolCallExpired)
	if !ownExpired && !errors.Is(err, errAgentBudgetSpent) {
		return nil
	}
	if !ownExpired {
		// The call's deadline is the earlier of the caller's and its own, so
		// the caller's being no later than it means the budget sent was the
		// caller's.
		callerDeadline, callerHasOne := ctx.Deadline()
		callDeadline, _ := callCtx.Deadline()
		if callerHasOne && !callerDeadline.After(callDeadline) {
			<-ctx.Done()
			return ctx.Err()
		}
	}
	return poolCallExpiredError(operation, poolID, sandboxID, deadline)
}

// poolCallExpiredError is a call the pool did not answer in time: the pool not
// being reachable, which each caller retries or reports as "try again
// shortly" rather than settling as a failure (ADR 26-11-24-783 §2, ADR
// 26-12-05-248 §2).
func poolCallExpiredError(operation, poolID, sandboxID string, deadline time.Duration) error {
	return fmt.Errorf("%w: pool %s did not answer the %s of sandbox %s within %s",
		sandbox.ErrPoolNotReachable, poolID, operation, sandboxID, deadline)
}

// placedPoolClient reaches the agent of the pool the control plane placed a
// sandbox with no state in, if it can be reached now: no reconcile of the pool
// is started and waited for. One that cannot is reported as not-found.
func (p *Provider) placedPoolClient(ctx context.Context, ref sandbox.SandboxRef) (*poolAgentClient, error) {
	if p.manager == nil {
		return nil, fmt.Errorf("pool manager is required")
	}
	pool, err := p.manager.GetPool(ctx, ref.ProjectID, ref.PoolID)
	if err != nil {
		return nil, err
	}
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		slog.WarnContext(ctx, "pool not reachable to remove a sandbox it never reported; leaving what it made to its reaper",
			"pool", pool.ID, "sandbox", ref.SandboxID, "error", err)
		return nil, fmt.Errorf("%w: pool %s not reachable: %w", sandbox.ErrNotFound, pool.ID, err)
	}
	return newPoolAgentClient(pool, p.manager, lease), nil
}

// agentClientForSandbox reaches the agent of the pool the sandbox's state
// names, or, when its state names none, of the pool the control plane placed
// it in.
func (p *Provider) agentClientForSandbox(ctx context.Context, ref sandbox.SandboxRef, state []byte) (*poolAgentClient, error) {
	client, err := p.agentClientFromState(ctx, ref, state)
	if !errors.Is(err, sandbox.ErrNotFound) || strings.TrimSpace(ref.PoolID) == "" {
		return client, err
	}
	// With empty state this is the first touch of the manager, where every
	// other path has already dereferenced it.
	if p.manager == nil {
		return nil, fmt.Errorf("pool manager is required")
	}
	pool, err := p.manager.GetPool(ctx, ref.ProjectID, ref.PoolID)
	if err != nil {
		return nil, err
	}
	return p.agentClientForPool(ctx, pool)
}

func (p *Provider) agentClientFromState(ctx context.Context, ref sandbox.SandboxRef, state []byte) (*poolAgentClient, error) {
	poolID, err := poolIDFromRuntimeState(state)
	if err != nil {
		return nil, err
	}
	pool, err := p.manager.GetPool(ctx, ref.ProjectID, poolID)
	if err != nil {
		return nil, err
	}
	return p.agentClientForPool(ctx, pool)
}

func (p *Provider) agentClientForPool(ctx context.Context, pool *model.Pool) (*poolAgentClient, error) {
	lease, err := p.acquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	return newPoolAgentClient(pool, p.manager, lease), nil
}

func (p *Provider) acquirePoolAgentClient(ctx context.Context, pool *model.Pool) (*transport.HTTPClientLease, error) {
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err == nil {
		return lease, nil
	}
	if p.manager == nil || pool == nil || strings.TrimSpace(pool.ID) == "" {
		return nil, err
	}
	current, retryErr := p.reconcilePoolAfterClientError(ctx, pool)
	if errors.Is(retryErr, sandbox.ErrNoSandboxCapacity) {
		// The reconcile did not settle inside its own budget, which says
		// nothing about the host. The driver's account of why it cannot be
		// reached is the more specific answer, and the one a caller that can
		// wait recognizes (sandbox.ErrPoolNotReachable), so that is what goes
		// back rather than a capacity error the attach wait reads as final.
		return nil, err
	}
	if retryErr != nil {
		return nil, retryErr
	}
	return p.runtimeProvider.AcquirePoolAgentClient(ctx, current)
}

func (p *Provider) reconcilePoolAfterClientError(ctx context.Context, pool *model.Pool) (*model.Pool, error) {
	if !p.markPoolForReconcile(pool.ID) {
		// Asked for already, recently. The caller's retry is then one more look
		// at the driver, which is what a polling caller wants from this path.
		return pool, nil
	}
	if err := p.manager.SchedulePoolReconciliation(ctx, pool.ProjectID, pool.ID); err != nil {
		return nil, err
	}
	return p.waitForPoolReconcile(ctx, pool.ProjectID, pool.ID)
}

// poolReconcileMarkInterval is the shortest gap between two reconcile marks
// this provider asks for on the same pool.
//
// A failed acquire marks the pool, and the attach wait re-enters the acquire
// twice a second for as long as it waits (ADR 0039 tier 1). The marks coalesce
// in the dirty set, but the reconciles they queue do not: each one re-runs the
// host's drift checks and re-stamps the pool's provision progress. What this
// path is for is noticing a host nobody else has noticed, and asking for that
// faster than a reconcile can run adds nothing.
var poolReconcileMarkInterval = 5 * time.Second

// markPoolForReconcile reports whether this pool should be marked for
// reconciliation now, recording the mark when it should.
//
// Entries older than the interval are dropped as it goes, so what is held is
// one instant per pool whose host is currently unreachable, and every
// remaining entry is by construction too recent to mark again.
func (p *Provider) markPoolForReconcile(poolID string) bool {
	p.reconcileMarksMu.Lock()
	defer p.reconcileMarksMu.Unlock()
	now := time.Now()
	for id, at := range p.reconcileMarks {
		if now.Sub(at) >= poolReconcileMarkInterval {
			delete(p.reconcileMarks, id)
		}
	}
	if _, ok := p.reconcileMarks[poolID]; ok {
		return false
	}
	if p.reconcileMarks == nil {
		p.reconcileMarks = map[string]time.Time{}
	}
	p.reconcileMarks[poolID] = now
	return true
}

// waitForPoolReconcile polls the pool row until its recorded operation reaches
// a terminal status. Reconciliation is level-triggered: the reconciler writes
// progress onto the resource itself, so the resource is the thing to watch.
func (p *Provider) waitForPoolReconcile(ctx context.Context, projectID, poolID string) (*model.Pool, error) {
	deadline := time.Now().Add(poolCapacityWaitTimeout)
	for {
		pool, err := p.manager.GetPool(ctx, projectID, poolID)
		if err != nil {
			return nil, err
		}
		if pool != nil && poolReconcileSettled(pool) {
			return pool, nil
		}
		if poolCapacityWaitTimeout <= 0 || !time.Now().Before(deadline) {
			return nil, sandbox.ErrNoSandboxCapacity
		}
		timer := time.NewTimer(poolCapacityPollInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// poolReconcileSettled reports whether the pool's reconciler has finished
// acting on its latest intent, however that turned out. Under ADR 0017 §3 that
// is exactly what matching generations mean.
func poolReconcileSettled(pool *model.Pool) bool {
	return pool.Converged()
}

func poolIDFromRuntimeState(state []byte) (string, error) {
	var runtimeSandbox sandbox.Sandbox
	if len(state) == 0 {
		return "", sandbox.ErrNotFound
	}
	if err := json.Unmarshal(state, &runtimeSandbox); err != nil {
		return "", err
	}
	if runtimeSandbox.Metadata != nil && runtimeSandbox.Metadata["pool_id"] != "" {
		return runtimeSandbox.Metadata["pool_id"], nil
	}
	return "", sandbox.ErrNotFound
}

func (p *Provider) PullSource(ctx context.Context, ref sandbox.SandboxRef, request sourcecache.PullRequest) (sourcecache.Delivery, error) {
	pool, err := p.manager.GetPool(ctx, ref.ProjectID, ref.PoolID)
	if err != nil {
		return sourcecache.Delivery{}, err
	}
	client, err := p.agentClientForPool(ctx, pool)
	if err != nil {
		return sourcecache.Delivery{}, err
	}
	return client.PullSource(ctx, ref, request)
}

func (p *Provider) RefreshSource(ctx context.Context, ref sandbox.SandboxRef, request sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	pool, err := p.manager.GetPool(ctx, ref.ProjectID, ref.PoolID)
	if err != nil {
		return sourcecache.Refresh{}, err
	}
	client, err := p.agentClientForPool(ctx, pool)
	if err != nil {
		return sourcecache.Refresh{}, err
	}
	return client.RefreshSource(ctx, ref, request)
}

// acquireCreateClient proves compatibility on a stream that cannot reconnect
// underneath the create. The bootstrap path deliberately uses ordinary leases.
func (p *Provider) acquireCreateClient(ctx context.Context, pool *model.Pool, ref sandbox.SandboxRef, warm bool) (*transport.HTTPClientLease, error) {
	lease, err := p.runtimeProvider.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	token, err := lease.AuthorizationToken(ctx)
	if err == nil && (token == "" || warm) {
		claims := poolagentauth.TokenClaims{ProjectID: pool.ProjectID, PoolID: pool.ID, SandboxID: ref.SandboxID, Scopes: []string{poolagentauth.ScopeSandboxWrite}}
		if warm {
			// Every request on the bound stream carries the member's scope,
			// the create's above all. The lease's token provider is what the
			// pool client sends, and one left unset is filled with a
			// sandbox:write minter that would drop it.
			claims.Scopes = append(claims.Scopes, poolagentauth.ScopeWarmCreate)
			lease.AuthTokenProvider = func(ctx context.Context) (string, error) { return p.manager.CreateAgentToken(ctx, claims) }
		}
		token, err = p.manager.CreateAgentToken(ctx, claims)
	}
	if err != nil {
		lease.Release()
		return nil, err
	}
	client, closeStream, status, err := createprotocol.Dial(ctx, lease.Client, leaseBaseURL(lease.BaseURL), pool.ProjectID, pool.ID, token)
	if err != nil {
		lease.Release()
		var incompatible *createprotocol.Incompatible
		var lost *createprotocol.ConnectionLost
		if status == http.StatusNotFound || status == http.StatusServiceUnavailable || errors.As(err, &incompatible) || errors.As(err, &lost) {
			return nil, fmt.Errorf("pool %s create protocol: %w: %w", pool.ID, sandbox.ErrPoolAgentUnsupported, err)
		}
		if poolAgentUnanswered(ctx, err) {
			return nil, err
		}
		return nil, &createDiscoveryFailure{err: fmt.Errorf("pool %s create discovery: %w", pool.ID, err)}
	}
	bound := transport.NewHTTPClientLeaseWithBaseURL(client, "http://pool", func() { closeStream(); lease.Release() })
	bound.AuthToken = token
	bound.AuthTokenProvider = lease.AuthTokenProvider
	return bound, nil
}

type createDiscoveryFailure struct{ err error }

func (e *createDiscoveryFailure) Error() string { return e.err.Error() }
func (e *createDiscoveryFailure) Unwrap() error { return e.err }

// CheckCreateCompatibility is a single probe for an explicit start waiting on
// an admitted upgrade. Its result is narration, never cached create authority.
func (p *Provider) CheckCreateCompatibility(ctx context.Context, ref sandbox.SandboxRef) error {
	pool, err := p.manager.GetPool(ctx, ref.ProjectID, ref.PoolID)
	if err != nil {
		return err
	}
	lease, err := p.acquireCreateClient(ctx, pool, ref, false)
	if err == nil {
		lease.Release()
		return nil
	}
	if errors.Is(err, sandbox.ErrPoolAgentUnsupported) || errors.Is(err, sandbox.ErrPoolNotReachable) || poolAgentUnanswered(ctx, err) {
		if p.markPoolForReconcile(pool.ID) {
			if scheduleErr := p.manager.SchedulePoolReconciliation(ctx, pool.ProjectID, pool.ID); scheduleErr != nil {
				return scheduleErr
			}
		}
		return fmt.Errorf("pool %s: %w: %w", pool.ID, sandbox.ErrPoolProtocolTransition, err)
	}
	return err
}
