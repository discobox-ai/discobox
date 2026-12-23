package projects_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/projects"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
	"gorm.io/gorm"
)

const testUserID = "user-1"

// stubProviders, stubPools, and stubHarnesses stand in for the owning services
// project copying delegates to. They record what a copy asked for without
// dragging provider validation or a reconcile engine into these tests.
type stubProviders struct{ st *store.Store }

// HasSandboxProviderType has every type but the retired vm (ADR
// 26-11-11-080 §8).
func (s stubProviders) HasSandboxProviderType(providerType string) bool { return providerType != "vm" }

func (s stubProviders) CopyDefaultProviderInstance(ctx context.Context, source model.SandboxProviderInstance, projectID string) (*model.SandboxProviderInstance, error) {
	provider := &model.SandboxProviderInstance{ProjectID: projectID, Type: source.Type, Name: source.Name, Config: source.Config, CopiedDefault: true}
	return provider, s.st.CreateSandboxProviderInstance(ctx, provider)
}

// ApplyConfiguredProvidersTx has no file to apply here.
func (s stubProviders) ApplyConfiguredProvidersTx(context.Context, *store.Store, *gorm.DB) error {
	return nil
}

func (s stubProviders) ConfiguredProjectsTx(context.Context, *store.Store) ([]string, error) {
	return nil, nil
}

func (s stubProviders) CreateSandboxProviderInstance(ctx context.Context, projectID string, input services.CreateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error) {
	provider := &model.SandboxProviderInstance{
		ProjectID: projectID,
		Type:      input.Type,
		Name:      input.Name,
		Config:    model.RawJSON(input.Config),
	}
	if err := s.st.CreateSandboxProviderInstance(ctx, provider); err != nil {
		return nil, err
	}
	return provider, nil
}

type stubPools struct{ st *store.Store }

func (s stubPools) CreatePool(ctx context.Context, projectID string, input services.CreatePoolBody) (*model.Pool, error) {
	pool := &model.Pool{
		ProjectID: projectID,
		PoolManifest: model.PoolManifest{
			Name:               input.Name,
			ProviderInstanceID: input.ProviderInstanceId,
			CPUVCPUs:           input.CpuVcpus.Or(0),
			MemoryBytes:        input.MemoryBytes.Or(0),
			StorageBytes:       input.StorageBytes.Or(0),
			// The pool's own machine's size.
			PoolMachineCPUVCPUs:    input.PoolMachineCpuVcpus.Or(0),
			PoolMachineMemoryBytes: input.PoolMachineMemoryBytes.Or(0),
		},
	}
	if err := s.st.CreatePool(ctx, pool); err != nil {
		return nil, err
	}
	return pool, nil
}

// stubHarnesses seeds one built-in, the way the real service seeds the
// included harnesses into every new project against current images.
type stubHarnesses struct{ st *store.Store }

func (s stubHarnesses) SeedBuiltIns(ctx context.Context, projectID string) error {
	return s.st.CreateHarnessConfig(ctx, &model.HarnessConfig{
		ProjectID: projectID, Slug: "codex", Name: "Codex", BuiltIn: true, Bundle: "codex:current",
		FileOverrides: []model.HarnessConfigFile{},
	})
}

// stubSandboxes records which projects an egress change was converged for.
type stubSandboxes struct{ marked *[]string }

func (s stubSandboxes) MarkProxyPolicyChangedTx(_ context.Context, _ *store.Store, _ *gorm.DB, projectID, poolID, harnessConfigID string) error {
	*s.marked = append(*s.marked, projectID+"/"+poolID+"/"+harnessConfigID)
	return nil
}

// stubGateways counts how often the configuration file's gateways were
// applied again.
type stubGateways struct{ applied *int }

func (s stubGateways) ApplyConfiguredGatewaysTx(context.Context, *store.Store, *gorm.DB) error {
	*s.applied++
	return nil
}

func (s stubGateways) ConfiguredProjectsTx(context.Context, *store.Store) ([]string, error) {
	return nil, nil
}

func newService(t *testing.T) (*projects.Service, *store.Store, context.Context) {
	t.Helper()
	return newServiceMarking(t, new([]string), new(int))
}

// newServiceMarking is newService recording into marked which scopes an
// egress change was converged for, and counting into applied how often the
// configuration file's gateways were applied again.
func newServiceMarking(t *testing.T, marked *[]string, applied *int) (*projects.Service, *store.Store, context.Context) {
	t.Helper()
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: testUserID})
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	st := store.New(db.Write, db.Read)
	svc := projects.NewService(st, stubProviders{st}, stubPools{st}, stubHarnesses{st}, stubSandboxes{marked}, stubGateways{applied}, func() {})
	return svc, st, ctx
}

