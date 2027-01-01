package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/poolauth"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func (s *Store) ListPools(ctx context.Context, projectID string) ([]model.Pool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var pools []model.Pool
	err = read.
		Where("project_id = ?", projectID).
		Order("created_at ASC").
		Find(&pools).Error
	return pools, err
}

// ListPoolsForProviderInstance returns the pools bound to one provider
// instance, for provider-instance delete protection and status rollups.
func (s *Store) ListPoolsForProviderInstance(ctx context.Context, projectID, providerID string) ([]model.Pool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var pools []model.Pool
	err = read.
		Where("project_id = ? AND provider_instance_id = ?", projectID, providerID).
		Order("created_at ASC").
		Find(&pools).Error
	return pools, err
}

// CreatePool holds the project while it adds the pool, so none appears under a
// transaction that holds it to decide from a provider's pools (LockProject).
func (s *Store) CreatePool(ctx context.Context, pool *model.Pool) error {
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		if err := lockProject(tx, pool.ProjectID); err != nil {
			return err
		}
		if err := tx.Create(pool).Error; err != nil {
			if gormdb.IsUniqueViolation(err, "idx_pool_project_name", "pools", "project_id", "name") {
				return ErrPoolNameTaken
			}
			return err
		}
		return nil
	})
}

// ErrPoolNameTaken is CreatePool's and UpdatePool's refusal of a name another
// pool in the project holds, by idx_pool_project_name. The index is the
// authority on a pool name's uniqueness, two concurrent creates included, so
// the service checks no name first.
var ErrPoolNameTaken = errors.New("a pool in this project already holds that name")

// GetPool reads a pool, and locks it when it is read in a transaction, which
// may write it.
func (s *Store) GetPool(ctx context.Context, projectID, poolID string) (*model.Pool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	if s.txWrite != nil {
		if err := holdProject(read, projectID); err != nil {
			return nil, err
		}
		read = read.Clauses(locking(s.parentStrength()))
	}
	return firstByID[model.Pool](read.Where("project_id = ?", projectID), "id", poolID)
}

func (s *Store) GetPoolByName(ctx context.Context, projectID, name string) (*model.Pool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var pool model.Pool
	if err := read.Where("project_id = ? AND name = ?", projectID, name).First(&pool).Error; err != nil {
		return nil, mapNotFound(err)
	}
	return &pool, nil
}

func (s *Store) UpdatePool(ctx context.Context, pool *model.Pool) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		// Locked before its sandboxes, and they before it is written: a
		// sandbox joins a pool by a lock that waits for this one.
		lock := locking(txStore.parentStrength())
		if held(tx, "pools", pool.ID, lockorder.NoKeyUpdate) {
			lock = locking(lockorder.NoKeyUpdate)
		}
		if err := holdProject(tx, pool.ProjectID); err != nil {
			return err
		}
		var previous model.Pool
		err := tx.Select("id", "name").Clauses(lock).Where("id = ?", pool.ID).Take(&previous).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && previous.Name != pool.Name {
			if err := txStore.sandboxReferenceRenamed(tx, pool.ProjectID, "pool_id", pool.ID); err != nil {
				return err
			}
		}
		result := tx.Model(pool).Select("proxy_intent", "proxy_bootstrap", "person_set_proxy", "name", "cpu_vcpus", "memory_bytes", "storage_bytes", "pool_machine_cpu_vcpus", "pool_machine_memory_bytes", "disable_agent_endpoint_tls", "profiling", "egress", "updated_at").Updates(pool)
		if result.Error != nil {
			if gormdb.IsUniqueViolation(result.Error, "idx_pool_project_name", "pools", "project_id", "name") {
				return ErrPoolNameTaken
			}
			return result.Error
		}
		return nil
	})
}

func (s *Store) DeletePool(ctx context.Context, projectID, poolID string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	pool, err := firstByID[model.Pool](write.Where("project_id = ?", projectID), "id", poolID)
	if err != nil {
		return err
	}
	return write.Delete(pool).Error
}

