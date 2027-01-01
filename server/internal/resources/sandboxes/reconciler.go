package sandboxes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/sourcecache"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
	"go.opentelemetry.io/otel/metric"
	"gorm.io/gorm"
)

// SandboxResourceType is the reconcile-engine resource type for sandboxes. The
// dirty id carries the project scope: "projectID/sandboxID".
const SandboxResourceType = "sandbox"

// SandboxDirtyID encodes the composite identity a sandbox reconcile needs.
func SandboxDirtyID(projectID, sandboxID string) string {
	return projectID + "/" + sandboxID
}

func splitSandboxDirtyID(id string) (projectID, sandboxID string, err error) {
	projectID, sandboxID, ok := strings.Cut(id, "/")
	if !ok || projectID == "" || sandboxID == "" {
		return "", "", fmt.Errorf("invalid sandbox dirty id %q", id)
	}
	return projectID, sandboxID, nil
}

// Reconcile loads the LATEST sandbox state and converges it. Semantics:
//   - missing sandbox: converged (settle).
//   - superseded mid-run (generation conflict): settle; the newer intent's
//     transactional mark re-runs us against current state.
//   - failure RECORDED on the resource (ErrorMessage set and the generation
//     converged): converged-to-failed — one logical attempt per intent. New
//     intent re-drives it.
//   - failure NOT recorded (crash/timeout before the failure write): return the
//     error so the row stays dirty and retries with backoff, which is what
//     makes it self-healing.
func (r *SandboxReconciler) Reconcile(ctx context.Context, id string) (reconcile.Result, error) {
	projectID, sandboxID, err := splitSandboxDirtyID(id)
	if err != nil {
		return reconcile.Result{}, err
	}
	sandbox, err := r.store.GetSandbox(ctx, projectID, sandboxID, store.SandboxFromPrimary(), store.WithSandboxSkills())
	if errors.Is(err, store.ErrNotFound) {
		return reconcile.Result{}, nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}

	return r.reconcileLoaded(ctx, sandbox)
}

// sandboxReconcileJob admits deferred upgrades before handing the recorded
// spec to the runtime executor. Inline reconciles execute existing intent,
// except that ensure re-pins a box built before save-back was removed before
// it builds one (ADR 26-12-18-506 §6).
type sandboxReconcileJob struct {
	*SandboxReconciler
	service *Service
}

