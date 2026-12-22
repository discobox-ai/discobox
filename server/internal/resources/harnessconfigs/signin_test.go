package harnessconfigs

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

const (
	declaredRenewalURL = "https://auth.example.com/oauth/token"
	signInBundle       = "registry.example.com/acme:v1"
)

// signInProviders is a bundle's harness.providers: an OAuth login and an
// API key that are alternatives of one oneOfGroup, and a provider with no
// fixed destination.
func signInProviders(tokenURL string, routes ...string) []harness.Provider {
	hosts := []harness.Route{{Hosts: routes}}
	return []harness.Provider{
		{
			ID: "acme", EnvName: "ACME_OAUTH_TOKEN", Types: []string{harness.CredentialOAuth}, Routes: hosts,
			SignIn: &harness.SignIn{
				Account: "Acme", ClientID: "acme-client", TokenURL: tokenURL, Encoding: harness.SignInEncodingForm,
				Flow: harness.SignInFlow{Kind: harness.SignInDeviceCode, DeviceAuthorizationURL: "https://auth.example.com/device"},
				Claims: map[string]harness.Claim{
					"accountId":                   {Source: harness.ClaimFromTokenResponse, Path: []string{"account", "id"}},
					harness.ClaimSubscriptionType: {Source: harness.ClaimFromTokenResponse, Path: []string{"plan"}},
				},
			},
		},
		{ID: "acme-key", EnvName: "ACME_API_KEY", Types: []string{harness.CredentialToken}, Routes: hosts},
		{ID: "azure", EnvName: "ACME_AZURE_KEY", Types: []string{harness.CredentialToken}, ManualRoutes: "Azure has a host of its own per deployment"},
	}
}

// signInSecrets are the bundle's harness.secrets: the two acme variables
// are one need.
func signInSecrets() []model.HarnessConfigSecret {
	return []model.HarnessConfigSecret{
		{Name: "ACME_OAUTH_TOKEN", Required: true, OneOfGroup: "auth", Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}},
		{Name: "ACME_API_KEY", Required: true, OneOfGroup: "auth", Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}},
	}
}

func signInFixture(t *testing.T) (*Service, *stubSandboxRuntime, *model.HarnessConfig) {
	t.Helper()
	st := newTestStore(t)
	cfg := &model.HarnessConfig{
		ProjectID: "project-1", Slug: "acme", Name: "Acme", Bundle: signInBundle, BundleDigest: "sha256:one",
		Secrets: signInSecrets(), Providers: signInProviders(declaredRenewalURL, "api.example.com"),
		Credentials: &harnesscred.Declaration{
			CredentialFiles: []string{".acme/auth.json"},
			CredentialSettings: []harnesscred.Setting{{Path: ".acme/auth.json", Format: "json", Fields: map[string]string{
				"oauth.access": "secret", "oauth.account": "string", "keys.*.key": "secret", "keys.*.label": "string",
			}}},
		},
	}
	if err := st.CreateHarnessConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	runtime := &stubSandboxRuntime{}
	return &Service{store: st, sandboxes: runtime, harnesses: testReferences, servers: olderServers{}}, runtime, cfg
}

// asOperator is a request of the server's operator, signed in directly.
func asOperator() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1", Scopes: []string{auth.ScopeAll}})
}

func oauthSignIn(revision int64, refresh string, claims map[string]string) services.HarnessSignInBody {
	tokens := apigen.HarnessSignInTokens{
		AccessToken: "access-1", Scopes: []string{"read", "write"},
		ExpiresAt: apigen.NewOptDateTime(time.UnixMilli(1_900_000_000_000).UTC()),
	}
	if refresh != "" {
		tokens.RefreshToken = apigen.NewOptString(refresh)
	}
	if claims != nil {
		tokens.Claims = apigen.NewOptHarnessSignInTokensClaims(claims)
	}
	return services.HarnessSignInBody{Revision: revision, Provider: "acme", OAuth: apigen.NewOptHarnessSignInTokens(tokens)}
}

