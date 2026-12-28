package sandboxes

import (
	"bytes"
	"context"
	"strings"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/sandboxexport"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

const signInCommand = "discobox admin harness login codex"

// harnessNeedingLogin is a codex harness config that needs OPENAI_API_KEY.
func harnessNeedingLogin(t *testing.T, st *store.Store) *model.HarnessConfig {
	t.Helper()
	config := configuredHarness(t, st, "codex", "Codex")
	config.Secrets = []model.HarnessConfigSecret{{Name: "OPENAI_API_KEY", Required: true}}
	config.Providers = []harness.Provider{{
		ID: "openai", EnvName: "OPENAI_API_KEY", Types: []string{harness.CredentialToken},
		Routes: []harness.Route{{Hosts: []string{"api.openai.com"}}},
	}}
	if err := st.UpdateHarnessConfig(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	return config
}

func signInWarnings(warnings []string) int {
	count := 0
	for _, warning := range warnings {
		if strings.Contains(warning, signInCommand) {
			count++
		}
	}
	return count
}

func TestCreateWarnsOfASignedOutHarness(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(t *testing.T, st *store.Store, config *model.HarnessConfig, input *services.CreateSandboxBody)
		// brokered gives the service the credential broker a create's own
		// bindings are prepared by.
		brokered bool
		want     int
	}{
		"nothing delivers a login": {want: 1},
		"an empty variable": {want: 1, prepare: func(_ *testing.T, _ *store.Store, _ *model.HarnessConfig, input *services.CreateSandboxBody) {
			input.Config.Value.Env = serverapi.NewOptSandboxCreateConfigEnv(serverapi.SandboxCreateConfigEnv{"OPENAI_API_KEY": ""})
		}},
		"the discobox's own variable": {prepare: func(_ *testing.T, _ *store.Store, _ *model.HarnessConfig, input *services.CreateSandboxBody) {
			input.Config.Value.Env = serverapi.NewOptSandboxCreateConfigEnv(serverapi.SandboxCreateConfigEnv{"OPENAI_API_KEY": "sk-1"})
		}},
		"a binding on the discobox": {brokered: true, prepare: func(t *testing.T, st *store.Store, _ *model.HarnessConfig, input *services.CreateSandboxBody) {
			input.Bindings = []serverapi.SandboxBindingInput{{
				Secret: bearerSecret(t, st, "openai", "").ID, Use: serverapi.NewOptBool(true), EnvVar: serverapi.NewOptString("OPENAI_API_KEY"),
			}}
		}},
		"a binding on the harness": {prepare: func(t *testing.T, st *store.Store, config *model.HarnessConfig, _ *services.CreateSandboxBody) {
			bindUse(t, st, bearerSecret(t, st, "openai", "").ID, model.SecretBindingTargetHarnessConfig, config.ID, "OPENAI_API_KEY")
		}},
		"a binding on the project": {prepare: func(t *testing.T, st *store.Store, _ *model.HarnessConfig, _ *services.CreateSandboxBody) {
			bindUse(t, st, bearerSecret(t, st, "openai", "").ID, model.SecretBindingTargetProject, "project-1", "OPENAI_API_KEY")
		}},
		"a harness that runs without one": {prepare: func(t *testing.T, st *store.Store, config *model.HarnessConfig, _ *services.CreateSandboxBody) {
			config.SignInOptional = true
			if err := st.UpdateHarnessConfig(context.Background(), config); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, svc, st, _ := transferFixture(t)
			if tt.brokered {
				// It only holds the broker's leases, so any database serves.
				db, err := database.New(database.Config{DSN: ":memory:"})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				if err := db.Migrate(ctx); err != nil {
					t.Fatal(err)
				}
				member, err := cluster.Join(ctx, db.Write, cluster.Options{SingleNode: true})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(member.Leave)
				svc.SetSecrets(resourcesecrets.NewService(st, member, sandbox.EndpointPolicy{}))
			}
			config := harnessNeedingLogin(t, st)
			input := services.CreateSandboxBody{
				HarnessName: serverapi.NewOptString("codex"),
				Config:      serverapi.NewOptSandboxCreateConfig(serverapi.SandboxCreateConfig{Name: serverapi.NewOptString("box")}),
			}
			if tt.prepare != nil {
				tt.prepare(t, st, config, &input)
			}
			created, err := svc.CreateSandbox(ctx, "project-1", input)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if got := signInWarnings(created.Warnings); got != tt.want {
				t.Fatalf("warnings = %q, want %d naming the sign-in", created.Warnings, tt.want)
			}
			read, err := svc.GetSandbox(ctx, "project-1", created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if signInWarnings(read.Warnings) != 0 {
				t.Fatalf("a later read still warns: %q", read.Warnings)
			}
		})
	}
}

// An import warns as a create does, and not when the archive's binding finds
// its secret here.
func TestImportWarnsOfASignedOutHarness(t *testing.T) {
	for _, bound := range []bool{false, true} {
		ctx, svc, st, _ := transferFixture(t)
		harnessNeedingLogin(t, st)
		if bound {
			bearerSecret(t, st, "openai", "")
		}
		archive := exportArchive(t, func(m *sandboxexport.Manifest) {
			m.Sandbox.Secrets = []sandboxexport.SecretBinding{{Env: "OPENAI_API_KEY", Secret: "openai"}}
		}, nil)
		result, err := svc.ImportSandbox(ctx, "project-1", bytes.NewReader(archive), services.SandboxImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		want := 1
		if bound {
			want = 0
		}
		if got := signInWarnings(result.Warnings); got != want {
			t.Errorf("secret here %v: warnings = %q, want %d naming the sign-in", bound, result.Warnings, want)
		}
	}
}
