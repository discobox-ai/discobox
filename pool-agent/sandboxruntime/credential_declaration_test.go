package sandboxruntime

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
)

// createRequest decodes a create request from its wire form, through the pool
// API's generated type, as the pool receives one.
func createRequest(t *testing.T, resolved map[string]any) *workerapimodel.PoolSandboxCreateRequest {
	t.Helper()
	wire, err := json.Marshal(map[string]any{"sandboxId": "sandbox-1", "config": map[string]any{}, "resolvedHarnessConfig": resolved})
	if err != nil {
		t.Fatal(err)
	}
	var req workerapimodel.PoolSandboxCreateRequest
	if err := json.Unmarshal(wire, &req); err != nil {
		t.Fatal(err)
	}
	return &req
}

// The harness's credential declaration crosses the pool wire into the box's
// sandbox.json, where the agent reads which files resolve a {"$secret": NAME}
// leaf (ADR 26-12-18-506 §2).
func TestCredentialDeclarationReachesEffectiveHarnessAcrossPoolWire(t *testing.T) {
	declaration := harnesscred.Declaration{
		CredentialFiles:    []string{".auth.json"},
		CredentialSettings: []harnesscred.Setting{{Path: ".auth.json", Format: "json", Fields: map[string]string{"token": "secret", "account": "string"}}},
	}
	req := createRequest(t, map[string]any{
		"id": "harness-1", "name": "Harness",
		"credentialFiles": declaration.CredentialFiles, "credentialSettings": declaration.CredentialSettings,
		"files": []harnesscred.File{{Path: ".auth.json", Content: `{"token":{"$secret":"API_TOKEN"}}`}},
	})
	doc, err := buildSandboxDocument(linuxPaths, "project-1", "sandbox-1", "pool-1", "key", "", "image", proxyagent.PoolEndpoints(""), req, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(doc.Image.Declaration, declaration) {
		t.Fatalf("image layer declaration = %+v, want %+v", doc.Image.Declaration, declaration)
	}
	encoded, err := marshalSandboxDocument(doc, sandboxconfig.APIVersion)
	if err != nil {
		t.Fatal(err)
	}
	var effective sandboxconfig.Config
	if err := json.Unmarshal(encoded, &effective); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(effective.Harness.Declaration, declaration) {
		t.Fatalf("effective declaration = %+v, want %+v", effective.Harness.Declaration, declaration)
	}
	for _, retired := range []string{"saveBack", "captureBaseline"} {
		if strings.Contains(string(encoded), retired) {
			t.Fatalf("sandbox.json carries %s: %s", retired, encoded)
		}
	}
}

// A declaration that does not validate is refused rather than delivered: the
// box would install what it names as literal files.
func TestInvalidCredentialDeclarationIsRefused(t *testing.T) {
	req := createRequest(t, map[string]any{"id": "harness-1", "name": "Harness", "credentialFiles": []string{"/etc/auth.json"}})
	if _, err := buildSandboxDocument(linuxPaths, "project-1", "sandbox-1", "pool-1", "key", "", "image", proxyagent.PoolEndpoints(""), req, nil, nil); err == nil {
		t.Fatal("an absolute credential file was delivered")
	}
}

// The pool wire refuses save-back: a server of this release never sends it,
// and an older server's create waits for its own pool.
func TestSaveBackIsNotOnThePoolWire(t *testing.T) {
	wire := `{"sandboxId":"sandbox-1","config":{},"resolvedHarnessConfig":{"id":"harness-1","name":"Harness","saveBack":{"version":1}}}`
	var req workerapimodel.PoolSandboxCreateRequest
	if err := json.Unmarshal([]byte(wire), &req); err == nil {
		t.Fatal("a create request carrying saveBack decoded")
	}
}
