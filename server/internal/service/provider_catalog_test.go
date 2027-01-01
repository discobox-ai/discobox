package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/sourcecache"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/service"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport"
	providerdocker "github.com/discobox-ai/discobox/server/providers/docker"
	"github.com/discobox-ai/discobox/server/providers/libkrun"
	"github.com/discobox-ai/x/id"
	"github.com/discobox-ai/x/shorttmp"
)

// reconcileSandbox mirrors the reconcile engine's entry: load the LATEST
// sandbox state, then converge it.
func reconcileSandbox(ctx context.Context, t *testing.T, svc *service.Service, executor *sandboxes.SandboxReconciler, projectID, sandboxID string) error {
	t.Helper()
	current, err := svc.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		t.Fatalf("get sandbox for reconcile: %v", err)
	}
	_, err = executor.ReconcileSandbox(ctx, current)
	return err
}

func TestSandboxReconcileExecutorDelegatesToProvider(t *testing.T) {
	ctx := context.Background()
	svc, _, st, projectID := newSandboxTestService(t, nil)
	provider := &recordingSandboxProvider{}
	svc.RegisterSandboxProvider("recording", provider)
	if got := svc.DefaultSandboxProviderName(); got != "recording" {
		t.Fatalf("default provider = %q, want recording", got)
	}
	providerInstance, err := svc.CreateSandboxProviderInstance(ctx, projectID, services.CreateSandboxProviderInstanceBody{
		Type: "recording",
		Name: "recording",
	})
	if err != nil {
		t.Fatalf("create recording provider instance: %v", err)
	}
	executor := svc.NewSandboxReconciler()

	sourceURL := mustParseURL(t, "https://example.com/repo.git")
	poolID := createPoolForInstance(ctx, t, svc, projectID, providerInstance.ID)
	// Declared as its agent would: a create naming no user waits for it.
	if _, _, err := st.UpdatePoolStatus(ctx, poolID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	sb, err := svc.CreateSandbox(ctx, projectID, services.CreateSandboxBody{
		HarnessName: serverapi.NewOptString(bundleHarnessConfig(ctx, t, st, projectID)),
		PoolId:      serverapi.NewOptString(poolID),
		Config: serverapi.NewOptSandboxCreateConfig(serverapi.SandboxCreateConfig{
			Name: serverapi.NewOptString("sandbox-1"),
			Source: serverapi.NewOptGitSource(serverapi.GitSource{
				Kind: serverapi.GitSourceKindGit,
				URL:  serverapi.NewOptURI(sourceURL),
				Checkout: serverapi.NewOptGitSourceCheckout(serverapi.GitSourceCheckout{
					RefName: serverapi.NewOptString("main"),
					Commit:  serverapi.NewOptString(parkedCommit),
				}),
			}),
		}),
	})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	// Its client delivered the source while the sandbox was being made, and
	// said so before the sandbox could park: it never does (ADR 26-10-10-545
	// §3).
	if _, err := svc.CompleteSandboxSourcePush(ctx, projectID, sb.ID,
		services.CompleteSandboxSourcePushBody{Sources: map[string]string{"primary": parkedCommit}}); err != nil {
		t.Fatalf("report the source delivered before the sandbox is provisioned: %v", err)
	}
	if sb, err = svc.GetSandbox(ctx, projectID, sb.ID); err != nil {
		t.Fatal(err)
	}
	sb.SecretState = []byte("initial")
	sb.ProviderState = []byte(`{"existing":true}`)
	if err := reconcileSandbox(ctx, t, svc, executor, sb.ProjectID, sb.ID); err != nil {
		t.Fatalf("reconcile start: %v", err)
	}
	// Bringing a brand-new sandbox up is part of creating it, not a separate
	// start: the runtime is told to start what it builds (ADR 0017 §13).
	if provider.createCalls != 1 || !provider.createOptions.Start {
		t.Fatalf("create calls = %d, asked to start = %v, want 1 and true",
			provider.createCalls, provider.createOptions.Start)
	}
	if provider.createRef.ProjectID != projectID || provider.createOptions.Source == nil || provider.createOptions.Source.URL == nil || *provider.createOptions.Source.URL != "https://example.com/repo.git" || provider.createOptions.Source.Checkout == nil || provider.createOptions.Source.Checkout.RefName == nil || *provider.createOptions.Source.Checkout.RefName != "main" {
		t.Fatalf("create ref/options = %#v %#v", provider.createRef, provider.createOptions)
	}
	sb, err = svc.GetSandbox(ctx, projectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox after start: %v", err)
	}
	// Create is the only runtime call in this flow now, so it is create's
	// rotated secret state that persists.
	if string(sb.SecretState) != "created" {
		t.Fatalf("secret state after create = %q, want created", string(sb.SecretState))
	}
	if len(sb.ProviderState) == 0 {
		t.Fatal("expected provider state to be set from provider sandbox")
	}
	if sb.LastActiveAt == nil {
		t.Fatal("expected last active time")
	}
	sb, err = svc.StopSandbox(ctx, projectID, sb.ID, services.StopSandboxBody{})
	if err != nil {
		t.Fatalf("stop sandbox: %v", err)
	}
	// The stop reaches the provider directly; there is no reconcile behind it,
	// because power is not orchestrated (ADR 0017 §9).
	if provider.stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", provider.stopCalls)
	}
	sb, err = svc.GetSandbox(ctx, projectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox after stop: %v", err)
	}
	if string(sb.SecretState) != "stopped" {
		t.Fatalf("secret state after stop = %q, want stopped", string(sb.SecretState))
	}

	// Delete archives: the provider is asked to drop the runtime and keep the
	// data, and the row survives so the sandbox can be restored (ADR 0022 §2).
	if _, err := svc.DeleteSandbox(ctx, projectID, sb.ID); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}
	sb, err = svc.GetSandbox(ctx, projectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox after archive intent: %v", err)
	}
	if err := reconcileSandbox(ctx, t, svc, executor, sb.ProjectID, sb.ID); err != nil {
		t.Fatalf("reconcile archive: %v", err)
	}
	if provider.archiveCalls != 1 {
		t.Fatalf("archive calls = %d, want 1", provider.archiveCalls)
	}
	if provider.removeCalls != 0 {
		t.Fatalf("archive removed the data: remove calls = %d, want 0", provider.removeCalls)
	}
	sb, err = svc.GetSandbox(ctx, projectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox after archive = %v, want it retained", err)
	}
	if sb.State != model.SandboxStateArchived {
		t.Fatalf("state after archive = %q, want archived", sb.State)
	}

	// Purge is what destroys it, and only returns once the provider confirms.
	if err := svc.PurgeSandbox(ctx, projectID, sb.ID); err != nil {
		t.Fatalf("purge sandbox: %v", err)
	}
	if provider.removeCalls != 1 {
		t.Fatalf("remove calls = %d, want 1", provider.removeCalls)
	}
	_, err = svc.GetSandbox(ctx, projectID, sb.ID)
	if !isNotFoundStatus(err) {
		t.Fatalf("get sandbox after purge = %v, want not found", err)
	}
}

