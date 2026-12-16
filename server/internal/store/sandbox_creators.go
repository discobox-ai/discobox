package store

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// What the creator of a discobox, and of those leading it, may be given (ADR
// 26-12-14-049 §3). A person's role bounds it; anyone else is not held to one.

// CreatorMayResolve reports whether a secret may be resolved for sandbox at
// all: a person who created it must still hold project_member or above.
func (s *Store) CreatorMayResolve(ctx context.Context, sandbox *model.Sandbox) (bool, error) {
	if !model.IsPersonID(sandbox.CreatedByUserID) {
		return true, nil
	}
	role, err := s.ProjectRole(ctx, sandbox.ProjectID, sandbox.CreatedByUserID)
	if err != nil {
		return false, err
	}
	return model.ProjectRoleAllows(role, model.ProjectRoleMember), nil
}

// MayHoldRawValue reports whether sandbox may be handed a secret's value
// itself: neither its creator, nor the creator of any sandbox leading it at
// any depth, is a person who is not the project's admin. It is asked at each
// handover, so a demotion counts from the next one.
func (s *Store) MayHoldRawValue(ctx context.Context, sandbox *model.Sandbox) (bool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return false, err
	}
	below, err := belowAdmin(read, sandbox.ProjectID)
	if err != nil {
		return false, err
	}
	chain, err := leadChain(read, sandbox)
	if err != nil {
		return false, err
	}
	for i := range chain {
		if below(chain[i].CreatedByUserID) {
			return false, nil
		}
	}
	return true, nil
}

// belowAdmin answers, for one project, whether a user ID is a person's who is
// not its admin.
func belowAdmin(db *gorm.DB, projectID string) (func(userID string) bool, error) {
	var admins []string
	if err := db.Model(&model.ProjectMember{}).
		Where("project_id = ? AND role IN ?", projectID, adminRoles).
		Pluck("user_id", &admins).Error; err != nil {
		return nil, err
	}
	isAdmin := make(map[string]bool, len(admins))
	for _, id := range admins {
		isAdmin[id] = true
	}
	return func(userID string) bool { return model.IsPersonID(userID) && !isAdmin[userID] }, nil
}

// leadChain is sandbox and every sandbox leading it, at any depth. A leader
// that is gone ends the chain.
func leadChain(db *gorm.DB, sandbox *model.Sandbox) ([]model.Sandbox, error) {
	chain := []model.Sandbox{*sandbox}
	seen := map[string]bool{sandbox.ID: true}
	for parent := sandbox.ParentSandboxID; parent != nil; {
		if seen[*parent] {
			return nil, fmt.Errorf("sandbox %s has a cycle in the sandboxes leading it", sandbox.ID)
		}
		seen[*parent] = true
		var rows []model.Sandbox
		if err := db.Where("project_id = ? AND id = ?", sandbox.ProjectID, *parent).Limit(1).Find(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		chain = append(chain, rows[0])
		parent = rows[0].ParentSandboxID
	}
	return chain, nil
}

// subtreeCreators is who created root and every sandbox it leads, at any
// depth.
func subtreeCreators(db *gorm.DB, root *model.Sandbox) ([]string, error) {
	creators := []string{root.CreatedByUserID}
	seen := map[string]bool{root.ID: true}
	for level := []string{root.ID}; len(level) > 0; {
		var children []model.Sandbox
		if err := db.Where("project_id = ? AND parent_sandbox_id IN ?", root.ProjectID, level).Find(&children).Error; err != nil {
			return nil, err
		}
		level = level[:0]
		for i := range children {
			if seen[children[i].ID] {
				continue
			}
			seen[children[i].ID] = true
			level = append(level, children[i].ID)
			creators = append(creators, children[i].CreatedByUserID)
		}
	}
	return creators, nil
}