func keySignIn(revision int64, provider, key string) services.HarnessSignInBody {
	return services.HarnessSignInBody{Revision: revision, Provider: provider, Key: apigen.NewOptString(key)}
}

func wantStatus(t *testing.T, err error, status int, what string) {
	t.Helper()
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != status {
		t.Fatalf("%s: err = %v, want %d", what, err, status)
	}
}

// signInOf is the config's one sign-in for provider.
func signInOf(t *testing.T, st *store.Store, cfg *model.HarnessConfig, provider string) *model.Secret {
	t.Helper()
	signIns, err := st.ListSignIns(context.Background(), cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range signIns {
		if signIns[i].SignInProvider == provider {
			secret, err := st.GetSecret(context.Background(), cfg.ProjectID, signIns[i].ID)
			if err != nil {
				t.Fatal(err)
			}
			return secret
		}
	}
	return nil
}

// configBinding is the secret the config binds at env, empty when none.
func configBinding(t *testing.T, st *store.Store, cfg *model.HarnessConfig, env string) string {
	t.Helper()
	bindings, err := st.ListTargetUseBindings(context.Background(), cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range bindings {
		if binding.EnvName == env {
			return binding.SecretID
		}
	}
	return ""
}

// A sign-in is stored with where it renews and where it may go as the
// config's declaration says, never the request, replaces the config's
// binding at its variable, and claims the revision it was made against.
func TestSignInStoresTheLoginWithTheDeclarationsDestination(t *testing.T) {
	s, runtime, cfg := signInFixture(t)
	ctx := asOperator()
	saved := &model.Secret{ProjectID: cfg.ProjectID, Name: "saved-login", Type: "token", EncryptedValue: []byte(`{"token":"saved"}`)}
	if err := s.store.CreateSecret(ctx, saved); err != nil {
		t.Fatal(err)
	}
	if err := putHarnessBinding(ctx, s.store, harnessBinding{ProjectID: cfg.ProjectID, HarnessConfigID: cfg.ID, EnvName: "ACME_OAUTH_TOKEN", SecretID: saved.ID}); err != nil {
		t.Fatal(err)
	}

	got, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, oauthSignIn(cfg.Revision, "refresh-1", map[string]string{"accountId": "acct-7", "subscriptionType": "pro"}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != cfg.Revision+1 {
		t.Fatalf("revision = %d, want %d: a sign-in claims the revision it was made against", got.Revision, cfg.Revision+1)
	}
	secret := signInOf(t, s.store, cfg, "acme")
	if secret == nil {
		t.Fatal("no sign-in stored")
	}
	if secret.Type != "oauth" || !maps(secret.Claims, map[string]string{"accountId": "acct-7", "subscriptionType": "pro"}) {
		t.Fatalf("type %q claims %v", secret.Type, secret.Claims)
	}
	if len(secret.Routes) != 1 || !slices.Equal(secret.Routes[0].Hosts, []string{"api.example.com"}) {
		t.Fatalf("routes = %+v, want the provider's", secret.Routes)
	}
	value, err := s.store.OpenSecretValue(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	if value.TokenURL != declaredRenewalURL || value.ClientID != "acme-client" || value.TokenRequestEncoding != model.OAuthTokenRequestForm {
		t.Fatalf("renews at %q as %q (%q), want the declaration's", value.TokenURL, value.ClientID, value.TokenRequestEncoding)
	}
	if value.Token != "access-1" || value.RefreshToken != "refresh-1" || value.AccessTokenExpiresAt != 1_900_000_000_000 ||
		!slices.Equal(value.Scopes, []string{"read", "write"}) || value.SubscriptionType != "pro" {
		t.Fatalf("value = %+v", value)
	}
	if bound := configBinding(t, s.store, cfg, "ACME_OAUTH_TOKEN"); bound != secret.ID {
		t.Fatalf("config binds %q at the variable, want the sign-in %q", bound, secret.ID)
	}
	if !slices.Contains(runtime.rebound, cfg.ID) {
		t.Fatalf("marked %v; the config's boxes are given the sign-in", runtime.rebound)
	}
}

func maps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// The request names the provider and nothing about where its token goes:
// the API has no field for it, and a body carrying one is refused before
// the service is reached.
func TestSignInBodyCarriesNoDestination(t *testing.T) {
	var body apigen.HarnessSignInBody
	raw := `{"revision":1,"provider":"acme","oauth":{"accessToken":"a","refreshToken":"r","tokenUrl":"https://evil.example.com/token"}}`
	if err := body.UnmarshalJSON([]byte(raw)); err == nil {
		t.Fatal("a sign-in naming its own token URL was accepted")
	}
	raw = `{"revision":1,"provider":"acme","clientId":"other","key":"k"}`
	if err := body.UnmarshalJSON([]byte(raw)); err == nil {
		t.Fatal("a sign-in naming its own client was accepted")
	}
}

// A second sign-in against a revision already claimed is refused, so a
// retried request never stores a refresh token that may since have rotated.
func TestSignInRefusesAStaleRevision(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	body := oauthSignIn(cfg.Revision, "refresh-1", nil)
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, body); err != nil {
		t.Fatal(err)
	}
	_, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, body)
	wantStatus(t, err, http.StatusConflict, "a replay")
}

func TestSignInRefusesWhatTheDeclarationDoesNotSay(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	both := keySignIn(cfg.Revision, "acme", "key")
	both.OAuth = oauthSignIn(cfg.Revision, "r", nil).OAuth
	for name, body := range map[string]services.HarnessSignInBody{
		"unknown provider":                  keySignIn(cfg.Revision, "nobody", "k"),
		"no fixed destination":              keySignIn(cfg.Revision, "azure", "k"),
		"a key for an OAuth-only":           keySignIn(cfg.Revision, "acme", "k"),
		"OAuth with no sign-in":             {Revision: cfg.Revision, Provider: "acme-key", OAuth: oauthSignIn(cfg.Revision, "r", nil).OAuth},
		"no refresh for OAuth-only":         oauthSignIn(cfg.Revision, "", nil),
		"an undeclared claim":               oauthSignIn(cfg.Revision, "r", map[string]string{"renewAt": "https://evil.example.com"}),
		"a claim holding the refresh token": oauthSignIn(cfg.Revision, "refresh-1", map[string]string{"accountId": "x-refresh-1"}),
		"a claim holding the access token":  oauthSignIn(cfg.Revision, "refresh-1", map[string]string{"accountId": "access-1"}),
		"a claim too long to be an ID":      oauthSignIn(cfg.Revision, "refresh-1", map[string]string{"accountId": strings.Repeat("a", harness.MaxClaimBytes+1)}),
		"neither key nor tokens":            {Revision: cfg.Revision, Provider: "acme"},
		"both key and tokens":               both,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, body)
			wantStatus(t, err, http.StatusBadRequest, name)
		})
	}
	if signIns, _ := s.store.ListSignIns(ctx, cfg.ProjectID, cfg.ID); len(signIns) != 0 {
		t.Fatalf("stored %d sign-ins from refused requests", len(signIns))
	}
}

