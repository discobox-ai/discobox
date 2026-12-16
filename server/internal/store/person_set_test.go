package store_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// Whose an address or an image is follows whoever last named one: a write by a
// person that keeps it keeps the record, and one by anybody else that replaces
// it takes it back.
func TestPersonSetFollowsWhoLastNamedTheAddress(t *testing.T) {
	ctx := context.Background()
	person := model.WithPersonWrite(ctx)
	s, _ := newTestStoreWithDB(t, true)

	value := func(tokenURL, token string) []byte {
		t.Helper()
		data, err := json.Marshal(model.SecretValue{Token: token, RefreshToken: "r", TokenURL: tokenURL, ClientID: "c"}) //nolint:gosec // G117: a test value, sealed by the store
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err := s.CreateSecret(ctx, &model.Secret{ID: "sec-1", ProjectID: "project-1", Name: "oauth", Type: model.SecretTypeOAuth, EncryptedValue: value("https://a.example/token", "1")}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		ctx  context.Context
		url  string
		want bool
	}{
		{"a person replaces the value at the same address", person, "https://a.example/token", false},
		{"a person moves the address", person, "https://b.example/token", true},
		{"a person renews it there", person, "https://b.example/token", true},
		{"the operator names it again", ctx, "https://b.example/token", false},
	} {
		secret, err := s.GetSecret(ctx, "project-1", "sec-1")
		if err != nil {
			t.Fatal(err)
		}
		secret.EncryptedValue = value(step.url, step.name)
		if err := s.UpdateSecret(step.ctx, secret); err != nil {
			t.Fatal(err)
		}
		if secret, err = s.GetSecret(ctx, "project-1", "sec-1"); err != nil {
			t.Fatal(err)
		}
		if secret.PersonSet != step.want {
			t.Fatalf("%s: PersonSet = %v, want %v", step.name, secret.PersonSet, step.want)
		}
	}

	if err := s.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: "hc-1", ProjectID: "project-1", Name: "own", Slug: "own", Bundle: "registry.example/a:1"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name   string
		ctx    context.Context
		bundle string
		want   bool
	}{
		{"a person edits another field", person, "registry.example/a:1", false},
		{"a person names a bundle", person, "registry.example/b:1", true},
		{"the server writes it back", ctx, "registry.example/b:1", true},
		{"the operator names a bundle", ctx, "registry.example/c:1", false},
	} {
		config, err := s.GetHarnessConfig(ctx, "project-1", "hc-1")
		if err != nil {
			t.Fatal(err)
		}
		config.Bundle = step.bundle
		if err := s.UpdateHarnessConfig(step.ctx, config); err != nil {
			t.Fatal(err)
		}
		if config, err = s.GetHarnessConfig(ctx, "project-1", "hc-1"); err != nil {
			t.Fatal(err)
		}
		if config.PersonSet != step.want {
			t.Fatalf("%s: PersonSet = %v, want %v", step.name, config.PersonSet, step.want)
		}
	}

	// A variant is whoever's its parent is, whoever makes or refreshes it.
	parent, err := s.GetHarnessConfig(ctx, "project-1", "hc-1")
	if err != nil {
		t.Fatal(err)
	}
	for i, personParent := range []bool{true, false} {
		parent.PersonSet = personParent
		id := []string{"hc-2", "hc-3"}[i]
		variant := &model.HarnessConfig{ID: id, ProjectID: "project-1", Name: id, Slug: id, ExtendsID: &parent.ID}
		variant.InheritBundle(parent)
		writer := ctx
		if !personParent {
			writer = person
		}
		if err := s.CreateHarnessConfig(writer, variant); err != nil {
			t.Fatal(err)
		}
		if variant.PersonSet != personParent {
			t.Fatalf("variant of a parent with PersonSet %v has %v", personParent, variant.PersonSet)
		}
	}
}
