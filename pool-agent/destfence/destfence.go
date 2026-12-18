// Package destfence holds what leaves a pool past its proxy to the pool's
// destination rule (ADR 26-12-14-049 §6). The pool's builder resolves and
// pulls images itself, its build steps route out of their own network
// namespaces, and the agent fetches Git remotes itself, so a rule the proxy
// alone applied would not bind any of them. An nftables table on every pool
// refuses each of them a link-local or cloud metadata address, as the proxy
// does, and on a pool held to public addresses every address that is not
// public, but the ones the operator allows.
package destfence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/discobox-ai/discobox/pkg/publicaddr"
	"github.com/discobox-ai/discobox/pool-agent/childproc"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// GitGID is the group the agent's git fetches run as, which is how the rule
// set knows them from the agent's own connections, to the control plane and
// the pool's engine.
const GitGID = 64697 // within a rootless engine's ID range

const (
	table = "discobox_destinations"
	// buildBridge is the bridge BuildKit's build steps are attached to
	// (--oci-worker-net bridge).
	buildBridge = "buildkit0"
	// builderCgroup is the builder unit's cgroup: every socket buildkitd and
	// the processes it starts in the pool's own network namespace open.
	builderCgroup = "system.slice/" + builderUnit
	// builderUnit is the builder's systemd unit.
	builderUnit = "discobox-buildkitd.service"
	// cgroupLevels bounds the depth the builder's cgroup is matched at. The
	// level the kernel compares at counts from the machine's cgroup root on
	// some versions and from the pool's on others, and a pool that is a
	// container is some levels down. A cgroup's ID is its own, so matching
	// it at every level matches nothing else.
	cgroupLevels = 8
)

// host is what the rule set is rendered from: the rule, and what this pool is
// now.
type host struct {
	// publicOnly is whether the pool is held to public addresses. Without it
	// the rule set refuses only link-local and metadata addresses.
	publicOnly bool
	// resolvers are the name servers a refused caller may still ask.
	resolvers []netip.Addr
	// allowed are the addresses the operator allows, a zero port for every one.
	allowed []netip.AddrPort
	// builder is whether the builder's cgroup exists to be matched.
	builder bool
}

var mu sync.Mutex

// Apply loads the rule set for the rule read returns. A pool that is not held
// to public addresses gets the rules that refuse link-local and metadata
// addresses alone, and carries on, with a warning, where they cannot be
// loaded. It looks again after loading and loads again if the rule
// moved, or the builder's cgroup came or went, so that of two loads, in this
// process or another, the later state is what stays. A pool that restricts
// destinations and cannot load the rules is an error: nothing of it may carry
// on unfenced. inBuilder says the caller is starting the builder, whose cgroup
// must then be there to match.
func Apply(ctx context.Context, read func() (egress.Destinations, error), inBuilder bool) error {
	mu.Lock()
	defer mu.Unlock()
	rule, err := read()
	if err != nil {
		return fmt.Errorf("read the pool's destination rule: %w", err)
	}
	for {
		builder := builderExists()
		if inBuilder && rule.PublicOnly && !builder {
			return fmt.Errorf("the builder's cgroup %s is not there to match: this pool needs cgroup v2", builderCgroup)
		}
		if rule.PublicOnly && !builder && !inBuilder && builderActive(ctx) {
			// A builder running where its cgroup cannot be matched (cgroup
			// v1), started while the pool was unrestricted, would keep
			// pulling from private registries and fetching private build
			// contexts. Nothing of this pool may carry on unfenced.
			return fmt.Errorf("the builder is running and its cgroup %s is not there to match: this pool needs cgroup v2 to restrict destinations", builderCgroup)
		}
		if !rule.PublicOnly && !builder && (inBuilder || builderActive(ctx)) {
			// The builder fetches a build's ADD URLs and contexts itself,
			// from the pool, past the buildkit0 rule. A pool that is not
			// held to public addresses carries on as it did before it
			// refused link-local addresses, as it does without nft.
			slog.Warn("the builder's cgroup is not there to match, so its own fetches are not kept from link-local and metadata addresses: this pool needs cgroup v2", "cgroup", builderCgroup)
		}
		if err := load(ctx, rule, builder); err != nil {
			return err
		}
		next, err := read()
		if err != nil {
			return fmt.Errorf("read the pool's destination rule: %w", err)
		}
		if same(rule, next) && builder == builderExists() {
			return nil
		}
		rule = next
	}
}

