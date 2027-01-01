package store

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
	"gorm.io/gorm"
)

// CreateAPIAccessRequest shares the project lock with creation, purge and parent changes.
// The decision and the setting commit together; requests survive sandbox purge,
// closed as denied by system if still open (DenySandboxOpenRequestsTx).
func (s *Store) CreateAPIAccessRequest(ctx context.Context, req *model.APIAccessRequest) error {
	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockProject(tx, req.ProjectID); err != nil {
			return err
		}
		box, err := firstByID[model.Sandbox](tx.Clauses(locking(lockorder.NoKeyUpdate)).Where("project_id = ?", req.ProjectID), "id", req.RequesterSandboxID)
		if err != nil {
			return err
		}
		if box.DesiredState == model.DesiredStateDeleted || box.DesiredState == model.DesiredStateArchived {
			return apperrors.NewStatusError(http.StatusConflict, "an archived or deleting sandbox cannot request API access")
		}
		if box.DiscoboxAPI {
			return apperrors.NewStatusError(http.StatusConflict, "this sandbox already has API access")
		}
		var existing model.APIAccessRequest
		err = tx.Where("project_id = ? AND requester_sandbox_id = ? AND status = ?", req.ProjectID, req.RequesterSandboxID, model.SecretRequestStatusPending).First(&existing).Error
		if err == nil {
			*req = existing
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err := tx.Create(req).Error; err != nil {
			return err
		}
		txStore.attentionChanged(req.RequesterSandboxID)
		return nil
	})
}
func (s *Store) GetAPIAccessRequest(ctx context.Context, projectID, requestID string) (*model.APIAccessRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.APIAccessRequest](read.Where("project_id = ?", projectID), "id", requestID)
}
func (s *Store) ListAPIAccessRequests(ctx context.Context, projectID, status, requesterID string) ([]model.APIAccessRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.Where("project_id = ?", projectID)
	if status != "" {
		query = query.Where("status = ?", status)
	}
	if requesterID != "" {
		query = query.Where("requester_sandbox_id = ?", requesterID)
	}
	out := []model.APIAccessRequest{}
	err = query.Order("created_at DESC").Find(&out).Error
	return out, err
}

// ApproveAPIAccessRequest records a person's approval.
func (s *Store) ApproveAPIAccessRequest(ctx context.Context, projectID, requestID, userID string) (*model.APIAccessRequest, error) {
	return s.decideAPIAccessRequest(ctx, projectID, requestID, userID, true, "")
}

// DenyAPIAccessRequest records a person's denial, with what it says to the box
// that asked, if anything (ADR 26-12-04-993).
func (s *Store) DenyAPIAccessRequest(ctx context.Context, projectID, requestID, userID, message string) (*model.APIAccessRequest, error) {
	return s.decideAPIAccessRequest(ctx, projectID, requestID, userID, false, message)
}

// decideAPIAccessRequest writes either answer under the project lock: they
// differ only in what an approval changes besides the request.
func (s *Store) decideAPIAccessRequest(ctx context.Context, projectID, requestID, userID string, approve bool, message string) (*model.APIAccessRequest, error) {
	var result *model.APIAccessRequest
	err := s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockProject(tx, projectID); err != nil {
			return err
		}
		// Under the project lock nobody else writes the request, so it is read
		// for the sandbox it names, which is locked before it is.
		req, err := firstByID[model.APIAccessRequest](tx.Where("project_id = ?", projectID), "id", requestID)
		if err != nil {
			return err
		}
		if err := lockSandboxes(tx, projectID, lockorder.NoKeyUpdate, req.RequesterSandboxID); err != nil {
			return err
		}
		if req.Status != model.SecretRequestStatusPending {
			return apperrors.NewStatusError(http.StatusConflict, "API access request is already answered")
		}
		req.Status = model.SecretRequestStatusDenied
		if approve {
			box, err := firstByID[model.Sandbox](tx.Where("project_id = ?", projectID), "id", req.RequesterSandboxID)
			if err != nil {
				return err
			}
			if box.DesiredState == model.DesiredStateDeleted || box.DesiredState == model.DesiredStateArchived {
				return apperrors.NewStatusError(http.StatusConflict, "an archived or deleting sandbox cannot receive API access")
			}
			if err := txStore.SetSandboxDiscoboxAPI(ctx, projectID, box.ID, true); err != nil {
				return err
			}
			req.Status = model.SecretRequestStatusApproved
		}
		now := time.Now().UTC()
		req.DecidedAt = &now
		req.DecidedBy = userID
		req.Message = message
		if err := tx.Save(req).Error; err != nil {
			return err
		}
		txStore.attentionChanged(req.RequesterSandboxID)
		result = req
		return nil
	})
	return result, err
}

// denySandboxAPIAccessRequestsTx closes a sandbox's open API access request as
// denied by system (DenySandboxOpenRequestsTx). The record stays, as every
// decided one does.
func denySandboxAPIAccessRequestsTx(tx *gorm.DB, projectID, sandboxID string) error {
	if err := lockMatching(tx, &model.APIAccessRequest{}, lockorder.NoKeyUpdate,
		"project_id = ? AND requester_sandbox_id = ? AND status = ?", projectID, sandboxID, model.SecretRequestStatusPending); err != nil {
		return err
	}
	return tx.Model(&model.APIAccessRequest{}).
		Where("project_id = ? AND requester_sandbox_id = ? AND status = ?",
			projectID, sandboxID, model.SecretRequestStatusPending).
		Updates(map[string]any{
			"status": model.SecretRequestStatusDenied, "decided_at": closedAt(time.Now()), "decided_by": model.SecretBindingActorSystem,
		}).Error
}
