package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
)

type SandboxGetOption func(*sandboxGetOptions)

type sandboxGetOptions struct {
	generation  *int64
	currentRead bool
	primary     bool
	skills      bool
	forUpdate   bool
	// bindingsDeleted is told, in DeleteSandbox's transaction, the bindings
	// the delete took with it.
	bindingsDeleted BindingsDeletedFunc
}

func WithGeneration(generation int64) SandboxGetOption {
	return func(opts *sandboxGetOptions) {
		opts.generation = &generation
	}
}

// SandboxFromPrimary reads ordering-sensitive state from the write database.
// A replica may still carry a superseded wake epoch after a newer instruction.
func SandboxFromPrimary() SandboxGetOption {
	return func(opts *sandboxGetOptions) { opts.primary = true }
}

// SandboxFromCurrentRead reads every committed write, as SandboxFromPrimary
// does, for a read that runs often: on SQLite it does not queue behind the
// write connection's transactions.
func SandboxFromCurrentRead() SandboxGetOption {
	return func(opts *sandboxGetOptions) { opts.currentRead = true }
}

// WithSandboxSkills loads the create-time skill bodies, for callers that
// deliver, export or fingerprint the manifest.
func WithSandboxSkills() SandboxGetOption {
	return func(opts *sandboxGetOptions) { opts.skills = true }
}

// SandboxForUpdate locks the sandbox when read inside a write transaction.
func SandboxForUpdate() SandboxGetOption {
	return func(opts *sandboxGetOptions) { opts.primary, opts.forUpdate = true, true }
}

// OnBindingsDeleted has DeleteSandbox hand fn, in its transaction, the
// bindings it deleted with the sandbox: its own, and those other discoboxes
// were handed on under its delegate bindings, whose sentinels fn marks.
func OnBindingsDeleted(fn BindingsDeletedFunc) SandboxGetOption {
	return func(opts *sandboxGetOptions) {
		opts.bindingsDeleted = fn
	}
}

// SandboxOperationRef identifies one sandbox by its project scope.
type SandboxOperationRef struct {
	ProjectID string
	SandboxID string
}

// ListSandboxRefsNeedingReconcile is the lost-mark backstop for pending intent
// and for deferred pin upgrades made due by a stop report.
//
// The generation comparison is the source of truth, so this needs no cutoff and
// no notion of an operation being in flight. The query it replaces asked which
// sandboxes had an operation recorded as pending or running, which is why it
// never re-drove a sandbox that had drifted but read `success` — the gap that
// let a whole pool's worth of dead containers report themselves as running.
func (s *Store) ListSandboxRefsNeedingReconcile(ctx context.Context) ([]SandboxOperationRef, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rows []model.Sandbox
	if err := read.Model(&model.Sandbox{}).
		Select("project_id", "id").
		Where("generation > observed_generation OR (pin_refresh = ? AND desired_state = ? AND state = ? AND runtime_state = ? AND error_message IS NULL AND pending_harness_change IS NULL AND pending_harness_config_id IS NULL)",
			model.SandboxPinsUpgradeDue, model.DesiredStatePresent, model.SandboxStateReady, model.SandboxRuntimeStateStopped).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	refs := make([]SandboxOperationRef, 0, len(rows))
	for _, row := range rows {
		refs = append(refs, SandboxOperationRef{ProjectID: row.ProjectID, SandboxID: row.ID})
	}
	return refs, nil
}

// ListSandboxRefsBeingDeleted returns refs of every sandbox meant to be
// deleted, whatever its generations say. A purge is finished only when its row
// is gone (ADR 0022 §3), and a server before #928 settled a failed one as
// converged, so ListSandboxRefsNeedingReconcile is blind to it; this is the
// scan's backstop for those, as ListArchivedSandboxRefsExpiredBefore is for
// retention. It reads every sandbox row, as ListSandboxRefsNeedingReconcile
// does in the same pass: desired_state carries no index, being a small enum
// that an index would cost every write for (#1956).
func (s *Store) ListSandboxRefsBeingDeleted(ctx context.Context) ([]SandboxOperationRef, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rows []model.Sandbox
	if err := read.Model(&model.Sandbox{}).
		Select("project_id", "id").
		Where("desired_state = ?", model.DesiredStateDeleted).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	refs := make([]SandboxOperationRef, 0, len(rows))
	for _, row := range rows {
		refs = append(refs, SandboxOperationRef{ProjectID: row.ProjectID, SandboxID: row.ID})
	}
	return refs, nil
}

// ListArchivedSandboxRefsExpiredBefore returns refs of archived sandboxes whose
// retention has run out, judged against their own project's setting and falling
// back to defaultRetention where the project has not chosen one.
//
// It is the level-triggered backstop for retention (ADR 0022 §4). An archived
// sandbox's generations agree, so ListSandboxRefsNeedingReconcile is blind to it
// by design; the future-dated mark that normally wakes it is a mark like any
// other and can be lost. Without this, a lost mark means data kept forever.
//
// The deadline is derived rather than stored, for the same reason the Go-side
// helper derives it: nothing can drift out of agreement with a value that is
// never written down. It is computed here rather than in SQL because date
// arithmetic is not portable between SQLite and Postgres, and the archived set
// is small — a sandbox is only in it between an archive and its purge. Finding
// that set reads every sandbox row, as ListSandboxRefsBeingDeleted does: state
// and desired_state carry no index (#1956).
func (s *Store) ListArchivedSandboxRefsExpiredBefore(ctx context.Context, defaultRetention time.Duration, now time.Time) ([]SandboxOperationRef, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ProjectID               string
		ID                      string
		StateChangedAt          time.Time
		ArchiveRetentionSeconds int64
	}
	if err := read.Model(&model.Sandbox{}).
		Select("sandboxes.project_id, sandboxes.id, sandboxes.state_changed_at, projects.archive_retention_seconds").
		Joins("JOIN projects ON projects.id = sandboxes.project_id").
		Where("sandboxes.state = ?", model.SandboxStateArchived).
		Where("sandboxes.desired_state = ?", model.DesiredStateArchived).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	refs := make([]SandboxOperationRef, 0, len(rows))
	for _, row := range rows {
		if row.StateChangedAt.IsZero() {
			continue
		}
		retention := defaultRetention
		if row.ArchiveRetentionSeconds > 0 {
			retention = time.Duration(row.ArchiveRetentionSeconds) * time.Second
		}
		if !now.Before(row.StateChangedAt.Add(retention)) {
			refs = append(refs, SandboxOperationRef{ProjectID: row.ProjectID, SandboxID: row.ID})
		}
	}
	return refs, nil
}

