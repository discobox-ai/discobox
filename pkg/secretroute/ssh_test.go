package secretroute

import (
	"slices"
	"strings"
	"testing"
)

// An SSH use is allowed only by an ssh=auth route to the host, open on the
// port, in every list: an HTTP route never allows it, and an SSH route never
// allows HTTP. A route that names no port opens 22 alone.
func TestDecideSSH(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lists [][]string
		host  string
		port  int
		want  bool
		why   string
	}{
		{name: "another port of a host the route names", lists: [][]string{{"github.com ssh=auth"}}, host: "github.com", port: 2222, why: "no SSH route to github.com:2222"},
		{name: "a port the route names", lists: [][]string{{"github.com ssh=auth:443"}}, host: "github.com", port: 443, want: true},
		{name: "22 beside a port the route names", lists: [][]string{{"github.com ssh=auth:443"}}, host: "github.com", port: 22, why: "no SSH route"},
		{name: "one of several ports", lists: [][]string{{"github.com ssh=auth:22,443"}}, host: "github.com", port: 22, want: true},
		{name: "a port only one list opens", lists: [][]string{{"github.com ssh=auth:22,443"}, {"github.com ssh=auth"}}, host: "github.com", port: 443, why: "no SSH route"},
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
			port := tc.port
			if port == 0 {
				port = 22
			}
			allowed, reason := Decide(lists, Request{Host: tc.host, Port: port, SSH: true})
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
	for _, text := range []string{"github.com ssh=auth", "*.example.com,gitlab.com ssh=auth", "github.com ssh=auth:443", "github.com ssh=auth:22,443"} {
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
	// 22 named alone is the route that names none; several are sorted, once.
	for text, want := range map[string]string{
		"github.com ssh=auth:22":         "github.com ssh=auth",
		"github.com ssh=auth:443,22,443": "github.com ssh=auth:22,443",
	} {
		route, err := Parse(text)
		if err != nil {
			t.Fatalf("Parse(%q): %v", text, err)
		}
		if got := Format(route); got != want {
			t.Fatalf("Format(Parse(%q)) = %q, want %q", text, got, want)
		}
	}
	if _, err := Normalize(Route{Hosts: []string{"github.com"}, SSH: &SSH{Ports: []int{70000}}}); err == nil {
		t.Fatal("Normalize kept a port out of range")
	}
	for _, text := range []string{"github.com ssh=sign", "github.com ssh=auth ssh=auth", "github.com/org ssh=auth", "GET github.com ssh=auth", "github.com ssh=auth=blocked", "github.com ssh=auth:", "github.com ssh=auth:0", "github.com ssh=auth:65536", "github.com ssh=auth:+22", "github.com ssh=auth:022", "github.com ssh=auth:22,,443", "github.com ssh=sign:22"} {
		if route, err := Parse(text); err == nil {
			t.Fatalf("Parse(%q) = %+v, want refused", text, route)
		}
	}
}

// A grant's SSH route is contained only by an SSH route of the delegation,
// and an HTTP route only by an HTTP one.
func TestProveContainedKeepsSSHApart(t *testing.T) {
	secret := routes(t, "*.example.com ssh=auth:22,443,2222", "*.example.com", "gitlab.com ssh=auth")
	for _, tc := range []struct {
		grant, limit string
		ok           bool
	}{
		{grant: "git.example.com ssh=auth", limit: "*.example.com ssh=auth", ok: true},
		{grant: "git.example.com ssh=auth", limit: "*.example.com"},
		{grant: "git.example.com", limit: "*.example.com ssh=auth"},
		{grant: "gitlab.com ssh=auth", limit: "*.example.com ssh=auth"},
		{grant: "git.example.com ssh=auth:443", limit: "*.example.com ssh=auth"},
		{grant: "git.example.com ssh=auth:22,443", limit: "*.example.com ssh=auth:22,443,2222", ok: true},
		{grant: "git.example.com ssh=auth", limit: "*.example.com ssh=auth:22,443", ok: true},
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
		{grant: "github.com ssh=auth", list: []string{"github.com ssh=auth:443"}},
		{grant: "github.com ssh=auth:22,443", list: []string{"github.com ssh=auth:443"}, ok: true},
	} {
		err := PlacesAllowed(routes(t, tc.grant), routes(t, tc.list...))
		if (err == nil) != tc.ok {
			t.Fatalf("PlacesAllowed(%q, %q) = %v, want ok %v", tc.grant, tc.list, err, tc.ok)
		}
	}
}

// HostsWithin writes the overlap of a route's hosts and another set of
// entries as route hosts: a route host an entry covers, an entry a wider route
// host covers, and, for an entry no route host can write, the wildcard route
// host that may overlap it, so the overlap is never narrower than it is.
func TestHostsWithinWritesTheOverlapAsRouteHosts(t *testing.T) {
	entries := []string{"*.pass.example", "Git.Example.com", "git.*", "10.0.0.0/8"}
	within := func(host string) bool {
		return host == "a.pass.example" || host == "git.example.com" || host == "git.corp" || host == "10.1.2.3"
	}
	for _, tc := range []struct {
		hosts []string
		want  []string
	}{
		{[]string{"*"}, []string{"*", "*.pass.example", "git.example.com"}},
		{[]string{"*.example.com"}, []string{"*.example.com", "git.example.com"}},
		{[]string{"git.example.com", "term.example"}, []string{"git.example.com"}},
		{[]string{"a.pass.example"}, []string{"a.pass.example"}},
		{[]string{"*.example"}, []string{"*.example", "*.pass.example"}},
		{[]string{"git.corp"}, []string{"git.corp"}},
		{[]string{"10.1.2.3"}, []string{"10.1.2.3"}},
		{[]string{"term.example"}, nil},
	} {
		if got := HostsWithin(tc.hosts, entries, within); !slices.Equal(got, tc.want) {
			t.Errorf("HostsWithin(%v) = %v, want %v", tc.hosts, got, tc.want)
		}
	}
	// With only entries a route host can write, a wider route is narrowed to them.
	if got := HostsWithin([]string{"*"}, []string{"git.example.com"}, func(string) bool { return false }); !slices.Equal(got, []string{"git.example.com"}) {
		t.Errorf("narrowed = %v", got)
	}
}

func TestSSHKeyRequestNamesAPortOtherThan22(t *testing.T) {
	if got, want := SSHKeyRequest("git.example", SSHPort), "discobox-access request --ssh --name git.example --hosts git.example"; got != want {
		t.Fatalf("port 22: %q, want %q", got, want)
	}
	if got, want := SSHKeyRequest("git.example", 2222), "discobox-access request --ssh --name git.example --route 'git.example ssh=auth:2222'"; got != want {
		t.Fatalf("port 2222: %q, want %q", got, want)
	}
}
