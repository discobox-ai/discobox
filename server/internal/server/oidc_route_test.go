package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/auth/discobot"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func TestOIDCWorkloadRoutes(t *testing.T) {
	skipWithoutDocker(t)
	ctx := t.Context()
	db := newAppTestDB(ctx, t)
	opts := DefaultAppOptions()
	opts.AssetDir, opts.DataDir = t.TempDir(), t.TempDir()
	opts.Harnesses.PlatformBundle = "test-platform@sha256:" + strings.Repeat("2", 64)
	opts.ServerDefaults.AgentBundle = "test-agent@sha256:" + strings.Repeat("3", 64)
	router, _, _, stop, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(stopCtx); err != nil {
			t.Errorf("stop app: %v", err)
		}
	})

	const issuerURL = "https://issuer.example.test"
	const audience = "discobox-test"
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherPublic, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: public, KeyID: "one", Use: "sig"}}})
	if err != nil {
		t.Fatal(err)
	}

	do := func(method, path, token string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(string(data)))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("%s %s = %d (%s), want %d", method, path, resp.Code, resp.Body.String(), want)
		}
		return resp
	}
	var project model.Project
	if err := db.Write.First(&project).Error; err != nil {
		t.Fatal(err)
	}
	harness := model.HarnessConfig{ID: "hcfg_oidctest", ProjectID: project.ID, Name: "OIDC test", Bundle: "oidc-test:local", BundleDigest: "sha256:" + strings.Repeat("1", 64)}
	if err := db.Write.Create(&harness).Error; err != nil {
		t.Fatal(err)
	}
	createBox := map[string]any{"config": map[string]any{"harnessConfigId": harness.ID, "user": map[string]any{"name": "sandbox", "uid": 1000, "gid": 1000}}}
	issuerBody := map[string]any{"url": issuerURL, "audience": audience, "algorithms": []string{"EdDSA"}, "jwks": string(jwks)}
	resp := do(http.MethodPost, "/oidc-issuers", "", issuerBody, http.StatusOK)
	var issuer model.OIDCIssuer
	if err := json.Unmarshal(resp.Body.Bytes(), &issuer); err != nil || issuer.ID == "" {
		t.Fatalf("decode issuer: %v (%s)", err, resp.Body.String())
	}
	do(http.MethodPost, "/oidc-issuers", "", issuerBody, http.StatusConflict)
	do(http.MethodGet, "/oidc-issuers", "", nil, http.StatusOK)
	do(http.MethodPost, "/oidc-rules", "", map[string]any{
		"issuerId": issuer.ID, "projectId": project.ID, "claims": map[string]string{"aud": audience},
	}, http.StatusBadRequest)
	do(http.MethodPost, "/oidc-rules", "", map[string]any{
		"issuerId": "missing", "projectId": project.ID, "claims": map[string]string{"sub": "job"},
	}, http.StatusBadRequest)
	resp = do(http.MethodPost, "/oidc-rules", "", map[string]any{
		"issuerId": issuer.ID, "projectId": project.ID,
		"claims": map[string]string{"repository_id": "123", "groups": "ci"},
	}, http.StatusOK)
	var rule model.OIDCRule
	if err := json.Unmarshal(resp.Body.Bytes(), &rule); err != nil || rule.ID == "" {
		t.Fatalf("decode rule: %v (%s)", err, resp.Body.String())
	}

	sign := func(key ed25519.PrivateKey, issuer, aud, repo string, expiry, notBefore time.Time) string {
		t.Helper()
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "one"))
		if err != nil {
			t.Fatal(err)
		}
		claims := jwt.Claims{Issuer: issuer, Subject: "job", Audience: jwt.Audience{aud, "other"},
			Expiry: jwt.NewNumericDate(expiry), NotBefore: jwt.NewNumericDate(notBefore)}
		token, err := jwt.Signed(signer).Claims(claims).Claims(map[string]any{"repository_id": repo, "groups": []string{"ci", "test"}}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	now := time.Now()
	soon := now.Add(5 * time.Minute)
	path := "/projects/default/sandboxes"
	valid := sign(private, issuerURL, audience, "123", soon, now)
	do(http.MethodGet, path, valid, nil, http.StatusOK)
	t.Run("authentication while the SQLite writer is held", func(t *testing.T) {
		tx := db.Write.WithContext(t.Context()).Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()

		// The catalog needs a workload principal, but no sandbox database reads.
		requestCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(requestCtx, http.MethodGet, "/providers/catalog", nil)
		req.Header.Set("Authorization", "Bearer "+valid)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("catalog with the writer held = %d (%s), want 200", resp.Code, resp.Body.String())
		}
	})
	for _, token := range []string{
		"invalid",
		sign(private, issuerURL, audience, "123", now.Add(-2*time.Minute), now),
		sign(private, issuerURL, "wrong-audience", "123", soon, now),
		sign(otherKey, issuerURL, audience, "123", soon, now),
		sign(private, "https://untrusted.example.test", audience, "123", soon, now),
		sign(private, issuerURL, audience, "wrong-repo", soon, now),
		sign(private, issuerURL, audience, "123", soon, now.Add(2*time.Minute)),
	} {
		denied := do(http.MethodGet, path, token, nil, http.StatusUnauthorized)
		if denied.Body.String() != "invalid OIDC token\n" {
			t.Fatalf("token rejection revealed details: %q", denied.Body.String())
		}
	}
	do(http.MethodGet, "/oidc-issuers", valid, nil, http.StatusForbidden)
	do(http.MethodGet, "/projects/another/sandboxes", valid, nil, http.StatusForbidden)
	do(http.MethodGet, "/projects/default/secrets", valid, nil, http.StatusForbidden)
	do(http.MethodPost, path, valid, map[string]bool{"discoboxApi": true}, http.StatusForbidden)
	do(http.MethodPost, path, valid, map[string]any{"config": map[string]any{
		"secrets": []map[string]string{{"env": "TOKEN", "value": "example"}},
	}}, http.StatusForbidden)
	rec := do(http.MethodPost, path, valid, createBox, http.StatusAccepted)
	var created model.Sandbox
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("decode box: %v (%s)", err, rec.Body.String())
	}
	if want := "oidc:https%3A%2F%2Fissuer.example.test:job"; created.CreatedByUserID != want {
		t.Fatalf("creator = %q, want %q", created.CreatedByUserID, want)
	}
	do(http.MethodGet, path+"/"+created.ID, valid, nil, http.StatusOK)
	other := do(http.MethodPost, path, "", createBox, http.StatusAccepted)
	var operatorBox model.Sandbox
	if err := json.Unmarshal(other.Body.Bytes(), &operatorBox); err != nil || operatorBox.ID == "" {
		t.Fatalf("decode operator's box: %v", err)
	}
	do(http.MethodGet, path+"/"+operatorBox.ID, valid, nil, http.StatusForbidden)

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+valid)
	req.Header.Set(discobot.AssertionHeader, "also-asserted")
	for _, req := range []*http.Request{req, req.WithContext(auth.WithCarrierPool(ctx, "pool-test"))} {
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("ambiguous credentials = %d", resp.Code)
		}
	}
	req = httptest.NewRequestWithContext(auth.WithCarrierPool(ctx, "pool-test"), http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+valid)
	resp = httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("carrier bearer = %d", resp.Code)
	}

	issuerPath := "/oidc-issuers/" + issuer.ID
	settings := map[string]any{"audience": audience, "algorithms": []string{"RS256"}, "jwks": string(jwks)}
	do(http.MethodPut, issuerPath, valid, settings, http.StatusForbidden)
	do(http.MethodPut, "/oidc-issuers/missing", "", settings, http.StatusNotFound)
	do(http.MethodPut, issuerPath, "", settings, http.StatusOK)
	do(http.MethodGet, path, valid, nil, http.StatusUnauthorized)
	settings["algorithms"] = []string{"EdDSA"}
	rotatedJWKS, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: otherPublic, KeyID: "one"}}})
	if err != nil {
		t.Fatal(err)
	}
	settings["jwks"] = string(rotatedJWKS)
	do(http.MethodPut, issuerPath, "", settings, http.StatusOK)
	do(http.MethodGet, path, valid, nil, http.StatusUnauthorized)
	valid = sign(otherKey, issuerURL, audience, "123", soon, now)
	do(http.MethodGet, path, valid, nil, http.StatusOK)
	for _, invalidJWKS := range []string{"invalid", ""} {
		settings["jwks"] = invalidJWKS
		do(http.MethodPut, issuerPath, "", settings, http.StatusBadRequest)
		do(http.MethodGet, path, valid, nil, http.StatusOK)
	}

	do(http.MethodDelete, "/oidc-rules/"+rule.ID, "", nil, http.StatusNoContent)
	do(http.MethodGet, path, valid, nil, http.StatusUnauthorized)
	do(http.MethodPost, "/oidc-rules", "", map[string]any{
		"issuerId": issuer.ID, "projectId": project.ID, "claims": map[string]string{"sub": "job"},
	}, http.StatusOK)
	do(http.MethodDelete, "/oidc-issuers/"+issuer.ID, "", nil, http.StatusNoContent)
	do(http.MethodGet, path, valid, nil, http.StatusUnauthorized)
	if rules := do(http.MethodGet, "/oidc-rules", "", nil, http.StatusOK).Body.String(); !strings.Contains(rules, `"items":[]`) {
		t.Fatalf("issuer removal left rules: %s", rules)
	}
}
