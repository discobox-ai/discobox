// Package database opens and migrates application database connections.
package database

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/gormdb"
)

// DB wraps the application write/read GORM pools.
type DB struct {
	Write *gorm.DB
	Read  *gorm.DB

	pools   *gormdb.Pools
	replica bool

	// stopUpkeep ends the upkeep Maintain started, and upkeep waits for it
	// to stop; stopUpkeep is nil until Maintain starts any.
	stopUpkeep context.CancelFunc
	upkeep     sync.WaitGroup
}

// Config controls New.
type Config struct {
	Driver  gormdb.Driver
	DSN     string
	ReadDSN string
	// StallDumpDir is where a goroutine dump is written when a statement
	// has run for a second (stallDumps). Empty writes none: a tool that
	// only reads the database leaves no files behind.
	StallDumpDir string
}

// New opens database pools using the shared GORM database opener. Both pools
// log through newSQLLogger, which never writes a statement's bound values.
// The write pool also logs a transaction that holds its connection for
// slowWriteTx (writePool), and, with a StallDumpDir, both pools dump the
// process's goroutines when a statement runs for stallAfter (stallDumps).
// Both record every operation's duration to the global meter provider
// (operationMetrics).
func New(cfg Config) (*DB, error) {
	pools, err := gormdb.Open(gormdb.Config{
		Driver:  cfg.Driver,
		DSN:     cfg.DSN,
		ReadDSN: cfg.ReadDSN,
		Logger:  newSQLLogger(os.Stdout, slowSQL),
	})
	if err != nil {
		return nil, err
	}
	if err := watchPools(pools, cfg.StallDumpDir); err != nil {
		_ = pools.Close()
		return nil, err
	}
	return &DB{
		Write: pools.Write,
		Read:  pools.Read,
		pools: pools,
		// Only Postgres reads a separate database for a read DSN. SQLite
		// ignores it, and synced Turso opens it as a second connection to
		// the same local file, which sees every commit.
		replica: pools.Driver == gormdb.DriverPostgres && cfg.ReadDSN != "",
	}, nil
}

// watchPools makes the write pool log its long transactions, has both pools
// record their operations' durations and, with a dump directory, has both dump
// the goroutines on a stalled statement.
func watchPools(pools *gormdb.Pools, stallDumpDir string) error {
	metrics, err := newOperationMetrics()
	if err != nil {
		return err
	}
	if err := timeWriteTransactions(pools.Write, slowWriteTx, slowCommit, log.Printf, metrics); err != nil {
		return err
	}
	watches := []func(*gorm.DB) error{metrics.watch}
	if stallDumpDir != "" {
		dumps := &stallDumps{dir: stallDumpDir, after: stallAfter, every: stallDumpEvery, keep: stallDumpsKept, logf: log.Printf}
		watches = append(watches, dumps.watch)
	}
	for _, watch := range watches {
		if err := watch(pools.Write); err != nil {
			return err
		}
		// GORM keeps callbacks in its Config, and gormdb opens both pools with
		// one: registered on the write pool, they run on the read pool too.
		if pools.Read.Callback() != pools.Write.Callback() {
			if err := watch(pools.Read); err != nil {
				return err
			}
		}
	}
	return nil
}

// Maintain keeps a SQLite database in shape until Close. It checkpoints the
// WAL now and every walCheckpointInterval (walCheckpoints), and gives the
// query planner its statistics now and hourly (plannerStats). The server
// calls it once, after Migrate, so the first analysis sees the tables and
// indexes the migrations made. Opening the database does not, since a tool
// that only reads it (discobox-secret-dump) must not write to it. On any
// other database it does nothing.
//
// A failed checkpoint or analysis is logged and does not fail the start:
// the next tick checkpoints again, and statistics make queries faster,
// never correct.
func (db *DB) Maintain(ctx context.Context) {
	wal := newWALCheckpoints(db.pools)
	stats := newPlannerStats(db.pools)
	if (wal == nil && stats == nil) || db.stopUpkeep != nil {
		return
	}
	keepCtx, stop := context.WithCancel(context.Background())
	db.stopUpkeep = stop
	if wal != nil {
		if err := wal.checkpoint(ctx); err != nil {
			log.Printf("database: checkpoint the WAL: %v", err)
		}
		db.upkeep.Go(func() { wal.keep(keepCtx, walCheckpointInterval) })
	}
	if stats != nil {
		if err := stats.analyze(ctx); err != nil {
			log.Printf("database: collect planner statistics: %v", err)
		}
		db.upkeep.Go(func() { stats.keep(keepCtx, plannerStatsInterval) })
	}
}

// CurrentRead is a read handle that sees every committed write: the read
// pool when it reads the primary database itself (SQLite and Turso, or
// Postgres with no read DSN), and the write handle when it is a Postgres
// replica that may lag. It is for a read that decides a
// write but must not queue behind write transactions, as SQLite's single
// write connection would make it.
func (db *DB) CurrentRead() *gorm.DB {
	if db.replica {
		return db.Write
	}
	return db.Read
}