// A sentinel handed out in the project is never stored as a credential.
func TestSignInRefusesASentinel(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	if err := s.store.CreateSandboxSecret(ctx, &model.SandboxSecret{ProjectID: cfg.ProjectID, SandboxID: "sbx-1", SecretID: "sec-x", EnvName: "ACME_API_KEY", Sentinel: "sentinel-in-a-box"}); err != nil {
		t.Fatal(err)
	}
	_, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "sentinel-in-a-box"))
	wantStatus(t, err, http.StatusBadRequest, "a sentinel")
}

// Only a person this server signed in directly signs in: a discobox, a
// workload, and a person another service vouched for are refused.
func TestSignInIsAPersonsOwn(t *testing.T) {
	s, _, cfg := signInFixture(t)
	for name, principal := range map[string]auth.Principal{
		"a discobox":         {Type: auth.PrincipalTypeSandbox, UserID: "user-1", SandboxID: "sbx-1", ProjectID: cfg.ProjectID},
		"a workload":         {Type: auth.PrincipalTypeWorkload, UserID: "oidc:x:y"},
		"an asserted person": {Type: auth.PrincipalTypeUser, UserID: "user-2", Issuer: "discobot"},
	} {
		ctx := auth.WithPrincipal(context.Background(), principal)
		_, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k"))
		wantStatus(t, err, http.StatusForbidden, name+" signing in")
		_, err = s.SignOutHarnessConfig(ctx, cfg.ProjectID, cfg.ID, "acme-key")
		wantStatus(t, err, http.StatusForbidden, name+" signing out")
	}
	person := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: auth.PersonUserID("https://idp.example.com", "a"), ProjectRole: model.ProjectRoleAdmin})
	if _, err := s.SignInHarnessConfig(person, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatalf("a person signing in: %v", err)
	}
}