func TestCreateSandboxAcceptsUnknownPool(t *testing.T) {
	ctx := context.Background()
	svc, _, st, projectID := newSandboxTestService(t, nil)
	harnessSlug := bundleHarnessConfig(ctx, t, st, projectID)
	svc.RegisterSandboxProvider("recording", &recordingSandboxProvider{})
	instance, err := svc.CreateSandboxProviderInstance(ctx, projectID, services.CreateSandboxProviderInstanceBody{Type: "recording", Name: "recording"})
	if err != nil {
		t.Fatal(err)
	}
	poolID := createPoolForInstance(ctx, t, svc, projectID, instance.ID)
	if _, _, err := st.UpdatePoolStatus(ctx, poolID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.BeginPoolHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	sb, err := svc.CreateSandbox(ctx, projectID, services.CreateSandboxBody{
		HarnessName: serverapi.NewOptString(harnessSlug), PoolId: serverapi.NewOptString(poolID),
		Config: serverapi.NewOptSandboxCreateConfig(serverapi.SandboxCreateConfig{Name: serverapi.NewOptString("waiting-for-pool")}),
	})
	if err != nil {
		t.Fatalf("create rejected unknown pool: %v", err)
	}
	if sb.PoolID != poolID || sb.State != model.SandboxStatePending || sb.Converged() {
		t.Fatalf("create did not persist pending intent on the chosen pool: %+v", sb)
	}
	view, err := services.SandboxToAPI(context.Background(), sb, model.SandboxReports{}, nil, services.SandboxUpgradeBasis{})
	if err != nil {
		t.Fatal(err)
	}
	if view.PoolId.Or("") != poolID {
		t.Fatal("response lost the pool assignment")
	}
}

func TestSandboxReconcileExecutorInjectsAddress(t *testing.T) {
	ctx := context.Background()
	appStore, projectID := newProviderCatalogTestStore(t)
	provider := &recordingSandboxProvider{}
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(provider), sandboxes.WithServerPeerID("d1-server"))
	if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "prov-trust", ProjectID: projectID, Type: "recording", Name: "recording"}); err != nil {
		t.Fatalf("create provider instance: %v", err)
	}
	if err := appStore.CreatePool(ctx, &model.Pool{ID: "pool-trust", ProjectID: projectID, PoolManifest: model.PoolManifest{Name: "pool-trust", ProviderInstanceID: "prov-trust"}}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	sb := &model.Sandbox{
		ID:                "sandbox-1",
		ProjectID:         projectID,
		PoolID:            "pool-trust",
		CreatedByUserID:   service.DefaultUserID,
		Name:              "sandbox-1",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending},
	}
	sb.IncrementGeneration()
	if err := appStore.CreateSandbox(ctx, sb); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if _, err := executor.ReconcileSandbox(ctx, sb); err != nil {
		t.Fatalf("reconcile start: %v", err)
	}
	if got := provider.createOptions.Env["DISCOBOX_ADDRESS"]; got != "discobox://d1-server/sandbox-1" {
		t.Fatalf("address env = %q, want discobox://d1-server/sandbox-1", got)
	}
}

