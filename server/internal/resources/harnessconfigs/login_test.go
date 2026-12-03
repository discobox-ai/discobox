package harnessconfigs

import (
	"context"
	"net/http"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

func TestSaveHarnessLoginChecksRevisionAndUsesOwnedSecret(t *testing.T) {
	s, cfg, _ := captureFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"})
	input := apigen.SaveHarnessLoginBody{
		Revision: cfg.Revision,
		Files:    []apigen.HarnessLoginFile{{Path: "~/.fixture", Content: `{"model":"desktop"}`}},
		Credentials: []apigen.HarnessLoginCredential{{
			Provider: "fixture", EnvName: "API_TOKEN", Type: apigen.HarnessLoginCredentialTypeToken,
			Value: apigen.HarnessLoginValue{Token: "desktop-token"}, Account: apigen.NewOptString("desktop-user"),
		}},
	}
	revision, err := s.SaveHarnessLogin(ctx, cfg.ProjectID, cfg.ID, input)
	if err != nil || revision != cfg.Revision+1 {
		t.Fatalf("initial save returned revision %d and error %v", revision, err)
	}
	_, err = s.SaveHarnessLogin(ctx, cfg.ProjectID, cfg.ID, input)
	if status, ok := err.(interface{ StatusCode() int }); !ok || status.StatusCode() != http.StatusConflict {
		t.Fatalf("expected conflict on replay, got %v", err)
	}
	stored, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Revision != revision || len(stored.ConfiguredSecretIDs) != 1 || len(stored.ConfiguredFiles) != 1 {
		t.Fatal("save did not commit one owned secret and file at the new revision")
	}
	secretID := stored.ConfiguredSecretIDs[0]
	secret, err := s.store.GetSecret(ctx, cfg.ProjectID, secretID)
	if err != nil {
		t.Fatal(err)
	}
	if secret.MaxBindingTTL != 0 || secret.AllowReveal || secret.Account != "desktop-user" {
		t.Fatal("saved secret has incorrect lifetime, consent, or metadata")
	}

	input.Revision = revision
	input.Credentials[0].Account = apigen.OptString{}
	input.Credentials[0].Value.Token = "replacement-token"
	if _, err := s.SaveHarnessLogin(ctx, cfg.ProjectID, cfg.ID, input); err != nil {
		t.Fatal(err)
	}
	replaced, err := s.store.GetSecret(ctx, cfg.ProjectID, secretID)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Account != "" || replaced.ValueGeneration() == secret.ValueGeneration() {
		t.Fatal("in-place replacement should clear omitted metadata and advance generation")
	}
}
