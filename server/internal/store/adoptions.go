package store

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
	"gorm.io/gorm"
)

// checkAdoptionTx holds the adoption rules. A filer or approver calls it
// under the project's lock with lockRows set, locking the requester and child
// rows in ID order: every parent writer takes that lock, so the ancestor walk
// and a following write are indivisible. CheckAdoption calls it with neither,
// so its answer locks nothing and decides nothing.
func checkAdoptionTx(tx *gorm.DB, projectID, requesterID, childID string, lockRows bool) (*model.Sandbox, error) {
	conflict := func(message string) error { return apperrors.NewStatusError(http.StatusConflict, message) }
	query := tx
	if lockRows {
		query = tx.Clauses(locking(lockorder.NoKeyUpdate))
	}
	var targets []model.Sandbox
	if err := query.Where("project_id = ? AND id IN ?", projectID, []string{requesterID, childID}).Order("id ASC").Find(&targets).Error; err != nil {
		return nil, err
	}
	var requester, child *model.Sandbox
	for i := range targets {
		if targets[i].ID == requesterID {
			requester = &targets[i]
		}
		if targets[i].ID == childID {
			child = &targets[i]
		}
	}
	if requester == nil {
		return nil, conflict("requesting sandbox no longer exists in this project")
	}
	if requester.DesiredState == model.DesiredStateDeleted || requester.DesiredState == model.DesiredStateArchived {
		return nil, conflict("an archived or deleting sandbox cannot adopt")
	}
	if !requester.DiscoboxAPI {
		return nil, conflict("requesting sandbox may not call the discobox API")
	}
	if child == nil {
		return nil, conflict("child sandbox does not exist in this project")
	}
	if child.ID == requester.ID {
		return nil, conflict("a sandbox cannot adopt itself")
	}
	if child.DesiredState == model.DesiredStateDeleted || child.DesiredState == model.DesiredStateArchived || child.State == model.SandboxStateArchived {
		return nil, conflict("an archived or deleting sandbox cannot be adopted")
	}
	if child.ParentSandboxID != nil && *child.ParentSandboxID == requester.ID {
		return nil, conflict("requester already leads this sandbox")
	}
	seen := map[string]bool{requester.ID: true}
	for parent := requester.ParentSandboxID; parent != nil; {
		if *parent == child.ID {
			return nil, conflict("adoption would create a cycle")
		}
		if seen[*parent] {
			return nil, conflict("existing parent chain contains a cycle")
		}
		seen[*parent] = true
		var ancestor model.Sandbox
		if err := tx.Where("project_id = ? AND id = ?", projectID, *parent).First(&ancestor).Error; err != nil {
			return nil, err
		}
		parent = ancestor.ParentSandboxID
	}
	// Adoption cannot move a sandbox under a member (ADR 26-12-14-049 §3):
	// what leads a sandbox reaches its terminal, files and ports, and so any
	// value it holds. A requester led by, or itself, a discobox of a person
	// who is not an admin takes only a subtree made wholly by such people.
	below, err := belowAdmin(tx, projectID)
	if err != nil {
		return nil, err
	}
	chain, err := leadChain(tx, requester)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(chain, func(s model.Sandbox) bool { return below(s.CreatedByUserID) }) {
		creators, err := subtreeCreators(tx, child)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(creators, func(creator string) bool { return !below(creator) }) {
			return nil, apperrors.NewStatusError(http.StatusForbidden, "a discobox led by a project member's may adopt only discoboxes made by project members, the ones it leads included")
		}
	}
	return child, nil
}

// CheckAdoption answers whether requesterID could file an adoption request for
// childID now, by the same rules CreateAdoptionRequest applies: nil when it
// could, the 409 that request would get when it could not. It reads without a
// transaction or any lock, from the read store it is called on, so its answer
// is advice, not a reservation; the request itself checks again under lock.
func (s *Store) CheckAdoption(ctx context.Context, projectID, requesterID, childID string) error {
	read, err := s.getRead(ctx)
	if err != nil {
		return err
	}
	_, err = checkAdoptionTx(read, projectID, requesterID, childID, false)
	return err
}

