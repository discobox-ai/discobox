package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretformat"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// CreateSandboxSecret persists a sandbox secret assignment.
func (s *Store) CreateSandboxSecret(ctx context.Context, assignment *model.SandboxSecret) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Create(assignment).Error
}

// ListSandboxSecrets returns every secret assignment for a sandbox: each
// sentinel provisioned into it and registered with its proxy.
func (s *Store) ListSandboxSecrets(ctx context.Context, projectID, sandboxID string) ([]model.SandboxSecret, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out []model.SandboxSecret
	err = read.Where("project_id = ? AND sandbox_id = ?", projectID, sandboxID).
		Order("env_name ASC").Find(&out).Error
	return out, err
}

// NewSandboxBinding is a binding built but not stored: a freshly minted
// sentinel for one slot and secret on one discobox, injected into it like
// every other (ADR 26-10-27-880), or for an SSH identity's slot the pool's
// handle for the key. Approving an agent's request and giving a grant at
// create both bind this way.
func (s *Store) NewSandboxBinding(ctx context.Context, projectID, sandboxID string, slot model.UseSlot, secret *model.Secret) (*model.SandboxSecret, error) {
	format := s.SentinelFormat(ctx, secret)
	sentinel, err := secretformat.MintSentinel(format)
	if err != nil {
		return nil, err
	}
	return &model.SandboxSecret{
		ProjectID:   projectID,
		SandboxID:   sandboxID,
		SecretID:    secret.ID,
		EnvName:     slot.EnvName,
		SSHIdentity: slot.SSHKey != "",
		Sentinel:    sentinel,
		Format:      format,
	}, nil
}

// FindSandboxSecretByEnv returns a sandbox's binding of one environment
// variable, or ErrNotFound.
func (s *Store) FindSandboxSecretByEnv(ctx context.Context, projectID, sandboxID, envName string) (*model.SandboxSecret, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out model.SandboxSecret
	err = read.Where("project_id = ? AND sandbox_id = ? AND env_name = ? AND NOT ssh_identity", projectID, sandboxID, envName).First(&out).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSandboxSecretBySentinel returns the assignment for a sandbox and sentinel.
func (s *Store) GetSandboxSecretBySentinel(ctx context.Context, sandboxID, sentinel string) (*model.SandboxSecret, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out model.SandboxSecret
	if err := read.Where("sandbox_id = ? AND sentinel = ?", sandboxID, sentinel).First(&out).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &out, nil
}

// DeleteSandboxSecrets removes all secret assignments for a sandbox.
func (s *Store) DeleteSandboxSecrets(ctx context.Context, sandboxID string) error {
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		return deleteMatching(tx, &model.SandboxSecret{}, "sandbox_id = ?", sandboxID)
	})
}

// UpdateSandboxSecret persists a changed assignment. Rebinding is the only
// writer: a harness-config rebind repoints an assignment at the secret its
// binding now names, re-minting the sentinel when the new secret's format
// differs.
func (s *Store) UpdateSandboxSecret(ctx context.Context, assignment *model.SandboxSecret) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Model(&model.SandboxSecret{}).
		Where("id = ?", assignment.ID).
		Updates(map[string]any{
			"binding_id": assignment.BindingID,
			"secret_id":  assignment.SecretID,
			"sentinel":   assignment.Sentinel,
			"format":     assignment.Format,
			"raw":        assignment.Raw,
			// A row repointed, or made raw again, has handed this binding's
			// value over to nobody yet.
			"raw_delivered_revision": 0,
		}).Error
}

// RecordRawDelivery records that a raw binding's value at a secret revision
// is being handed to the pool of the sandbox a row delivers it to (ADR
// 26-10-27-840 §5): the row's delivered revision moves, and the binding's
// delivered event is written with it, once per revision and row. The row and
// the binding are read again here, the row locked: one gone, repointed to
// another binding, or no longer raw is ErrNotFound, and nothing may be handed
// out. A revision already recorded writes nothing.
//
// The binding's row is locked in the same transaction, so the event is
// ordered against every other change to the binding as theirs are
// (recordBindingEventTx).
func (s *Store) RecordRawDelivery(ctx context.Context, assignment *model.SandboxSecret, bindingID string, revision int64) error {
	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		// The binding before the row it delivers to, and its secret before
		// both, as every writer of a binding has it.
		if _, err := txStore.LockSecretBinding(ctx, assignment.ProjectID, bindingID); err != nil {
			return err
		}
		var row model.SandboxSecret
		if err := tx.Clauses(locking(lockorder.NoKeyUpdate)).Where("id = ?", assignment.ID).First(&row).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		var binding model.SecretBinding
		if err := tx.Where("project_id = ? AND id = ?", row.ProjectID, bindingID).First(&binding).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if row.Raw == "" || row.BindingID != binding.ID || binding.Raw != row.Raw {
			return ErrNotFound
		}
		if row.RawDeliveredRevision == revision {
			return nil
		}
		if err := tx.Model(&model.SandboxSecret{}).Where("id = ?", row.ID).Update("raw_delivered_revision", revision).Error; err != nil {
			return err
		}
		return recordBindingEventTx(tx, &binding, model.SecretBindingEventDelivered,
			BindingChange{Actor: model.SecretBindingActorSystem, Cause: row.SandboxID})
	})
}

