package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/auth"

	"github.com/discobox-ai/discobox/server/internal/apperrors"

	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// This file owns sandbox intent: each accepted command bumps the generation,
// records the desired state, and marks the sandbox dirty on the reconcile
// engine — all in one transaction.
//
// Each returns the sandbox as read inside its own transaction, never re-read
// after the commit. The dirty mark wakes the engine the moment the transaction
// commits, and a reconcile that finishes first — a delete drops the row — would
// turn an accepted intent into a not-found (issue #204).
//
// Intent here means existence and spec only. Start, stop, and restart are not
// intent and do not pass through this file: they are instructions forwarded to
// the runtime, which reports what became of them (ADR 0017 §9).

// createSandboxIntent persists a new sandbox with create intent, the inline
// secrets and bindings it is created with, its sentinels materialized from every binding covering
// it, and the dirty mark, atomically. The sentinels must commit with the
// sandbox row: the dirty mark wakes the reconciler on commit, and a
// reconciler that can observe the sandbox without them launches it with no
// secrets.
func (s *Service) createSandboxIntent(ctx context.Context, sandbox *model.Sandbox, inlineSecrets []*model.Secret, own []*model.SecretBinding, prepared resourcesecrets.SandboxBindings, followed *sandboxconfig.SkillMutation) (*model.Sandbox, error) {
	if s.engine == nil {
		return nil, errors.New("reconcile engine is required")
	}
	var created *model.Sandbox
	wanted := *sandbox
	if err := s.store.RestartingTransaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		*sandbox = wanted
		// A discobox that gives the new one credentials locks the project as
		// every handoff does, which comes before the create's own locks.
		if prepared.Grantor != "" {
			if err := txStore.LockProject(ctx, sandbox.ProjectID); err != nil {
				return err
			}
		}
		sandbox.IncrementGeneration()
		sandbox.RecordIntent(model.DesiredStatePresent)
		if err := txStore.CreateSandbox(ctx, sandbox); err != nil {
			return err
		}
		if followed != nil {
			if _, err := txStore.MutateSandboxSkills(ctx, sandbox.ProjectID, sandbox.ID, auth.ActorFromContext(ctx), *followed, func(*store.Store) error { return nil }); err != nil {
				return err
			}
		}
		// An inline value is stored with the sandbox it was given to, so a
		// create that fails leaves none behind.
		for _, secret := range inlineSecrets {
			if err := txStore.CreateSecret(ctx, secret); err != nil {
				return err
			}
		}
		// The bindings a create gives the new discobox, stored with it or not
		// at all (ADR 0140 §4) — and, given by a discobox, only while the
		// delegate bindings they are handed on under still cover it (ADR
		// 26-10-27-880 §3).
		if err := resourcesecrets.StoreSandboxBindingsTx(ctx, txStore, own, prepared); err != nil {
			return err
		}
		if _, err := materializeSandboxSecrets(ctx, txStore, sandbox); err != nil {
			return err
		}
		if err := s.engine.MarkDirtyTx(ctx, txDB, SandboxResourceType, SandboxDirtyID(sandbox.ProjectID, sandbox.ID)); err != nil {
			return err
		}
		var err error
		created, err = txStore.GetSandbox(ctx, sandbox.ProjectID, sandbox.ID)
		return err
	}); err != nil {
		return nil, err
	}
	return created, nil
}

// errSandboxProtected refuses an archive or a delete of a protected sandbox.
// It is a 409, not a 403: the caller may be allowed to archive the sandbox,
// and its state is what stops it (ADR 26-12-21-993 §4).
func errSandboxProtected(sandboxID string) error {
	return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("sandbox %s is protected, so it cannot be archived or purged; a person clears the protection with `discobox unprotect %s`", sandboxID, sandboxID))
}

// errSandboxBeingDeleted is recordSandboxIntent's refusal of an intent over a
// delete still converging, which DeleteSandbox takes as done.
var errSandboxBeingDeleted = errors.New("sandbox is being deleted")