// Migrate runs all current application migrations.
//
// It intentionally does not perform tenant-era compatibility rewrites. Databases
// with legacy tenant_id columns or tenant-scoped keys must be exported or
// recreated into the current single-database schema before running this server.
func (db *DB) Migrate(ctx context.Context) error {
	write := db.Write.WithContext(ctx)
	// Asked before anything creates a table: whether the database is one from
	// before this start, whose switch to incremental auto-vacuum is logged
	// (reclaimSQLiteFreePages).
	vacuums := store.VacuumsSQLite(write)
	existed := false
	if vacuums {
		var err error
		if existed, err = sqliteHasTables(write); err != nil {
			return err
		}
	}
	// Runs before AutoMigrate, unlike every other step here: it clears the way
	// for a unique index AutoMigrate is about to create, and creating that
	// index is what fails on duplicate data.
	if err := deduplicateSandboxNames(write); err != nil {
		return err
	}
	// Also pre-AutoMigrate, for the same shape of reason: AutoMigrate applies
	// runtime_state's NOT NULL by rebuilding the table, and the rebuild fails
	// on the rows it would have to repair.
	if err := prepareSandboxStateSplit(write); err != nil {
		return err
	}
	// Pre-AutoMigrate as well, and for the sharpest reason of the three: this is
	// a rename, and AutoMigrate cannot tell one from an addition. Left to it,
	// it would add max_grant_ttl_seconds at its default and leave every
	// configured limit behind in the old column — every secret silently reset
	// to an hour, with the evidence still in the table.
	if err := renameSecretGrantTTLColumn(write); err != nil {
		return err
	}
	// The same number under its binding name (ADR 26-10-27-880 §1), renamed
	// here for the reason the grant rename above is: AutoMigrate would add
	// the new column empty and leave every limit in the old one.
	if err := renameSecretBindingTTLColumn(write); err != nil {
		return err
	}
	// A secret's name is now its whole uniqueness domain, and AutoMigrate's
	// index over it fails on a project that holds two secrets of one name.
	if err := deduplicateSecretNames(write); err != nil {
		return err
	}
	// Before AutoMigrate too: the column is added here, with every pool that
	// exists set to keep the plain HTTP its sandboxes were made with, in one
	// transaction, since nothing tells a pool from before the column from one
	// made since once it exists (ADR 26-10-29-481 §3).
	if err := addPoolAgentEndpointTLSSetting(write); err != nil {
		return err
	}
	// Before AutoMigrate for the same reason: nothing tells a sandbox's
	// stored agent status from before the column from one since once it
	// exists (ADR 26-12-09-943 §3).
	if err := addSandboxAgentStatusEarlierRun(write); err != nil {
		return err
	}
	// Before AutoMigrate for the same reason: once the column exists, nothing
	// tells a sandbox past its first create from before it.
	if err := addSandboxProvisioningEnded(write); err != nil {
		return err
	}
	// Read before AutoMigrate adds the columns, which is the one moment a row
	// with no image kind is known to be one from before kinds.
	if err := prepareSecretRequestParts(write); err != nil {
		return err
	}
	if err := addSandboxParents(write); err != nil {
		return err
	}
	// Before AutoMigrate: the use index's condition narrowed to plain
	// bindings, and AutoMigrate leaves an index of a known name as it is.
	if err := dropRetiredPlainUseIndex(write); err != nil {
		return err
	}
	// Before AutoMigrate, which would leave the column behind a model that no
	// longer names it.
	if err := moveSandboxSkillsToTable(write); err != nil {
		return err
	}
	// Before AutoMigrate: the column is added here, with saved logins' old
	// default limit lifted in one transaction, since nothing tells a database
	// from before the column from one since once it exists.
	if err := addSavedSecretEnvName(write); err != nil {
		return err
	}
	backfillPoolKinds := addsColumn(write, &model.Pool{}, "image_kind")
	if err := write.AutoMigrate(model.AllModels()...); err != nil {
		return err
	}

	if err := migrateProjectRoles(write); err != nil {
		return err
	}
	if err := migrateChildAuthority(write); err != nil {
		return err
	}
	if err := dropRetiredIndexes(write); err != nil {
		return err
	}

	// The engine's dirty set, which a binding written with an expiry marks in
	// its own transaction (store.recordBindingEventTx).
	if err := reconcile.Migrate(write); err != nil {
		return err
	}
	// The leases the servers sharing this database hold: each one's own, and
	// each duty only one of them may do at a time.
	if err := cluster.Migrate(write); err != nil {
		return err
	}
	// Once every table exists and before any step below compares a time:
	// SQLite compares times as text, and a time a server stored before its
	// pools bound times in UTC holds its own offset, which compares by wall
	// clock against a UTC now (#2440). Nothing on Postgres.
	if n, err := db.pools.RewriteTimesUTC(ctx); err != nil {
		return err
	} else if n > 0 {
		log.Printf("database: rewrote %d stored times to UTC", n)
	}
	if backfillPoolKinds {
		if err := backfillPoolImageKinds(write); err != nil {
			return err
		}
	}
	// After the engine's table exists: once, for the value generation's
	// change of shape.
	if err := redeliverSentinelGenerations(write); err != nil {
		return err
	}
	if err := dropHarnessImageColumns(write); err != nil {
		return err
	}
	if err := respellDiscoVMImageKinds(write); err != nil {
		return err
	}
	if err := widenSecretUniquenessIndex(write); err != nil {
		return err
	}
	if err := migrateSecretTypes(write); err != nil {
		return err
	}
	if err := normalizeSecretHosts(write); err != nil {
		return err
	}
	if err := moveSecretHostsToLists(write); err != nil {
		return err
	}
	if err := migrateHarnessFileBindings(write); err != nil {
		return err
	}
	if err := migrateLibkrunProviderType(write); err != nil {
		return err
	}
	if err := migrateMacOSProviderType(write); err != nil {
		return err
	}
	if err := dropPoolBootstrapTokens(write); err != nil {
		return err
	}
	if err := dropJobQueueArtifacts(write); err != nil {
		return err
	}
	if err := dropLegacyProjectSlug(write); err != nil {
		return err
	}
	if err := dropSandboxResourceRequestColumns(write); err != nil {
		return err
	}
	if err := dropPoolImageStaging(write); err != nil {
		return err
	}
	if err := dropExchangeRecipeColumn(write); err != nil {
		return err
	}
	if err := renameSandboxEgressReconcile(write); err != nil {
		return err
	}
	if err := dropProjectEvents(write); err != nil {
		return err
	}
	if err := dropSandboxAccessIssuerKeys(write); err != nil {
		return err
	}
	if err := migrateSandboxStateSplit(write); err != nil {
		return err
	}
	if err := backfillSecretValueUpdatedAt(write); err != nil {
		return err
	}
	if err := denyOrphanedSandboxRequests(write); err != nil {
		return err
	}
	if err := retireCredentialJudge(write); err != nil {
		return err
	}
	if err := retireSecretGrants(write); err != nil {
		return err
	}
	// After retireSecretGrants, which makes bindings out of the grants a
	// release from before them saved a login with.
	if err := backfillSavedSecretEnvNames(write); err != nil {
		return err
	}
	// After retireCredentialJudge, which finds a judge by the harness mode
	// this drops.
	if err := retireConfigureFlow(write); err != nil {
		return err
	}
	// After the two retirements above, which read routes in the shape they
	// were stored in.
	if err := upgradeRouteShapes(write); err != nil {
		return err
	}
	// After the route upgrade, which converts the routes it moves.
	if err := splitSecretRequestParts(write); err != nil {
		return err
	}
	// Older approvals may have edited routes: never infer their consent from a live binding.
	for _, part := range []string{"use", "delegate"} {
		if err := write.Model(&model.SecretRequest{}).Where(part+"_outcome = ? AND "+part+"_approved_scope = ?", model.SecretRequestPartApproved, "").Update(part+"_approved_scope", "legacy-unknown").Error; err != nil {
			return err
		}
	}

	// After the split, which makes the use parts this records.
	if err := recordReplacingApprovals(write); err != nil {
		return err
	}
	if err := rekeySandboxOrigins(write); err != nil {
		return err
	}
	if err := markRuntimeEnvHolders(write); err != nil {
		return err
	}
	// Last but one, so the state each sandbox's first event reports is what
	// the steps above left.
	if err := store.BackfillSandboxEvents(write); err != nil {
		return err
	}
	// Last, so it gives back what every step above freed.
	if vacuums {
		return reclaimSQLiteFreePages(write, existed)
	}
	return nil
}

// dropHarnessImageColumns drops the harness_configs columns a harness kept
// beside its bundle: image, image_digest, image_kind and platforms. A harness
// is its bundle and nothing else (ADR 26-10-16-423 §2, ADR 26-11-01-122): the
// kind of box and its platform are its pool's, and a manifest file is no
// longer a harness.
//
// Each config that still recorded an image — a runnable image from before
// bundles, or a file:// manifest file — is logged with it first, which is the
// only record left of what its owner registered. Its row is kept: with no
// bundle it was registered before bundles, which create and repair refuse,
// naming `admin harness update --bundle`, until a bundle is registered for it.
//
// A sandbox's own image pin is not touched: the pool keeps the container a
// sandbox from before bundles runs by the fingerprint that pin is part of,
// and the sandbox leaves it when it is pinned to its bundles
// (sandboxes.Service.PinUndeliveredSandboxes).
//
// Once the columns are gone it does nothing.
func dropHarnessImageColumns(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.HarnessConfig{}) {
		return nil
	}
	if migrator.HasColumn(&model.HarnessConfig{}, "image") {
		var configs []map[string]any
		if err := db.Table("harness_configs").Select("id", "project_id", "slug", "bundle", "image", "image_digest").
			Where("image <> ?", "").Find(&configs).Error; err != nil {
			return err
		}
		for _, config := range configs {
			log.Printf("dropped the image harness config %s (%s) of project %s recorded, %s@%s (bundle %q): a harness is its bundle, and one with none runs nowhere until one is registered for it",
				columnText(config["id"]), columnText(config["slug"]), columnText(config["project_id"]),
				columnText(config["image"]), columnText(config["image_digest"]), columnText(config["bundle"]))
		}
	}
	for _, column := range []string{"image", "image_digest", "image_kind", "platforms"} {
		if err := dropRetiredColumn(db, &model.HarnessConfig{}, "harness_configs", column); err != nil {
			return fmt.Errorf("drop harness_configs.%s: %w", column, err)
		}
	}
	return nil
}

