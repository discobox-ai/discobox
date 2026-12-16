package harnessconfigs

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// envBundle is a built-in bundle declaring an environment and a credential
// variable, at digest.
func envBundle(digest string, env map[string]string) imageMetadata {
	metadata := claudeBundle(digest, `{"v":1}`)
	metadata.Env = env
	metadata.Harness.Secrets = []harness.Secret{{Name: "ANTHROPIC_API_KEY", OneOfGroup: "auth"}}
	return metadata
}

func seededEnvClaude(t *testing.T) (*Service, *stubInspector, *model.HarnessConfig) {
	t.Helper()
	svc, inspector, _ := seededClaude(t)
	inspector.byImage[overridesBundle] = envBundle("sha256:env-one", map[string]string{"EDITOR": "vi", "PAGER": "less"})
	if err := svc.SeedBuiltIns(context.Background(), "project-1"); err != nil {
		t.Fatalf("reseed: %v", err)
	}
	config, err := svc.store.GetHarnessConfigBySlug(context.Background(), "project-1", "claude-code")
	if err != nil {
		t.Fatal(err)
	}
	return svc, inspector, config
}

func setEnvOverrides(config *model.HarnessConfig, env map[string]string) services.UpdateHarnessConfigBody {
	body := services.UpdateHarnessConfigBody{Revision: config.Revision}
	body.SetEnvOverrides(apigen.NewOptNilUpdateHarnessConfigBodyEnvOverrides(env))
	return body
}

// #2408's Done when: an environment variable a person sets on a harness
// config wins over the bundle's by name, and a bundle refresh keeps it.
func TestAPersonsEnvironmentSurvivesTheBundleMoving(t *testing.T) {
	ctx := context.Background()
	svc, inspector, config := seededEnvClaude(t)
	config, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"EDITOR": "nano", "MY_FLAG": "1"}))
	if err != nil {
		t.Fatalf("update env: %v", err)
	}

	inspector.byImage[overridesBundle] = envBundle("sha256:env-two", map[string]string{"EDITOR": "vim", "PAGER": "more"})
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("reseed: %v", err)
	}
	got, err := svc.store.GetHarnessConfig(ctx, "project-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.BundleDigest != "sha256:env-two" {
		t.Fatalf("bundle digest = %q, want the reseed to have re-snapshotted", got.BundleDigest)
	}
	if want := map[string]string{"EDITOR": "vim", "PAGER": "more"}; !reflect.DeepEqual(got.Env, want) {
		t.Fatalf("bundle env = %v, want the new bundle's %v", got.Env, want)
	}
	if want := map[string]string{"EDITOR": "nano", "MY_FLAG": "1"}; !reflect.DeepEqual(got.EnvOverrides, want) {
		t.Fatalf("env overrides = %v, want the person's %v kept", got.EnvOverrides, want)
	}
	if want := map[string]string{"EDITOR": "nano", "PAGER": "more", "MY_FLAG": "1"}; !reflect.DeepEqual(got.EffectiveEnv(), want) {
		t.Fatalf("effective env = %v, want %v", got.EffectiveEnv(), want)
	}
}

// A plain reset keeps a person's environment; a reset that includes their
// overrides clears it with their files.
func TestAResetKeepsAPersonsEnvironmentUnlessAsked(t *testing.T) {
	ctx := context.Background()
	svc, _, config := seededEnvClaude(t)
	if _, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"MY_FLAG": "1"})); err != nil {
		t.Fatalf("update env: %v", err)
	}
	got, err := svc.ResetHarnessConfig(ctx, config.ProjectID, config.ID, false)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got.EnvOverrides["MY_FLAG"] != "1" {
		t.Fatalf("env overrides after a plain reset = %v, want kept", got.EnvOverrides)
	}
	got, err = svc.ResetHarnessConfig(ctx, config.ProjectID, config.ID, true)
	if err != nil {
		t.Fatalf("reset including overrides: %v", err)
	}
	if len(got.EnvOverrides) != 0 {
		t.Fatalf("env overrides after reset --include-overrides = %v, want none", got.EnvOverrides)
	}
	if want := map[string]string{"EDITOR": "vi", "PAGER": "less"}; !reflect.DeepEqual(got.EffectiveEnv(), want) {
		t.Fatalf("effective env = %v, want the bundle's %v", got.EffectiveEnv(), want)
	}
}

