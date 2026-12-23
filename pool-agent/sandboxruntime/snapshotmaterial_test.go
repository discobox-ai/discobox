package sandboxruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// A build's proxy material goes before its egress policy, and the policy
// stays while the material does: the proxy refuses a warm-build identity
// whose certificate is gone, and reads one with no egress entry as
// unrestricted, so an identity must never hold a certificate with no policy
// (pool-agent/REVIEW.md, "A snapshot build's proxy record goes only with its
// box").
func TestABuildKeepsItsPolicyUntilItsMaterialIsGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes from a directory it cannot write")
	}
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	const id = "snap-0123456789abcdef"
	if _, err := proxyagent.EnsureSandboxMaterial(r.root, r.projectID, r.poolID, id); err != nil {
		t.Fatal(err)
	}
	if err := proxyagent.SetSandboxEgress(r.root, r.projectID, r.poolID, id, egress.Policy{DenyByDefault: true, Allow: []string{"allowed.example"}}); err != nil {
		t.Fatal(err)
	}
	clients := filepath.Join(r.root.ProxyCerts(r.projectID, r.poolID), "clients")
	if err := os.Chmod(clients, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(clients, 0o700) })

	if err := r.removeSnapshotBuildMaterial(context.Background(), id); err == nil {
		t.Fatal("removed a build whose client certificate could not be removed")
	}
	secrets, err := os.ReadFile(r.root.ProxySecretsFile(r.projectID, r.poolID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secrets), id) {
		t.Fatal("the build's egress policy was removed while its client certificate is left")
	}

	if err := os.Chmod(clients, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.removeSnapshotBuildMaterial(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if secrets, err := os.ReadFile(r.root.ProxySecretsFile(r.projectID, r.poolID)); err != nil || strings.Contains(string(secrets), id) {
		t.Errorf("the build's policy is left after its material went (%v)", err)
	}
}
