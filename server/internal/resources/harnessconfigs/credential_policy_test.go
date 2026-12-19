package harnessconfigs

import (
	"testing"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// A config apply narrows each sign-in on the config by its provider's routes,
// durably and once however often it runs, and never touches another secret
// bound to the config: one a box once saved there is an ordinary bound secret
// now, and keeps the routes it has (ADR 26-12-18-506 §4).
func TestRouteSyncNarrowsSignInsAndNothingElse(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	signIn := signInOf(t, s.store, cfg, "acme-key")
	signIn.Routes = []model.SecretRoute{{Hosts: []string{"*"}, Paths: []string{"/public/**"}}, {Hosts: []string{"api.example.com"}, Paths: []string{"/public/status"}}}
	if err := s.store.UpdateSecret(ctx, signIn); err != nil {
		t.Fatal(err)
	}
	// What a box saved before save-back was removed, bound at the OAuth
	// provider's variable with a route of its own.
	saved := &model.Secret{ID: "sec-saved", ProjectID: cfg.ProjectID, Name: "saved", Type: "token",
		Routes: []model.SecretRoute{{Hosts: []string{"*"}}}, EncryptedValue: []byte(`{"token":"test-secret"}`)}
	if err := s.store.CreateSecret(ctx, saved); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Transaction(ctx, func(tx *store.Store, db *gorm.DB) error {
		return s.bindHarnessSecret(ctx, tx, db, cfg, "ACME_OAUTH_TOKEN", saved)
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.store.Transaction(ctx, func(tx *store.Store, db *gorm.DB) error { return s.syncSignInRoutes(ctx, tx, db, cfg) }); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.store.GetSecret(ctx, cfg.ProjectID, signIn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.RouteConstraints) != 1 {
		t.Fatalf("sign-in constraints = %+v, want one, however often the sync runs", got.RouteConstraints)
	}
	lists := store.RouteLists(got, &model.SecretBinding{}, nil)
	if allowed, _ := secretroute.Decide(lists, secretroute.Request{Method: "GET", Host: "evil.example", URL: "https://evil.example/a"}); allowed {
		t.Fatal("off-provider destination allowed")
	}
	if allowed, _ := secretroute.Decide(lists, secretroute.Request{Method: "GET", Host: "api.example.com", URL: "https://api.example.com/private/x"}); allowed {
		t.Fatal("the sync widened the sign-in's own allow list")
	}
	kept, err := s.store.GetSecret(ctx, cfg.ProjectID, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept.RouteConstraints) != 0 || len(kept.Routes) != 1 || kept.Routes[0].Hosts[0] != "*" {
		t.Fatalf("saved secret = routes %+v, constraints %+v; want it as it was", kept.Routes, kept.RouteConstraints)
	}
}