// deleteSandboxSecretsBySecret removes every assignment naming a secret. It runs
// inside DeleteSecret's transaction: an assignment whose secret is gone is a
// sentinel the proxy still swaps on but can never resolve, which reaches the
// harness as an unexplained 401 rather than a missing credential.
func deleteSandboxSecretsBySecret(tx *gorm.DB, secretID string) error {
	return deleteMatching(tx, &model.SandboxSecret{}, "secret_id = ?", secretID)
}

// ListSandboxIDsForHarnessConfig returns the non-archived sandboxes running a
// harness config, which are the sandboxes a binding change has to reach.
func (s *Store) ListSandboxIDsForHarnessConfig(ctx context.Context, projectID, harnessConfigID string) ([]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	err = read.Model(&model.Sandbox{}).
		Where("project_id = ? AND harness_config_id = ?", projectID, harnessConfigID).
		Where("state NOT IN ?", []string{model.SandboxStateArchived, model.SandboxStateDeleted}).
		Order("id ASC").
		Pluck("id", &out).Error
	return out, err
}

// SentinelGrants are the grants a pool holds each of a sandbox's sentinels
// to (ADR 26-11-03-329 §3): first the one for the binding its row was
// materialized for — the secret's route lists, the binding's when it has
// any, and its parent's when it has one with any (ADR 26-10-27-880 §4) — and
// then one for each addition that stacks on that binding in its variable,
// each with its expiry. A request passes when some grant passes it. Every
// sentinel has an entry, since the pool sends a sentinel with none nowhere;
// one whose binding or secret is gone gets a single grant of one empty list,
// which allows nothing.
//
// The additions are read from the sandbox's resolved bindings, the reading
// materialization makes its rows from, so a grant is never sent for an
// addition the row's binding does not stand under.
func (s *Store) SentinelGrants(ctx context.Context, sandbox *model.Sandbox, assignments []model.SandboxSecret, now time.Time) (map[string][]secretroute.Grant, error) {
	out := make(map[string][]secretroute.Grant, len(assignments))
	if len(assignments) == 0 {
		return out, nil
	}
	effective, err := s.ResolveSandboxBindings(ctx, sandbox, now)
	if err != nil {
		return nil, err
	}
	for _, assignment := range assignments {
		grants, err := s.sentinelGrants(ctx, sandbox.ProjectID, &assignment, effective)
		if err != nil {
			return nil, err
		}
		out[assignment.Sentinel] = grants
	}
	return out, nil
}

// SentinelGenerations are the value generation (model.Secret.ValueGeneration)
// of each sentinel's secret, keyed by sentinel: what a pool's proxy drops a
// value it holds of another generation by (#1022). A row whose secret is gone
// has none; its grants send it nowhere.
func (s *Store) SentinelGenerations(ctx context.Context, projectID string, assignments []model.SandboxSecret) (map[string]string, error) {
	out := make(map[string]string, len(assignments))
	secrets := map[string]*model.Secret{}
	for _, assignment := range assignments {
		secret, ok := secrets[assignment.SecretID]
		if !ok {
			var err error
			secret, err = s.GetSecret(ctx, projectID, assignment.SecretID)
			if errors.Is(err, ErrNotFound) {
				secret = nil
			} else if err != nil {
				return nil, err
			}
			secrets[assignment.SecretID] = secret
		}
		if secret != nil {
			out[assignment.Sentinel] = secret.ValueGeneration()
		}
	}
	return out, nil
}

