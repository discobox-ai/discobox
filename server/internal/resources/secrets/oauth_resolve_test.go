package secrets_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// oauthTokenServer stands in for the upstream token endpoint. It records how many
// times it was called and the last request body, and returns a rotated pair.
type oauthTokenServer struct {
	server          *httptest.Server
	calls           atomic.Int32
	lastBody        map[string]string
	lastContentType string
}

func newOAuthTokenServer(t *testing.T, access, refresh string, expiresIn int64) *oauthTokenServer {
	t.Helper()
	ts := &oauthTokenServer{}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The sandbox-agent asks every port that starts listening on the
		// machine for its identity once, and this repository is worked on
		// inside a sandbox; that probe is not a token request. See the
		// repository REVIEW.md.
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		ts.calls.Add(1)
		ts.lastContentType = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		parsed := map[string]string{}
		if ts.lastContentType == "application/x-www-form-urlencoded" {
			form, _ := url.ParseQuery(string(body))
			for key := range form {
				parsed[key] = form.Get(key)
			}
		} else {
			_ = json.Unmarshal(body, &parsed)
		}
		ts.lastBody = parsed
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  access,
			"refresh_token": refresh,
			"expires_in":    expiresIn,
			"token_type":    "Bearer",
		})
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func mustOAuthSecret(t *testing.T, st *store.Store, name string, val model.SecretValue) *model.Secret {
	t.Helper()
	//nolint:gosec // Test marshals a secret value before store encryption.
	b, err := json.Marshal(val)
	if err != nil {
		t.Fatal(err)
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: name, Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: b,
	}
	if err := st.CreateSecret(context.Background(), sec); err != nil {
		t.Fatalf("create oauth secret: %v", err)
	}
	return sec
}

func TestResolveOAuthRefreshesExpiredToken(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenSrv := newOAuthTokenServer(t, "new-access", "rt-2", 28800)
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "old-access",
		RefreshToken:         "rt-1",
		TokenURL:             tokenSrv.server.URL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(-time.Minute).UnixMilli(), // expired
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OA")

	res, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OA", "api.anthropic.com", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Value == nil || res.Value.Token != "new-access" {
		t.Fatalf("resolved token = %#v, want new-access", res.Value)
	}
	if tokenSrv.calls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", tokenSrv.calls.Load())
	}
	// The refresh request must carry the rotating grant, not re-use anything else.
	if tokenSrv.lastBody["grant_type"] != "refresh_token" ||
		tokenSrv.lastBody["refresh_token"] != "rt-1" ||
		tokenSrv.lastBody["client_id"] != "client-x" {
		t.Fatalf("refresh request body = %#v", tokenSrv.lastBody)
	}

	// The rotated pair must be persisted so the spent refresh token is never reused.
	reloaded, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatalf("reload secret: %v", err)
	}
	val, err := st.OpenSecretValue(ctx, reloaded)
	if err != nil {
		t.Fatalf("open value: %v", err)
	}
	if val.Token != "new-access" || val.RefreshToken != "rt-2" {
		t.Fatalf("persisted value = %#v, want new-access/rt-2", val)
	}
	if val.AccessTokenExpiresAt == 0 || time.UnixMilli(val.AccessTokenExpiresAt).Before(time.Now()) {
		t.Fatalf("persisted expiry not in the future: %d", val.AccessTokenExpiresAt)
	}

	// The proxy cache lifetime is capped by the token expiry, not the grant.
	if res.ExpiresAt == nil {
		t.Fatalf("resolution expiresAt = nil, want token expiry")
	}
	if got := res.ExpiresAt.UnixMilli(); got != val.AccessTokenExpiresAt {
		t.Fatalf("resolution expiresAt = %d, want token expiry %d", got, val.AccessTokenExpiresAt)
	}
}

