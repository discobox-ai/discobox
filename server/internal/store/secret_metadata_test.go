package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// Each secret-bound variable is sent what its secret's value records it to
// be (ADR 26-12-03-730): scopes and plan, for an oauth secret or a token
// alike. A variable whose secret records neither, or a raw binding, has none.
func TestSecretMetadataIsWhatEachBoundSecretRecords(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	for _, secret := range []model.Secret{
		{ID: "sec-recorded", ProjectID: "project-1", Name: "recorded", Type: model.SecretTypeToken, EncryptedValue: []byte(`{"token":"t","scopes":["user:inference","user:profile"],"subscriptionType":"max"}`)},
		{ID: "sec-bare", ProjectID: "project-1", Name: "bare", Type: model.SecretTypeToken, EncryptedValue: []byte(`{"token":"t"}`)},
	} {
		if err := s.CreateSecret(ctx, &secret); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.SecretMetadata(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1"}, []model.SandboxSecret{
		{SecretID: "sec-recorded", EnvName: "CLAUDE_CODE_OAUTH_TOKEN", Sentinel: "s-1"},
		{SecretID: "sec-bare", EnvName: "GH_TOKEN", Sentinel: "s-2"},
		{SecretID: "sec-recorded", EnvName: "RAW", Sentinel: "s-3", Raw: "env"},
		{SecretID: "sec-gone", EnvName: "GONE", Sentinel: "s-4"},
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	claude, ok := got["CLAUDE_CODE_OAUTH_TOKEN"]
	if len(got) != 1 || !ok || claude.SubscriptionType != "max" || !slices.Equal(claude.Scopes, []string{"user:inference", "user:profile"}) {
		t.Fatalf("secret metadata = %v", got)
	}
}
