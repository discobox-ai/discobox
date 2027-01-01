package store

import (
	"context"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// LockHandoffSandboxes locks the project before the caller and target, in ID
// order, matching adoption, release and purge. It must run in a write transaction.
// The caller decides authorization from the returned current rows.
func (s *Store) LockHandoffSandboxes(ctx context.Context, projectID, holderID, targetID string) ([]model.Sandbox, error) {
	tx, err := s.getWrite(ctx)
	if err != nil {
		return nil, err
	}
	if err := lockProject(tx, projectID); err != nil {
		return nil, err
	}
	var rows []model.Sandbox
	err = tx.Clauses(locking(lockorder.NoKeyUpdate)).Where("project_id = ? AND id IN ?", projectID, []string{holderID, targetID}).Order("id").Find(&rows).Error
	return rows, err
}

// LockHandoffDelegations reads a secret and the candidate bindings of it that
// a discobox may hand it on under, locked. The secret is locked as every writer
// of several bindings locks it (LockBindings), so a concurrent change of a
// candidate either waits for the handoff or is seen by it.
func (s *Store) LockHandoffDelegations(ctx context.Context, projectID, secretID string, ids []string) (*model.Secret, []model.SecretBinding, error) {
	tx, err := s.getWrite(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := lockBindingSecrets(tx, projectID, []model.SecretBinding{{SecretID: secretID}}); err != nil {
		return nil, nil, err
	}
	secret, err := firstByID[model.Secret](tx.Where("project_id = ?", projectID), "id", secretID)
	if err != nil {
		return nil, nil, err
	}
	var parents []model.SecretBinding
	if len(ids) > 0 {
		err = tx.Clauses(locking(lockorder.Update)).Where("project_id = ? AND id IN ?", projectID, ids).Order("id").Find(&parents).Error
	}
	return secret, parents, err
}
