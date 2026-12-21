package projects_test

import (
	"context"
	"strings"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
	"github.com/discobox-ai/discobox/server/internal/resources/projects"
	"github.com/discobox-ai/discobox/server/internal/resources/providers"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/x/id"
)

type stubCatalog struct{ manager *sandbox.ProviderManager }

func (c stubCatalog) ListSandboxProviderCatalog() []providers.SandboxProviderCatalogItem { return nil }

func (c stubCatalog) SandboxProviderManager() *sandbox.ProviderManager { return c.manager }

// builtProvider is a provider that resolves; a copy asks nothing more of it.
type builtProvider struct{ sandbox.Provider }

func (builtProvider) Initialize(context.Context, *model.SandboxProviderInstance) error { return nil }

// A provider and a pool named before names were checked are copied, through
// the real services, whose creates refuse those names: the copies get the
// names escaped, and the source keeps its own.
func TestCreateProjectCopiesNamesStoredBeforeTheCheck(t *testing.T) {
	t.Run("short", func(t *testing.T) { copiesStoredName(t, "Bad\x1b[31mName", `Bad\x1b[31mName`) })
	long := strings.Repeat("a", 195)
	t.Run("at the limit", func(t *testing.T) { copiesStoredName(t, long+"\x1b[31m", long+`\x1b[`) })
}

func copiesStoredName(t *testing.T, bad, escaped string) {
	t.Helper()
	_, st, ctx := newService(t)
	manager := sandbox.NewProviderManager(st)
	manager.RegisterFactory("docker", func(context.Context, *model.SandboxProviderInstance) (sandbox.Provider, error) {
		return builtProvider{}, nil
	})
	providerService := providers.NewService(st, stubCatalog{manager}, nil, providers.Configured{}, testUserID)
	poolService := pools.NewService(st, manager, nil, nil, sandbox.EndpointPolicy{})
	svc := projects.NewService(st, providerService, poolService, stubHarnesses{st}, stubSandboxes{new([]string)}, stubGateways{new(int)}, func() {})

	source := &model.Project{ID: id.NewString(id.PrefixProject), OwnerUserID: testUserID, Name: "Source"}
	if err := st.CreateProject(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: source.ID, UserID: testUserID, Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	provider := &model.SandboxProviderInstance{ProjectID: source.ID, Type: "docker", Name: bad}
	if err := st.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePool(ctx, &model.Pool{ProjectID: source.ID, PoolManifest: model.PoolManifest{Name: bad, ProviderInstanceID: provider.ID}}); err != nil {
		t.Fatal(err)
	}

	project, err := svc.CreateProject(ctx, services.CreateProjectBody{Name: "Copy", CopyFromProjectId: apigen.NewOptString(source.ID)})
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	for projectID, want := range map[string]string{source.ID: bad, project.ID: escaped} {
		instances, err := st.ListSandboxProviderInstances(ctx, projectID)
		if err != nil {
			t.Fatal(err)
		}
		listed, err := st.ListPools(ctx, projectID)
		if err != nil {
			t.Fatal(err)
		}
		if len(instances) != 1 || instances[0].Name != want {
			t.Errorf("project %s: providers = %+v, want one named %q", projectID, instances, want)
		}
		if len(listed) != 1 || listed[0].Name != want {
			t.Errorf("project %s: pools = %+v, want one named %q", projectID, listed, want)
		}
	}

	// The operator's default provider reaches a person's project the same way.
	copied, err := providerService.CopyDefaultProviderInstance(ctx, *provider, project.ID)
	if err != nil || copied.Name != escaped {
		t.Errorf("default provider's copy = %+v, %v; want the name %q", copied, err, escaped)
	}
}