// TestResolveOAuthRefreshesWithTheRecordedEncoding covers an authorization
// server that takes the refresh request form-encoded, as RFC 6749 defines it
// (xAI's, which the opencode harness captures). JSON stays the default, since
// every secret stored before the encoding was recorded was refreshed that way.
// A confidential client authenticates its refresh as it did its code exchange
// (RFC 6749 §6); a public client refreshes with its client ID alone. The
// secret rides every rotation, since it belongs to the client, not the grant.
func TestResolveOAuthRefreshSendsAConfidentialClientsSecret(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret string
	}{
		{"public client", ""},
		{"confidential client", "cs-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, st := newResolveFixture(t)

			tokenSrv := newOAuthTokenServer(t, "new-access", "rt-2", 3600)
			sec := mustOAuthSecret(t, st, "linear", model.SecretValue{
				Token:                "old-access",
				RefreshToken:         "rt-1",
				TokenURL:             tokenSrv.server.URL,
				ClientID:             "client-x",
				ClientSecret:         tc.secret,
				AccessTokenExpiresAt: time.Now().UTC().Add(-time.Minute).UnixMilli(),
				TokenRequestEncoding: model.OAuthTokenRequestForm,
			})
			mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
			createSandbox(t, st, "sb-1", "pool-1")
			mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OA")

			if _, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OA", "api.linear.app", false); err != nil {
				t.Fatalf("resolve: %v", err)
			}
			got, sent := tokenSrv.lastBody["client_secret"]
			if tc.secret == "" && sent {
				t.Fatalf("a public client's refresh sent client_secret %q", got)
			}
			if tc.secret != "" && got != tc.secret {
				t.Fatalf("refresh client_secret = %q, want %q (body %#v)", got, tc.secret, tokenSrv.lastBody)
			}

			reloaded, err := st.GetSecret(ctx, "project-1", sec.ID)
			if err != nil {
				t.Fatal(err)
			}
			val, err := st.OpenSecretValue(ctx, reloaded)
			if err != nil {
				t.Fatal(err)
			}
			if val.RefreshToken != "rt-2" || val.ClientSecret != tc.secret {
				t.Fatalf("persisted value = %#v, want rt-2 with the same client secret", val)
			}
		})
	}
}

func TestResolveOAuthRefreshesWithTheRecordedEncoding(t *testing.T) {
	for _, tc := range []struct {
		name        string
		encoding    string
		contentType string
	}{
		{"absent is json", model.OAuthTokenRequestJSON, "application/json"},
		{"form", model.OAuthTokenRequestForm, "application/x-www-form-urlencoded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, st := newResolveFixture(t)

			tokenSrv := newOAuthTokenServer(t, "new-access", "rt-2", 3600)
			sec := mustOAuthSecret(t, st, "xai", model.SecretValue{
				Token:                "old-access",
				RefreshToken:         "rt-1",
				TokenURL:             tokenSrv.server.URL,
				ClientID:             "client-x",
				AccessTokenExpiresAt: time.Now().UTC().Add(-time.Minute).UnixMilli(),
				TokenRequestEncoding: tc.encoding,
			})
			mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
			createSandbox(t, st, "sb-1", "pool-1")
			mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OA")

			res, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OA", "api.x.ai", false)
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if res.Value == nil || res.Value.Token != "new-access" {
				t.Fatalf("resolved token = %#v, want new-access", res.Value)
			}
			if tokenSrv.lastContentType != tc.contentType {
				t.Fatalf("refresh content type = %q, want %q", tokenSrv.lastContentType, tc.contentType)
			}
			if tokenSrv.lastBody["grant_type"] != "refresh_token" ||
				tokenSrv.lastBody["refresh_token"] != "rt-1" ||
				tokenSrv.lastBody["client_id"] != "client-x" {
				t.Fatalf("refresh request body = %#v", tokenSrv.lastBody)
			}
			// The encoding describes the authorization server, so a rotation
			// keeps it: the next refresh goes to the same endpoint.
			reloaded, err := st.GetSecret(ctx, "project-1", sec.ID)
			if err != nil {
				t.Fatal(err)
			}
			val, err := st.OpenSecretValue(ctx, reloaded)
			if err != nil {
				t.Fatal(err)
			}
			if val.TokenRequestEncoding != tc.encoding {
				t.Fatalf("rotated encoding = %q, want %q", val.TokenRequestEncoding, tc.encoding)
			}
		})
	}
}