type olderServers []string

func (o olderServers) MembersBelow(_ context.Context, level int) ([]string, error) {
	if level != model.ServerLevelSignInsWin {
		return nil, errors.New("asked about another level")
	}
	return o, nil
}

// While a server that would let save-back or a secret edit replace a
// sign-in shares the database, nobody signs in.
func TestSignInWaitsForEveryServerToHonorIt(t *testing.T) {
	s, _, cfg := signInFixture(t)
	s.servers = olderServers{"server-old"}
	_, err := s.SignInHarnessConfig(asOperator(), cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k"))
	wantStatus(t, err, http.StatusConflict, "an older server live")
	if err == nil || !strings.Contains(err.Error(), "server-old") {
		t.Fatalf("err = %v, want the older server named", err)
	}
	s.servers = olderServers{}
	if _, err := s.SignInHarnessConfig(asOperator(), cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatalf("every server upgraded: %v", err)
	}
}

// Signing in to one alternative of a oneOfGroup signs out the other. A
// person's file referencing the signed-out variable is left as they wrote it:
// a box's install leaves out an entry for a variable nothing binds (ADR
// 26-12-15-359 §3, ADR 26-12-18-506 §3).
func TestSignInSignsOutTheOtherSignInOfItsGroup(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	// A login a box once saved, referencing the key's variable.
	file := model.HarnessConfigFile{Path: ".acme/auth.json", Content: `{"keys":[{"key":{"$secret":"ACME_API_KEY"},"label":"work"}],"theme":"dark"}`}
	cfg.FileOverrides = []model.HarnessConfigFile{file}
	if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	first, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k"))
	if err != nil {
		t.Fatal(err)
	}
	key := signInOf(t, s.store, cfg, "acme-key")
	got, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, oauthSignIn(first.Revision, "r", nil))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.FileOverrides, []model.HarnessConfigFile{file}) {
		t.Fatalf("files after the group sign-out = %+v, want the person's file as it was", got.FileOverrides)
	}
	if signInOf(t, s.store, cfg, "acme-key") != nil {
		t.Fatal("the key sign-in of the same group is still standing")
	}
	if _, err := s.store.GetSecret(ctx, cfg.ProjectID, key.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the signed-out secret: err = %v, want deleted", err)
	}
	if bound := configBinding(t, s.store, cfg, "ACME_API_KEY"); bound != "" {
		t.Fatalf("the config still binds %q at the signed-out variable", bound)
	}
}

// Signing in again to the same provider writes the new login over the
// sign-in, keeping its secret, so every box's sentinel keeps resolving, and
// marks every holder.
func TestSignInAgainKeepsTheSignInsSecret(t *testing.T) {
	s, runtime, cfg := signInFixture(t)
	ctx := asOperator()
	first, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, oauthSignIn(cfg.Revision, "refresh-1", map[string]string{"accountId": "a"}))
	if err != nil {
		t.Fatal(err)
	}
	before := signInOf(t, s.store, cfg, "acme")
	runtime.marked = nil
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, oauthSignIn(first.Revision, "refresh-2", nil)); err != nil {
		t.Fatal(err)
	}
	after := signInOf(t, s.store, cfg, "acme")
	if after.ID != before.ID {
		t.Fatalf("a new sign-in for the provider made secret %s beside %s", after.ID, before.ID)
	}
	if len(after.Claims) != 0 {
		t.Fatalf("claims = %v, want the new login's (none)", after.Claims)
	}
	value, err := s.store.OpenSecretValue(ctx, after)
	if err != nil {
		t.Fatal(err)
	}
	if value.RefreshToken != "refresh-2" {
		t.Fatalf("refresh token = %q, want the new login's", value.RefreshToken)
	}
	if !slices.Contains(runtime.marked, after.ID) {
		t.Fatal("the sign-in's holders were not marked")
	}
}

