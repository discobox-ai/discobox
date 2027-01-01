package database

import (
	"fmt"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// keepSandboxReportColumns adds the columns of sandboxes that held a sandbox's
// reports before they had tables of their own, to a database that has none of
// them. model.Sandbox no longer names them, but a server of the release before
// uses them, and this one uses them for a sandbox whose reports have not moved
// (ADR 26-12-31-025 §5).
//
// It adds each column itself rather than through AutoMigrate, which compares
// the whole table with the model it is given and would rebuild it.
func keepSandboxReportColumns(db *gorm.DB) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(&model.SandboxReportColumns{}); err != nil {
		return err
	}
	for _, field := range stmt.Schema.Fields {
		if held, err := hasColumn(db, stmt.Schema.Table, field.DBName); err != nil {
			return err
		} else if held {
			continue
		}
		if err := db.Migrator().AddColumn(&model.SandboxReportColumns{}, field.Name); err != nil {
			return fmt.Errorf("add sandboxes.%s: %w", field.DBName, err)
		}
	}
	return nil
}

// clearUnusableReportTimes clears the times in sandboxes that came from a
// sandbox and that model.ReportedTime would not have let in. An earlier release
// stored them as they came. SQLite's driver cannot read a year of five digits
// back, so one such time fails every read of the table it is in, among them
// the merge of the reports that every start makes. The sandbox loses the time
// of that report until its next one.
func clearUnusableReportTimes(db *gorm.DB) error {
	unusable := "extract(year FROM %[1]s) NOT BETWEEN 1 AND 9999"
	if db.Name() == "sqlite" {
		// Stored as text, which a four-digit year starts.
		unusable = "substr(%[1]s, 5, 1) <> '-'"
	}
	for _, column := range []string{"agent_status_observed_at", "resources_observed_at", "meta_observed_at", "last_active_at"} {
		if err := db.Table("sandboxes").Where(fmt.Sprintf(unusable, column)).UpdateColumn(column, nil).Error; err != nil {
			return fmt.Errorf("clear unusable sandboxes.%s: %w", column, err)
		}
	}
	return nil
}
