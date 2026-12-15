// Package hostscope answers one question, the same way everywhere it is asked:
// does this scope cover this destination?
//
// A host is normalized here (Normalize, List) the one way every side spells
// a destination: the control plane stores hosts so, and the proxy reports
// them so. A scope covers itself and everything beneath it; what still reads
// that rule is the proxy's match of a request against a credential's report
// scope (ADR 26-10-13-595). A secret route's host does not: it covers itself
// alone, and `*.h` is how a route names the hosts beneath h (pkg/secretroute,
// ADR 26-10-27-880 §4), so a route is never matched with Covers.
package hostscope

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// Host is a host string read as far as its spelling goes, and no further:
// lowercased, trimmed, without a port or an IPv6 literal's brackets, and
// without the trailing dot of a fully qualified name. It is the host a client
// named, so it is what a certificate presented to that client names and
// where a request configured with it is sent. Policy compares Normalize,
// which also reads an IP literal as its address.
//
// Only a dot that ends a name goes: one after a letter, digit, `-` or `_`.
// Anything else stays as written, so `.` never becomes the empty wildcard and
// `*.` never becomes `*`. `h.` is h in DNS, and a dNSName SAN never carries
// the dot (RFC 5280), so a strict verifier refuses a certificate that does.
func Host(host string) string {
	return lowerName(hostPart(host))
}

// hostPart is host trimmed and without a port or an IPv6 literal's
// brackets, its case as written.
func hostPart(host string) string {
	host = strings.TrimSpace(host)
	if trimmed, _, err := net.SplitHostPort(host); err == nil {
		return trimmed
	}
	if literal, ok := strings.CutPrefix(host, "["); ok && strings.HasSuffix(literal, "]") && isAddr(strings.TrimSuffix(literal, "]")) {
		// An IPv6 literal is bracketed only beside a port; without one it
		// is the address, as SplitHostPort gives it when a port follows.
		return strings.TrimSuffix(literal, "]")
	}
	return host
}

// lowerName is a host part lowercased, without the trailing dot of a fully
// qualified name.
func lowerName(host string) string {
	host = strings.ToLower(host)
	if name, ok := strings.CutSuffix(host, "."); ok && name != "" && endsLabel(name) {
		host = name
	}
	return host
}

// Normalize is the one reading of a host string that policy compares: Host,
// and an IP literal read as its address. The proxy reports the destination
// this way, so anything stored differently is a scope that can never match.
// `h.` is h in DNS and to the proxy's own policy, so a route or scope that
// read it as another name would be stepped around by a request that spelled
// it so (#1538).
//
// An IP literal is its address, written the one way netip writes it: an
// IPv4 address in IPv6's mapped form (`::ffff:192.0.2.1`, `::ffff:c000:201`)
// is the IPv4 address, as the proxy's dialer connects to it, and an IPv6
// address is written as netip shortens it. A zone stays only on a link-scoped
// address, the one kind a zone selects among: `fe80::1%eth0` and
// `fe80::1%eth1` are different machines on different links, so a route to
// one must not reach the other. On any other address the kernel ignores the
// zone, so `2001:db8::1%x` is 2001:db8::1 and is read so. A route or scope
// that read another spelling of one address as another host would be
// stepped around by a request that wrote it so (#1621).
//
// So is an IPv4 address in a spelling netip refuses but inet_aton, and so
// glibc's getaddrinfo, reads as the address: one 32-bit number, `a.b` or
// `a.b.c` with the last part filling the remaining bytes, and parts in octal
// (a leading `0`) or hex (`0x`). Go's resolver refuses them, so the proxy's
// own dial fails, but an upstream proxy is handed the host as written and
// may resolve it with getaddrinfo. And an address in NAT64's well-known
// prefix (`64:ff9b::/96`) is the IPv4 address it embeds, which a NAT64
// network routes it to; a network-specific prefix cannot be known here, so
// only the well-known one is read. No DNS name is all-numeric or `0x`
// labels, so no name is read as an address (#2021).
//
// A host that is not ASCII is read as Go's HTTP transport reads it before it
// dials: mapped by UTS 46 (idna.Lookup.ToASCII), so a fullwidth digit is its
// ASCII digit, U+3002 is a dot, a fullwidth letter is its ASCII letter, and an
// internationalized name is its punycode. `１２７.0.0.1` is 127.0.0.1, and
// `ＡＰＩ.h` is api.h. A host the mapping refuses stays as written, as the
// transport dials it so; `*` and `_` are among what it refuses, so the
// mapping reads a pattern's name after its leading `*.` alone, and `*.ｈ` is
// `*.h`. The mapping runs on the host as written, before it is lowercased,
// because lowercasing first changes it (`İ`). A rule that read such a host
// as the name it is spelled with would be stepped around by a request that
// wrote its target so: `*` would admit an address it does not name (#2491).
//
// These readings are for comparing alone. What the proxy presents to a
// client, or dials, is the host as the client or the configuration wrote it
// (Host): a NAT64 address is reachable only as written on the IPv6-only
// network it exists for, and a client verifies a certificate against the
// name it asked for.
func Normalize(host string) string {
	host = lowerName(toASCII(hostPart(host)))
	if addr, ok := inetAton(host); ok {
		return addr.String()
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if !addr.IsLinkLocalUnicast() && !addr.IsLinkLocalMulticast() && !addr.IsInterfaceLocalMulticast() {
			addr = addr.WithZone("")
		}
		// After the zone goes: a prefix contains no zoned address.
		return unwrapNAT64(addr).String()
	}
	return host
}