// columnText is a text column read into a map, as a driver hands it back,
// or nothing for one that was not selected.
func columnText(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case []byte:
		return string(v)
	default:
		return fmt.Sprint(v)
	}
}

// addPoolAgentEndpointTLSSetting adds pools' disable_agent_endpoint_tls and
// sets it on every pool that exists, in one transaction: a pool made before
// the setting reaches its sandboxes' agents over plain HTTP, and keeps doing
// so, while one made after gets TLS by default. A start that dies part way
// leaves neither, and the next adds both; once the column exists this does
// nothing, so a pool made since is never touched.
func addPoolAgentEndpointTLSSetting(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Pool{}) || migrator.HasColumn(&model.Pool{}, "disable_agent_endpoint_tls") {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Migrator().AddColumn(&model.Pool{}, "DisableAgentEndpointTLS"); err != nil {
			return fmt.Errorf("add pools.disable_agent_endpoint_tls: %w", err)
		}
		return tx.Model(&model.Pool{}).Where("1 = 1").UpdateColumn("disable_agent_endpoint_tls", true).Error
	})
}

// addSandboxAgentStatusEarlierRun adds sandboxes' agent_status_earlier_run
// and sets it on every sandbox not running, in one transaction: such a
// sandbox's stored agent status is from a run that has ended, and a status
// from an earlier run asks for no power-down (ADR 26-12-09-943 §3). A
// running one's is its current run's, or is cleared by its next status
// either way. Every release's sandboxes table has runtime_state, and
// prepareSandboxStateSplit, before this, has cleared any NULL in it. Once the
// column exists this does nothing.
func addSandboxAgentStatusEarlierRun(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Sandbox{}) || migrator.HasColumn(&model.Sandbox{}, "agent_status_earlier_run") {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Migrator().AddColumn(&model.Sandbox{}, "AgentStatusEarlierRun"); err != nil {
			return fmt.Errorf("add sandboxes.agent_status_earlier_run: %w", err)
		}
		return tx.Model(&model.Sandbox{}).Where("runtime_state <> ?", model.SandboxRuntimeStateRunning).
			UpdateColumn("agent_status_earlier_run", true).Error
	})
}

// addSandboxProvisioningEnded adds sandboxes' provisioning_ended and sets it,
// in one transaction, on every sandbox whose first create has ended: one in
// any state but pending or awaiting_source, or in those and repaired since. A
// sandbox waiting for its source again after an unarchive or an upgrade is not
// told from one waiting for the first time, so its next create is measured as
// its first. Once the column exists this does nothing.
func addSandboxProvisioningEnded(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Sandbox{}) || migrator.HasColumn(&model.Sandbox{}, "provisioning_ended") {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Migrator().AddColumn(&model.Sandbox{}, "ProvisioningEnded"); err != nil {
			return fmt.Errorf("add sandboxes.provisioning_ended: %w", err)
		}
		ended := tx.Where("state NOT IN ?", []string{model.SandboxStatePending, model.SandboxStateAwaitingSource})
		if tx.Migrator().HasColumn(&model.Sandbox{}, "repair_generation") {
			ended = ended.Or("repair_generation <> 0")
		}
		return tx.Model(&model.Sandbox{}).Where(ended).UpdateColumn("provisioning_ended", true).Error
	})
}

// addSavedSecretEnvName adds secrets.saved_env_name and, once, lifts the old
// default limit off the saved logins (liftConfiguredSecretGrantLimits): a save
// honors a limit from this column's release on, and a lift run at every start
// would erase an hour a person set.
func addSavedSecretEnvName(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Secret{}) || migrator.HasColumn(&model.Secret{}, "saved_env_name") {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Migrator().AddColumn(&model.Secret{}, "SavedEnvName"); err != nil {
			return fmt.Errorf("add secrets.saved_env_name: %w", err)
		}
		return liftConfiguredSecretGrantLimits(tx)
	})
}

// addsColumn reports whether the table of model predates column: it exists,
// and has none for AutoMigrate to add. A step gated on it runs on the one
// upgrade that adds the column.
func addsColumn(db *gorm.DB, model any, column string) bool {
	migrator := db.Migrator()
	return migrator.HasTable(model) && !migrator.HasColumn(model, column)
}

// respellDiscoVMImageKinds rewrites every pool's image kind
// stored as `discovm/<driver>`, the spelling releases before ADR 26-10-15-629
// wrote, as `vm/<driver>`, the only spelling platform.ParseImageKind reads.
// It runs on every start, before anything scans a kind; after the first it
// matches nothing.
func respellDiscoVMImageKinds(db *gorm.DB) error {
	const old = "discovm/"
	respelled := gorm.Expr("? || SUBSTR(image_kind, ?)", platform.FormatVM+"/", len(old)+1)
	return db.Model(&model.Pool{}).Where("image_kind LIKE ?", old+"%").
		UpdateColumn("image_kind", respelled).Error
}

// backfillPoolImageKinds records OCI for every pool that existed before image
// kinds, which is the kind every one of them runs: there was no other runtime.
//
// It runs only on the start that adds the column, never again. The column's
// default is empty rather than OCI because a pool created since is not known
// to run OCI images until its agent says what it runs — a vm pool runs a
// driver's VM images — and an idempotent rewrite of every empty kind
// would claim OCI for such a pool on every start until its agent reported. A
// start that dies between AutoMigrate and here leaves some old pools empty;
// each is given OCI by its agent's next report, as an agent from before kinds
// declares none (store.recordPoolImageKind).
func backfillPoolImageKinds(db *gorm.DB) error {
	return db.Model(&model.Pool{}).Where("image_kind = ''").
		UpdateColumn("image_kind", platform.OCI).Error
}

