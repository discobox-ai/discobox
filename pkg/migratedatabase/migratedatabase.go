// Package migratedatabase defines how the CLI asks its staged server to move
// the server's SQLite database into PostgreSQL ("discobox admin server
// migrate-database", ADR 26-12-09-704).
package migratedatabase

// Capability is what a server that has the migrate-database subcommand
// prints for "--version --capabilities". A server without it would take the
// subcommand as a request to start serving, so the CLI asks first.
const Capability = "migrate-database-v1"

// Command is the server's subcommand. "--replace" after it replaces what the
// target holds.
const Command = "migrate-database"

// TargetEnv names the environment variable the target DSN is passed in,
// rather than an argument, which any user of the machine can read from the
// process list.
const TargetEnv = "DISCOBOX_MIGRATE_DATABASE_TO"
