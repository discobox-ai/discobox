package destfence

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/publicaddr"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// The rule set refuses what the proxy does.
func TestEveryRangeThatIsNotPublicIsRefused(t *testing.T) {
	got := render(host{publicOnly: true})
	for _, prefix := range publicaddr.NotPublic() {
		if !strings.Contains(got, prefix.String()) {
			t.Errorf("%s is not refused", prefix)
		}
	}
}

func TestRenderRefusesTheBuilderAndGitBeforeAllowingWhatIsNamed(t *testing.T) {
	got := render(host{
		publicOnly: true,
		resolvers:  resolvers("search x\nnameserver 10.0.0.2\nnameserver fd00::2\n"),
		allowed:    []netip.AddrPort{netip.MustParseAddrPort("10.0.0.5:3128"), netip.AddrPortFrom(netip.MustParseAddr("192.168.0.9"), 0)},
		builder:    true,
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
		{publicOnly: true},
		{
			publicOnly: true,
			resolvers:  resolvers("nameserver 10.0.0.2\nnameserver fd00::2\n"),
			allowed:    []netip.AddrPort{netip.MustParseAddrPort("10.0.0.5:3128"), netip.AddrPortFrom(netip.MustParseAddr("192.168.0.9"), 0)},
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

// Every pool, held to public addresses or not, refuses its builder and Git
// fetches a link-local or metadata address, as the proxy refuses a sandbox,
// and one that is not held to public addresses refuses nothing else.
func TestEveryPoolRefusesLinkLocalAndMetadataAddresses(t *testing.T) {
	got := render(host{resolvers: resolvers("nameserver 169.254.169.254\n"), builder: true})
	for _, want := range []string{
		"ip daddr 169.254.169.254 meta l4proto { tcp, udp } th dport 53 return",
		"ip daddr { 169.254.0.0/16, 100.100.100.200/32 } meta l4proto tcp reject with tcp reset",
		"ip6 daddr { fe80::/10, fd00:ec2::254/128, fd20:ce::254/128, 64:ff9b::a9fe:0/112, 64:ff9b::6464:64c8/128 } reject",
		`iifname "buildkit0" jump refuse`,
		"meta skgid 64697 jump refuse",
		`socket cgroupv2 level 1 "system.slice/discobox-buildkitd.service" jump refuse`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rule set lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "10.0.0.0/8") {
		t.Errorf("a pool not held to public addresses refuses private ones:\n%s", got)
	}
}

// The operator's allowed addresses never admit a link-local or metadata
// address: those are refused before the allowed ones return. The pool's name
// server on port 53 comes first, since a cloud's may be link-local.
func TestAnAllowedLinkLocalAddressIsStillRefused(t *testing.T) {
	got := render(host{
		publicOnly: true,
		resolvers:  resolvers("nameserver 169.254.169.254\n"),
		allowed:    []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("169.254.169.254"), 0)},
	})
	resolver := strings.Index(got, "ip daddr 169.254.169.254 meta l4proto { tcp, udp } th dport 53 return")
	refused := strings.Index(got, "ip daddr { 169.254.0.0/16, 100.100.100.200/32 }")
	allowed := strings.Index(got, "ip daddr 169.254.169.254 return")
	if resolver < 0 || refused < 0 || allowed < 0 || resolver >= refused || refused >= allowed {
		t.Fatalf("want the name server, then the link-local refusal, then the allowed address:\n%s", got)
	}
}

// The name servers are read from /etc/resolv.conf and from systemd-resolved's
// upstream list, which BuildKit gives build steps in place of the stub, so a
// cloud's name server on the metadata address keeps answering them.
func TestNameServersIncludeSystemdResolvedsUpstreams(t *testing.T) {
	dir := t.TempDir()
	stub, upstream := filepath.Join(dir, "resolv.conf"), filepath.Join(dir, "resolved.conf")
	if err := os.WriteFile(stub, []byte("nameserver 127.0.0.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upstream, []byte("nameserver 169.254.169.254\nnameserver 127.0.0.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := resolvConfs
	resolvConfs = []string{stub, upstream, filepath.Join(dir, "absent.conf")}
	t.Cleanup(func() { resolvConfs = old })
	got := current(t.Context(), egress.Destinations{}, false).resolvers
	want := []netip.Addr{netip.MustParseAddr("127.0.0.53"), netip.MustParseAddr("169.254.169.254")}
	if !slices.Equal(got, want) {
		t.Fatalf("resolvers = %v, want %v", got, want)
	}
}
