package sandboxes

import (
	"context"
	"errors"
	"net/http"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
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

// repinBuiltBeforeForRebuild is how a box built before save-back was removed
// gets a new container. Whatever the project's upgrade policy, the rebuild
// re-pins it onto the current release, agent included, rather than rebuilding
// its older agent on the config the server sends now (ADR 26-12-18-506 §6).
// It reports false for any other box, which is rebuilt as it is. A re-pin
// that cannot move the agent is refused with errBuiltBeforeAgentUnresolved,
// and nothing is recorded: the next use or observation asks again.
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
	if !repin.Available || repin.Agent.Digest == "" {
		return true, errBuiltBeforeAgentUnresolved
	}
	err = s.store.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		sb, err := txStore.GetSandbox(ctx, observed.ProjectID, observed.ID, store.SandboxForUpdate(), store.WithSandboxSkills())
		if err != nil {
			return err
		}
		// A row that moved since it was read is newer intent's to settle.
		if sb.Generation != observed.Generation || !sb.BuiltBeforeSaveBackRemoval() || sb.DesiredState != model.DesiredStatePresent {
			return nil
		}
		if err := writeSandboxIntent(ctx, txStore, sb, model.DesiredStatePresent, repin.applyUpgrade); err != nil {
			return err
		}
		return s.engine.MarkDirtyTx(ctx, tx, SandboxResourceType, SandboxDirtyID(sb.ProjectID, sb.ID))
	})
	if errors.Is(err, store.ErrGenerationConflict) {
		return true, nil
	}
	return true, err
}
