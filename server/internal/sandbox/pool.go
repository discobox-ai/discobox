package sandbox

import (
	"context"
	"crypto/ed25519"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/imagecache"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// PoolManager is the control-plane surface pool-backed providers need.
// Providers own runtime mechanics; the manager owns persistence, credentials,
// and lifecycle intent. A pool is its own runtime host (ADR-0006).
type PoolManager interface {
	// ReportPoolBootstrap records authoritative executor evidence and returns the
	// original persisted deadline. Unlike display telemetry, failure stops dispatch.
	ReportPoolBootstrap(context.Context, string, string, int64, model.BootstrapEvidence) (*model.PoolBootstrap, error)
	GetPool(ctx context.Context, projectID, poolID string) (*model.Pool, error)
	// ListPoolsForProviderInstance reads the authoritative database, never a
	// replica: a pool missing from it is taken for an orphan.
	ListPoolsForProviderInstance(ctx context.Context, projectID, providerID string) ([]model.Pool, error)
	// ListPools returns every pool in the project, across provider instances.
	// pool-sync needs this wider set: a pool agent reaps by scanning
	// project-scoped host trees, so anything narrower would report another
	// provider instance's live pools as orphans. It reads the primary for the
	// same reason, a replica's lag would too, and so that the set is no older
	// than the time its caller took before the read.
	ListPools(ctx context.Context, projectID string) ([]model.Pool, error)
	// SchedulablePoolForSandbox gates placement: the sandbox's pool must be
	// present, unrevoked, active, ready, and schedulable. It checks no
	// capacity; a sandbox makes no resource request to fit (ADR 0029).
	SchedulablePoolForSandbox(ctx context.Context, sandbox *model.Sandbox) (*model.Pool, error)
	GetProject(ctx context.Context, projectID string) (*model.Project, error)
	GetSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error)
	CountSandboxesForPool(ctx context.Context, projectID, poolID string) (int64, error)
	// EnrollPool records publicKey, which the pool's box made and its maker
	// read from it, as the pool's identity (ADR 26-10-24-953 §4): what every
	// request the pool signs is verified against from then on. It is the
	// pool's registration, made by the server itself.
	EnrollPool(ctx context.Context, poolID, publicKey string) error
	// RecordPoolHost saves runtimeState, credential and machineSize, what a pool's
	// provider records of its host, on the pool's row at once, not when the
	// reconcile settles: what the host's agent asks for by them (its
	// engine's key, in a sentinel's place) is answered from the row while the
	// pass that placed them is still running. It writes nothing else, and
	// is guarded by no generation: it is what the host now holds, whatever
	// intent the pass was for.
	RecordPoolHost(ctx context.Context, poolID string, runtimeState model.RawJSON, credential *model.PoolHostCredential, machineSize *model.PoolMachineSize) error
	// PoolBox is what a pool's maker places in its box (ADR 26-10-24-953 §2):
	// the release's agent, its layer for platform, and the pool's bundles.
	PoolBox(ctx context.Context, platform imagecache.Platform) (PoolBox, error)
	EnsureAgentTrustKey(ctx context.Context) (string, error)
	// AgentIssuerKey is the private half of EnsureAgentTrustKey's key: what
	// the server signs its requests to pool agents with, and presents on a
	// control-plane channel's TLS (ADR 26-10-30-875 §1).
	AgentIssuerKey(ctx context.Context) (ed25519.PrivateKey, error)
	CreateAgentToken(ctx context.Context, claims poolagentauth.TokenClaims) (string, error)
	CreateSandboxAgentToken(ctx context.Context, claims poolagentauth.TokenClaims) (string, error)
	SchedulePoolReconciliation(ctx context.Context, projectID, poolID string) error
	// SchedulePoolRepair re-drives a failed pool as new intent (generation bump
	// plus dirty mark), so schedulers can tell a pending retry from a settled
	// failure.
	SchedulePoolRepair(ctx context.Context, poolID, reason string) error
	// ReportPoolProvisionProgress records what the driver is doing to bring a
	// pool host up. It is display only: nothing waits on it, nothing decides
	// anything from it, and a report that fails to store is not worth failing a
	// reconcile over.
	ReportPoolProvisionProgress(ctx context.Context, poolID string, progress PoolProvisionProgress) error
}

// PoolProvisionPhase is what a provider driver is doing to bring a pool host
// up, named for a client whose sandbox is waiting for a pool to take it.
//
// The work is the driver's, so the phases are the driver's. A VM backend
// fetches a disk image and boots a machine before anything can run containers,
// and on a cold start that is where the minutes actually go. Without these
// phases the only thing a client could show for them is "waiting for a pool to
// take it", which says only that the wait exists.
//
// An observation, never a state: it decides nothing, and it is history the
// moment the phase ends (ADR 0060).
type PoolProvisionPhase string