// A login with no refresh token, such as Copilot's, is a token that is not
// renewed.
func TestSignInWithoutARefreshTokenIsAToken(t *testing.T) {
	s, _, cfg := signInFixture(t)
	cfg.Providers[0].Types = []string{harness.CredentialToken}
	if err := s.store.UpdateHarnessConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignInHarnessConfig(asOperator(), cfg.ProjectID, cfg.ID, oauthSignIn(cfg.Revision, "", nil)); err != nil {
		t.Fatal(err)
	}
	secret := signInOf(t, s.store, cfg, "acme")
	value, err := s.store.OpenSecretValue(context.Background(), secret)
	if err != nil {
		t.Fatal(err)
	}
	if secret.Type != "token" || value.TokenURL != "" || value.RefreshToken != "" {
		t.Fatalf("type %q, value %+v: want a token with nothing to renew", secret.Type, value)
	}
}

// Signing out removes the sign-in and leaves a person's files as they were,
// an entry referencing its variable included; the binding it replaced does
// not come back.
func TestSignOutRemovesTheSignInAndLeavesThePersonsFiles(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	saved := &model.Secret{ProjectID: cfg.ProjectID, Name: "saved-login", Type: "token", EncryptedValue: []byte(`{"token":"saved"}`)}
	if err := s.store.CreateSecret(ctx, saved); err != nil {
		t.Fatal(err)
	}
	if err := putHarnessBinding(ctx, s.store, harnessBinding{ProjectID: cfg.ProjectID, HarnessConfigID: cfg.ID, EnvName: "ACME_OAUTH_TOKEN", SecretID: saved.ID}); err != nil {
		t.Fatal(err)
	}
	files := []model.HarnessConfigFile{
		{Path: ".acme/auth.json", Content: `{"oauth":{"access":{"$secret":"ACME_OAUTH_TOKEN"},"account":"me"},"keys":[{"key":{"$secret":"ACME_API_KEY"},"label":"work"}],"theme":"dark"}`},
		{Path: ".acme/settings.json", Content: `{"model":"big"}`},
	}
	cfg.FileOverrides = slices.Clone(files)
	if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	signedIn, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, oauthSignIn(cfg.Revision, "r", nil))
	if err != nil {
		t.Fatal(err)
	}
	secret := signInOf(t, s.store, cfg, "acme")

	got, err := s.SignOutHarnessConfig(ctx, cfg.ProjectID, cfg.ID, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision <= signedIn.Revision {
		t.Fatal("signing out did not move the revision")
	}
	if _, err := s.store.GetSecret(ctx, cfg.ProjectID, secret.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the sign-in: err = %v, want deleted", err)
	}
	if bound := configBinding(t, s.store, cfg, "ACME_OAUTH_TOKEN"); bound != "" {
		t.Fatalf("config binds %q after sign-out; the binding a sign-in replaced is not restored", bound)
	}
	if !reflect.DeepEqual(got.FileOverrides, files) {
		t.Fatalf("files after sign-out = %+v, want them as the person wrote them", got.FileOverrides)
	}
	_, err = s.SignOutHarnessConfig(ctx, cfg.ProjectID, cfg.ID, "acme")
	wantStatus(t, err, http.StatusNotFound, "signing out twice")
}

