// Package publicaddr says which addresses are public, and reads an operator's
// list of the hosts that may be reached though they are not. The server and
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
// (CGNAT, RFC 6598) networks, loopback, link-local, multicast, reserved, and
// the local-use NAT64 prefix (RFC 8215), which may carry any of them.
var notPublic = []netip.Prefix{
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
