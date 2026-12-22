package pools

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// ControlPlane is the TRUSTED pool surface: it owns pool lifecycle intent
// (generation bumps + dirty marks, atomically) and implements
// sandbox.PoolManager, the narrow interface handed to provider drivers.
// Unlike pools.Service (the HTTP-facing API surface, which validates
// untrusted input and speaks apperrors), the control plane takes ids from
// persisted rows at face value and returns plain domain errors.
type ControlPlane struct {
	OutboundDefaults pooloutbound.Defaults
	store            *store.Store
	engine           *reconcile.Engine
	agentAuth        *poolagentauth.Manager
	boxes            PoolBoxes
	// upgrades is what the reconciler tells how a pool's reconcile settled,
	// and the server's health asks which pools are still upgrading.
	upgrades *UpgradeWatch
}

// PoolBoxes is what a pool's box is placed with: the release's agent and the
// pool's bundles (ADR 26-10-24-953 §2), which the asset service resolves.
type PoolBoxes interface {
	PoolBox(ctx context.Context, platform imagecache.Platform) (sandbox.PoolBox, error)
}

func NewControlPlane(appStore *store.Store, manager *sandbox.ProviderManager, engine *reconcile.Engine) *ControlPlane {
	return &ControlPlane{store: appStore, engine: engine, upgrades: NewUpgradeWatch(appStore, manager)}
}

// Upgrades is the watch of the pools this server run has not yet brought onto
// its agent (ADR 26-11-14-624).
func (s *ControlPlane) Upgrades() *UpgradeWatch {
	return s.upgrades
}

func (s *ControlPlane) SetAgentAuthManager(manager *poolagentauth.Manager) {
	s.agentAuth = manager
}

// SetPoolBoxes gives the control plane what a pool's box is placed with.
func (s *ControlPlane) SetPoolBoxes(boxes PoolBoxes) {
	s.boxes = boxes
}

// RegisterJobs installs the pool reconciler on the level-triggered reconcile
// engine. sandboxes is what the reconciler hands a pool it makes able to take
// its sandboxes' due wakes.
func (s *ControlPlane) RegisterJobs(providerManager *sandbox.ProviderManager, sandboxes SandboxDelivery) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}

	return s.engine.Register(PoolResourceType, NewPoolReconciler(s.store, providerManager, s, sandboxes), reconcile.WithErrorType(sandbox.ReconcileErrorType))
}

func (s *ControlPlane) GetPool(ctx context.Context, projectID, poolID string) (*model.Pool, error) {
	return s.store.WithPrimaryRead().GetPool(ctx, projectID, poolID)
}

// ListPoolsForProviderInstance reads the primary: a provider's drift watcher
// removes the runtime of any pool missing from this list, and a replica that
// has not yet seen a new pool's row would have it remove that pool's fresh
// container (#1473).
func (s *ControlPlane) ListPoolsForProviderInstance(ctx context.Context, projectID, providerID string) ([]model.Pool, error) {
	return s.store.WithPrimaryRead().ListPoolsForProviderInstance(ctx, projectID, providerID)
}

// ListPools reads the primary for the same reason: pool-sync hands the agent
// this list as the pools that exist, and the agent reaps what it leaves out.
// Its read time is also the cutoff the agent spares what was made after, and a
// replica's set is older than that time by its lag, so a pool committed in the
// lag would be missing from a set that claims to postdate it.
func (s *ControlPlane) ListPools(ctx context.Context, projectID string) ([]model.Pool, error) {
	return s.store.WithPrimaryRead().ListPools(ctx, projectID)
}

func (s *ControlPlane) SchedulablePoolForSandbox(ctx context.Context, sb *model.Sandbox) (*model.Pool, error) {
	return s.store.SchedulablePoolForSandbox(ctx, sb)
}

func (s *ControlPlane) GetProject(ctx context.Context, projectID string) (*model.Project, error) {
	return s.store.GetProject(ctx, projectID)
}

func (s *ControlPlane) GetSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error) {
	return s.store.GetSandboxProviderInstance(ctx, projectID, providerID)
}