// toASCII maps a host that is not ASCII as Go's HTTP transport does before
// it dials (net/http's idnaASCII), and returns any other host, or one the
// mapping refuses, as it is. A pattern's leading `*.`, which the mapping
// refuses, is kept and the name after it mapped.
func toASCII(host string) string {
	if isASCII(host) {
		return host
	}
	wildcard, rest := "", host
	if after, ok := strings.CutPrefix(host, "*."); ok {
		wildcard, rest = "*.", after
	}
	mapped, err := idna.Lookup.ToASCII(rest)
	if err != nil {
		return host
	}
	return wildcard + mapped
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// nat64 is NAT64's well-known prefix (RFC 6052), 64:ff9b::/96.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// unwrapNAT64 is the IPv4 address an address in the well-known NAT64 prefix
// embeds in its last four bytes, and any other address as it is.
func unwrapNAT64(addr netip.Addr) netip.Addr {
	if !nat64.Contains(addr) {
		return addr
	}
	b := addr.As16()
	return netip.AddrFrom4([4]byte(b[12:]))
}

// inetAton reads host as glibc's inet_aton does, the reading getaddrinfo
// gives an IPv4 literal: one to four parts split by dots, each a number as C
// writes one (`0x` hex, a leading `0` octal, decimal otherwise) with at least
// one digit; every part but the last is one byte, and the last fills the
// bytes that remain. Anything else, a trailing dot or an empty part
// included, is not an address.
func inetAton(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var addr uint32
	for i, part := range parts {
		n, ok := atonPart(part)
		if !ok {
			return netip.Addr{}, false
		}
		if i < len(parts)-1 {
			if n > 0xff {
				return netip.Addr{}, false
			}
			addr |= uint32(n) << (8 * (3 - i))
			continue
		}
		bits := 8 * (4 - i)
		if bits < 32 && n >= 1<<bits {
			return netip.Addr{}, false
		}
		addr |= uint32(n)
	}
	return netip.AddrFrom4([4]byte{byte(addr >> 24), byte(addr >> 16), byte(addr >> 8), byte(addr)}), true
}

// atonPart reads one part of an inet_aton address, as strtoul with base 0
// reads it when it must consume the whole part: `0x` and at least one hex
// digit, a `0` and octal digits, or decimal digits, at most 32 bits. With
// its base given, ParseUint takes no sign, prefix or underscore, as strtoul
// takes none after the prefix.
func atonPart(part string) (uint64, bool) {
	base := 10
	switch {
	case strings.HasPrefix(part, "0x"):
		base, part = 16, part[2:]
	case len(part) > 1 && part[0] == '0':
		base, part = 8, part[1:]
	}
	if part == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(part, base, 32)
	if err != nil {
		return 0, false
	}
	return n, true
}

func isAddr(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// endsLabel reports whether name's last character can end a DNS label.
func endsLabel(name string) bool {
	r, _ := utf8.DecodeLastRuneInString(name)
	return r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// Covers reports whether scope authorizes traffic to host.
//
// A scope covers itself and anything beneath it: github.com covers
// api.github.com and uploads.github.com. It does not cover its parent —
// api.github.com is not authority over github.com, which is a different host
// serving different things — so the relation is deliberately one-way.
//
// An empty scope covers everything. That is the wildcard grant, which stays an
// explicit administrative act; nothing in the agent credentials flow can
// produce one.
func Covers(scope, host string) bool {
	scope, host = Normalize(scope), Normalize(host)
	if scope == "" {
		return true
	}
	if host == "" {
		// A destination nothing named cannot be shown to be inside a scope,
		// and a check that cannot be made fails closed.
		return false
	}
	if scope == host {
		return true
	}
	return strings.HasSuffix(host, "."+scope)
}

// Specificity ranks how closely a scope answers for a host, smallest first:
// the host itself, then a parent of it, then the wildcard. It is what picks
// between two grants that both cover a destination — the narrower one is the
// one whose author was thinking about this host.
func Specificity(scope, host string) int {
	scope, host = Normalize(scope), Normalize(host)
	switch {
	case scope != "" && scope == host:
		return 0
	case scope != "" && Covers(scope, host):
		return 1
	default:
		return 2
	}
}

// TooBroad reports whether a scope is so wide that it cannot have been meant
// as one: a single label, like "com" or "internal", covers every host under a
// public suffix. It is a guard on what a person may type, not a security
// boundary — the wildcard scope is the honest way to say "anywhere", and it is
// already an explicit act.
func TooBroad(scope string) bool {
	scope = Normalize(scope)
	return scope != "" && !strings.Contains(scope, ".")
}

// CommonParent is the scope that would cover both hosts: the deeper of the two
// when one is already beneath the other, and the shared suffix when they are
// siblings. It is empty when they share nothing but a public suffix, which is
// not a scope anybody should be offered.
//
// It exists so a refusal can name the binding that would have worked —
// api.github.com and github.com share github.com — rather than only saying
// which one did not.
func CommonParent(a, b string) string {
	a, b = Normalize(a), Normalize(b)
	if a == "" || b == "" {
		return ""
	}
	if Covers(a, b) {
		return a
	}
	if Covers(b, a) {
		return b
	}
	// Siblings: walk the shared labels back from the end. api.github.com and
	// uploads.github.com give github.com.
	al, bl := strings.Split(a, "."), strings.Split(b, ".")
	var shared []string
	for i, j := len(al)-1, len(bl)-1; i >= 0 && j >= 0 && al[i] == bl[j]; i, j = i-1, j-1 {
		shared = append([]string{al[i]}, shared...)
	}
	if len(shared) < 2 {
		// One label is a public suffix, not a site.
		return ""
	}
	return strings.Join(shared, ".")
}

// List is the one reading of a list of hosts a request or grant names (ADR
// 26-10-02-393 §1): each normalized, empties and repeats dropped, in the order
// given, so the first stays the first wherever one host has to stand for all.
func List(hosts ...string) []string {
	var out []string
	for _, host := range hosts {
		if host = Normalize(host); host != "" && !slices.Contains(out, host) {
			out = append(out, host)
		}
	}
	return out
}

// CoversAny reports whether any of scopes authorizes traffic to host. No
// scopes at all is the wildcard, as an empty scope is for Covers.
func CoversAny(scopes []string, host string) bool {
	if len(scopes) == 0 {
		return Covers("", host)
	}
	return slices.ContainsFunc(scopes, func(scope string) bool { return Covers(scope, host) })
}

// CoversEvery reports whether scopes authorize traffic to every one of hosts:
// what one list of hosts must be of another to sit inside it, as a grant's
// must be of the delegation it is handed on under. No hosts is the wildcard,
// which only the wildcard covers.
func CoversEvery(scopes, hosts []string) bool {
	if len(hosts) == 0 {
		return len(scopes) == 0
	}
	return !slices.ContainsFunc(hosts, func(host string) bool { return !CoversAny(scopes, host) })
}

// Covering returns the first of scopes that covers host, and whether one does.
// It is what names where a request is approved for, when a grant names several
// places: the one this destination falls under.
func Covering(scopes []string, host string) (string, bool) {
	for _, scope := range scopes {
		if Covers(scope, host) {
			return Normalize(scope), true
		}
	}
	return "", len(scopes) == 0 && Covers("", host)
}

// SpecificityAny is Specificity for a list of scopes: that of the closest one.
// No scopes ranks as the wildcard.
func SpecificityAny(scopes []string, host string) int {
	best := Specificity("", host)
	for _, scope := range scopes {
		best = min(best, Specificity(scope, host))
	}
	return best
}