// seedSourceProject builds a project that looks like one a user has been
// working in: a provider instance, a default pool on it, and a configured
// built-in harness holding a secret, a binding, and the grant its configure
// flow created.
func seedSourceProject(ctx context.Context, t *testing.T, st *store.Store) *model.Project {
	t.Helper()
	project := &model.Project{ID: id.NewString(id.PrefixProject), OwnerUserID: testUserID, Name: "Source", Default: true}
	if err := st.CreateProject(ctx, project); err != nil {
		t.Fatalf("create source project: %v", err)
	}
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: project.ID, UserID: testUserID, Role: "owner"}); err != nil {
		t.Fatalf("create membership: %v", err)
	}
	provider := &model.SandboxProviderInstance{ProjectID: project.ID, Type: "docker", Name: "Docker", Config: model.RawJSON(`{"agentPort":1234}`)}
	if err := st.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	pool := &model.Pool{ProjectID: project.ID, PoolManifest: model.PoolManifest{Name: "Default", ProviderInstanceID: provider.ID, CPUVCPUs: 4, PoolMachineCPUVCPUs: 2, PoolMachineMemoryBytes: 4 << 30},
		Egress: egress.Policy{DenyByDefault: true, Allow: []string{"10.0.0.0/8"}}}
	if err := st.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	config := &model.HarnessConfig{ProjectID: project.ID, Slug: "codex", Name: "Codex", BuiltIn: true, Bundle: "codex:stale",
		Egress: egress.Policy{Allow: []string{"api.openai.com"}}}
	config.EnvOverrides = map[string]string{"MY_FLAG": "1"}
	if err := st.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatalf("create harness config: %v", err)
	}
	secretID := id.NewString(id.PrefixSecret)
	secret := &model.Secret{ID: secretID, ProjectID: project.ID, Name: "CODEX_TOKEN", Type: "bearer", EncryptedValue: []byte(`{"token":"t0ken"}`),
		Account: "fixture-account", Plan: "fixture-plan"}
	if err := st.CreateSecret(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	if err := st.CreateSecretBinding(ctx, &model.SecretBinding{
		ProjectID: project.ID, SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: config.ID,
		Use: true, EnvName: "CODEX_TOKEN", Routes: []model.SecretRoute{{Hosts: []string{"api.openai.com"}}},
	}, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatalf("bind secret: %v", err)
	}
	// What save-back saved there, which the move has not taken yet: a file,
	// and the login, in the columns only the move writes.
	saveBackEra(t, st, config.ID, `[{"path":"/home/user/.codex/config","content":"hello"}]`, `["`+secret.ID+`"]`)
	project.DefaultPoolID = pool.ID
	project.DefaultHarnessConfigID = config.ID
	if err := st.UpsertProject(ctx, project); err != nil {
		t.Fatalf("update source project: %v", err)
	}
	return project
}

// saveBackEra writes what a server of a release with save-back left on a
// config, in the columns only the move writes now.
func saveBackEra(t *testing.T, st *store.Store, configID, files, secretIDs string) {
	t.Helper()
	nullable := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	if err := st.Transaction(context.Background(), func(_ *store.Store, db *gorm.DB) error {
		return db.Exec("UPDATE harness_configs SET configured_files = ?, configured_secret_ids = ? WHERE id = ?", nullable(files), nullable(secretIDs), configID).Error
	}); err != nil {
		t.Fatal(err)
	}
}

func statusOf(t *testing.T, err error, want int) {
	t.Helper()
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != want {
		t.Fatalf("err = %v, want status %d", err, want)
	}
}

func TestCreateProjectSeedsBuiltIns(t *testing.T) {
	svc, st, ctx := newService(t)
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "My Next Thing!"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if project.Default {
		t.Fatal("a new project must not steal the default flag")
	}
	role, err := st.ProjectRole(ctx, project.ID, testUserID)
	if err != nil || role != model.ProjectRoleAdmin {
		t.Fatalf("ProjectRole = %q, %v; want the creator its admin", role, err)
	}
	configs, err := st.ListHarnessConfigs(ctx, project.ID)
	if err != nil {
		t.Fatalf("list harness configs: %v", err)
	}
	if len(configs) != 1 || configs[0].Slug != "codex" {
		t.Fatalf("harness configs = %#v; want the one built-in", configs)
	}
}

// Name is the only handle a project has besides its ID, and the CLI resolves
// it, so a duplicate would make every name-based selection ambiguous.
func TestCreateProjectRejectsDuplicateName(t *testing.T) {
	svc, _, ctx := newService(t)
	if _, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Taken"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	_, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Taken"})
	statusOf(t, err, http.StatusConflict)
}

