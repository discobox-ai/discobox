package sandboxes

import (
	"context"
	"errors"
	"net/http"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// errBuiltBeforeAgentUnresolved refuses a rebuild of a box built before
// save-back was removed while the release's sandbox agent cannot be
// resolved. Its older agent cannot be rebuilt on the config the server sends
// now: it would write the harness's credential documents as literal files
// (ADR 26-12-18-506 §6). The message is user-facing.
var errBuiltBeforeAgentUnresolved = apperrors.StatusError{
	Status:  http.StatusServiceUnavailable,
	Message: "the discobox was built by an earlier release, and it can only be rebuilt with this release's sandbox agent, which cannot be resolved right now; try again shortly",
	Cause:   errAgentUnresolved,
}

// errAgentUnresolved is errBuiltBeforeAgentUnresolved's cause, for errors.Is.
var errAgentUnresolved = errors.New("the release's sandbox agent is unresolved")

// refuseOlderAgentRebuild refuses a re-pin that would rebuild a box built
// before save-back was removed on its older agent, which happens when the
// release's agent cannot be resolved and the re-pin keeps the one the box
// has. ensure holds the rule for every build (repinBuiltBeforeForRebuild);
// the actions that record a rebuild check it first, so a person is told why
// and nothing is recorded: a start or use (rebuildOnUse), an asked repair,
// upgrade or harness change, an automatic repair, and each automatic re-pin
// (automaticRepinTrigger.admits).
func refuseOlderAgentRebuild(sb *model.Sandbox, repin sandboxRepin) error {
	if sb.BuiltBeforeSaveBackRemoval() && repin.Agent.Digest == "" {
		return errBuiltBeforeAgentUnresolved
	}
	return nil
}

// repinBuiltBeforeForRebuild is how a box built before save-back was removed
// gets a new container. Whatever the project's upgrade policy, the rebuild
// re-pins it onto the current release, agent included, rather than rebuilding
// its older agent on the config the server sends now (ADR 26-12-18-506 §6).
// It reports false for any other box, which is rebuilt as it is. A re-pin
// that cannot move the agent is refused with errBuiltBeforeAgentUnresolved,
// and nothing is recorded: the use that asked is told why, and an ensure
// is retried.
func (s *Service) repinBuiltBeforeForRebuild(ctx context.Context, observed *model.Sandbox) (bool, error) {
	if !observed.BuiltBeforeSaveBackRemoval() {
		return false, nil
	}
	if s.engine == nil {
		return true, errors.New("reconcile engine is required")
	}
	repin, err := s.currentRepin(ctx, observed)
	if err != nil {
		return true, err
	}
	if err := refuseOlderAgentRebuild(observed, repin); err != nil {
		return true, err
	}
	apply := repin.applyUpgrade
	if !repin.Available {
		// Already on every current pin, the release's agent included, as
		// when two releases name one mutable agent tag: the box is this
		// release's agent's, and recording that, under the release's
		// reference, is all there is to do.
		apply = func(sb *model.Sandbox) { sb.SetAgentPin(repin.Agent) }
	}
	err = s.store.RestartingTransaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		if err := txStore.LockSandbox(ctx, observed.ProjectID, observed.ID, repin.HarnessConfigID); err != nil {
			return err
		}
		sb, err := txStore.GetSandbox(ctx, observed.ProjectID, observed.ID, store.WithSandboxSkills())
		if err != nil {
			return err
		}
		// A row that moved since it was read is newer intent's to settle, and
		// a live one that nothing changed is not rebuilt for this.
		if sb.Generation != observed.Generation || !sb.BuiltBeforeSaveBackRemoval() || sb.DesiredState != model.DesiredStatePresent ||
			(sb.Converged() && model.SandboxIsLive(sb)) {
			return nil
		}
		// The re-pin is a new generation, so what a pending repair or
		// upgrade keyed on the one it replaces moves with it: an asked
		// repair's teardown still runs (ensure), an upgrade keeps its
		// record, and an automatic repair lands, or is spent, on the build
		// that answers it.
		// Only a request still pending moves: one that landed, on a box
		// converged since, stays where it was, or its teardown would run
		// again on a box nobody asked to repair.
		previous, pending := sb.Generation, !sb.Converged()
		carry := func(sb *model.Sandbox) {
			if !pending {
				return
			}
			if sb.RepairGeneration == previous {
				sb.RepairGeneration = sb.Generation
			}
			if sb.UpgradeGeneration == previous {
				sb.UpgradeGeneration = sb.Generation
			}
			if sb.AutomaticRepair != nil && sb.AutomaticRepair.Generation == previous && sb.AutomaticRepair.LandedAt == nil {
				repair := *sb.AutomaticRepair
				repair.Generation = sb.Generation
				sb.AutomaticRepair = &repair
			}
		}
		if err := writeSandboxIntent(ctx, txStore, sb, model.DesiredStatePresent, apply, carry); err != nil {
			return err
		}
		// Under the engine, from this box's own ensure, the mark is refused
		// (reconcile.ErrSelfMark): the ensure requeues it instead.
		if err := s.engine.MarkDirtyTx(ctx, tx, SandboxResourceType, SandboxDirtyID(sb.ProjectID, sb.ID)); err != nil && !errors.Is(err, reconcile.ErrSelfMark) {
			return err
		}
		return nil
	})
	if errors.Is(err, store.ErrGenerationConflict) {
		return true, nil
	}
	return true, err
}