// newProviderCatalogTestStore builds a store and seeds the default identity
// and project via InitializeDefaults, without installing the built-in
// provider, so callers control provider/pool setup themselves.
func newProviderCatalogTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
	})
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	appStore := store.New(db.Write, db.Read)
	svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir()})
	project, err := svc.InitializeDefaults(ctx, service.DefaultUserID, service.WithoutDefaultProviderInstallation())
	if err != nil {
		t.Fatalf("initialize defaults: %v", err)
	}
	return appStore, project.ID
}

func TestServiceSandboxProviderCatalog(t *testing.T) {
	svc, _, _, _ := newSandboxTestService(t, nil)
	provider := &recordingSandboxProvider{}
	svc.RegisterSandboxProvider("recording", provider)
	svc.RegisterSandboxProviderDefinition("planned", sandboxes.ProviderDefinition{Name: "Planned"})

	names := svc.ListSandboxProviderNames()
	if len(names) != 1 || names[0] != "recording" {
		t.Fatalf("provider names = %#v, want [recording]", names)
	}
	if got := svc.DefaultSandboxProviderName(); got != "recording" {
		t.Fatalf("default provider = %q, want recording", got)
	}
	statuses := svc.ListSandboxProviderStatuses()
	if _, ok := statuses["recording"]; !ok {
		t.Fatalf("statuses = %#v, want recording", statuses)
	}
	catalog := svc.ListSandboxProviderCatalog()
	hasLibkrun := false
	hasDocker := false
	for _, item := range catalog {
		switch item.ID {
		case "libkrun":
			hasLibkrun = true
		case "docker":
			hasDocker = true
		}
	}
	if !hasLibkrun || !hasDocker {
		t.Fatalf("catalog = %#v, want libkrun and docker", catalog)
	}
}

func TestCreateSandboxProviderInstanceAllowsMissingName(t *testing.T) {
	ctx := context.Background()
	svc, _, _, projectID := newSandboxTestService(t, nil)
	svc.RegisterSandboxProvider("recording", &recordingSandboxProvider{})

	provider, err := svc.CreateSandboxProviderInstance(ctx, projectID, services.CreateSandboxProviderInstanceBody{
		Type: "recording",
	})
	if err != nil {
		t.Fatalf("create provider without name: %v", err)
	}
	if provider.Name != "" {
		t.Fatalf("provider name = %q, want empty", provider.Name)
	}
}

