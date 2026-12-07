package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	if err := authenticator.PrimeIssuer(t.Context(), &issuer); err != nil {
		t.Fatal(err)
	}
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
	verify("new", key2, true)
	version.Store(2)
	clearRateLimit()
	verify("unknown", key1, false)
	verify("new", key2, true)
	if got := fetches.Load(); got != 3 {
		t.Fatalf("fetch count = %d, want 3", got)
	}
}
