package sandboxruntime

import (
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A driver carries a pool on its networks, as boxd does, or fenced at its
// provider's edge, as archil does, and a driver that does neither is refused,
// saying what it lacks (ADR 26-11-11-963 §5, ADR 26-11-16-619 §1).
func TestPoolFencing(t *testing.T) {
	allow := []machine.EgressFence{machine.EgressNone, machine.EgressAllow}
	closeDNS := []machine.EgressFence{machine.EgressNone, machine.EgressAllow, machine.EgressCloseDNS}
	credentialed := machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLAlways, Credential: true}
	for _, tc := range []struct {
		name string
		// driver is the driver's name; empty is "fake".
		driver string
		caps   machine.Capabilities
		want   Fence
		// refused is what the refusal says, when there is one.
		refused []string
	}{
		{name: "boxd", caps: machine.Capabilities{Bare: machine.BareStrip, Networks: true, Egress: allow}, want: Fence{Way: FencedOnNetwork}},
		{name: "networks and an edge", caps: machine.Capabilities{Bare: machine.BareStrip, Networks: true, Egress: closeDNS, URLs: credentialed}, want: Fence{Way: FencedOnNetwork}},
		{name: "archil", caps: machine.Capabilities{Bare: machine.BareAlways, Egress: closeDNS, URLs: credentialed}, want: Fence{Way: FencedAtEdge, CloseDNS: true}},
		{name: "a stripping edge", caps: machine.Capabilities{Bare: machine.BareStrip, Egress: closeDNS, URLs: credentialed}, want: Fence{Way: FencedAtEdge, CloseDNS: true}},
		{name: "archil before its fence closed DNS", caps: machine.Capabilities{Bare: machine.BareAlways, Egress: allow, URLs: credentialed}, refused: []string{"network of its pool's", "no resolver closed"}},
		{name: "an exposed edge", caps: machine.Capabilities{Bare: machine.BareAlways, Egress: closeDNS, URLs: machine.URLCapabilities{Ingress: machine.URLAlways, Pool: machine.URLAlways}}, refused: []string{"network of its pool's", "only a credential"}},
		{name: "networks without stripping", caps: machine.Capabilities{Networks: true, Egress: allow}, refused: []string{"nothing of its provider's account"}},
		{name: "an edge without stripping", caps: machine.Capabilities{Egress: closeDNS, URLs: credentialed}, refused: []string{"nothing of its provider's account"}},
		{name: "no egress fence", caps: machine.Capabilities{Bare: machine.BareStrip, Networks: true}, refused: []string{"cannot fence a sandbox's machine's egress"}},
		// Daytona alone, by name, is taken at the edge with no Bare and
		// DNS left open (ADR 26-12-10-771); the same capabilities under any
		// other name are refused, as "archil before its fence closed DNS"
		// and "an edge without stripping" are.
		{name: "daytona", driver: "daytona", caps: machine.Capabilities{Bare: machine.BareNever, Egress: allow, URLs: credentialed}, want: Fence{Way: FencedAtEdge}},
		// The exception never weakens a fence the capabilities give: a
		// daytona that reports close-dns and a Bare guest (771's removal
		// condition) is held to DNS closed, as archil is.
		{name: "daytona once it closes DNS", driver: "daytona", caps: machine.Capabilities{Bare: machine.BareAlways, Egress: closeDNS, URLs: credentialed}, want: Fence{Way: FencedAtEdge, CloseDNS: true}},
		{name: "daytona closing DNS before its guest is Bare", driver: "daytona", caps: machine.Capabilities{Bare: machine.BareNever, Egress: closeDNS, URLs: credentialed}, want: Fence{Way: FencedAtEdge, CloseDNS: true}},
		{name: "daytona with no credentialed URL", driver: "daytona", caps: machine.Capabilities{Bare: machine.BareNever, Egress: allow}, refused: []string{"nothing of its provider's account"}},
		{name: "daytona's capabilities under another name", caps: machine.Capabilities{Bare: machine.BareNever, Egress: allow, URLs: credentialed}, refused: []string{"nothing of its provider's account"}},
		{name: "nothing", refused: []string{"nothing of its provider's account", "cannot fence a sandbox's machine's egress"}},
	} {
		driver := tc.driver
		if driver == "" {
			driver = "fake"
		}
		got, err := PoolFencing(driver, tc.caps)
		if tc.refused == nil {
			if err != nil || got != tc.want {
				t.Errorf("%s: PoolFencing = %+v, %v; want %+v", tc.name, got, err, tc.want)
			}
			continue
		}
		if err == nil || got != (Fence{}) || !strings.Contains(err.Error(), "the "+driver+" driver cannot carry a machine pool") {
			t.Errorf("%s: PoolFencing = %+v, %v; want it refused", tc.name, got, err)
			continue
		}
		for _, want := range tc.refused {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: PoolFencing = %v, want it to say %q", tc.name, err, want)
			}
		}
	}
}
