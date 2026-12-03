package secrets_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func TestRevealRequiresDirectUserAndSeparateConsent(t *testing.T) {
	svc, _ := newResolveFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"})
	input := apigen.CreateSecretBody{
		Name: "desktop login", Type: apigen.CreateSecretBodyTypeToken,
		AllowRaw: apigen.NewOptBool(true),
		Value:    apigen.SecretValue{Token: apigen.NewOptString("sample-token")},
	}
	secret, err := svc.CreateSecret(ctx, "project-1", input)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RevealSecret(ctx, secret.ProjectID, secret.ID)
	assertRevealStatus(t, err, http.StatusForbidden)

	input.Name = "revealable login"
	input.AllowReveal = apigen.NewOptBool(true)
	secret, err = svc.CreateSecret(ctx, "project-1", input)
	if err != nil {
		t.Fatal(err)
	}
	for _, principal := range []auth.Principal{
		{Type: auth.PrincipalTypeUser, UserID: "user-1", Issuer: "issuer"},
		{Type: auth.PrincipalTypeSandbox, UserID: "user-1", SandboxID: "sandbox-1"},
		{Type: auth.PrincipalTypePool, PoolID: "pool-1"},
	} {
		_, err := svc.RevealSecret(auth.WithPrincipal(ctx, principal), secret.ProjectID, secret.ID)
		assertRevealStatus(t, err, http.StatusForbidden)
	}
	got, err := svc.RevealSecret(ctx, secret.ProjectID, secret.ID)
	if err != nil || got.Token != "sample-token" || got.Revision != secret.Revision || got.ExpiresAt.IsSet() {
		t.Fatalf("unexpected reveal result, error = %v", err)
	}
}

func TestRevealUsesPersistedOAuthRenewal(t *testing.T) {
	svc, st := newResolveFixture(t)
	upstream := newOAuthTokenServer(t, "new-access", "rotated-refresh", 28800)
	secret := mustOAuthSecret(t, st, "desktop oauth", model.SecretValue{
		Token: "old-access", RefreshToken: "old-refresh", ClientID: "test-client", TokenURL: upstream.server.URL,
		AccessTokenExpiresAt: time.Now().Add(-time.Minute).UnixMilli(),
	})
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"})
	secret.AllowReveal = true
	if err := st.UpdateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	got, err := svc.RevealSecret(ctx, secret.ProjectID, secret.ID)
	if err != nil || got.Token != "new-access" || upstream.calls.Load() != 1 {
		t.Fatalf("expected renewed token, error = %v", err)
	}
	stored, err := st.GetSecret(ctx, secret.ProjectID, secret.ID)
	if err != nil {
		t.Fatal(err)
	}
	value, err := st.OpenSecretValue(ctx, stored)
	if err != nil {
		t.Fatal(err)
	}
	if value.RefreshToken != "rotated-refresh" || got.Revision != stored.Revision ||
		got.ExpiresAt.Or(time.Time{}).UnixMilli() != value.AccessTokenExpiresAt {
		t.Fatal("reveal and persisted credential are out of sync")
	}
}

func assertRevealStatus(t *testing.T, err error, code int) {
	t.Helper()
	status, ok := err.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != code {
		t.Fatalf("wanted status %d, got %v", code, err)
	}
}
