package sandboxruntime

import (
	"fmt"
	"os"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
)

// crowdedPool is a pool whose SecretsFile holds 100 sandboxes' secrets, about
// the size that pinned a small pool host (#2891), with sbx_1 among them taking
// every part of its document that is read from that file.
func crowdedPool(tb testing.TB) *DockerSandboxRuntime {
	tb.Helper()
	r := runtimeConfigTestRuntime(tb)
	routes := make([]secretroute.Route, 25)
	for i := range routes {
		routes[i] = secretroute.Route{Hosts: []string{"api.example.com"}, Paths: []string{fmt.Sprintf("/repos/owner/repo/issues/%d/**", i)}}
	}
	for i := 1; i <= 100; i++ {
		grants := map[string][]secretroute.Grant{}
		for _, handle := range []string{"handle-a", "handle-b"} {
			grants[handle] = []secretroute.Grant{{Lists: [][]secretroute.Route{routes}}}
		}
		raw := map[string]proxyagent.RawSentinel{"handle-raw": {EnvName: "TOKEN", Delivery: sandboxconfig.RawDeliveryFile}}
		if err := proxyagent.UpsertSandboxSentinels(r.root, r.projectID, r.poolID, fmt.Sprintf("sbx_%d", i), []string{"handle-a", "handle-b"}, raw, grants, nil, nil); err != nil {
			tb.Fatal(err)
		}
	}
	r.sshIdentitiesTaken.Store("sbx_1", true)
	r.rawSecretsTaken.Store("sbx_1", true)
	if _, err := r.decideRuntimeConfig("sbx_1", nil); err != nil {
		tb.Fatal(err)
	}
	return r
}

// A status poll that finds nothing changed decides without parsing SecretsFile,
// and reads it once. Parsing it takes over a hundred thousand allocations at
// this size and deciding takes a few thousand, so the count is what a test can
// hold to on any machine.
func TestDecidingAgainDoesNotParseTheSecretsFile(t *testing.T) {
	r := crowdedPool(t)
	allocations := testing.AllocsPerRun(10, func() {
		if _, err := r.decideRuntimeConfig("sbx_1", nil); err != nil {
			t.Fatal(err)
		}
	})
	info, err := os.Stat(r.root.ProxySecretsFile(r.projectID, r.poolID))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%.0f allocations with a %d byte SecretsFile", allocations, info.Size())
	if allocations > 10000 {
		t.Fatalf("%.0f allocations to decide an unchanged document, want at most 10000", allocations)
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