// ListStoppedSandboxes returns a project's sandboxes on one harness config,
// or on any when harnessConfigID is empty, that a change to their pins may be
// applied to unattended (ADR 0082 §2, ADR 0121, ADR 26-10-16-423 §7).
//
// Every condition here is a state question. Whether a sandbox is *behind* is
// not asked here at all: that rule is services.SandboxUpgradeTarget, the same
// one the read path reports `upgrade.available` from, and it also excludes
// config-mode sandboxes. Restating either in SQL would let this query and the
// reported state answer differently — and the config-mode half would answer
// differently at once, since the rule is `mode != "config"` while a column
// comparison would also drop a legacy row whose mode is empty.
//
// `runtime_state = 'stopped'` is an observation with exactly one writer
// (ADR 0034 §2), which is what makes it safe to act on without asking anyone.
// The empty runtime state means *not observed*, which is a different answer
// from stopped. A `ready` sandbox that nobody has reported on is in the brief
// window before its create's own report lands, and is excluded. A `failed` one
// is admitted (ADR 0121): that is the first create that failed before any
// container was seen, which has nothing running to restart and is exactly the
// sandbox a new image may fix.
//
// An empty harnessConfigID lists the project's stopped sandboxes whatever
// their harness: the platform's re-pin is every one's (ADR 26-10-16-423 §7).
func (s *Store) ListStoppedSandboxes(ctx context.Context, projectID, harnessConfigID string) ([]model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.Where("project_id = ?", projectID)
	if harnessConfigID != "" {
		query = query.Where("harness_config_id = ?", harnessConfigID)
	}
	var sandboxes []model.Sandbox
	err = query.
		Where("desired_state = ?", model.DesiredStatePresent).
		// Settled, and nothing in flight against it: an unsettled row is
		// already being acted on. A settled failure is included (ADR 0121) —
		// the image it failed on is the likeliest cause, and the re-pin is new
		// intent that clears the latched error and retries on the new image.
		// Retries are bounded by the caller: it only re-pins a sandbox whose
		// pin differs from a digest that just moved.
		Where("generation = observed_generation").
		Where("(state = ? AND runtime_state = ?) OR (state = ? AND runtime_state IN ?)",
			model.SandboxStateReady, model.SandboxRuntimeStateStopped,
			model.SandboxStateFailed, []string{model.SandboxRuntimeStateStopped, ""}).
		Order("id ASC").
		Find(&sandboxes).Error
	return sandboxes, err
}

// noBundleList is a sandbox whose bundles column holds no list: one pinned
// before ADR 26-10-24-953, in its own columns, or to nothing.
const noBundleList = "(bundles IS NULL OR bundles IN ('', 'null', '[]'))"

// ListUndeliveredSandboxes lists every settled sandbox no container runs that
// is pinned to no platform bundle, in either form: one from before bundles,
// pinned to the runnable harness image it ran (ADR 26-10-16-423 §10). The stopped and failed
// ones ListStoppedSandboxes lists, of every project, and the archived ones,
// which a later unarchive builds a container for. A running one is not listed:
// its container stays until something rebuilds it, which pins it then.
func (s *Store) ListUndeliveredSandboxes(ctx context.Context) ([]model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var sandboxes []model.Sandbox
	err = read.
		Where("platform_bundle_digest = ?", "").
		Where(noBundleList).
		Where("generation = observed_generation").
		Where("(desired_state = ? AND ((state = ? AND runtime_state = ?) OR (state = ? AND runtime_state IN ?))) OR (desired_state = ? AND state = ?)",
			model.DesiredStatePresent,
			model.SandboxStateReady, model.SandboxRuntimeStateStopped,
			model.SandboxStateFailed, []string{model.SandboxRuntimeStateStopped, ""},
			model.DesiredStateArchived, model.SandboxStateArchived).
		Order("id ASC").
		Find(&sandboxes).Error
	return sandboxes, err
}

// ListAgentlessSandboxes lists every sandbox pinned to a platform and to no
// agent bundle, in any state: one pinned before the agent was a bundle of its
// own (ADR 26-10-24-953 §2), whose pool placed the agent from its platform.
func (s *Store) ListAgentlessSandboxes(ctx context.Context) ([]model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var sandboxes []model.Sandbox
	err = read.
		Select("id", "project_id", "platform_bundle_digest", "bundles", "agent_bundle_digest").
		Where("agent_bundle_digest = ?", "").
		Where("platform_bundle_digest <> '' OR NOT " + noBundleList).
		Order("id ASC").
		Find(&sandboxes).Error
	return sandboxes, err
}

// ListSandboxes lists a project's sandboxes. A non-empty sourceRoot restricts
// the result to sandboxes whose primary source resolves to that repository root.
// Non-empty originKeys restrict it to sandboxes filed under any one of those
// origin keys (ADR 0111). The two filters are independent: sourceRoot asks what
// a sandbox runs against, originKeys ask where on which client it belongs.
func (s *Store) ListSandboxes(ctx context.Context, projectID, sourceRoot string, originKeys []string, parent string) ([]model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.
		Preload("Project").
		Preload("Pool").
		Preload("Pool.ProviderInstance").
		Preload("HarnessConfig", withBoundSecrets).
		Where("project_id = ?", projectID)
	if parent != "" {
		query = query.Where("parent_sandbox_id = ?", parent)
	}
	if sourceRoot != "" {
		query = query.Where("source_root = ?", sourceRoot)
	}
	if len(originKeys) > 0 {
		query = query.Where("origin_key IN ?", originKeys)
	}
	// A listing leaves the skills' content unloaded and answers with their
	// names (loadSandboxSkills). Creation ties break by ID, so every database
	// answers one order.
	var sandboxes []model.Sandbox
	err = query.
		Order("created_at ASC, id ASC").
		Find(&sandboxes).Error
	return sandboxes, err
}

func (s *Store) CreateSandbox(ctx context.Context, sandbox *model.Sandbox) error {
	// Creation starts with the creator as parent (ADR 26-11-03-970).
	sandbox.ParentSandboxID = sandbox.CreatedBySandboxID
	// The names listings read in place of the skills, and that tell a read of
	// one sandbox whether it has a row of them to load (loadSandboxSkills).
	sandbox.SkillNames = nil
	if len(sandbox.Skills) > 0 {
		sandbox.SkillNames = sandbox.Skills.Names()
	}
	persisted, err := s.sealSandboxForWrite(ctx, sandbox)
	if err != nil {
		return err
	}
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		if persisted.ParentSandboxID != nil {
			if err := lockProject(tx, persisted.ProjectID); err != nil {
				return err
			}
			var parent model.Sandbox
			if err := tx.Where("project_id = ? AND id = ?", persisted.ProjectID, *persisted.ParentSandboxID).First(&parent).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return apperrors.NewStatusError(409, "creating sandbox no longer exists")
				}
				return err
			}
		}
		// The insert checks the project and reference foreign keys. On
		// Postgres those checks already hold key-share locks until commit.
		if err := tx.Omit(clause.Associations).Create(persisted).Error; err != nil {
			if gormdb.IsUniqueViolation(err, "idx_sandbox_project_name", "sandboxes", "project_id", "name") {
				return ErrSandboxNameTaken
			}
			return err
		}
		if len(persisted.Skills) > 0 {
			if err := tx.Create(&model.SandboxSkills{SandboxID: persisted.ID, Skills: persisted.Skills}).Error; err != nil {
				return err
			}
		}
		txStore.sandboxChanged(persisted.ID)
		return nil
	})
}

// loadSandboxSkills reads the create-time bodies only for an opted-in read.
// Skill names are written with the bodies, so an empty list needs no query.
func loadSandboxSkills(db *gorm.DB, sandbox *model.Sandbox) (*model.Sandbox, error) {
	if len(sandbox.SkillNames) == 0 {
		return sandbox, nil
	}
	var rows []model.SandboxSkills
	if err := db.Session(&gorm.Session{NewDB: true}).Where("sandbox_id = ?", sandbox.ID).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 1 {
		sandbox.Skills = rows[0].Skills
	}
	return sandbox, nil
}

// ErrSandboxNameTaken is CreateSandbox's refusal of a handle another sandbox
// in the project holds, by idx_sandbox_project_name: the authority on a
// handle's uniqueness, two concurrent creates included (ADR 26-11-19-859).
// The transaction it was refused in is spent, on Postgres for good, so a
// caller that tries another handle does so in a new one.
var ErrSandboxNameTaken = errors.New("a sandbox in this project already holds that name")

