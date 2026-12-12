package store

import (
	"context"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// SSHIdentities returns the public identity for each active SSH key binding.
// The pool adds the current public SSH routes when building the box document.
func (s *Store) SSHIdentities(ctx context.Context, projectID string, assignments []model.SandboxSecret) (map[string]sandboxconfig.SSHIdentity, error) {
	out := make(map[string]sandboxconfig.SSHIdentity)
	if len(assignments) == 0 {
		return out, nil
	}
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(assignments))
	for _, assignment := range assignments {
		ids = append(ids, assignment.SecretID)
	}
	var keys []model.Secret
	if err := read.Select("id", "public_key", "ssh_raw_only").Where("project_id = ? AND id IN ? AND type = ?", projectID, ids, model.SecretTypeSSHKey).Find(&keys).Error; err != nil {
		return nil, err
	}
	public := make(map[string]model.Secret, len(keys))
	for _, key := range keys {
		public[key.ID] = key
	}
	for _, assignment := range assignments {
		key := public[assignment.SecretID]
		if key.PublicKey == "" || (key.SSHRawOnly && assignment.Raw == "") {
			continue
		}
		identity := sandboxconfig.SSHIdentity{PublicKey: key.PublicKey, BindingID: assignment.BindingID}
		if assignment.Raw == sandboxconfig.RawDeliveryFile {
			identity.RawFile = assignment.EnvName
		}
		out[assignment.Sentinel] = identity
	}
	return out, nil
}