func (s *ControlPlane) CountSandboxesForPool(ctx context.Context, projectID, poolID string) (int64, error) {
	return s.store.CountSandboxesForPool(ctx, projectID, poolID)
}

func (s *ControlPlane) EnrollPool(ctx context.Context, poolID, publicKey string) error {
	_, err := s.store.EnrollPool(ctx, poolID, publicKey)
	return err
}

func (s *ControlPlane) RecordPoolHost(ctx context.Context, poolID string, runtimeState model.RawJSON, credential *model.PoolHostCredential, machineSize *model.PoolMachineSize) error {
	return s.store.RecordPoolHost(ctx, poolID, runtimeState, credential, machineSize)
}

func (s *ControlPlane) PoolBox(ctx context.Context, platform imagecache.Platform) (sandbox.PoolBox, error) {
	if s.boxes == nil {
		return sandbox.PoolBox{}, errors.New("this server has nothing to place a pool's box with")
	}
	return s.boxes.PoolBox(ctx, platform)
}

func (s *ControlPlane) EnsureAgentTrustKey(ctx context.Context) (string, error) {
	if s.agentAuth == nil {
		return "", nil
	}
	return s.agentAuth.EnsureTrustKey(ctx)
}

func (s *ControlPlane) AgentIssuerKey(ctx context.Context) (ed25519.PrivateKey, error) {
	if s.agentAuth == nil {
		return nil, errors.New("this server signs no pool-agent requests")
	}
	return s.agentAuth.IssuerKey(ctx)
}

func (s *ControlPlane) CreateAgentToken(ctx context.Context, claims poolagentauth.TokenClaims) (string, error) {
	if s.agentAuth == nil {
		return "", nil
	}
	return s.agentAuth.CreateToken(ctx, claims)
}

func (s *ControlPlane) CreateSandboxAgentToken(ctx context.Context, claims poolagentauth.TokenClaims) (string, error) {
	if s.agentAuth == nil {
		return "", nil
	}
	return s.agentAuth.CreateSandboxAgentToken(ctx, claims)
}

// SchedulePoolReconciliation marks the pool dirty (drift-driven reconcile, no
// intent change).
//
// Drift-driven is why this does not shorten a failure backoff. Every caller
// here is reacting to a pool that would not serve them -- an agent client that
// would not connect, a scheduler that found no capacity -- so they all fire
// exactly when the pool is already failing, and there are as many of them as
// there are sandboxes on it. Letting each one cancel the backoff turns one
// broken pool into a retry loop that runs as fast as the failure returns. What
// they want is for the pool to be reconciled, not for it to be reconciled now;
// new intent (SchedulePoolRepair, SubmitPoolDelete) is what means now.
func (s *ControlPlane) SchedulePoolReconciliation(ctx context.Context, projectID, poolID string) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}
	return s.engine.MarkDirtyDrift(ctx, PoolResourceType, PoolDirtyID(projectID, poolID))
}

// SchedulePoolStartupPass marks the pool for its first reconcile of this
// server run, eligible now even when the pool is backing off from a failure
// the last run recorded (ADR 26-12-08-903 §1).
//
// A server start is not new intent, but neither is it an observer reacting to
// a failing pool: it comes once per run, so it cannot become the retry loop
// SchedulePoolReconciliation guards against, and without it a pool that was
// failing when the server stopped waits out the old backoff before this run
// has any evidence of it to report. It keeps the failure count and moves no
// generation, so a pass that fails again backs off from where it had got to
// (§2). The attempt pacing a never-registered pool records on its own row is
// not the engine's backoff and still holds.
func (s *ControlPlane) SchedulePoolStartupPass(ctx context.Context, projectID, poolID string) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}
	return s.engine.MarkDirty(ctx, PoolResourceType, PoolDirtyID(projectID, poolID))
}

// MarkPoolTx marks the pool dirty with intent, in the caller's transaction:
// a write that changes what the pool should be (its own settings, or its
// provider instance's credential or endpoint). Unlike
// SchedulePoolReconciliation it cuts a failure backoff, so a pool failing on
// what the write fixes is retried now rather than when its backoff runs out.
func (s *ControlPlane) MarkPoolTx(ctx context.Context, txDB *gorm.DB, projectID, poolID string) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}
	return s.engine.MarkDirtyTx(ctx, txDB, PoolResourceType, PoolDirtyID(projectID, poolID))
}

