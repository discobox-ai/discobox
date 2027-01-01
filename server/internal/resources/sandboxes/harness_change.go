package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
	"gorm.io/gorm"
)

func (s *Service) prepareHarnessChange(ctx context.Context, sb *model.Sandbox, config apimodel.SandboxUpdateConfig) (*model.SandboxHarnessChange, error) {
	selector, hasSelector := config.Harness.Get()
	explicit, hasID := config.HarnessConfigId.Get()
	if !hasSelector && !hasID {
		return nil, nil
	}
	if hasSelector && hasID {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "harness and harnessConfigId are mutually exclusive")
	}
	if (hasSelector && strings.TrimSpace(selector) == "") || (hasID && strings.TrimSpace(explicit) == "") {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "harness requires a non-empty slug, name or ID")
	}
	var target *model.HarnessConfig
	var err error
	if hasSelector {
		target, err = s.store.GetHarnessConfigBySelector(ctx, sb.ProjectID, strings.TrimSpace(selector))
	} else {
		target, err = s.store.GetHarnessConfig(ctx, sb.ProjectID, strings.TrimSpace(explicit))
	}
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	if sb.HarnessConfigID != nil && *sb.HarnessConfigID == target.ID {
		return nil, nil
	}
	if sb.DesiredState != model.DesiredStatePresent || sb.State != model.SandboxStateReady || !sb.Converged() || sb.PendingHarnessChange != nil {
		return nil, apperrors.NewStatusError(http.StatusConflict, "harness changes require a settled, stopped sandbox; stop it with `discobox stop DISCOBOX` first")
	}
	// The change's build re-pins a box built before save-back was removed
	// onto the release's agent (ensure). While that agent cannot be
	// resolved, the change is refused here, before anything is recorded.
	if sb.BuiltBeforeSaveBackRemoval() {
		repin, err := s.currentRepin(ctx, sb)
		if err != nil {
			return nil, err
		}
		if err := refuseOlderAgentRebuild(sb, repin); err != nil {
			return nil, err
		}
	}
	pins, err := createHarnessPins(target)
	if err != nil {
		return nil, err
	}
	candidate := *sb
	services.SandboxPinTarget{Harness: pins}.Apply(&candidate)
	candidate.HarnessConfigID = &target.ID
	candidate.Prompt = nil
	changeID, err := id.New("hchange")
	if err != nil {
		return nil, err
	}
	// The proposal carries no skills. It waits in the sandbox's row, which
	// is written many times a minute, and skills are kept out of that row
	// (ADR 26-12-02-624 §1). A harness change never changes them: they are
	// fixed at create, and applying it keeps the sandbox's own.
	manifest := candidate.SandboxManifest
	manifest.Skills = nil
	return &model.SandboxHarnessChange{ID: changeID, Manifest: manifest}, nil
}

// A proposal is durable before we ask the pool for a fence. Until that fence
// succeeds it is separate from the effective manifest, so a refused request
// cannot leave behind a spec which later kills a running sandbox.
func (r *SandboxReconciler) applyHarnessChange(ctx context.Context, sb *model.Sandbox) (reconcile.Result, error) {
	proposal := sb.PendingHarnessChange
	if r.engine == nil {
		return reconcile.Result{}, errors.New("reconcile engine is required")
	}
	provider, err := r.resolveProvider(ctx, sb)
	if err != nil {
		return reconcile.Result{}, err
	}
	if provider == nil {
		return reconcile.Result{}, errors.New("harness change requires a reachable provider")
	}
	state, err := r.store.OpenSandboxSecretState(ctx, sb)
	if err != nil {
		return reconcile.Result{}, err
	}
	_, _, err = provider.Update(ctx, sandboxRefFromSandbox(sb), state, UpdateOptions{ReserveHarnessChange: proposal.ID})
	if err != nil {
		// An agent older than this server cannot take the reservation, which
		// is the window of an upgrade rather than an answer: the proposal stays
		// pending and the engine retries it until the pool's new agent does.
		if !errors.Is(err, sandbox.ErrHarnessChangeRefused) && !errors.Is(err, sandbox.ErrNotFound) && !errors.Is(err, sandbox.ErrNoContainer) && !errors.Is(err, sandbox.ErrArchived) {
			return reconcile.Result{}, err
		}
		sb.PendingHarnessChange = nil
		sb.PendingHarnessConfigID = nil
		sb.HarnessChangeError = "harness change refused: " + err.Error()
		// A sandbox that is running is the user's to stop first, which is an
		// answer to them. Any other refusal is a change that failed.
		failure := err
		if errors.Is(err, sandbox.ErrHarnessChangeRefused) {
			failure = nil
			sb.HarnessChangeError = fmt.Sprintf("stop the sandbox with `discobox stop %s` before changing its harness", sb.ID)
		}
		sb.ObservedGeneration = sb.Generation
		return reconcile.Result{Failure: failure}, r.update(ctx, sb, sb.Generation)
	}
	err = r.store.RestartingTransaction(ctx, func(st *store.Store, db *gorm.DB) error {
		var joins []string
		if proposal.Manifest.HarnessConfigID != nil {
			joins = append(joins, *proposal.Manifest.HarnessConfigID)
		}
		if err := st.LockSandbox(ctx, sb.ProjectID, sb.ID, joins...); err != nil {
			return err
		}
		current, err := st.GetSandbox(ctx, sb.ProjectID, sb.ID, store.WithSandboxSkills())
		if err != nil {
			return err
		}
		if current.Generation != sb.Generation || current.PendingHarnessChange == nil || current.PendingHarnessChange.ID != proposal.ID {
			return reconcile.ErrSuperseded
		}
		current.IncrementGeneration()
		// The skills are the sandbox's own, which a proposal never carries
		// (prepareHarnessChange) and a harness change never changes.
		skills := current.Skills
		current.SandboxManifest = proposal.Manifest
		current.Skills = skills
		current.HarnessChangeID = proposal.ID
		current.PendingHarnessChange = nil
		current.PendingHarnessConfigID = nil
		current.HarnessChangeError = ""
		// The new harness config's bindings replace the old one's; the
		// sandbox's own stay, and win for their variables.
		if _, err := materializeSandboxSecrets(ctx, st, current); err != nil {
			return err
		}
		if err := st.UpdateSandbox(ctx, current, store.WithGeneration(sb.Generation)); err != nil {
			return err
		}
		// The mark is for the request's inline attempt (UpdateSandbox), which
		// runs outside the engine: it leaves the engine an ensure that fails
		// after this commit. Under the engine, retrying a pending change once
		// its pool is back, this is the very sandbox being reconciled, so the
		// mark is refused (reconcile.ErrSelfMark) and needed by nothing: a
		// failed ensure fails this reconcile, which the engine retries (#2349).
		if err := r.engine.MarkDirtyTx(ctx, db, SandboxResourceType, SandboxDirtyID(sb.ProjectID, sb.ID)); err != nil && !errors.Is(err, reconcile.ErrSelfMark) {
			return err
		}
		*sb = *current
		return nil
	})
	if err != nil {
		return reconcile.Result{}, err
	}
	return r.ensure(ctx, sb, sb.Generation)
}