func (s *Store) CountSandboxesForPool(ctx context.Context, projectID, poolID string) (int64, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return 0, err
	}
	var count int64
	err = read.Model(&model.Sandbox{}).
		Where("project_id = ? AND pool_id = ?", projectID, poolID).
		Count(&count).Error
	return count, err
}

// ListSandboxIDsForPool returns the ID of every sandbox row on the pool. A row
// is kept until the pool agent confirms its tree is gone (ADR 0022 §3), so this
// is every sandbox whose tree the pool may still hold by intent.
func (s *Store) ListSandboxIDsForPool(ctx context.Context, projectID, poolID string) ([]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = read.Model(&model.Sandbox{}).
		Where("project_id = ? AND pool_id = ?", projectID, poolID).
		Pluck("id", &ids).Error
	return ids, err
}

// ListSandboxIDsUpOnPool returns the ID of every sandbox on the pool whose
// recorded runtime state is up: starting, running, stopping or suspended.
// They are the sandboxes a restart of the pool's host stops (ADR 26-12-02-200
// §3), read from the rows before the new host's agent reports on them. A
// suspended sandbox is counted: it loses its processes too.
//
// It reads the write handle, never a read replica: what it returns decides
// which sandboxes RecordPoolRestart writes, and a replica that lags would
// miss the sandbox whose start had just been reported. It cannot be read in
// that write's transaction, since the repair runs between the two.
func (s *Store) ListSandboxIDsUpOnPool(ctx context.Context, projectID, poolID string) ([]string, error) {
	read, err := s.getWrite(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = read.Model(&model.Sandbox{}).
		Where("project_id = ? AND pool_id = ? AND runtime_state IN ?", projectID, poolID, []string{
			model.SandboxRuntimeStateStarting, model.SandboxRuntimeStateRunning,
			model.SandboxRuntimeStateStopping, model.SandboxRuntimeStateSuspended,
		}).
		Order("id").
		Pluck("id", &ids).Error
	return ids, err
}

// RecordPoolRestart records a restart of the pool's host that stopped its
// boxes (ADR 26-12-02-200 §§2–3): the pool's LastRestart, and on each sandbox
// it names that is still on the pool, its PoolRestart, box. Each replaces the
// record it had. No generation guards it: it is
// history of the host, not intent. The sandboxes are written in ID order, the
// order a state report locks a pool's sandboxes in, and each is noted for its
// event, since the record is part of what its events report.
func (s *Store) RecordPoolRestart(ctx context.Context, poolID string, restart model.PoolRestart, box model.SandboxPoolRestart) error {
	// Encoded here: a map update does not run the column's serializer.
	encoded, err := json.Marshal(box)
	if err != nil {
		return err
	}
	ids := slices.Sorted(slices.Values(restart.SandboxIDs))
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		// The pool row first: a rename (UpdatePool) locks it before its
		// boxes, so taking a box first could deadlock with one.
		if err := tx.Model(&model.Pool{}).
			Where("id = ?", poolID).
			Select("last_restart").
			Updates(&model.Pool{LastRestart: &restart}).Error; err != nil {
			return err
		}
		// All of them before the first is written.
		if err := lockIDs(tx, &model.Sandbox{}, lockorder.NoKeyUpdate, ids...); err != nil {
			return err
		}
		for _, sandboxID := range ids {
			result := tx.Model(&model.Sandbox{}).
				Where("id = ? AND pool_id = ?", sandboxID, poolID).
				UpdateColumns(map[string]any{sandboxPoolRestartColumn: string(encoded)})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected > 0 {
				txStore.sandboxChanged(sandboxID)
			}
		}
		return nil
	})
}

type PoolGetOption func(*poolGetOptions)

type poolGetOptions struct {
	generation *int64
}

// WithPoolGeneration guards a read or write against a specific pool
// generation, surfacing ErrGenerationConflict when newer intent landed.
func WithPoolGeneration(generation int64) PoolGetOption {
	return func(opts *poolGetOptions) {
		opts.generation = &generation
	}
}

