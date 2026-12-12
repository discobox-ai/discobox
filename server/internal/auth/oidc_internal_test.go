package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func TestOIDCDiscoveryRefreshKeepsLastGoodKeys(t *testing.T) {
	pub1, key1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub2, key2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var version atomic.Int32
	var fetches atomic.Int32
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseRefresh) })
	testServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			url := "https://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": url, "jwks_uri": url + "/keys?tenant=test"})
		case "/keys":
			if r.URL.Query().Get("tenant") != "test" {
				http.NotFound(w, r)
				return
			}
			fetches.Add(1)
			var key jose.JSONWebKey
			switch version.Load() {
			case 0:
				key = jose.JSONWebKey{Key: pub1, KeyID: "old"}
			case 1:
				close(refreshStarted)
				select {
				case <-releaseRefresh:
				case <-r.Context().Done():
					return
				}
				key = jose.JSONWebKey{Key: pub2, KeyID: "new"}
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(testServer.Close)
	transport := oidcHTTP
	oidcHTTP = testServer.Client()
	t.Cleanup(func() { oidcHTTP = transport })

	authenticator := &OIDCAuthenticator{}
	issuer := model.OIDCIssuer{ID: "issuer", URL: testServer.URL, Audience: "test", Algorithms: []string{"EdDSA"}}
	publish, err := authenticator.PrepareIssuer(t.Context(), &issuer)
	if err != nil {
		t.Fatal(err)
	}
	publish()
	t.Cleanup(func() {
		release()
		entry, ok := authenticator.keys.Load(issuer.ID)
		if !ok {
			return
		}
		cache := entry.(*oidcKeys)
		cache.mu.Lock()
		pending := cache.refreshing
		cache.mu.Unlock()
		if pending != nil {
			<-pending
		}
	})
	verify := func(kid string, key ed25519.PrivateKey, want bool) {
		t.Helper()
		opts := (&jose.SignerOptions{}).WithHeader("kid", kid)
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, opts)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := jwt.Signed(signer).Claims(jwt.Claims{Subject: "workload"}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		token, err := jwt.ParseSigned(raw, oidcAlgorithms)
		if err != nil {
			t.Fatal(err)
		}
		var verified jwt.Claims
		if err := authenticator.verify(t.Context(), issuer, token, &verified); (err == nil) != want {
			t.Fatalf("verify %s = %v, want success %t", kid, err, want)
		}
	}
	clearRateLimit := func() {
		entry, ok := authenticator.keys.Load(issuer.ID)
		if !ok {
			t.Fatal("issuer cache is missing")
		}
		entry.(*oidcKeys).refreshAfter = time.Time{}
	}
	verify("old", key1, true)
	version.Store(1)
	verify("new", key2, false)
	if got := fetches.Load(); got != 1 {
		t.Fatalf("rate-limited lookup fetched keys: %d fetches", got)
	}
	clearRateLimit()
	entry, _ := authenticator.keys.Load(issuer.ID)
	cache := entry.(*oidcKeys)
	cache.expiresAt = time.Time{}
	// A stale cached key starts discovery and must still verify before the
	// issuer releases its blocked response.
	verify("old", key1, true)
	select {
	case <-refreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("stale cached key did not start refresh")
	}
	verify("old", key1, true)
	cache.mu.Lock()
	refreshDone := cache.refreshing
	cache.mu.Unlock()
	release()
	if refreshDone == nil {
		t.Fatal("refresh finished before release")
	}
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not complete")
	}
	verify("old", key1, false)
	verify("new", key2, true)
	version.Store(2)
	clearRateLimit()
	verify("unknown", key1, false)
	verify("new", key2, true)
	if got := fetches.Load(); got != 3 {
		t.Fatalf("fetch count = %d, want 3", got)
	}
}

