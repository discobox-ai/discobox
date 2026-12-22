package database

import (
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// retiredVariableIndexes are the unique indexes over a target's plain use
// bindings, and a sandbox's assignment rows, by variable alone, from before
// SSH identities (ADR 26-12-12-398 §4). An SSH identity delivers no
// variable, so its rows hold an empty one, and two of them on one target
// would collide there. Their successors, idx_secret_binding_variable and
// idx_sandbox_secret_variable, leave SSH identities out, and
// idx_secret_binding_ssh_identity and idx_sandbox_secret_ssh_identity key
// them by their secret instead.
//
// Each old name is kept, over its successor's columns and condition: a
// server of the release before, started on this database in a rollback or
// beside this one in a rolling upgrade, finds an index of that name and
// leaves it, where it would otherwise make the old index again and fail on
// the second SSH identity of a target. The keepers cost one more index on
// two small tables; their removal, once no rollback target needs them, is
// #2455.
var retiredVariableIndexes = []struct {
	model           any
	table           string
	name, successor string
	// keeper is the old name's index as this release keeps it: the
	// successor's columns and condition.
	keeper string
}{
	{&model.SecretBinding{}, "secret_bindings", "idx_secret_binding_plain_use", "idx_secret_binding_variable",
		"(target_kind, target_id, env_name) WHERE use AND NOT adds AND NOT ssh_identity"},
	{&model.SandboxSecret{}, "sandbox_secrets", "idx_sandbox_secret_env", sandboxSecretVariableIndex,
		"(sandbox_id, env_name) WHERE NOT ssh_identity"},
}

// dropRetiredVariableIndexes drops the by-variable indexes before AutoMigrate
// makes their successors, for the reason dropRetiredPlainUseIndex does: a
// partial index's condition cannot be changed in place, and AutoMigrate
// never revisits one that exists by name, so each successor has a name of
// its own. It rewrites no row: every row stored before SSH identities is a
// variable's, which the successors hold as the old indexes did.
//
// An index of the old name that already leaves SSH identities out is the
// keeper keepRetiredVariableIndexNames made, and stays. One that does not is
// the old index, from before this release or made again by a server of the
// release before.
//
// A database from the judge's time still flags its agent bindings, which may
// share a variable with an injected one, so the successor could not be made
// over its rows yet: its index is renamed to the successor's, keeping the
// flag in it, so AutoMigrate leaves it, and retireAgentBindings, which takes
// the flag out, makes the successor as the model declares it.
func dropRetiredVariableIndexes(db *gorm.DB) error {
	migrator := db.Migrator()
	for _, retired := range retiredVariableIndexes {
		if !migrator.HasTable(retired.model) || !migrator.HasIndex(retired.model, retired.name) {
			continue
		}
		definition, err := indexDefinition(db, retired.name)
		if err != nil {
			return err
		}
		if strings.Contains(definition, "ssh_identity") {
			continue
		}
		if migrator.HasColumn(retired.model, "agent_requested") && !migrator.HasIndex(retired.model, retired.successor) {
			if err := migrator.RenameIndex(retired.model, retired.name, retired.successor); err != nil {
				return err
			}
			continue
		}
		// DROP INDEX by name rather than the migrator's, which on PostgreSQL
		// qualifies it with a schema expression a search_path DSN breaks.
		if err := db.Exec(fmt.Sprintf("DROP INDEX IF EXISTS %q", retired.name)).Error; err != nil {
			return fmt.Errorf("drop retired index %s: %w", retired.name, err)
		}
	}
	return nil
}

// keepRetiredVariableIndexNames makes each retired by-variable index's name
// again, over its successor's columns and condition (retiredVariableIndexes
// says why). It runs once the successors exist, after the judge's agent
// bindings are retired, so the rows it covers are those its successor does.
// CREATE UNIQUE INDEX IF NOT EXISTS is the same statement on SQLite and
// PostgreSQL, and finds nothing to do once each is there.
func keepRetiredVariableIndexNames(db *gorm.DB) error {
	migrator := db.Migrator()
	for _, retired := range retiredVariableIndexes {
		if !migrator.HasTable(retired.model) {
			continue
		}
		statement := fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS %q ON %q %s", retired.name, retired.table, retired.keeper)
		if err := db.Exec(statement).Error; err != nil {
			return fmt.Errorf("keep index name %s: %w", retired.name, err)
		}
	}
	return nil
}

// indexDefinition is the statement that made the named index, as the
// database reports it: SQLite's sqlite_master text, PostgreSQL's
// pg_indexes.indexdef in the current schema. Empty for an index it does not
// hold.
func indexDefinition(db *gorm.DB, name string) (string, error) {
	var query string
	switch db.Name() {
	case "sqlite":
		query = "SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?"
	case "postgres":
		query = "SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?"
	default:
		return "", fmt.Errorf("index definition: unsupported database %q", db.Name())
	}
	var definitions []string
	if err := db.Raw(query, name).Scan(&definitions).Error; err != nil {
		return "", fmt.Errorf("index definition %s: %w", name, err)
	}
	if len(definitions) == 0 {
		return "", nil
	}
	return definitions[0], nil
}