func TestInitializeDefaultsInstallsDefaultProviderOnce(t *testing.T) {
	useDefaultDockerPing(t)
	// Make the host runtime unavailable regardless of the test host's KVM.
	t.Setenv("PATH", t.TempDir())
	ctx := context.Background()
	appStore, projectID := newProviderCatalogTestStore(t)
	var warnings []string
	svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir(), StartupWarning: func(warning string) {
		warnings = append(warnings, warning)
	}})

	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults: %v", err)
	}
	providers, err := svc.ListSandboxProviderInstances(ctx, projectID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(providers) != 1 {
		t.Fatalf("providers len = %d, want 1", len(providers))
	}
	if !id.IsGenerated(providers[0].ID) {
		t.Fatalf("provider = %#v, want generated id", providers[0])
	}
	defaultProviderID := providers[0].ID
	if runtime.GOOS == "linux" {
		if providers[0].Type != "docker" || providers[0].Disabled {
			t.Fatalf("linux provider = %#v, want enabled docker", providers[0])
		}
		assertDefaultDockerProviderConfig(t, providers[0].Config, "")
		if len(warnings) != 1 || !strings.Contains(warnings[0], "without a VM isolation boundary") {
			t.Fatalf("warnings = %q, want one Docker isolation warning", warnings)
		}
	}
	if _, err := appStore.GetServerState(ctx, "defaults.default_sandbox_provider.installed"); err != nil {
		t.Fatalf("get install state: %v", err)
	}

	// The default pool is seeded exactly once and the project points at it.
	pools, err := svc.ListPools(ctx, projectID)
	if err != nil {
		t.Fatalf("list pools: %v", err)
	}
	if len(pools) != 1 {
		t.Fatalf("pools len = %d, want 1", len(pools))
	}
	pool := pools[0]
	if pool.ProviderInstanceID != defaultProviderID || !id.IsGenerated(pool.ID) {
		t.Fatalf("default pool = %#v, want generated pool on the default provider", pool)
	}
	project, err := appStore.GetProject(ctx, projectID)
	if err != nil {
		t.Fatalf("get default project: %v", err)
	}
	if project.DefaultPoolID != pool.ID {
		t.Fatalf("project default pool = %q, want %q", project.DefaultPoolID, pool.ID)
	}

	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults again: %v", err)
	}
	pools, err = svc.ListPools(ctx, projectID)
	if err != nil {
		t.Fatalf("list pools: %v", err)
	}
	if len(pools) != 1 {
		t.Fatalf("pools len = %d, want 1 after re-init", len(pools))
	}

	// Deleting the default pool is a normal, permanent user action: a later
	// restart (another InitializeDefaults call) must not recreate it.
	if err := appStore.DeletePool(ctx, projectID, pool.ID); err != nil {
		t.Fatalf("delete default pool: %v", err)
	}
	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults after pool delete: %v", err)
	}
	pools, err = svc.ListPools(ctx, projectID)
	if err != nil {
		t.Fatalf("list pools after delete: %v", err)
	}
	if len(pools) != 0 {
		t.Fatalf("pools len = %d after delete + re-init, want 0 (deleted pool must not be recreated)", len(pools))
	}

	// The provider is likewise not protected once it has no pools, and is not
	// recreated on restart either.
	if err := svc.DeleteSandboxProviderInstance(ctx, projectID, defaultProviderID); err != nil {
		t.Fatalf("delete default provider: %v", err)
	}
	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults after provider delete: %v", err)
	}
	providers, err = svc.ListSandboxProviderInstances(ctx, projectID)
	if err != nil {
		t.Fatalf("list providers after delete: %v", err)
	}
	if len(providers) != 0 {
		t.Fatalf("providers len = %d after delete + re-init, want 0 (deleted provider must not be recreated)", len(providers))
	}
	if runtime.GOOS == "linux" && len(warnings) != 1 {
		t.Fatalf("warnings = %q, want no repeated warning after seeding", warnings)
	}
}

// A server that ran without installing its default provider writes no
// installed marker, so a later boot that installs it meets a project its users
// have set up: the install takes a free pool name rather than failing on
// "Default", and leaves the default pool they chose as the default.
func TestInitializeDefaultsInstallsLateIntoAProjectAlreadySetUp(t *testing.T) {
	useDefaultDockerPing(t)
	t.Setenv("PATH", t.TempDir())
	if runtime.GOOS != "linux" {
		t.Skip("default docker provider is installed on linux")
	}
	ctx := context.Background()
	// The store comes from a boot that skipped the install.
	appStore, projectID := newProviderCatalogTestStore(t)
	if _, err := appStore.GetServerState(ctx, "defaults.default_sandbox_provider.installed"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("install state after a boot without the install: err = %v, want not found", err)
	}
	installDefaultSandboxProviderInstance(ctx, t, appStore, projectID, id.NewString(id.PrefixSandboxProvider), "recording")
	project, err := appStore.GetProject(ctx, projectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	chosenDefault := project.DefaultPoolID

	svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir()})
	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults with the install: %v", err)
	}
	if _, err := appStore.GetServerState(ctx, "defaults.default_sandbox_provider.installed"); err != nil {
		t.Fatalf("get install state: %v", err)
	}
	pools, err := appStore.ListPools(ctx, projectID)
	if err != nil {
		t.Fatalf("list pools: %v", err)
	}
	var names []string
	for _, pool := range pools {
		names = append(names, pool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"Default", "Default 2"}) {
		t.Fatalf("pool names = %q, want the user's Default and the installed Default 2", names)
	}
	project, err = appStore.GetProject(ctx, projectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if project.DefaultPoolID != chosenDefault {
		t.Fatalf("project default pool = %q, want the user's %q kept", project.DefaultPoolID, chosenDefault)
	}
}