// A pool's timer form is deliberately absent. "Re-check this pool at T" is the
// reconciler's own business and belongs in the Result it returns, where the
// engine can arm it on the row it already holds; routing it back through a mark
// is how a reconcile ends up marking itself (reconcile.ErrSelfMark).

// ReportPoolProvisionProgress records what a driver is doing to bring a pool
// host up, for a client waiting on it.
//
// Display only, so a report that cannot be stored is dropped rather than
// failing the reconcile that produced it: the work is going fine, and the only
// casualty is a status line that stays on its previous phase.
func (s *ControlPlane) ReportPoolProvisionProgress(ctx context.Context, poolID string, progress sandbox.PoolProvisionProgress) error {
	encoded, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	return s.store.RecordPoolProvisionProgress(ctx, poolID, encoded, time.Now().UTC())
}

// SchedulePoolRepair re-drives a failed pool as NEW INTENT: it bumps the
// generation and marks the pool dirty in one transaction.
//
// The generation bump is what makes a queued retry observable on the row:
// with it, a pending repair reads as ObservedGeneration < Generation until the
// reconciler attempts it, so schedulers can tell a pending retry from a
// settled failure. Repair is idempotent: a pool whose latest generation has
// not been attempted yet is only marked dirty.
func (s *ControlPlane) SchedulePoolRepair(ctx context.Context, poolID, reason string) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}
	return s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		pool, err := txStore.GetPoolByID(ctx, poolID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// A settled failure needs new intent to get another attempt: the
		// reconciler already gave up on the recorded generation, so a bare
		// dirty mark would be re-converged as "still failed" (ADR 0017 §4).
		if pool.ErrorMessage != nil && pool.Converged() {
			previousGeneration := pool.Generation
			pool.IncrementGeneration()
			pool.RecordIntent(pool.DesiredState)
			slog.InfoContext(ctx, "re-driving a settled pool failure", "poolId", pool.ID, "reason", reason)
			if err := txStore.UpdatePoolIntentWithGeneration(ctx, pool, previousGeneration); err != nil {
				if errors.Is(err, store.ErrGenerationConflict) {
					return nil // concurrent intent already re-drove the pool
				}
				return err
			}
		}
		return s.engine.MarkDirtyTx(ctx, txDB, PoolResourceType, PoolDirtyID(pool.ProjectID, pool.ID))
	})
}

// SubmitPoolDelete records delete intent for the pool: generation bump,
// desiredState=deleted, and dirty mark, atomically. The reconciler removes the
// runtime and then the row — possibly before this returns, since the mark
// wakes it on commit — so there is no pool to hand back.
func (s *ControlPlane) SubmitPoolDelete(ctx context.Context, projectID, poolID string) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}
	return s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		pool, err := txStore.GetPool(ctx, projectID, poolID)
		if err != nil {
			return err
		}
		if pool.DesiredState == model.DesiredStateDeleted {
			return s.engine.MarkDirtyTx(ctx, txDB, PoolResourceType, PoolDirtyID(pool.ProjectID, pool.ID))
		}
		previousGeneration := pool.Generation
		pool.IncrementGeneration()
		pool.RecordIntent(model.DesiredStateDeleted)
		if err := txStore.UpdatePoolIntentWithGeneration(ctx, pool, previousGeneration); err != nil {
			return err
		}
		return s.engine.MarkDirtyTx(ctx, txDB, PoolResourceType, PoolDirtyID(pool.ProjectID, pool.ID))
	})
}

// ReportPoolBootstrap is the required executor reporting contract.
func (s *ControlPlane) ReportPoolBootstrap(ctx context.Context, poolID, attempt string, generation int64, evidence model.BootstrapEvidence) (*model.PoolBootstrap, error) {
	return s.store.RecordPoolBootstrap(ctx, poolID, attempt, generation, evidence)
}