func (r *sandboxReconcileJob) Reconcile(ctx context.Context, id string) (reconcile.Result, error) {
	projectID, sandboxID, err := splitSandboxDirtyID(id)
	if err != nil {
		return reconcile.Result{}, err
	}
	sb, err := r.store.GetSandbox(ctx, projectID, sandboxID, store.SandboxFromPrimary(), store.WithSandboxSkills())
	if errors.Is(err, store.ErrNotFound) {
		return reconcile.Result{}, nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	if automaticRepinStop.eligible(sb) {
		current, err := r.service.maybeRepinStoppedSandbox(ctx, sb, automaticRepinStop)
		if err != nil {
			return reconcile.Result{}, err
		}
		if current.Generation != sb.Generation {
			// Requeue the active claim for delivery of the newly recorded spec.
			return reconcile.RequeueAfter(0), nil
		}
		sb = current
	}
	return r.reconcileLoaded(ctx, sb)
}

func (r *SandboxReconciler) reconcileLoaded(ctx context.Context, sandbox *model.Sandbox) (reconcile.Result, error) {
	result, err := r.ReconcileSandbox(ctx, sandbox)
	if errors.Is(err, reconcile.ErrSuperseded) {
		// Superseded: the newer intent's mark re-runs us, and it is the run that
		// gets to arm a timer against the state it actually read.
		return reconcile.Result{}, nil
	}
	if err == nil {
		return result, nil
	}
	// Read whether or not the run was canceled since: a failure already
	// recorded is settled, and no later run would report it.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if current, gerr := r.store.GetSandbox(readCtx, sandbox.ProjectID, sandbox.ID); gerr == nil &&
		current.ErrorMessage != nil && current.Converged() {
		// Another run of the same generation can have recorded it: a repair's
		// request reconciles beside the engine. A run canceled before it could
		// record its own error has none to report.
		if ctx.Err() != nil && *current.ErrorMessage != err.Error() {
			return reconcile.Result{}, nil
		}
		// The engine logs only a run it retries, so a settled failure is
		// logged here or nowhere (#2676).
		slog.WarnContext(ctx, "sandbox reconcile settled failed", "sandboxId", sandbox.ID, "generation", sandbox.Generation, "error", loggedFailure(err))
		return reconcile.Result{Failure: err}, nil // failure recorded on the resource: converged until new intent
	}
	return reconcile.Result{}, err
}

// loggedFailureLimit is how much of a settled failure's text the log carries.
// A pool's answer can hold text its sandbox wrote, of any length. The whole of
// it is on the sandbox's row.
const loggedFailureLimit = 2048

// loggedFailure is a settled failure's text, cut to loggedFailureLimit bytes.
func loggedFailure(err error) string {
	text := err.Error()
	if len(text) <= loggedFailureLimit {
		return text
	}
	return strings.ToValidUTF8(text[:loggedFailureLimit], "") + "… (cut)"
}

// ScanDirty is the level-triggered backstop: every sandbox whose generations
// disagree is re-marked, whatever it is doing and however long ago the mark was
// lost (ADR 0017 §1). A settled failure has already advanced
// ObservedGeneration, so it is converged by design and this does not re-drive
// it until new intent arrives.
// It has two additions the generation comparison cannot express. Archived
// sandboxes past their retention: those have converged — their generations
// agree, and by design nothing re-drives them — so the deadline is the only
// thing that makes them work again, and the future-dated mark carrying it is a
// mark like any other and can be lost. A lost mark here means data kept
// forever, so retention gets the same backstop everything else has
// (ADR 0022 §4). And every sandbox meant to be deleted: a purge is finished
// only when its row is gone (ADR 0022 §3), so one a server before #928 settled
// as failed is unfinished although its generations agree.
func (r *SandboxReconciler) ScanDirty(ctx context.Context) ([]string, error) {
	pairs, err := r.store.ListSandboxRefsNeedingReconcile(ctx)
	if err != nil {
		return nil, err
	}
	deleting, err := r.store.ListSandboxRefsBeingDeleted(ctx)
	if err != nil {
		return nil, err
	}
	expired, err := r.store.ListArchivedSandboxRefsExpiredBefore(ctx, serverArchiveRetention(r.archiveRetention), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	refs := slices.Concat(pairs, deleting, expired)
	ids := make([]string, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, p := range refs {
		id := SandboxDirtyID(p.ProjectID, p.SandboxID)
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids, nil
}

// SandboxReconciler converges sandboxes toward their desired state. It
// implements reconcile.Reconciler and reconcile.Scanner (see reconciler.go for
// the engine entry points); this file holds the convergence state machine.
type SandboxReconciler struct {
	store    *store.Store
	provider Provider
	manager  *ProviderManager
	engine   *reconcile.Engine
	// archiveRetention is the server-wide default a project follows until it
	// sets its own. Zero means unconfigured, not "purge immediately", so the
	// package default applies; see serverArchiveRetention.
	archiveRetention time.Duration
	// serverPeerID names this server in the address each sandbox is started
	// with. Empty starts sandboxes with no address.
	serverPeerID string
	// provisionDuration records each sandbox's first create once, as it
	// settles (settleCreate).
	provisionDuration metric.Float64Histogram
	// repinBuiltBefore re-pins a box built before save-back was removed onto
	// the release's agent before ensure builds it (Service.
	// repinBuiltBeforeForRebuild). Nil refuses every such build.
	repinBuiltBefore func(context.Context, *model.Sandbox) (bool, error)
}

// SandboxReconcilerOption configures a sandbox reconciler.
type SandboxReconcilerOption func(*SandboxReconciler)

func NewSandboxReconciler(store *store.Store, options ...SandboxReconcilerOption) *SandboxReconciler {
	reconciler := &SandboxReconciler{
		store:             store,
		provisionDuration: newProvisionDuration(),
	}
	for _, option := range options {
		if option != nil {
			option(reconciler)
		}
	}
	return reconciler
}

// WithSandboxProvider uses a single provider for all sandbox reconciliation.
func WithSandboxProvider(provider Provider) SandboxReconcilerOption {
	return func(reconciler *SandboxReconciler) {
		reconciler.provider = provider
	}
}

// WithSandboxProviderManager resolves providers through a manager.
func WithSandboxProviderManager(manager *ProviderManager) SandboxReconcilerOption {
	return func(reconciler *SandboxReconciler) {
		reconciler.manager = manager
	}
}

// WithSandboxReconcileEngine lets the reconciler schedule its own future wake-up.
// A sandbox waiting for a client push has no other trigger: nothing changes on
// the server when a client goes away mid-push, so without a timer it would wait
// forever, holding its provider resources.
func WithSandboxReconcileEngine(engine *reconcile.Engine) SandboxReconcilerOption {
	return func(reconciler *SandboxReconciler) {
		reconciler.engine = engine
	}
}

// WithArchiveRetention sets the server-wide default retention for archived
// sandboxes, which every project that has not set its own follows. A project
// setting still wins: this is the default it defers to, not a ceiling.
//
// It exists so a development server can hold archived sandboxes for minutes
// rather than a day — a development tree is as large as a production one and is
// discarded far more often — without writing that shorter window into any
// project, which is a setting the developer would then carry into production.
func WithArchiveRetention(retention time.Duration) SandboxReconcilerOption {
	return func(reconciler *SandboxReconciler) {
		reconciler.archiveRetention = retention
	}
}

// WithServerPeerID starts every sandbox created from here on with its own
// address, discobox://<peer-id>/<sandbox-id>, in endpoint.EnvSandboxAddress.
// The caller passes an ID only when this server listens on iroh; the address
// is not dialable otherwise.
func WithServerPeerID(id string) SandboxReconcilerOption {
	return func(reconciler *SandboxReconciler) {
		reconciler.serverPeerID = id
	}
}

// WithBuiltBeforeRepin is how ensure moves a box built before save-back was
// removed onto the release's agent before it builds it.
func WithBuiltBeforeRepin(repin func(context.Context, *model.Sandbox) (bool, error)) SandboxReconcilerOption {
	return func(reconciler *SandboxReconciler) {
		reconciler.repinBuiltBefore = repin
	}
}

// ReconcileSandbox converges the given (freshly loaded) sandbox toward its
// desired state. The sandbox's current generation guards every write, so newer
// intent arriving mid-run surfaces as a Superseded error, which the reconciler
// maps to a clean settle (the newer intent's own mark re-runs the reconcile).
//
// Desired state answers existence only (ADR 0017 §9). Whether the sandbox is
// running right now is not converged here and is not stored as intent: start,
// stop, and restart are operations the service forwards to the pool agent, and
// the resulting state comes back on the agent's reporting channel. The one
// thing kept is a stop of a sandbox that has yet to run, which withholds the
// start its first create would ask for (startsOnCreate).
func (r *SandboxReconciler) ReconcileSandbox(ctx context.Context, sandbox *model.Sandbox) (reconcile.Result, error) {
	generation := sandbox.Generation
	switch sandbox.DesiredState {
	case model.DesiredStatePresent:
		if sandbox.PendingHarnessChange != nil {
			return r.applyHarnessChange(ctx, sandbox)
		}
		return r.ensure(ctx, sandbox, generation)
	case model.DesiredStateArchived:
		return r.archive(ctx, sandbox, generation)
	case model.DesiredStateDeleted:
		return reconcile.Result{}, r.delete(ctx, sandbox, generation)
	default:
		return reconcile.Result{}, fmt.Errorf("unsupported sandbox desired state %q", sandbox.DesiredState)
	}
}

// ensure brings the sandbox's container into existence, built from the current
// spec. It does not start it.
//
// The one exception is a sandbox that has never run: creating a sandbox means
// asking for one, so the first create issues a start, unless someone stopped
// the sandbox before that create converged (startsOnCreate). A later ensure — a
// re-pin, a spec change, or a rebuild after the container was lost — creates
// the container and leaves its power state alone, which is what makes a
// recovered sandbox stay stopped until something uses it (ADR 0017 §13). Where
// that ensure replaces a *running* container, the pool agent restarts it into
// the new spec from its own observation; the start does not come from here
// (ADR 0021 §§3–4).
//
// The spec is taken as it stands. Nothing here advances the image pin: a
// sandbox runs what it is pinned to until an upgrade re-pins it (ADR 0021 §2).
// The one exception is a box built before save-back was removed, which is
// re-pinned before it is built (ADR 26-12-18-506 §6).
func (r *SandboxReconciler) ensure(ctx context.Context, sandbox *model.Sandbox, generation int64) (reconcile.Result, error) {
	// A settled failure is converged by design and needs new intent, not another
	// attempt (ADR 0017 §4). Anything else gets the idempotent ensure below,
	// because a dirty mark can come from an observation as well as from intent —
	// "your container is gone" is the case that matters, and it arrives with the
	// generations already in agreement.
	if sandbox.Converged() && sandbox.ErrorMessage != nil {
		return reconcile.Result{}, nil
	}
	// A box built before save-back was removed is never built on its older
	// agent (ADR 26-12-18-506 §6). The older agent gets no saveBack, so it
	// would write the harness's credential documents as literal files, over
	// any login made in the box. Every build of the box reaches this check:
	// new intent, such as a start, a harness change, or an unarchive, and
	// the reconcile that follows a stop or a lost container.
	if sandbox.BuiltBeforeSaveBackRemoval() {
		// A converged box that is live (model.SandboxIsLive: starting,
		// running, stopping, suspended, or awaiting its source) is left
		// alone, and the create below never runs for it. Building it would
		// first re-pin it onto the current release. A Docker pool restarts a
		// running container whose bundle pins moved, and rebuilds one whose
		// new agent can't read its sandbox.json. A machine pool restarts a
		// running machine whose delivered pins moved, its agent included.
		// Either would stop the person's session. A forced reconcile reaches
		// such a box, and so does the retry of a build refused while the box
		// was stopped, if a start has run it since. The box's next stop marks
		// it again, and that reconcile re-pins it.
		//
		// A box parked for its client's source push still gives up on the
		// push at its deadline. The create path enforces that deadline in
		// parkForSourcePush, so this branch calls it too. Before the
		// deadline, the box keeps its timer. After it, the box fails with
		// the timeout, as it would have in the create.
		if sandbox.Converged() && model.SandboxIsLive(sandbox) {
			if !awaitingSourcePush(sandbox) {
				return reconcile.Result{}, nil
			}
			if err := parkForSourcePush(sandbox); err != nil {
				// Settled as the create path settles a failed create, so the
				// box's provisioning ends here too. Whether it had never run
				// is read before the failure changes its state.
				firstCreate := sandboxHasNeverRun(sandbox.State)
				sandbox.ObservedGeneration = generation
				sandbox.RecordFailure(model.SandboxStateFailed, err.Error(), failureReason(err))
				if updateErr := r.settleCreate(ctx, sandbox, generation, firstCreate, provisionFailed); updateErr != nil {
					return reconcile.Result{}, updateErr
				}
				return reconcile.Result{}, err
			}
			return armSourceAwaitTimeout(sandbox), nil
		}
		// Any other box is re-pinned onto the release's agent first, and the
		// new generation is what is built. While the server can't resolve
		// that agent, the build is refused, and the engine retries it.
		if r.repinBuiltBefore == nil {
			return reconcile.Result{}, errBuiltBeforeAgentUnresolved
		}
		if _, err := r.repinBuiltBefore(ctx, sandbox); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.RequeueAfter(0), nil
	}

	firstCreate := sandboxHasNeverRun(sandbox.State)
	// A repair rides exactly this generation (ADR 0035): tear the runtime down
	// first — container and disposable pool-host state dropped, durable tree
	// kept — so the create below rebuilds from the retained tree instead of
	// adopting whatever broken container or stale material survived. The
	// teardown is the same provider Archive an archive uses, and it is
	// idempotent, so a retry within this generation is safe; a later
	// generation no longer matches and never tears down again.
	//
	// The teardown belongs to the repair that has not landed yet, which is why
	// the generation alone does not select it. Ensure also runs on observation
	// — "your container is gone" arrives with the generations already in
	// agreement (above) — and on a settled repair generation that reads as a
	// retry of a repair which already finished. Tearing down there re-archived
	// a healthy sandbox on every attach, and left it settled as archived with
	// its row still reading `ready`.
	if sandbox.RepairGeneration == generation && !sandbox.Converged() && !firstCreate {
		if err := r.archiveSandbox(ctx, sandbox); err != nil {
			if r.retryStalled(ctx, sandbox, generation, err) || teardownNotAnswered(ctx, err) {
				return reconcile.Result{}, r.recordTeardownError(ctx, sandbox, generation, err)
			}
			sandbox.ObservedGeneration = generation
			sandbox.RecordFailure(model.SandboxStateFailed, err.Error(), failureReason(err))
			if updateErr := r.update(ctx, sandbox, generation); updateErr != nil {
				return reconcile.Result{}, updateErr
			}
			r.clearStall(ctx, sandbox, generation)
			return reconcile.Result{}, err
		}
	}
	if err := r.createSandbox(ctx, sandbox, firstCreate); err != nil {
		if pending := (*SnapshotPendingError)(nil); errors.As(err, &pending) {
			return r.awaitSnapshot(ctx, sandbox, generation, pending.Reason)
		}
		if createNotAnswered(err) {
			// The pool did not take the create: its agent is older than this
			// server, or it is not reachable and has never registered. Settling here latched a failure
			// no later reconcile looked at again, so the sandbox stayed failed
			// once its pool answered. Say why it waits, and leave the
			// generation unobserved and the state as it was: the engine
			// retries the create with backoff, with no ceiling, and the first
			// one the pool takes converges it. The state is kept so a sandbox
			// that has never run is still started by that create. Create
			// failures use the reconcile error field. Unanswered teardowns
			// record their retry cause separately.
			sandbox.RecordFailure(sandbox.State, err.Error(), "")
			if updateErr := r.update(ctx, sandbox, generation); updateErr != nil {
				return reconcile.Result{}, updateErr
			}
			return reconcile.Result{}, err
		}
		// The pool refused the create's start: a stop or a start has moved
		// the epoch since startsOnCreate read it, or the pool could not ask.
		// Or a start took a stop back while a create without a start was under
		// way. Nothing settles, and the retry decides again.
		if errors.Is(err, ErrStartNotAuthorized) {
			slog.InfoContext(ctx, "a create's start was overtaken or not taken by the pool; sending the create again", "sandboxId", sandbox.ID, "generation", generation, "error", err)
			return reconcile.Result{}, err
		}
		// A create the pool answered stalled may yet have made the box: it
		// is recorded and retried, its state and failure left as they were,
		// and settled only once it has stalled for stallSettleAfter (ADR
		// 26-12-12-853 §4).
		if r.retryStalled(ctx, sandbox, generation, err) {
			return reconcile.Result{}, err
		}
		if r.retryPoolComingBack(ctx, sandbox, generation, err) {
			return reconcile.Result{}, err
		}
		sandbox.ObservedGeneration = generation
		sandbox.RecordFailure(model.SandboxStateFailed, err.Error(), failureReason(err))
		if updateErr := r.settleCreate(ctx, sandbox, generation, firstCreate, provisionFailed); updateErr != nil {
			return reconcile.Result{}, updateErr
		}
		return reconcile.Result{}, err
	}

	// A create that landed ends any wait for its pool, whether it converges
	// below or parks for the client's push, so the next one this generation
	// runs — the push's re-run, a lost container rebuilt — is capped from its
	// own start, not this one's. It is cleared whatever this reconcile's copy
	// of the row says: another reconcile of the generation (a repair's own,
	// beside the engine's) can have recorded a wait after that copy was read.
	// The store's write is a no-op when nothing is recorded. A wait that other
	// reconcile records after this clear, its create failing once this one's
	// landed, is not cleared: the generation's next pool wait is then capped
	// from it, and at worst settles after one wait, as it did before the retry.
	if err := r.store.RecordSandboxPoolWait(ctx, sandbox, generation, nil); err != nil {
		return reconcile.Result{}, err
	}
	// Parked waiting for the client's push. The generation is fully handled —
	// there is nothing further to do until the client acts — so record it as
	// observed and arm the give-up timer off StateChangedAt.
	//
	// The question is whether the push is still outstanding, not what state the
	// sandbox is in: `awaiting_source` is where the resume starts from, and
	// createSandbox above leaves it in place rather than clearing it, so keying
	// on the state re-parked the sandbox it had just materialized the source
	// into. It then sat at `awaiting_source` forever — running, with its source
	// in place, and reported as still provisioning.
	if awaitingSourcePush(sandbox) {
		sandbox.ObservedGeneration = generation
		if err := r.updateAfterCreate(ctx, sandbox, generation, nil); err != nil {
			return reconcile.Result{}, err
		}
		return armSourceAwaitTimeout(sandbox), nil
	}

	// The container exists and matches the spec, which is the whole of what this
	// reconciler converges. `ready` says exactly that and nothing about power —
	// whether the container is running is the pool agent's to report, and it
	// already has: the create it just performed reported what it observed
	// before returning (ADR 0034 §4), so an unarchive that rebuilt a stopped
	// container reads `stopped` by the time this lands, without waiting for a
	// complete sync.
	sandbox.LastSuccessfulCreate = generation
	sandbox.SetState(model.SandboxStateReady)
	sandbox.ObservedGeneration = generation
	sandbox.ClearFailure()
	// An automatic repair that converges here has landed, and says so on its
	// record: that is what tells a later failure on this generation from the
	// repair's own (ADR 26-10-12-711 §4). Once, not on the observation-driven
	// ensures that still arrive on this generation.
	if repair := sandbox.AutomaticRepair; repair != nil && repair.Generation == generation && repair.LandedAt == nil {
		landed := time.Now().UTC()
		repair.LandedAt = &landed
	}
	if err := r.settleCreate(ctx, sandbox, generation, firstCreate, provisionReady); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

// stallSettleAfter is how long a create or teardown the pool answers stalled
// is retried before the reconciler settles it failed, with the last stall's
// message, counted from its generation's first stall (ADR 26-12-12-853 §4):
// the length of the pool's ceiling on a step that keeps moving. That is the
// box that never came to life, and the teardown that never took. It is apart
// from createPoolWaitCap: neither resets the other, and whichever runs out
// first settles the generation.
const stallSettleAfter = 2 * time.Hour

// retryStalled reports whether the create or teardown of generation, which
// failed with err, is retried as a stall rather than settled (ADR
// 26-12-12-853 §4): the pool answered it stalled (sandbox.ErrPoolOperationStalled),
// within stallSettleAfter of the generation's first stall. It records the
// stall, its first time and its latest message, under its own deadline, so a
// reconcile cut short still records it. The generation is left as it was:
// unobserved, or for an observed generation's rebuild unsettled, with its
// state and failure untouched, so a sandbox that has never run is still
// started by the create that lands. The caller returns err, so the engine
// runs it again under its backoff. Once the time has passed, the caller
// settles it as it settles any answered error.
//
// A stall that cannot be recorded is retried all the same: unlike a pool
// wait, a stall says the box may yet come up, and settling it then would be
// the permanent failure this exists to prevent.
func (r *SandboxReconciler) retryStalled(ctx context.Context, sb *model.Sandbox, generation int64, err error) bool {
	if !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		return false
	}
	now := time.Now().UTC()
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	since, recorded, recordErr := r.store.RecordSandboxStall(recordCtx, sb, generation, err.Error(), now)
	cancel()
	if recordErr != nil {
		slog.WarnContext(ctx, "record a sandbox operation the pool answered stalled", "sandboxId", sb.ID, "generation", generation, "error", recordErr)
		return true
	}
	if recorded && now.Sub(since) >= stallSettleAfter {
		slog.WarnContext(ctx, "sandbox operation settled failed: its pool answered it stalled for too long", "sandboxId", sb.ID, "generation", generation, "stalledSince", since, "error", err)
		return false
	}
	slog.WarnContext(ctx, "sandbox operation stalled on its pool; retrying", "sandboxId", sb.ID, "generation", generation, "stalledSince", since, "error", err)
	return true
}

// clearStall clears the generation's stall once the reconciler settles it
// (ADR 26-12-12-853 §4). It fails nothing: a stall left on a settled row is
// never shown (model.Sandbox.CurrentStall), and is cleared when it next lands.
func (r *SandboxReconciler) clearStall(ctx context.Context, sb *model.Sandbox, generation int64) {
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.store.ClearSandboxStall(clearCtx, sb, generation); err != nil {
		slog.WarnContext(ctx, "clear a settled sandbox's stall", "sandboxId", sb.ID, "generation", generation, "error", err)
	}
}

// createPoolWaitCap is how long the reconciler goes on retrying a create whose
// pool, one that has served before, is away, before it settles the create
// failed (#2281).
const createPoolWaitCap = 30 * time.Minute

// retryPoolComingBack reports whether the create of generation, which failed
// with err, is retried rather than settled: its wait ran out on a pool that has
// served before (PoolComingBack), within createPoolWaitCap of the first time
// it did.
//
// A server restart is the common case. Each pool's agent is handed over or its
// box re-applied with placement closed (`registering`), and a create in flight
// across it — its intent durable, the pool still holding its machine — spent
// its wait in that window and was settled failed, needing a repair (#2281).
// Retried, it is left as it was, apart from the wait's start recorded the
// first time: no failure, its state kept, so a sandbox that has never run is
// still started by the create that lands, and no generation newly observed.
// The caller returns err, so the engine runs it again under its backoff. Once
// the cap has passed, the caller settles it failed with err, the last
// attempt's account.
func (r *SandboxReconciler) retryPoolComingBack(ctx context.Context, sb *model.Sandbox, generation int64, err error) bool {
	var comingBack *PoolComingBack
	if !errors.As(err, &comingBack) {
		return false
	}
	now := time.Now().UTC()
	since := now
	if sb.PoolWaitGeneration == generation && sb.PoolWaitSince != nil {
		since = *sb.PoolWaitSince
	} else {
		// Under its own deadline, so a reconcile cut short still records the
		// start of the wait it spent.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		recordErr := r.store.RecordSandboxPoolWait(recordCtx, sb, generation, &since)
		cancel()
		if recordErr != nil {
			// Without its start the wait has no cap: settle it as before.
			slog.WarnContext(ctx, "record a sandbox create's wait for its pool", "sandboxId", sb.ID, "poolId", comingBack.PoolID, "error", recordErr)
			return false
		}
	}
	if now.Sub(since) >= createPoolWaitCap {
		slog.WarnContext(ctx, "sandbox create failed: its pool did not come back in time", "sandboxId", sb.ID, "poolId", comingBack.PoolID, "waitingSince", since, "error", err)
		return false
	}
	slog.WarnContext(ctx, "sandbox create waits for its pool to come back; retrying", "sandboxId", sb.ID, "poolId", comingBack.PoolID, "waitingSince", since, "error", err)
	return true
}

// createNotAnswered is whether a create failed without the pool taking it, so
// it is retried with no ceiling rather than settled: the pool's agent is older
// than this server (the window of an upgrade, in which the server restarts
// first and the pool's agent is replaced after it), or the pool is not
// reachable and has never registered. A pool that has served before is
// PoolComingBack instead, which retryPoolComingBack retries under
// createPoolWaitCap, however unreachable its agent. Each wait holds a reconcile
// slot, which is why the sandbox type's slots are partitioned by pool
// (Service.RegisterJobs, ADR 26-12-10-666).
func createNotAnswered(err error) bool {
	if errors.Is(err, ErrPoolAgentUnsupported) {
		return true
	}
	return errors.Is(err, sandbox.ErrPoolNotReachable) && !errors.As(err, new(*PoolComingBack))
}

// failureReason classifies a failed reconcile for the client that has to act on
// it. Only a failure a client can do something specific about gets a reason; the
// rest are recorded with the message alone.
func failureReason(err error) string {
	if errors.Is(err, ErrImageUnavailable) {
		return model.FailureReasonImageUnavailable
	}
	return ""
}

// The image pin moves in exactly one place: UpgradeSandbox. There is
// deliberately no reconciler-side re-pin. An implicit one would be a control
// plane rescue for a condition only the pool agent can detect — whether the
// pinned image can actually be run there — and it would fire on reconciles a
// user never asked for (ADR 0021 §§2, 5).

func (r *SandboxReconciler) delete(ctx context.Context, sandbox *model.Sandbox, generation int64) error {
	if sandbox.State == model.SandboxStateDeleted && sandbox.Converged() {
		return r.softDelete(ctx, sandbox, generation)
	}

	// A purge a server before #928 settled as failed is converged, so a retry
	// that failed again would read as recorded and settle once more, keeping
	// that server's error and the scan's interval for backoff. The scan
	// re-drives it; it starts over here as fresh delete intent, which clears
	// the old failure, the way a retention's expiry submits one.
	if sandbox.Converged() && sandbox.ErrorMessage != nil {
		updated, err := r.recordDeleteIntent(ctx, sandbox, generation)
		if err != nil {
			return err
		}
		sandbox, generation = updated, updated.Generation
	}
	if err := r.deleteSandbox(ctx, sandbox); err != nil {
		// A purge is never settled: whatever stopped the removal — the pool's
		// host away, its proxy, an agent not yet upgraded, the pool's own
		// failure — it is retried until the pool confirms the data is gone
		// (ADR 0022 §3, ADR 26-11-03-724 §2). The one purge that needs no
		// confirmation is on a pool whose provider type this server cannot
		// build, which deleteSandbox answers without asking (ADR 26-12-03-800
		// §4). Settled, nothing retried it,
		// and a retention's purge has no one to purge again. Like a teardown
		// the pool did not answer it records no failure, so the sandbox reads
		// `deleting`, not `error`, while it waits. Why it waits is kept apart
		// from the failure, in the sandbox's delete error, which the next
		// attempt overwrites (ADR 26-12-05-146 §1).
		r.recordDeleteError(ctx, sandbox, err)
		return err
	}
	sandbox.ObservedGeneration = generation
	sandbox.SetState(model.SandboxStateDeleted)
	sandbox.ClearFailure()
	if err := r.update(ctx, sandbox, generation); err != nil {
		return err
	}
	return r.softDelete(ctx, sandbox, generation)
}

// recordDeleteError keeps why an attempt to remove the sandbox failed on it
// (ADR 26-12-05-146 §1). An attempt cut short by its own context says nothing
// about the pool, so it is not kept. Failing to keep it fails nothing: the
// purge is retried either way, and the next attempt writes it again.
func (r *SandboxReconciler) recordDeleteError(ctx context.Context, sandbox *model.Sandbox, cause error) {
	if ctx.Err() != nil {
		return
	}
	if err := r.store.RecordSandboxDeleteError(ctx, sandbox.ProjectID, sandbox.ID, cause.Error(), time.Now()); err != nil {
		slog.Warn("record sandbox delete error", "project", sandbox.ProjectID, "sandbox", sandbox.ID, "error", err)
	}
}

func (r *SandboxReconciler) softDelete(ctx context.Context, sandbox *model.Sandbox, generation int64) error {
	// The bindings handed on under its delegate bindings go with it, and the
	// discoboxes holding them are marked to drop what they delivered.
	markHolders := store.OnBindingsDeleted(func(txStore *store.Store, txDB *gorm.DB, deleted []model.SecretBinding) error {
		return markBindingHoldersTx(ctx, r.engine, txStore, txDB, sandbox.ProjectID, deleted)
	})
	if err := r.store.DeleteSandbox(ctx, sandbox.ProjectID, sandbox.ID, store.WithGeneration(generation), markHolders); err != nil {
		if errors.Is(err, store.ErrGenerationConflict) {
			return reconcile.Superseded("sandbox generation changed")
		}
		return err
	}
	return nil
}

// updateAfterCreate is update for the write that follows a create attempt, and
// queues one more egress push in its transaction (ADR 26-10-01-032 §5). The
// create carried the policy as it was merged when it started; a level change
// committed since may have been pushed, and taken by the pool, before the
// create's own write replaced it — so the last word has to be a push merged
// after it. It is queued with this write, failed creates included, because
// this is what saves the provider state the push finds the pool by: queued any
// earlier, it could run first, find no provider state, and settle as though
// the sandbox were not yet built.
//
// within, when not nil, runs first in the same transaction.
func (r *SandboxReconciler) updateAfterCreate(ctx context.Context, sandbox *model.Sandbox, generation int64, within func(*store.Store, *gorm.DB) error) error {
	if err := r.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if within != nil {
			if err := within(txStore, txDB); err != nil {
				return err
			}
		}
		if err := txStore.UpdateSandbox(ctx, sandbox, store.WithGeneration(generation)); err != nil {
			return err
		}
		// A create that landed, or one settled, ends the generation's stall
		// (ADR 26-12-12-853 §4), in the write that says so: a stall left
		// on a converged generation would start the clock of a later
		// rebuild of it already run out. A repair's teardown landing does
		// not end it, since a retry runs the teardown again and the two
		// share one clock.
		if err := txStore.ClearSandboxStall(ctx, sandbox, generation); err != nil {
			return err
		}
		if sandbox.LastSuccessfulCreate > 0 {
			if err := txStore.RecordSuccessfulSandboxCreate(ctx, sandbox.ProjectID, sandbox.ID, sandbox.LastSuccessfulCreate); err != nil {
				return err
			}
		}
		if r.engine == nil {
			return nil
		}
		return r.engine.MarkDirtyTx(ctx, txDB, SandboxProxyPolicyResourceType, SandboxDirtyID(sandbox.ProjectID, sandbox.ID))
	}); err != nil {
		if errors.Is(err, store.ErrGenerationConflict) {
			return reconcile.Superseded("sandbox generation changed")
		}
		return err
	}
	return nil
}

// snapshotPendingRetry is how often a create the pool answered as waiting for
// its plan's snapshot is asked again, so a box starts soon after the
// snapshot is published.
const snapshotPendingRetry = 10 * time.Second

// awaitSnapshot records that the pool is not making the sandbox until the
// snapshot of its plan is built, and asks again after snapshotPendingRetry.
// It is a wait, not a failure: the sandbox keeps its state, its generation
// stays unobserved and no error is recorded. The progress it stamps is what a
// client attaching reads (the stall budget of `admin box create --wait`
// restarts on it), so the wait is the pool's ceiling and not that budget.
func (r *SandboxReconciler) awaitSnapshot(ctx context.Context, sandbox *model.Sandbox, generation int64, reason string) (reconcile.Result, error) {
	// A map, not the generated type: an unset optional field of it does not
	// marshal on its own.
	progress, err := json.Marshal(map[string]string{
		"phase":  string(serverapi.SandboxProvisionPhaseWaitingForSnapshot),
		"reason": reason,
	})
	if err != nil {
		return reconcile.Result{}, err
	}
	if err := r.store.RecordSandboxProvisionProgress(ctx, sandbox.ProjectID, sandbox.ID, generation, progress, time.Now()); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.RequeueAfter(snapshotPendingRetry), nil
}

func (r *SandboxReconciler) update(ctx context.Context, sandbox *model.Sandbox, generation int64) error {
	if err := r.store.UpdateSandbox(ctx, sandbox, store.WithGeneration(generation)); err != nil {
		if errors.Is(err, store.ErrGenerationConflict) {
			return reconcile.Superseded("sandbox generation changed")
		}
		return err
	}
	return nil
}

const defaultSandboxStopTimeout = 30 * time.Second

var (
	ErrNoSandboxCapacity = errors.New("no sandbox capacity available")
	ErrNoWorkerCapacity  = ErrNoSandboxCapacity
)

// createSandbox brings the sandbox's container into existence and parks it if
// its source has not arrived yet. It never starts anything: power is not this
// reconciler's business (ADR 0017 §9).
func (r *SandboxReconciler) createSandbox(ctx context.Context, sb *model.Sandbox, start bool) error {
	provider, err := r.resolveProvider(ctx, sb)
	if err != nil {
		return err
	}
	if provider == nil {
		now := time.Now().UTC()
		sb.LastActiveAt = &now
		return nil
	}
	secretState, err := r.store.OpenSandboxSecretState(ctx, sb)
	if err != nil {
		return err
	}
	secretState, err = r.ensureSandboxCreated(ctx, sb, provider, secretState, start)
	if err != nil {
		return err
	}
	if awaitingSourcePush(sb) {
		if len(secretState) > 0 {
			sb.SecretState = secretState
		}
		return parkForSourcePush(sb)
	}
	now := time.Now().UTC()
	sb.LastActiveAt = &now
	return nil
}

// startsOnCreate is whether the create about to be sent asks for a start:
// it is the sandbox's first (firstCreate), and nobody stopped the sandbox
// while it had yet to converge (model.Sandbox.StoppedBeforeRun). It reads the
// row again, from the primary, because sb was read when the reconcile began
// and a stop may have landed since. The epoch it answers with is the one that
// decision was made on: the pool refuses the create if a stop or a start has
// moved it by the time the create runs there (sandbox.ErrStartNotAuthorized).
func (r *SandboxReconciler) startsOnCreate(ctx context.Context, sb *model.Sandbox, firstCreate bool) (bool, *int64, error) {
	if !firstCreate {
		return false, nil, nil
	}
	current, err := r.store.GetSandbox(ctx, sb.ProjectID, sb.ID, store.SandboxFromPrimary())
	if err != nil {
		return false, nil, fmt.Errorf("read whether the sandbox was stopped: %w", err)
	}
	if current.StoppedBeforeRun {
		return false, nil, nil
	}
	return true, &current.WakeEpoch, nil
}

func (r *SandboxReconciler) ensureSandboxCreated(ctx context.Context, sb *model.Sandbox, provider Provider, secretState []byte, start bool) ([]byte, error) {
	ref := sandboxRefFromSandbox(sb)
	// Materialize the sandbox's bindings on the way up. The marks a binding
	// change makes reach the sandboxes present at that moment; this catches
	// what they missed — a sandbox archived across the change — before the
	// create options below read the sentinels.
	if err := r.store.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
		_, err := materializeSandboxSecrets(ctx, txStore, sb)
		return err
	}); err != nil {
		return secretState, fmt.Errorf("materialize sandbox secrets: %w", err)
	}
	createOpts, err := r.createOptionsFromSandbox(ctx, sb)
	if err != nil {
		return secretState, err
	}
	if createOpts.Start, ref.StartEpoch, err = r.startsOnCreate(ctx, sb, start); err != nil {
		return secretState, err
	}
	if sb.SourceDeliveredAt == nil {
		for _, delivery := range sb.SourceDeliveries {
			if delivery.Status != sourcecache.Delivered {
				createOpts.PullSources = true
				break
			}
		}
	}
	runtimeSandbox, state, err := provider.Create(ctx, ref, secretState, createOpts)
	// The create carried the bindings as they were when it started. A change
	// since may have been delivered before it landed and overwritten by it;
	// the check marks the delivery again. It runs whether or not the create
	// succeeded: one that fails late, a replacing create whose old box keeps
	// running, has already staged its bindings over the push. A check that
	// cannot be made is logged rather than failing the sandbox for it.
	if markErr := markSentinelsIfStale(ctx, r.store, r.engine, sb, sentinelSend{Sentinels: createOpts.Sentinels, SecretEnv: createOpts.SecretEnv, RawSecrets: createOpts.RawSecrets, Grants: createOpts.SentinelGrants, Generations: createOpts.SentinelGenerations, Metadata: createOpts.SecretMetadata}); markErr != nil {
		slog.WarnContext(ctx, "check delivered sentinel grants", "sandboxId", sb.ID, "error", markErr)
	}
	if err != nil && !errors.Is(err, ErrAlreadyExists) {
		return secretState, err
	}
	// A start that took the stop back while this create was under way may have
	// found nothing on the pool to start, and it counts on the create to start
	// the box. This one did not ask for a start, so it is sent again. A start
	// admitted after this read finds the box on the pool.
	if start && !createOpts.Start {
		takenBack, _, err := r.startsOnCreate(ctx, sb, start)
		if err != nil {
			return secretState, err
		}
		if takenBack {
			return secretState, fmt.Errorf("%w: the sandbox was started while a create that does not start it was under way", ErrStartNotAuthorized)
		}
	}
	if len(state) > 0 || secretState != nil {
		sb.SecretState = state
		secretState = state
	}
	if runtimeSandbox != nil {
		setProviderState(sb, runtimeSandbox)
		if sb.SourceDeliveredAt == nil {
			if sb.SourceDeliveries == nil {
				sb.SourceDeliveries = map[string]sourcecache.Delivery{}
			}
			for slug, result := range runtimeSandbox.SourceDeliveries {
				if sb.SourceDeliveries[slug].Status != sourcecache.Delivered {
					sb.SourceDeliveries[slug] = result
				}
			}
			all := true
			for _, entry := range clientDeliveredSources(sb) {
				if entry.source.Slug == nil || sb.SourceDeliveries[*entry.source.Slug].Status != sourcecache.Delivered {
					all = false
				}
			}
			if all && len(clientDeliveredSources(sb)) > 0 {
				now := time.Now().UTC()
				sb.SourceDeliveredAt = &now
			}
		}
	}
	return secretState, nil
}

