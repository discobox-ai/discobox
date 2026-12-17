package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// workosJWKS is the key set WorkOS AuthKit publishes. Its x5c certificate has
// a negative serial number, which Go's x509 parser rejects.
const workosJWKS = `{"keys":[{"alg":"RS256","kty":"RSA","n":"w6zdUrQha2ID6wx4HKG-lbvNINF7Et5CEkuOL6DXO-CcYQ4WcbRc1_B7RarBgSR6nt3I5xdfEg-i7A3UHX-hx8Mx7_FxOtVfP1n37kuMZfFDFos1E0QeRM-CYdiCc3uWwR3de1v6cuDkFHtz-BHhyrkO_eQlCMXoMYm3jBLZijS9JDB5myufKMf8G5FwZOYqQa3s_rSF44EFbZARoKMtQGOkLfKBVMGRRgi1k5uP0FSqW9VGED6ECI3dcx8eZa7d6yxAIbHM5TPrAOZcDdcQKqsR6LJeSUpUPiz_aU7zKSsqDaU2eZ7ZIejQu4JlHsIIgyGuYcvn3RF2gjPA852I2w","e":"AQAB","use":"sig","kid":"sso_oidc_key_pair_01HT8C61ZT6X51M58NVKVKE152","x5c":["MIICwDCCAaigAwIBAgIUyNv6fBvinS9F/l408fAuucwsUKUwDQYJKoZIhvcNAQEFBQAwGjEYMBYGA1UEAxMPYXV0aC53b3Jrb3MuY29tMB4XDTI0MDMzMDE5MDgwNFoXDTI5MDMzMDE5MDgwNFowGjEYMBYGA1UEAxMPYXV0aC53b3Jrb3MuY29tMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAw6zdUrQha2ID6wx4HKG+lbvNINF7Et5CEkuOL6DXO+CcYQ4WcbRc1/B7RarBgSR6nt3I5xdfEg+i7A3UHX+hx8Mx7/FxOtVfP1n37kuMZfFDFos1E0QeRM+CYdiCc3uWwR3de1v6cuDkFHtz+BHhyrkO/eQlCMXoMYm3jBLZijS9JDB5myufKMf8G5FwZOYqQa3s/rSF44EFbZARoKMtQGOkLfKBVMGRRgi1k5uP0FSqW9VGED6ECI3dcx8eZa7d6yxAIbHM5TPrAOZcDdcQKqsR6LJeSUpUPiz/aU7zKSsqDaU2eZ7ZIejQu4JlHsIIgyGuYcvn3RF2gjPA852I2wIDAQABMA0GCSqGSIb3DQEBBQUAA4IBAQCVe5+37+dAsnEbTF5FoHl64np7N7WS0viRdRzFoUDCFtXvF21BXZFCMq67fUU1JNgTRQOMhatlUBgMSzw0zVGpqj6RN8Z1tZpIsFfptsezdORQnpMbDatkjVAZ/5GfZH3cM83pI676U/+C0SDkwe7sHIU65S6LN9cLE+9ePu92bLKHjm7k+hqdxaw5Bl25LDLL6cB1udJOefL8bDF7+ggC98ezev7blHtz4sfWIptrgwidu+xIWg0E2a/1xfvhc9A2SUZahf7bqqoco0iFIE7FF6O9pE3dsakMUkElN9IkNBNMGn7BMH03RMhQSnXAnM3R7R8MzFGOxiBmU0ATzBjm"],"x5t#S256":"nU_Xz5DaeRAOUWRU-DPTlJsrJjJyzZQFDNmhgJiRz7w"}]}`

func TestLoadOIDCKeysAcceptsAKeyWithACertificateGoRefuses(t *testing.T) {
	set, err := loadOIDCKeys(context.Background(), model.OIDCIssuer{JWKS: workosJWKS})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(set.Keys) != 1 || set.Keys[0].KeyID != "sso_oidc_key_pair_01HT8C61ZT6X51M58NVKVKE152" || !set.Keys[0].IsPublic() {
		t.Fatalf("keys = %+v", set.Keys)
	}
}

func TestParseOIDCKeysRefusesAnInvalidKey(t *testing.T) {
	for _, document := range []string{`{"keys":[{"kty":"RSA"}]}`, `{"keys":[1]}`, `not json`} {
		if _, err := parseOIDCKeys([]byte(document)); err == nil {
			t.Errorf("%s: accepted", document)
		}
	}
}

// A key set served through discovery, as WorkOS serves it, carries the same
// certificate and still verifies a token its key signed.
func TestOIDCDiscoveryAcceptsAKeyWithACertificateGoRefuses(t *testing.T) {
	var published struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal([]byte(workosJWKS), &published); err != nil {
		t.Fatal(err)
	}
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	public := jose.JSONWebKey{Key: &private.PublicKey, KeyID: "workos", Use: "sig", Algorithm: "RS256"}
	data, err := public.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var served map[string]any
	if err := json.Unmarshal(data, &served); err != nil {
		t.Fatal(err)
	}
	served["x5c"] = published.Keys[0]["x5c"]
	served["x5t#S256"] = published.Keys[0]["x5t#S256"]
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			url := "https://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": url, "jwks_uri": url + "/oauth2/jwks"})
		case "/oauth2/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{served}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	transport := oidcHTTP
	oidcHTTP = server.Client()
	t.Cleanup(func() { oidcHTTP = transport })

	authenticator := &OIDCAuthenticator{}
	issuer := model.OIDCIssuer{ID: "issuer", URL: server.URL, Audience: "test", Algorithms: []string{"RS256"}}
	publish, err := authenticator.PrepareIssuer(t.Context(), &issuer)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	publish()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: private}, (&jose.SignerOptions{}).WithHeader("kid", "workos"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(jwt.Claims{Subject: "person"}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.ParseSigned(raw, oidcAlgorithms)
	if err != nil {
		t.Fatal(err)
	}
	var verified jwt.Claims
	if err := authenticator.verify(t.Context(), issuer, token, &verified); err != nil {
		t.Fatalf("verify: %v", err)
	}
}
