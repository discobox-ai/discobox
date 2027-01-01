package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/server/internal/apperrors"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	appservice "github.com/discobox-ai/discobox/server/internal/service"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/x/id"
)

// testDefaultProjectID is a fixture project ID for tests that stub out the
// service layer instead of going through InitializeDefaults, which now
// generates a real ID at first boot rather than using a fixed one.
var testDefaultProjectID = id.NewString(id.PrefixProject)

type routerTestServices struct {
	mu             sync.Mutex
	user           model.User
	project        model.Project
	harnessConfigs map[string]model.HarnessConfig
	providers      map[string]model.SandboxProviderInstance
	pools          map[string]model.Pool
	sandboxes      map[string]model.Sandbox
	reports        map[string]model.SandboxReports
	sandboxLease   *services.HTTPClientLease
	sandboxScopes  []string
	sandboxUses    []services.SandboxUse
	// sandboxLeases counts the clients leased onto a sandbox, and notRunning
	// names each sandbox a request was refused for because it is not running.
	sandboxLeases int
	notRunning    []string
	// poolUnreachable makes the acquire for a running sandbox refuse a
	// stopped sandbox, as it does when the pool cannot be asked.
	poolUnreachable bool
	console         *stubPoolConsole
	consoleErr      error
	poolLog         *stubPoolLog
	importResult    *services.SandboxImportResult
	exportStream    io.ReadCloser
	poolLogErr      error
	// snapshotBuild answers the snapshot build routes: a log body, or an
	// exec that echoes, and what each was asked.
	snapshotBuildLog  string
	snapshotBuildErr  error
	snapshotBuildKey  string
	snapshotBuildLogs sandbox.SnapshotBuildLogOptions
	snapshotBuildExec sandbox.ConsoleOptions

	guestImageBuild    *sandbox.GuestImageBuild
	guestImageBuildErr error
}

