// Package projects owns the Project resource: the ownership and membership
// boundary every other resource is scoped to. A project is also the unit a
// user switches between, so exactly one of a user's projects carries the
// default flag that `/api/projects/default` resolves.
package projects

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
	"gorm.io/gorm"
)

// ProviderInstances, Pools, and HarnessConfigs are the writes project creation
// delegates when it copies configuration. Copying goes through the owning
// service rather than the store so each resource's create-time behavior still
// runs: provider config validation and instance resolution, pool reconcile
// scheduling, and built-in harness seeding against current images.
type ProviderInstances interface {
	CreateSandboxProviderInstance(ctx context.Context, projectID string, input services.CreateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error)
	// HasSandboxProviderType reports whether this server has the provider
	// type: a row of a retired type (a vm row its upgrade disabled, ADR
	// 26-11-11-080 §8) is kept, but nothing can be made of it.
	HasSandboxProviderType(providerType string) bool
	// CopyDefaultProviderInstance gives a project a copy of an instance the
	// operator marked default.
	CopyDefaultProviderInstance(ctx context.Context, source model.SandboxProviderInstance, projectID string) (*model.SandboxProviderInstance, error)
	// ApplyConfiguredProvidersTx keeps the server configuration file's
	// providers on the project its default entry names, which moves with the
	// default project, in the transaction that moves it, and refuses the
	// move when they conflict with what the new default holds (ADR
	// 26-12-21-261 §7).
	ApplyConfiguredProvidersTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB) error
	// ConfiguredProjectsTx lists the projects that apply locks besides the
	// default project, for the move to lock first, in ID order.
	ConfiguredProjectsTx(ctx context.Context, txStore *store.Store) ([]string, error)
}

type Pools interface {
	CreatePool(ctx context.Context, projectID string, input services.CreatePoolBody) (*model.Pool, error)
}

type HarnessConfigs interface {
	SeedBuiltIns(ctx context.Context, projectID string) error
}

// Sandboxes converges the project's discoboxes onto a changed egress level
// (ADR 26-10-01-032 §5), in the transaction that changes it.
type Sandboxes interface {
	MarkProxyPolicyChangedTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, poolID, harnessConfigID string) error
}

// Gateways keeps the server configuration file's gateways on the project its
// default entry names, which moves with the default project, in the
// transaction that moves it (ADR 26-10-17-271 §4).
type Gateways interface {
	ApplyConfiguredGatewaysTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB) error
	// ConfiguredProjectsTx lists the projects that apply locks besides the
	// default project, for the move to lock first, in ID order.
	ConfiguredProjectsTx(ctx context.Context, txStore *store.Store) ([]string, error)
}

type Service struct {
	store     *store.Store
	providers ProviderInstances
	pools     Pools
	harnesses HarnessConfigs
	sandboxes Sandboxes
	gateways  Gateways
	// rolesChanged asks what people hold open to be checked again now.
	rolesChanged func()
}

func NewService(store *store.Store, providers ProviderInstances, pools Pools, harnesses HarnessConfigs, sandboxes Sandboxes, gateways Gateways, rolesChanged func()) *Service {
	return &Service{store: store, providers: providers, pools: pools, harnesses: harnesses, sandboxes: sandboxes, gateways: gateways, rolesChanged: rolesChanged}
}

func (s *Service) ListProjects(ctx context.Context) ([]model.Project, error) {
	// A person discobot vouches for is in whichever projects discobot says;
	// discobox keeps no membership for them (ADR 26-10-07-005 §2), so the
	// list is every project and discobot shows each person theirs.
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Asserted() {
		return s.store.ListProjects(ctx)
	}
	// A person sees the projects they hold a role in; the operator, and every
	// other caller this route admits, sees every project (ADR 26-12-14-049
	// §5).
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypePerson {
		return s.store.ListProjectsForUser(ctx, principal.UserID)
	}
	return s.store.ListProjects(ctx)
}

func (s *Service) GetProject(ctx context.Context, projectID string) (*model.Project, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	return project, nil
}