const (
	PoolPhaseFetchingVMImage  PoolProvisionPhase = "fetching_vm_image"
	PoolPhaseStartingVM       PoolProvisionPhase = "starting_vm"
	PoolPhaseWaitingForDocker PoolProvisionPhase = "waiting_for_docker"
	// PoolPhaseSyncingDevelopmentImages is the build of the development images
	// on the pool's own Docker daemon. It appears only on a server running
	// them, and it is the second long stretch of a cold VM start: the machine
	// is up, and the pool and sandbox-base images, and the bundles, are being
	// built from the local checkout before there is a pool agent to start.
	PoolPhaseSyncingDevelopmentImages PoolProvisionPhase = "syncing_development_images"
	PoolPhasePullingPoolImage         PoolProvisionPhase = "pulling_pool_image"
	// PoolPhaseLoadingPoolImage is pulling_pool_image's twin when the image is
	// read from the image cache on the server's machine instead (ADR 0113).
	PoolPhaseLoadingPoolImage    PoolProvisionPhase = "loading_pool_image"
	PoolPhaseStartingPoolAgent   PoolProvisionPhase = "starting_pool_agent"
	PoolPhaseWaitingForPoolAgent PoolProvisionPhase = "waiting_for_pool_agent"
)

// PoolProvisionProgress is one report about a pool host being brought up.
//
// Phase always says what is happening. Pull refines the two phases that can say
// how far in they are, because fetching a VM image and pulling the pool-agent
// image are the two long ones and the only ones with a denominator.
type PoolProvisionProgress struct {
	Phase PoolProvisionPhase `json:"phase"`
	Pull  *PoolPullProgress  `json:"pull,omitempty"`
}

// PoolPullProgress is an image fetch as a status line wants it.
//
// Both totals grow while the manifest is walked, so current against total is a
// ratio at a moment rather than progress toward a fixed target: a client must
// not render it as a bar that can only move forward.
//
// Extracted and LayersExtracted follow a load from the image cache past its
// last byte: Current and LayersComplete count the archive written into the
// daemon, and these count the layers it has since extracted into its store.
type PoolPullProgress struct {
	Image           string `json:"image,omitempty"`
	Current         int64  `json:"current,omitempty"`
	Total           int64  `json:"total,omitempty"`
	Layers          int    `json:"layers,omitempty"`
	LayersComplete  int    `json:"layersComplete,omitempty"`
	Extracted       int64  `json:"extracted,omitempty"`
	LayersExtracted int    `json:"layersExtracted,omitempty"`
	// Retry is the layer being fetched again after its transfer ended early,
	// for as long as it is. A registry that sends the layer whole again takes
	// its bytes back off Current, and this is what says why.
	Retry *PoolPullRetry `json:"retry,omitempty"`
	Done  bool           `json:"done,omitempty"`
}

// PoolPullRetry is a layer of an image fetch being fetched again.
type PoolPullRetry struct {
	// Layer is the layer's position among PoolPullProgress.Layers, from 1.
	Layer int `json:"layer"`
	// Attempt is which try this is, from 2.
	Attempt int `json:"attempt,omitempty"`
	// Kept is how many of the layer's bytes the earlier attempts left, which
	// is where the transfer that ended stopped. Zero when none were kept.
	Kept int64 `json:"kept,omitempty"`
}

// PoolProgressReporter is how a driver reports its progress without holding the
// pool manager itself. Engines take one of these; a nil reporter is a driver
// that says nothing, which every code path must tolerate because half of them
// run in tests with no control plane behind them.
type PoolProgressReporter func(ctx context.Context, poolID string, progress PoolProvisionProgress)

// PoolProgressReporterFor adapts a pool manager into the reporter a driver
// takes, swallowing the error because there is nothing useful to do with it: a
// report that did not store leaves a status line on its previous phase while
// the work it describes carries on.
func PoolProgressReporterFor(manager PoolManager) PoolProgressReporter {
	if manager == nil {
		return nil
	}
	return func(ctx context.Context, poolID string, progress PoolProvisionProgress) {
		if progress.Pull != nil {
			pull := progress.Pull
			_, _ = ReportBootstrap(ctx, model.BootstrapEvidence{Operation: string(progress.Phase) + ":" + pull.Image, Bytes: pull.Current, Extracted: pull.Extracted, Layers: int64(pull.LayersComplete), LayersExtracted: int64(pull.LayersExtracted), Complete: pull.Done})
		}
		if err := manager.ReportPoolProvisionProgress(ctx, poolID, progress); err != nil {
			slog.DebugContext(ctx, "report pool provision progress", "pool", poolID, "phase", progress.Phase, "error", err)
		}
	}
}

