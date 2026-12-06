package store

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// SandboxRequestAnsweredSince reports whether any request the sandbox made — a
// credential, a trust, an adoption or API access — was answered at or after
// since: what the power reconcile asks before waking a sandbox it powered
// down for blocked (ADR 26-12-02-054 §4).
//
// A credential, adoption or API-access request is dated by its decided_at. A
// trust request has no such column, and stands in with its updated_at: the
// answer (ApproveHostTrustRequest, UpdateHostTrustRequestIfPending) and the
// deny a sandbox's archive makes (denySandboxHostTrustRequestsTx) are the
// writes that settle one and date it, and nothing writes a settled one again.
func (s *Store) SandboxRequestAnsweredSince(ctx context.Context, projectID, sandboxID string, since time.Time) (bool, error) {
	db, err := s.getWrite(ctx)
	if err != nil {
		return false, err
	}
	since = since.UTC()
	for _, query := range []*gorm.DB{
		db.Model(&model.SecretRequest{}).Where("project_id = ? AND sandbox_id = ? AND decided_at >= ?", projectID, sandboxID, since),
		db.Model(&model.HostTrustRequest{}).Where("project_id = ? AND sandbox_id = ? AND status <> ? AND updated_at >= ?", projectID, sandboxID, model.HostTrustRequestStatusPending, since),
		db.Model(&model.AdoptionRequest{}).Where("project_id = ? AND requester_sandbox_id = ? AND decided_at >= ?", projectID, sandboxID, since),
		db.Model(&model.APIAccessRequest{}).Where("project_id = ? AND requester_sandbox_id = ? AND decided_at >= ?", projectID, sandboxID, since),
	} {
		var count int64
		if err := query.WithContext(ctx).Limit(1).Count(&count).Error; err != nil {
			return false, err
		}
		if count > 0 {
			return true, nil
		}
	}
	return false, nil
}
