package secretroute

import (
	"strings"
	"testing"
)

// An SSH use is allowed only by an ssh=auth route to the host in every list:
// an HTTP route never allows it, and an SSH route never allows HTTP.
func TestDecideSSH(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lists [][]string
		host  string
		want  bool
		why   string
	}{
		{name: "an open SSH route", lists: [][]string{{"github.com ssh=auth"}}, host: "github.com", want: true},
		{name: "a wildcard SSH route", lists: [][]string{{"*.example.com ssh=auth"}}, host: "git.example.com", want: true},
		{name: "a host it does not name", lists: [][]string{{"github.com ssh=auth"}}, host: "gitlab.com", why: "no SSH route"},
		{name: "a host written as the remote may", lists: [][]string{{"github.com ssh=auth"}}, host: "GitHub.com.", want: true},
		{name: "an HTTP route only", lists: [][]string{{"github.com"}}, host: "github.com", why: "no SSH route"},
		{name: "an HTTP route beside an SSH route to another host", lists: [][]string{{"github.com", "gitlab.com ssh=auth"}}, host: "github.com", why: "no SSH route"},
		{name: "a list that refuses everything", lists: [][]string{{"github.com ssh=auth"}, {}}, host: "github.com", why: "no SSH route"},
		{name: "no lists at all", host: "github.com", why: "no routes"},
		{name: "every list allows it", lists: [][]string{{"github.com ssh=auth"}, {"*.com ssh=auth"}}, host: "github.com", want: true},
		{name: "one list of several does not", lists: [][]string{{"github.com ssh=auth"}, {"github.com"}}, host: "github.com", why: "no SSH route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lists := make([][]Route, 0, len(tc.lists))
			for _, list := range tc.lists {
				lists = append(lists, routes(t, list...))
			}
			allowed, reason := Decide(lists, Request{Host: tc.host, SSH: true})
			if allowed != tc.want || !strings.Contains(reason, tc.why) {
				t.Fatalf("Decide = %v, %q; want %v and a reason with %q", allowed, reason, tc.want, tc.why)
			}
		})
	}
}

// An ssh=auth route allows no HTTP request to its hosts, nor counts as a host
// left open to one.
func TestSSHRouteAllowsNoHTTP(t *testing.T) {
	lists := [][]Route{routes(t, "github.com ssh=auth")}
	if allowed, _ := Decide(lists, get("GET", "https://github.com/")); allowed {
		t.Fatal("an HTTP request was allowed by an SSH route")
	}
	if HostAllowed(lists, "github.com") {
		t.Fatal("an SSH route left its host open to HTTP")
	}
}

// ssh=auth reads and writes back as itself, and takes nothing but auth, once,
// on hosts alone.
func TestParseSSHRoute(t *testing.T) {
	for _, text := range []string{"github.com ssh=auth", "*.example.com,gitlab.com ssh=auth"} {
		route, err := Parse(text)
		if err != nil {
			t.Fatalf("Parse(%q): %v", text, err)
		}
		if route.SSH == nil {
			t.Fatalf("Parse(%q) has no SSH", text)
		}
		if got := Format(route); got != text {
			t.Fatalf("Format(Parse(%q)) = %q", text, got)
		}
	}
	for _, text := range []string{"github.com ssh=sign", "github.com ssh=auth ssh=auth", "github.com/org ssh=auth", "GET github.com ssh=auth", "github.com ssh=auth=blocked"} {
		if route, err := Parse(text); err == nil {
			t.Fatalf("Parse(%q) = %+v, want refused", text, route)
		}
	}
}

// A grant's SSH route is contained only by an SSH route of the delegation,
// and an HTTP route only by an HTTP one.
func TestProveContainedKeepsSSHApart(t *testing.T) {
	secret := routes(t, "*.example.com ssh=auth", "*.example.com", "gitlab.com ssh=auth")
	for _, tc := range []struct {
		grant, limit string
		ok           bool
	}{
		{grant: "git.example.com ssh=auth", limit: "*.example.com ssh=auth", ok: true},
		{grant: "git.example.com ssh=auth", limit: "*.example.com"},
		{grant: "git.example.com", limit: "*.example.com ssh=auth"},
		{grant: "gitlab.com ssh=auth", limit: "*.example.com ssh=auth"},
	} {
		err := ProveContained(secret, routes(t, tc.grant), routes(t, tc.limit))
		if (err == nil) != tc.ok {
			t.Fatalf("ProveContained(%q within %q) = %v, want ok %v", tc.grant, tc.limit, err, tc.ok)
		}
	}
}

// A grant's SSH route is refused when the list it is held to has no SSH route
// to its hosts, as the proxy would refuse every use of it.
func TestPlacesAllowedNeedsAnSSHRouteForAnSSHGrant(t *testing.T) {
	for _, tc := range []struct {
		grant string
		list  []string
		ok    bool
	}{
		{grant: "github.com ssh=auth", list: []string{"github.com ssh=auth"}, ok: true},
		{grant: "github.com ssh=auth", list: []string{"*.com ssh=auth"}, ok: true},
		{grant: "github.com ssh=auth", list: []string{"github.com"}},
		{grant: "github.com ssh=auth", list: []string{"gitlab.com ssh=auth"}},
	} {
		err := PlacesAllowed(routes(t, tc.grant), routes(t, tc.list...))
		if (err == nil) != tc.ok {
			t.Fatalf("PlacesAllowed(%q, %q) = %v, want ok %v", tc.grant, tc.list, err, tc.ok)
		}
	}
}
