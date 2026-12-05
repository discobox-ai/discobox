package secretroute

import "testing"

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
