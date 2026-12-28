package poolruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// Exercise Create, including ogen's request encoder, rather than only the
// intermediate mapper: the credential documents have to survive the real
// control-plane/pool hop, and nothing of save-back goes with them (ADR
// 26-12-18-506 §6).
func TestCreateTransmitsTheCredentialDeclarationAndNoSaveBack(t *testing.T) {
	declared := harnesscred.Declaration{
		CredentialFiles:          []string{"~/.vendor/auth.json"},
		CredentialRestoreCommand: []string{"vendor-credentials", "restore"},
		CredentialSettings:       []harnesscred.Setting{{Path: "~/.vendor/auth.json", Format: "json", Fields: map[string]string{"token": "secret"}, Exclude: []string{"env"}, Competing: []string{"auth_mode"}, Derived: []string{"*.expires"}}},
	}
	var got struct {
		ResolvedHarnessConfig map[string]json.RawMessage `json:"resolvedHarnessConfig"`
	}
	reached := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"title":"test ends at pool boundary","status":503}`))
	}))
	defer server.Close()
	lease := transport.NewHTTPClientLeaseWithBaseURLAndAuthProvider(server.Client(), server.URL, func(context.Context) (string, error) { return "test-token", nil }, nil)
	client := &poolAgentClient{poolID: "pool-1", lease: lease}
	_, _, _ = client.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{ResolvedHarnessConfig: &sandbox.ResolvedHarnessConfig{ID: "harness-1", Name: "Harness", Credentials: declared}})
	if !reached {
		t.Fatal("create never reached pool")
	}
	var sent harnesscred.Declaration
	for key, target := range map[string]any{"credentialFiles": &sent.CredentialFiles, "credentialSettings": &sent.CredentialSettings, "credentialRestoreCommand": &sent.CredentialRestoreCommand} {
		if err := json.Unmarshal(got.ResolvedHarnessConfig[key], target); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	if !reflect.DeepEqual(sent, declared) {
		t.Fatalf("credential declaration lost at HTTP boundary: %+v", sent)
	}
	for _, retired := range []string{"saveBack", "captureBaseline"} {
		if _, ok := got.ResolvedHarnessConfig[retired]; ok {
			t.Fatalf("%s sent to the pool: %s", retired, got.ResolvedHarnessConfig[retired])
		}
	}
}
