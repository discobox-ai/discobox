package sandboxruntime

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// Every replace of SecretsFile is a rewrite of the whole pool's policy and a
// parse of it in the proxy, so one push replaces it once however many parts of
// a sandbox's policy it carries.
func TestAPushReplacesTheProxyPolicyFileOnce(t *testing.T) {
	r, _ := runningSandbox(t)
	path := r.root.ProxySecretsFile(r.projectID, r.poolID)
	push := func(sentinel string) {
		t.Helper()
		if _, err := r.UpdateSandbox(t.Context(), "sbx_1", &workerapimodel.PoolSandboxUpdateRequest{
			Egress:      workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{DenyByDefault: workerclient.NewOptBool(true)}),
			Gateways:    workerclient.NewOptNilGatewayArray([]workerclient.Gateway{}),
			UsageRoutes: workerclient.NewOptNilUsageRouteArray([]workerclient.UsageRoute{}),
			Sentinels:   workerclient.NewOptNilStringArray([]string{sentinel}),
			SecretEnv:   workerclient.NewOptNilPoolSandboxUpdateRequestSecretEnv(workerclient.PoolSandboxUpdateRequestSecretEnv{"GH_TOKEN": sentinel}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	push("sk-first")

	if replaced := replaces(t, path, func() { push("sk-second") }); replaced != 1 {
		t.Fatalf("one push replaced the proxy policy file %d times", replaced)
	}
}

// A create records the destination rule ahead of its Git fetches and then
// stages the rest, which for a sandbox nothing limits is one replace.
func TestACreateReplacesTheProxyPolicyFileOnce(t *testing.T) {
	r, _ := runningSandbox(t)
	if err := os.MkdirAll(r.sandboxRoot("sbx_1"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := r.root.ProxySecretsFile(r.projectID, r.poolID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	req := machineCreate("sbx_1")
	req.SandboxId = "sbx_1"
	req.SecretEnv = workerclient.NewOptNilPoolSandboxCreateRequestSecretEnv(workerclient.PoolSandboxCreateRequestSecretEnv{"GH_TOKEN": "sk-new"})
	if replaced := replaces(t, path, func() {
		if err := r.FenceDestinations(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if _, err := r.stageSandbox(t.Context(), "sbx_1", req); err != nil {
			t.Fatal(err)
		}
	}); replaced != 1 {
		t.Fatalf("one create replaced the proxy policy file %d times", replaced)
	}
}

// replaces is how many times the file at path is replaced while change runs.
func replaces(t *testing.T, path string, change func()) int {
	t.Helper()
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.Add(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	change()

	replaced := 0
	for {
		select {
		case event := <-watcher.Events:
			if filepath.Clean(event.Name) == filepath.Clean(path) && event.Has(fsnotify.Create) {
				replaced++
			}
		case err := <-watcher.Errors:
			t.Fatal(err)
		case <-time.After(500 * time.Millisecond):
			return replaced
		}
	}
}