func newRouterTestServices() *routerTestServices {
	now := time.Now().UTC()
	user := model.User{
		ID:        appservice.DefaultUserID,
		Email:     "local@example.com",
		Provider:  "local",
		Subject:   "local",
		CreatedAt: now,
		UpdatedAt: now,
	}
	project := model.Project{
		ID:          testDefaultProjectID,
		OwnerUserID: user.ID,
		Name:        "Default Project",
		Owner:       &user,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	return &routerTestServices{
		user:           user,
		project:        project,
		harnessConfigs: make(map[string]model.HarnessConfig),
		providers:      make(map[string]model.SandboxProviderInstance),
		sandboxes:      make(map[string]model.Sandbox),
	}
}

func (s *routerTestServices) ListProjects(context.Context) ([]model.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	project := s.projectWithSandboxes()
	return []model.Project{project}, nil
}

func (s *routerTestServices) GetProject(_ context.Context, projectID string) (*model.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	project := s.projectWithSandboxes()
	return &project, nil
}

func (s *routerTestServices) CreateProject(context.Context, services.CreateProjectBody) (*model.Project, error) {
	return nil, apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) UpdateProject(_ context.Context, projectID string, _ services.UpdateProjectBody) (*model.Project, error) {
	return s.GetProject(context.Background(), projectID)
}

func (s *routerTestServices) DeleteProject(_ context.Context, projectID string) error {
	if projectID != s.project.ID {
		return apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	return apperrors.NewStatusError(http.StatusConflict, "project is the default project")
}

func (s *routerTestServices) SetDefaultProject(_ context.Context, projectID string) (*model.Project, error) {
	return s.GetProject(context.Background(), projectID)
}

func (s *routerTestServices) ListProjectMembers(context.Context, string) ([]model.ProjectMember, error) {
	return nil, nil
}

func (s *routerTestServices) SetProjectMember(_ context.Context, projectID, userID, role string) (*model.ProjectMember, error) {
	return &model.ProjectMember{ProjectID: projectID, UserID: userID, Role: role}, nil
}

func (s *routerTestServices) RemoveProjectMember(context.Context, string, string) error {
	return nil
}

func (s *routerTestServices) ListJobs(_ context.Context, projectID string) ([]model.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	return nil, nil
}

func (s *routerTestServices) GetJob(_ context.Context, projectID, _ string) (*model.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	return nil, apperrors.NewStatusError(http.StatusNotFound, "job not found")
}

func (s *routerTestServices) ForceJob(_ context.Context, projectID, _ string) (*model.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	return nil, apperrors.NewStatusError(http.StatusNotFound, "job not found")
}

func (s *routerTestServices) UpgradeBasis(context.Context, string) (services.SandboxUpgradeBasis, error) {
	return services.SandboxUpgradeBasis{}, nil
}

func (s *routerTestServices) SandboxModelUsage(context.Context, ...string) (map[string]model.RawJSON, error) {
	return nil, nil
}

func (s *routerTestServices) SandboxReports(_ context.Context, sandboxID string) (model.SandboxReports, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reports[sandboxID], nil
}

func (s *routerTestServices) ListSandboxReports(context.Context, ...string) (map[string]model.SandboxReports, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reports, nil
}

func (s *routerTestServices) ListSandboxes(_ context.Context, projectID, sourceRoot string, _ []string, _ []sandboxmeta.Selector, _ string) ([]model.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	sandboxes := s.sortedSandboxes()
	if sourceRoot == "" {
		return sandboxes, nil
	}
	filtered := make([]model.Sandbox, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		if sandbox.Source.Root() == sourceRoot {
			filtered = append(filtered, sandbox)
		}
	}
	return filtered, nil
}

func (s *routerTestServices) CreateSandbox(_ context.Context, projectID string, input services.CreateSandboxBody) (*model.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	config := input.Config.Value

	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	harnessConfigID, err := s.resolveHarnessConfigID(config.HarnessConfigId, input.HarnessName)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	var source *model.GitSource
	if inputSource, ok := config.Source.Get(); ok {
		converted := services.GitSourceToModel(inputSource)
		source = &converted
	}
	user := services.SandboxUserToModel(config.User)
	sandboxID := id.NewString(id.PrefixProject)
	sandbox := model.Sandbox{
		ID:              sandboxID,
		ProjectID:       s.project.ID,
		CreatedByUserID: s.user.ID,
		PoolID:          input.PoolId.Or(""),
		// The real service draws a name for a create that gives none.
		Name:              config.Name.Or(sandboxID),
		Description:       services.OptStringPtr(config.Description),
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1},
		CreatedAt:         now,
		UpdatedAt:         now,
		CreatedBy:         &s.user,
		SandboxManifest: model.SandboxManifest{
			HarnessConfigID:      harnessConfigID,
			Model:                services.OptStringPtr(config.Model),
			ModelServiceTier:     services.OptStringPtr(config.ModelServiceTier),
			ModelReasoningLevel:  services.OptStringPtr(config.ModelReasoningLevel),
			Prompt:               config.Prompt,
			Source:               source,
			SourceCodeReferences: stubSourceCodeReferences(config.SourceCodeReferences),
			UserName:             user.Name,
			UserUID:              user.UID,
			UserGID:              user.GID,
			UserGroupName:        user.GroupName,
			UserAdditionalGroups: user.AdditionalGroups,
			HomeDirectory:        user.HomeDirectory,
		},
	}
	s.sandboxes[sandbox.ID] = sandbox
	return &sandbox, nil
}

func (s *routerTestServices) GetSandbox(_ context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sandbox, err := s.getSandbox(projectID, sandboxID)
	if err != nil {
		return nil, err
	}
	return &sandbox, nil
}

func (s *routerTestServices) AcquireSandboxHTTPClient(_ context.Context, projectID, sandboxID string, scopes []string, use services.SandboxUse) (*services.HTTPClientLease, *model.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sandboxUses = append(s.sandboxUses, use)

	sandbox, err := s.getSandbox(projectID, sandboxID)
	if err != nil {
		return nil, nil, err
	}
	s.sandboxScopes = append([]string(nil), scopes...)
	s.sandboxLeases++
	return s.sandboxLease, &sandbox, nil
}

// AcquireRunningSandboxHTTPClient leases like AcquireSandboxHTTPClient, and
// refuses with sandbox.ErrNotRunning when the test says the pool is
// unreachable under a stopped sandbox, as the service does.
func (s *routerTestServices) AcquireRunningSandboxHTTPClient(ctx context.Context, projectID, sandboxID string, scopes []string, use services.SandboxUse) (*services.HTTPClientLease, *model.Sandbox, error) {
	s.mu.Lock()
	sandboxModel, err := s.getSandbox(projectID, sandboxID)
	unreachable := s.poolUnreachable
	s.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	if unreachable && sandboxModel.RuntimeState == model.SandboxRuntimeStateStopped {
		return nil, &sandboxModel, apperrors.StatusError{Status: http.StatusConflict, Message: "discobox is stopped, and its pool is not reachable", Cause: sandbox.ErrNotRunning}
	}
	return s.AcquireSandboxHTTPClient(ctx, projectID, sandboxID, scopes, use)
}

func (s *routerTestServices) SandboxNotRunning(_ context.Context, _, sandboxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notRunning = append(s.notRunning, sandboxID)
	return apperrors.NewStatusError(http.StatusConflict, "discobox "+sandboxID+" is not running")
}

func (s *routerTestServices) SandboxProcesses(_ context.Context, projectID, sandboxID string) (*apimodel.SandboxProcesses, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getSandbox(projectID, sandboxID); err != nil {
		return nil, err
	}
	return &apimodel.SandboxProcesses{SandboxId: sandboxID, Processes: []apimodel.ProcessConsumption{}}, nil
}

func (s *routerTestServices) PoolSnapshots(context.Context, string, string) (*apimodel.PoolSnapshots, error) {
	return &apimodel.PoolSnapshots{Held: []apimodel.PoolSnapshot{}, Building: []apimodel.PoolSnapshotBuild{}, Failed: []apimodel.PoolSnapshotFailure{}}, nil
}

func (s *routerTestServices) PoolProcesses(context.Context, string, string) (*apimodel.ListPoolProcessesBody, error) {
	return &apimodel.ListPoolProcessesBody{Sandboxes: []apimodel.SandboxProcesses{}}, nil
}

func (s *routerTestServices) UpdateSandbox(_ context.Context, projectID, sandboxID string, input services.UpdateSandboxBody) (*model.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sandbox, err := s.getSandbox(projectID, sandboxID)
	if err != nil {
		return nil, err
	}

	if config, ok := input.Config.Get(); ok {
		if name, ok := config.Name.Get(); ok {
			sandbox.Name = name
		}
	}
	sandbox.UpdatedAt = time.Now().UTC()
	s.sandboxes[sandbox.ID] = sandbox
	return &sandbox, nil
}

// DeleteSandbox archives: the row survives with desired state archived, which
// is what lets unarchive and the retention purge find it again (ADR 0022 §2).
func (s *routerTestServices) DeleteSandbox(_ context.Context, projectID, sandboxID string) (services.SandboxArchive, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sandbox, err := s.getSandbox(projectID, sandboxID)
	if err != nil {
		return services.SandboxArchive{}, err
	}
	sandbox.DesiredState = model.DesiredStateArchived
	sandbox.SetState(model.SandboxStateArchived)
	return services.SandboxArchive{Retention: 24 * time.Hour, PurgeAt: sandbox.StateChangedAt.Add(24 * time.Hour)}, nil
}

func (s *routerTestServices) UnarchiveSandbox(_ context.Context, projectID, sandboxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sandbox, err := s.getSandbox(projectID, sandboxID)
	if err != nil {
		return err
	}
	if sandbox.DesiredState != model.DesiredStateArchived {
		return apperrors.NewStatusError(http.StatusConflict, "sandbox is not archived")
	}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.SetState(model.SandboxStateReady)
	return nil
}

func (s *routerTestServices) ProtectSandbox(_ context.Context, projectID, sandboxID string) error {
	return s.setProtected(projectID, sandboxID, true)
}

func (s *routerTestServices) UnprotectSandbox(_ context.Context, projectID, sandboxID string) error {
	return s.setProtected(projectID, sandboxID, false)
}

func (s *routerTestServices) setProtected(projectID, sandboxID string, protected bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.getSandbox(projectID, sandboxID); err != nil {
		return err
	}
	sandbox := s.sandboxes[sandboxID]
	sandbox.Protected = protected
	s.sandboxes[sandboxID] = sandbox
	return nil
}

func (s *routerTestServices) PurgeSandbox(_ context.Context, projectID, sandboxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.getSandbox(projectID, sandboxID); err != nil {
		return err
	}
	delete(s.sandboxes, sandboxID)
	return nil
}

func (s *routerTestServices) StartSandbox(_ context.Context, projectID, sandboxID string, _ services.StartSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) StopSandbox(_ context.Context, projectID, sandboxID string, _ services.StopSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) RestartSandbox(_ context.Context, projectID, sandboxID string, _ services.RestartSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) SuspendSandbox(_ context.Context, projectID, sandboxID string, _ services.SuspendSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) RepairSandbox(_ context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) UpgradeSandbox(_ context.Context, projectID, sandboxID string, _ services.UpgradeSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) CompleteSandboxSourcePush(_ context.Context, projectID, sandboxID string, _ services.CompleteSandboxSourcePushBody) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) UpdateSandboxMeta(_ context.Context, projectID, sandboxID string, _ services.UpdateSandboxMetaBody) (*model.Sandbox, error) {
	return s.instructSandbox(projectID, sandboxID)
}