// Report is a nil-safe call: a driver with no reporter says nothing, which
// every path has to tolerate because half of them run in tests with no control
// plane behind them.
func (r PoolProgressReporter) Report(ctx context.Context, poolID string, phase PoolProvisionPhase) {
	r.ReportProgress(ctx, poolID, PoolProvisionProgress{Phase: phase})
}

// poolPhaseHeartbeat is how often a phase in flight is restated. Comfortably
// inside the window a reader treats a report as describing the present. A var
// so a test can hold a phase without spending seconds doing it.
var poolPhaseHeartbeat = 5 * time.Second

// Hold reports a phase and keeps restating it until the returned func is
// called. The held work runs under the returned context.
//
// A phase entered once and then held for minutes is, to anyone reading the
// record, indistinguishable from a phase entered and abandoned — the record
// carries a timestamp and nothing else, so a reader has to judge from its age
// whether the work is still happening. Restating it is that judgement, made by
// the side that actually knows.
//
// Two things depended on it and neither worked without it. A client narrating
// the wait blanks a phase that has gone stale, so "starting the VM" reverted to
// "waiting for a pool to take it" thirty seconds in — for the whole of a VM
// boot. And placement keeps waiting only while the pool is visibly working, so
// a stamp that never moved read as a pool that had stopped, and the sandbox
// failed with "no sandbox capacity" while its VM was booting normally.
//
// The image phases do not need this: a pull restates itself as it moves.
//
// The held work may refine the phase from inside, as a VM driver reports the
// guest image fetch from inside the starting_vm the engine holds around it.
// The held work runs under the returned context, and the heartbeat restates
// whatever was last reported through it for this pool — the fetch with its
// byte counts and retry, through every quiet stretch of it — rather than the
// bare phase, which would blank them. The work hands the line back by
// reporting the held phase itself once its refinement is over.
func (r PoolProgressReporter) Hold(ctx context.Context, poolID string, phase PoolProvisionPhase) (context.Context, func()) {
	r.Report(ctx, poolID, phase)
	if r == nil || poolID == "" || phase == "" {
		return ctx, func() {}
	}
	// Read before the goroutine starts, so the interval it uses is settled at
	// the moment of the call and the goroutine never reads a package variable
	// a test may be restoring.
	interval := poolPhaseHeartbeat
	held := &heldPhase{poolID: poolID, latest: PoolProvisionProgress{Phase: phase}}
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				held.restate(ctx, r)
			}
		}
	}()
	return context.WithValue(ctx, heldPhaseKey{}, held), func() { once.Do(func() { close(done) }) }
}

// ReportProgress is Report with the detail a phase can carry.
func (r PoolProgressReporter) ReportProgress(ctx context.Context, poolID string, progress PoolProvisionProgress) {
	if r == nil || poolID == "" || progress.Phase == "" {
		return
	}
	if held, _ := ctx.Value(heldPhaseKey{}).(*heldPhase); held != nil && held.poolID == poolID {
		held.report(ctx, r, progress)
		return
	}
	r(ctx, poolID, progress)
}

// heldPhase is what a hold restates: the last report made inside the work it
// holds, which starts as the held phase itself.
type heldPhase struct {
	poolID string

	// mu orders the work's reports and the heartbeat's restatements, so a
	// restatement read before a newer report is never stored after it.
	mu     sync.Mutex
	latest PoolProvisionProgress
}

type heldPhaseKey struct{}

func (h *heldPhase) report(ctx context.Context, r PoolProgressReporter, progress PoolProvisionProgress) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.latest = progress
	r(ctx, h.poolID, progress)
}

func (h *heldPhase) restate(ctx context.Context, r PoolProgressReporter) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r(ctx, h.poolID, h.latest)
}

// PoolBox is what a pool's maker places in its box before it runs
// `discobox-provision apply` there (ADR 26-10-24-953 §2): the agent bundle the
// release names, and the pool's bundles in order, as a pool's are its pins,
// with every blob of them the box's content store reads, so that apply fetches
// nothing (ADR 26-10-30-875 §5).
type PoolBox struct {
	Agent BundlePin
	// AgentLayer is the digest of the agent bundle's one layer for the box's
	// platform: a tar, gzipped or not, holding the agent alone
	// (agentlayer.ExtractAgent).
	AgentLayer string
	Bundles    []BundlePin
	// Version is the pool bundle's version, "" when its reference names none.
	Version string
	// Blobs is every manifest and layer of Bundles the box's content store
	// reads for the box's platform, by digest: each bundle's manifest — under
	// an index, the index and the platform's manifest — and that manifest's
	// layers.
	Blobs []string
	// OpenBlob reads AgentLayer or one of Blobs, and answers its size.
	OpenBlob func(ctx context.Context, digest string) (io.ReadCloser, int64, error)
}
