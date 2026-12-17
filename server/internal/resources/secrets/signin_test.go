package secrets_test

import (
	"net/http"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A sign-in made from a client changes only by signing in again or signing
// out (ADR 26-12-15-359 §2): the secret and binding APIs refuse to change
// its value, routes, raw opt-in, binding limit, lifetime, refresh command or value expiry, to delete it, or
// to make, change or remove a binding of it on its config. What else a person does with it is theirs.
func TestASignInChangesOnlyBySigningInOrOut(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newTestServiceWithStore(t)
	cfg := &model.HarnessConfig{ProjectID: "project-1", Slug: "acme", Name: "Acme", Bundle: "registry.example.com/acme:v1"}
	if err := st.CreateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	signIn := &model.Secret{
		ProjectID: "project-1", Name: "ACME_OAUTH_TOKEN", Type: "oauth",
		EncryptedValue:        []byte(`{"token":"access","refreshToken":"refresh","tokenUrl":"https://auth.example.com/token","clientId":"acme"}`),
		Routes:                []model.SecretRoute{{Hosts: []string{"api.example.com"}}},
		SignInHarnessConfigID: cfg.ID, SignInProvider: "acme",
	}
	if err := st.CreateSecret(ctx, signIn); err != nil {
		t.Fatal(err)
	}
	onConfig := &model.SecretBinding{ProjectID: "project-1", SecretID: signIn.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: cfg.ID, Use: true, EnvName: "ACME_OAUTH_TOKEN"}
	if _, err := st.PutTargetUseBinding(ctx, onConfig, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	elsewhere := &model.SecretBinding{ProjectID: "project-1", SecretID: signIn.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "ACME_TOKEN"}
	if err := st.CreateSecretBinding(ctx, elsewhere, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}

	for name, body := range map[string]services.UpdateSecretBody{
		"its value":  {Value: apigen.NewOptSecretValue(apigen.SecretValue{Token: apigen.NewOptString("other")})},
		"its routes": {Routes: apigen.NewOptNilSecretRouteInputArray([]apigen.SecretRouteInput{{Hosts: []string{"evil.example.com"}}})},
		"raw":        {AllowRaw: apigen.NewOptBool(true)},
		// Each would end or stall it: a limit lapses its config binding,
		// a lifetime or a command asks for a value only signing in gives.
		"a binding limit":   {MaxBindingTTLSeconds: apigen.NewOptInt64(60)},
		"a lifetime":        {TtlSeconds: apigen.NewOptInt64(60)},
		"a refresh command": {RefreshCommand: apigen.NewOptNilStringArray([]string{"login"})},
	} {
		if _, err := svc.UpdateSecret(ctx, "project-1", signIn.ID, body); !isStatus(err, http.StatusConflict) {
			t.Fatalf("editing %s: err = %v, want 409", name, err)
		}
	}
	if _, err := svc.RefreshSecret(ctx, "project-1", signIn.ID, services.RefreshSecretBody{Value: "other", Via: apigen.RefreshSecretBodyViaEntered}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("refreshing its value: err = %v, want 409", err)
	}
	if err := svc.DeleteSecret(ctx, "project-1", signIn.ID); !isStatus(err, http.StatusConflict) {
		t.Fatalf("deleting it: err = %v, want 409", err)
	}
	if _, err := svc.UpdateSecretBinding(ctx, "project-1", onConfig.ID, services.UpdateSecretBindingBody{EnvVar: apigen.NewOptString("OTHER")}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("editing its config binding: err = %v, want 409", err)
	}
	if _, err := svc.DeleteSecretBinding(ctx, "project-1", onConfig.ID); !isStatus(err, http.StatusConflict) {
		t.Fatalf("removing its config binding: err = %v, want 409", err)
	}
	// A second binding on its config would deliver it at a variable
	// save-back does not know it covers.
	if _, err := svc.CreateSecretBinding(ctx, "project-1", services.CreateSecretBindingBody{
		Secret: signIn.ID, TargetKind: apigen.CreateSecretBindingBodyTargetKindHarnessConfig, Target: apigen.NewOptString(cfg.ID), EnvVar: apigen.NewOptString("ACME_OTHER_TOKEN"),
	}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("binding it on its config at another variable: err = %v, want 409", err)
	}

	renamed, err := svc.UpdateSecret(ctx, "project-1", signIn.ID, services.UpdateSecretBody{Name: apigen.NewOptString("acme-login")})
	if err != nil || renamed.Name != "acme-login" {
		t.Fatalf("renaming it: %+v, %v", renamed, err)
	}
	if _, err := svc.DeleteSecretBinding(ctx, "project-1", elsewhere.ID); err != nil {
		t.Fatalf("removing a person's other binding of it: %v", err)
	}
	stored, err := st.GetSecret(ctx, "project-1", signIn.ID)
	if err != nil {
		t.Fatal(err)
	}
	value, err := st.OpenSecretValue(ctx, stored)
	if err != nil {
		t.Fatal(err)
	}
	if value.TokenURL != "https://auth.example.com/token" || len(stored.Routes) != 1 || stored.Routes[0].Hosts[0] != "api.example.com" || stored.AllowRaw {
		t.Fatalf("the sign-in changed: %+v, %+v", stored, value)
	}
}