// SandboxPoolKey reads, at claim time, the pool a sandbox is assigned to from
// its project/sandbox dirty ID: the reconcile partition of every per-sandbox
// type that calls the sandbox's pool. Use the sandbox primary key for the
// lookup.
func SandboxPoolKey(db *gorm.DB) clause.Expression {
	slash := "instr(reconcile_dirty.resource_id, '/')"
	if db.Name() == "postgres" {
		slash = "strpos(reconcile_dirty.resource_id, '/')"
	}
	slash = "NULLIF(" + slash + ", 0)"
	return clause.Expr{SQL: "SELECT pool_id FROM sandboxes WHERE id = substr(reconcile_dirty.resource_id, " + slash +
		" + 1) AND project_id = substr(reconcile_dirty.resource_id, 1, " + slash + " - 1)"}
}

// GetSandboxByID looks a sandbox up by its globally unique ID alone, for
// callers that have not been told which project it belongs to.
//
// A pool agent is the case that needs it: it hosts sandboxes from one project
// but speaks in sandbox IDs, so the project is something the control plane
// derives rather than something the agent asserts. Every such caller must still
// check that the sandbox it got back is one it is allowed to speak for.
func (s *Store) GetSandboxByID(ctx context.Context, sandboxID string) (*model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.Sandbox](read, "id", sandboxID)
}

func (s *Store) GetSandbox(ctx context.Context, projectID, sandboxID string, options ...SandboxGetOption) (*model.Sandbox, error) {
	var opts sandboxGetOptions
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}

	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	if opts.currentRead {
		read, err = s.getCurrentRead(ctx)
		if err != nil {
			return nil, err
		}
	}
	if opts.primary {
		read, err = s.getWrite(ctx)
		if err != nil {
			return nil, err
		}
	}

	query := read.
		Preload("Project").
		Preload("Pool").
		Preload("Pool.ProviderInstance").
		Preload("HarnessConfig", withBoundSecrets).
		Where("project_id = ?", projectID)
	if opts.forUpdate {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	sandbox, err := firstByID[model.Sandbox](query, "id", sandboxID)
	if err != nil {
		return nil, err
	}
	if opts.generation != nil && sandbox.Generation != *opts.generation {
		return nil, ErrGenerationConflict
	}
	if opts.skills {
		return loadSandboxSkills(read, sandbox)
	}
	return sandbox, nil
}

// SandboxCreator is the ID of the user who created a sandbox of a project,
// read alone: authorization asks it on every request a person makes about a
// discobox, which GetSandbox's preloads would answer with five queries.
func (s *Store) SandboxCreator(ctx context.Context, projectID, sandboxID string) (string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return "", err
	}
	var creators []string
	if err := read.Model(&model.Sandbox{}).Where("project_id = ? AND id = ?", projectID, sandboxID).Limit(1).Pluck("created_by_user_id", &creators).Error; err != nil {
		return "", err
	}
	if len(creators) == 0 {
		return "", ErrNotFound
	}
	return creators[0], nil
}

// SandboxPowerStatus is the part of a sandbox that says which power-down it
// asks for: its runtime state, the agent status last stored, and whether that
// status is an earlier run's. No other field of the returned sandbox is set. A
// pool reports each unreachable agent on every status poll, and each report
// reads this, so it leaves out GetSandbox's preloads and the rest of the row.
func (s *Store) SandboxPowerStatus(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var sandbox model.Sandbox
	if err := read.Select("runtime_state", "agent_status", "agent_status_earlier_run").
		Where("project_id = ? AND id = ?", projectID, sandboxID).Take(&sandbox).Error; err != nil {
		return nil, mapNotFound(err)
	}
	return &sandbox, nil
}

// FindSandboxByIDPrefix resolves a sandbox ID or ID-prefix across all
// projects, unscoped by project ID. It exists for the SSH ingress's bare
// `sbx_...` username form (ADR 0024 §1), which names a sandbox before the
// connecting principal's project membership is known; every other caller
// should use the project-scoped GetSandbox.
func (s *Store) FindSandboxByIDPrefix(ctx context.Context, idOrPrefix string) (*model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.
		Preload("Project").
		Preload("Pool").
		Preload("Pool.ProviderInstance").
		Preload("HarnessConfig", withBoundSecrets)
	return firstByID[model.Sandbox](query, "id", idOrPrefix)
}

// observedSandboxColumns belong to the runtime report paths (ADR 0034 §2).
//
// Every other sandbox write omits them. The reason is not tidiness: a caller
// that loads a sandbox, performs a slow operation, and saves it back would
// otherwise replay whatever these columns held before that operation, and the
// pool agent's observations land in exactly that window. That is how a sandbox
// observed `running` 1.5s into its create was pushed back to its pre-create
// value at +5s and left there until the next complete sync 60s later.
//
// Nothing is lost by omitting them. The reconciler has no observation to record
// — it never looked at the container — and the report path writes them from
// what the agent saw, in a transaction of its own.
var observedSandboxColumns = []string{
	"runtime_state",
	"runtime_state_changed_at",
	"state_reported_at",
	"state_report_boot",
	"state_report_seq",
	// Provisioning progress is observed on the same channel by the same agent
	// and written only by its report path (ADR 0039), so it belongs to the same
	// rule: a slow load-modify-save elsewhere must not replay a stale pull
	// percentage over a newer one.
	"provision_progress",
	"provision_progress_at",
	// Resource accounting is observed on its own channel by the same agent and
	// written only by its report path (ADR 0071, resource accounting), so it belongs to the same
	// rule: a slow load-modify-save elsewhere must not replay a stale CPU rate
	// over a newer one.
	"resources",
	"resources_observed_at",
	// What the box was made from rides the state reports (ADR 26-11-17-316
	// §5), and is written only by their path.
	"started_from",
	// So does the power operation the pool reports on the box, and its own
	// watermark (ADR 26-12-12-853 §5): a slow load-modify-save must not
	// write an older record or watermark back.
	"power_operation",
	"power_operation_report_boot",
	"power_operation_report_seq",
	"power_operation_reported_at",
}

// sandboxMetaColumns are the control plane's copy of the sandbox's meta
// (ADR 0136). UpdateSandbox omits them so a stale save cannot undo a meta
// report or update.
var sandboxMetaColumns = []string{
	"meta_name",
	"description",
	"tags",
	"meta_observed_at",
}

// sandboxPlatformColumns is the sandbox's platform (ADR 0145 §1), written by
// the create or import that inserts the row and by placement, which settles it
// for a row that has none yet (SchedulablePoolForSandbox), and by nothing
// else. UpdateSandbox omits it for the reason it omits the columns above: the
// reconciler loads a sandbox, asks its provider to create it — which is where
// placement writes the platform — and saves the row it loaded, which would put
// the empty platform back over the one just settled.
var sandboxPlatformColumns = []string{"platform"}

// sandboxSkillColumns are the names of the skills a sandbox was created with,
// written by the insert and by nothing else: skills are fixed at create
// (ADR 26-10-09-395 §2). The skills themselves are a row of their own, which
// no save of the sandbox writes (loadSandboxSkills, ADR 26-12-02-624 §1).
var sandboxSkillColumns = []string{"skill_names"}

// sandboxEgressColumns are the sandbox's own egress level, which only
// SetSandboxEgress writes (see egressColumn).
var sandboxEgressColumns = []string{egressColumn}

// sandboxWakeColumns are the sandbox's scheduled start, the power-down it was
// set by, and their guard, which two writers share — the power reconcile sets
// and claims the wake, and every outside power instruction clears it — so
// only the guarded methods below write them (ADR 26-10-16-337 §6), and the
// state reports clear the power-down once the sandbox is up again. A
// whole-row save of a stale struct would put back a wake a stop had canceled.
var sandboxWakeColumns = []string{"wake_at", "wake_epoch", "power_down"}

// sandboxDiscoboxAPIColumn is whether the sandbox may call the discobox API
// (ADR 26-10-27-880 §9), which create and SetSandboxDiscoboxAPI alone write: a
// person changes it while a reconcile holds a copy of the row, and a
// whole-row save of that copy would put the old answer back.
const sandboxDiscoboxAPIColumn = "discobox_api"

