package store

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// ErrLastAdmin refuses a change that would leave a project with no
// project_admin (ADR 26-12-14-049 §4).
var ErrLastAdmin = errors.New("a project keeps at least one project_admin")

// ErrDefaultProjectOwner refuses removing the default project's owner from it:
// the server finds its default project through that membership (ADR
// 26-12-14-049 §5).
var ErrDefaultProjectOwner = errors.New("the operator stays a member of their default project")

// adminRoles are the stored values that make a project_admin.
var adminRoles = []string{model.ProjectRoleAdmin, "owner", "member"}

// ProjectRole is the role userID holds in projectID, or "" for none.
func (s *Store) ProjectRole(ctx context.Context, projectID, userID string) (string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return "", err
	}
	var member model.ProjectMember
	if err := read.Where("project_id = ? AND user_id = ?", projectID, userID).First(&member).Error; err != nil {
		if errors.Is(mapNotFound(err), ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	return model.NormalizeProjectRole(member.Role), nil
}

// ProjectRolesOfUsers is every role the users hold, by user and then project,
// read in one query for the re-check of what people hold open (ADR
// 26-12-14-049 §9).
func (s *Store) ProjectRolesOfUsers(ctx context.Context, userIDs []string) (map[string]map[string]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var members []model.ProjectMember
	if err := read.Where("user_id IN ?", userIDs).Find(&members).Error; err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	for _, member := range members {
		if out[member.UserID] == nil {
			out[member.UserID] = map[string]string{}
		}
		out[member.UserID][member.ProjectID] = model.NormalizeProjectRole(member.Role)
	}
	return out, nil
}

// ListProjectMembers is who is in a project, earliest first.
func (s *Store) ListProjectMembers(ctx context.Context, projectID string) ([]model.ProjectMember, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var members []model.ProjectMember
	if err := read.Where("project_id = ?", projectID).Order("created_at ASC, user_id ASC").Find(&members).Error; err != nil {
		return nil, err
	}
	for i := range members {
		members[i].Role = model.NormalizeProjectRole(members[i].Role)
	}
	return members, nil
}

// SetProjectMember gives userID role in the project, adding or changing their
// row. Demoting the last project_admin is refused, checked and written in one
// transaction that locks the project's row, so two admins cannot demote each
// other at once.
func (s *Store) SetProjectMember(ctx context.Context, projectID, userID, role string) (*model.ProjectMember, error) {
	if model.NormalizeProjectRole(role) != role || role == "" {
		return nil, fmt.Errorf("unknown project role %q", role)
	}
	var out model.ProjectMember
	err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		if _, err := lockProjectRow(tx, projectID); err != nil {
			return err
		}
		if role != model.ProjectRoleAdmin {
			if err := keepsAnAdmin(tx, projectID, userID); err != nil {
				return err
			}
		}
		member := model.ProjectMember{ProjectID: projectID, UserID: userID, Role: role}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "project_id"}, {Name: "user_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"role", "updated_at"}),
		}).Create(&member).Error; err != nil {
			return err
		}
		return tx.Where("project_id = ? AND user_id = ?", projectID, userID).First(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveProjectMember takes userID out of the project. The last project_admin
// stays, as does the default project's owner in it.
func (s *Store) RemoveProjectMember(ctx context.Context, projectID, userID string) error {
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		project, err := lockProjectRow(tx, projectID)
		if err != nil {
			return err
		}
		if project.Default && project.OwnerUserID == userID {
			return ErrDefaultProjectOwner
		}
		if err := keepsAnAdmin(tx, projectID, userID); err != nil {
			return err
		}
		result := tx.Where("project_id = ? AND user_id = ?", projectID, userID).Delete(&model.ProjectMember{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// lockProjectRow holds the project's row for the rest of the transaction on
// PostgreSQL; SQLite has one writer at a time.
func lockProjectRow(tx *gorm.DB, projectID string) (*model.Project, error) {
	return firstByID[model.Project](tx.Clauses(locking(lockorder.NoKeyUpdate)), "id", projectID)
}

// keepsAnAdmin refuses when userID is the project's only project_admin.
func keepsAnAdmin(tx *gorm.DB, projectID, userID string) error {
	var others, isAdmin int64
	admins := func() *gorm.DB {
		return tx.Model(&model.ProjectMember{}).Where("project_id = ? AND role IN ?", projectID, adminRoles)
	}
	if err := admins().Where("user_id = ?", userID).Count(&isAdmin).Error; err != nil {
		return err
	}
	if isAdmin == 0 {
		return nil
	}
	if err := admins().Where("user_id <> ?", userID).Count(&others).Error; err != nil {
		return err
	}
	if others == 0 {
		return ErrLastAdmin
	}
	return nil
}