// A provider the configuration file keeps holds its name. A later boot that
// installs the default provider into that project, because the install was
// off before, takes the next free name rather than failing every start.
func TestInitializeDefaultsInstallsBesideAConfigManagedProviderOfItsName(t *testing.T) {
	useDefaultDockerPing(t)
	t.Setenv("PATH", t.TempDir())
	if runtime.GOOS != "linux" {
		t.Skip("default docker provider is installed on linux")
	}
	ctx := context.Background()
	appStore, projectID := newProviderCatalogTestStore(t)
	// Every name the install picks on linux, so whichever it picks here is
	// already the file's.
	for _, name := range []string{"libkrun", "Docker"} {
		if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{
			ProjectID: projectID,
			Type:      "docker",
			Name:      name,
			Config:    []byte(`{}`),
			ManagedBy: model.ProviderManagedByConfig,
		}); err != nil {
			t.Fatalf("create the file's %s: %v", name, err)
		}
	}

	svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir()})
	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults with the install: %v", err)
	}
	providers, err := appStore.ListSandboxProviderInstances(ctx, projectID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	var installed []string
	for _, provider := range providers {
		if provider.ManagedBy == model.ProviderManagedByAPI {
			installed = append(installed, provider.Name)
		}
	}
	if len(installed) != 1 || (installed[0] != "libkrun 2" && installed[0] != "Docker 2") {
		t.Fatalf("installed providers = %q, want one named after a free name", installed)
	}
}

// Seeding happens once; afterward the provider instance belongs to the user.
// The server must never rewrite its config on a later boot, not even to restore
// a key the user removed.
func TestInitializeDefaultsLeavesEditedDefaultProviderConfigAlone(t *testing.T) {
	useDefaultDockerPing(t)
	t.Setenv("PATH", t.TempDir())
	if runtime.GOOS != "linux" {
		t.Skip("default docker provider is installed on linux")
	}

	ctx := context.Background()
	appStore, projectID := newProviderCatalogTestStore(t)
	svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir()})

	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults: %v", err)
	}
	providerID := defaultProviderID(ctx, t, appStore, projectID)
	provider, err := appStore.GetSandboxProviderInstance(ctx, projectID, providerID)
	if err != nil {
		t.Fatalf("get default provider: %v", err)
	}
	edited := []byte(`{"agentPort":3999}`)
	provider.Config = edited
	if err := appStore.UpdateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("edit default provider config: %v", err)
	}

	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults after config edit: %v", err)
	}
	provider, err = appStore.GetSandboxProviderInstance(ctx, projectID, providerID)
	if err != nil {
		t.Fatalf("get default provider after re-init: %v", err)
	}
	if string(provider.Config) != string(edited) {
		t.Fatalf("config = %s, want the user's edit %s preserved", provider.Config, edited)
	}
}

// defaultProviderID returns the ID of the (single) provider instance seeded
// for the project, since InitializeDefaults does not use a fixed ID.
func defaultProviderID(ctx context.Context, t *testing.T, appStore *store.Store, projectID string) string {
	t.Helper()
	providers, err := appStore.ListSandboxProviderInstances(ctx, projectID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(providers) != 1 {
		t.Fatalf("providers len = %d, want 1", len(providers))
	}
	return providers[0].ID
}

func TestInitializeDefaultsDoesNotPersistDefaultDockerProviderImageFromEnv(t *testing.T) {
	useDefaultDockerPing(t)
	if runtime.GOOS != "linux" {
		t.Skip("default docker provider is installed on linux")
	}
	t.Setenv("DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE", "discobox-sandbox-base:test")

	ctx := context.Background()
	appStore, projectID := newProviderCatalogTestStore(t)
	svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir()})

	if _, err := svc.InitializeDefaults(ctx, service.DefaultUserID); err != nil {
		t.Fatalf("initialize defaults: %v", err)
	}
	providerID := defaultProviderID(ctx, t, appStore, projectID)
	provider, err := appStore.GetSandboxProviderInstance(ctx, projectID, providerID)
	if err != nil {
		t.Fatalf("get default provider: %v", err)
	}
	assertDefaultDockerProviderConfig(t, provider.Config, "")
}

