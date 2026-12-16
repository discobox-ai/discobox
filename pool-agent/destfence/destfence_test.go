package destfence

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/publicaddr"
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