// sandboxProtectedColumn is whether the sandbox is protected from archive and
// purge (ADR 26-12-21-993 §1), which create and SetSandboxProtected alone
// write: a person clears it while a reconcile holds a copy of the row, and a
// whole-row save of that copy would put the old answer back.
const sandboxProtectedColumn = "protected"

// sandboxAttachedHarnessColumn is the harness configs a sandbox was given
// beside its own, which AttachSandboxHarnessConfig alone writes.
const sandboxAttachedHarnessColumn = "attached_harness_config_ids"

// sandboxPoolRestartColumn is the pool restart that stopped the sandbox
// (ADR 26-12-02-200 §3), which RecordPoolRestart writes and the state reports
// clear: a whole-row save of a copy read before a restart would drop it.
const sandboxPoolRestartColumn = "pool_restart"

// sandboxEventSeqColumn is the sandbox's latest event, which the event
// recorder alone writes (ADR 26-10-29-316 §2): a row saved back from a copy
// read before an event would point it at an older one.
const sandboxEventSeqColumn = "event_seq"

// sandboxDeleteErrorColumns are the last failed removal of a sandbox being
// deleted, which RecordSandboxDeleteError alone writes (ADR 26-12-05-146 §1):
// the reconcile that failed holds a copy of the row read before it wrote them.
var sandboxDeleteErrorColumns = []string{"delete_error", "delete_error_at"}

// sandboxOmittedColumns is what UpdateSandbox never writes.
var sandboxOmittedColumns = append(append(append(append(append(append(append(append(append([]string(nil), observedSandboxColumns...), sandboxMetaColumns...), sandboxPlatformColumns...), sandboxSkillColumns...), sandboxEgressColumns...), sandboxWakeColumns...), sandboxDeleteErrorColumns...), sandboxStallColumns...), sandboxDiscoboxAPIColumn, sandboxProtectedColumn, sandboxAttachedHarnessColumn, sandboxPoolRestartColumn, sandboxEventSeqColumn, "parent_sandbox_id", "created_by_sandbox_id", "upgrade_generation", "last_successful_create", "provisioning_ended", "pin_refresh", "agent_probe_at", "agent_unreachable", "agent_status_earlier_run", "teardown_error", "teardown_error_generation", "pool_wait_since", "pool_wait_generation", "stopped_before_run", clause.Associations)

// RecordSandboxDeleteError records why an attempt to remove a sandbox being
// deleted failed, and when (ADR 26-12-05-146 §1). It is outside the
// generation contract, like an observation: the purge it reports on is never
// settled, so the generation it ran on is the one the next attempt runs on
// too, unless a second purge request moved it, and the error is that
// sandbox's either way. It writes only a sandbox whose desired state is still
// deleted, and does not stamp updated_at or record an event: nothing in a
// sandbox event reports it.
func (s *Store) RecordSandboxDeleteError(ctx context.Context, projectID, sandboxID, message string, at time.Time) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ? AND desired_state = ?", projectID, sandboxID, model.DesiredStateDeleted).
		UpdateColumns(map[string]any{"delete_error": message, "delete_error_at": at.UTC()}).Error
}

// RecordSandboxProvisionProgress records the sandbox's provisioning progress,
// as the hosting pool would report it, for work the control plane itself
// observes: a create the pool answered as waiting for its plan's snapshot. Like
// an observation it is outside the generation contract (UpdateSandbox never
// writes it), and it does not stamp updated_at or record an event.
//
// It writes only a sandbox whose desired state is still present at generation,
// so a reconcile that was superseded or whose sandbox is being archived or
// deleted does not stamp it.
func (s *Store) RecordSandboxProvisionProgress(ctx context.Context, projectID, sandboxID string, generation int64, progress model.RawJSON, at time.Time) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	at = at.UTC()
	return write.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ? AND desired_state = ? AND generation = ?", projectID, sandboxID, model.DesiredStatePresent, generation).
		UpdateColumns(map[string]any{"provision_progress": progress, "provision_progress_at": &at}).Error
}

// CancelSandboxWakeTx is what every power instruction from outside writes: no
// scheduled start, and a new epoch, whether or not a wake was set — the race
// it closes is usually one where the power reconcile has not written the wake
// yet (ADR 26-10-16-337 §6). It runs in the caller's transaction, beside the
// dirty mark that has the power reconcile drop its timer.
//
// It clears the power-down the sandbox asked for too: from here on, whatever
// state the sandbox is in is the instruction's doing, not its own.
//
// With expected, it writes only while the epoch is still that value, and it
// reports whether it wrote. The comparison is part of the UPDATE, so no
// instruction taken by another server can land between the two.
func (s *Store) CancelSandboxWakeTx(ctx context.Context, tx *gorm.DB, projectID, sandboxID string, expected *int64) (bool, error) {
	query := tx.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ?", projectID, sandboxID)
	if expected != nil {
		query = query.Where("wake_epoch = ?", *expected)
	}
	result := query.UpdateColumns(map[string]any{"wake_at": nil, "wake_epoch": gorm.Expr("wake_epoch + 1"), "power_down": nil})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	s.sandboxChanged(sandboxID)
	return true, nil
}

// SetSandboxStoppedBeforeRunTx records, or clears, that a sandbox which has
// yet to run was stopped from outside (model.Sandbox.StoppedBeforeRun). A stop
// is recorded only while the row itself says the sandbox has never run,
// judged by the write, so a stop that a first create settles ahead of leaves
// nothing behind. Like the wake's columns it is outside the generation
// contract, and it records no event: nothing a sandbox event reports changes. It
// reports whether the column changed.
func (s *Store) SetSandboxStoppedBeforeRunTx(ctx context.Context, tx *gorm.DB, projectID, sandboxID string, stopped bool) (bool, error) {
	query := tx.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ? AND stopped_before_run = ?", projectID, sandboxID, !stopped)
	if stopped {
		query = query.Where("state IN ?", []string{model.SandboxStatePending, model.SandboxStateAwaitingSource})
	}
	result := query.UpdateColumn("stopped_before_run", stopped)
	return result.RowsAffected > 0, result.Error
}

// RecordSandboxPowerDownIfEpoch records a confirmed power-down — why and when
// — and the wake it carried, nil when it carried none, unless an outside power
// instruction has moved the epoch since the caller read it. It reports whether
// it wrote.
func (s *Store) RecordSandboxPowerDownIfEpoch(ctx context.Context, projectID, sandboxID string, epoch int64, powerDown model.SandboxPowerDown, at *time.Time) (bool, error) {
	// Encoded here: a map update does not run the column's serializer.
	encoded, err := json.Marshal(powerDown)
	if err != nil {
		return false, err
	}
	written := false
	err = s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		result := tx.Model(&model.Sandbox{}).
			Where("project_id = ? AND id = ? AND wake_epoch = ?", projectID, sandboxID, epoch).
			UpdateColumns(map[string]any{"wake_at": at, "power_down": string(encoded)})
		if result.Error != nil {
			return result.Error
		}
		written = result.RowsAffected > 0
		if written {
			txStore.sandboxChanged(sandboxID)
		}
		return nil
	})
	return written, err
}