// createPoolForInstance creates a pool bound to the provider instance so a
// sandbox can be scheduled into it (sandboxes bind to pools, not providers).
func createPoolForInstance(ctx context.Context, t *testing.T, svc *service.Service, projectID, providerInstanceID string) string {
	t.Helper()
	pool, err := svc.CreatePool(ctx, projectID, services.CreatePoolBody{
		Name:               "pool-" + providerInstanceID,
		ProviderInstanceId: providerInstanceID,
	})
	if err != nil {
		t.Fatalf("create pool for %s: %v", providerInstanceID, err)
	}
	return pool.ID
}

func assertDefaultDockerProviderConfig(t *testing.T, data []byte, expectedImage string) {
	t.Helper()
	var cfg struct {
		Image            string   `json:"sandboxBaseImage"`
		AgentPort        int      `json:"agentPort"`
		BindDockerSocket string   `json:"bindDockerSocket"`
		HostMounts       []string `json:"hostMounts"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("decode provider config %s: %v", data, err)
	}
	if cfg.Image != expectedImage {
		t.Fatalf("config image = %q, want %q", cfg.Image, expectedImage)
	}
	if cfg.AgentPort != providerdocker.DefaultAgentPort() {
		t.Fatalf("config agentPort = %d, want %d", cfg.AgentPort, providerdocker.DefaultAgentPort())
	}
	if cfg.BindDockerSocket != "/var/run/docker.sock" {
		t.Fatalf("bindDockerSocket = %q, want /var/run/docker.sock", cfg.BindDockerSocket)
	}
	expectedHostMounts := existingDefaultHostMounts(t)
	if len(cfg.HostMounts) != len(expectedHostMounts) {
		t.Fatalf("hostMounts = %#v, want %#v", cfg.HostMounts, expectedHostMounts)
	}
	for i, expected := range expectedHostMounts {
		if cfg.HostMounts[i] != expected {
			t.Fatalf("hostMounts[%d] = %#v, want %q", i, cfg.HostMounts[i], expected)
		}
	}
}

func existingDefaultHostMounts(t *testing.T) []string {
	t.Helper()
	var mounts []string
	for _, candidate := range []string{"/home", "/Users"} {
		info, err := os.Stat(candidate)
		if err == nil && info.IsDir() {
			mounts = append(mounts, candidate+":ro")
		}
	}
	return mounts
}

type recordingSandboxProvider struct {
	createCalls   int
	startCalls    int
	stopCalls     int
	archiveCalls  int
	removeCalls   int
	createRef     sandboxes.SandboxRef
	createOptions sandboxes.CreateOptions
}

func (p *recordingSandboxProvider) Initialize(context.Context, *model.SandboxProviderInstance) error {
	return nil
}

func (p *recordingSandboxProvider) Close() error {
	return nil
}

func (p *recordingSandboxProvider) Definition() sandboxes.ProviderDefinition {
	return sandboxes.ProviderDefinition{Name: "recording"}
}

func (p *recordingSandboxProvider) Check(context.Context) error { return nil }

func (p *recordingSandboxProvider) Status() sandboxes.ProviderStatus {
	return sandboxes.ProviderStatus{Available: true, State: "ready"}
}

func (p *recordingSandboxProvider) List(context.Context) ([]*sandboxes.Sandbox, error) {
	return nil, nil
}
func (p *recordingSandboxProvider) Reconcile(context.Context) error             { return nil }
func (p *recordingSandboxProvider) RemoveProject(context.Context, string) error { return nil }
func (p *recordingSandboxProvider) Create(_ context.Context, ref sandboxes.SandboxRef, _ []byte, opts sandboxes.CreateOptions) (*sandboxes.Sandbox, []byte, error) {
	p.createCalls++
	p.createRef = ref
	p.createOptions = opts
	return &sandboxes.Sandbox{
		ID:        "runtime-" + ref.SandboxID,
		SandboxID: ref.SandboxID,
		Status:    sandboxes.StatusCreated,
		Image:     "recording:latest",
		CreatedAt: time.Now().UTC(),
		Metadata:  map[string]string{"pool_id": "pool-1"},
	}, []byte("created"), nil
}
func (p *recordingSandboxProvider) Update(context.Context, sandboxes.SandboxRef, []byte, sandboxes.UpdateOptions) (*sandboxes.Sandbox, []byte, error) {
	return nil, []byte("updated"), nil
}
func (p *recordingSandboxProvider) Start(context.Context, sandboxes.SandboxRef, []byte) ([]byte, error) {
	p.startCalls++
	return []byte("started"), nil
}
func (p *recordingSandboxProvider) Stop(context.Context, sandboxes.SandboxRef, []byte, time.Duration) ([]byte, error) {
	p.stopCalls++
	return []byte("stopped"), nil
}

func (p *recordingSandboxProvider) PowerDown(_ context.Context, _ sandboxes.SandboxRef, state []byte, _ sandboxes.PowerDownReason) (sandboxes.Wake, []byte, error) {
	return sandboxes.Wake{}, state, nil
}

func (p *recordingSandboxProvider) Suspend(_ context.Context, _ sandboxes.SandboxRef, state []byte) ([]byte, error) {
	return state, nil
}
func (p *recordingSandboxProvider) Restart(context.Context, sandboxes.SandboxRef, []byte, time.Duration) ([]byte, error) {
	return nil, nil
}
func (p *recordingSandboxProvider) Archive(context.Context, sandboxes.SandboxRef, []byte) ([]byte, error) {
	p.archiveCalls++
	return nil, nil
}

func (p *recordingSandboxProvider) Remove(context.Context, sandboxes.SandboxRef, []byte) ([]byte, error) {
	p.removeCalls++
	return nil, nil
}
func (p *recordingSandboxProvider) Get(context.Context, sandboxes.SandboxRef, []byte) (*sandboxes.Sandbox, error) {
	return nil, nil
}
func (p *recordingSandboxProvider) EnsureRunning(context.Context, sandboxes.SandboxRef, []byte) error {
	return nil
}

func (p *recordingSandboxProvider) AcquireHTTPClient(context.Context, sandboxes.SandboxRef, []byte, []string, sandboxes.Use, execcaller.Caller) (*transport.HTTPClientLease, error) {
	return transport.NewHTTPClientLease(http.DefaultClient, nil), nil
}

func mustParseURL(t *testing.T, value string) url.URL {
	t.Helper()
	parsed, err := url.Parse(value)
	if err != nil {
		t.Fatalf("parse url %q: %v", value, err)
	}
	return *parsed
}

// bundleHarnessConfig replaces whatever SeedBuiltIns managed to create with
// one configured harness on a bundle pinned by digest, and returns its slug.
//
// Seeding inspects real bundles, so which built-ins exist depends on what this
// machine happens to hold, and a sandbox must resolve a harness config (ADR
// 0048) that pins it to a bundle, beside the release's (testServiceOptions).
func bundleHarnessConfig(ctx context.Context, t *testing.T, st *store.Store, projectID string) string {
	t.Helper()
	clearSeededHarnessConfigs(ctx, t, st, projectID)
	config := &model.HarnessConfig{
		ProjectID: projectID, Slug: "bundled", Name: "Bundled",
		Bundle:       "example.invalid/discobox-harness-bundled@" + testBundleDigest,
		BundleDigest: testBundleDigest,
	}
	if err := st.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatalf("create bundle harness config: %v", err)
	}
	return config.Slug
}

// clearSeededHarnessConfigs removes whatever SeedBuiltIns managed to create.
func clearSeededHarnessConfigs(ctx context.Context, t *testing.T, st *store.Store, projectID string) {
	t.Helper()
	configs, err := st.ListHarnessConfigs(ctx, projectID)
	if err != nil {
		t.Fatalf("list harness configs: %v", err)
	}
	for _, config := range configs {
		if err := st.DeleteHarnessConfig(ctx, projectID, config.ID, nil); err != nil {
			t.Fatalf("delete harness config %s: %v", config.ID, err)
		}
	}
}

func (*recordingSandboxProvider) ExportTree(context.Context, sandboxes.SandboxRef, sandboxes.Delivery, []byte) (io.ReadCloser, error) {
	return nil, nil
}

func (*recordingSandboxProvider) ImportTree(_ context.Context, _ sandboxes.SandboxRef, poolID string, _ platform.Platform, _ io.Reader) (string, error) {
	return poolID, nil
}

func (p *recordingSandboxProvider) PullSource(context.Context, sandboxes.SandboxRef, sourcecache.PullRequest) (sourcecache.Delivery, error) {
	panic("unexpected source pull")
}

func (p *recordingSandboxProvider) RefreshSource(context.Context, sandboxes.SandboxRef, sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	panic("unexpected source refresh")
}

func (p *recordingSandboxProvider) CheckCreateCompatibility(context.Context, sandboxes.SandboxRef) error {
	return nil
}

func TestInitializeDefaultsSelectsLinuxProviderAndKeepsIt(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("libkrun defaults are linux/amd64")
	}
	for _, tc := range []struct {
		host, want string
		warnings   int
	}{{"ready", "libkrun", 0}, {"unavailable", "docker", 1}} {
		t.Run(tc.host, func(t *testing.T) {
			if tc.want == "docker" {
				useDefaultDockerPing(t)
			} else {
				t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(shorttmp.Dir(t), "missing.sock"))
			}
			t.Setenv("DISCOBOX_TEST_LIBKRUN_HOST", tc.host)
			appStore, projectID := newProviderCatalogTestStore(t)
			var warnings []string
			svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir(), ListenEndpoints: []string{"http://127.0.0.1:18471", "unix:///tmp/custom-server.sock"}, StartupWarning: func(w string) { warnings = append(warnings, w) }})
			if _, err := svc.InitializeDefaults(t.Context(), service.DefaultUserID); err != nil {
				t.Fatal(err)
			}
			rows, err := svc.ListSandboxProviderInstances(t.Context(), projectID)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Type != tc.want || len(warnings) != tc.warnings {
				t.Fatalf("providers=%+v warnings=%q", rows, warnings)
			}
			if tc.want == "libkrun" {
				cfg, err := libkrun.Decode(rows[0].Config)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.ControlPlaneSocket != "unix:///tmp/custom-server.sock" {
					t.Fatalf("control plane socket = %q", cfg.ControlPlaneSocket)
				}
			}
			// A change in host capability must neither reseed nor repeat the warning,
			// including when the service is recreated as it is on a server restart.
			t.Setenv("DISCOBOX_TEST_LIBKRUN_HOST", "unavailable")
			t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(shorttmp.Dir(t), "missing.sock"))
			svc = service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir(), StartupWarning: func(w string) { t.Errorf("repeated warning: %s", w) }})
			if _, err := svc.InitializeDefaults(t.Context(), service.DefaultUserID); err != nil {
				t.Fatal(err)
			}
			after, err := svc.ListSandboxProviderInstances(t.Context(), projectID)
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != 1 || after[0].ID != rows[0].ID || after[0].Type != tc.want {
				t.Fatalf("changed provider on restart: %+v", after)
			}
		})
	}
}

func TestInitializeDefaultsRejectsUnusableLinuxDrivers(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("libkrun defaults are linux/amd64")
	}

	t.Setenv("DISCOBOX_TEST_LIBKRUN_HOST", "unavailable")
	t.Setenv("DOCKER_HOST", "unix://"+t.TempDir()+"/missing.sock")
	appStore, projectID := newProviderCatalogTestStore(t)
	svc := service.New(appStore, appStore, nil, service.Options{Cluster: testCluster(t), AssetDir: t.TempDir()})

	_, err := svc.InitializeDefaults(t.Context(), service.DefaultUserID)
	pools, listErr := appStore.ListPools(t.Context(), projectID)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if err == nil || len(pools) != 0 {
		t.Fatalf("initialization error = %v, pools = %d; want both driver failures and no Default pool", err, len(pools))
	}
	if !strings.Contains(err.Error(), "KVM unavailable") || !strings.Contains(err.Error(), "Docker") {
		t.Fatalf("initialization error = %v; want KVM and Docker failures", err)
	}
}

func useDefaultDockerPing(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	socket := filepath.Join(shorttmp.Dir(t), "docker.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("API-Version", "1.52")
		_, _ = io.WriteString(w, "OK")
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	t.Setenv("DOCKER_HOST", "unix://"+socket)
	t.Setenv("DISCOBOX_TEST_LIBKRUN_HOST", "unavailable")
}