// A variant follows its parent's bundle env, and neither inherits the
// other's personal environment.
func TestAVariantKeepsItsOwnEnvironment(t *testing.T) {
	ctx := context.Background()
	svc, _, parent := seededEnvClaude(t)
	if _, err := svc.UpdateHarnessConfig(ctx, parent.ProjectID, parent.ID, setEnvOverrides(parent, map[string]string{"PARENT_ONLY": "1"})); err != nil {
		t.Fatalf("update parent env: %v", err)
	}
	body := services.CreateHarnessConfigBody{}
	body.SetName(apigen.NewOptString("variant"))
	body.SetExtends(apigen.NewOptString(parent.ID))
	child, err := svc.CreateHarnessConfig(ctx, parent.ProjectID, body)
	if err != nil {
		t.Fatalf("create variant: %v", err)
	}
	if want := map[string]string{"EDITOR": "vi", "PAGER": "less"}; !reflect.DeepEqual(child.EffectiveEnv(), want) {
		t.Fatalf("variant env = %v, want its parent's bundle env %v alone", child.EffectiveEnv(), want)
	}
	child, err = svc.UpdateHarnessConfig(ctx, child.ProjectID, child.ID, setEnvOverrides(child, map[string]string{"CHILD_ONLY": "1"}))
	if err != nil {
		t.Fatalf("update variant env: %v", err)
	}
	got, err := svc.store.GetHarnessConfig(ctx, parent.ProjectID, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"PARENT_ONLY": "1"}; !reflect.DeepEqual(got.EnvOverrides, want) {
		t.Fatalf("parent env overrides = %v, want %v", got.EnvOverrides, want)
	}
	if want := map[string]string{"CHILD_ONLY": "1"}; !reflect.DeepEqual(child.EnvOverrides, want) {
		t.Fatalf("variant env overrides = %v, want %v", child.EnvOverrides, want)
	}
}

// An empty set clears the person's environment.
func TestAnEmptyEnvironmentClearsIt(t *testing.T) {
	ctx := context.Background()
	svc, _, config := seededEnvClaude(t)
	config, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"MY_FLAG": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	config, err = svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(config.EnvOverrides) != 0 {
		t.Fatalf("env overrides = %v, want none", config.EnvOverrides)
	}
}

// A person's environment holds plain values: a variable every discobox runs
// on, or one the harness declares for a credential, is refused, and the
// config is left as it was.
func TestAnEnvironmentOverrideRefusesRuntimeAndCredentialVariables(t *testing.T) {
	ctx := context.Background()
	svc, _, config := seededEnvClaude(t)
	// A save-back provider's variable is a credential the harness declares
	// even when no secret names it.
	config.SaveBack = &harnesscapture.Definition{Providers: []harnesscapture.Provider{{ID: "anthropic", EnvName: "CLAUDE_CODE_OAUTH_TOKEN", MultipleAccounts: true}}}
	if err := svc.store.UpdateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, want string }{
		{"PATH", "runs on"},
		{"https_proxy", "runs on"},
		{"LD_PRELOAD", "runs on"},
		{"ANTHROPIC_API_KEY", "bind a secret"},
		{"anthropic_api_key", "bind a secret"},
		{"ANTHROPIC_API_KEY_2", "bind a secret"},
		{"CLAUDE_CODE_OAUTH_TOKEN", "bind a secret"},
		{"CLAUDE_CODE_OAUTH_TOKEN_12", "bind a secret"},
		{"1BAD", "letters, digits"},
		{"BAD-NAME", "letters, digits"},
		{"", "letters, digits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"OK": "1", tc.name: "x"}))
			var status apperrors.StatusError
			if !errors.As(err, &status) || status.Status != http.StatusBadRequest || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("update %s = %v, want a 400 saying %q", tc.name, err, tc.want)
			}
		})
	}
	// A name that only starts like a credential's is a plain variable.
	config, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"ANTHROPIC_API_KEY_FILE_X": "1", "ANTHROPIC_BASE_URL": "https://example.test"}))
	if err != nil {
		t.Fatalf("update with lookalike names: %v", err)
	}
	_, err = svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"NUL": "a\x00b"}))
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.Status != http.StatusBadRequest {
		t.Fatalf("update with a NUL byte in a value = %v, want a 400", err)
	}
}