// same is whether two rules render alike, whatever order they allow hosts in.
func same(a, b egress.Destinations) bool {
	return a.PublicOnly == b.PublicOnly && a.CheckUpstream == b.CheckUpstream &&
		slices.Equal(slices.Sorted(slices.Values(a.Allowed)), slices.Sorted(slices.Values(b.Allowed)))
}

// builderActive is whether the builder's unit is running, a seam for tests.
var builderActive = func(ctx context.Context) bool {
	return childproc.Run(exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", builderUnit)) == nil
}

func builderExists() bool {
	_, err := os.Stat("/sys/fs/cgroup/" + builderCgroup)
	return err == nil
}

func load(ctx context.Context, rule egress.Destinations, builder bool) error {
	if _, err := exec.LookPath("nft"); err != nil {
		if !rule.PublicOnly {
			// A pool that is not held to public addresses carries on as it
			// did before it refused link-local addresses.
			slog.Warn("this pool has no nft, so its builder and Git fetches are not kept from link-local and metadata addresses")
			return nil
		}
		return errors.New("this pool has no nft, which keeps its builder and Git fetches from addresses that are not public: give the provider a base that has nftables")
	}
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(render(current(ctx, rule, builder)))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := childproc.Run(cmd); err != nil {
		if !rule.PublicOnly {
			// A pool that is not held to public addresses, on a kernel or
			// an agent without the right to load rules, carries on as it
			// did before it refused link-local addresses.
			slog.Warn("load the rule set that keeps the pool's builder and Git fetches from link-local and metadata addresses", "error", err, "output", strings.TrimSpace(out.String()))
			return nil
		}
		return fmt.Errorf("load the rule set that keeps the pool's builder and Git fetches to public addresses: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

// resolvConfs are the files the pool's name servers are read from. Where
// /etc/resolv.conf names systemd-resolved's stub, BuildKit gives build steps
// the upstream servers resolved writes to its own file instead, and on Google
// Cloud that is the metadata address.
var resolvConfs = []string{"/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"}

// current is what the rule set is rendered from on this pool now.
func current(ctx context.Context, rule egress.Destinations, builder bool) host {
	var servers []netip.Addr
	for _, path := range resolvConfs {
		resolvConf, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) || path == resolvConfs[0] {
				slog.Warn("read the pool's name servers", "path", path, "error", err)
			}
			continue
		}
		for _, addr := range resolvers(string(resolvConf)) {
			if !slices.Contains(servers, addr) {
				servers = append(servers, addr)
			}
		}
	}
	h := host{
		publicOnly: rule.PublicOnly,
		resolvers:  servers,
		builder:    builder,
	}
	if rule.PublicOnly {
		h.allowed = resolve(ctx, rule.Allowed, net.DefaultResolver)
	}
	return h
}

// resolvers are the name servers a resolv.conf names.
func resolvers(resolvConf string) []netip.Addr {
	var out []netip.Addr
	for line := range strings.SplitSeq(resolvConf, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if addr, err := netip.ParseAddr(fields[1]); err == nil {
			out = append(out, addr.Unmap().WithZone(""))
		}
	}
	return out
}

// resolve is each allowed HOST or HOST:PORT as the addresses it is now. One
// that cannot be read or resolved allows nothing.
func resolve(ctx context.Context, allowed []string, resolver *net.Resolver) []netip.AddrPort {
	var out []netip.AddrPort
	for _, entry := range allowed {
		entry = strings.TrimSpace(entry)
		name, port := strings.Trim(entry, "[]"), 0
		if h, p, err := net.SplitHostPort(entry); err == nil {
			n, err := strconv.ParseUint(p, 10, 16)
			if err != nil || n == 0 {
				continue
			}
			name, port = h, int(n)
		}
		if name == "" {
			continue
		}
		addrs := []netip.Addr{}
		if addr, err := netip.ParseAddr(name); err == nil {
			addrs = append(addrs, addr)
		} else if addrs, err = resolver.LookupNetIP(ctx, "ip", name); err != nil {
			slog.Warn("resolve an allowed address", "host", name, "error", err)
			continue
		}
		for _, addr := range addrs {
			item := netip.AddrPortFrom(addr.Unmap().WithZone(""), uint16(port)) //nolint:gosec // parsed as 16 bits
			if !slices.Contains(out, item) {
				out = append(out, item)
			}
		}
	}
	return out
}

// render is the rule set. A build step's traffic is routed, so it is refused
// on forward. The builder's own and the Git fetches' leave from the pool, so
// they are refused on output; what stays on the pool is not a destination.
// The pool's name servers on port 53 come first: a cloud's may be on a
// link-local address, as Google Cloud's is at 169.254.169.254. Link-local and
// metadata addresses are refused next, so nothing the operator allows admits
// one. A proxy on a private address gets no exemption of its own, since
// whoever reaches it asks it for any address it reaches: the operator allows
// it, or it is refused like any other. A connection is reset rather than
// dropped, so a refused caller fails at once.
func render(h host) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s\ndelete table inet %s\ntable inet %s {\n", table, table, table)
	b.WriteString("\tchain refuse {\n")
	for _, addr := range h.resolvers {
		fmt.Fprintf(&b, "\t\t%s daddr %s meta l4proto { tcp, udp } th dport 53 return\n", family(addr), addr)
	}
	refuseRanges(&b, publicaddr.LinkLocalOrMetadataRanges())
	if h.publicOnly {
		refusePublicOnly(&b, h)
	}
	b.WriteString("\t}\n")
	fmt.Fprintf(&b, "\tchain forward {\n\t\ttype filter hook forward priority filter; policy accept;\n\t\tiifname %q jump refuse\n\t}\n", buildBridge)
	b.WriteString("\tchain output {\n\t\ttype filter hook output priority filter; policy accept;\n\t\toifname \"lo\" accept\n")
	fmt.Fprintf(&b, "\t\tmeta skgid %d jump refuse\n", GitGID)
	if h.builder {
		for level := 1; level <= cgroupLevels; level++ {
			fmt.Fprintf(&b, "\t\tsocket cgroupv2 level %d %q jump refuse\n", level, builderCgroup)
		}
	}
	b.WriteString("\t}\n}\n")
	return b.String()
}

// refusePublicOnly is the refuse chain's rules for a pool held to public
// addresses: the operator's allowed ones, then every one that is not public.
func refusePublicOnly(b *strings.Builder, h host) {
	for _, item := range h.allowed {
		if item.Port() == 0 {
			fmt.Fprintf(b, "\t\t%s daddr %s return\n", family(item.Addr()), item.Addr())
		} else {
			fmt.Fprintf(b, "\t\t%s daddr %s tcp dport %d return\n", family(item.Addr()), item.Addr(), item.Port())
		}
	}
	refuseRanges(b, publicaddr.NotPublic())
}

// refuseRanges is the rules that refuse every address in ranges, a set for
// each family.
func refuseRanges(b *strings.Builder, ranges []netip.Prefix) {
	for _, set := range []struct {
		family string
		is6    bool
	}{{"ip", false}, {"ip6", true}} {
		var members []string
		for _, prefix := range ranges {
			if prefix.Addr().Is6() == set.is6 {
				members = append(members, prefix.String())
			}
		}
		if len(members) == 0 {
			continue
		}
		match := fmt.Sprintf("%s daddr { %s }", set.family, strings.Join(members, ", "))
		fmt.Fprintf(b, "\t\t%s meta l4proto tcp reject with tcp reset\n", match)
		fmt.Fprintf(b, "\t\t%s reject\n", match)
	}
}

func family(addr netip.Addr) string {
	if addr.Is6() {
		return "ip6"
	}
	return "ip"
}