// denyOrphanedSandboxRequests closes as denied by system the open secret, host
// trust, API access and adoption requests of sandboxes that are archived, being
// deleted or gone, as archiving or deleting a sandbox now does
// (store.DenySandboxOpenRequestsTx).
// Before that, every such discobox left its asks waiting in the inbox for an
// agent that was gone. Refresh requests are left open: they are about the
// secret, not the sandbox. It is a backfill; after the first run this matches
// nothing.
func denyOrphanedSandboxRequests(db *gorm.DB) error {
	migrator := db.Migrator()
	live := db.Model(&model.Sandbox{}).Select("id").
		Where("desired_state NOT IN ?", []string{model.DesiredStateArchived, model.DesiredStateDeleted})
	if migrator.HasTable(&model.APIAccessRequest{}) {
		if err := db.Model(&model.APIAccessRequest{}).
			Where("status = ? AND requester_sandbox_id NOT IN (?)", model.SecretRequestStatusPending, live).
			Updates(map[string]any{
				"status": model.SecretRequestStatusDenied, "decided_at": time.Now().UTC(), "decided_by": model.SecretBindingActorSystem,
			}).Error; err != nil {
			return err
		}
	}
	if migrator.HasTable(&model.HostTrustRequest{}) {
		if err := db.Model(&model.HostTrustRequest{}).
			Where("status = ? AND sandbox_id NOT IN (?)", model.HostTrustRequestStatusPending, live).
			Updates(map[string]any{"status": model.HostTrustRequestStatusDenied, "updated_at": time.Now().UTC()}).Error; err != nil {
			return err
		}
	}
	if migrator.HasTable(&model.AdoptionRequest{}) {
		if err := db.Model(&model.AdoptionRequest{}).
			Where("status = ? AND (requester_sandbox_id NOT IN (?) OR child_sandbox_id NOT IN (?))", model.SecretRequestStatusPending, live, live).
			Updates(map[string]any{
				"status": model.SecretRequestStatusDenied, "decided_at": time.Now().UTC(), "decided_by": model.SecretBindingActorSystem,
			}).Error; err != nil {
			return err
		}
	}
	if !migrator.HasTable(&model.SecretRequest{}) || !migrator.HasColumn(&model.SecretRequest{}, "decided_at") {
		return nil
	}
	query := db.Model(&model.SecretRequest{}).
		Where("status = ? AND sandbox_id <> '' AND sandbox_id NOT IN (?)",
			model.SecretRequestStatusPending, live)
	// A refresh request still in this table, before retireSecretGrants moves
	// it out, is about its secret, not the sandbox that noticed: it stays open.
	if migrator.HasColumn(&model.SecretRequest{}, "reason") {
		query = query.Where("reason <> ?", retiredRefreshReason)
	}
	// Each part a request has is denied with it. A request not yet split into
	// parts has neither; splitSecretRequestParts gives its part the request's
	// answer.
	return query.Updates(map[string]any{
		"status": model.SecretRequestStatusDenied, "decided_at": time.Now().UTC(), "decided_by": model.SecretBindingActorSystem,
		"use_outcome":      gorm.Expr("CASE WHEN use_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
		"delegate_outcome": gorm.Expr("CASE WHEN delegate_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
	}).Error
}

// backfillSecretValueUpdatedAt gives every secret written before
// value_updated_at existed the time its value was last written, which for
// those rows is the last time the row was written at all (ADR 26-09-25-122 §1).
// A value's lifetime runs from it, and updated_at moves on every rename and
// limit change, so a lifetime read from updated_at would restart on each.
// Idempotent: only rows without one are touched.
//
// It is copied through Go rather than in SQL, and written in UTC: SQLite
// compares times as text, updated_at on older rows carries the server's local
// offset, and value_updated_at is compared against UTC times in SQL
// (MarkSecretValueStale).
func backfillSecretValueUpdatedAt(db *gorm.DB) error {
	var rows []struct {
		ID        string
		UpdatedAt time.Time
	}
	if err := db.Model(&model.Secret{}).
		Select("id", "updated_at").
		Where("value_updated_at IS NULL").
		Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		if err := db.Model(&model.Secret{}).
			Where("id = ?", row.ID).
			UpdateColumn("value_updated_at", row.UpdatedAt.UTC()).Error; err != nil {
			return err
		}
	}
	return nil
}

// prepareSandboxStateSplit makes the sandboxes table safe for AutoMigrate to
// apply the ADR 0034 schema to, and must run before it.
//
// `runtime_state` predates the split as a nullable provider blob and is now a
// NOT NULL string. Applying that constraint is a table rebuild on SQLite, and
// the rebuild fails outright on any row holding NULL — which is every sandbox
// whose provider never recorded state. AutoMigrate cannot fix that itself,
// because the rows it would have to repair are the ones stopping it, so the
// NULLs have to be gone before it runs.
//
// Everything else about the split waits until after AutoMigrate, in
// migrateSandboxStateSplit, where the columns it needs exist.
func prepareSandboxStateSplit(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable("sandboxes") || !migrator.HasColumn(&model.Sandbox{}, "runtime_state") {
		return nil // fresh database: AutoMigrate creates the column correctly
	}
	return db.Exec(`UPDATE sandboxes SET runtime_state = '' WHERE runtime_state IS NULL`).Error
}

// migrateSandboxStateSplit moves a pre-ADR-0034 sandbox row onto the two state
// fields, and moves the provider blob out of the column the runtime axis now
// owns.
//
// Each statement is guarded by exactly what it is looking for, so the sequence
// is idempotent and safe to resume after an interrupted run. Order is
// load-bearing: the blob has to leave `runtime_state` before a power value is
// written into it, or a rerun would find a state string where it expected JSON.
func migrateSandboxStateSplit(db *gorm.DB) error {
	// A legacy provider blob is anything the runtime vocabulary does not
	// contain, empty included. Matching the closed set is what makes the pass
	// idempotent — after it runs, every value in the column is a member — and
	// it is the only test that works on the value as stored: GORM wrote the
	// blob as a []byte, so SQLite holds it with BLOB storage class, and a
	// `LIKE '{%'` sniff silently matches none of them.
	runtimeValues := append([]string{""}, model.SandboxRuntimeStates...)
	statements := []struct {
		sql  string
		args []any
	}{
		{
			sql: `UPDATE sandboxes SET provider_state = runtime_state
			      WHERE (provider_state IS NULL OR provider_state = '') AND runtime_state NOT IN (?)`,
			args: []any{runtimeValues},
		},
		{
			sql:  `UPDATE sandboxes SET runtime_state = '' WHERE runtime_state NOT IN (?)`,
			args: []any{runtimeValues},
		},
		// A power value in `state` predates the split. It moves to the runtime
		// axis and leaves `ready` behind: such a row described a sandbox whose
		// container existed and had been converged, which is what `ready` now
		// says. The old anchor described that power transition, so it moves
		// with it; `state_changed_at` stays put, and nothing derives a deadline
		// from `ready`.
		{
			sql: `UPDATE sandboxes
			      SET runtime_state = state, runtime_state_changed_at = state_changed_at, state = ?
			      WHERE state IN (?)`,
			args: []any{model.SandboxStateReady, model.SandboxRuntimeStates},
		},
	}
	for _, statement := range statements {
		if err := db.Exec(statement.sql, statement.args...).Error; err != nil {
			return err
		}
	}
	return nil
}

const (
	legacyLibkrunProviderType = "local-vm"
	libkrunProviderType       = "libkrun"

	placeholderMacOSProviderType = "macos"
	vzProviderType               = "vz"

	//nolint:gosec // An index name, not a credential.
	sandboxSecretEnvIndex = "idx_sandbox_secret_env"
	//nolint:gosec // An index name, not a credential.
	secretUniquenessIndex = "idx_secret_project_type_host"
)

// renameSecretGrantTTLColumn carries a secret's grant lifetime from
// default_grant_ttl_seconds to max_grant_ttl_seconds, which is the same number
// under a name that says what it does.
//
// It was a default: the lifetime a grant took when its minter named none, and
// nothing stopped that minter from asking for longer, or for a grant that never
// expired. It is now the ceiling as well, so the value a database already
// carries keeps its meaning and gains teeth. Renaming rather than adding is
// what makes that true of existing rows.
func renameSecretGrantTTLColumn(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Secret{}) {
		return nil
	}
	if !migrator.HasColumn(&model.Secret{}, "default_grant_ttl_seconds") {
		return nil
	}
	if migrator.HasColumn(&model.Secret{}, "max_grant_ttl_seconds") {
		// Both columns present: an interrupted run already added the new one,
		// so the old is stale and AutoMigrate owns the rest.
		return nil
	}
	return db.Exec(`ALTER TABLE "secrets" RENAME COLUMN "default_grant_ttl_seconds" TO "max_grant_ttl_seconds"`).Error
}

