package harnessconfigs

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func oneSignInState(t *testing.T, s *Service, query services.HarnessSignInStatesQuery) services.HarnessSignIn {
	t.Helper()
	states, _, err := s.ListHarnessSignInStates(asOperator(), "project-1", query)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("states = %+v, want one", states)
	}
	return states[0]
}

// A sign-in meets the harness's need, and a sign-out leaves it unmet again.
func TestSignInStateFollowsTheSignIn(t *testing.T) {
	s, _, cfg := signInFixture(t)
	want := [][]string{{"ACME_OAUTH_TOKEN", "ACME_API_KEY"}}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); !got.Needed || !got.ClientSignIn || !reflect.DeepEqual(got.Unmet, want) {
		t.Fatalf("before a sign-in = %+v, want %v unmet", got, want)
	}
	if _, err := s.SignInHarnessConfig(asOperator(), cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatal(err)
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); !got.Needed || got.SignedOut() {
		t.Fatalf("after a sign-in = %+v, want signed in", got)
	}
	if _, err := s.SignOutHarnessConfig(asOperator(), cfg.ProjectID, cfg.ID, "acme-key"); err != nil {
		t.Fatal(err)
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); !got.SignedOut() {
		t.Fatalf("after a sign-out = %+v, want signed out", got)
	}
}

// A secret bound to the project reaches every discobox on the harness.
func TestSignInStateCountsAProjectBinding(t *testing.T) {
	s, _, cfg := signInFixture(t)
	secret := &model.Secret{
		ProjectID: cfg.ProjectID, Name: "key", Type: model.SecretTypeToken,
		Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}, EncryptedValue: []byte(`{"token":"k"}`),
	}
	if err := s.store.CreateSecret(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateSecretBinding(context.Background(), &model.SecretBinding{
		ProjectID: cfg.ProjectID, SecretID: secret.ID, TargetKind: model.SecretBindingTargetProject, TargetID: cfg.ProjectID,
		Use: true, EnvName: "ACME_API_KEY",
	}, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); got.SignedOut() {
		t.Fatalf("state = %+v, want signed in by the project's binding", got)
	}
}

// The variables a launch sets itself count, and a harness is named as a create
// names it.
func TestSignInStatesQuery(t *testing.T) {
	s, _, cfg := signInFixture(t)
	other := &model.HarnessConfig{ProjectID: cfg.ProjectID, Slug: "plain", Name: "Plain", Bundle: "registry.example.com/plain:v1", BundleDigest: "sha256:two"}
	if err := s.store.CreateHarnessConfig(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	states, _, err := s.ListHarnessSignInStates(asOperator(), cfg.ProjectID, services.HarnessSignInStatesQuery{})
	if err != nil || len(states) != 2 {
		t.Fatalf("states = %+v, %v; want both harnesses", states, err)
	}
	for _, selector := range []string{cfg.Slug, cfg.Name, cfg.ID} {
		got := oneSignInState(t, s, services.HarnessSignInStatesQuery{Harness: selector, Variables: []string{"ACME_API_KEY"}})
		if got.Config.ID != cfg.ID || got.SignedOut() {
			t.Errorf("%s with its key set = %+v, want acme signed in", selector, got)
		}
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{Harness: "acme", Variables: []string{"GH_TOKEN"}}); !got.SignedOut() {
		t.Errorf("acme with another variable set = %+v, want signed out", got)
	}
	_, _, err = s.ListHarnessSignInStates(asOperator(), cfg.ProjectID, services.HarnessSignInStatesQuery{Harness: "nope"})
	wantStatus(t, err, http.StatusNotFound, "an unknown harness")
}

// Who may sign in is what the sign-in route itself lets through.
func TestSignInStatesSayWhoMaySignIn(t *testing.T) {
	s, _, cfg := signInFixture(t)
	person := func(role string) auth.Principal {
		return auth.Principal{Type: auth.PrincipalTypePerson, UserID: auth.PersonUserID("https://idp.example.com", "a"), ProjectRole: role}
	}
	for name, tt := range map[string]struct {
		principal auth.Principal
		want      bool
	}{
		"the operator":       {auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1", Scopes: []string{auth.ScopeAll}}, true},
		"a project admin":    {person(model.ProjectRoleAdmin), true},
		"a project member":   {person(model.ProjectRoleMember), false},
		"a workload":         {auth.Principal{Type: auth.PrincipalTypeWorkload, UserID: "oidc:x:y"}, false},
		"an asserted person": {auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-2", Issuer: "discobot"}, false},
	} {
		_, may, err := s.ListHarnessSignInStates(auth.WithPrincipal(context.Background(), tt.principal), cfg.ProjectID, services.HarnessSignInStatesQuery{})
		if err != nil || may != tt.want {
			t.Errorf("%s: may sign in = %v, %v; want %v", name, may, err, tt.want)
		}
	}
}