// SecretMetadata is, per secret-bound variable, what its secret's value
// records it to be: its scopes and plan (ADR 26-12-03-730), and, for a
// sign-in that applies to the sandbox, the sign-in and what it displaces (ADR
// 26-12-15-359 §3). Raw bindings are never delivered into the sandbox, so they
// have none, and SSH identities deliver no variable; nor has a variable whose secret records none of it, or is gone. A
// value that cannot be opened has no scopes or plan rather than failing the
// delivery, as describing a secret does: that is advice to the harness, and
// the sentinel works without it.
func (s *Store) SecretMetadata(ctx context.Context, sandbox *model.Sandbox, assignments []model.SandboxSecret, now time.Time) (map[string]sandboxconfig.SecretMetadata, error) {
	effective, err := s.ResolveSandboxBindings(ctx, sandbox, now)
	if err != nil {
		return nil, err
	}
	out := map[string]sandboxconfig.SecretMetadata{}
	secrets := map[string]*model.Secret{}
	for _, assignment := range assignments {
		if assignment.Raw != "" || assignment.SSHIdentity {
			continue
		}
		secret, ok := secrets[assignment.SecretID]
		if !ok {
			var err error
			secret, err = s.GetSecret(ctx, sandbox.ProjectID, assignment.SecretID)
			if errors.Is(err, ErrNotFound) {
				secret = nil
			} else if err != nil {
				return nil, err
			}
			secrets[assignment.SecretID] = secret
		}
		if secret == nil {
			continue
		}
		var metadata sandboxconfig.SecretMetadata
		value, err := s.OpenSecretValue(ctx, secret)
		if err == nil && value != nil {
			metadata.Scopes, metadata.SubscriptionType = value.Scopes, value.SubscriptionType
		}
		for _, signIn := range effective.SignIns {
			// A row may lag its binding: it is the sign-in only once it
			// delivers it.
			if signIn.Binding.ID != assignment.BindingID {
				continue
			}
			metadata.SignIn = &sandboxconfig.SecretSignIn{
				Provider: signIn.Secret.SignInProvider, Type: signIn.Secret.Type, Claims: deliverableClaims(signIn.Secret.Claims, value),
				Displaces: signIn.displaces(assignments),
			}
		}
		if !metadata.Equal(sandboxconfig.SecretMetadata{}) {
			out[assignment.EnvName] = metadata
		}
	}
	return out, nil
}

// deliverableClaims are a sign-in's claims that may go into a box: none that
// holds its current credentials. The sign-in route refuses such a claim; this
// holds a value stored before it did, or one a renewal made a credential of.
// With the value unreadable, no claim goes.
func deliverableClaims(claims map[string]string, value *model.SecretValue) map[string]string {
	if len(claims) == 0 || value == nil {
		return nil
	}
	out := map[string]string{}
	for name, claim := range claims {
		if !harness.ClaimCarriesCredential(claim, value.Token, value.RefreshToken) {
			out[name] = claim
		}
	}
	return out
}

// SentinelGrantsFor are the grants one row's sentinel is held to, as
// SentinelGrants reads them: what a resolve of it checks.
func (s *Store) SentinelGrantsFor(ctx context.Context, sandbox *model.Sandbox, assignment *model.SandboxSecret, now time.Time) ([]secretroute.Grant, error) {
	effective, err := s.ResolveSandboxBindings(ctx, sandbox, now)
	if err != nil {
		return nil, err
	}
	return s.sentinelGrants(ctx, sandbox.ProjectID, assignment, effective)
}

func (s *Store) sentinelGrants(ctx context.Context, projectID string, assignment *model.SandboxSecret, effective EffectiveBindings) ([]secretroute.Grant, error) {
	grant, err := s.bindingGrant(ctx, projectID, assignment.BindingID, assignment.SecretID)
	if err != nil {
		return nil, err
	}
	grants := []secretroute.Grant{grant}
	applied, ok := effective.UseFor(assignment.UseSlot())
	// A raw row's sentinel is the handle the pool watches the value itself
	// by: nothing stacks on it (ADR 26-11-03-329 Deferred). resolveBindings
	// already leaves an addition beside a raw binding unapplied; the row's
	// own delivery is checked too, since a row may lag its binding.
	if !ok || applied.Binding.ID != assignment.BindingID || assignment.Raw != "" || applied.Binding.Raw != "" {
		return grants, nil
	}
	if len(applied.Additions) == 0 {
		return grants, nil
	}
	secret, err := s.GetSecret(ctx, projectID, assignment.SecretID)
	if errors.Is(err, ErrNotFound) {
		return grants, nil
	}
	if err != nil {
		return nil, err
	}
	for _, addition := range applied.Additions {
		grants = append(grants, secretroute.Grant{
			Lists:     RouteLists(secret, &addition.Binding, addition.Parent),
			ExpiresAt: BindingExpiry(&addition.Binding, addition.Parent),
			Adds:      true,
			Binding:   addition.Binding.ID,
			Revision:  addition.Binding.RevisionMark(),
		})
	}
	return grants, nil
}