func TestResolveOAuthKeepsFreshTokenWithoutRefresh(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenSrv := newOAuthTokenServer(t, "should-not-be-used", "rt-2", 28800)
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "still-good",
		RefreshToken:         "rt-1",
		TokenURL:             tokenSrv.server.URL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(time.Hour).UnixMilli(), // well within validity
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OB")

	res, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OB", "api.anthropic.com", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Value == nil || res.Value.Token != "still-good" {
		t.Fatalf("resolved token = %#v, want still-good", res.Value)
	}
	if tokenSrv.calls.Load() != 0 {
		t.Fatalf("token endpoint calls = %d, want 0 (token was fresh)", tokenSrv.calls.Load())
	}
}

func TestResolveOAuthServesStaleTokenWhenRefreshFails(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	// A server that always 400s the refresh (e.g. a revoked refresh token): a
	// refusal, a verdict on the credential. The expired token is still served,
	// so the upstream's 401 is what tells the harness a person has to sign in
	// (ADR 26-12-01-840 §1).
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	t.Cleanup(failSrv.Close)

	//nolint:gosec // Test literals, not real credentials.
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "stale-but-present",
		RefreshToken:         "rt-dead",
		TokenURL:             failSrv.URL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(-time.Minute).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OC")

	res, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OC", "api.anthropic.com", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	// Refresh failed, but a token is on hand: serve it and let use-time 401 decide.
	if res.Value == nil || res.Value.Token != "stale-but-present" {
		t.Fatalf("resolved token = %#v, want stale-but-present", res.Value)
	}
}

// An expired token whose renewal got no verdict is certain to be refused, and a
// harness reads that refusal as a dead login: "Login expired · Please run
// /login", for a login that is fine (#1801). So the resolve answers 503, which
// the pool holds and answers as transient, and the token is not handed out
// (ADR 26-12-01-840 §1). Whatever kept the renewal from a verdict.
func TestResolveOAuthAnswersTransientlyForAnExpiredTokenWhoseRenewalGotNoVerdict(t *testing.T) {
	unreachable := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	unreachable.Close()
	for name, tokenURL := range map[string]func(t *testing.T) string{
		"rate limited": func(t *testing.T) string { return erroringTokenEndpoint(t, http.StatusTooManyRequests, "") },
		"erroring":     func(t *testing.T) string { return erroringTokenEndpoint(t, http.StatusBadGateway, "") },
		"unparseable":  func(t *testing.T) string { return erroringTokenEndpoint(t, http.StatusOK, "<html>") },
		"unreachable":  func(*testing.T) string { return unreachable.URL },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			svc, st := newResolveFixture(t)
			//nolint:gosec // Test literals, not real credentials.
			sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
				Token:                "expired-yesterday",
				RefreshToken:         "rt-good",
				TokenURL:             tokenURL(t),
				ClientID:             "client-x",
				AccessTokenExpiresAt: time.Now().UTC().Add(-19 * time.Hour).UnixMilli(),
			})
			mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
			createSandbox(t, st, "sb-1", "pool-1")
			mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OC")

			res, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OC", "api.anthropic.com", false)
			mustBeTransient(t, res, err)
		})
	}
}

