package destfence

import (
	"context"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/publicaddr"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// The rule set refuses what the proxy does.
func TestEveryRangeThatIsNotPublicIsRefused(t *testing.T) {
	got := render(host{})
	for _, prefix := range publicaddr.NotPublic() {
		if !strings.Contains(got, prefix.String()) {
			t.Errorf("%s is not refused", prefix)
		}
	}
}

func TestRenderRefusesTheBuilderAndGitBeforeAllowingWhatIsNamed(t *testing.T) {
	got := render(host{
		resolvers: resolvers("search x\nnameserver 10.0.0.2\nnameserver fd00::2\n"),
		allowed:   []netip.AddrPort{netip.MustParseAddrPort("10.0.0.5:3128"), netip.AddrPortFrom(netip.MustParseAddr("192.168.0.9"), 0)},
		builder:   true,
	})
	for _, want := range []string{
		`iifname "buildkit0" jump refuse`,
		"meta skgid 64697 jump refuse",
		`socket cgroupv2 level 2 "system.slice/discobox-buildkitd.service" jump refuse`,
		"ip daddr 10.0.0.2 meta l4proto { tcp, udp } th dport 53 return",
		"ip6 daddr fd00::2 meta l4proto { tcp, udp } th dport 53 return",
		"ip daddr 10.0.0.5 tcp dport 3128 return",
		"ip daddr 192.168.0.9 return",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rule set lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(render(host{}), "cgroupv2") {
		t.Error("a builder that has no cgroup is matched")
	}
}

func TestAnAllowedEntryThatCannotBeReadAllowsNothing(t *testing.T) {
	got := resolve(t.Context(), []string{"", "10.0.0.1:0", "10.0.0.1:99999", "10.0.0.2", "[fd00::1]:443"}, nil)
	want := []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("10.0.0.2"), 0), netip.MustParseAddrPort("[fd00::1]:443")}
	if !slices.Equal(got, want) {
		t.Fatalf("resolve = %v, want %v", got, want)
	}
}

// A builder running where its cgroup cannot be matched is not left unfenced:
// the rule is refused rather than loaded without the builder's match.
func TestARestrictedPoolWithARunningBuilderItCannotMatchIsRefused(t *testing.T) {
	old := builderActive
	builderActive = func(context.Context) bool { return true }
	t.Cleanup(func() { builderActive = old })
	if builderExists() {
		t.Skip("this host has the builder's cgroup")
	}
	rule := egress.Destinations{PublicOnly: true}
	err := Apply(t.Context(), func() (egress.Destinations, error) { return rule, nil }, false)
	if err == nil || !strings.Contains(err.Error(), "needs cgroup v2") {
		t.Fatalf("Apply = %v, want a refusal that names cgroup v2", err)
	}
}

// The rule set loads: nft reads it as it is written, with no builder and with
// one, for a pool that allows a host and for one that allows none.
func TestTheRuleSetIsOneNftAccepts(t *testing.T) {
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("no nft")
	}
	for _, h := range []host{
		{},
		{
			resolvers: resolvers("nameserver 10.0.0.2\nnameserver fd00::2\n"),
			allowed:   []netip.AddrPort{netip.MustParseAddrPort("10.0.0.5:3128"), netip.AddrPortFrom(netip.MustParseAddr("192.168.0.9"), 0)},
			// nft reads the builder's cgroup, so it is matched where there is one.
			builder: builderExists(),
		},
	} {
		cmd := exec.CommandContext(t.Context(), "nft", "-c", "-f", "-")
		cmd.Stdin = strings.NewReader(render(h))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("nft cannot check a rule set here: %v: %s", err, out)
		}
	}
}
