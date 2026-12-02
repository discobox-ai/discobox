package database

import (
	"encoding/json"
	"fmt"
	"log"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// sandboxHasSkills is a sandboxes row whose retired skills column holds some.
const sandboxHasSkills = "skills IS NOT NULL AND skills NOT IN ('', 'null', '{}')"

// moveSandboxSkillsToTable moves the skills each sandbox was created with out
// of sandboxes.skills and into a sandbox_skills row of their own
// (ADR 26-12-02-624 §2), then drops the column. In the row they were rewritten
// with every write to the sandbox; in their own table nothing writes them after
// the create.
//
// It runs before AutoMigrate, which would otherwise leave the column, and the
// skills in it, behind a model that no longer names it. The stored JSON is
// copied as it is, by one statement that keeps a row already there, so every
// fingerprint stays what it was and a start that dies before the drop copies
// again and changes nothing. A sandbox whose names were never recorded beside
// its skills gets them, since a read of one sandbox loads its skills only when
// it names any; one whose skills do not decode is logged and left without, as
// it read before, and never fails the start. Once the column is gone it does
// nothing.
func moveSandboxSkillsToTable(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Sandbox{}) || !migrator.HasColumn("sandboxes", "skills") {
		return nil
	}
	if err := migrator.AutoMigrate(&model.SandboxSkills{}); err != nil {
		return fmt.Errorf("create sandbox_skills: %w", err)
	}
	if err := db.Exec(`INSERT INTO sandbox_skills (sandbox_id, skills)
		SELECT id, skills FROM sandboxes WHERE ` + sandboxHasSkills + `
		ON CONFLICT (sandbox_id) DO NOTHING`).Error; err != nil {
		return fmt.Errorf("copy sandboxes.skills into sandbox_skills: %w", err)
	}
	var unnamed []struct {
		ID     string
		Skills string
	}
	if err := db.Table("sandboxes").Select("id", "skills").
		Where(sandboxHasSkills).
		Where("skill_names IS NULL OR skill_names IN ('', 'null', '[]')").
		Find(&unnamed).Error; err != nil {
		return fmt.Errorf("list sandboxes with unnamed skills: %w", err)
	}
	for _, row := range unnamed {
		var skills sandboxconfig.Skills
		if err := json.Unmarshal([]byte(row.Skills), &skills); err != nil {
			log.Printf("sandbox %s: its skills do not decode, so their names are not recorded and a read leaves them unloaded: %v", row.ID, err)
			continue
		}
		names, err := json.Marshal(skills.Names())
		if err != nil {
			return err
		}
		if err := db.Table("sandboxes").Where("id = ?", row.ID).UpdateColumn("skill_names", string(names)).Error; err != nil {
			return fmt.Errorf("record the skill names of sandbox %s: %w", row.ID, err)
		}
	}
	return dropRetiredColumn(db, "sandboxes", "sandboxes", "skills")
}