func (r *SandboxReconciler) deleteSandbox(ctx context.Context, sb *model.Sandbox) error {
	// A box on a pool whose provider type this server cannot build is
	// deleted as its row alone, as its pool is: nothing this server could
	// build reaches what it ran (ADR 26-12-03-800 §4). It is the one delete
	// written without a provider's confirmation, so it says so in the log:
	// whatever the box ran, if anything still runs it, is left running. A
	// buildable type that fails to build is not this, and is retried below.
	// Every type is registered before the engine runs (service.New), so a
	// type this server builds is never taken for one it cannot.
	if r.manager != nil && sb.Pool != nil && sb.Pool.ProviderInstance != nil && !r.manager.Buildable(sb.Pool.ProviderInstance.Type) {
		slog.WarnContext(ctx, "deleting a sandbox as its row alone: this server cannot build its pool's provider type, so nothing it ran was removed",
			"sandboxId", sb.ID, "poolId", sb.PoolID, "providerType", sb.Pool.ProviderInstance.Type)
		sb.SecretState = nil
		sb.ProviderState = nil
		return nil
	}
	provider, err := r.resolveProvider(ctx, sb)
	if err != nil {
		return err
	}
	if provider == nil {
		return nil
	}
	secretState, err := r.store.OpenSandboxSecretState(ctx, sb)
	if err != nil {
		return err
	}
	// Remove returns only once the provider has confirmed the container and the
	// sandbox's data are both gone (ADR 0022 §3). Everything after this point —
	// the deleted state, and then the row itself — is written on the strength of
	// that confirmation, so an error here must not be swallowed. (The row-only
	// delete above is the exception: there is no provider to confirm.) ErrNotFound is
	// the one exception: a provider that never heard of the sandbox is not
	// holding data for it.
	state, err := provider.Remove(ctx, sandboxRefFromSandbox(sb), secretState)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	sb.SecretState = state
	if len(state) == 0 {
		sb.ProviderState = nil
	}
	return nil
}