// GetPoolByID loads a pool by ID alone, for trusted control-plane paths that
// hold a pool ID without project scope (agent auth, reconcile dirty ids).
func (s *Store) GetPoolByID(ctx context.Context, poolID string, options ...PoolGetOption) (*model.Pool, error) {
	var opts poolGetOptions
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	pool, err := firstByID[model.Pool](read, "id", poolID)
	if err != nil {
		return nil, err
	}
	if opts.generation != nil && pool.Generation != *opts.generation {
		return nil, ErrGenerationConflict
	}
	return pool, nil
}

// poolLifecycleColumns are what a reconcile and new intent write on a pool,
// guarded by its generation.
var poolLifecycleColumns = []string{"desired_state", "state", "state_changed_at", "generation",
	"outbound_probes", "outbound_restart_required", "outbound_applied_revision", "observed_generation", "error_message", "reconciled_at", "revoked_at", "updated_at"}

// UpdatePoolWithGeneration persists lifecycle and runtime fields only when the
// generation matches. Agent observations and other telemetry have separate
// writers and must survive a reconcile holding an older snapshot. It is the
// reconciler's: the runtime state, host credential and pool machine size it
// writes are its own pass's, which RecordPoolHost may have saved already, and
// the apply failure is its alone (ADR 26-12-08-241 §1), which new intent
// leaves as it is.
func (s *Store) UpdatePoolWithGeneration(ctx context.Context, pool *model.Pool, generation int64) error {
	return s.updatePoolColumns(ctx, pool, generation, append(slices.Clone(poolLifecycleColumns), "runtime_state", "host_credential", "pool_machine_size", "apply_failure"))
}

// UpdatePoolIntentWithGeneration persists new intent (a generation bump, its
// desired state) when the generation matches, and never the runtime state,
// host credential or pool machine size: those a pass running on the previous generation may save
// at any moment (RecordPoolHost), with no generation to guard them, and a
// copy read before it would put the old record back.
func (s *Store) UpdatePoolIntentWithGeneration(ctx context.Context, pool *model.Pool, generation int64) error {
	return s.updatePoolColumns(ctx, pool, generation, poolLifecycleColumns)
}

func (s *Store) updatePoolColumns(ctx context.Context, pool *model.Pool, generation int64, columns []string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.Model(&model.Pool{}).
		Where("id = ? AND generation = ?", pool.ID, generation).
		Select(columns).
		Updates(pool)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrGenerationConflict
	}
	return nil
}

// ListPoolsNeedingReconcile returns ids of pools whose generations disagree. It
// is the reconcile engine's lost-mark backstop, and it is deliberately the same
// query as ListSandboxRefsNeedingReconcile: under ADR 0017 §1 both scanners are
// one generation comparison, with no per-resource knowledge.
func (s *Store) ListPoolsNeedingReconcile(ctx context.Context) ([]model.Pool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var pools []model.Pool
	err = read.Model(&model.Pool{}).
		Select("id", "project_id").
		Where("generation > observed_generation").
		Find(&pools).Error
	return pools, err
}

// RecordPoolHost writes what a pool's provider records of its host, its
// runtime state, the credential the host holds and the size its machine was
// made at, and nothing else, while
// the reconcile that placed them still runs (sandbox.PoolManager's). No
// generation guards it: it describes the host, not the intent. A row that is
// gone is left gone.
func (s *Store) RecordPoolHost(ctx context.Context, poolID string, runtimeState model.RawJSON, credential *model.PoolHostCredential, machineSize *model.PoolMachineSize) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Model(&model.Pool{}).
		Where("id = ?", poolID).
		Select("runtime_state", "host_credential", "pool_machine_size").
		Updates(&model.Pool{RuntimeState: runtimeState, HostCredential: credential, PoolMachineSize: machineSize}).Error
}

// EnrollPool records publicKey as the pool's identity key, which its box
// made and its maker read from it (ADR 26-10-24-953 §4): every assertion the
// pool signs is verified against it from then on. Enrolling is identity and
// nothing else: it writes no State, health flag or RegisteredAt, which the
// agent's first heartbeat stamps, since a key recorded is no agent heard
// from. A pool enrolled again with the same key changes nothing.
func (s *Store) EnrollPool(ctx context.Context, poolID, publicKey string) (*model.Pool, error) {
	var pool model.Pool
	err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		if err := tx.Clauses(locking(lockorder.NoKeyUpdate)).First(&pool, "id = ?", poolID).Error; err != nil {
			return mapNotFound(err)
		}
		pool.PublicKey = publicKey
		pool.KeyType = poolauth.KeyType
		return tx.Save(&pool).Error
	})
	if err != nil {
		return nil, err
	}
	return &pool, nil
}