// SpendSandboxWake clears the wake the power reconcile sent a start for, once
// the pool took it (ADR 26-11-15-829 §1). It clears only that wake, on the
// epoch it was read on: an outside instruction that moved the epoch has
// already cleared it, and a later wake a new power-down wrote is not this one.
// The epoch is not moved: the wake's own start is no outside instruction. It
// reports whether it cleared.
func (s *Store) SpendSandboxWake(ctx context.Context, projectID, sandboxID string, epoch int64, at time.Time) (bool, error) {
	write, err := s.getWrite(ctx)
	if err != nil {
		return false, err
	}
	result := write.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ? AND wake_epoch = ? AND wake_at = ?", projectID, sandboxID, epoch, at).
		UpdateColumn("wake_at", nil)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// SetSandboxEgress writes a sandbox's own egress level, and nothing else.
func (s *Store) SetSandboxEgress(ctx context.Context, projectID, sandboxID string, level egress.Policy) error {
	return s.setEgress(ctx, &model.Sandbox{}, projectID, sandboxID, level)
}

// AttachSandboxHarnessConfig gives a sandbox a harness config's bindings
// beside its own harness config's, in the caller's transaction, reporting
// whether it was not attached already. Its own harness config is never
// attached: it applies already.
func (s *Store) AttachSandboxHarnessConfig(ctx context.Context, projectID, sandboxID, configID string) (bool, error) {
	attached := false
	err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		sandbox, err := firstByID[model.Sandbox](tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ?", projectID), "id", sandboxID)
		if err != nil {
			return err
		}
		if (sandbox.HarnessConfigID != nil && *sandbox.HarnessConfigID == configID) || slices.Contains(sandbox.AttachedHarnessConfigIDs, configID) {
			return nil
		}
		attached = true
		return tx.Model(sandbox).Select(sandboxAttachedHarnessColumn).
			Updates(&model.Sandbox{AttachedHarnessConfigIDs: append(slices.Clone(sandbox.AttachedHarnessConfigIDs), configID)}).Error
	})
	return attached, err
}

// SetSandboxDiscoboxAPI writes whether a sandbox may call the discobox API,
// and nothing else.
func (s *Store) SetSandboxDiscoboxAPI(ctx context.Context, projectID, sandboxID string, allowed bool) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ?", projectID, sandboxID).
		Update(sandboxDiscoboxAPIColumn, allowed)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSandboxProtected writes whether a sandbox is protected from archive and
// purge, and nothing else (ADR 26-12-21-993). It reads the sandbox under the
// row lock an archive or a delete takes before it reads the protection
// (DenySandboxOpenRequestsTx), so of a protect and an archive that race, one
// sees the other: protecting an archived sandbox, or one being deleted, is
// refused. Clearing is never refused here; who may clear is the caller's to
// decide. Writing the value the sandbox already has changes nothing.
func (s *Store) SetSandboxProtected(ctx context.Context, projectID, sandboxID string, protected bool) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		var box model.Sandbox
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "desired_state", sandboxProtectedColumn).
			Where("project_id = ? AND id = ?", projectID, sandboxID).Take(&box).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if protected {
			switch box.DesiredState {
			case model.DesiredStateArchived:
				return apperrors.NewStatusError(http.StatusConflict, "an archived sandbox cannot be protected; unarchive it first")
			case model.DesiredStateDeleted:
				return apperrors.NewStatusError(http.StatusConflict, "a sandbox being deleted cannot be protected")
			}
		}
		if box.Protected == protected {
			return nil
		}
		if err := tx.Model(&model.Sandbox{}).Where("project_id = ? AND id = ?", projectID, sandboxID).
			Update(sandboxProtectedColumn, protected).Error; err != nil {
			return err
		}
		txStore.sandboxChanged(sandboxID)
		return nil
	})
}

func (s *Store) UpdateSandbox(ctx context.Context, sandbox *model.Sandbox, options ...SandboxGetOption) error {
	var opts sandboxGetOptions
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}

	persisted, err := s.sealSandboxForWrite(ctx, sandbox)
	if err != nil {
		return err
	}
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		if tx.Name() == "postgres" {
			var previous model.Sandbox
			err := tx.Select("pool_id", "harness_config_id", "pending_harness_config_id").
				Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).
				Where("id = ? AND project_id = ?", persisted.ID, persisted.ProjectID).
				Take(&previous).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if err == nil {
				if err := lockSandboxAssociations(tx, &previous, persisted); err != nil {
					return err
				}
			}
		}
		if opts.generation == nil {
			if err := tx.Omit(sandboxOmittedColumns...).Save(persisted).Error; err != nil {
				return err
			}
			txStore.sandboxChanged(persisted.ID)
			return nil
		}
		result := tx.Model(&model.Sandbox{}).
			Where("project_id = ? AND id = ? AND generation = ?", sandbox.ProjectID, sandbox.ID, *opts.generation).
			Select("*").
			Omit(sandboxOmittedColumns...).
			Updates(persisted)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrGenerationConflict
		}
		txStore.sandboxChanged(persisted.ID)
		return nil
	})
}

// EndSandboxProvisioning marks the sandbox's first create ended
// (model.Sandbox.ProvisioningEnded) and reports whether this call did it, so
// of any number of callers one is told so. Called inside a transaction, the
// mark stands only if that commits. It does not stamp updated_at or record an
// event: nothing in a sandbox event reports it.
func (s *Store) EndSandboxProvisioning(ctx context.Context, projectID, sandboxID string) (bool, error) {
	write, err := s.getWrite(ctx)
	if err != nil {
		return false, err
	}
	result := write.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ? AND provisioning_ended = ?", projectID, sandboxID, false).
		UpdateColumn("provisioning_ended", true)
	return result.RowsAffected > 0, result.Error
}

// SandboxStateCount is how many sandboxes are in one combination of the two
// state axes. RuntimeState is empty where no pool agent has reported one.
type SandboxStateCount struct {
	State        string
	RuntimeState string
	Count        int64
}

// CountSandboxesByState counts every project's sandboxes by state. It reads
// every row, as ListSandboxRefsBeingDeleted does: neither column is indexed
// (#1956).
func (s *Store) CountSandboxesByState(ctx context.Context) ([]SandboxStateCount, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var counts []SandboxStateCount
	err = read.Model(&model.Sandbox{}).
		Select("state, runtime_state, COUNT(*) AS count").
		Group("state, runtime_state").
		Scan(&counts).Error
	return counts, err
}

// UpdateSandboxAgentStatus writes the agent payload or reachability observation, pushed
// periodically by the hosting pool-agent (ADR 0030). It deliberately does not
// go through UpdateSandbox/WithGeneration: this is telemetry, not part of the
// desired/observed generation contract, so gating it on generation would make
// a benign polling write spuriously fail against unrelated concurrent
// desired-state reconciliation, and a whole-row Save from a stale in-memory
// struct would risk clobbering a column written concurrently by that same
// reconciliation. UpdateColumns rather than Updates, so it does not stamp
// updated_at either: this is a heartbeat on every running sandbox every poll
// interval, and nothing about it is a change to the resource.
// lastActiveAt, when non-nil, is the newest client access the report carried
// (an attach, a keystroke, or a client attached at observation); it only ever
// moves last_active_at forward, so a late or re-delivered report cannot walk
// real activity back.
//
// The program status and the last out-of-memory kill in it are what a sandbox
// event reports of them (ADR 26-12-01-242 §3), so the write is recorded like
// any other (ADR 26-10-29-316 §2): almost every report leaves those as they
// were, and records nothing.
func (s *Store) UpdateSandboxAgentStatus(ctx context.Context, projectID, sandboxID string, status model.RawJSON, observedAt time.Time, lastActiveAt *time.Time, poolID string, probeAt time.Time, unreachable string) error {
	columns := map[string]any{"agent_unreachable": nil}
	if !probeAt.IsZero() {
		columns["agent_probe_at"] = probeAt
	}
	if unreachable != "" {
		columns["agent_unreachable"] = unreachable
	} else {
		columns["agent_status"] = status
		columns["agent_status_observed_at"] = observedAt
		columns["agent_status_earlier_run"] = false
		if lastActiveAt != nil {
			columns["last_active_at"] = gorm.Expr(
				"CASE WHEN last_active_at IS NULL OR last_active_at < ? THEN ? ELSE last_active_at END",
				*lastActiveAt, *lastActiveAt)
		}
	}
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		query := tx.Model(&model.Sandbox{}).Where("project_id = ? AND id = ?", projectID, sandboxID)
		if poolID != "" {
			query = query.Where("pool_id = ?", poolID)
		}
		if !probeAt.IsZero() {
			query = query.Where("(agent_probe_at IS NULL OR agent_probe_at <= ?)", probeAt)
		}
		if unreachable != "" {
			query = query.Where("runtime_state = ?", model.SandboxRuntimeStateRunning)
		}
		result := query.UpdateColumns(columns)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		if unreachable != "" {
			txStore.sandboxChanged(sandboxID)
		} else {
			txStore.sandboxStatusChanged(sandboxID)
		}
		return nil
	})
}

