package store

import (
	"context"
	"maps"
	"slices"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// A write of a secret changes what other sandboxes show: a new value answers
// the refresh requests on it and clears its refusals, and a refusal shows on
// every sandbox of the harness configs that own the secret. Those harness
// configs and sandboxes come before the secret in the lock order, and only
// the rows after it say which they are. So they are read without a lock,
// locked from the top, and read again (ADR 27-01-01-848 §3).

// SecretLocks is what a transaction that writes secrets locks.
type SecretLocks struct {
	// HarnessConfigIDs and SandboxIDs are the ones the transaction writes or
	// notes besides those the secrets name.
	HarnessConfigIDs []string
	SandboxIDs       []string
	// SecretIDs are the secrets the transaction writes or deletes.
	SecretIDs []string
}

// LockSecrets locks secrets for an update or a delete in the caller's
// transaction, after the harness configs and the sandboxes that it affects, and
// then what belongs to the secrets, which the transaction may write in any
// order from there. It is the first thing such a transaction does. An error that LocksMoved
// reports means that they changed meanwhile, and whoever opened the
// transaction starts it again (RestartingTransaction).
func (s *Store) LockSecrets(ctx context.Context, projectID string, locks SecretLocks) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return lockWholeSecrets(write, projectID, locks, lockorder.NoKeyUpdate)
}

// lockWholeSecrets is LockSecrets with the strength the harness configs are
// locked at.
func lockWholeSecrets(tx *gorm.DB, projectID string, locks SecretLocks, configs lockorder.Strength) error {
	if err := lockSecrets(tx, projectID, secretScope{
		SecretLocks: locks, strength: lockorder.Update, configs: configs, requests: true, refusals: true,
	}); err != nil {
		return err
	}
	secretIDs := sortedIDs(locks.SecretIDs)
	if len(secretIDs) == 0 {
		return nil
	}
	// Whoever adds one of these rows holds the secret, so none joins them.
	if err := lockMatching(tx, &model.SecretBinding{}, lockorder.Update, "project_id = ? AND secret_id IN ?", projectID, secretIDs); err != nil {
		return err
	}
	if err := lockMatching(tx, &model.SandboxSecret{}, lockorder.Update, "secret_id IN ?", secretIDs); err != nil {
		return err
	}
	if err := lockMatching(tx, &model.SecretPlanObservation{}, lockorder.Update, "secret_id IN ?", secretIDs); err != nil {
		return err
	}
	if err := lockMatching(tx, &model.SecretRefreshRequest{}, lockorder.Update,
		"project_id = ? AND secret_id IN ? AND status = ?", projectID, secretIDs, model.SecretRefreshStatusPending); err != nil {
		return err
	}
	return lockMatching(tx, &model.SecretRejection{}, lockorder.Update, "project_id = ? AND secret_id IN ?", projectID, secretIDs)
}

// LockHarnessConfigs locks harness configs for an update in the caller's
// transaction, with every secret that they sign in with or have bound, as
// LockSecrets locks those. It is the first thing such a transaction does, and
// RestartingTransaction opens it, as for LockSecrets. Every write that judges a
// config's sign-ins calls it, so a sign-in and a sign-out on one config run one
// at a time (ADR 26-12-15-359 §2).
func (s *Store) LockHarnessConfigs(ctx context.Context, projectID string, configIDs ...string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return lockHarnessConfigs(write, projectID, s.parentStrength(), configIDs, nil)
}

func lockHarnessConfigs(tx *gorm.DB, projectID string, strength lockorder.Strength, configIDs, sandboxIDs []string) error {
	secretIDs, err := harnessConfigSecrets(tx, projectID, configIDs)
	if err != nil {
		return err
	}
	if err := lockWholeSecrets(tx, projectID, SecretLocks{HarnessConfigIDs: configIDs, SandboxIDs: sandboxIDs, SecretIDs: secretIDs}, strength); err != nil {
		return err
	}
	// Whoever signs in on a config or binds a secret to it locks the config, so
	// nothing joins these from here.
	if secretIDs, err = harnessConfigSecrets(tx, projectID, configIDs); err != nil {
		return err
	}
	for _, id := range secretIDs {
		if !settled(tx, "secrets", id, lockorder.Update) {
			return errLocksMoved
		}
	}
	return nil
}