// widenSecretUniquenessIndex drops the secret uniqueness index when it predates
// the name being part of it, so AutoMigrate recreates it over the columns it
// now covers.
//
// The old domain was (project, type, host, unique_key), which allowed a project
// one secret per type and host. Nothing infers a host any more, so that became
// one unbound token per project — a GitHub token and an OpenAI key could not
// coexist, and the collision surfaced as a constraint violation rather than an
// answer. The index is read rather than guessed at: it is the columns, not a
// version, that say whether this database has the old shape.
func widenSecretUniquenessIndex(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Secret{}) || !migrator.HasIndex(&model.Secret{}, secretUniquenessIndex) {
		return nil
	}
	indexes, err := migrator.GetIndexes(&model.Secret{})
	if err != nil {
		return err
	}
	for _, index := range indexes {
		if index.Name() != secretUniquenessIndex {
			continue
		}
		if slices.Contains(index.Columns(), "name") {
			return nil
		}
		return migrator.DropIndex(&model.Secret{}, secretUniquenessIndex)
	}
	return nil
}

// migrateSecretTypes brings stored secrets onto the two types that exist:
// token and oauth.
//
// "bearer" is renamed — the proxy swaps a value into whatever header the
// sandbox put it in, so naming the type after one HTTP scheme named a
// requirement that was never enforced. "git" and "ssh" are deleted, with the
// grants, requests, and sandbox bindings that stand on them: cleartext leaves
// the control plane only through ResolveSandboxSecret, which emits the token
// alone, so a git or ssh secret never resolved into a sandbox and nothing that
// worked is being taken away.
//
// It runs on every startup, after AutoMigrate and before the API is served,
// for a reason the enum makes sharp: the API validates it on the way out as
// well as in, so a single "git" row left behind would fail to serialize and
// take the whole secret listing with it.
func migrateSecretTypes(db *gorm.DB) error {
	if !db.Migrator().HasTable("secrets") {
		return nil
	}
	if err := db.Exec("UPDATE secrets SET type = 'token' WHERE type = 'bearer'").Error; err != nil {
		return err
	}
	if db.Migrator().HasTable("secret_requests") && db.Migrator().HasColumn("secret_requests", "type") {
		if err := db.Exec("UPDATE secret_requests SET type = 'token' WHERE type = 'bearer'").Error; err != nil {
			return err
		}
		if err := db.Exec("DELETE FROM secret_requests WHERE type IN ('git','ssh')").Error; err != nil {
			return err
		}
	}
	// Everything standing on an unusable secret goes with it, deepest first:
	// a grant or a binding whose secret is gone is a row that can only produce
	// a lookup failure.
	for _, table := range []string{"sandbox_secrets", "secret_bindings", "secret_refresh_requests", "harness_config_secret_bindings", "secret_grants"} {
		if !db.Migrator().HasTable(table) {
			continue
		}
		if err := db.Exec("DELETE FROM " + table + " WHERE secret_id IN (SELECT id FROM secrets WHERE type IN ('git','ssh'))").Error; err != nil {
			return err
		}
	}
	return db.Exec("DELETE FROM secrets WHERE type IN ('git','ssh')").Error
}

// normalizeSecretHosts lowercases the destination hosts already stored on
// secrets.
//
// Matching itself normalizes both sides (hostscope.Covers, in Go), but the
// host is part of the secret uniqueness index, so a row written with any
// other casing escapes that index. New writes are normalized by the secrets
// service; this repairs the rows written before it was. Requests' and grants'
// hosts are normalized as they move into their lists (moveSecretHostsToLists).
//
// It is a permanent, idempotent step rather than a one-shot: the WHERE clause
// matches nothing once the data is clean, and it costs one indexless scan of
// a small table at startup.
func normalizeSecretHosts(db *gorm.DB) error {
	if !db.Migrator().HasTable("secrets") || !db.Migrator().HasColumn("secrets", "host") {
		return nil
	}
	return db.Exec("UPDATE secrets SET host = lower(host) WHERE host <> lower(host)").Error
}

// moveSecretHostsToLists moves the one host a secret request or grant carried
// into the list of hosts that replaced it (ADR 26-10-02-393 §6), then drops
// the retired column.
//
// A row with a host gets that host, normalized, as its only one; a row without
// one — a wildcard grant, a request that named none — keeps an empty list,
// which means the same. Only a row whose list is still unset is written, so a
// step interrupted before the drop and run again changes nothing it already
// moved, and once the column is gone the step does nothing at all.
//
// The list column is added here when the table lacks it. No model declares it
// any more, so AutoMigrate does not add it to a database from before lists, and
// the steps after this one read it.
func moveSecretHostsToLists(db *gorm.DB) error {
	for _, retired := range []struct {
		model any
		table string
	}{
		{&model.SecretRequest{}, "secret_requests"},
		{"secret_grants", "secret_grants"},
	} {
		migrator := db.Migrator()
		if !migrator.HasTable(retired.table) || !migrator.HasColumn(retired.model, "host") {
			continue
		}
		if !migrator.HasColumn(retired.table, "hosts") {
			if err := db.Exec(fmt.Sprintf("ALTER TABLE %q ADD COLUMN hosts text", retired.table)).Error; err != nil {
				return fmt.Errorf("add %s.hosts: %w", retired.table, err)
			}
		}
		var rows []struct {
			ID   string
			Host string
		}
		if err := db.Table(retired.table).Select("id", "host").
			Where("host <> '' AND (hosts IS NULL OR hosts = '' OR hosts = 'null')").
			Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			hosts, err := json.Marshal(hostscope.List(row.Host))
			if err != nil {
				return err
			}
			if err := db.Table(retired.table).Where("id = ?", row.ID).Update("hosts", string(hosts)).Error; err != nil {
				return err
			}
		}
		if err := dropRetiredColumn(db, retired.model, retired.table, "host"); err != nil {
			return err
		}
	}
	return nil
}

