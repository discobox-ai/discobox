package secretroute

import (
	"strings"
	"testing"
)

// Every spelling of one IP address is that address, so a route that blocks
// an IPv4 address refuses it however the request writes it, and an open `*`
// route cannot be reached around the block.
func TestBlockedIPv4RouteRefusesEverySpellingOfTheAddress(t *testing.T) {
	lists := [][]Route{routes(t, "*", "192.0.2.1=blocked")}
	for _, rawURL := range []string{
		"http://192.0.2.1/x",
		"http://[::ffff:192.0.2.1]/x",
		"http://[::ffff:c000:201]/x",
		"http://[0:0:0:0:0:ffff:192.0.2.1]/x",
		"http://[::ffff:192.0.2.1%25eth0]/x",
	} {
		if allowed, reason := Decide(lists, get("GET", rawURL)); allowed {
			t.Errorf("Decide(GET %s) = allowed (%s), want refused by 192.0.2.1=blocked", rawURL, reason)
		}
	}
}

// A zoned literal is dialled as its address, and a zoned IPv4-mapped one as
// the IPv4 address, so a block on that address holds against every zoned
// spelling a request's host can carry, bracketed or not, with a port or
// without, in Decide and in HostAllowed alike (#2032).
func TestBlockedIPv4RouteRefusesAZonedMappedHost(t *testing.T) {
	lists := [][]Route{routes(t, "*", "192.0.2.1=blocked")}
	for _, host := range []string{
		"::ffff:192.0.2.1%eth0",
		"[::ffff:192.0.2.1%eth0]",
		"[::ffff:192.0.2.1%eth0]:443",
		"[::FFFF:C000:201%ETH0]:443",
	} {
		req := get("GET", "http://placeholder.test/x")
		req.Host = host
		if allowed, reason := Decide(lists, req); allowed {
			t.Errorf("Decide(GET host %q) = allowed (%s), want refused by 192.0.2.1=blocked", host, reason)
		}
		if HostAllowed(lists, host) {
			t.Errorf("HostAllowed(%q) = true, want false under 192.0.2.1=blocked", host)
		}
	}
}

// A route that writes the blocked address zoned and mapped names the IPv4
// address, as a request that writes it so does, so the block holds whichever
// side carries the zone (#2032).
func TestZonedMappedRouteBlocksTheIPv4Address(t *testing.T) {
	for _, text := range []string{
		"::ffff:192.0.2.1%eth0=blocked",
		"[::ffff:192.0.2.1%eth0]=blocked",
	} {
		lists := [][]Route{routes(t, "*", text)}
		if got := lists[0][1].Hosts; len(got) != 1 || got[0] != "192.0.2.1" {
			t.Errorf("Parse(%q) hosts = %q, want [192.0.2.1]", text, got)
		}
		if allowed, reason := Decide(lists, get("GET", "http://192.0.2.1/x")); allowed {
			t.Errorf("Decide(GET http://192.0.2.1/x) under %q = allowed (%s), want refused", text, reason)
		}
	}
}

// An IPv6 address that is not an IPv4 one (mapped or NAT64) cannot be a route
// host, zoned or not, so no block on one exists for a zoned spelling to step
// around (#2032). The refusal is the host-name rule's, not an earlier parse
// failure's.
func TestRouteRefusesAnIPv6Host(t *testing.T) {
	for _, text := range []string{"fe80::1=blocked", "[fe80::1]=blocked", "fe80::1%eth0=blocked", "[fe80::1%eth0]=blocked", "2001:db8::1=blocked"} {
		_, err := Parse(text)
		if err == nil || !strings.Contains(err.Error(), "is not a host name") {
			t.Errorf("Parse(%q) = %v, want the route host refused as not a host name", text, err)
		}
	}
}
