package projects

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func (s *Service) ListProjectMembers(ctx context.Context, projectID string) ([]model.ProjectMember, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	members, err := s.store.ListProjectMembers(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	for i := range members {
		members[i].Role = model.NormalizeProjectRole(members[i].Role)
	}
	return members, nil
}

// SetProjectMember gives a person a role in a project, or changes it
// (ADR 26-12-14-049 §4).
func (s *Service) SetProjectMember(ctx context.Context, projectID, userID, role string) (*model.ProjectMember, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "userId is required")
	}
	if !slices.Contains([]string{model.ProjectRoleView, model.ProjectRoleMember, model.ProjectRoleAdmin}, role) {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("role must be %s, %s, or %s", model.ProjectRoleView, model.ProjectRoleMember, model.ProjectRoleAdmin))
	}
	// A new member is a person, or whoever is asking: an ID nobody signs in
	// with would hold a role no one can use.
	current, err := s.store.ProjectRole(ctx, project.ID, userID)
	if err != nil {
		return nil, err
	}
	if current == "" && !auth.IsPersonID(userID) {
		if principal, _ := auth.PrincipalFromContext(ctx); principal.UserID != userID {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "userId is not a person's ID; a person reads theirs with whoami")
		}
	}
	var member *model.ProjectMember
	if err := s.changeMembers(ctx, project.ID, func(txStore *store.Store) error {
		var err error
		member, err = txStore.SetProjectMember(ctx, project.ID, userID, role)
		return err
	}); err != nil {
		return nil, err
	}
	return member, nil
}

// RemoveProjectMember ends a person's role in a project.
func (s *Service) RemoveProjectMember(ctx context.Context, projectID, userID string) error {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return apperrors.NotFound(err, "project not found")
	}
	return s.changeMembers(ctx, project.ID, func(txStore *store.Store) error {
		return txStore.RemoveProjectMember(ctx, project.ID, strings.TrimSpace(userID))
	})
}

func memberError(err error) error {
	switch {
	case errors.Is(err, store.ErrLastAdmin), errors.Is(err, store.ErrDefaultProjectOwner):
		return apperrors.NewStatusError(http.StatusConflict, err.Error())
	default:
		return apperrors.NotFound(err, "not a member of this project")
	}
}

// changeMembers writes a change to a project's members and, in the same
// transaction, marks the proxy policy of its discoboxes: who is in a project
// decides what its pools' proxies refuse. Then what the change no longer allows
// is ended.
func (s *Service) changeMembers(ctx context.Context, projectID string, change func(*store.Store) error) error {
	if err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if err := change(txStore); err != nil {
			return memberError(err)
		}
		return s.sandboxes.MarkProxyPolicyChangedTx(ctx, txStore, txDB, projectID, "", "")
	}); err != nil {
		return err
	}
	s.rolesChanged()
	return nil
}