// RecordSandboxTeardownError records why the current archive or repair is
// still pending. A newer generation already supersedes this report.
func (s *Store) RecordSandboxTeardownError(ctx context.Context, sandbox *model.Sandbox, generation int64, message string) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		result := tx.Model(&model.Sandbox{}).
			Where("project_id = ? AND id = ? AND generation = ? AND observed_generation < ?", sandbox.ProjectID, sandbox.ID, generation, generation).
			UpdateColumns(map[string]any{"teardown_error": message, "teardown_error_generation": generation})
		if result.Error == nil && result.RowsAffected != 0 {
			txStore.sandboxChanged(sandbox.ID)
		}
		return result.Error
	})
}

// RecordSandboxPoolWait records since when the create of generation has found
// its pool away and is being retried (model.Sandbox.PoolWaitSince), or, with
// since nil, clears it once a create lands. It records only the first time for
// a generation, so a retry never moves the start of the wait, and only while
// that generation is current. The generation alone guards it, not whether it
// is observed: an ensure that rebuilds a lost container runs on a generation
// already observed, and its wait must be capped as well. Like the teardown
// error it is outside the generation contract and records no event: nothing a
// sandbox event reports changes.
func (s *Store) RecordSandboxPoolWait(ctx context.Context, sandbox *model.Sandbox, generation int64, since *time.Time) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	query := write.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ? AND generation = ?", sandbox.ProjectID, sandbox.ID, generation)
	if since == nil {
		return query.Where("pool_wait_since IS NOT NULL").
			UpdateColumns(map[string]any{"pool_wait_since": nil, "pool_wait_generation": 0}).Error
	}
	return query.Where("(pool_wait_since IS NULL OR pool_wait_generation <> ?)", generation).
		UpdateColumns(map[string]any{"pool_wait_since": since.UTC(), "pool_wait_generation": generation}).Error
}

// sandboxStallColumns are the stall the reconciler records on a create or
// teardown the pool answered stalled (model.Sandbox.StallGeneration), which
// RecordSandboxStall alone writes and ClearSandboxStall clears: the reconcile
// that recorded one holds a copy of the row read before it did.
var sandboxStallColumns = []string{"stall_generation", "stalled_since", "stall_error", "stall_epoch"}

// RecordSandboxStall records that the create or teardown of generation was
// answered stalled with message, at at, and returns since when that
// generation has stalled (ADR 26-12-12-853 §4): the first stall in it, which
// no later one moves, while message replaces the last one's. Like
// RecordSandboxPoolWait it is keyed on the generation alone, not on whether
// it is observed, so a rebuild of a lost machine on an observed generation
// records it too. ok is false when generation is no longer the sandbox's:
// newer intent superseded it, and nothing is recorded. The stall's message
// is shown (model.Sandbox.RuntimeMessage), so the sandbox is noted for an
// event.
//
// sandbox is the caller's copy of the row, read before its operation ran,
// and nothing is recorded (ok false) once a landing or settle has ended a
// stall clock since (stall_epoch moved, ClearSandboxStall): another
// reconcile of the generation landed the operation, so a stall answered to
// this one is not the generation's, and recorded, its clock would outlive
// it: a later rebuild of the generation would find it already run out. The
// epoch is what tells it, since a rebuild of an observed generation lands
// writing nothing else that moves. The caller retries an unrecorded stall,
// and a later reconcile reads the row afresh.
func (s *Store) RecordSandboxStall(ctx context.Context, sandbox *model.Sandbox, generation int64, message string, at time.Time) (since time.Time, ok bool, err error) {
	err = s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		current := tx.Model(&model.Sandbox{}).Where("project_id = ? AND id = ? AND generation = ? AND stall_epoch = ?",
			sandbox.ProjectID, sandbox.ID, generation, sandbox.StallEpoch)
		result := current.Session(&gorm.Session{}).
			Where("stalled_since IS NOT NULL AND stall_generation = ?", generation).
			UpdateColumn("stall_error", message)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			result = current.Session(&gorm.Session{}).
				UpdateColumns(map[string]any{"stall_generation": generation, "stalled_since": at.UTC(), "stall_error": message})
			if result.Error != nil {
				return result.Error
			}
		}
		if result.RowsAffected == 0 {
			return nil
		}
		var row model.Sandbox
		if err := tx.Model(&model.Sandbox{}).Select("stalled_since").
			Where("project_id = ? AND id = ?", sandbox.ProjectID, sandbox.ID).Take(&row).Error; err != nil {
			return err
		}
		if row.StalledSince != nil {
			since, ok = row.StalledSince.UTC(), true
		}
		txStore.sandboxChanged(sandbox.ID)
		return nil
	})
	return since, ok, err
}

// ClearSandboxStall ends generation's stall clock, once a create of it
// lands or the reconciler settles or converges it (ADR 26-12-12-853 §4): it
// clears the stall recorded for generation, if any, and bumps stall_epoch
// whether or not one was, so a stall a racing reconcile answers after this
// is not recorded (RecordSandboxStall).
func (s *Store) ClearSandboxStall(ctx context.Context, sandbox *model.Sandbox, generation int64) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		row := tx.Model(&model.Sandbox{}).Where("project_id = ? AND id = ?", sandbox.ProjectID, sandbox.ID)
		if err := row.Session(&gorm.Session{}).UpdateColumn("stall_epoch", gorm.Expr("stall_epoch + 1")).Error; err != nil {
			return err
		}
		result := row.Session(&gorm.Session{}).
			Where("stall_generation = ? AND stalled_since IS NOT NULL", generation).
			UpdateColumns(map[string]any{"stall_generation": 0, "stalled_since": nil, "stall_error": nil})
		if result.Error == nil && result.RowsAffected != 0 {
			txStore.sandboxChanged(sandbox.ID)
		}
		return result.Error
	})
}

// UpdateSandboxMeta records the name, description and tags a sandbox reported
// holding at observedAt, on the sandbox's own clock (ADR 0136). It writes only
// when observedAt is newer than what is recorded, because two paths report
// them — the periodic status and the answer to a meta write — and a poll that
// read the file before a write must not undo that write by arriving after it.
// A report that loses that race is not an error: something newer is already
// recorded.
//
// Like UpdateSandboxAgentStatus it is an observation, so it neither goes
// through the generation contract nor stamps updated_at.
func (s *Store) UpdateSandboxMeta(ctx context.Context, projectID, sandboxID string, meta sandboxmeta.Meta, observedAt time.Time) error {
	tags := meta.Tags
	if tags == nil {
		tags = map[string]string{}
	}
	// Encoded here rather than left to the field's serializer, which a
	// column-map update does not apply.
	encoded, err := json.Marshal(tags)
	if err != nil {
		return err
	}
	var name, description any
	if meta.Name != "" {
		name = meta.Name
	}
	if meta.Description != "" {
		description = meta.Description
	}
	observedAt = observedAt.UTC()
	// The tags and the name are an event's (ADR 26-11-01-560 §2, ADR
	// 26-12-01-572 §2): a write that changes either records one, and the
	// batch's comparison makes a report that changes nothing record nothing.
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		result := tx.Model(&model.Sandbox{}).
			Where("project_id = ? AND id = ?", projectID, sandboxID).
			Where("meta_observed_at IS NULL OR meta_observed_at < ?", observedAt).
			UpdateColumns(map[string]any{
				"meta_name":        name,
				"description":      description,
				"tags":             string(encoded),
				"meta_observed_at": observedAt,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			txStore.sandboxChanged(sandboxID)
		}
		return nil
	})
}