func (s *routerTestServices) ReconcileSandbox(_ context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sandbox, err := s.getSandbox(projectID, sandboxID)
	if err != nil {
		return nil, err
	}
	return &sandbox, nil
}

func (s *routerTestServices) AssignSandboxHarnessSecrets(_ context.Context, projectID, sandboxID, _ string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getSandbox(projectID, sandboxID); err != nil {
		return nil, err
	}
	return map[string]string{}, nil
}

func (s *routerTestServices) ListHarnessSignInStates(_ context.Context, projectID string, query services.HarnessSignInStatesQuery) ([]services.HarnessSignIn, bool, error) {
	config, err := s.harnessConfig(projectID, query.Harness)
	if err != nil {
		return nil, false, err
	}
	return []services.HarnessSignIn{services.JudgeHarnessSignIn(config, query.Variables)}, true, nil
}

func (s *routerTestServices) SignInHarnessConfig(_ context.Context, projectID, configID string, _ services.HarnessSignInBody) (*model.HarnessConfig, error) {
	return s.harnessConfig(projectID, configID)
}

func (s *routerTestServices) SignOutHarnessConfig(_ context.Context, projectID, configID, _ string) (*model.HarnessConfig, error) {
	return s.harnessConfig(projectID, configID)
}

// harnessConfig is the stub's config, or the not-found a service answers.
func (s *routerTestServices) harnessConfig(projectID, configID string) (*model.HarnessConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	config, ok := s.harnessConfigs[configID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	return &config, nil
}

func (s *routerTestServices) ResetHarnessConfig(_ context.Context, projectID, configID string, includeOverrides bool) (*model.HarnessConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	config, ok := s.harnessConfigs[configID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	if includeOverrides {
		config.FileOverrides, config.EnvOverrides = []model.HarnessConfigFile{}, nil
	}
	s.harnessConfigs[configID] = config
	return &config, nil
}

func (s *routerTestServices) RefreshHarnessConfigImage(_ context.Context, projectID, configID string) (*model.HarnessConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	config, ok := s.harnessConfigs[configID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	return &config, nil
}

func (s *routerTestServices) EnsureHarnessAvailable(_ context.Context, projectID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	if len(s.harnessConfigs) == 0 {
		return fmt.Errorf("project %s has no harness to run", projectID)
	}
	return nil
}

func (s *routerTestServices) ListHarnessConfigs(_ context.Context, projectID string) ([]model.HarnessConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	configs := make([]model.HarnessConfig, 0, len(s.harnessConfigs))
	for _, config := range s.harnessConfigs {
		configs = append(configs, config)
	}
	slices.SortFunc(configs, func(a, b model.HarnessConfig) int {
		if a.CreatedAt.Before(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.After(b.CreatedAt) {
			return 1
		}
		return 0
	})
	return configs, nil
}

func (s *routerTestServices) CreateHarnessConfig(_ context.Context, projectID string, input services.CreateHarnessConfigBody) (*model.HarnessConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	name := strings.TrimSpace(input.Name.Or(""))
	runCommand := []string{"test-harness"}
	now := time.Now().UTC()
	config := model.HarnessConfig{ID: id.NewString(id.PrefixHarnessConfig), ProjectID: projectID, Name: name, RunCommand: runCommand, CreatedAt: now, UpdatedAt: now}
	s.harnessConfigs[config.ID] = config
	if s.project.DefaultHarnessConfigID == "" {
		s.project.DefaultHarnessConfigID = config.ID
	}
	return &config, nil
}

func (s *routerTestServices) GetHarnessConfig(_ context.Context, projectID, configID string) (*model.HarnessConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	config, ok := s.harnessConfigs[configID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	return &config, nil
}

func (s *routerTestServices) UpdateHarnessConfig(_ context.Context, projectID, configID string, input services.UpdateHarnessConfigBody) (*model.HarnessConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	config, ok := s.harnessConfigs[configID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	if name, ok := input.Name.Get(); ok {
		config.Name = name
	}
	config.UpdatedAt = time.Now().UTC()
	s.harnessConfigs[config.ID] = config
	return &config, nil
}

func (s *routerTestServices) SetDefaultHarnessConfig(_ context.Context, projectID, configID string) (*model.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	if _, ok := s.harnessConfigs[configID]; !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	s.project.DefaultHarnessConfigID = configID
	project := s.projectWithSandboxes()
	return &project, nil
}

func (s *routerTestServices) UnsetDefaultHarnessConfig(_ context.Context, projectID, configID string) (*model.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	if _, ok := s.harnessConfigs[configID]; !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	if s.project.DefaultHarnessConfigID != configID {
		return nil, apperrors.NewStatusError(http.StatusConflict, "harness config is not the project default")
	}
	s.project.DefaultHarnessConfigID = ""
	project := s.projectWithSandboxes()
	return &project, nil
}

func (s *routerTestServices) DeleteHarnessConfig(_ context.Context, projectID, configID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	if _, ok := s.harnessConfigs[configID]; !ok {
		return apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	delete(s.harnessConfigs, configID)
	if s.project.DefaultHarnessConfigID == configID {
		s.project.DefaultHarnessConfigID = ""
	}
	return nil
}

func (s *routerTestServices) ListSandboxProviderCatalogItems(context.Context) ([]services.SandboxProviderCatalogItem, error) {
	return []services.SandboxProviderCatalogItem{{ID: "docker", Name: "Docker"}}, nil
}

func (s *routerTestServices) ListSandboxProviderInstances(_ context.Context, projectID string) ([]model.SandboxProviderInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	return s.sortedProviders(), nil
}

func (s *routerTestServices) CreateSandboxProviderInstance(_ context.Context, projectID string, input services.CreateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	now := time.Now().UTC()
	provider := model.SandboxProviderInstance{ID: id.NewString(id.PrefixSandboxProvider), ProjectID: projectID, Type: input.Type, Name: input.Name, Config: model.RawJSON(services.RawMessage(input.Config)), CreatedAt: now, UpdatedAt: now}
	s.providers[provider.ID] = provider
	return &provider, nil
}

func (s *routerTestServices) ListPools(_ context.Context, projectID string) ([]model.Pool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	pools := make([]model.Pool, 0, len(s.pools))
	for _, pool := range s.pools {
		pools = append(pools, pool)
	}
	return pools, nil
}

func (s *routerTestServices) CreatePool(_ context.Context, projectID string, input services.CreatePoolBody) (*model.Pool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	now := time.Now().UTC()
	pool := model.Pool{ID: id.NewString(id.PrefixPool), ProjectID: projectID, CreatedAt: now, UpdatedAt: now, PoolManifest: model.PoolManifest{Name: input.Name, ProviderInstanceID: input.ProviderInstanceId}}
	if s.pools == nil {
		s.pools = map[string]model.Pool{}
	}
	s.pools[pool.ID] = pool
	return &pool, nil
}

func (s *routerTestServices) GetPool(_ context.Context, projectID, poolID string) (*model.Pool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	pool, ok := s.pools[poolID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "pool not found")
	}
	return &pool, nil
}

func (s *routerTestServices) UpdatePool(_ context.Context, projectID, poolID string, input services.UpdatePoolBody) (*model.Pool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	pool, ok := s.pools[poolID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "pool not found")
	}
	if name, ok := input.Name.Get(); ok {
		pool.Name = name
	}
	s.pools[poolID] = pool
	return &pool, nil
}

func (s *routerTestServices) DeletePool(_ context.Context, projectID, poolID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	if _, ok := s.pools[poolID]; !ok {
		return apperrors.NewStatusError(http.StatusNotFound, "pool not found")
	}
	delete(s.pools, poolID)
	return nil
}

func (s *routerTestServices) GetSandboxProviderInstance(_ context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	provider, ok := s.providers[providerID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "provider instance not found")
	}
	return &provider, nil
}

func (s *routerTestServices) UpdateSandboxProviderInstance(_ context.Context, projectID, providerID string, input services.UpdateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	provider, ok := s.providers[providerID]
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "provider instance not found")
	}
	if name, ok := input.Name.Get(); ok {
		provider.Name = name
	}
	if len(input.Config) > 0 {
		provider.Config = model.RawJSON(services.RawMessage(input.Config))
	}
	if disabled, ok := input.Disabled.Get(); ok {
		provider.Disabled = disabled
	}
	provider.UpdatedAt = time.Now().UTC()
	s.providers[provider.ID] = provider
	return &provider, nil
}

func (s *routerTestServices) DeleteSandboxProviderInstance(_ context.Context, projectID, providerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	if _, ok := s.providers[providerID]; !ok {
		return apperrors.NewStatusError(http.StatusNotFound, "provider instance not found")
	}
	delete(s.providers, providerID)
	return nil
}

// CheckSandboxProviderInstance answers every instance it has as one the
// server cannot reach, which is a 200 with that outcome, not an error.
func (s *routerTestServices) CheckSandboxProviderInstance(_ context.Context, projectID, providerID string) (*services.ProviderCheck, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	if _, ok := s.providers[providerID]; !ok {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "provider instance not found")
	}
	return &services.ProviderCheck{
		Outcome:   serverapi.ProviderCheckOutcomeUnreachable,
		Message:   services.OptString{Value: "dial tcp: connect: network is unreachable", Set: true},
		CheckedAt: time.Now().UTC(),
	}, nil
}

func (s *routerTestServices) ReconcilePool(_ context.Context, projectID, poolID string) (*model.Pool, error) {
	return s.GetPool(context.Background(), projectID, poolID)
}

func (s *routerTestServices) ResolveDriverKey(context.Context, string, string, string) (string, error) {
	return "", apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) ListSOCKSAudit(context.Context, string, services.SOCKSAuditFilter) (*services.SOCKSAuditResult, error) {
	return nil, apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) ListDNSAudit(context.Context, string, services.DNSAuditFilter) (*services.DNSAuditResult, error) {
	return nil, apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) ListHTTPAudit(context.Context, string, services.HTTPAuditFilter) (*services.HTTPAuditResult, error) {
	return nil, apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) OpenPoolPprof(context.Context, string, string, string, string, int) (*sandbox.PoolProfile, error) {
	return nil, apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) OpenHTTPAuditArtifact(context.Context, string, string, string, auditid.ExchangeID, string) (*sandbox.HTTPAuditArtifact, error) {
	return nil, apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) GetHTTPAudit(context.Context, string, string, string, auditid.ExchangeID) (*services.PoolHTTPAuditExchangeDetail, error) {
	return nil, apperrors.NewStatusError(http.StatusNotImplemented, "not implemented")
}

func (s *routerTestServices) ClearPoolCache(_ context.Context, projectID, poolID string) ([]string, error) {
	if _, err := s.GetPool(context.Background(), projectID, poolID); err != nil {
		return nil, err
	}
	return []string{}, nil
}

// OpenPoolConsole hands out the stub console the test installed, so the console
// route can be exercised without a provider or a Docker daemon.
func (s *routerTestServices) OpenPoolConsole(_ context.Context, projectID, poolID string, opts sandbox.ConsoleOptions) (sandbox.Stream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.consoleErr != nil {
		return nil, s.consoleErr
	}
	if s.console == nil {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "pool not found")
	}
	s.console.projectID = projectID
	s.console.poolID = poolID
	s.console.openOpts = opts
	return s.console, nil
}

