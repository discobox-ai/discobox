package services

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func keyProvider(env string) harness.Provider {
	return harness.Provider{ID: strings.ToLower(env), EnvName: env, Types: []string{harness.CredentialToken}}
}

func requiredSecret(name, group string) model.HarnessConfigSecret {
	return model.HarnessConfigSecret{Name: name, Required: true, OneOfGroup: group}
}

func TestJudgeHarnessSignIn(t *testing.T) {
	manual := keyProvider("AZURE_KEY")
	manual.ManualRoutes = "each deployment has its own host"
	numbered := keyProvider("OMP_KEY")
	numbered.MultipleAccounts = true
	grouped := []model.HarnessConfigSecret{requiredSecret("API_KEY", "auth"), requiredSecret("OAUTH_TOKEN", "auth")}

	for name, tt := range map[string]struct {
		config       model.HarnessConfig
		delivered    []string
		needed       bool
		unmet        [][]string
		clientSignIn bool
	}{
		"neither secrets nor providers": {},
		"an optional secret is no need": {
			config: model.HarnessConfig{Secrets: []model.HarnessConfigSecret{{Name: "EXTRA"}}},
		},
		"one group is one need": {
			config: model.HarnessConfig{Secrets: grouped, Providers: []harness.Provider{keyProvider("API_KEY")}},
			needed: true, unmet: [][]string{{"API_KEY", "OAUTH_TOKEN"}}, clientSignIn: true,
		},
		"either of a group meets it": {
			config: model.HarnessConfig{Secrets: grouped}, delivered: []string{"OAUTH_TOKEN"}, needed: true,
		},
		"ungrouped secrets are needs of their own": {
			config:    model.HarnessConfig{Secrets: []model.HarnessConfigSecret{requiredSecret("ONE", ""), requiredSecret("TWO", "")}},
			delivered: []string{"ONE"}, needed: true, unmet: [][]string{{"TWO"}},
		},
		"any one provider is enough": {
			config:    model.HarnessConfig{Providers: []harness.Provider{keyProvider("A"), keyProvider("B")}},
			delivered: []string{"B"}, needed: true,
		},
		"no provider has a credential": {
			config:    model.HarnessConfig{Providers: []harness.Provider{keyProvider("A"), keyProvider("B")}},
			delivered: []string{"GH_TOKEN"}, needed: true, unmet: [][]string{{"A", "B"}}, clientSignIn: true,
		},
		"required secrets decide over providers": {
			config: model.HarnessConfig{
				Secrets: []model.HarnessConfigSecret{requiredSecret("ONE", "")}, Providers: []harness.Provider{keyProvider("A")},
			},
			delivered: []string{"A"}, needed: true, unmet: [][]string{{"ONE"}},
		},
		"sign-in optional": {
			config: model.HarnessConfig{SignInOptional: true, Secrets: grouped, Providers: []harness.Provider{keyProvider("A")}},
		},
		"only a provider with no fixed destination": {
			config: model.HarnessConfig{Providers: []harness.Provider{manual}},
			needed: true, unmet: [][]string{{"AZURE_KEY"}},
		},
		"a numbered account of a provider that takes several": {
			config: model.HarnessConfig{Providers: []harness.Provider{numbered}}, delivered: []string{"OMP_KEY_2"}, needed: true,
		},
		"a numbered account of one that takes one": {
			config: model.HarnessConfig{Providers: []harness.Provider{keyProvider("A")}}, delivered: []string{"A_2"},
			needed: true, unmet: [][]string{{"A"}}, clientSignIn: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := JudgeHarnessSignIn(&tt.config, tt.delivered)
			if got.Needed != tt.needed || !reflect.DeepEqual(got.Unmet, tt.unmet) || got.ClientSignIn != tt.clientSignIn {
				t.Fatalf("needed %v, unmet %v, client sign-in %v; want %v, %v, %v",
					got.Needed, got.Unmet, got.ClientSignIn, tt.needed, tt.unmet, tt.clientSignIn)
			}
			if got.SignedOut() != (len(tt.unmet) > 0) {
				t.Fatalf("signed out = %v with unmet %v", got.SignedOut(), got.Unmet)
			}
		})
	}
}

// The bundles this repository ships: opencode and shell run without a login,
// and every other one is signed out until it has one.
func TestShippedHarnessesNeedingASignIn(t *testing.T) {
	for id, needed := range map[string]bool{
		"claude-code": true, "codex-cli": true, "copilot": true, "omp": true, "pi": true, "opencode": false, "shell": false,
	} {
		data, err := os.ReadFile("../../../harness/" + id + "/image.json")
		if err != nil {
			t.Fatal(err)
		}
		var metadata struct{ Harness harness.Image }
		if err := json.Unmarshal(data, &metadata); err != nil {
			t.Fatal(err)
		}
		config := model.HarnessConfig{Slug: id, Name: metadata.Harness.Name, SignInOptional: metadata.Harness.SignInOptional, Providers: metadata.Harness.Providers}
		for _, secret := range metadata.Harness.Secrets {
			config.Secrets = append(config.Secrets, model.HarnessConfigSecret{Name: secret.Name, Required: secret.Required, OneOfGroup: secret.OneOfGroup})
		}
		got := JudgeHarnessSignIn(&config, nil)
		if got.SignedOut() != needed || got.ClientSignIn != needed {
			t.Errorf("%s: signed out %v, client sign-in %v; want %v", id, got.SignedOut(), got.ClientSignIn, needed)
		}
	}
}

func TestDeliveredVariablesLeavesOutAWithheldRawValue(t *testing.T) {
	bindings := store.EffectiveBindings{Use: []store.EffectiveBinding{
		{Binding: model.SecretBinding{EnvName: "BROKERED"}},
		{Binding: model.SecretBinding{EnvName: "RAW", Raw: "env"}},
	}}
	if got := DeliveredVariables(bindings, false); !reflect.DeepEqual(got, []string{"BROKERED"}) {
		t.Errorf("without raw values = %v", got)
	}
	if got := DeliveredVariables(bindings, true); !reflect.DeepEqual(got, []string{"BROKERED", "RAW"}) {
		t.Errorf("with raw values = %v", got)
	}
}

func TestSignInWarningNamesTheCommand(t *testing.T) {
	signedOut := HarnessSignIn{Config: &model.HarnessConfig{Name: "Acme\x1b[31m", Slug: "acme"}, Needed: true, Unmet: [][]string{{"A", "B"}, {"C"}}}
	warning := signedOut.Warning()
	for _, want := range []string{"discobox secret bind SECRET --harness acme --as VARIABLE", "A or B", "C"} {
		if !strings.Contains(warning, want) {
			t.Errorf("warning %q does not say %q", warning, want)
		}
	}
	if strings.Contains(warning, "\x1b") {
		t.Errorf("warning carries the name's escape: %q", warning)
	}
	signedOut.ClientSignIn = true
	if warning := signedOut.Warning(); !strings.Contains(warning, "discobox admin harness login acme") {
		t.Errorf("warning %q does not name the sign-in", warning)
	}
}
