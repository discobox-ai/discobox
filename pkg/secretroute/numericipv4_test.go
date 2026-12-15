package secretroute

import "testing"

// A host spelled as an IPv4 address in a form inet_aton accepts but netip
// refuses (short, one 32-bit number, octal, hex), or as a NAT64 address
// mapping it, reaches that address through a resolver or network that reads
// it so. A route is matched against the address the spelling names: a route
// naming the address allows each spelling, and a route naming another
// address allows none of them.
func TestIPv4RouteMatchesNumericAndNAT64Spellings(t *testing.T) {
	spellings := []string{
		"http://192.0.2.1/x",           // the address itself
		"http://3221225985/x",          // one 32-bit number
		"http://0xc0000201/x",          // one hex number
		"http://192.513/x",             // a.b
		"http://192.0.513/x",           // a.b.c
		"http://0300.0.02.01/x",        // octal octets
		"http://0xc0.0.2.1/x",          // hex octet
		"http://[64:ff9b::c000:201]/x", // NAT64 well-known prefix
	}
	same := [][]Route{routes(t, "192.0.2.1")}
	other := [][]Route{routes(t, "192.0.2.2")}
	for _, rawURL := range spellings {
		if allowed, reason := Decide(same, get("GET", rawURL)); !allowed {
			t.Errorf("Decide(GET %s) under 192.0.2.1 = refused (%s), want allowed", rawURL, reason)
		}
		if allowed, reason := Decide(other, get("GET", rawURL)); allowed {
			t.Errorf("Decide(GET %s) under 192.0.2.2 = allowed (%s), want refused", rawURL, reason)
		}
	}
}
