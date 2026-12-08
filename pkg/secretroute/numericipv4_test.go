package secretroute

import "testing"

// A host spelled as an IPv4 address in a form inet_aton accepts but netip
// refuses (short, one 32-bit number, octal, hex), or as a NAT64 address
// mapping it, reaches that address through a resolver or network that reads
// it so. A block on the address must hold against it under an open `*`,
// whether the spelling is refused or read as the address.
func TestBlockedIPv4RouteRefusesNumericAndNAT64Spellings(t *testing.T) {
	lists := [][]Route{routes(t, "*", "192.0.2.1=blocked")}
	for _, rawURL := range []string{
		"http://192.0.2.1/x",           // the address itself: refused today
		"http://3221225985/x",          // one 32-bit number
		"http://0xc0000201/x",          // one hex number
		"http://192.513/x",             // a.b
		"http://192.0.513/x",           // a.b.c
		"http://0300.0.02.01/x",        // octal octets
		"http://0xc0.0.2.1/x",          // hex octet
		"http://[64:ff9b::c000:201]/x", // NAT64 well-known prefix
	} {
		if allowed, reason := Decide(lists, get("GET", rawURL)); allowed {
			t.Errorf("Decide(GET %s) = allowed (%s), want refused by 192.0.2.1=blocked", rawURL, reason)
		}
	}
}