func (s *Store) CreateAdoptionRequest(ctx context.Context, req *model.AdoptionRequest) error {
	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockProject(tx, req.ProjectID); err != nil {
			return err
		}
		if _, err := checkAdoptionTx(tx, req.ProjectID, req.RequesterSandboxID, req.ChildSandboxID, true); err != nil {
			return err
		}
		var existing model.AdoptionRequest
		err := tx.Where("project_id = ? AND requester_sandbox_id = ? AND child_sandbox_id = ? AND status = ?", req.ProjectID, req.RequesterSandboxID, req.ChildSandboxID, model.SecretRequestStatusPending).First(&existing).Error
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

func (s *Store) GetAdoptionRequest(ctx context.Context, projectID, requestID string) (*model.AdoptionRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.AdoptionRequest](read.Where("project_id = ?", projectID), "id", requestID)
}

func (s *Store) ListAdoptionRequests(ctx context.Context, projectID, status, requesterID string) ([]model.AdoptionRequest, error) {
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
	out := []model.AdoptionRequest{}
	err = query.Order("created_at DESC").Find(&out).Error
	return out, err
}

// ApproveAdoptionRequest records a person's approval.
func (s *Store) ApproveAdoptionRequest(ctx context.Context, projectID, requestID, userID string) (*model.AdoptionRequest, error) {
	return s.decideAdoptionRequest(ctx, projectID, requestID, userID, true, "")
}

// DenyAdoptionRequest records a person's denial, with what it says to the box
// that asked, if anything (ADR 26-12-04-993).
func (s *Store) DenyAdoptionRequest(ctx context.Context, projectID, requestID, userID, message string) (*model.AdoptionRequest, error) {
	return s.decideAdoptionRequest(ctx, projectID, requestID, userID, false, message)
}

// decideAdoptionRequest writes either answer under the project lock: they
// differ only in what an approval changes besides the request.
func (s *Store) decideAdoptionRequest(ctx context.Context, projectID, requestID, userID string, approve bool, message string) (*model.AdoptionRequest, error) {
	var result *model.AdoptionRequest
	err := s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockProject(tx, projectID); err != nil {
			return err
		}
		// Under the project lock nobody else writes the request, so it is read
		// for the sandboxes it names, which are locked before it is.
		req, err := firstByID[model.AdoptionRequest](tx.Where("project_id = ?", projectID), "id", requestID)
		if err != nil {
			return err
		}
		if req.Status != model.SecretRequestStatusPending {
			return apperrors.NewStatusError(http.StatusConflict, "adoption request is already answered")
		}
		if approve {
			child, err := checkAdoptionTx(tx, projectID, req.RequesterSandboxID, req.ChildSandboxID, true)
			if err != nil {
				return err
			}
			req.ReplacedParentSandboxID = child.ParentSandboxID
			if err := tx.Model(&model.Sandbox{}).Where("project_id = ? AND id = ?", projectID, child.ID).Update("parent_sandbox_id", req.RequesterSandboxID).Error; err != nil {
				return err
			}
			txStore.sandboxChanged(child.ID)
			req.Status = model.SecretRequestStatusApproved
		} else {
			if err := lockSandboxes(tx, projectID, lockorder.NoKeyUpdate, req.RequesterSandboxID); err != nil {
				return err
			}
			req.Status = model.SecretRequestStatusDenied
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

// ReleaseSandbox rechecks the caller's authority under the parent-write lock.
// Empty parentID is a person; a sandbox supplies its own ID.
func (s *Store) ReleaseSandbox(ctx context.Context, projectID, sandboxID, parentID string) error {
	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockProject(tx, projectID); err != nil {
			return err
		}
		child, err := firstByID[model.Sandbox](tx.Clauses(locking(lockorder.NoKeyUpdate)).Where("project_id = ?", projectID), "id", sandboxID)
		if err != nil {
			return err
		}
		if child.ParentSandboxID == nil {
			return apperrors.NewStatusError(http.StatusConflict, "sandbox has no parent")
		}
		if parentID != "" && *child.ParentSandboxID != parentID {
			return apperrors.NewStatusError(http.StatusForbidden, "sandbox is no longer your child")
		}
		if err := tx.Model(child).Update("parent_sandbox_id", nil).Error; err != nil {
			return err
		}
		txStore.sandboxChanged(child.ID)
		return nil
	})
}