// UpdatePoolStatus records an agent heartbeat: the platform the pool hosts, the
// kind of image it runs, scheduling flags, reported capacity, and conditions.
//
// It deliberately does not touch State or ErrorMessage. Health and State have
// different owners: the agent knows whether it can take work right now, while
// State and ErrorMessage are the reconciler's verdict on whether the pool's
// runtime converged. A heartbeat that also wrote State let a healthy agent
// repaint `active` over a recorded `offline` every few seconds, so a pool whose
// reconcile was failing read as active with an error message attached. A pool
// that recovers is returned to `active` by the reconcile that proves it, not by
// the heartbeat — the service layer marks an offline pool dirty when its agent
// reports back in, which is what makes that reconcile prompt.
//
// takes is what the agent declared it takes of what an older agent would
// refuse; sentinelsChanged reports that how it takes its sandboxes' sentinels
// differs from what was recorded, which the caller, holding the transaction,
// acts on: the agent's sandboxes are sent their sentinels again in the shape
// it takes.
func (s *Store) UpdatePoolStatus(ctx context.Context, poolID string, hosts platform.Platform, runs platform.ImageKind, takes AgentDeclarations, ready, schedulable bool, healthConditions []poolhealth.Condition, degraded bool, availableCPUVCPUs float64, availableMemoryBytes, availableStorageBytes int64, conditions []byte) (pool *model.Pool, sentinelsChanged bool, err error) {
	if availableCPUVCPUs < 0 {
		availableCPUVCPUs = 0
	}
	if availableMemoryBytes < 0 {
		availableMemoryBytes = 0
	}
	if availableStorageBytes < 0 {
		availableStorageBytes = 0
	}
	now := time.Now().UTC()
	var stored model.Pool
	err = s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		if err := tx.Clauses(locking(lockorder.NoKeyUpdate)).First(&stored, "id = ?", poolID).Error; err != nil {
			return mapNotFound(err)
		}
		declaresNamed := recordPoolPlatform(&stored, hosts)
		recordPoolImageKind(&stored, runs)
		// Declared on every report, so an agent rolled back to one from
		// before grants is sent route lists again from its next report, and
		// one upgraded in place is sent its grants from its first.
		sentinelsChanged = takes.sentinelShapeChanged(&stored)
		stored.SentinelGrants = takes.Grants
		stored.SentinelGenerations = takes.Generations
		stored.SentinelBodyPlaces = takes.BodyPlaces
		stored.SentinelWebSocket = takes.WebSocket
		stored.SentinelGit = takes.Git
		stored.SentinelFormPlaces = takes.FormPlaces
		stored.SentinelGrantMarks = takes.GrantMarks
		stored.SentinelStrictMethods = takes.StrictMethods
		stored.SourceDefaultBranch = takes.SourceDefaultBranch
		stored.SourceSSH = takes.SourceSSH
		stored.SentinelSSH = takes.SSH
		stored.PoolSyncListAge = takes.PoolSyncListAge
		stored.SecretMetadata = takes.SecretMetadata
		stored.SignIns = takes.SignIns
		stored.WakeStarts = takes.WakeStarts
		stored.UsageRoutes = takes.UsageRoutes
		stored.DestinationRules = takes.DestinationRules
		stored.Ready = ready
		// A pool whose agent does not declare the OS the pool names takes no
		// sandbox until it does (ADR 26-11-11-963 §1).
		stored.Schedulable = schedulable && declaresNamed
		stored.HealthConditions = healthConditions
		stored.Degraded = degraded
		stored.AvailableCPUVCPUs = availableCPUVCPUs
		stored.AvailableMemoryBytes = availableMemoryBytes
		stored.AvailableStorageBytes = availableStorageBytes
		stored.Conditions = conditions
		stored.LastSeenAt = &now
		stored.StatusReportedAt = &now
		// The first heartbeat is the agent first heard from: its key was
		// enrolled before it started (EnrollPool), and this is what says it
		// runs on it.
		if stored.RegisteredAt == nil {
			stored.RegisteredAt = &now
		}
		return tx.Save(&stored).Error
	})
	if err != nil {
		return nil, false, err
	}
	return &stored, sentinelsChanged, nil
}

