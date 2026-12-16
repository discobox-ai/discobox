package database

import (
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// migrateProjectRoles brings project_members to the roles (ADR 26-12-14-049
// §8). The column loses the 'member' default an earlier release gave it, so a
// write that leaves the role out is refused rather than read as an admin's,
// and every "owner" and "member" row, each a project's creator, becomes
// project_admin. Older servers sharing the database always name a role and
// still write those two during a rolling upgrade, so the rewrite runs on
// every start.
func migrateProjectRoles(db *gorm.DB) error {
	columns, err := db.Migrator().ColumnTypes(&model.ProjectMember{})
	if err != nil {
		return fmt.Errorf("read project_members columns: %w", err)
	}
	for _, column := range columns {
		if !strings.EqualFold(column.Name(), "role") {
			continue
		}
		if _, ok := column.DefaultValue(); !ok {
			break
		}
		if err := db.Migrator().AlterColumn(&model.ProjectMember{}, "Role"); err != nil {
			return fmt.Errorf("drop the default of project_members.role: %w", err)
		}
		if db.Name() == "postgres" {
			// AlterColumn changes the type; the default is its own statement.
			if err := db.Exec("ALTER TABLE project_members ALTER COLUMN role DROP DEFAULT").Error; err != nil {
				return fmt.Errorf("drop the default of project_members.role: %w", err)
			}
		}
	}
	return db.Model(&model.ProjectMember{}).
		Where("role IN ?", []string{"owner", "member"}).
		UpdateColumn("role", model.ProjectRoleAdmin).Error
}