// A copy has to carry the whole chain a configured harness depends on:
// without the secret, the binding, and the grant, the copied harness is bound
// to a credential in another project that it cannot resolve.
func TestCreateProjectCopiesProvidersPoolsAndConfiguredHarnesses(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)

	project, err := svc.CreateProject(ctx, services.CreateProjectBody{
		Name:              "Copy",
		CopyFromProjectId: apigen.NewOptString(source.ID),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	providers, err := st.ListSandboxProviderInstances(ctx, project.ID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(providers) != 1 || providers[0].Type != "docker" || string(providers[0].Config) != `{"agentPort":1234}` {
		t.Fatalf("providers = %#v; want one copied docker provider", providers)
	}
	pools, err := st.ListPools(ctx, project.ID)
	if err != nil {
		t.Fatalf("list pools: %v", err)
	}
	if len(pools) != 1 || pools[0].ProviderInstanceID != providers[0].ID || pools[0].CPUVCPUs != 4 || pools[0].PoolMachineCPUVCPUs != 2 || pools[0].PoolMachineMemoryBytes != 4<<30 {
		t.Fatalf("pools = %#v; want one pool rebound to the copied provider", pools)
	}
	if project.DefaultPoolID != pools[0].ID {
		t.Fatalf("default pool = %q, want %q", project.DefaultPoolID, pools[0].ID)
	}
	if !pools[0].Egress.DenyByDefault || strings.Join(pools[0].Egress.Allow, ",") != "10.0.0.0/8" {
		t.Fatalf("pool egress = %+v, want the source pool's carried across", pools[0].Egress)
	}

	configs, err := st.ListHarnessConfigs(ctx, project.ID)
	if err != nil {
		t.Fatalf("list harness configs: %v", err)
	}
	if len(configs) != 1 {
		t.Fatalf("harness configs = %#v; want one", configs)
	}
	config := configs[0]
	// The copy holds the saved file as the source will once moved: among
	// the person's files.
	if len(config.FileOverrides) != 1 || config.FileOverrides[0].Content != "hello" || config.SavedFiles != nil {
		t.Fatalf("copied harness files = %#v, saved %#v; want the saved file among the person's", config.FileOverrides, config.SavedFiles)
	}
	if config.EnvOverrides["MY_FLAG"] != "1" {
		t.Fatalf("copied harness env overrides = %v; want the person's environment carried across", config.EnvOverrides)
	}
	if strings.Join(config.Egress.Allow, ",") != "api.openai.com" {
		t.Fatalf("built-in harness egress = %+v, want the level a person set carried across", config.Egress)
	}
	// The new project was seeded against the current bundle, and copying the
	// source's configured state must not drag its stale bundle back in.
	if config.Bundle != "codex:current" {
		t.Fatalf("bundle = %q, want the freshly seeded codex:current", config.Bundle)
	}
	if project.DefaultHarnessConfigID != config.ID {
		t.Fatalf("default harness config = %q, want %q", project.DefaultHarnessConfigID, config.ID)
	}

	secrets, err := st.ListSecrets(ctx, project.ID)
	if err != nil {
		t.Fatalf("list secrets: %v", err)
	}
	if len(secrets) != 1 {
		t.Fatalf("secrets = %#v; want one copied secret", secrets)
	}
	value, err := st.OpenSecretValue(ctx, &secrets[0])
	if err != nil {
		t.Fatalf("open copied secret: %v", err)
	}
	if value == nil || value.Token != "t0ken" {
		t.Fatalf("copied secret value = %#v, want the source's token", value)
	}
	if secrets[0].Account != "fixture-account" || secrets[0].Plan != "fixture-plan" {
		t.Fatalf("copied secret account, plan = %q, %q; want the source's", secrets[0].Account, secrets[0].Plan)
	}
	if config.SavedSecretIDs != nil {
		t.Fatalf("saved secret IDs = %#v, want none: the copy's login is a bound secret", config.SavedSecretIDs)
	}
	bindings, err := st.ListTargetUseBindings(ctx, project.ID, model.SecretBindingTargetHarnessConfig, config.ID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(bindings) != 1 || bindings[0].SecretID != secrets[0].ID || bindings[0].EnvName != "CODEX_TOKEN" ||
		len(bindings[0].Routes) != 1 || !slices.Equal(bindings[0].Routes[0].Hosts, []string{"api.openai.com"}) {
		t.Fatalf("bindings = %#v; want one pointing at the copied secret, with its routes", bindings)
	}
}

// A copied provider is created with its source's secret fields: they are
// opened from the source row and handed to the create whole, which seals them
// in the copy's own row (ADR 26-10-31-694 §5).
func TestCreateProjectCopiesAProvidersSecretFields(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)
	keyed := &model.SandboxProviderInstance{ProjectID: source.ID, Type: "boxd", Name: "boxd", Config: model.RawJSON(`{"driver":{"region":"fra"}}`)}
	if err := store.SetSandboxProviderSecrets(keyed, map[string]json.RawMessage{"driver.apiKey": json.RawMessage(`"bxd_key"`)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSandboxProviderInstance(ctx, keyed); err != nil {
		t.Fatalf("create keyed provider: %v", err)
	}

	project, err := svc.CreateProject(ctx, services.CreateProjectBody{
		Name:              "Copy",
		CopyFromProjectId: apigen.NewOptString(source.ID),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	providers, err := st.ListSandboxProviderInstances(ctx, project.ID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	var given string
	for _, provider := range providers {
		if provider.Type == "boxd" {
			// stubProviders stores the create's config as it was given.
			given = string(provider.Config)
		}
	}
	if given != `{"driver":{"apiKey":"bxd_key","region":"fra"}}` {
		t.Fatalf("copied boxd provider was created with %q, want its config with the key joined in at its place", given)
	}
}

// A vm row its upgrade disabled (ADR 26-11-11-080 §8) is of a type this
// server no longer has: a copy leaves it and its pools behind, and copies
// the rest, rather than failing whole.
func TestCreateProjectCopyLeavesARetiredProviderTypeBehind(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)
	retired := &model.SandboxProviderInstance{ProjectID: source.ID, Type: "vm", Name: "old-vz", Config: model.RawJSON(`{"driver":"vz"}`), Disabled: true}
	if err := st.CreateSandboxProviderInstance(ctx, retired); err != nil {
		t.Fatal(err)
	}
	before, err := st.ListSandboxProviderInstances(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Copy", CopyFromProjectId: apigen.NewOptString(source.ID)})
	if err != nil {
		t.Fatalf("a copy of a project with a retired provider: %v", err)
	}
	copied, err := st.ListSandboxProviderInstances(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(copied) != len(before)-1 {
		t.Fatalf("copied %d providers of %d, want all but the retired one", len(copied), len(before))
	}
	for _, provider := range copied {
		if provider.Type == "vm" {
			t.Fatal("the retired vm provider was copied")
		}
	}
}

// A disabled provider takes no new pools (ADR 26-11-22-507 §1), and a copy
// of its pool would be one: the copy carries the provider, disabled, and
// leaves its pools behind, copying the rest rather than failing whole.
func TestCreateProjectCopyLeavesADisabledProvidersPoolsBehind(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)
	off := &model.SandboxProviderInstance{ProjectID: source.ID, Type: "docker", Name: "Off", Disabled: true}
	if err := st.CreateSandboxProviderInstance(ctx, off); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePool(ctx, &model.Pool{ProjectID: source.ID, PoolManifest: model.PoolManifest{Name: "Closed", ProviderInstanceID: off.ID}}); err != nil {
		t.Fatal(err)
	}
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Copy", CopyFromProjectId: apigen.NewOptString(source.ID)})
	if err != nil {
		t.Fatalf("a copy of a project with a disabled provider: %v", err)
	}
	providers, err := st.ListSandboxProviderInstances(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	var copiedOff *model.SandboxProviderInstance
	for i := range providers {
		if providers[i].Name == "Off" {
			copiedOff = &providers[i]
		}
	}
	if copiedOff == nil || !copiedOff.Disabled {
		t.Fatalf("copied providers %+v, want the disabled one copied disabled", providers)
	}
	pools, err := st.ListPools(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 1 || pools[0].Name != "Default" {
		t.Fatalf("copied pools %+v, want only the enabled provider's", pools)
	}
}

func TestCreateProjectCopySelectionExcludesPoolsAndHarnesses(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)

	project, err := svc.CreateProject(ctx, services.CreateProjectBody{
		Name:              "Providers Only",
		CopyFromProjectId: apigen.NewOptString(source.ID),
		Copy:              apigen.NewOptNilCreateProjectBodyCopyItemArray([]apigen.CreateProjectBodyCopyItem{apigen.CreateProjectBodyCopyItemProviders}),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	providers, err := st.ListSandboxProviderInstances(ctx, project.ID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(providers) != 1 {
		t.Fatalf("providers = %#v; want the one copied provider", providers)
	}
	pools, err := st.ListPools(ctx, project.ID)
	if err != nil {
		t.Fatalf("list pools: %v", err)
	}
	if len(pools) != 0 {
		t.Fatalf("pools = %#v; want none", pools)
	}
	configs, err := st.ListHarnessConfigs(ctx, project.ID)
	if err != nil {
		t.Fatalf("list harness configs: %v", err)
	}
	if len(configs) != 1 || len(configs[0].FileOverrides) != 0 {
		t.Fatalf("harness configs = %#v; want the seeded built-in, with no files of a person's", configs)
	}
	if secrets, err := st.ListSecrets(ctx, project.ID); err != nil || len(secrets) != 0 {
		t.Fatalf("secrets = %#v, %v; want none", secrets, err)
	}
}

// Copying pools without providers would leave every copied pool bound to a
// provider instance in someone else's project, so pools pull providers along.
func TestCreateProjectCopyPoolsImpliesProviders(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)

	project, err := svc.CreateProject(ctx, services.CreateProjectBody{
		Name:              "Pools Only",
		CopyFromProjectId: apigen.NewOptString(source.ID),
		Copy:              apigen.NewOptNilCreateProjectBodyCopyItemArray([]apigen.CreateProjectBodyCopyItem{apigen.CreateProjectBodyCopyItemPools}),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	providers, err := st.ListSandboxProviderInstances(ctx, project.ID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	pools, err := st.ListPools(ctx, project.ID)
	if err != nil {
		t.Fatalf("list pools: %v", err)
	}
	if len(providers) != 1 || len(pools) != 1 || pools[0].ProviderInstanceID != providers[0].ID {
		t.Fatalf("providers = %#v, pools = %#v; want the pool bound to a copied provider", providers, pools)
	}
}

func TestCreateProjectRejectsUnauthorizedSource(t *testing.T) {
	svc, st, ctx := newService(t)
	other := &model.Project{ID: id.NewString(id.PrefixProject), OwnerUserID: "someone-else", Name: "Other"}
	if err := st.CreateProject(ctx, other); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	// A person copies only a project they are project_admin of; the operator
	// reaches every project.
	ctx = auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypePerson, UserID: auth.PersonUserID("https://issuer.example", "sneaky")})
	_, err := svc.CreateProject(ctx, services.CreateProjectBody{
		Name:              "Sneaky",
		CopyFromProjectId: apigen.NewOptString(other.ID),
	})
	statusOf(t, err, http.StatusNotFound)
	// The failed create must not leave a project behind.
	if _, err := st.GetProjectByOwnerAndName(ctx, auth.PersonUserID("https://issuer.example", "sneaky"), "Sneaky"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetProjectByOwnerAndName = %v, want not found", err)
	}
}

// A person discobot vouches for is in whichever projects discobot says
// (ADR 26-10-07-005 §2). discobox lists them every project, without reading
// member rows, and lets them copy from the project their assertion names and
// no other.
func TestADiscobotAssertedPersonListsEveryProjectAndCopiesOnlyFromTheirs(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)
	other := &model.Project{ID: id.NewString(id.PrefixProject), OwnerUserID: "someone-else", Name: "Other"}
	if err := st.CreateProject(ctx, other); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	// usr_priya is in no member row at all.
	asserted := auth.WithPrincipal(context.Background(), auth.Principal{
		Type: auth.PrincipalTypeUser, UserID: "usr_priya", ProjectID: source.ID, Issuer: "discobot", Scopes: []string{auth.ScopeAll},
	})

	listed, err := svc.ListProjects(asserted)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("listed %d projects, want both", len(listed))
	}

	_, err = svc.CreateProject(asserted, services.CreateProjectBody{Name: "Elsewhere", CopyFromProjectId: apigen.NewOptString(other.ID)})
	statusOf(t, err, http.StatusForbidden)

	created, err := svc.CreateProject(asserted, services.CreateProjectBody{Name: "Data platform", CopyFromProjectId: apigen.NewOptString("default")})
	if err != nil {
		t.Fatalf("create from the asserted project: %v", err)
	}
	if created.OwnerUserID != "usr_priya" {
		t.Fatalf("owner = %q, want the asserted person", created.OwnerUserID)
	}
	// discobox keeps no membership for them, even of what they created.
	if role, err := st.ProjectRole(ctx, created.ID, "usr_priya"); err != nil || role != "" {
		t.Fatalf("ProjectRole = %q, %v; want no member row", role, err)
	}

	// Their default is the project their assertion names; the flag on the row
	// is the default user's and is not theirs to move.
	_, err = svc.SetDefaultProject(asserted, source.ID)
	statusOf(t, err, http.StatusForbidden)
	if got, err := st.GetProject(ctx, source.ID); err != nil || !got.Default {
		t.Fatalf("source project default = %v, %v; want it left as it was", got, err)
	}
}

// Moving the flag moves the project the configuration file's default handle
// names, so its gateways are applied again (ADR 26-10-17-271 §4).
func TestSetDefaultProjectMovesTheFlag(t *testing.T) {
	applied := 0
	svc, st, ctx := newServiceMarking(t, new([]string), &applied)
	source := seedSourceProject(ctx, t, st)
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Next"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	updated, err := svc.SetDefaultProject(ctx, project.ID)
	if err != nil {
		t.Fatalf("set default project: %v", err)
	}
	if !updated.Default {
		t.Fatal("new default project does not carry the flag")
	}
	previous, err := st.GetProject(ctx, source.ID)
	if err != nil {
		t.Fatalf("get previous default: %v", err)
	}
	if previous.Default {
		t.Fatal("previous default project still carries the flag")
	}
	resolved, err := st.GetDefaultProjectForUser(ctx, testUserID)
	if err != nil {
		t.Fatalf("resolve default project: %v", err)
	}
	if resolved.ID != project.ID {
		t.Fatalf("default project = %q, want %q", resolved.ID, project.ID)
	}
	if applied != 1 {
		t.Fatalf("configured gateways applied %d times, want once", applied)
	}
}

func TestDeleteProjectRefusesDefaultAndNonEmptyProjects(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)

	// Default first: it is refused before anything else is even counted.
	err := svc.DeleteProject(ctx, source.ID)
	statusOf(t, err, http.StatusConflict)
	if !strings.Contains(err.Error(), "project is the default project") {
		t.Fatalf("delete default project error = %v, want default project named", err)
	}

	project, err := svc.CreateProject(ctx, services.CreateProjectBody{
		Name:              "Busy",
		CopyFromProjectId: apigen.NewOptString(source.ID),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	statusOf(t, svc.DeleteProject(ctx, project.ID), http.StatusConflict)

	sandbox := &model.Sandbox{ProjectID: project.ID, PoolID: project.DefaultPoolID}
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	statusOf(t, svc.DeleteProject(ctx, project.ID), http.StatusConflict)
}

func TestDeleteProjectNamesRemainingReference(t *testing.T) {
	svc, st, ctx := newService(t)
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Referenced"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	request := &model.HostTrustRequest{
		ProjectID: project.ID,
		SandboxID: "purged-sandbox",
		Host:      "example.com:443",
	}
	// Left by a server from before a sandbox's purge deleted its asks: none
	// can be filed for a sandbox that is gone, so it is written directly.
	if err := st.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error { return tx.Create(request).Error }); err != nil {
		t.Fatalf("record host trust request: %v", err)
	}
	err = svc.DeleteProject(ctx, project.ID)
	statusOf(t, err, http.StatusConflict)
	if !strings.Contains(err.Error(), "project has host trust requests") {
		t.Fatalf("delete project error = %v, want host trust requests named", err)
	}
	if _, err := st.GetProject(ctx, project.ID); err != nil {
		t.Fatalf("get project after refused delete: %v", err)
	}
}

func TestDeleteProjectRemovesItsConfiguration(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{
		Name:              "Temporary",
		CopyFromProjectId: apigen.NewOptString(source.ID),
		Copy: apigen.NewOptNilCreateProjectBodyCopyItemArray([]apigen.CreateProjectBodyCopyItem{
			apigen.CreateProjectBodyCopyItemProviders,
			apigen.CreateProjectBodyCopyItemHarnesses,
		}),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	if err := svc.DeleteProject(ctx, project.ID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	if _, err := st.GetProject(ctx, project.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetProject = %v, want not found", err)
	}
	if providers, err := st.ListSandboxProviderInstances(ctx, project.ID); err != nil || len(providers) != 0 {
		t.Fatalf("providers = %#v, %v; want none", providers, err)
	}
	if configs, err := st.ListHarnessConfigs(ctx, project.ID); err != nil || len(configs) != 0 {
		t.Fatalf("harness configs = %#v, %v; want none", configs, err)
	}
	if secrets, err := st.ListSecrets(ctx, project.ID); err != nil || len(secrets) != 0 {
		t.Fatalf("secrets = %#v, %v; want none", secrets, err)
	}
	// The source project is untouched by a delete of its copy.
	if secrets, err := st.ListSecrets(ctx, source.ID); err != nil || len(secrets) != 1 {
		t.Fatalf("source secrets = %#v, %v; want the original", secrets, err)
	}
}

func TestUpdateProjectRenames(t *testing.T) {
	svc, _, ctx := newService(t)
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Before"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	updated, err := svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{
		Name: apigen.NewOptString("After"),
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if updated.Name != "After" {
		t.Fatalf("updated name = %q, want After", updated.Name)
	}
	// Renaming onto a name the user already has is the same conflict create
	// reports, since both would break name-based selection.
	if _, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Taken"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	_, err = svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{Name: apigen.NewOptString("Taken")})
	statusOf(t, err, http.StatusConflict)

	// A no-op rename to its own name is not a conflict with itself.
	if _, err := svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{Name: apigen.NewOptString("After")}); err != nil {
		t.Fatalf("rename to same name: %v", err)
	}
}

// A project holds its discoboxes on their image by choosing `manual`; empty is
// the server default, which is automatic and which the project keeps tracking
// as it changes (ADR 0082 §3).
func TestUpdateProjectSetsTheSandboxUpgradePolicy(t *testing.T) {
	svc, _, ctx := newService(t)
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Fresh"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if !model.SandboxUpgradesAutomatically(project) {
		t.Fatal("a new project does not upgrade automatically; empty must mean the server default")
	}

	held, err := svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{
		SandboxUpgradePolicy: apigen.NewOptUpdateProjectBodySandboxUpgradePolicy(
			apigen.UpdateProjectBodySandboxUpgradePolicyManual),
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if model.SandboxUpgradesAutomatically(held) {
		t.Fatal("the project still upgrades automatically after choosing manual")
	}

	// Empty restores the default rather than being read as absent, the same
	// affordance zero gives --archive-retention.
	restored, err := svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{
		SandboxUpgradePolicy: apigen.NewOptUpdateProjectBodySandboxUpgradePolicy(
			apigen.UpdateProjectBodySandboxUpgradePolicyEmpty),
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if restored.SandboxUpgradePolicy != "" || !model.SandboxUpgradesAutomatically(restored) {
		t.Fatalf("policy = %q, want the server default restored", restored.SandboxUpgradePolicy)
	}

	// An update about something else leaves the choice alone.
	held, err = svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{
		SandboxUpgradePolicy: apigen.NewOptUpdateProjectBodySandboxUpgradePolicy(
			apigen.UpdateProjectBodySandboxUpgradePolicyManual),
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	renamed, err := svc.UpdateProject(ctx, held.ID, services.UpdateProjectBody{Name: apigen.NewOptString("Renamed")})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if model.SandboxUpgradesAutomatically(renamed) {
		t.Fatal("renaming a project put its discoboxes back on automatic upgrades")
	}

	// The generated validator rejects an unknown value at the transport layer,
	// but the service is reachable from inside the process too, and a value it
	// does not understand must not be stored as one it does.
	_, err = svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{
		SandboxUpgradePolicy: apigen.NewOptUpdateProjectBodySandboxUpgradePolicy("sometimes"),
	})
	statusOf(t, err, http.StatusBadRequest)
}

// A project's egress level is stored normalized, converges every discobox in
// the project, and refuses an entry the proxy could not enforce.
func TestUpdateProjectSetsTheEgressLevel(t *testing.T) {
	var marked []string
	svc, _, ctx := newServiceMarking(t, &marked, new(int))
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Fresh"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	level := func(allow ...string) services.UpdateProjectBody {
		return services.UpdateProjectBody{Egress: apigen.NewOptEgressPolicy(apigen.EgressPolicy{
			Allow: apigen.NewOptNilStringArray(allow), DenyByDefault: apigen.NewOptBool(true),
		})}
	}
	updated, err := svc.UpdateProject(ctx, project.ID, level(" GitHub.com ", "*.googleapis.com"))
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if !updated.Egress.DenyByDefault || strings.Join(updated.Egress.Allow, ",") != "*.googleapis.com,github.com" {
		t.Fatalf("egress = %+v", updated.Egress)
	}
	if strings.Join(marked, ";") != project.ID+"//" {
		t.Fatalf("converged %v, want the whole project", marked)
	}

	if _, err := svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{Name: apigen.NewOptString("Renamed")}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if len(marked) != 1 {
		t.Fatalf("a rename converged egress: %v", marked)
	}

	_, err = svc.UpdateProject(ctx, project.ID, level("https://github.com"))
	statusOf(t, err, http.StatusBadRequest)
}

// There are no harness changes to explain any more: every project answers
// that it has explained them, so an older client never shows its explainer,
// and an update setting it is accepted and changes nothing (ADR 26-12-18-506
// §7).
func TestAProjectHasAlwaysExplainedHarnessChanges(t *testing.T) {
	svc, _, ctx := newService(t)
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Fresh"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if !project.HarnessChangesExplained {
		t.Fatal("a new project answers that it has not explained harness changes")
	}
	cleared, err := svc.UpdateProject(ctx, project.ID, services.UpdateProjectBody{
		HarnessChangesExplained: apigen.NewOptBool(false), //nolint:staticcheck // an older client still sends the deprecated field
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if !cleared.HarnessChangesExplained {
		t.Fatal("clearing the explainer changed what the project answers")
	}
}

func TestProjectCopyRemapsVariantAndTakesDestinationParentSnapshot(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)
	root, err := st.GetHarnessConfigBySlug(ctx, source.ID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	child := &model.HarnessConfig{ProjectID: source.ID, Slug: "work", Name: "Work", ExtendsID: &root.ID, Bundle: "codex:stale", FileOverrides: []model.HarnessConfigFile{{Path: "mine", Content: "work"}}}
	if err := st.CreateHarnessConfig(ctx, child); err != nil {
		t.Fatal(err)
	}
	saveBackEra(t, st, child.ID, `[{"path":"account","content":"work"}]`, "")
	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Variant copy", CopyFromProjectId: apigen.NewOptString(source.ID)})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := st.GetHarnessConfigBySlug(ctx, project.ID, "work")
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.GetHarnessConfigBySlug(ctx, project.ID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if copied.ExtendsID == nil || *copied.ExtendsID != parent.ID || *copied.ExtendsID == root.ID {
		t.Fatal("parent identity not remapped")
	}
	if copied.Bundle != "codex:current" {
		t.Fatal("copied stale source snapshot")
	}
	if len(copied.FileOverrides) != 2 || copied.FileOverrides[0].Content != "work" || copied.FileOverrides[1].Path != "account" {
		t.Fatalf("files = %+v, lost independent personal state", copied.FileOverrides)
	}
}

// A copy leaves a sign-in made from a client behind, with its bindings: two
// copies of one rotating refresh token would spend it under each other
// (ADR 26-12-15-359 §2).
func TestCreateProjectCopyLeavesASignInBehind(t *testing.T) {
	svc, st, ctx := newService(t)
	source := seedSourceProject(ctx, t, st)
	config, err := st.GetHarnessConfigBySlug(ctx, source.ID, "codex")
	if err != nil {
		t.Fatal(err)
	}
	// A person's file referencing the sign-in's variable.
	file := model.HarnessConfigFile{Path: ".codex/auth.json", Content: `{"tokens":{"access_token":{"$secret":"CODEX_OAUTH_TOKEN"},"account_id":"acct"},"auth_mode":"chatgpt"}`}
	config.FileOverrides = []model.HarnessConfigFile{file}
	if err := st.UpdateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	signIn := &model.Secret{ProjectID: source.ID, Name: "CODEX_OAUTH_TOKEN", Type: "oauth",
		EncryptedValue: []byte(`{"token":"access","refreshToken":"refresh"}`), SignInHarnessConfigID: config.ID, SignInProvider: "openai"}
	if err := st.CreateSecret(ctx, signIn); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSecretBinding(ctx, &model.SecretBinding{
		ProjectID: source.ID, SecretID: signIn.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: config.ID,
		Use: true, EnvName: "CODEX_OAUTH_TOKEN",
	}, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}

	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Copy", CopyFromProjectId: apigen.NewOptString(source.ID)})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	secrets, err := st.ListSecrets(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if secret.SignIn() || secret.Name == "CODEX_OAUTH_TOKEN" {
			t.Fatalf("the copy holds the sign-in: %+v", secret)
		}
	}
	configs, err := st.ListHarnessConfigs(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := st.ListTargetUseBindings(ctx, project.ID, model.SecretBindingTargetHarnessConfig, configs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range bindings {
		if binding.EnvName == "CODEX_OAUTH_TOKEN" {
			t.Fatalf("the copy binds the sign-in's variable: %+v", binding)
		}
	}
	if len(bindings) != 1 {
		t.Fatalf("bindings = %+v, want only the saved login's", bindings)
	}
	// The person's file comes across as they wrote it: nothing in the copy
	// binds the sign-in's variable, so a box's install leaves its entry out.
	if !slices.Contains(configs[0].FileOverrides, file) {
		t.Fatalf("copied files = %+v, want the person's file as it was", configs[0].FileOverrides)
	}
}

// stubTwoHarnesses seeds two built-ins, so a source can have swapped their
// names.
type stubTwoHarnesses struct{ st *store.Store }

func (s stubTwoHarnesses) SeedBuiltIns(ctx context.Context, projectID string) error {
	for _, seed := range []struct{ slug, name string }{{"codex", "Codex"}, {"shell", "Shell"}} {
		if err := s.st.CreateHarnessConfig(ctx, &model.HarnessConfig{
			ProjectID: projectID, Slug: seed.slug, Name: seed.name, BuiltIn: true, Bundle: seed.slug + ":current",
			FileOverrides: []model.HarnessConfigFile{},
		}); err != nil {
			return err
		}
	}
	return nil
}

// A copy carries every harness config's name. The seeded built-ins start under
// their original names, which the source may have given to other configs.
func TestCreateProjectCopyCarriesHarnessConfigNames(t *testing.T) {
	for _, test := range []struct {
		name  string
		names map[string]string // by slug; myshell and mine are configs a person made
		want  map[string]string // names when nil
	}{
		{"a renamed built-in", map[string]string{"codex": "Codex", "shell": "Sheller"}, nil},
		{"a renamed built-in's old name on another config", map[string]string{"codex": "Codex", "shell": "Sheller", "myshell": "Shell"}, nil},
		{"two built-ins with swapped names", map[string]string{"codex": "Shell", "shell": "Codex"}, nil},
		// A project from before a harness was added does not have its built-in.
		{"a built-in renamed to one the source lacks", map[string]string{"codex": "Shell"},
			map[string]string{"codex": "Shell", "shell": "Shell 2"}},
		{"another config named as built-ins the source lacks", map[string]string{"myshell": "Shell", "mine": "Shell 2"},
			map[string]string{"codex": "Codex", "shell": "Shell 3", "myshell": "Shell", "mine": "Shell 2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, st, ctx := newService(t)
			svc := projects.NewService(st, stubProviders{st}, stubPools{st}, stubTwoHarnesses{st}, stubSandboxes{new([]string)}, stubGateways{new(int)}, func() {})
			source := &model.Project{ID: id.NewString(id.PrefixProject), OwnerUserID: testUserID, Name: "Source", Default: true}
			if err := st.CreateProject(ctx, source); err != nil {
				t.Fatalf("create source project: %v", err)
			}
			if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: source.ID, UserID: testUserID, Role: "owner"}); err != nil {
				t.Fatalf("create membership: %v", err)
			}
			for slug, name := range test.names {
				if err := st.CreateHarnessConfig(ctx, &model.HarnessConfig{
					ProjectID: source.ID, Slug: slug, Name: name, BuiltIn: slug == "codex" || slug == "shell", Bundle: slug + ":source",
					FileOverrides: []model.HarnessConfigFile{},
				}); err != nil {
					t.Fatalf("create source harness config %s: %v", slug, err)
				}
			}

			project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Copy", CopyFromProjectId: apigen.NewOptString(source.ID)})
			if err != nil {
				t.Fatalf("copy project: %v", err)
			}
			configs, err := st.ListHarnessConfigs(ctx, project.ID)
			if err != nil {
				t.Fatalf("list harness configs: %v", err)
			}
			got := map[string]string{}
			for _, config := range configs {
				got[config.Slug] = config.Name
			}
			want := test.want
			if want == nil {
				want = test.names
			}
			if !maps.Equal(got, want) {
				t.Fatalf("copied harness config names = %v, want %v", got, want)
			}
		})
	}
}