// AgentDeclarations is what a pool's agent declares, on every status report,
// that it takes of what an older agent's decoder would refuse. An agent from
// before a field declares it false, and is sent nothing it names.
type AgentDeclarations struct {
	// Grants, Generations, BodyPlaces, WebSocket, Git, FormPlaces and GrantMarks
	// are how it takes its sandboxes' sentinels (sentinelShapeChanged).
	//
	// Grants: it holds a sentinel to grants (ADR 26-11-03-329 §3).
	Grants bool
	// Generations: it takes each sentinel's value generation (#1022).
	Generations bool
	// BodyPlaces: it takes a route's body block, and its proxy swaps a
	// sentinel at the places it names (#1012).
	BodyPlaces bool
	// WebSocket: it takes a route's WebSocket block, and its proxy swaps a
	// sentinel at the message places it names (ADR 26-11-06-442).
	WebSocket bool
	// Git: it takes a route's Git block, and its proxy matches it against
	// Git's smart-HTTP requests (ADR 26-12-21-520 §1).
	Git bool
	// FormPlaces: it takes a body block's form places, and its proxy swaps
	// a sentinel at the form fields they name (#1577).
	FormPlaces bool
	// GrantMarks: it takes each grant's binding and revision, and reports a
	// grant delivered only once its proxy holds it (ADR 26-12-04-514 §2).
	GrantMarks    bool
	StrictMethods bool
	// SourceDefaultBranch: it takes a git source's defaultBranch (#245). It
	// is read when a sandbox is created, so a change of it resends nothing.
	SourceDefaultBranch bool
	// SourceSSH: it takes a git source's ssh block (ADR 26-12-12-398 §3). It
	// is read when a sandbox is created, so a change of it resends nothing.
	SourceSSH bool
	// SSH: it takes a sandbox's SSH identities and a route's ssh block (ADR
	// 26-12-12-398 §§4-5). They ride with the sentinels, so a change of it
	// sends them again.
	SSH bool
	// PoolSyncListAge: it takes a pool-sync's knownPoolsAgeMs (#1643). It is
	// read on each pool-sync, so a change of it resends nothing.
	PoolSyncListAge bool
	// SecretMetadata: it takes each secret-bound variable's recorded scopes
	// and plan (ADR 26-12-03-730). They ride with the sentinels, so a change
	// of it sends them again.
	SecretMetadata bool
	// SignIns: it takes what that metadata says of a sign-in (ADR
	// 26-12-15-359 §5). It rides with the sentinels too.
	SignIns bool
	// WakeStarts: it takes a scheduled wake's start with the wake's time
	// (ADR 26-12-05-903 §1). It is read when a wake is sent, so a change of
	// it resends nothing.
	WakeStarts bool
	// UsageRoutes: it takes a sandbox's usage routes (ADR 26-12-01-953 §3).
	// A change of it has the pool's proxy policy sent again, by its caller.
	UsageRoutes bool
	// DestinationRules: it takes a limit on destinations (ADR 26-12-14-049
	// §6). A change of it has the pool's proxy policy sent again, as
	// UsageRoutes does.
	DestinationRules bool
}

// sentinelShapeChanged reports whether the agent now takes its sandboxes'
// sentinels in another shape than stored records, which has them sent again.
// It names the declarations that ride with the sentinels alone: another
// declaration changing resends nothing.
func (d AgentDeclarations) sentinelShapeChanged(stored *model.Pool) bool {
	return stored.SentinelGrants != d.Grants || stored.SentinelGenerations != d.Generations ||
		stored.SentinelBodyPlaces != d.BodyPlaces || stored.SentinelWebSocket != d.WebSocket ||
		stored.SentinelGit != d.Git ||
		stored.SentinelFormPlaces != d.FormPlaces || stored.SentinelGrantMarks != d.GrantMarks ||
		stored.SentinelStrictMethods != d.StrictMethods ||
		stored.SecretMetadata != d.SecretMetadata || stored.SignIns != d.SignIns ||
		stored.SentinelSSH != d.SSH
}