// bindingGrant is the grant a credential delivered under a binding is held
// to: its route lists, when the binding stops authorizing, whether it is an
// addition, and the binding and revision that mark it (ADR 26-12-04-514 §2).
// Nowhere, as one empty list and no mark, when the binding or its secret is
// gone, or the binding is of another secret than the row says.
func (s *Store) bindingGrant(ctx context.Context, projectID, bindingID, secretID string) (secretroute.Grant, error) {
	nowhere := secretroute.Grant{Lists: [][]secretroute.Route{{}}}
	if bindingID == "" {
		return nowhere, nil
	}
	binding, err := s.SecretBindingByExactID(ctx, projectID, bindingID)
	if errors.Is(err, ErrNotFound) {
		return nowhere, nil
	}
	if err != nil {
		return secretroute.Grant{}, err
	}
	if binding.SecretID != secretID {
		return nowhere, nil
	}
	secret, err := s.GetSecret(ctx, projectID, binding.SecretID)
	if errors.Is(err, ErrNotFound) {
		return nowhere, nil
	}
	if err != nil {
		return secretroute.Grant{}, err
	}
	var parent *model.SecretBinding
	if binding.ParentID != "" {
		if parent, err = s.SecretBindingByExactID(ctx, projectID, binding.ParentID); errors.Is(err, ErrNotFound) {
			return nowhere, nil
		} else if err != nil {
			return secretroute.Grant{}, err
		}
	}
	return secretroute.Grant{
		Lists:     RouteLists(secret, binding, parent),
		ExpiresAt: BindingExpiry(binding, parent),
		Adds:      binding.Adds,
		Binding:   binding.ID,
		Revision:  binding.RevisionMark(),
	}, nil
}

// RouteLists are the route lists a credential is held to under binding, and
// parent when it was handed on under one: the secret's always, first, and the
// binding's and the parent's when they have any. It is the one builder of
// them: what the pool is sent, what resolve checks, and what a listing shows.
func RouteLists(secret *model.Secret, binding, parent *model.SecretBinding) [][]secretroute.Route {
	sourced := SourcedRouteLists(secret, binding, parent)
	lists := make([][]secretroute.Route, len(sourced))
	for i, list := range sourced {
		lists[i] = list.Routes
	}
	return lists
}

// SourcedRouteList is one of RouteLists' lists and whose it is.
type SourcedRouteList struct {
	// Source is one of agentcreds.RouteSourceSecret and its siblings.
	Source string
	Routes []secretroute.Route
}

// SourcedRouteLists are RouteLists, in the same order, each with whose it is.
func SourcedRouteLists(secret *model.Secret, binding, parent *model.SecretBinding) []SourcedRouteList {
	lists := []SourcedRouteList{{Source: agentcreds.RouteSourceSecret, Routes: secret.Routes}}
	for _, constraint := range secret.RouteConstraints {
		lists = append(lists, SourcedRouteList{Source: agentcreds.RouteSourceConstraint, Routes: constraint})
	}
	if len(binding.Routes) > 0 {
		lists = append(lists, SourcedRouteList{Source: agentcreds.RouteSourceBinding, Routes: binding.Routes})
	}
	if parent != nil && len(parent.Routes) > 0 {
		lists = append(lists, SourcedRouteList{Source: agentcreds.RouteSourceParent, Routes: parent.Routes})
	}
	return lists
}

// ListSandboxIDsHoldingSecret returns the discoboxes with a sentinel injected
// for a secret, so a change to where the secret may be sent reaches them.
func (s *Store) ListSandboxIDsHoldingSecret(ctx context.Context, projectID, secretID string) ([]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	err = read.Model(&model.SandboxSecret{}).
		Where("project_id = ? AND secret_id = ?", projectID, secretID).
		Distinct("sandbox_id").Order("sandbox_id ASC").
		Pluck("sandbox_id", &out).Error
	return out, err
}

// DeleteSandboxSecret removes one sentinel row: a binding that no longer
// applies to its sandbox.
func (s *Store) DeleteSandboxSecret(ctx context.Context, id string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Where("id = ?", id).Delete(&model.SandboxSecret{}).Error
}