// BuildPoolGuestImage hands out the stub build the test installed, so the guest
// image route can be exercised with no pool, no Docker, and no BuildKit.
func (s *routerTestServices) BuildPoolGuestImage(_ context.Context, _, _ string, _ sandbox.GuestImageBuildOptions) (*sandbox.GuestImageBuild, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guestImageBuildErr != nil {
		return nil, s.guestImageBuildErr
	}
	if s.guestImageBuild == nil {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "pool not found")
	}
	return s.guestImageBuild, nil
}

// OpenPoolLogs hands out the stub log stream the test installed, so the logs
// route can be exercised without a provider or a pool host.
func (s *routerTestServices) OpenPoolLogs(_ context.Context, projectID, poolID string, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.poolLogErr != nil {
		return nil, s.poolLogErr
	}
	if s.poolLog == nil {
		return nil, apperrors.NewStatusError(http.StatusNotFound, "pool not found")
	}
	s.poolLog.projectID = projectID
	s.poolLog.poolID = poolID
	s.poolLog.openOpts = opts
	return &sandbox.PoolLogStream{Source: s.poolLog.source, ReadCloser: s.poolLog}, nil
}

// OpenSnapshotBuildLogs answers with the stub build log, recording what was
// asked.
func (s *routerTestServices) OpenSnapshotBuildLogs(_ context.Context, _, _, key string, opts sandbox.SnapshotBuildLogOptions) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshotBuildErr != nil {
		return nil, s.snapshotBuildErr
	}
	s.snapshotBuildKey, s.snapshotBuildLogs = key, opts
	return io.NopCloser(strings.NewReader(s.snapshotBuildLog)), nil
}