// CreateProject creates a project owned by the calling user and seeds it. The
// built-in harnesses are always seeded, exactly as they are for the default
// project, so a new project starts with the same harness catalog. Everything
// else is opt-in through the copy inputs; see copy.go.
func (s *Service) CreateProject(ctx context.Context, input services.CreateProjectBody) (*model.Project, error) {
	principal, ok := auth.PrincipalFromContext(ctx)
	person := ok && principal.Type == auth.PrincipalTypePerson
	userID := principal.UserID
	if !person {
		var err error
		if userID, err = auth.UserID(ctx); err != nil {
			return nil, apperrors.NewStatusError(http.StatusForbidden, "creating a project requires a user")
		}
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "project name is required")
	}
	if err := s.requireFreeName(ctx, userID, name); err != nil {
		return nil, err
	}
	plan, err := s.resolveCopyPlan(ctx, userID, input)
	if err != nil {
		return nil, err
	}

	project := &model.Project{
		ID:          id.NewString(id.PrefixProject),
		OwnerUserID: userID,
		Name:        name,
	}
	if err := s.store.CreateProject(ctx, project); err != nil {
		return nil, err
	}
	// A person discobot vouches for is a member of whatever discobot says, so
	// no member row is written for them (ADR 26-10-07-005 §2); they own the
	// project, and are in it once discobot asserts it.
	if !principal.Asserted() {
		if _, err := s.store.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{
			ProjectID: project.ID,
			UserID:    userID,
			Role:      model.ProjectRoleAdmin,
		}); err != nil {
			return nil, s.abandon(ctx, project.ID, err)
		}
	}
	if err := s.harnesses.SeedBuiltIns(ctx, project.ID); err != nil {
		return nil, s.abandon(ctx, project.ID, err)
	}
	var warnings []string
	if person {
		if warnings, err = s.copyDefaultProviders(ctx, project.ID); err != nil {
			return nil, s.abandon(ctx, project.ID, err)
		}
	}
	if err := s.copyInto(ctx, project, plan); err != nil {
		return nil, err
	}
	created, err := s.GetProject(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	created.Warnings = warnings
	return created, nil
}

// copyDefaultProviders gives a person's new project a copy of each provider
// instance the operator marked default (ADR 26-12-14-049 §6). One that cannot
// be copied is skipped and named in the answer: the project is still theirs,
// and the operator can add it later.
func (s *Service) copyDefaultProviders(ctx context.Context, projectID string) ([]string, error) {
	defaults, err := s.store.ListDefaultSandboxProviderInstances(ctx)
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, source := range defaults {
		if _, err := s.providers.CopyDefaultProviderInstance(ctx, source, projectID); err != nil {
			// Why it failed may name the operator's endpoints, so the person
			// is told which and the log says why.
			slog.WarnContext(ctx, "a default provider was not copied into a new project", "projectId", projectID, "provider", source.ID, "error", err)
			warnings = append(warnings, fmt.Sprintf("the default provider %q was not copied; ask the server's operator", source.Name))
		}
	}
	return warnings, nil
}

// UpdateProject edits a project's own settings — its name, how long its
// archived sandboxes are kept, whether its stopped sandboxes follow their
// harness image, its egress level, and whether saving harness changes was explained.
// Membership and ownership are not editable here; they are their own resource.
func (s *Service) UpdateProject(ctx context.Context, projectID string, input services.UpdateProjectBody) (*model.Project, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	if name, ok := input.Name.Get(); ok {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "project name is required")
		}
		if name != project.Name {
			if err := s.requireFreeName(ctx, project.OwnerUserID, name); err != nil {
				return nil, err
			}
			project.Name = name
		}
	}
	if retention, ok := input.ArchiveRetentionSeconds.Get(); ok {
		if retention < 0 {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "archive retention cannot be negative")
		}
		// Zero is meaningful rather than absent: it restores the server default,
		// which the project then tracks as it changes (ADR 0022 §4).
		project.ArchiveRetentionSeconds = retention
	}
	if policy, ok := input.SandboxUpgradePolicy.Get(); ok {
		// Empty is meaningful rather than absent, exactly as zero is for
		// retention above: it restores the server default, which the project
		// then tracks as it changes (ADR 0082 §3).
		value := strings.TrimSpace(string(policy))
		if value != "" && value != model.SandboxUpgradePolicyAutomatic && value != model.SandboxUpgradePolicyManual {
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				"sandbox upgrade policy must be \"automatic\" or \"manual\"")
		}
		project.SandboxUpgradePolicy = value
	}
	if explained, ok := input.HarnessChangesExplained.Get(); ok {
		// Settable both ways: the console sets it once it has
		// explained saving harness changes, and clearing it explains again.
		project.HarnessChangesExplained = explained
	}
	egressChanged := false
	if level, ok := input.Egress.Get(); ok {
		if project.Egress, err = services.EgressPolicyToModel(level); err != nil {
			return nil, err
		}
		egressChanged = true
	}
	if err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if err := txStore.UpsertProject(ctx, project); err != nil {
			return err
		}
		if !egressChanged {
			return nil
		}
		// Its own write: no whole-row save of a project writes the level, so a
		// writer that loaded the row earlier cannot save it back
		// (store.SetProjectEgress).
		if err := txStore.SetProjectEgress(ctx, projectID, project.Egress); err != nil {
			return err
		}
		return s.sandboxes.MarkProxyPolicyChangedTx(ctx, txStore, txDB, projectID, "", "")
	}); err != nil {
		return nil, err
	}
	return s.GetProject(ctx, projectID)
}