func TestOIDCRejectsInvalidDiscovery(t *testing.T) {
	for _, field := range []string{"issuer", "jwks_uri"} {
		t.Run(field, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/.well-known/openid-configuration" {
					t.Error("requested keys from invalid discovery document")
					http.NotFound(w, r)
					return
				}
				issuer := "https://" + r.Host
				doc := map[string]string{"issuer": issuer, "jwks_uri": issuer + "/keys"}
				doc[field] = "http://" + r.Host + "/keys"
				_ = json.NewEncoder(w).Encode(doc)
			}))
			defer server.Close()
			client := oidcHTTP
			oidcHTTP = server.Client()
			defer func() { oidcHTTP = client }()
			_, err := loadOIDCKeys(t.Context(), model.OIDCIssuer{URL: server.URL})
			if err == nil || err.Error() != "OIDC discovery issuer or JWKS URL is invalid" {
				t.Fatalf("discovery error = %v", err)
			}
		})
	}
}

func TestOIDCRejectsUntrustedTokensAndAmbiguousProjects(t *testing.T) {
	st := roleStore(t)
	ctx := t.Context()
	if err := st.UpsertProject(ctx, &model.Project{ID: "proj-2", OwnerUserID: "user-1", Name: "proj-2"}); err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	baseKey := jose.JSONWebKey{Key: public, KeyID: "one"}
	keySet := func(key jose.JSONWebKey) string {
		t.Helper()
		raw, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key}})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	issuer := model.OIDCIssuer{ID: "issuer", URL: "https://issuer.example.test", Audience: "test", Algorithms: []string{"EdDSA"}, JWKS: keySet(baseKey)}
	if err := st.CreateOIDCIssuer(ctx, &issuer); err != nil {
		t.Fatal(err)
	}
	addRule := func(id, project string) {
		t.Helper()
		rule := model.OIDCRule{ID: id, ProjectID: project, IssuerID: issuer.ID, Claims: map[string]string{"repo": "123"}}
		if err := st.CreateOIDCRule(ctx, &rule); err != nil {
			t.Fatal(err)
		}
	}
	addRule("one", "proj-1")
	authenticator := &OIDCAuthenticator{Store: st}
	sign := func(algorithm jose.SignatureAlgorithm, key any, repo any, omit string) string {
		t.Helper()
		claims := map[string]any{"iss": issuer.URL, "aud": issuer.Audience, "sub": "workload", "exp": time.Now().Add(time.Hour).Unix(), "repo": repo}
		delete(claims, omit)
		if algorithm == "none" {
			payload, err := json.Marshal(claims)
			if err != nil {
				t.Fatal(err)
			}
			return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + "."
		}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: algorithm, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "one"))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	wantAuth := func(raw string, want bool) {
		t.Helper()
		p, err := authenticator.authenticate(ctx, raw)
		if (err == nil) != want || (want && p.ProjectID != "proj-1") {
			t.Fatalf("authentication project %q, error %v, want success %v", p.ProjectID, err, want)
		}
	}
	valid := sign(jose.EdDSA, private, "123", "")
	wantAuth(valid, true)
	for _, raw := range []string{
		sign("none", nil, "123", ""),
		sign(jose.HS256, []byte(public), "123", ""),
		sign(jose.EdDSA, private, "123", "exp"),
		sign(jose.EdDSA, private, "123", "sub"),
		sign(jose.EdDSA, private, 123, ""),
	} {
		wantAuth(raw, false)
	}
	for _, key := range []jose.JSONWebKey{
		{Key: public, KeyID: "one", Use: "enc"},
		{Key: public, KeyID: "one", Algorithm: "RS256"},
	} {
		issuer.JWKS = keySet(key)
		if err := st.UpdateOIDCIssuer(ctx, &issuer); err != nil {
			t.Fatal(err)
		}
		wantAuth(valid, false)
	}
	issuer.JWKS = keySet(baseKey)
	issuer.Algorithms = []string{"RS256"}
	if err := st.UpdateOIDCIssuer(ctx, &issuer); err != nil {
		t.Fatal(err)
	}
	wantAuth(valid, false)
	issuer.Algorithms = []string{"EdDSA"}
	if err := st.UpdateOIDCIssuer(ctx, &issuer); err != nil {
		t.Fatal(err)
	}
	addRule("same-project", "proj-1")
	wantAuth(valid, true)
	addRule("conflicting-project", "proj-2")
	wantAuth(valid, false)
}
