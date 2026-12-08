package sandboxes

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

type automaticRepinTrigger int

const (
	automaticRepinStart automaticRepinTrigger = iota
	automaticRepinStop
	automaticRepinFailure
)

func (trigger automaticRepinTrigger) eligible(sb *model.Sandbox) bool {
	if sb.DesiredState != model.DesiredStatePresent || !sb.Converged() || awaitingSourcePush(sb) ||
		sb.PendingHarnessChange != nil || sb.PendingHarnessConfigID != nil {
		return false
	}
	if trigger == automaticRepinFailure {
		return sb.State == model.SandboxStateFailed &&
			(sb.RuntimeState == model.SandboxRuntimeStateStopped || sb.RuntimeState == "")
	}
	return sb.State == model.SandboxStateReady && sb.ErrorMessage == nil &&
		sb.RuntimeState == model.SandboxRuntimeStateStopped &&
		(trigger != automaticRepinStop || sb.PinRefresh == model.SandboxPinsUpgradeDue)
}

func (s *Service) maybeRepinStoppedSandbox(ctx context.Context, sb *model.Sandbox, trigger automaticRepinTrigger) (*model.Sandbox, error) {
	if !trigger.eligible(sb) || (trigger == automaticRepinStart && !model.SandboxUpgradesAutomatically(sb.Project)) {
		return sb, nil
	}
	repin, err := s.repinForRelease(ctx, sb, s.latestRelease())
	if err != nil {
		return sb, err
	}
	if !repin.Available && sb.PinRefresh == "" {
		return sb, nil
	}
	return s.recordAutomaticRepin(ctx, sb, repin, trigger)
}

// recordAutomaticRepin checks eligibility on the locked row. A digest sweep
// and a stop report are observations, so they cannot overwrite newer intent
// or re-pin a box whose runtime was since reported live. No pool calls run
// under the database lock.
func (s *Service) recordAutomaticRepin(ctx context.Context, observed *model.Sandbox, repin sandboxRepin, trigger automaticRepinTrigger) (*model.Sandbox, error) {
	current := observed
	err := s.store.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		sb, err := txStore.GetSandbox(ctx, observed.ProjectID, observed.ID, store.SandboxForUpdate(), store.WithSandboxSkills())
		if err != nil {
			return err
		}
		current = sb
		if sb.Generation != observed.Generation || !trigger.eligible(sb) ||
			(trigger == automaticRepinStart && sb.WakeEpoch != observed.WakeEpoch) {
			return nil
		}
		if !repin.Available || !model.SandboxUpgradesAutomatically(sb.Project) {
			if sb.PinRefresh != "" {
				sb.PinRefresh = ""
				return txStore.ClearSandboxPinRefresh(ctx, sb.ProjectID, sb.ID)
			}
			return nil
		}
		if s.engine == nil {
			return errors.New("reconcile engine is required")
		}
		sb.PinRefresh = ""
		if err := writeSandboxIntent(ctx, txStore, sb, model.DesiredStatePresent, repin.applyUpgrade); err != nil {
			return err
		}
		if trigger == automaticRepinStop {
			// The active sandbox claim retains the work and requeues for delivery.
			return nil
		}
		return s.engine.MarkDirtyTx(ctx, tx, SandboxResourceType, SandboxDirtyID(sb.ProjectID, sb.ID))
	})
	return current, err
}