// UpdateSandboxResources writes only the two resource columns, pushed
// periodically by the hosting pool agent (ADR 0071, resource accounting).
//
// Like UpdateSandboxAgentStatus above it deliberately bypasses
// UpdateSandbox/WithGeneration: this is telemetry, not part of the
// desired/observed generation contract, so gating it on generation would make
// a routine report fail against unrelated concurrent reconciliation, and a
// whole-row Save from a stale struct would risk clobbering a column that
// reconciliation is writing at the same moment.
//
// It deliberately does not touch last_active_at. Resource consumption is not
// evidence that a person touched the sandbox — a build or a runaway test loop
// burns CPU with nobody watching — and letting it move that column would keep
// an abandoned sandbox looking active for as long as something was spinning
// inside it.
func (s *Store) UpdateSandboxResources(ctx context.Context, projectID, sandboxID string, resources model.RawJSON, observedAt time.Time) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.WithContext(ctx).Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ?", projectID, sandboxID).
		UpdateColumns(map[string]any{
			"resources":             resources,
			"resources_observed_at": observedAt.UTC(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteSandbox(ctx context.Context, projectID, sandboxID string, options ...SandboxGetOption) error {
	var opts sandboxGetOptions
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}

	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockProject(tx, projectID); err != nil {
			return err
		}
		if err := txStore.clearSandboxChildrenTx(tx, projectID, sandboxID); err != nil {
			return err
		}
		// Locked before its bindings are deleted, so a binding being written
		// for it (CreateSecretBinding) either finds it gone or is deleted with
		// it.
		query := tx.Scopes(withSandboxEventReferences).Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ?", projectID)
		if opts.generation != nil {
			query = query.Where("generation = ?", *opts.generation)
		}
		sandbox, err := firstByID[model.Sandbox](query, "id", sandboxID)
		if err != nil {
			if opts.generation != nil && errors.Is(err, ErrNotFound) {
				return ErrGenerationConflict
			}
			return err
		}
		deleted, err := DeleteSecretBindingsForTargetTx(tx, projectID, model.SecretBindingTargetSandbox, sandbox.ID)
		if err != nil {
			return err
		}
		if opts.bindingsDeleted != nil {
			if err := opts.bindingsDeleted(txStore, tx, deleted); err != nil {
				return err
			}
		}
		if err := deleteSandboxSecretsTx(tx, projectID, sandboxID); err != nil {
			return err
		}
		if err := deleteSandboxHostTrustsTx(tx, sandbox.ID); err != nil {
			return err
		}
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxSuspendReceipt{}).Error; err != nil {
			return err
		}
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxInventory{}).Error; err != nil {
			return err
		}
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxSkills{}).Error; err != nil {
			return err
		}
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxSourceReset{}).Error; err != nil {
			return err
		}
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxSkillRevision{}).Error; err != nil {
			return err
		}
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxManagedSkills{}).Error; err != nil {
			return err
		}
		// The total before the rows it sums: a usage report holds the total's
		// row while it writes the others (RecordSandboxModelUsage).
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxModelUsageTotal{}).Error; err != nil {
			return err
		}
		if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxModelUsage{}).Error; err != nil {
			return err
		}
		if err := txStore.DenySandboxOpenRequestsTx(tx, projectID, sandbox.ID); err != nil {
			return err
		}
		txStore.sandboxDeleted(sandbox)
		return tx.Delete(sandbox).Error
	})
}

// DenySandboxOpenRequestsTx closes as denied by system every request waiting on
// a person that a sandbox's archive or delete leaves nothing to read: its
// secret requests, its host trust asks, its API access request, and the
// adoption requests it filed or that name it as the child. Either removes its runtime, so the agent that
// asked is gone, and an archived child cannot be adopted. Refresh requests are
// about the secret, not the sandbox, and stay open.
//
// It locks the project, then the sandbox row, before any request row. The
// project lock serializes it with filing every kind and with deciding API
// access and adoption requests, which take it first; a person's secret
// approval takes no project lock but locks the sandbox before it writes the
// request, so the sandbox, too, comes before the request here.
//
// It notes the sandbox and every other whose approvals it closed (ADR
// 26-12-02-358 §2), so it runs on the transaction's store. The sandboxes
// asking to adopt this one are noted too, and the event record locks them at
// commit; so they are locked here with the sandbox, in ID order, before
// anything is written (store/REVIEW.md).
func (s *Store) DenySandboxOpenRequestsTx(tx *gorm.DB, projectID, sandboxID string) error {
	if err := lockProject(tx, projectID); err != nil {
		return err
	}
	adopters, err := pendingAdoptersTx(tx, projectID, sandboxID)
	if err != nil {
		return err
	}
	var locked []model.Sandbox
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
		Where("project_id = ? AND (id = ? OR id IN ?)", projectID, sandboxID, adopters).
		Order("id ASC").Find(&locked).Error; err != nil {
		return err
	}
	if !slices.ContainsFunc(locked, func(sandbox model.Sandbox) bool { return sandbox.ID == sandboxID }) {
		return ErrNotFound
	}
	if err := denySandboxSecretRequestsTx(tx, projectID, sandboxID); err != nil {
		return err
	}
	if err := denySandboxHostTrustRequestsTx(tx, projectID, sandboxID); err != nil {
		return err
	}
	if err := denySandboxAPIAccessRequestsTx(tx, projectID, sandboxID); err != nil {
		return err
	}
	s.attentionChanged(sandboxID)
	return s.denySandboxAdoptionRequestsTx(tx, projectID, sandboxID)
}

// deleteSandboxSecretsTx removes a sandbox's secret assignments and the anonymous
// secrets that were created for them. Referenced (non-anonymous) secrets are left
// untouched.
func deleteSandboxSecretsTx(tx *gorm.DB, projectID, sandboxID string) error {
	var assignments []model.SandboxSecret
	if err := tx.Where("sandbox_id = ?", sandboxID).Find(&assignments).Error; err != nil {
		return err
	}
	if len(assignments) == 0 {
		return nil
	}
	secretIDs := make([]string, 0, len(assignments))
	for _, assignment := range assignments {
		secretIDs = append(secretIDs, assignment.SecretID)
	}
	if err := tx.Where("sandbox_id = ?", sandboxID).Delete(&model.SandboxSecret{}).Error; err != nil {
		return err
	}
	// Null the anonymous secrets' ciphertext before deleting them, as
	// DeleteSecret does, so the value is overwritten rather than only unlinked
	// with its row.
	if err := tx.Model(&model.Secret{}).
		Where("project_id = ? AND anonymous = ? AND id IN ?", projectID, true, secretIDs).
		Update("encrypted_value", nil).Error; err != nil {
		return err
	}
	// The plan windows observed for an anonymous secret go with it, as
	// DeleteSecret's do.
	if err := tx.Where("project_id = ? AND secret_id IN (?)", projectID,
		tx.Model(&model.Secret{}).Select("id").Where("project_id = ? AND anonymous = ? AND id IN ?", projectID, true, secretIDs)).
		Delete(&model.SecretPlanObservation{}).Error; err != nil {
		return err
	}
	return tx.Where("project_id = ? AND anonymous = ? AND id IN ?", projectID, true, secretIDs).
		Delete(&model.Secret{}).Error
}