// RecordPoolProvisionProgress stores what a provider driver is doing to bring a
// pool host up.
//
// A narrow two-column update rather than a Save of the row: this is written as
// often as twice a second while an image pulls, against a row the reconcile
// driving that work is holding, and every other column on it belongs to
// somebody else.
//
// Its readers poll: the client for its status line, and an attach waiting on a
// sandbox hosted here, which reads the advancing timestamp as proof that a slow
// host is still coming up rather than stalled (ADR 0081).
func (s *Store) RecordPoolProvisionProgress(ctx context.Context, poolID string, progress model.RawJSON, observedAt time.Time) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.WithContext(ctx).Model(&model.Pool{}).
		Where("id = ?", poolID).
		Updates(map[string]any{
			"provision_progress":    progress,
			"provision_progress_at": observedAt.UTC(),
		}).Error
}

// RecordPoolResources stores what a pool reported it is consuming (ADR 0071, resource accounting).
//
// A narrow two-column update rather than a Save, for the same reason as the
// progress writers above: this is telemetry arriving on its own schedule
// against a row the pool's reconcile also writes, and every other column on it
// belongs to somebody else.
func (s *Store) RecordPoolResources(ctx context.Context, poolID string, resources model.RawJSON, reportedAt time.Time) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.WithContext(ctx).Model(&model.Pool{}).
		Where("id = ?", poolID).
		Updates(map[string]any{
			"resources":             resources,
			"resources_reported_at": reportedAt.UTC(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// recordPoolPlatform records the platform a pool's agent declared, inside the
// registration or heartbeat that carried it (ADR 0145 §1), and reports whether
// the pool may schedule on it.
//
// A pool that names its sandboxes' OS (SandboxOS, ADR 26-11-11-963 §1) holds
// its agent to it: the report is a check, not the source. A declaration of
// that OS is recorded; any other — another OS, or none at all from an agent
// from before platforms — is not, and the pool schedules nothing on it, so
// neither an agent left over from before an upgrade nor a provider-override
// bundle's turns a darwin pool into a linux one.
//
// A pool made before pools named their OS (SandboxOS empty) takes what its
// agent declares, as before. An agent from before platforms declares none
// (hosts is zero), and is still a pool that schedules sandboxes — a provider
// may fall back to the previous release's agent image, and a pool's agent is
// replaced only after the server upgrades. Such a pool keeps whatever was
// recorded for it, which may be nothing: no guess is written, because a pool
// may be any architecture, and a guess written onto a sandbox placed there is
// never corrected.
//
// The pool's sandboxes are not touched: a sandbox takes its platform when it
// is placed (SchedulablePoolForSandbox), which is the one place its platform
// is checked against its pool's.
func recordPoolPlatform(pool *model.Pool, hosts platform.Platform) bool {
	if pool.SandboxOS != "" {
		if hosts.IsZero() || hosts.OS != pool.SandboxOS {
			return false
		}
		pool.Platform = hosts
		return true
	}
	if !hosts.IsZero() {
		pool.Platform = hosts
	}
	return true
}

// ListPoolCapacityReports returns every project's pools whose agent has
// reported their capacity, with only the columns that say what it was and
// whether it still counts (model.Pool.Health, TakesSandboxes). A revoked
// pool's host is gone, and its last report with it.
func (s *Store) ListPoolCapacityReports(ctx context.Context) ([]model.Pool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var pools []model.Pool
	err = read.
		Select("id", "desired_state", "state", "ready", "schedulable", "created_at", "health_check_started_at", "status_reported_at", "health_conditions",
			"available_cpu_vcpus", "available_memory_bytes", "available_storage_bytes").
		Where("status_reported_at IS NOT NULL AND revoked_at IS NULL").
		Find(&pools).Error
	return pools, err
}

// recordPoolImageKind records the kind of image a pool's agent declared it runs,
// inside the registration or heartbeat that carried it (ADR 26-10-09-106 §4).
//
// An agent from before image kinds declares none (runs is zero). Unlike its
// platform, what it runs is known: every agent before kinds ran OCI images in
// containers, there being no other runtime, so OCI is recorded for it. A pool
// is never left without a kind once its agent has reported, and a vm
// pool's agent always declares its driver's.
func recordPoolImageKind(pool *model.Pool, runs platform.ImageKind) {
	if runs.IsZero() {
		runs = platform.OCI
	}
	pool.ImageKind = runs
}

// SchedulablePoolForSandbox gates placement on current heartbeat health and
// the agent's schedulable flag, independently of a blocked runtime reconcile.
// Pending/registering runtimes remain gated during upstream image preload.
// No capacity is gated: sandboxes share their pool's CPU, memory, and storage
// with no per-sandbox reservation (docs/adr/0029).
// There is no candidate search; the sandbox's assigned pool is its host.
//
// The sandbox's platform is settled here too (ADR 0145 §1), once the pool is
// schedulable, because only a reporting agent has declared what it hosts. A
// sandbox with none yet — created while its pool's agent had not declared one
// — takes the pool's, written to its row. A sandbox of another platform than
// its pool's is refused with a *platform.MismatchError, which is not
// ErrNotFound: a pool of the wrong platform is not one on its way up, and a
// caller that waited on it would wait for good. Its harness rules no pool out:
// a harness is a bundle, whose steps select the platform they run on, and the
// kind of box is the pool's (ADR 26-10-16-423 §2, ADR 26-11-01-122).
//
// sandbox may stand in for a row not written yet — an import restores the tree
// first — and then carries the platform its tree belongs to, which is all
// there is to check; one from an archive written before platforms carries
// none, and lands on its pool, whose platform the row then takes when it is
// placed.
func (s *Store) SchedulablePoolForSandbox(ctx context.Context, sandbox *model.Sandbox) (*model.Pool, error) {
	if sandbox == nil || sandbox.PoolID == "" {
		return nil, ErrNotFound
	}
	pool, err := s.GetPool(ctx, sandbox.ProjectID, sandbox.PoolID)
	if err != nil {
		return nil, err
	}
	if !pool.TakesSandboxes(time.Now()) {
		return nil, ErrNotFound
	}
	// A pool whose agent has declared nothing — one from before platforms —
	// places as every pool did before them a sandbox that has no platform
	// either: there is nothing to settle it from, or to check it against. A
	// sandbox that has one — only an import's tree can bring one onto such a
	// pool — is refused: its platform cannot be checked against a pool that
	// has not said what it hosts, and a tree is never moved onto another
	// platform unchecked (ADR 0145 §8).
	if pool.Platform.IsZero() {
		recorded, err := s.recordedSandboxPlatform(ctx, sandbox)
		if err != nil {
			return nil, err
		}
		if !recorded.IsZero() {
			return nil, &platform.MismatchError{Sandbox: recorded, Pool: pool.Platform}
		}
		return pool, nil
	}
	sandboxPlatform, err := s.settleSandboxPlatform(ctx, sandbox, pool)
	if err != nil {
		return nil, err
	}
	if err := platform.Place(sandboxPlatform, pool.Platform); err != nil {
		return nil, err
	}
	return pool, nil
}

// recordedSandboxPlatform is the platform the sandbox already has: the one a
// stand-in carries, or its row's. Zero for one that has none yet.
func (s *Store) recordedSandboxPlatform(ctx context.Context, sandbox *model.Sandbox) (platform.Platform, error) {
	if !sandbox.Platform.IsZero() || sandbox.ID == "" {
		return sandbox.Platform, nil
	}
	read, err := s.getRead(ctx)
	if err != nil {
		return platform.Platform{}, err
	}
	var row model.Sandbox
	err = read.WithContext(ctx).Select("id", "platform").
		First(&row, "id = ? AND project_id = ?", sandbox.ID, sandbox.ProjectID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return platform.Platform{}, nil
	}
	return row.Platform, err
}

// settleSandboxPlatform is the platform the sandbox runs on: its row's, or,
// for a row with none yet, its pool's, recorded on the row. A stand-in with no row answers the
// platform it carries, or its pool's when it carries none.
func (s *Store) settleSandboxPlatform(ctx context.Context, sandbox *model.Sandbox, pool *model.Pool) (platform.Platform, error) {
	standIn := sandbox.Platform
	if standIn.IsZero() {
		standIn = pool.Platform
	}
	if sandbox.ID == "" {
		return standIn, nil
	}
	write, err := s.getWrite(ctx)
	if err != nil {
		return platform.Platform{}, err
	}
	var row model.Sandbox
	err = write.WithContext(ctx).Select("id", "platform").
		First(&row, "id = ? AND project_id = ?", sandbox.ID, sandbox.ProjectID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return standIn, nil
	}
	if err != nil {
		return platform.Platform{}, err
	}
	settled := row.Platform
	if settled.IsZero() {
		settled = pool.Platform
	}
	if row.Platform.IsZero() && !settled.IsZero() {
		if err := write.WithContext(ctx).Model(&model.Sandbox{}).
			Where("id = ? AND platform = ''", row.ID).
			UpdateColumn("platform", settled).Error; err != nil {
			return platform.Platform{}, err
		}
	}
	return settled, nil
}

// BeginPoolHealthChecks invalidates reports from the previous server process.
// It runs before workers or HTTP listeners start. Identity and lifecycle survive.
func (s *Store) BeginPoolHealthChecks(ctx context.Context) error {
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		if err := lockMatching(tx, &model.Pool{}, lockorder.NoKeyUpdate, "1 = 1"); err != nil {
			return err
		}
		return tx.Model(&model.Pool{}).Where("1 = 1").
			UpdateColumn("health_check_started_at", time.Now().UTC()).Error
	})
}

// RecordHostMemoryPressure sets what the server reads of its own machine's
// memory on every pool whose provider runs its VM on that machine, those of
// providerTypes, and clears it from every other (ADR 26-12-02-595 §2).
// Nil is no warning.
//
// It writes only the rows whose value differs, so the host memory watch can
// call it on every report and touch nothing while nothing changed. It is a
// narrow update of its own column, like the telemetry writers above, and
// leaves updated_at alone: the pool did not change, the machine under it did.
func (s *Store) RecordHostMemoryPressure(ctx context.Context, providerTypes []string, pressure *model.PoolHostMemoryPressure) error {
	var value any
	if pressure != nil && len(providerTypes) > 0 {
		encoded, err := json.Marshal(pressure)
		if err != nil {
			return err
		}
		value = string(encoded)
	}
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		local := tx.Model(&model.SandboxProviderInstance{}).Select("id").Where("type IN ?", providerTypes)
		cleared := tx.Where("host_memory_pressure IS NOT NULL")
		if value != nil {
			cleared = cleared.Where("provider_instance_id NOT IN (?)", local)
		}
		set := tx.Where("provider_instance_id IN (?) AND (host_memory_pressure IS NULL OR host_memory_pressure <> ?)", local, value)
		var clears, sets []string
		if err := tx.Model(&model.Pool{}).Where(cleared).Pluck("id", &clears).Error; err != nil {
			return err
		}
		if value != nil {
			if err := tx.Model(&model.Pool{}).Where(set).Pluck("id", &sets).Error; err != nil {
				return err
			}
		}
		// Both kinds together, in ID order, before either is written.
		if err := lockIDs(tx, &model.Pool{}, lockorder.NoKeyUpdate, slices.Concat(clears, sets)...); err != nil {
			return err
		}
		if len(clears) > 0 {
			if err := tx.Model(&model.Pool{}).Where("id IN ?", clears).UpdateColumn("host_memory_pressure", nil).Error; err != nil {
				return err
			}
		}
		if len(sets) == 0 {
			return nil
		}
		return tx.Model(&model.Pool{}).Where("id IN ?", sets).UpdateColumn("host_memory_pressure", value).Error
	})
}
