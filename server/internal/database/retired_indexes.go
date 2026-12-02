package database

import (
	"fmt"

	"gorm.io/gorm"
)

// retiredIndexes are indexes the models no longer declare. AutoMigrate never
// drops an index, so a database made before each was retired still carries
// it, paying for it on every write; dropRetiredIndexes removes them.
//
// Each was retired for one of two reasons (#1956):
//   - it is a leading prefix of a composite index on the same table, which
//     answers every lookup it did;
//   - it is on a boolean or a small enum, which no query narrows well by and
//     which only gives the planner, with no statistics, an index to choose
//     wrongly.
//
// A name here must never be declared again: the step would drop it on every
// start after AutoMigrate made it.
var retiredIndexes = []string{
	// Prefixes of a composite unique index.
	"idx_projects_owner_user_id",
	"idx_harness_configs_project_id",
	"idx_pools_project_id",
	"idx_sandboxes_project_id",
	"idx_secrets_project_id",
	"idx_sandbox_secrets_sandbox_id",
	"idx_ssh_keys_project_id",
	"idx_project_skills_sources_project_id",
	"idx_project_gateways_project_id",
	// Booleans and lifecycle enums.
	"idx_projects_default",
	"idx_pools_ready",
	"idx_pools_schedulable",
	"idx_pools_degraded",
	"idx_pools_desired_state",
	"idx_pools_state",
	"idx_sandboxes_desired_state",
	"idx_sandboxes_state",
	"idx_secrets_anonymous",
	// Single columns idx_secret_request_sandbox_status now leads with or
	// carries; every query of the table names the project.
	"idx_secret_requests_project_id",
	"idx_secret_requests_sandbox_id",
}

// dropRetiredIndexes drops every index in retiredIndexes that this database
// still has. DROP INDEX IF EXISTS is the same statement on SQLite and Postgres,
// and finds nothing to do once each is gone, so the step is idempotent.
func dropRetiredIndexes(db *gorm.DB) error {
	for _, name := range retiredIndexes {
		if err := db.Exec(fmt.Sprintf("DROP INDEX IF EXISTS %q", name)).Error; err != nil {
			return fmt.Errorf("drop retired index %s: %w", name, err)
		}
	}
	return nil
}