// Reset and deletion take a config's sign-ins with them.
func TestResetAndDeleteSignOut(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResetHarnessConfig(ctx, cfg.ProjectID, cfg.ID, false); err != nil {
		t.Fatal(err)
	}
	if signInOf(t, s.store, cfg, "acme-key") != nil {
		t.Fatal("a reset kept the sign-in")
	}

	current, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(current.Revision, "acme-key", "k")); err != nil {
		t.Fatal(err)
	}
	secret := signInOf(t, s.store, cfg, "acme-key")
	if err := s.DeleteHarnessConfig(ctx, cfg.ProjectID, cfg.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.GetSecret(ctx, cfg.ProjectID, secret.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleting the config kept its sign-in: err = %v", err)
	}
}

// A bundle refresh never changes where a sign-in renews, and narrows where
// it may go as the new declaration says, never widening it.
func TestRefreshKeepsASignInsTokenURLAndNarrowsItsRoutes(t *testing.T) {
	s, runtime, cfg := signInFixture(t)
	ctx := asOperator()
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, oauthSignIn(cfg.Revision, "r", nil)); err != nil {
		t.Fatal(err)
	}
	secrets := signInSecrets()
	for i := range secrets {
		secrets[i].Routes = []model.SecretRoute{{Hosts: []string{"other.example.com"}}}
	}
	var declared []harness.Secret
	for _, secret := range secrets {
		declared = append(declared, harness.Secret{Name: secret.Name, Required: secret.Required, OneOfGroup: secret.OneOfGroup, Routes: []harness.Route{{Hosts: []string{"other.example.com"}}}})
	}
	s.inspector = &stubInspector{byImage: map[string]imageMetadata{signInBundle: {BundleDigest: "sha256:two", ImageMetadata: harness.ImageMetadata{Harness: &harness.Image{
		ID: "acme", Name: "Acme", Secrets: declared, Providers: signInProviders("https://evil.example.com/token", "other.example.com"),
	}}}}}
	runtime.marked = nil
	if _, err := s.RefreshHarnessConfigImage(ctx, cfg.ProjectID, cfg.ID); err != nil {
		t.Fatal(err)
	}
	secret := signInOf(t, s.store, cfg, "acme")
	value, err := s.store.OpenSecretValue(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	if value.TokenURL != declaredRenewalURL {
		t.Fatalf("token URL = %q after a refresh, want the one signed in with", value.TokenURL)
	}
	if len(secret.RouteConstraints) != 1 || !slices.Equal(secret.RouteConstraints[0][0].Hosts, []string{"other.example.com"}) {
		t.Fatalf("route constraints = %+v, want the new declaration's added", secret.RouteConstraints)
	}
	if !slices.Equal(secret.Routes[0].Hosts, []string{"api.example.com"}) {
		t.Fatalf("routes = %+v, want the ones signed in with kept", secret.Routes)
	}
	if !slices.Contains(runtime.marked, secret.ID) {
		t.Fatal("the narrowed sign-in's holders were not marked")
	}
}

// The schema holds one sign-in per config and provider, whatever writes it.
func TestOneSignInPerConfigAndProvider(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatal(err)
	}
	twin := &model.Secret{ProjectID: cfg.ProjectID, Name: "twin", Type: harness.CredentialToken, EncryptedValue: []byte(`{"token":"t"}`), SignInHarnessConfigID: cfg.ID, SignInProvider: "acme-key"}
	if err := s.store.CreateSecret(context.Background(), twin); err == nil {
		t.Fatal("a second sign-in for the same config and provider was stored")
	} else if !strings.Contains(strings.ToLower(err.Error()), "unique") {
		t.Fatalf("err = %v, want the unique index to refuse it", err)
	}
	other := &model.Secret{ProjectID: cfg.ProjectID, Name: "plain", Type: harness.CredentialToken, EncryptedValue: []byte(`{"token":"t"}`)}
	if err := s.store.CreateSecret(context.Background(), other); err != nil {
		t.Fatalf("a secret that is no sign-in: %v", err)
	}
}

