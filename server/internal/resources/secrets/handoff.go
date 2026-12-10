package secrets

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// lockHandoff serializes with API-access changes, reparenting and deletion.
// Call before reading authority in the write transaction. SQLite's single
// writer and PostgreSQL row locks both prevent a stale read from committing.
func lockHandoff(ctx context.Context, txStore *store.Store, projectID, holderID, targetID string) error {
	rows, err := txStore.LockHandoffSandboxes(ctx, projectID, holderID, targetID)
	if err != nil {
		return err
	}
	var holder, target *model.Sandbox
	for i := range rows {
		if rows[i].ID == holderID {
			holder = &rows[i]
		}
		if rows[i].ID == targetID {
			target = &rows[i]
		}
	}
	if holder == nil || target == nil || !holder.DiscoboxAPI || holder.DesiredState == model.DesiredStateDeleted || holder.ID == target.ID || target.ParentSandboxID == nil || *target.ParentSandboxID != holderID || target.DesiredState == model.DesiredStateArchived || target.DesiredState == model.DesiredStateDeleted || target.State == model.SandboxStateArchived || target.State == model.SandboxStateDeleted {
		return apperrors.NewStatusError(http.StatusForbidden, "a discobox grants credentials only to a live discobox it currently leads, with API access enabled")
	}
	return nil
}

// fitDelegation chooses one whole fitting parent, never a union. Both the
// secret and candidate rows are locked before the final proof.
func fitDelegation(ctx context.Context, txStore *store.Store, holderID string, binding *model.SecretBinding, candidates []model.SecretBinding, ttl int64, named bool) (*model.Secret, int64, error) {
	var ids []string
	for _, candidate := range candidates {
		ids = append(ids, candidate.ID)
	}
	secret, current, err := txStore.LockHandoffDelegations(ctx, binding.ProjectID, binding.SecretID, ids)
	if err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC()
	if named {
		if err := guardBindingTTL(secret, ttl); err != nil {
			return nil, 0, apperrors.NewStatusError(http.StatusForbidden, "the requested lifetime exceeds the secret's limit")
		}
	} else if secret.MaxBindingTTL > 0 && (ttl <= 0 || ttl > secret.MaxBindingTTL) {
		ttl = secret.MaxBindingTTL
	}
	// Read under the lock: the routes a body place is held to are the
	// secret's as they stand now. A parent's list needs no check of its own:
	// a grant ProveContained fits to it names only places it names, or the
	// parent is the secret's own list.
	if err := checkSecretPlaces(binding, secret, nil); err != nil {
		return nil, 0, err
	}
	// Raw only of a secret allowing it, read under the lock, as for a
	// person; which delegation may hand it on is each candidate's below.
	if err := checkRawBinding(binding, secret); err != nil {
		return nil, 0, err
	}
	holder, err := txStore.GetSandbox(ctx, binding.ProjectID, holderID)
	if err != nil {
		return nil, 0, err
	}
	var holds store.EffectiveBindings
	if binding.Raw != "" {
		if holds, err = txStore.ResolveSandboxBindings(ctx, holder, now); err != nil {
			return nil, 0, err
		}
	}
	slices.SortFunc(current, func(a, b model.SecretBinding) int {
		if c := -lifetimeOrder(&a, &b); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	reason := "no live delegation of this secret covers the caller"
	for i := range current {
		parent := current[i]
		if !parent.Delegate || parent.SecretID != secret.ID || !parent.Live(now) || !store.Covers(store.SandboxBindingTargets(holder), &parent, true) {
			continue
		}
		if binding.Raw != "" {
			if err := checkRawHolding(&parent, holds); err != nil {
				reason = err.Error()
				continue
			}
		}
		fitted, err := fitToParent(&parent, ttl, named, now)
		if err != nil {
			reason = fmt.Sprintf("delegation %s lifetime: %v", parent.ID, err)
			continue
		}
		if len(binding.Routes) > 0 {
			if err := secretroute.ProveContained(secret.Routes, binding.Routes, parent.Routes); err != nil {
				reason = fmt.Sprintf("delegation %s routes: %v", parent.ID, err)
				continue
			}
		}
		binding.ParentID = parent.ID
		binding.ExpiresAt = expiryAt(now, fitted)
		binding.SecretName = secret.Name
		binding.Receipt = &model.SecretGrantReceipt{BindingID: binding.ID, RequestID: binding.RequestID, SecretID: secret.ID, SecretName: secret.Name, SandboxID: binding.TargetID, EnvVar: binding.EnvName, Raw: binding.Raw, ParentID: parent.ID, Actor: binding.CreatedBy, At: now, ExpiresAt: binding.ExpiresAt, RouteLists: store.RouteLists(secret, binding, &parent)}
		return secret, fitted, nil
	}
	return nil, 0, apperrors.NewStatusError(http.StatusForbidden, "no live delegation covers this whole grant: "+reason)
}

// checkRawHolding refuses handing the value on raw under parent unless the
// discobox holds it raw there (ADR 26-12-09-907 §1): parent passes the value
// on raw, and is what delivers its variable in holds, the discobox's
// effective bindings, rather than shadowed there by another binding. A
// discobox holding the secret only as a sentinel never makes a value of it.
func checkRawHolding(parent *model.SecretBinding, holds store.EffectiveBindings) error {
	if !parent.PassesOnRaw() {
		return errNotPassingRaw(parent)
	}
	if use, ok := holds.UseFor(parent.EnvName); !ok || use.Binding.ID != parent.ID {
		return apperrors.NewStatusError(http.StatusForbidden, fmt.Sprintf(
			"delegation %s's raw use in %s is not what this discobox holds in that variable, so it does not hold the value raw", parent.ID, parent.EnvName))
	}
	return nil
}

// CreateSandboxSecretBinding addresses the target in the path. It grants
// use only — the value itself only from a raw holding (fitDelegation) — and
// returns just the committed grant's receipt.
func (s *Service) CreateSandboxSecretBinding(ctx context.Context, projectID, targetID string, in services.CreateSandboxSecretBindingBody) (*model.SecretGrantReceipt, error) {
	principal, _ := auth.PrincipalFromContext(ctx)
	if principal.Type != auth.PrincipalTypeSandbox {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "use the project binding endpoint for a person grant")
	}
	target, err := s.store.GetSandbox(ctx, projectID, targetID)
	if err != nil {
		return nil, apperrors.NotFound(err, "discobox not found")
	}
	input := services.SandboxBindingInput{Secret: in.Secret, EnvVar: in.EnvVar, Use: in.Use, Delegate: in.Delegate, Routes: in.Routes, TtlSeconds: in.TtlSeconds}
	if raw, ok := in.Raw.Get(); ok {
		input.Raw = apigen.NewOptSandboxBindingInputRaw(apigen.SandboxBindingInputRaw(raw))
	}
	if in.Delegate.Or(false) {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "this endpoint grants use only")
	}
	prepared, err := s.PrepareSandboxBindings(ctx, projectID, target, []services.SandboxBindingInput{input})
	if err != nil {
		return nil, err
	}
	err = s.store.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		if err := StoreSandboxBindingsTx(ctx, txStore, prepared); err != nil {
			return err
		}
		return s.markBindingHolders(ctx, txStore, tx, *prepared.Bindings[0])
	})
	if err != nil {
		return nil, err
	}
	return prepared.Bindings[0].Receipt, nil
}
