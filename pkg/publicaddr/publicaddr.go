// Package publicaddr says which addresses are public and which are link-local
// or a cloud's metadata address, and reads an operator's list of the hosts that may be reached
// though they are not public. The server and
// the pool proxy hold what a person names to the same answer (ADR
// 26-12-14-049 §§5–6).
package publicaddr

import (
	"net"
	"net/netip"
	"slices"
	"strings"
)

// notPublic is every range that is not public: this host, private and shared
// (CGNAT, RFC 6598) networks, loopback, link-local, multicast, reserved, the
// local-use NAT64 prefix (RFC 8215), which may carry any of them, and the
// well-known NAT64 prefix's image of each IPv4 range.
var notPublic = withNAT64Images([]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
})

// nat64 is the well-known NAT64 prefix (RFC 6052): its addresses are public
// as the IPv4 address they embed is, so each IPv4 range above is also refused
// as written in it. On an IPv6-only network with DNS64, a name that has only
// an IPv4 address in a private range answers with that address in this prefix.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// withNAT64Images adds to ranges the NAT64 image of each IPv4 range.
func withNAT64Images(ranges []netip.Prefix) []netip.Prefix {
	base := nat64.Addr().As16()
	out := slices.Clone(ranges)
	for _, p := range ranges {
		if !p.Addr().Is4() {
			continue
		}
		v4 := p.Addr().As4()
		copy(base[12:], v4[:])
		out = append(out, netip.PrefixFrom(netip.AddrFrom16(base), 96+p.Bits()))
	}
	return out
}

// NotPublic is the ranges Is answers false for, for what refuses them without
// asking about one address at a time.
func NotPublic() []netip.Prefix { return slices.Clone(notPublic) }

// Is reports whether addr is a public unicast address.
func Is(addr netip.Addr) bool {
	// A prefix contains no address with a zone.
	addr = addr.Unmap().WithZone("")
	return addr.IsValid() && !slices.ContainsFunc(notPublic, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// linkLocalOrMetadata is every range no sandbox reaches on any pool, whatever
// an operator allows: link-local unicast in either family, where most clouds'
// metadata service answers at 169.254.169.254, and the metadata addresses
// outside it: AWS's and Google Cloud's IPv6 ones, in fc00::/7, and Alibaba
// Cloud's, in the shared range 100.64.0.0/10. Each IPv4 one is also refused
// as its NAT64 image.
var linkLocalOrMetadata = withNAT64Images([]netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("100.100.100.200/32"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("fd20:ce::254/128"),
})

// LinkLocalOrMetadataRanges is the ranges LinkLocalOrMetadata answers true
// for, for what refuses them without asking about one address at a time.
func LinkLocalOrMetadataRanges() []netip.Prefix { return slices.Clone(linkLocalOrMetadata) }

// LinkLocalOrMetadata reports whether addr is link-local or a cloud's metadata
// address, written IPv4-mapped, with a zone, or in the well-known NAT64 prefix
// included.
func LinkLocalOrMetadata(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	return addr.IsValid() && slices.ContainsFunc(linkLocalOrMetadata, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// Listed reports whether allowed names host, or host:port. Each entry is a
// HOST, which allows every port, or a HOST:PORT.
func Listed(allowed []string, host, port string) bool {
	for _, entry := range allowed {
		entry = strings.TrimSpace(entry)
		if h, pt, err := net.SplitHostPort(entry); err == nil {
			if strings.EqualFold(h, host) && pt == port {
				return true
			}
			continue
		}
		if strings.EqualFold(strings.Trim(entry, "[]"), host) {
			return true
		}
	}
	return false
}