// harnessConfigSecrets is the secrets that harness configs sign in with or have
// bound.
func harnessConfigSecrets(tx *gorm.DB, projectID string, configIDs []string) ([]string, error) {
	var signIns, bound []string
	if err := tx.Model(&model.Secret{}).Where("project_id = ? AND sign_in_harness_config_id IN ?", projectID, configIDs).
		Pluck("id", &signIns).Error; err != nil {
		return nil, err
	}
	if err := tx.Model(&model.SecretBinding{}).
		Where("project_id = ? AND target_kind = ? AND target_id IN ?", projectID, model.SecretBindingTargetHarnessConfig, configIDs).
		Pluck("secret_id", &bound).Error; err != nil {
		return nil, err
	}
	return sortedIDs(append(signIns, bound...)), nil
}

// LockBindings locks what a transaction that writes bindings on one target
// writes: the target, and then the secrets of the bindings, which secretIDs
// names. It is the first thing such a transaction does. For a discobox it adds
// the secrets of every binding that the discobox holds itself, which an
// approval or a rebind may replace. No binding joins them afterwards, because
// whoever makes one locks the discobox. The secrets that reach the discobox
// through its harness configs or its project are locked for share, since its
// sentinels are made from those too. It returns ErrNotFound for a target that
// the project does not hold.
func (s *Store) LockBindings(ctx context.Context, projectID, targetKind, targetID string, secretIDs ...string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	if err := holdProject(write, projectID); err != nil {
		return err
	}
	strengths := map[string]lockorder.Strength{}
	if targetKind == model.SecretBindingTargetSandbox {
		// An approval also closes a request of the discobox, which is a write
		// of it.
		if err := lockSandboxes(write, projectID, lockorder.NoKeyUpdate, targetID); err != nil {
			return err
		}
		sandbox, err := firstByID[model.Sandbox](write.Where("project_id = ?", projectID), "id", targetID)
		if err != nil {
			return err
		}
		covering, err := s.ListBindingsOnTargets(ctx, projectID, SandboxBindingTargets(sandbox))
		if err != nil {
			return err
		}
		for _, binding := range covering {
			if strengths[binding.SecretID] == 0 {
				strengths[binding.SecretID] = lockorder.Share
			}
			if binding.TargetKind == targetKind && binding.TargetID == targetID {
				strengths[binding.SecretID] = lockorder.NoKeyUpdate
			}
		}
	}
	if err := lockBindingTarget(write, projectID, targetKind, targetID); err != nil {
		return err
	}
	for _, id := range secretIDs {
		strengths[id] = lockorder.NoKeyUpdate
	}
	// One at a time, since their strengths differ and their order may not.
	for _, id := range slices.Sorted(maps.Keys(strengths)) {
		if err := lockIDs(write, &model.Secret{}, strengths[id], id); err != nil {
			return err
		}
	}
	anyBindingOrder(write)
	return nil
}

// LockSandboxSentinels locks a sandbox, and then for share the secrets that its
// sentinels stand for now or are about to, in the caller's transaction, which
// makes the sentinels what the sandbox's bindings say. The sentinels may then
// be written in any order: a secret's delete, which takes the secret's
// sentinels with it, waits. RestartingTransaction opens the transaction when it
// has locked secrets before (LockBindings), because a binding may have been
// made since.
func (s *Store) LockSandboxSentinels(ctx context.Context, sandbox *model.Sandbox) error {
	tx, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	if err := lockSandboxes(tx, sandbox.ProjectID, lockorder.NoKeyUpdate, sandbox.ID); err != nil {
		return err
	}
	var ids []string
	if err := tx.Model(&model.SandboxSecret{}).Where("sandbox_id = ?", sandbox.ID).Pluck("secret_id", &ids).Error; err != nil {
		return err
	}
	covering, err := s.ListBindingsOnTargets(ctx, sandbox.ProjectID, SandboxBindingTargets(sandbox))
	if err != nil {
		return err
	}
	for _, binding := range covering {
		ids = append(ids, binding.SecretID)
	}
	locks := lockorder.Of(tx)
	if locks.HoldsAny("secrets") && slices.ContainsFunc(sortedIDs(ids), func(id string) bool {
		return !settled(tx, "secrets", id, lockorder.Share)
	}) {
		return errLocksMoved
	}
	if err := lockIDs(tx, &model.Secret{}, lockorder.Share, ids...); err != nil {
		return err
	}
	locks.AnyOrder("sandbox_secrets")
	return nil
}

