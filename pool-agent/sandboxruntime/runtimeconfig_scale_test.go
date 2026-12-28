package sandboxruntime

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
)

// crowdedPool is a pool with as many sandboxes and routes in its SecretsFile as
// one that pinned a small pool host (#2891), in a smaller file. sbx_1 takes both
// parts of its document that are read from that file: an SSH identity and a raw
// secret.
func crowdedPool(tb testing.TB) *DockerSandboxRuntime {
	tb.Helper()
	r := runtimeConfigTestRuntime(tb)
	routes := make([]secretroute.Route, 38)
	for i := range routes {
		routes[i] = secretroute.Route{Hosts: []string{"api.example.com"}, Paths: []string{fmt.Sprintf("/repos/owner/repo/issues/%d/**", i)}}
	}
	for i := 1; i <= 100; i++ {
		grants := map[string][]secretroute.Grant{}
		for _, handle := range []string{"handle-a", "handle-b"} {
			grants[handle] = []secretroute.Grant{{Lists: [][]secretroute.Route{routes}}}
		}
		raw := map[string]proxyagent.RawSentinel{"handle-raw": {EnvName: "TOKEN", Delivery: sandboxconfig.RawDeliveryFile}}
		var ssh map[string]sandboxconfig.SSHIdentity
		if i == 1 {
			ssh = map[string]sandboxconfig.SSHIdentity{"handle-ssh": {PublicKey: "ssh-ed25519 AAAA", BindingID: "sbd_ssh"}}
			grants["handle-ssh"] = []secretroute.Grant{{Lists: [][]secretroute.Route{{{Hosts: []string{"git.example.com"}, SSH: &secretroute.SSH{}}}}}}
		}
		if err := proxyagent.UpdateSandboxPolicy(context.Background(), r.root, r.projectID, r.poolID, fmt.Sprintf("sbx_%d", i), proxyagent.SandboxPolicy{Sentinels: &proxyagent.SandboxSentinels{Sentinels: []string{"handle-a", "handle-b"}, Raw: raw, Grants: grants, SSH: ssh}}); err != nil {
			tb.Fatal(err)
		}
	}
	r.sshIdentitiesTaken.Store("sbx_1", true)
	r.rawSecretsTaken.Store("sbx_1", true)
	doc, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		tb.Fatal(err)
	}
	if len(doc.SSHIdentities) != 1 || len(doc.RawSecrets) != 1 {
		tb.Fatalf("sbx_1 was given %d SSH identities and %d raw secrets, want one of each", len(doc.SSHIdentities), len(doc.RawSecrets))
	}
	return r
}

// A status poll that finds nothing changed decides without parsing SecretsFile,
// and reads it once. Parsing it takes over a hundred thousand allocations at
// this size where deciding takes a few thousand, and each read of it allocates
// its whole size. Both counts are ones a test can hold to on any machine.
func TestDecidingAgainReadsTheSecretsFileOnceAndDoesNotParseIt(t *testing.T) {
	r := crowdedPool(t)
	decide := func() {
		if _, err := r.decideRuntimeConfig("sbx_1", nil); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(r.root.ProxySecretsFile(r.projectID, r.poolID))
	if err != nil {
		t.Fatal(err)
	}
	allocations := testing.AllocsPerRun(10, decide)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 10 {
		decide()
	}
	runtime.ReadMemStats(&after)
	allocated := (after.TotalAlloc - before.TotalAlloc) / 10
	t.Logf("%.0f allocations and %d bytes with a %d byte SecretsFile", allocations, allocated, info.Size())
	if allocations > 10000 {
		t.Fatalf("%.0f allocations to decide an unchanged document, want at most 10000", allocations)
	}
	if allocated >= 2*uint64(info.Size()) {
		t.Fatalf("%d bytes allocated to decide an unchanged document, which is room for two reads of the %d byte SecretsFile", allocated, info.Size())
	}
}

func BenchmarkDecideRuntimeConfig(b *testing.B) {
	r := crowdedPool(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.decideRuntimeConfig("sbx_1", nil); err != nil {
			b.Fatal(err)
		}
	}
}