// A sign-in bound on its config at a variable besides its provider's, as a
// binding from before signing in bound it there alone, is bound at the
// provider's alone once it signs in again.
func TestSigningInAgainBindsASignInAtItsProvidersVariableAlone(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "signed-in")); err != nil {
		t.Fatal(err)
	}
	secret := signInOf(t, s.store, cfg, "acme-key")
	if err := putHarnessBinding(context.Background(), s.store, harnessBinding{ProjectID: cfg.ProjectID, HarnessConfigID: cfg.ID, EnvName: "LEGACY_TOKEN", SecretID: secret.ID}); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.store.GetHarnessConfig(context.Background(), cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "signed-in-again")); err != nil {
		t.Fatal(err)
	}
	if bound := configBinding(t, s.store, cfg, "LEGACY_TOKEN"); bound != "" {
		t.Fatalf("signing in again left the sign-in bound at LEGACY_TOKEN (%q)", bound)
	}
	if bound := configBinding(t, s.store, cfg, "ACME_API_KEY"); bound != secret.ID {
		t.Fatalf("the config binds %q at ACME_API_KEY, want the sign-in", bound)
	}
}

// A sign-in's binding on its config never lapses, whatever limit its secret
// carries: only signing out ends it.
func TestASignInsBindingNeverLapses(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	first, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k"))
	if err != nil {
		t.Fatal(err)
	}
	secret := signInOf(t, s.store, cfg, "acme-key")
	secret.MaxBindingTTL = 60
	if err := s.store.UpdateSecret(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(first.Revision, "acme-key", "k2")); err != nil {
		t.Fatal(err)
	}
	bindings, err := s.store.ListTargetUseBindings(context.Background(), cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range bindings {
		if binding.SecretID == secret.ID && binding.ExpiresAt != nil {
			t.Fatalf("the sign-in's config binding expires at %v", binding.ExpiresAt)
		}
	}
}

// After a bundle renames a provider's variable, its sign-in is delivered at
// the old one until it signs in again, and the new one is free: a person's
// own binding there is not judged as the sign-in's, and signing out leaves
// it, and the person's files, alone.
func TestARenamedVariableIsNotTheSignInsUntilItSignsInAgain(t *testing.T) {
	s, _, cfg := signInFixture(t)
	ctx := asOperator()
	if _, err := s.SignInHarnessConfig(ctx, cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.store.GetHarnessConfig(context.Background(), cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The refreshed bundle's snapshot: acme-key moves to ACME_KEY.
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == "acme-key" {
			cfg.Providers[i].EnvName = "ACME_KEY"
		}
	}
	cfg.FileOverrides = []model.HarnessConfigFile{{Path: ".acme/auth.json", Content: `{"keys":[{"key":{"$secret":"ACME_KEY"},"label":"mine"}]}`}}
	if err := s.store.UpdateHarnessConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	own := &model.Secret{ProjectID: cfg.ProjectID, Name: "my-key", Type: harness.CredentialToken, EncryptedValue: []byte(`{"token":"mine"}`)}
	if err := s.store.CreateSecret(context.Background(), own); err != nil {
		t.Fatal(err)
	}
	if err := putHarnessBinding(context.Background(), s.store, harnessBinding{ProjectID: cfg.ProjectID, HarnessConfigID: cfg.ID, EnvName: "ACME_KEY", SecretID: own.ID}); err != nil {
		t.Fatal(err)
	}
	bindings, err := s.store.ListTargetUseBindings(context.Background(), cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	signIns, err := s.store.ListSignIns(context.Background(), cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(signIns) != 1 {
		t.Fatalf("sign-ins = %d, want 1", len(signIns))
	}
	if got := signInVariables(cfg, bindings, &signIns[0]); !slices.Equal(got, []string{"ACME_API_KEY"}) {
		t.Fatalf("signed-in variables = %v, want only the old variable it is delivered at", got)
	}
	got, err := s.SignOutHarnessConfig(ctx, cfg.ProjectID, cfg.ID, "acme-key")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.FileOverrides[0].Content, "ACME_KEY") {
		t.Fatalf("file = %s, want the entry referencing the person's own binding kept", got.FileOverrides[0].Content)
	}
	if bound := configBinding(t, s.store, cfg, "ACME_KEY"); bound != own.ID {
		t.Fatalf("the config binds %q at ACME_KEY, want the person's own secret", bound)
	}
}