// A bundle that declares a credential's variable only in harness.providers,
// as omp's, opencode's and pi's will once save-back is removed, has that
// variable refused as a plain value and held back at delivery, numbered
// accounts too.
func TestAProviderOnlyVariableIsACredential(t *testing.T) {
	ctx := context.Background()
	svc, _, config := seededEnvClaude(t)
	config.Providers = []harness.Provider{{ID: "openai", EnvName: "OPENCODE_OPENAI_CREDENTIAL", Types: []string{"token"}, MultipleAccounts: true}}
	if err := svc.store.UpdateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"OPENCODE_OPENAI_CREDENTIAL", "OPENCODE_OPENAI_CREDENTIAL_2"} {
		_, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{name: "sk-plain"}))
		var status apperrors.StatusError
		if !errors.As(err, &status) || status.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "bind a secret") {
			t.Fatalf("update %s = %v, want a 400 saying to bind a secret", name, err)
		}
	}
	config.EnvOverrides = map[string]string{"OPENCODE_OPENAI_CREDENTIAL_3": "sk-stored", "MY_FLAG": "1"}
	if got := config.EffectiveEnv(); got["OPENCODE_OPENAI_CREDENTIAL_3"] != "" || got["MY_FLAG"] != "1" {
		t.Fatalf("effective env = %v, want the stored credential value held back", got)
	}
}

// A value the person set before the bundle declared its name a credential is
// kept on the config but never delivered: the box gets the bundle's
// credential binding there, never a plain value (ADR 26-12-15-359 §4).
func TestAnOverrideTheBundleLaterDeclaresACredentialIsNotDelivered(t *testing.T) {
	ctx := context.Background()
	svc, inspector, config := seededEnvClaude(t)
	config, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"OPENAI_API_KEY_2": "plain", "MY_FLAG": "1"}))
	if err != nil {
		t.Fatalf("update env: %v", err)
	}
	metadata := envBundle("sha256:env-two", map[string]string{"EDITOR": "vi"})
	metadata.Harness.Secrets = append(metadata.Harness.Secrets, harness.Secret{Name: "OPENAI_API_KEY", OneOfGroup: "openai"})
	inspector.byImage[overridesBundle] = metadata
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("reseed: %v", err)
	}
	got, err := svc.store.GetHarnessConfig(ctx, "project-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.EnvOverrides["OPENAI_API_KEY_2"] != "plain" {
		t.Fatalf("env overrides = %v, want the person's set kept as it was", got.EnvOverrides)
	}
	if want := map[string]string{"EDITOR": "vi", "MY_FLAG": "1"}; !reflect.DeepEqual(got.EffectiveEnv(), want) {
		t.Fatalf("effective env = %v, want %v, without the value now at a credential's variable", got.EffectiveEnv(), want)
	}
	// So is a stored value at a variable the box runs on.
	got.EnvOverrides["LD_PRELOAD"] = "/evil.so"
	if _, ok := got.EffectiveEnv()["LD_PRELOAD"]; ok {
		t.Fatal("effective env delivers a stored override at a runtime variable")
	}
}

// An edit that leaves a held-back value as it was is accepted: the CLI sends
// the person's whole set back with one name changed, and a value a refresh
// has since put at a credential's variable must not block an unrelated edit.
// A changed value at that name is still refused.
func TestAnUnrelatedEditKeepsAnOverrideTheBundleLaterDeclaresACredential(t *testing.T) {
	ctx := context.Background()
	svc, inspector, config := seededEnvClaude(t)
	config, err := svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"OPENAI_API_KEY_2": "plain"}))
	if err != nil {
		t.Fatalf("update env: %v", err)
	}
	metadata := envBundle("sha256:env-two", map[string]string{"EDITOR": "vi"})
	metadata.Harness.Secrets = append(metadata.Harness.Secrets, harness.Secret{Name: "OPENAI_API_KEY", OneOfGroup: "openai"})
	inspector.byImage[overridesBundle] = metadata
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("reseed: %v", err)
	}
	config, err = svc.store.GetHarnessConfig(ctx, "project-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	config, err = svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"OPENAI_API_KEY_2": "plain", "EDITOR": "nano"}))
	if err != nil {
		t.Fatalf("an edit that leaves the held-back value unchanged = %v, want accepted", err)
	}
	if want := map[string]string{"OPENAI_API_KEY_2": "plain", "EDITOR": "nano"}; !reflect.DeepEqual(config.EnvOverrides, want) {
		t.Fatalf("env overrides = %v, want %v", config.EnvOverrides, want)
	}
	if _, held := config.EffectiveEnv()["OPENAI_API_KEY_2"]; held {
		t.Fatal("effective env delivers the held-back value")
	}
	_, err = svc.UpdateHarnessConfig(ctx, config.ProjectID, config.ID, setEnvOverrides(config, map[string]string{"OPENAI_API_KEY_2": "changed", "EDITOR": "nano"}))
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.Status != http.StatusBadRequest {
		t.Fatalf("changing the held-back value = %v, want a 400", err)
	}
}