func (s *Store) clearSandboxChildrenTx(tx *gorm.DB, projectID, parentID string) error {
	adopters, err := pendingAdoptersTx(tx, projectID, parentID)
	if err != nil {
		return err
	}
	var children []model.Sandbox
	// Lock children, the purged sandbox and the sandboxes asking to adopt it
	// together, in ID order: closing those asks notes their requesters
	// (closeSandboxRequestsTx).
	if err := tx.Clauses(locking(lockorder.Update)).Where("project_id = ? AND (parent_sandbox_id = ? OR id = ? OR id IN ?)", projectID, parentID, parentID, adopters).Order("id ASC").Find(&children).Error; err != nil {
		return err
	}
	for _, child := range children {
		if child.ID == parentID || child.ParentSandboxID == nil || *child.ParentSandboxID != parentID {
			continue
		}
		if err := tx.Model(&model.Sandbox{}).Where("id = ?", child.ID).Update("parent_sandbox_id", nil).Error; err != nil {
			return err
		}
		s.sandboxChanged(child.ID)
	}
	return nil
}

// pendingAdoptersTx is the sandboxes with an open adoption request naming
// sandboxID as the child, other than itself. Under the project lock, which
// filing one takes, the set cannot grow.
func pendingAdoptersTx(tx *gorm.DB, projectID, sandboxID string) ([]string, error) {
	adopters := []string{}
	err := tx.Model(&model.AdoptionRequest{}).
		Where("project_id = ? AND child_sandbox_id = ? AND requester_sandbox_id <> ? AND status = ?", projectID, sandboxID, sandboxID, model.SecretRequestStatusPending).
		Distinct().Order("requester_sandbox_id ASC").Pluck("requester_sandbox_id", &adopters).Error
	return adopters, err
}

// denySandboxAdoptionRequestsTx closes as denied by system the open adoption
// requests a sandbox filed or is the child of (DenySandboxOpenRequestsTx),
// noting each sandbox that filed one: a request naming this sandbox as the
// child was another's approval.
func (s *Store) denySandboxAdoptionRequestsTx(tx *gorm.DB, projectID, sandboxID string) error {
	open := tx.Model(&model.AdoptionRequest{}).
		Where("project_id = ? AND (requester_sandbox_id = ? OR child_sandbox_id = ?) AND status = ?",
			projectID, sandboxID, sandboxID, model.SecretRequestStatusPending)
	var requesters []string
	if err := open.Session(&gorm.Session{}).Order("requester_sandbox_id ASC").Distinct().Pluck("requester_sandbox_id", &requesters).Error; err != nil {
		return err
	}
	if err := lockMatching(tx, &model.AdoptionRequest{}, lockorder.NoKeyUpdate,
		"project_id = ? AND (requester_sandbox_id = ? OR child_sandbox_id = ?) AND status = ?",
		projectID, sandboxID, sandboxID, model.SecretRequestStatusPending); err != nil {
		return err
	}
	if err := open.Updates(map[string]any{
		"status": model.SecretRequestStatusDenied, "decided_at": closedAt(time.Now()), "decided_by": model.SecretBindingActorSystem,
	}).Error; err != nil {
		return err
	}
	s.attentionChanged(requesters...)
	return nil
}
