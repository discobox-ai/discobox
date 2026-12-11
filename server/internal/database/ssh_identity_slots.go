package database

import (
	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// retiredVariableIndexes are the unique indexes over a target's plain use
// bindings, and a sandbox's assignment rows, by variable alone, from before
// SSH identities (ADR 26-12-02-744 §4). An SSH identity delivers no
// variable, so its rows hold an empty one, and two of them on one target
// would collide there. Their successors, idx_secret_binding_variable and
// idx_sandbox_secret_variable, leave SSH identities out, and
// idx_secret_binding_ssh_identity and idx_sandbox_secret_ssh_identity key
// them by their secret instead.
var retiredVariableIndexes = []struct {
	model           any
	name, successor string
}{
	{&model.SecretBinding{}, "idx_secret_binding_plain_use", "idx_secret_binding_variable"},
	{&model.SandboxSecret{}, "idx_sandbox_secret_env", sandboxSecretVariableIndex},
}

// dropRetiredVariableIndexes drops the by-variable indexes before AutoMigrate
// makes their successors, for the reason dropRetiredPlainUseIndex does: a
// partial index's condition cannot be changed in place, and AutoMigrate
// never revisits one that exists by name, so each successor has a name of
// its own. It rewrites no row: every row stored before SSH identities is a
// variable's, which the successors hold as the old indexes did.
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
		if migrator.HasColumn(retired.model, "agent_requested") && !migrator.HasIndex(retired.model, retired.successor) {
			if err := migrator.RenameIndex(retired.model, retired.name, retired.successor); err != nil {
				return err
			}
			continue
		}
		if err := migrator.DropIndex(retired.model, retired.name); err != nil {
			return err
		}
	}
	return nil
}