// A token still inside its stated expiry almost always works, so a renewal
// that got no verdict leaves it served and the upstream to decide (ADR 0011
// §4): holding those requests would turn a short endpoint outage into 503s for
// boxes that would have worked.
func TestResolveOAuthServesATokenInsideItsExpiryWhenRenewalGotNoVerdict(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	//nolint:gosec // Test literals, not real credentials.
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "two-minutes-left",
		RefreshToken:         "rt-good",
		TokenURL:             erroringTokenEndpoint(t, http.StatusServiceUnavailable, ""),
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(2 * time.Minute).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OC")

	res, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OC", "api.anthropic.com", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Value == nil || res.Value.Token != "two-minutes-left" {
		t.Fatalf("resolved token = %#v, want two-minutes-left", res.Value)
	}
}

// A renewal the token endpoint turned away for now (a 429, a 5xx, a timeout)
// is not tried again by every resolve that follows. A token past its expiry is
// not cached by the pool, so every request from every discobox holding it
// resolves again; were each to renew, a rate-limited endpoint would be kept
// rate-limited by the very requests waiting on it (ADR 26-12-01-840 §2). Each
// of those resolves is answered transiently meanwhile, never with the dead
// token.
func TestResolveOAuthBacksOffAfterATransientRenewalFailure(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	var calls atomic.Int32
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		http.Error(w, `{"type":"error","error":{"type":"rate_limit_error"}}`, http.StatusTooManyRequests)
	}))
	t.Cleanup(limited.Close)

	//nolint:gosec // Test literals, not real credentials.
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "expired-yesterday",
		RefreshToken:         "rt-good",
		TokenURL:             limited.URL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(-19 * time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	for _, sb := range []string{"sb-1", "sb-2", "sb-3"} {
		createSandbox(t, st, sb, "pool-1")
		mustAssign(t, st, sb, sec.ID, "SENTINEL-"+sb)
	}

	for range 3 {
		for _, sb := range []string{"sb-1", "sb-2", "sb-3"} {
			res, err := svc.ResolveSandboxSecret(ctx, "pool-1", sb, "SENTINEL-"+sb, "api.anthropic.com", false)
			mustBeTransient(t, res, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("token endpoint called %d times for 9 resolves within its Retry-After, want 1", got)
	}
}

// erroringTokenEndpoint is a token endpoint that answers every refresh with
// status and body.
func erroringTokenEndpoint(t *testing.T, status int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// mustBeTransient fails unless a resolve answered 503 and handed nothing out.
func mustBeTransient(t *testing.T, res *model.SandboxSecretResolution, err error) {
	t.Helper()
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.StatusCode() != http.StatusServiceUnavailable {
		t.Fatalf("resolve = %#v, %v; want a 503 the pool holds as transient", res, err)
	}
	if res != nil {
		t.Fatalf("resolve handed out %#v alongside its error", res)
	}
}

// Scopes describe the grant, and a refresh returns a new token for the same
// grant — so a rotation must carry them forward. Losing them silently downgrades
// the credential: a client that gates on the recorded scopes (Claude Code needs
// `user:profile` for Remote Control) would fall back to inference-only the first
// time the token aged out, long after configure appeared to succeed.
func TestResolveOAuthRotationPreservesCapturedScopes(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenSrv := newOAuthTokenServer(t, "new-access", "rt-2", 28800)
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "old-access",
		RefreshToken:         "rt-1",
		TokenURL:             tokenSrv.server.URL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(-time.Minute).UnixMilli(), // expired
		Scopes:               []string{"user:inference", "user:profile"},
		SubscriptionType:     "max",
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OA")

	if _, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OA", "api.anthropic.com", false); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	reloaded, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatalf("reload secret: %v", err)
	}
	val, err := st.OpenSecretValue(ctx, reloaded)
	if err != nil {
		t.Fatalf("open value: %v", err)
	}
	if val.Token != "new-access" {
		t.Fatalf("token = %q, want the rotated one", val.Token)
	}
	if !slices.Equal(val.Scopes, []string{"user:inference", "user:profile"}) {
		t.Fatalf("scopes after rotation = %#v, want them carried forward", val.Scopes)
	}
	if val.SubscriptionType != "max" {
		t.Fatalf("subscriptionType after rotation = %q, want max", val.SubscriptionType)
	}
}

// A token endpoint may answer without `expires_in` — it is conventional, not
// guaranteed, and OpenAI's is the endpoint the Codex ChatGPT credential
// refreshes against. Recording "unknown" there is not a neutral fallback:
// oauthNeedsRefresh reads unknown as "refresh now", so every later resolve
// refreshes again, and each one spends a refresh token that rotates on use. A
// JWT access token states its own expiry, so the rotation must read it.
func TestResolveOAuthDerivesExpiryFromJWTWhenEndpointOmitsExpiresIn(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	exp := time.Now().UTC().Add(8 * time.Hour).Truncate(time.Second)
	rotatedAccess := testJWT(t, exp)
	callCount := &atomic.Int32{}
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The sandbox-agent asks every port that starts listening on the
		// machine for its identity once, and this repository is worked on
		// inside a sandbox; that probe is not a token request. See the
		// repository REVIEW.md.
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// No expires_in.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  rotatedAccess,
			"refresh_token": "rt-2",
			"token_type":    "Bearer",
		})
	}))
	t.Cleanup(tokenSrv.Close)

	sec := mustOAuthSecret(t, st, "codex", model.SecretValue{
		Token:                "old-access",
		RefreshToken:         "rt-1",
		TokenURL:             tokenSrv.URL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(-time.Minute).UnixMilli(), // expired
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OD")

	res, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OD", "chatgpt.com", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Value == nil || res.Value.Token != rotatedAccess {
		t.Fatalf("resolved token = %#v, want the rotated one", res.Value)
	}

	reloaded, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatalf("reload secret: %v", err)
	}
	val, err := st.OpenSecretValue(ctx, reloaded)
	if err != nil {
		t.Fatalf("open value: %v", err)
	}
	if got := val.AccessTokenExpiresAt; got != exp.UnixMilli() {
		t.Fatalf("persisted expiry = %d, want the token's own exp %d", got, exp.UnixMilli())
	}

	// The point of recording it: the next resolve must not refresh again.
	if _, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OD", "chatgpt.com", false); err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if calls := callCount.Load(); calls != 1 {
		t.Fatalf("token endpoint calls = %d, want 1 (the second resolve had a known, fresh expiry)", calls)
	}
}