func (r *SandboxReconciler) resolveProvider(ctx context.Context, sb *model.Sandbox) (Provider, error) {
	if r == nil {
		return nil, nil
	}
	if r.manager != nil {
		return r.manager.ResolveForSandbox(ctx, sb)
	}
	return r.provider, nil
}

func sandboxRefFromSandbox(sb *model.Sandbox) SandboxRef {
	return SandboxRef{
		SandboxID: sb.ID,
		ProjectID: sb.ProjectID,
		PoolID:    sb.PoolID,
	}
}

func (r *SandboxReconciler) createOptionsFromSandbox(ctx context.Context, sb *model.Sandbox) (CreateOptions, error) {
	opts := CreateOptions{
		Labels: map[string]string{
			"discobox.project_id": sb.ProjectID,
			"discobox.sandbox_id": sb.ID,
		},
	}
	opts.Delivery = sandboxDelivery(sb)
	opts.PoolID = sb.PoolID
	opts.Platform = sb.Platform
	opts.Name = sb.Name
	opts.Description = sb.Description
	opts.Tags = sb.Tags
	opts.MetaName = sb.MetaName
	opts.HarnessConfigID = sb.HarnessConfigID
	opts.HarnessChangeID = sb.HarnessChangeID
	opts.Model = sb.Model
	opts.ModelServiceTier = sb.ModelServiceTier
	opts.ModelReasoningLevel = sb.ModelReasoningLevel
	opts.Prompt = sb.Prompt
	if sb.Env != nil {
		opts.Env = make(map[string]string, len(sb.Env))
		for key, value := range sb.Env {
			opts.Env[key] = value
		}
	}
	if r.serverPeerID != "" {
		if opts.Env == nil {
			opts.Env = map[string]string{}
		}
		address := endpoint.SandboxAddress{Server: endpoint.SchemeDiscobox + "://" + r.serverPeerID, Sandbox: sb.ID}
		opts.Env[endpoint.EnvSandboxAddress] = address.String()
	}
	if r.store != nil {
		// A failed read must fail the reconcile, not degrade to "no secrets":
		// a sandbox launched without its assignments never gets them (the
		// fingerprint excludes assignments, so a later reconcile sees no
		// drift), while a returned error just retries the reconcile.
		send, err := readSentinelSend(ctx, r.store, sb)
		if err != nil {
			return CreateOptions{}, err
		}
		opts.Sentinels, opts.SecretEnv, opts.RawSecrets = send.Sentinels, send.SecretEnv, send.RawSecrets
		opts.SentinelGrants, opts.SentinelGenerations, opts.SecretMetadata = send.Grants, send.Generations, send.Metadata
		opts.SSHIdentities = send.SSHIdentities
		// Merged from the levels as they stand, so a new container is restricted
		// from its first request (ADR 26-10-01-032 §5). A failed read fails the
		// reconcile rather than running unrestricted.
		policy, err := r.store.EffectiveSandboxEgress(ctx, sb)
		if err != nil {
			return CreateOptions{}, err
		}
		opts.Egress = policy
		if opts.Destinations, err = destinationRule(ctx, r.store, r.manager, sb); err != nil {
			return CreateOptions{}, err
		}
		if opts.ProvisionEgress, err = r.store.ProvisionEgress(ctx, sb); err != nil {
			return CreateOptions{}, err
		}
		// Its project's gateways, for the same reason (ADR 26-10-16-470 §5).
		if opts.Gateways, err = sandboxGateways(ctx, r.store, sb.ProjectID); err != nil {
			return CreateOptions{}, err
		}
	}
	opts.Source = sb.Source
	opts.SourceCodeReferences = sb.SourceCodeReferences
	if sb.Origin != nil {
		opts.SourceDataKey = sourceDataKey(sb.Origin.HostID, sb.Source)
		if len(sb.SourceCodeReferences) > 0 {
			opts.SourceCodeReferenceDataKeys = make(map[string]string, len(sb.SourceCodeReferences))
			for name, source := range sb.SourceCodeReferences {
				if key := sourceDataKey(sb.Origin.HostID, &source); key != "" {
					opts.SourceCodeReferenceDataKeys[name] = key
				}
			}
		}
	}
	opts.UserName = sb.UserName
	opts.UserUID = sb.UserUID
	opts.UserGID = sb.UserGID
	opts.UserGroupName = sb.UserGroupName
	opts.UserAdditionalGroups = append([]string(nil), sb.UserAdditionalGroups...)
	opts.HomeDirectory = sb.HomeDirectory
	opts.GitUserName = sb.GitUserName
	opts.GitUserEmail = sb.GitUserEmail
	opts.Skills = sb.Skills
	opts.SkillsSources = append([]model.SkillsSource(nil), sb.SkillsSources...)
	opts.Features = maps.Clone(sb.Features)
	opts.Size = Size{CPUVCPUs: sb.CPUVCPUs, MemoryBytes: sb.MemoryBytes}
	if sb.HarnessConfigID != nil && r.store != nil {
		// A load failure is not swallowed: the pool agent refuses a create with
		// no resolved harness config, so quietly omitting one would turn a
		// missing config row into an agent-side error about a request this side
		// built wrong.
		cfg, err := r.store.GetHarnessConfig(ctx, sb.ProjectID, *sb.HarnessConfigID)
		if err != nil {
			return CreateOptions{}, fmt.Errorf("resolve harness config %s for sandbox %s: %w", *sb.HarnessConfigID, sb.ID, err)
		}
		// Its harness's usage routes go to the pool proxy with its egress,
		// so its first model response is counted (ADR 26-12-01-953 §3).
		opts.UsageRoutes = cfg.ImageUsageRoutes
		// A config the move has not reached yet still delivers what
		// save-back saved, over its Files, with the credential documents
		// it saved them under (ADR 26-12-18-506 §3); a moved one has none.
		opts.ResolvedHarnessConfig = &ResolvedHarnessConfig{
			Credentials:      cfg.CredentialDeclaration(),
			ID:               cfg.ID,
			Name:             cfg.Name,
			RunCommand:       cfg.RunCommand,
			RelaunchCommand:  cfg.RelaunchCommand,
			Files:            cfg.Files,
			ConfiguredFiles:  cfg.SavedFiles,
			FileOverrides:    cfg.FileOverrides,
			Secrets:          cfg.Secrets,
			Env:              cfg.EffectiveEnv(),
			Volumes:          cfg.Volumes,
			AdditionalGroups: cfg.AdditionalGroups,
		}
	}
	opts.SpecFingerprint = sourceDataFingerprint(specFingerprint(sb), opts.SourceDataKey, opts.SourceCodeReferenceDataKeys)
	return opts, nil
}