// liftConfiguredSecretGrantLimits takes the ceiling off the credentials the
// harness configure flow created, before it was retired (ADR 26-11-02-152).
//
// Those secrets are the harness's own: they are bound at harness scope with no
// expiry, as save-back binds the ones it creates now, and a reset deletes them.
// The grant never lapses, because a harness login that stops working an hour
// after it was saved is no login at all. The limit these rows carry was
// never chosen — it was the column default, back when the number was only a
// default — and under a ceiling it would describe a lifetime the credential's
// own grant does not have and refuse the next grant somebody writes for it.
//
// Only rows still carrying that old default are touched, and only those the
// harness owns (its configured secret IDs). A secret a person created and then bound to a harness
// keeps whatever limit that person set; so does a configured secret whose limit
// somebody has since changed.
func liftConfiguredSecretGrantLimits(db *gorm.DB) error {
	migrator := db.Migrator()
	// It runs before AutoMigrate, on a database that may predate the columns:
	// one without them has no saved login, or none with a limit.
	if !migrator.HasTable(&model.HarnessConfig{}) || !migrator.HasColumn(&model.HarnessConfig{}, "configured_secret_ids") ||
		!migrator.HasColumn(&model.Secret{}, "max_binding_ttl_seconds") {
		return nil
	}
	var configs []model.HarnessConfig
	if err := db.Select("id", "configured_secret_ids").Find(&configs).Error; err != nil {
		return err
	}
	var ids []string
	for _, config := range configs {
		for _, secretID := range config.ConfiguredSecretIDs {
			if secretID = strings.TrimSpace(secretID); secretID != "" {
				ids = append(ids, secretID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return db.Model(&model.Secret{}).
		Where("id IN ? AND max_binding_ttl_seconds = ?", ids, defaultGrantTTLSecondsBeforeItWasACeiling).
		Update("max_binding_ttl_seconds", 0).Error
}

// backfillSavedSecretEnvNames records, on each saved login's secret, the
// variable its harness config binds it as, for the rows saved before
// Secret.SavedEnvName. A later save takes the secret's binding limit by it
// after the binding itself is gone.
//
// A secret bound under more than one variable is not recorded while it is: a
// person added one of them, and nothing says which the save made. It runs on
// every start, for the logins an older server saves during a rolling upgrade,
// so a start after a person removes a binding records the variable left.
func backfillSavedSecretEnvNames(db *gorm.DB) error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.HarnessConfig{}) || !migrator.HasTable(&model.Secret{}) || !migrator.HasTable(&model.SecretBinding{}) {
		return nil
	}
	var configs []model.HarnessConfig
	if err := db.Select("id", "configured_secret_ids").Find(&configs).Error; err != nil {
		return err
	}
	// The variables each saved secret is bound as.
	envs := map[string]map[string]bool{}
	for _, config := range configs {
		if len(config.ConfiguredSecretIDs) == 0 {
			continue
		}
		var bindings []model.SecretBinding
		if err := db.Select("secret_id", "env_name").
			Where("target_kind = ? AND target_id = ? AND use AND secret_id IN ?", model.SecretBindingTargetHarnessConfig, config.ID, config.ConfiguredSecretIDs).
			Find(&bindings).Error; err != nil {
			return err
		}
		for _, binding := range bindings {
			if envs[binding.SecretID] == nil {
				envs[binding.SecretID] = map[string]bool{}
			}
			envs[binding.SecretID][binding.EnvName] = true
		}
	}
	for secretID, names := range envs {
		if len(names) != 1 {
			continue
		}
		for name := range names {
			// UpdateColumn: this records where the value came from and is no
			// write of the secret, so its generation and updated_at stand.
			if err := db.Model(&model.Secret{}).Where("id = ? AND saved_env_name = ?", secretID, "").
				UpdateColumn("saved_env_name", name).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// defaultGrantTTLSecondsBeforeItWasACeiling is the hour every secret carried
// when the column was a default nobody set. It is the evidence that a row's
// limit was never chosen, and it is only ever read as that.
const defaultGrantTTLSecondsBeforeItWasACeiling = 3600

// migrateHarnessFileBindings upgrades durable harness files in place (ADR
// 26-10-30-457 §5), file by file, and never fails the start on one it cannot
// convert (ADR 26-12-08-708): such a file keeps its content verbatim as
// literal text, which is what the model already reads it as, and the
// migration logs it once, with how to rewrite it. A document that is not JSON
// at all, which no release wrote, is left as it is and logged on every start:
// nothing here could write in its place what it held.
func migrateHarnessFileBindings(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for _, column := range []string{"files", "configured_files", "save_back"} {
			var rows []struct {
				ID, ProjectID, Slug string
				Data                string
			}
			if err := tx.Table("harness_configs").Select("id, project_id, slug, " + column + " AS data").Where(column + " IS NOT NULL").Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				next, refused, err := harnesscapture.UpgradeLegacyJSONLeniently([]byte(row.Data))
				if err != nil {
					log.Printf("left the %s of harness config %s (%s) of project %s as it is: it cannot be read to upgrade its harness file templates: %v",
						column, row.ID, row.Slug, row.ProjectID, err)
					continue
				}
				for _, file := range refused {
					log.Printf("kept %q in the %s of harness config %s (%s) of project %s as literal text: it was a harness file template from before settings were literal that cannot be converted (%v), and its boxes get the template's text until it is rewritten as literal settings, naming a credential as {\"$secret\": \"NAME\"}: %s",
						file.Path, column, row.ID, row.Slug, row.ProjectID, file.Err, harnessTemplateRemedy(column, row.Slug, file.Path))
				}
				if string(next) != row.Data {
					if err := tx.Table("harness_configs").Where("id = ?", row.ID).UpdateColumn(column, string(next)).Error; err != nil {
						return err
					}
				}
			}
		}
		var receipts []struct{ ProjectID, SandboxID, HarnessConfigID, CandidateID, Baseline string }
		if err := tx.Table("harness_capture_receipts").Select("project_id,sandbox_id,harness_config_id,candidate_id,baseline").Find(&receipts).Error; err != nil {
			return err
		}
		for _, row := range receipts {
			next, refused, err := harnesscapture.UpgradeLegacyJSONLeniently([]byte(row.Baseline))
			if err != nil {
				log.Printf("left the capture receipt baseline of sandbox %s on harness config %s of project %s as it is: it cannot be read to upgrade its harness file templates: %v",
					row.SandboxID, row.HarnessConfigID, row.ProjectID, err)
				continue
			}
			for _, file := range refused {
				log.Printf("kept %q in the capture receipt baseline of sandbox %s on harness config %s of project %s as literal text: it was a harness file template from before settings were literal that cannot be converted (%v)",
					file.Path, row.SandboxID, row.HarnessConfigID, row.ProjectID, file.Err)
			}
			if string(next) != row.Baseline {
				if err := tx.Table("harness_capture_receipts").Where("project_id = ? AND sandbox_id = ? AND harness_config_id = ? AND candidate_id = ?", row.ProjectID, row.SandboxID, row.HarnessConfigID, row.CandidateID).UpdateColumn("baseline", string(next)).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// harnessTemplateRemedy says where a kept file is rewritten. A file saved from
// discoboxes is edited in place. A bundle's file is fixed in the bundle: an
// edit of it is the person's override, which a config whose files were never
// split from its bundle's refuses until a refresh, and the refresh reads a
// bundle that still declares the template and refuses that.
func harnessTemplateRemedy(column, slug, path string) string {
	if column == "configured_files" {
		// The path is a box's choice, and the line a command a person pastes:
		// quoted for the shell, not as a Go string.
		return fmt.Sprintf("discobox admin harness edit %s '%s'", slug, strings.ReplaceAll(path, "'", `'\''`))
	}
	return fmt.Sprintf("rebuild its bundle with it so, then discobox admin harness refresh %s", slug)
}

// migrateLibkrunProviderType preserves provider and pool identities while
// replacing the pre-release local-vm backend name with its implementation name.
func migrateLibkrunProviderType(db *gorm.DB) error {
	return db.Model(&model.SandboxProviderInstance{}).
		Where("type = ?", legacyLibkrunProviderType).
		Updates(map[string]any{"type": libkrunProviderType, "revision": gorm.Expr("revision + 1")}).Error
}

// migrateMacOSProviderType replaces the placeholder installed on macOS before a
// backend existed there.
//
// "macos" was never a registered provider type: the seed created it disabled so
// that a Mac had a default provider row and a Default pool to bind to, and both
// were inert. Rewriting the type in place — rather than seeding a new instance —
// keeps that Default pool, and any pool a user pointed at it, working against
// the backend that now exists. The instance is enabled for the same reason: it
// was only ever disabled because it could not run anything.
func migrateMacOSProviderType(db *gorm.DB) error {
	return db.Model(&model.SandboxProviderInstance{}).
		Where("type = ?", placeholderMacOSProviderType).
		Updates(map[string]any{"type": vzProviderType, "disabled": false, "revision": gorm.Expr("revision + 1")}).Error
}

// dropPoolBootstrapTokens removes the retired pool bootstrap token table: a
// pool is enrolled by its maker, which records the key its box made, and no
// token registers it (ADR 26-10-24-953 §4). A token left in it was single-use
// and short-lived, and nothing reads it again.
func dropPoolBootstrapTokens(db *gorm.DB) error {
	if !db.Migrator().HasTable("pool_bootstrap_tokens") {
		return nil
	}
	return db.Migrator().DropTable("pool_bootstrap_tokens")
}

// dropJobQueueArtifacts removes the retired job-queue schema: the job and
// leader tables, and the last_job_id lifecycle columns. Reconciliation now
// rides the reconcile engine's dirty set.
func dropJobQueueArtifacts(db *gorm.DB) error {
	drop := func(tx *gorm.DB) error {
		for _, table := range []string{"jobqueue_jobs", "jobqueue_leaders"} {
			if tx.Migrator().HasTable(table) {
				if err := tx.Migrator().DropTable(table); err != nil {
					return err
				}
			}
		}
		for _, m := range []any{&model.Sandbox{}} {
			if tx.Migrator().HasColumn(m, "last_job_id") {
				if err := tx.Migrator().DropColumn(m, "last_job_id"); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if db.Name() != "sqlite" {
		return drop(db)
	}
	// SQLite drops columns by rebuilding the table (create new, copy, DROP TABLE,
	// rename). With foreign_keys ON, dropping `workers` fails because sandboxes
	// and bootstrap tokens reference it. Follow SQLite's documented ALTER TABLE
	// procedure: disable the pragma around the rebuild. Pragmas are
	// per-connection, so pin one connection for the whole operation.
	return db.Connection(func(tx *gorm.DB) error {
		if err := tx.Exec("PRAGMA foreign_keys = OFF").Error; err != nil {
			return err
		}
		defer tx.Exec("PRAGMA foreign_keys = ON")
		return drop(tx)
	})
}

// dropLegacyProjectSlug removes the retired projects.slug column (ADR 0023 §5).
// AutoMigrate adds columns but never drops them, so a database created before
// the column was retired keeps it — declared NOT NULL with no default, which
// fails every project write the moment the model stops populating it.
//
// The rebuild is the same SQLite dance dropJobQueueArtifacts documents: the
// projects table is referenced by most of the schema, so the foreign-key pragma
// comes off around it.
func dropLegacyProjectSlug(db *gorm.DB) error {
	return dropRetiredColumn(db, &model.Project{}, "projects", "slug")
}

// dropSandboxResourceRequestColumns removes the retired per-sandbox
// cpu_vcpus/memory_bytes/storage_bytes request columns (docs/adr/0029):
// sandboxes no longer reserve a slice of their pool's CPU, memory, or storage,
// so nothing writes these columns anymore. The same-named columns on pools are
// the pool's own size and are untouched.
func dropSandboxResourceRequestColumns(db *gorm.DB) error {
	for _, column := range []string{"cpu_vcpus", "memory_bytes", "storage_bytes"} {
		if err := dropRetiredColumn(db, &model.Sandbox{}, "sandboxes", column); err != nil {
			return err
		}
	}
	return nil
}

// dropProjectEvents removes the retired project_events table (ADR 0081).
//
// AutoMigrate never drops a table, so a database created before the model was
// retired keeps the rows and their six indexes, and goes on paying for neither.
// The history is discarded rather than migrated anywhere: nothing has read it
// since ADR 0061 removed the stream, and no reader was ever built for it.
//
// A plain drop needs no foreign-key dance. project_events references projects,
// but nothing references project_events, so there is no row elsewhere whose
// constraint the drop could break.
func dropProjectEvents(db *gorm.DB) error {
	if !db.Migrator().HasTable("project_events") {
		return nil
	}
	return db.Migrator().DropTable("project_events")
}

// dropSandboxAccessIssuerKeys removes the retired sandbox_access_issuer_keys
// table: a per-(project, user) Ed25519 key whose public half was handed to
// each sandbox as DISCOBOX_TRUST_KEY, for access tokens nothing ever verified.
// Each row holds a private key sealed with its project's data key, and
// nothing signs with them any more, so the rows go with the table.
//
// A plain drop, as for project_events: the table references projects, and
// nothing references it.
func dropSandboxAccessIssuerKeys(db *gorm.DB) error {
	if !db.Migrator().HasTable("sandbox_access_issuer_keys") {
		return nil
	}
	return db.Migrator().DropTable("sandbox_access_issuer_keys")
}

// dropExchangeRecipeColumn removes secrets.exchange_recipe, the recipe an
// exchange secret was traded by: the server makes no exchange any more (ADR
// 26-11-12-957 §1). The rows that carried one keep type 'exchange' until the
// secrets service converts them at startup (secrets.Service.
// RetireExchangeSecrets): their value is sealed, and this runs before there is
// a keyring to open it with. The conversion reads only the type and the
// value, never the recipe, so the column goes first.
func dropExchangeRecipeColumn(db *gorm.DB) error {
	return dropRetiredColumn(db, &model.Secret{}, "secrets", "exchange_recipe")
}

// dropRetiredColumn removes a column that is no longer part of a model.
//
// It issues the DDL directly rather than through Migrator().DropColumn. On
// SQLite that helper rebuilds the table by rewriting its stored CREATE TABLE
// text, and it only matches the column when the DDL quotes the identifier the
// way GORM writes it. A column added by anything else is left in place and the
// call still reports success. `ALTER TABLE ... DROP COLUMN` has no such
// dependency and is supported by both SQLite (3.35+) and PostgreSQL.
//
// The foreign-key pragma comes off around the statement for the same reason
// dropJobQueueArtifacts documents: SQLite implements the drop by rebuilding the
// table, which trips references from other tables. Pragmas are per-connection,
// so the rebuild is pinned to one connection.
func dropRetiredColumn(db *gorm.DB, model any, table, column string) error {
	drop := func(tx *gorm.DB) error {
		if !tx.Migrator().HasColumn(model, column) {
			return nil
		}
		if tx.Name() == "sqlite" {
			// SQLite's ALTER TABLE DROP COLUMN refuses a column that is still
			// covered by an index: a database created before the column was
			// retired can carry one (e.g. a uniqueIndex struct tag from when
			// the field still existed), and AutoMigrate never drops indexes
			// any more than it drops columns. Postgres has no such
			// restriction — dropping a column there drops its indexes too.
			if err := dropIndexesCoveringColumn(tx, table, column); err != nil {
				return err
			}
		}
		return tx.Exec(fmt.Sprintf("ALTER TABLE %q DROP COLUMN %q", table, column)).Error
	}
	if db.Name() != "sqlite" {
		return drop(db)
	}
	return db.Connection(func(tx *gorm.DB) error {
		if err := tx.Exec("PRAGMA foreign_keys = OFF").Error; err != nil {
			return err
		}
		defer tx.Exec("PRAGMA foreign_keys = ON")
		return drop(tx)
	})
}

// dropIndexesCoveringColumn drops every SQLite index that references column,
// so a subsequent ALTER TABLE DROP COLUMN is not refused. Indexes whose name
// starts with sqlite_ back an inline PRIMARY KEY/UNIQUE constraint rather than
// a real CREATE INDEX statement; SQLite does not allow dropping those
// directly, and a retired application column is never part of one.
func dropIndexesCoveringColumn(tx *gorm.DB, table, column string) error {
	var indexes []struct {
		Name string `gorm:"column:name"`
	}
	if err := tx.Raw(fmt.Sprintf("PRAGMA index_list(%q)", table)).Scan(&indexes).Error; err != nil {
		return err
	}
	for _, index := range indexes {
		if strings.HasPrefix(index.Name, "sqlite_") {
			continue
		}
		var columns []struct {
			Name string `gorm:"column:name"`
		}
		if err := tx.Raw(fmt.Sprintf("PRAGMA index_info(%q)", index.Name)).Scan(&columns).Error; err != nil {
			return err
		}
		for _, c := range columns {
			if c.Name != column {
				continue
			}
			if err := tx.Exec(fmt.Sprintf("DROP INDEX %q", index.Name)).Error; err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// Close closes the underlying database pools.
func (db *DB) Close() error {
	if db == nil || db.pools == nil {
		return nil
	}
	if db.stopUpkeep != nil {
		db.stopUpkeep()
		db.upkeep.Wait()
	}
	return db.pools.Close()
}

// deduplicateSandboxNames renames sandboxes that share a name within a project
// so the idx_sandbox_project_name unique index can be created. Names became
// unique only once they were promoted to an addressable handle (an ssh_config
// Host alias, per cli/DESIGN.md), and nothing stopped duplicates before that.
//
// Renaming rather than refusing to start is the deliberate choice: a sandbox is
// live state a user may have work inside, so a duplicate name must not be able
// to strand a server on startup. The oldest holder keeps the name — it is the
// one whose name the user has been using — and every later one is suffixed with
// its own sandbox ID, which is unique by construction. In the vanishingly
// unlikely case that suffixed name is itself taken, a counter is appended, so
// this always terminates with a set of unique names.
func deduplicateSandboxNames(db *gorm.DB) error {
	if !db.Migrator().HasTable(&model.Sandbox{}) {
		return nil
	}
	type sandboxName struct {
		ID        string
		ProjectID string
		Name      string
	}
	var sandboxes []sandboxName
	if err := db.Model(&model.Sandbox{}).
		Select("id", "project_id", "name").
		Order("project_id, created_at, id").
		Find(&sandboxes).Error; err != nil {
		return fmt.Errorf("read sandbox names: %w", err)
	}

	taken := map[string]bool{}
	for _, sandbox := range sandboxes {
		taken[sandbox.ProjectID+"\x00"+sandbox.Name] = true
	}
	seen := map[string]bool{}
	for _, sandbox := range sandboxes {
		key := sandbox.ProjectID + "\x00" + sandbox.Name
		if !seen[key] {
			seen[key] = true
			continue
		}
		renamed := sandbox.Name + "-" + sandbox.ID
		for counter := 2; taken[sandbox.ProjectID+"\x00"+renamed]; counter++ {
			renamed = fmt.Sprintf("%s-%s-%d", sandbox.Name, sandbox.ID, counter)
		}
		taken[sandbox.ProjectID+"\x00"+renamed] = true
		seen[sandbox.ProjectID+"\x00"+renamed] = true
		if err := db.Model(&model.Sandbox{}).
			Where("id = ?", sandbox.ID).
			Update("name", renamed).Error; err != nil {
			return fmt.Errorf("rename duplicate sandbox %s: %w", sandbox.ID, err)
		}
		log.Printf("renamed sandbox %s from %q to %q: sandbox names are now unique within a project", sandbox.ID, sandbox.Name, renamed)
	}
	return nil
}

// rekeySandboxOrigins files every sandbox under the origin key ADR 0111
// derives: its origin host and its primary source's root, or the host alone
// when it has no source. A local-sourced sandbox's key does not change; a
// remote-sourced one moves from the directory it was created in to its URL,
// and a sourceless one to its host.
//
// It reads only the host and the source, so a row's stored origin keeps the
// project path it was created with: the model no longer declares the field,
// and decoding ignores it. The key is written with UpdateColumn, which leaves
// updated_at alone — listings order by it, and a migration is not an update
// anybody made. It runs on every start and writes only the rows whose key
// differs.
func rekeySandboxOrigins(db *gorm.DB) error {
	var rows []model.Sandbox
	if err := db.Select("id", "origin", "source", "origin_key").
		Where("origin IS NOT NULL").
		Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		key := model.SandboxOriginKey(row.Origin, row.Source)
		if key == "" || (row.OriginKey != nil && *row.OriginKey == key) {
			continue
		}
		if err := db.Model(&model.Sandbox{}).Where("id = ?", row.ID).UpdateColumn("origin_key", key).Error; err != nil {
			return err
		}
	}
	return nil
}

// renameSandboxEgressReconcile moves the pending pushes of a sandbox's egress
// policy to the reconcile that now pushes its whole proxy policy, egress and
// gateways together (ADR 26-10-16-470 §5). A mark carries no intent of its
// own, only that the push is owed, so a sandbox marked under both names keeps
// the new mark and drops the old one.
func renameSandboxEgressReconcile(db *gorm.DB) error {
	if !db.Migrator().HasTable("reconcile_dirty") {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE reconcile_dirty SET resource_type = ?
			WHERE resource_type = ? AND resource_id NOT IN (
				SELECT resource_id FROM reconcile_dirty WHERE resource_type = ?)`,
			"sandboxProxyPolicy", "sandboxEgress", "sandboxProxyPolicy").Error; err != nil {
			return err
		}
		return tx.Exec("DELETE FROM reconcile_dirty WHERE resource_type = ?", "sandboxEgress").Error
	})
}

// dropPoolImageStaging retires the prepull condition and its queued work while
// preserving pool identities, desired state, and all runtime data.
func dropPoolImageStaging(db *gorm.DB) error {
	for _, column := range []string{"images_staged", "image_stage", "image_staged_at"} {
		if err := dropRetiredColumn(db, &model.Pool{}, "pools", column); err != nil {
			return err
		}
	}
	if db.Migrator().HasTable("reconcile_dirty") {
		return db.Exec("DELETE FROM reconcile_dirty WHERE resource_type = ?", "poolImages").Error
	}
	return nil
}
