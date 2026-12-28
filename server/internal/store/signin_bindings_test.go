package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// signInConfig makes a harness config whose two variables are one oneOfGroup,
// with a sign-in on it at OAUTH_TOKEN when signedIn.
func signInConfig(t *testing.T, s *store.Store, id string, signedIn bool) *model.SecretBinding {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: id, ProjectID: "project-1", Slug: id, Name: id, RunCommand: []string{"x"},
		Secrets: []model.HarnessConfigSecret{{Name: "API_KEY", OneOfGroup: "auth"}, {Name: "OAUTH_TOKEN", OneOfGroup: "auth"}, {Name: "OTHER"}}}); err != nil {
		t.Fatal(err)
	}
	if !signedIn {
		return nil
	}
	secret := &model.Secret{ID: "signin-" + id, ProjectID: "project-1", Name: "signin-" + id, Type: model.SecretTypeOAuth,
		SignInHarnessConfigID: id, SignInProvider: "vendor", Claims: map[string]string{"accountId": "acct-1"},
		Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}, EncryptedValue: []byte(`{"token":"access-token-value","refreshToken":"refresh-token-value","scopes":["a"]}`)}
	if err := s.CreateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	return createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: id, Use: true, EnvName: "OAUTH_TOKEN"})
}

func onConfigs(own string, attached ...string) *model.Sandbox {
	return &model.Sandbox{ID: "sb-1", ProjectID: "project-1", AttachedHarnessConfigIDs: attached,
		SandboxManifest: model.SandboxManifest{HarnessConfigID: &own}}
}

// A sign-in beats every binding at its variable outside the harness configs
// (ADR 26-12-15-359 §3): each stays, listed with why it does not apply, what
// it delegates still applies, and it applies again once the sign-in is gone.
func TestASignInBeatsEveryBindingOutsideTheConfigs(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	hour := now.Add(time.Hour)
	for name, binding := range map[string]model.SecretBinding{
		"the box's own":   {TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1", Use: true},
		"also delegating": {TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1", Use: true, Delegate: true},
		"raw":             {TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1", Use: true, Raw: "env"},
		"an addition":     {TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1", Use: true, Adds: true, ExpiresAt: &hour},
		"the project's":   {TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _, secret := bindingFixture(t)
			signIn := signInConfig(t, s, "signed-in", true)
			binding.SecretID, binding.EnvName = secret.ID, "OAUTH_TOKEN"
			other := createBinding(t, s, &binding)
			box := onConfigs("signed-in")
			effective, err := s.ResolveSandboxBindings(ctx, box, now)
			if err != nil {
				t.Fatal(err)
			}
			applied, ok := effective.UseFor(model.UseSlot{EnvName: "OAUTH_TOKEN"})
			if !ok || applied.Binding.ID != signIn.ID || len(applied.Additions) != 0 {
				t.Fatalf("OAUTH_TOKEN = %+v, want the sign-in alone", applied)
			}
			if len(effective.Unapplied) != 1 || effective.Unapplied[0].Binding.ID != other.ID || !strings.Contains(effective.Unapplied[0].NotApplied, "sign-in on harness config signed-in") {
				t.Fatalf("unapplied = %+v, want the other binding, naming the sign-in", effective.Unapplied)
			}
			if delegates := len(effective.Delegate) == 1; delegates != binding.Delegate {
				t.Fatalf("delegate = %+v", effective.Delegate)
			}
			beneath, err := s.ResolveSandboxBindingsBeneathSignIns(ctx, box, now)
			if err != nil {
				t.Fatal(err)
			}
			if applied, ok := beneath.UseFor(model.UseSlot{EnvName: "OAUTH_TOKEN"}); !ok || applied.Binding.ID != other.ID {
				t.Fatalf("beneath the sign-in = %+v, want the other binding", applied)
			}
			if err := s.DeleteSecret(ctx, "project-1", signIn.SecretID); err != nil {
				t.Fatal(err)
			}
			effective, err = s.ResolveSandboxBindings(ctx, box, now)
			if err != nil {
				t.Fatal(err)
			}
			if applied, ok := effective.UseFor(model.UseSlot{EnvName: "OAUTH_TOKEN"}); !ok || applied.Binding.ID != other.ID || len(effective.Unapplied) != 0 {
				t.Fatalf("after sign-out = %+v, want the other binding applying again", effective)
			}
		})
	}
}

// Per oneOfGroup the first config that binds any of its variables decides, the
// box's own before those attached (ADR 26-12-15-359 §3), so a sign-in never
// overrides what the box's own config binds and at most one applies.
func TestTheFirstConfigBindingAGroupDecidesItsSignIn(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		ownSignedIn bool
		ownBinds    string
		attached    []string
		want        string
	}{
		"own sign-in":                          {ownSignedIn: true, attached: []string{"b"}, want: "own"},
		"own binds nothing":                    {attached: []string{"b", "c"}, want: "b"},
		"own binds the variable":               {ownBinds: "OAUTH_TOKEN", attached: []string{"b"}},
		"own binds a sibling":                  {ownBinds: "API_KEY", attached: []string{"b"}},
		"own binds a sibling's account":        {ownBinds: "API_KEY_2", attached: []string{"b"}},
		"own binds outside the group":          {ownBinds: "OTHER", attached: []string{"b"}, want: "b"},
		"own sign-in beside its own sibling":   {ownSignedIn: true, ownBinds: "API_KEY", want: "own"},
		"own sign-in beside an account of its": {ownSignedIn: true, ownBinds: "OAUTH_TOKEN_2", want: "own"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _, secret := bindingFixture(t)
			signInConfig(t, s, "own", tc.ownSignedIn)
			for _, id := range tc.attached {
				signInConfig(t, s, id, true)
			}
			if tc.ownBinds != "" {
				createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: "own", Use: true, EnvName: tc.ownBinds})
			}
			effective, err := s.ResolveSandboxBindings(ctx, onConfigs("own", tc.attached...), time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, signIn := range effective.SignIns {
				got += signIn.Config.ID
			}
			if got != tc.want {
				t.Fatalf("applying sign-ins on %q, want %q", got, tc.want)
			}
		})
	}
}