// secretScope is which of a secret's rows a write changes.
type secretScope struct {
	SecretLocks
	strength lockorder.Strength
	// configs is how the harness configs are locked, for no key update unless
	// it is set.
	configs lockorder.Strength
	// requests and refusals are whether the write closes the refresh requests
	// on the secrets, or removes their refusals.
	requests, refusals bool
	// adding is a refusal the transaction is about to record.
	adding *model.SecretRejection
}

func lockSecrets(tx *gorm.DB, projectID string, scope secretScope) error {
	configStrength := max(scope.configs, lockorder.NoKeyUpdate)
	missing := func(table string, strength lockorder.Strength, ids []string) bool {
		return slices.ContainsFunc(sortedIDs(ids), func(id string) bool { return !settled(tx, table, id, strength) })
	}
	if missing("harness_configs", configStrength, scope.HarnessConfigIDs) ||
		missing("sandboxes", lockorder.NoKeyUpdate, scope.SandboxIDs) ||
		missing("secrets", scope.strength, scope.SecretIDs) {
		if err := holdProject(tx, projectID); err != nil {
			return err
		}
		configs, sandboxes, err := secretFootprint(tx, projectID, scope)
		if err != nil {
			return err
		}
		if err := lockIDs(tx, &model.HarnessConfig{}, configStrength, append(configs, scope.HarnessConfigIDs...)...); err != nil {
			return err
		}
		if err := lockIDs(tx, &model.Sandbox{}, lockorder.NoKeyUpdate, append(sandboxes, scope.SandboxIDs...)...); err != nil {
			return err
		}
		if err := lockIDs(tx, &model.Secret{}, scope.strength, scope.SecretIDs...); err != nil {
			return err
		}
	}
	// Filing a request and recording a refusal lock the secret for share, and a
	// sandbox that joins a harness config locks that. So what the secrets name
	// can no longer grow for a caller that holds them more strongly. One that
	// holds them for share, to add a row itself, checks that row after it
	// (RecordSecretRejection).
	configs, sandboxes, err := secretFootprint(tx, projectID, scope)
	if err != nil {
		return err
	}
	if missing("harness_configs", lockorder.NoKeyUpdate, configs) || missing("sandboxes", lockorder.NoKeyUpdate, sandboxes) {
		return errLocksMoved
	}
	return nil
}

// secretFootprint is the harness configs that own a refused secret of the
// scope, and the sandboxes that show one of its refusals or wait for its
// value. A secret with no refusal names no harness config.
func secretFootprint(tx *gorm.DB, projectID string, scope secretScope) (configs, sandboxes []string, err error) {
	secretIDs := sortedIDs(scope.SecretIDs)
	if len(secretIDs) == 0 {
		return nil, nil, nil
	}
	if scope.requests {
		if err := tx.Model(&model.SecretRefreshRequest{}).
			Where("project_id = ? AND secret_id IN ? AND status = ?", projectID, secretIDs, model.SecretRefreshStatusPending).
			Pluck("sandbox_id", &sandboxes).Error; err != nil {
			return nil, nil, err
		}
	}
	var refusals []model.SecretRejection
	if scope.refusals {
		if err := tx.Where("project_id = ? AND secret_id IN ?", projectID, secretIDs).Find(&refusals).Error; err != nil {
			return nil, nil, err
		}
	}
	if scope.adding != nil {
		refusals = append(refusals, *scope.adding)
	}
	configs, shown, err := rejectionsShownOn(tx, refusals)
	return configs, sortedIDs(append(sandboxes, shown...)), err
}

// lockBindingSecrets locks the secrets of the bindings that a transaction is
// about to write, or to delete with their children, and so lets it lock those
// bindings parents first instead of in ID order. Every other writer of a binding holds
// its secret at least for share (ADR 27-01-01-848 §2).
func lockBindingSecrets(tx *gorm.DB, projectID string, bindings []model.SecretBinding) error {
	if len(bindings) == 0 {
		return nil
	}
	if err := holdProject(tx, projectID); err != nil {
		return err
	}
	ids := make([]string, len(bindings))
	for i, binding := range bindings {
		ids[i] = binding.SecretID
	}
	if err := lockIDs(tx, &model.Secret{}, lockorder.NoKeyUpdate, ids...); err != nil {
		return err
	}
	anyBindingOrder(tx)
	return nil
}

// anyBindingOrder lets a transaction that holds the secrets of every binding
// it writes, each against every other writer of those bindings, lock the
// bindings in the order it meets them.
func anyBindingOrder(tx *gorm.DB) {
	if locks := lockorder.Of(tx); locks != nil {
		locks.AnyOrder("secret_bindings")
	}
}