// DeleteProject removes an empty project. Sandboxes and pools own runtime that
// has to be torn down through their own reconcilers, so a project holding
// either is refused rather than cascaded; the default project is refused too,
// since `--project default` and every unqualified request resolve through it.
func (s *Service) DeleteProject(ctx context.Context, projectID string) error {
	err := s.store.DeleteProject(ctx, projectID)
	if errors.Is(err, store.ErrInUse) {
		return apperrors.NewStatusError(http.StatusConflict, err.Error())
	}
	return apperrors.NotFound(err, "project not found")
}

// SetDefaultProject moves the calling user's default-project flag. There is no
// unset: the flag is what `/api/projects/default` resolves, so a user always has
// exactly one default.
func (s *Service) SetDefaultProject(ctx context.Context, projectID string) (*model.Project, error) {
	userID, err := auth.UserID(ctx)
	if err != nil {
		// A person has none: the default is a flag on the project, not on
		// them (ADR 26-12-14-049 §7).
		return nil, apperrors.NewStatusError(http.StatusForbidden, "setting the default project requires the operator")
	}
	// For a person discobot vouches for, "default" is the project their
	// assertion names, and the flag is a column every member of the project
	// shares: setting it would give the project's other members a second
	// default and leave one nobody can delete.
	if principal, _ := auth.PrincipalFromContext(ctx); principal.Asserted() {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "a discobot assertion's default project is the one it names; it is not set here")
	}
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	// The operator's default project stays one they are a member of: the
	// server finds it through their membership when it starts.
	role, err := s.store.ProjectRole(ctx, projectID, userID)
	if err != nil {
		return nil, err
	}
	if role == "" {
		return nil, apperrors.NewStatusError(http.StatusConflict, "you are not a member of that project; add yourself to it before making it the default")
	}
	var project *model.Project
	err = s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		// Every project the two applies lock is locked with the old and new
		// default, in ID order, before the move writes either: a startup
		// apply on another server takes them in that order, and any other
		// order deadlocks with it on PostgreSQL.
		gatewayProjects, err := s.gateways.ConfiguredProjectsTx(ctx, txStore)
		if err != nil {
			return err
		}
		providerProjects, err := s.providers.ConfiguredProjectsTx(ctx, txStore)
		if err != nil {
			return err
		}
		if project, err = txStore.SetDefaultProjectForUser(ctx, userID, projectID, append(gatewayProjects, providerProjects...)); err != nil {
			return apperrors.NotFound(err, "project not found")
		}
		if err := s.gateways.ApplyConfiguredGatewaysTx(ctx, txStore, txDB); err != nil {
			return err
		}
		return s.providers.ApplyConfiguredProvidersTx(ctx, txStore, txDB)
	})
	if err != nil {
		return nil, err
	}
	return project, nil
}

// requireFreeName keeps a user's project names unique. Name is the only handle
// a project has besides its ID, and the CLI resolves it, so two projects
// sharing one would make every name-based selection ambiguous.
func (s *Service) requireFreeName(ctx context.Context, ownerUserID, name string) error {
	if err := services.CheckName("project", name); err != nil {
		return err
	}
	_, err := s.store.GetProjectByOwnerAndName(ctx, ownerUserID, name)
	switch {
	case err == nil:
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("project %q already exists", name))
	case errors.Is(err, store.ErrNotFound):
		return nil
	default:
		return err
	}
}

// abandon removes a project whose seeding failed before any runtime was
// created, so a failed create does not leave a half-built project behind. The
// original error is what the caller sees.
func (s *Service) abandon(ctx context.Context, projectID string, cause error) error {
	if err := s.store.DeleteProject(ctx, projectID); err != nil {
		return errors.Join(cause, fmt.Errorf("roll back project %s: %w", projectID, err))
	}
	return cause
}
