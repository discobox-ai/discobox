package services

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// sandboxesOn is count sandboxes on the one pool and the one harness config,
// as a listing's preload loads them.
func sandboxesOn(count int, pool *model.Pool, config *model.HarnessConfig) []model.Sandbox {
	sandboxes := make([]model.Sandbox, count)
	for i := range sandboxes {
		sandboxes[i] = model.Sandbox{ID: "sbx-" + strconv.Itoa(i), ProjectID: "proj-1", CreatedByUserID: "user-1", PoolID: pool.ID, Pool: pool, HarnessConfigID: &config.ID, HarnessConfig: config}
	}
	return sandboxes
}

func encodedSandbox(t *testing.T, sandbox apimodel.Sandbox) string {
	t.Helper()
	out, err := json.Marshal(&sandbox)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// A listing converts a pool and a harness config once for all the sandboxes on
// it, and each row still reads as the sandbox does read alone, for every
// caller whose view of them is narrowed.
func TestAListedSandboxReadsAsItDoesAlone(t *testing.T) {
	config := &model.HarnessConfig{ID: "hc-1", Slug: "codex", Name: "Codex", Env: map[string]string{"TOKEN": "leak"},
		Files: []model.HarnessConfigFile{{Path: "/etc/x", Content: "leak"}}}
	other := &model.HarnessConfig{ID: "hc-2", Slug: "claude", Name: "Claude"}
	otherPool := secretPool()
	otherPool.ID, otherPool.Name = "pool-2", "other"
	sandboxes := append(sandboxesOn(2, secretPool(), config), sandboxesOn(2, otherPool, other)...)
	sandboxes = append(sandboxes, model.Sandbox{ID: "sbx-bare", ProjectID: "proj-1", CreatedByUserID: "user-1"})

	for name, ctx := range map[string]context.Context{
		"no principal": context.Background(),
		"discobox":     auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeSandbox, SandboxID: "sbx-1", ProjectID: "proj-1"}),
		"viewer":       auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: model.ProjectRoleView}),
	} {
		t.Run(name, func(t *testing.T) {
			listed, err := SandboxesToAPI(ctx, sandboxes, nil, nil, SandboxUpgradeBasis{})
			if err != nil {
				t.Fatal(err)
			}
			if len(listed) != len(sandboxes) {
				t.Fatalf("listed %d sandboxes, want %d", len(listed), len(sandboxes))
			}
			for i := range sandboxes {
				alone, err := SandboxToAPI(ctx, &sandboxes[i], model.SandboxReports{}, nil, SandboxUpgradeBasis{})
				if err != nil {
					t.Fatal(err)
				}
				if got, want := encodedSandbox(t, listed[i]), encodedSandbox(t, alone); got != want {
					t.Errorf("sandbox %d listed as\n%s\nwant\n%s", i, got, want)
				}
			}
		})
	}
}

// A listing converts a pool and a harness config once for all the sandboxes on
// them: the rows hold the same converted maps, which two conversions never do.
func TestAListingConvertsASharedPoolAndHarnessConfigOnce(t *testing.T) {
	config := &model.HarnessConfig{ID: "hc-1", Slug: "codex", Name: "Codex", Env: map[string]string{"NAME": "value"}}
	listed, err := SandboxesToAPI(t.Context(), sandboxesOn(3, secretPool(), config), nil, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatal(err)
	}
	resources := func(sandbox apimodel.Sandbox) uintptr {
		return reflect.ValueOf(sandbox.Pool.Value.Resources.Value).Pointer()
	}
	env := func(sandbox apimodel.Sandbox) uintptr {
		return reflect.ValueOf(sandbox.HarnessConfig.Value.Env.Value).Pointer()
	}
	if resources(listed[0]) == 0 || env(listed[0]) == 0 {
		t.Fatal("the first row has no pool resources or no harness env to compare")
	}
	for i, sandbox := range listed[1:] {
		if resources(sandbox) != resources(listed[0]) {
			t.Errorf("row %d has a pool converted again", i+1)
		}
		if env(sandbox) != env(listed[0]) {
			t.Errorf("row %d has a harness config converted again", i+1)
		}
	}
}