// specFingerprint is what the pool compares a sandbox's container against
// (ADR 0017 §5): the delivered fingerprint of a sandbox its pool delivers its
// bundles to, and its manifest's otherwise (SandboxManifest). It turns on the
// bundles alone, never on the agent: a sandbox whose agent is not pinned yet
// is sent nothing and keeps its container, rather than being rebuilt for a
// fingerprint that changed form.
func specFingerprint(sb *model.Sandbox) string {
	if len(sandboxBundles(sb)) > 0 {
		return sb.DeliveredFingerprint()
	}
	return sb.Fingerprint()
}

// sourceDataFingerprint makes the source-scoped mounts part of the runtime
// spec. Sandboxes created before source data existed therefore rebuild once
// instead of retaining a container that can never see the new mounts.
func sourceDataFingerprint(base, primary string, refs map[string]string) string {
	if primary == "" && len(refs) == 0 {
		return base
	}
	payload, err := json.Marshal(struct {
		Version int               `json:"version"`
		Base    string            `json:"base"`
		Primary string            `json:"primary,omitempty"`
		Refs    map[string]string `json:"refs,omitempty"`
	}{Version: 1, Base: base, Primary: primary, Refs: refs})
	if err != nil {
		return "unfingerprintable-source-data"
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func setProviderState(sb *model.Sandbox, runtimeSandbox *Sandbox) {
	data, err := json.Marshal(runtimeSandbox)
	if err != nil {
		return
	}
	sb.ProviderState = data
}

// sandboxHasNeverRun reports whether a sandbox has yet to run for the first
// time, which is the one case where creating it also starts it (see ensure).
//
// Pending is the obvious case. Awaiting-source is the same thing interrupted:
// the sandbox was created, parked for its client's push, and has been waiting
// ever since. Resuming it is still its first start.
//
// It reads the existence axis, not the runtime one, and that is the point: a
// sandbox that has reached `ready` has been created once already, so a later
// ensure — a re-pin, a spec change, a rebuild after the container was lost —
// rebuilds without starting, whatever the runtime last reported.
func sandboxHasNeverRun(state string) bool {
	return state == model.SandboxStatePending || state == model.SandboxStateAwaitingSource
}

// sandboxDelivery is what the sandbox is pinned to as its pool addresses
// it: its agent and its bundles in order. A pin with no content digest has
// nothing to fetch, and a box can be delivered only what it can fetch: a
// sandbox with such a pin, or with no agent, is sent nothing, as a sandbox
// from before bundles is, and its pool keeps the container it has but builds
// it no other until it is pinned (ADR 26-10-16-423 §§7, 10, ADR 26-10-24-953
// §2).
func sandboxDelivery(sb *model.Sandbox) Delivery {
	bundles := sandboxBundles(sb)
	agent := sb.AgentPin()
	if len(bundles) == 0 || agent.Name() == "" || !imagecache.IsDigest(agent.Digest) {
		return Delivery{}
	}
	return Delivery{Agent: BundlePin{Name: agent.Name(), Digest: agent.Digest}, Bundles: bundles}
}

// sandboxBundles is the bundles the sandbox applies, in order, as its pool
// addresses them; none when any of them has no content digest.
func sandboxBundles(sb *model.Sandbox) []BundlePin {
	var pins []BundlePin
	for _, pin := range sb.BundlePins() {
		name := pin.Name()
		if name == "" {
			continue
		}
		if !imagecache.IsDigest(pin.Digest) {
			return nil
		}
		pins = append(pins, BundlePin{Name: name, Digest: pin.Digest})
	}
	return pins
}