// recordSandboxIntent records intent on an existing sandbox (generation bump +
// desired state) and marks it dirty, atomically. A spec edit passes the desired
// state it already has: the generation is what versions the whole spec, so a
// re-pin or a source change is the same kind of intent as a delete. joins is
// the harness config that mutate gives the sandbox, or empty when it keeps its
// own: it is locked before the sandbox is. sandboxID may be a unique prefix of
// the ID, as for GetSandbox.
func (s *Service) recordSandboxIntent(ctx context.Context, projectID, sandboxID, desiredState string, supersedeStart bool, joins string, mutate ...func(*model.Sandbox)) (*model.Sandbox, error) {
	// The locks and the marks below name the sandbox by its full ID. A read
	// replica may not have a sandbox that was just created.
	named, err := s.store.GetSandbox(ctx, projectID, sandboxID, store.SandboxFromCurrentRead())
	if err != nil {
		return nil, err
	}
	sandboxID = named.ID
	lock := s.powerLock(projectID, sandboxID)
	if err := lock.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer lock.Release(1)
	if s.engine == nil {
		return nil, errors.New("reconcile engine is required")
	}
	var recorded *model.Sandbox
	if err := s.store.RestartingTransaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		// An archive or a delete removes the runtime, so the agent that asked
		// a person for something is gone: its open requests close with the
		// intent rather than wait for an answer nothing reads. First: it locks
		// the project and then this sandbox's row before any request, the
		// order the deciders of those requests keep (store/REVIEW.md).
		if desiredState != model.DesiredStatePresent {
			if err := txStore.DenySandboxOpenRequestsTx(txDB, projectID, sandboxID); err != nil {
				return err
			}
		} else if err := txStore.LockSandbox(ctx, projectID, sandboxID, joins); err != nil {
			return err
		}
		sandbox, err := txStore.GetSandbox(ctx, projectID, sandboxID)
		if err != nil {
			return err
		}
		if err := writeSandboxIntent(ctx, txStore, sandbox, desiredState, mutate...); err != nil {
			return err
		}
		if err := s.engine.MarkDirtyTx(ctx, txDB, SandboxResourceType, SandboxDirtyID(projectID, sandboxID)); err != nil {
			return err
		}
		// An archive or a delete is an outside power instruction too: the
		// sandbox will not come back on a wake it set before (ADR 26-10-16-337
		// §6).
		if desiredState != model.DesiredStatePresent || supersedeStart {
			if _, err := txStore.CancelSandboxWakeTx(ctx, txDB, projectID, sandboxID, nil); err != nil {
				return err
			}
			// A stop made before the sandbox first ran goes with it: an archive
			// or a delete ends the create it interrupted, and a repair ends in a
			// start.
			if _, err := txStore.SetSandboxStoppedBeforeRunTx(ctx, txDB, projectID, sandboxID, false); err != nil {
				return err
			}
			if err := s.engine.MarkDirtyTx(ctx, txDB, SandboxPowerResourceType, SandboxDirtyID(projectID, sandboxID)); err != nil {
				return err
			}
		}
		recorded, err = txStore.GetSandbox(ctx, projectID, sandboxID)
		return err
	}); err != nil {
		return nil, err
	}
	return recorded, nil
}

// updateSandboxMetadata persists a mutation to an existing sandbox that
// carries no lifecycle intent — client-reported bookkeeping only, such as
// source metadata updates. Unlike recordSandboxIntent
// it does not bump the generation or mark the sandbox dirty for
// reconciliation: nothing about desired or observed runtime state
// changed, so there is nothing for the reconcile engine to act on.
func (s *Service) updateSandboxMetadata(ctx context.Context, projectID, sandboxID string, mutate func(*model.Sandbox)) (*model.Sandbox, error) {
	var updated *model.Sandbox
	if err := s.store.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
		sandbox, err := txStore.GetSandbox(ctx, projectID, sandboxID)
		if err != nil {
			return err
		}
		previousGeneration := sandbox.Generation
		mutate(sandbox)
		if err := txStore.UpdateSandbox(ctx, sandbox, store.WithGeneration(previousGeneration)); err != nil {
			return err
		}
		updated, err = txStore.GetSandbox(ctx, projectID, sandboxID)
		return err
	}); err != nil {
		return nil, err
	}
	return updated, nil
}