// A non-JWT access token (Anthropic's, for one) leaves the expiry unknown, which
// is the pre-existing behavior and must stay: guessing an expiry for a token
// that never stated one would defer a refresh past the point the token dies.
func TestResolveOAuthLeavesExpiryUnknownForOpaqueToken(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		//nolint:gosec // Test literals, not real credentials.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "opaque-rotated-token-with-no-claims",
			"refresh_token": "rt-2",
			"token_type":    "Bearer",
		})
	}))
	t.Cleanup(tokenSrv.Close)

	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "old-access",
		RefreshToken:         "rt-1",
		TokenURL:             tokenSrv.URL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(-time.Minute).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OE")

	if _, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OE", "api.anthropic.com", false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	reloaded, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatalf("reload secret: %v", err)
	}
	val, err := st.OpenSecretValue(ctx, reloaded)
	if err != nil {
		t.Fatalf("open value: %v", err)
	}
	if val.AccessTokenExpiresAt != 0 {
		t.Fatalf("expiry = %d, want 0 (the token states none)", val.AccessTokenExpiresAt)
	}
}

// testJWT builds an unsigned JWT carrying only an exp claim. Nothing verifies
// the signature; the expiry is all the refresh path reads.
func testJWT(t *testing.T, exp time.Time) string {
	t.Helper()
	enc := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return enc(map[string]string{"alg": "none", "typ": "JWT"}) + "." +
		enc(map[string]int64{"exp": exp.Unix()}) + ".signature"
}