// DialSnapshotBuildExec answers with a connection that echoes each frame,
// recording what was asked.
func (s *routerTestServices) DialSnapshotBuildExec(_ context.Context, _, _, key string, opts sandbox.ConsoleOptions) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshotBuildErr != nil {
		return nil, s.snapshotBuildErr
	}
	s.snapshotBuildKey, s.snapshotBuildExec = key, opts
	near, far := net.Pipe()
	go func() { _, _ = io.Copy(far, far) }()
	return near, nil
}

func (s *routerTestServices) SetDefaultPool(ctx context.Context, projectID, poolID string) (*model.Project, error) {
	if _, err := s.GetPool(ctx, projectID, poolID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.project.DefaultPoolID = poolID
	s.mu.Unlock()
	return s.GetProject(ctx, projectID)
}

func (s *routerTestServices) UnsetDefaultPool(ctx context.Context, projectID, poolID string) (*model.Project, error) {
	if _, err := s.GetPool(ctx, projectID, poolID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.project.DefaultPoolID != poolID {
		s.mu.Unlock()
		return nil, apperrors.NewStatusError(http.StatusConflict, "pool is not the project default")
	}
	s.project.DefaultPoolID = ""
	s.mu.Unlock()
	return s.GetProject(ctx, projectID)
}

func (s *routerTestServices) UpdatePoolStatus(context.Context, string, services.UpdatePoolStatusBody) (*model.Pool, error) {
	return &model.Pool{}, nil
}

func (s *routerTestServices) ReportPoolSandboxStates(context.Context, string, services.ReportPoolSandboxStatesBody) error {
	return nil
}

func (s *routerTestServices) MintSandboxAgentStatusTokens(context.Context, string, services.MintSandboxAgentStatusTokensBody) (*services.MintSandboxAgentStatusTokensResponseBody, error) {
	return &services.MintSandboxAgentStatusTokensResponseBody{}, nil
}

func (s *routerTestServices) ReportPoolResources(context.Context, string, services.ReportPoolResourcesBody) error {
	return nil
}

func (s *routerTestServices) ListPoolHeldSandboxes(context.Context, string) ([]string, error) {
	return nil, nil
}

func (s *routerTestServices) ReportSandboxAgentStatus(context.Context, string, time.Time, services.ReportSandboxAgentStatusBody) error {
	return nil
}

// instructSandbox stands in for forwarding a power instruction to the pool
// agent. It writes no state, because the real one does not: what became of the
// instruction arrives later on the agent's reporting channel (ADR 0017 §9).
func (s *routerTestServices) instructSandbox(projectID, sandboxID string) (*model.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sandbox, err := s.getSandbox(projectID, sandboxID)
	if err != nil {
		return nil, err
	}
	return &sandbox, nil
}

func (s *routerTestServices) getSandbox(projectID, sandboxID string) (model.Sandbox, error) {
	if projectID != s.project.ID {
		return model.Sandbox{}, apperrors.NewStatusError(http.StatusNotFound, "project not found")
	}
	sandbox, ok := s.sandboxes[sandboxID]
	if !ok {
		return model.Sandbox{}, apperrors.NewStatusError(http.StatusNotFound, "sandbox not found")
	}
	sandbox.CreatedBy = &s.user
	return sandbox, nil
}

func (s *routerTestServices) resolveHarnessConfigID(harnessConfigID, harnessName services.OptString) (*string, error) {
	if id, ok := harnessConfigID.Get(); ok && id != "" {
		if _, ok := s.harnessConfigs[id]; !ok {
			return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
		}
		return &id, nil
	}
	name, ok := harnessName.Get()
	if ok && strings.TrimSpace(name) != "" {
		for _, config := range s.harnessConfigs {
			if config.Name == strings.TrimSpace(name) {
				id := config.ID
				return &id, nil
			}
		}
		return nil, apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
	}
	return nil, nil
}

func stubSourceCodeReferences(input services.OptSandboxCreateConfigSourceCodeReferences) model.SourceCodeReferences {
	refs, ok := input.Get()
	if !ok {
		return nil
	}
	return services.SourceCodeReferencesToModel(refs)
}

func (s *routerTestServices) projectWithSandboxes() model.Project {
	project := s.project
	project.Owner = &s.user
	project.HarnessConfigs = make([]model.HarnessConfig, 0, len(s.harnessConfigs))
	for _, config := range s.harnessConfigs {
		project.HarnessConfigs = append(project.HarnessConfigs, config)
	}
	project.SandboxProviderInstances = s.sortedProviders()
	project.Sandboxes = s.sortedSandboxes()
	return project
}

func (s *routerTestServices) sortedProviders() []model.SandboxProviderInstance {
	providers := make([]model.SandboxProviderInstance, 0, len(s.providers))
	for _, provider := range s.providers {
		providers = append(providers, provider)
	}
	slices.SortFunc(providers, func(a, b model.SandboxProviderInstance) int {
		if a.CreatedAt.Before(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.After(b.CreatedAt) {
			return 1
		}
		return 0
	})
	return providers
}

func (s *routerTestServices) sortedSandboxes() []model.Sandbox {
	sandboxes := make([]model.Sandbox, 0, len(s.sandboxes))
	for _, sandbox := range s.sandboxes {
		sandbox.CreatedBy = &s.user
		sandboxes = append(sandboxes, sandbox)
	}
	slices.SortFunc(sandboxes, func(a, b model.Sandbox) int {
		if a.CreatedAt.Before(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.After(b.CreatedAt) {
			return 1
		}
		return 0
	})
	return sandboxes
}

func (s *routerTestServices) ExportSandbox(context.Context, string, string) (io.ReadCloser, error) {
	if s.exportStream == nil {
		return nil, errors.New("not implemented")
	}
	return s.exportStream, nil
}

func (s *routerTestServices) ImportSandbox(context.Context, string, io.Reader, services.SandboxImportOptions) (*services.SandboxImportResult, error) {
	if s.importResult == nil {
		return nil, errors.New("not implemented")
	}
	return s.importResult, nil
}

func (s *routerTestServices) OpenSandboxEvents(context.Context, string, *int64) (services.SandboxEventStream, error) {
	return nil, errors.New("not implemented")
}

func (s *routerTestServices) PullSandboxSource(context.Context, string, string, string, services.PullSandboxSourceBody) (*model.Sandbox, *sourcecache.Refresh, error) {
	panic("not implemented")
}

func (s *routerTestServices) AuthorizePoolSandboxStart(context.Context, string, string, int64) error {
	return nil
}

func (s *routerTestServices) CompletePoolSandboxSuspend(context.Context, string, string, string, int64) error {
	return nil
}

func (s *routerTestServices) GetSandboxSkills(context.Context, string, string) (model.SandboxManagedSkills, error) {
	return model.SandboxManagedSkills{}, nil
}

func (s *routerTestServices) MutateSandboxSkills(context.Context, string, string, sandboxconfig.SkillMutation) (model.SandboxManagedSkills, error) {
	return model.SandboxManagedSkills{}, nil
}

func (s *routerTestServices) GetPoolSandboxRuntimeIntent(context.Context, string, string, int64) (*sandboxconfig.PublishedSandboxRuntime, error) {
	return &sandboxconfig.PublishedSandboxRuntime{}, nil
}

func (*routerTestServices) GetSandboxSourceReset(context.Context, string, string, string) (model.SandboxSourceReset, error) {
	return model.SandboxSourceReset{}, nil
}
func (*routerTestServices) PostSandboxSourceReset(context.Context, string, string, string, int64, string) (model.SandboxSourceReset, error) {
	return model.SandboxSourceReset{}, nil
}