func (s *Store) sealSandboxForWrite(ctx context.Context, sandbox *model.Sandbox) (*model.Sandbox, error) {
	if sandbox.ID == "" {
		if err := sandbox.BeforeCreate(nil); err != nil {
			return nil, err
		}
	}
	persisted := *sandbox
	ciphertext, err := s.keyring.SealForWrite(s.keyContext(ctx), encryption.SandboxSecretState(sandbox.ProjectID, sandbox.ID), sandbox.SecretState)
	if err != nil {
		return nil, fmt.Errorf("encrypt sandbox secret state: %w", err)
	}
	persisted.SecretState = ciphertext
	return &persisted, nil
}

// UpdateSandboxSecretState persists credential rotation from a power
// instruction independently of the sandbox spec and generation.
func (s *Store) UpdateSandboxSecretState(ctx context.Context, projectID, sandboxID string, state []byte) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	ciphertext, err := s.keyring.SealForWrite(s.keyContext(ctx), encryption.SandboxSecretState(projectID, sandboxID), state)
	if err != nil {
		return fmt.Errorf("encrypt sandbox secret state: %w", err)
	}
	result := write.Model(&model.Sandbox{}).Where("project_id = ? AND id = ?", projectID, sandboxID).
		UpdateColumn("secret_state", ciphertext)
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}

// OpenSandboxSecretState decrypts a sandbox's secret state for consumers that
// need to use it. It returns a copy and does not modify the model.
func (s *Store) OpenSandboxSecretState(ctx context.Context, sandbox *model.Sandbox) ([]byte, error) {
	if sandbox == nil || len(sandbox.SecretState) == 0 {
		return nil, nil
	}
	plaintext, err := s.keyring.Open(s.keyContext(ctx), encryption.SandboxSecretState(sandbox.ProjectID, sandbox.ID), sandbox.SecretState)
	if err != nil {
		return nil, fmt.Errorf("decrypt sandbox secret state: %w", err)
	}
	return plaintext, nil
}

// GetSandboxByName reads a project's sandbox by its name, which is unique in
// the project.
func (s *Store) GetSandboxByName(ctx context.Context, projectID, name string) (*model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rows []model.Sandbox
	if err := read.Where("project_id = ? AND name = ?", projectID, name).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	return &rows[0], nil
}

// SandboxNameTaken reports whether a sandbox already holds name in the project.
// It backs the readable conflict the API returns for a name a create or an
// import gives. The idx_sandbox_project_name unique index remains the
// authority — two concurrent creates can both pass this check — and
// CreateSandbox answers its loser with ErrSandboxNameTaken.
func (s *Store) SandboxNameTaken(ctx context.Context, projectID, name string) (bool, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return false, err
	}
	var count int64
	if err := read.Model(&model.Sandbox{}).
		Where("project_id = ? AND name = ?", projectID, name).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// ListPresentSandboxIDs lists the sandboxes of a project meant to exist —
// neither archived nor deleted, nor on the way to either — optionally narrowed
// to one pool and one harness config. These are the sandboxes an egress level
// change has to reach (ADR 26-10-01-032 §5); one archived since picks the
// policy up when it is recreated.
func (s *Store) ListPresentSandboxIDs(ctx context.Context, projectID, poolID, harnessConfigID string) ([]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.Model(&model.Sandbox{}).
		Where("project_id = ? AND desired_state = ?", projectID, model.DesiredStatePresent)
	if poolID != "" {
		query = query.Where("pool_id = ?", poolID)
	}
	if harnessConfigID != "" {
		query = query.Where("harness_config_id = ?", harnessConfigID)
	}
	var out []string
	err = query.Order("id ASC").Pluck("id", &out).Error
	return out, err
}

// ListSandboxIDsWithDueWake lists the present sandboxes on a pool whose
// scheduled wake is due at now: what a pool coming back ready marks for their
// power reconcile (ADR 26-11-15-829 §2).
func (s *Store) ListSandboxIDsWithDueWake(ctx context.Context, projectID, poolID string, now time.Time) ([]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	err = read.Model(&model.Sandbox{}).
		Where("project_id = ? AND pool_id = ? AND desired_state = ? AND wake_at IS NOT NULL AND wake_at <= ?", projectID, poolID, model.DesiredStatePresent, now.UTC()).
		Order("id ASC").Pluck("id", &out).Error
	return out, err
}

// CompleteSandboxSuspendTx moves the wake epoch exactly once for a successful
// freeze. Called under the pool's power lock before it releases that freeze to
// other instructions; a delayed or lost callback response is safe to resend.
func (s *Store) CompleteSandboxSuspendTx(ctx context.Context, tx *gorm.DB, projectID, sandboxID, requestID string, epoch int64) (bool, error) {
	var sb model.Sandbox
	if err := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ? AND id = ?", projectID, sandboxID).First(&sb).Error; err != nil {
		return false, mapNotFound(err)
	}
	receipt := model.SandboxSuspendReceipt{SandboxID: sandboxID, RequestID: requestID}
	result := tx.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	result = tx.WithContext(ctx).Model(&model.Sandbox{}).Where("project_id = ? AND id = ? AND wake_epoch = ?", projectID, sandboxID, epoch).UpdateColumns(map[string]any{"wake_at": nil, "wake_epoch": gorm.Expr("wake_epoch + 1"), "power_down": nil})
	if result.Error != nil {
		return false, result.Error
	}
	s.sandboxChanged(sandboxID)
	return result.RowsAffected > 0, nil
}

// MarkSandboxPinsStale is a metadata-only write. A digest sweep must not
// disturb a newer generation, an already-due upgrade, or a box that woke up.
func (s *Store) MarkSandboxPinsStale(ctx context.Context, sb *model.Sandbox) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Model(&model.Sandbox{}).
		Where("project_id = ? AND id = ? AND generation = ?", sb.ProjectID, sb.ID, sb.Generation).
		Where("desired_state = ? AND state = ? AND runtime_state = ? AND generation = observed_generation AND pin_refresh = ''",
			model.DesiredStatePresent, model.SandboxStateReady, model.SandboxRuntimeStateStopped).
		UpdateColumn("pin_refresh", model.SandboxPinsStale).Error
}

// ClearSandboxPinRefresh is called under the sandbox row lock by admission.
func (s *Store) ClearSandboxPinRefresh(ctx context.Context, projectID, id string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Model(&model.Sandbox{}).Where("project_id = ? AND id = ?", projectID, id).UpdateColumn("pin_refresh", "").Error
}

// RecordSandboxUpgradeProvenance is called by intent admission in its write
// transaction. Whole-row writes never own these columns.
func (s *Store) RecordSandboxUpgradeProvenance(ctx context.Context, projectID, id string, generation int64) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.WithContext(ctx).Model(&model.Sandbox{}).Where("project_id = ? AND id = ? AND generation = ?", projectID, id, generation).UpdateColumns(map[string]any{"upgrade_generation": generation, "pin_refresh": ""}).Error
}

// RecordSuccessfulSandboxCreate is monotonic and safe against stale row saves.
// It records completed create work, never inferred runtime power.
func (s *Store) RecordSuccessfulSandboxCreate(ctx context.Context, projectID, id string, generation int64) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.WithContext(ctx).Model(&model.Sandbox{}).Where("project_id = ? AND id = ? AND last_successful_create < ?", projectID, id, generation).UpdateColumn("last_successful_create", generation).Error
}