// scheduleSandboxReconcile marks the sandbox dirty (drift-driven reconcile, no
// intent change).
func (s *Service) scheduleSandboxReconcile(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	if s.engine == nil {
		return nil, errors.New("reconcile engine is required")
	}
	sandbox, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return nil, err
	}
	if err := s.engine.MarkDirty(ctx, SandboxResourceType, SandboxDirtyID(projectID, sandboxID)); err != nil {
		return nil, err
	}
	return sandbox, nil
}

// writeSandboxIntent persists intent on the selected row. A caller outside
// reconciliation marks the sandbox dirty in the same transaction.
func writeSandboxIntent(ctx context.Context, txStore *store.Store, sandbox *model.Sandbox, desiredState string, mutate ...func(*model.Sandbox)) error {
	projectID, sandboxID := sandbox.ProjectID, sandbox.ID
	// A delete still converging — a purge that failed and retries, or the
	// retention's — is taken back by nothing but its own completion: any
	// other intent recorded over it would cancel the purge, whoever asked
	// for it, and a discobox may ask of the discoboxes it created
	// (ADR 26-11-03-724 §2). Read here, under the write, so no purge
	// recorded since a caller's own read is overwritten.
	if sandbox.DesiredState == model.DesiredStateDeleted && desiredState != model.DesiredStateDeleted {
		return apperrors.StatusError{Status: http.StatusConflict, Message: errSandboxBeingDeleted.Error(), Cause: errSandboxBeingDeleted}
	}
	// A protected sandbox is neither archived nor deleted, whoever asks
	// (ADR 26-12-21-993 §4). Read here, under the row lock an archive or a
	// delete took first (DenySandboxOpenRequestsTx), which is the lock a
	// protect takes too, so a protect that committed since the caller's own
	// read is seen.
	if sandbox.Protected && desiredState != model.DesiredStatePresent {
		return errSandboxProtected(sandboxID)
	}
	previousGeneration := sandbox.Generation
	// Capture legacy success before RecordIntent clears errors and advances intent.
	if sandbox.LastSuccessfulCreate == 0 && sandbox.State == model.SandboxStateReady && sandbox.Converged() && sandbox.ErrorMessage == nil && !awaitingSourcePush(sandbox) {
		sandbox.LastSuccessfulCreate = sandbox.Generation
	}
	// An archive or a delete ends a first create that is still under way. A
	// sandbox in any state past its first create is marked too, because a
	// server from before the mark may have settled it without one. This intent
	// may take the sandbox back to waiting for its source, and from then on its
	// state does not say that its first create has ended.
	if desiredState != model.DesiredStatePresent || !sandboxHasNeverRun(sandbox.State) {
		if _, err := txStore.EndSandboxProvisioning(ctx, projectID, sandboxID); err != nil {
			return err
		}
	}
	sandbox.IncrementGeneration()
	sandbox.RecordIntent(desiredState)
	if desiredState != model.DesiredStatePresent {
		sandbox.PendingHarnessChange = nil
		sandbox.PendingHarnessConfigID = nil
	}
	for _, fn := range mutate {
		fn(sandbox)
	}
	if err := txStore.UpdateSandbox(ctx, sandbox, store.WithGeneration(previousGeneration)); err != nil {
		return err
	}
	if sandbox.LastSuccessfulCreate > 0 {
		if err := txStore.RecordSuccessfulSandboxCreate(ctx, projectID, sandboxID, sandbox.LastSuccessfulCreate); err != nil {
			return err
		}
	}
	if sandbox.UpgradeGeneration == sandbox.Generation {
		if err := txStore.RecordSandboxUpgradeProvenance(ctx, projectID, sandboxID, sandbox.Generation); err != nil {
			return err
		}
	}
	return nil
}