// The metadata of an applying sign-in names its provider, type, claims and
// what it displaces; one that does not apply is an ordinary credential.
func TestSecretMetadataNamesTheSignInThatApplies(t *testing.T) {
	ctx := context.Background()
	s, _, _, secret := bindingFixture(t)
	signIn := signInConfig(t, s, "own", true)
	sibling := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1", Use: true, EnvName: "OAUTH_TOKEN_2"})
	rows := []model.SandboxSecret{
		{SecretID: signIn.SecretID, BindingID: signIn.ID, EnvName: "OAUTH_TOKEN", Sentinel: "s-1"},
		{SecretID: secret.ID, BindingID: sibling.ID, EnvName: "OAUTH_TOKEN_2", Sentinel: "s-2"},
	}
	got, err := s.SecretMetadata(ctx, onConfigs("own"), rows, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	entry := got["OAUTH_TOKEN"]
	if len(got) != 1 || entry.SignIn == nil || entry.SignIn.Provider != "vendor" || entry.SignIn.Type != model.SecretTypeOAuth ||
		entry.SignIn.Claims["accountId"] != "acct-1" || !slices.Equal(entry.Scopes, []string{"a"}) ||
		!slices.Equal(entry.SignIn.Displaces, []string{"API_KEY", "OAUTH_TOKEN_2"}) {
		t.Fatalf("metadata = %+v, sign-in %+v", got, entry.SignIn)
	}
	createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: "hc-1", Use: true, EnvName: "API_KEY"})
	got, err = s.SecretMetadata(ctx, onConfigs("hc-1", "own"), rows, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if got["OAUTH_TOKEN"].SignIn != nil {
		t.Fatalf("a sign-in the box's own config outranks is marked: %+v", got)
	}
}

// A claim that holds the login's token never goes into a box, whatever the
// bundle declared it to be.
func TestSecretMetadataLeavesOutAClaimHoldingTheToken(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := bindingFixture(t)
	signIn := signInConfig(t, s, "own", true)
	secret, err := s.GetSecret(ctx, "project-1", signIn.SecretID)
	if err != nil {
		t.Fatal(err)
	}
	secret.Claims = map[string]string{"accountId": "acct-1", "leak": "x.refresh-token-value.y", "access": "access-token-value"}
	if err := s.UpdateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if stored, err := s.GetSecret(ctx, "project-1", signIn.SecretID); err != nil || len(stored.Claims) != 3 {
		t.Fatalf("stored claims = %v, %v", stored, err)
	}
	rows := []model.SandboxSecret{{SecretID: signIn.SecretID, BindingID: signIn.ID, EnvName: "OAUTH_TOKEN", Sentinel: "s-1"}}
	got, err := s.SecretMetadata(ctx, onConfigs("own"), rows, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if claims := got["OAUTH_TOKEN"].SignIn.Claims; len(claims) != 1 || claims["accountId"] != "acct-1" {
		t.Fatalf("claims = %v, want the account ID alone", claims)
	}
}
