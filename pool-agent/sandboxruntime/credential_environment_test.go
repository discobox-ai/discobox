package sandboxruntime

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
)

// The credential environment the pool's broker answers with is the sandbox's
// secret environment less what its harness reads from a file: putting that
// sentinel back into a process's environment is what file delivery exists to
// prevent (harness.SecretDeliveryFile). Which those are is the pool's own
// record of what the control plane sent, never sandbox.json, which the sandbox
// can write.
func TestPublishCredentialEnvironmentLeavesOutFileDeliveredSecrets(t *testing.T) {
	r := &DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"}
	const sandboxID = "sb-1"
	if err := r.recordFileSecrets(sandboxID, []harness.Secret{
		{Name: "CLAUDE_CODE_OAUTH_TOKEN", Delivery: harness.SecretDeliveryFile},
		{Name: "GH_TOKEN"},
	}); err != nil {
		t.Fatal(err)
	}
	// What the box could write says otherwise, and is not read.
	plantSandboxDocument(t, r, sandboxID, []harness.Secret{{Name: "GH_TOKEN", Delivery: harness.SecretDeliveryFile}})

	//nolint:gosec // G101: sentinels, which stand for a credential and are not one.
	secretEnv := map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-SENTINEL", "GH_TOKEN": "ghp_SENTINEL", "NPM_TOKEN": "npm_SENTINEL"}
	got, err := r.credentialEnvironment(sandboxID, secretEnv)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"GH_TOKEN": "ghp_SENTINEL", "NPM_TOKEN": "npm_SENTINEL"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("environment = %v, want %v", got, want)
	}
	if _, ok := secretEnv["CLAUDE_CODE_OAUTH_TOKEN"]; !ok {
		t.Fatal("deciding the environment changed the caller's map")
	}

	// Nor is one a sign-in displaces (ADR 26-12-15-359 §3).
	if err := r.recordSecretMetadata(sandboxID, map[string]workerapimodel.SecretMetadata{
		"GH_TOKEN": {SignIn: workerclient.NewOptSecretSignIn(workerclient.SecretSignIn{Provider: "github", Type: "token", Displaces: []string{"NPM_TOKEN"}})},
	}); err != nil {
		t.Fatal(err)
	}
	got, err = r.credentialEnvironment(sandboxID, secretEnv)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"GH_TOKEN": "ghp_SENTINEL"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("environment beside a sign-in = %v, want %v", got, want)
	}

	// The record holds what was decided, and none left removes the entry.
	for _, env := range []map[string]string{got, {}} {
		if err := proxyagent.UpdateSandboxPolicy(context.Background(), r.root, r.projectID, r.poolID, sandboxID, proxyagent.SandboxPolicy{Environment: &env}); err != nil {
			t.Fatal(err)
		}
		if held := readCredentialEnvironment(t, r, sandboxID); !maps.Equal(held, env) {
			t.Fatalf("recorded environment = %v, want %v", held, env)
		}
	}
}

// A sandbox no record was written for is published nothing: which of its
// secrets are file-delivered is not known, and sandbox.json is not asked.
func TestPublishCredentialEnvironmentWithoutARecordPublishesNothing(t *testing.T) {
	r := &DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"}
	const sandboxID = "sb-1"
	plantSandboxDocument(t, r, sandboxID, nil)
	got, err := r.credentialEnvironment(sandboxID, map[string]string{"GH_TOKEN": "ghp_SENTINEL"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("environment = %v, want none without a record", got)
	}
}

func plantSandboxDocument(t *testing.T, r *DockerSandboxRuntime, sandboxID string, secrets []harness.Secret) {
	t.Helper()
	configDir := r.sandboxConfigRoot(sandboxID)
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(sandboxconfig.Config{Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, sandboxDocumentName), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readCredentialEnvironment(t *testing.T, r *DockerSandboxRuntime, sandboxID string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(r.root.ProxySecretsFile(r.projectID, r.poolID))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Environment map[string]map[string]string `json:"environment"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Environment[sandboxID]
}
