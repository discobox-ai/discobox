package secretroute

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestGitRouteTypedRoundTrip(t *testing.T) {
	for text, want := range map[string]string{
		"github.com/acme/web git=fetch":                 "github.com/acme/web git=fetch",
		"gitlab.example.com/platform/** git=push,fetch": "gitlab.example.com/platform/** git=fetch,push",
		"github.com git=FETCH":                          "github.com git=fetch",
		"github.com/acme/web,/acme/api git=fetch,fetch": "github.com/acme/api,/acme/web git=fetch",
	} {
		route := mustParse(t, text)
		if got := Format(route); got != want {
			t.Errorf("Format(Parse(%q)) = %q, want %q", text, got, want)
		}
		if again := mustParse(t, Format(route)); Format(again) != want {
			t.Errorf("round trip of %q = %q", text, Format(again))
		}
		data, err := json.Marshal(route)
		if err != nil {
			t.Fatal(err)
		}
		var back Route
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal %s: %v", data, err)
		}
		if Format(back) != want {
			t.Errorf("JSON round trip of %q = %q", text, Format(back))
		}
		if route.HostWide() {
			t.Errorf("%q reads as host-wide", text)
		}
	}
}

func TestGitRouteRefusals(t *testing.T) {
	for text, want := range map[string]string{ //nolint:gosec // routes, not credentials
		"GET github.com/acme/web git=fetch":              "names no methods",
		"github.com/acme/web.git git=fetch":              "ends in .git",
		"github.com/acme/web/ git=fetch":                 "ends in /",
		"github.com/acme/web git=clone":                  "not fetch or push",
		"github.com/acme/web git=":                       "without empty items",
		"github.com/acme/web git=fetch git=push":         "one git=",
		"github.com/acme/web git=fetch body=/token":      "has no other block",
		"github.com/acme/web git=fetch graphql=query":    "has no other block",
		`github.com/acme/web git=fetch ws=[{"at":"/t"}]`: "has no other block",
		"github.com git=fetch ssh=auth":                  "an SSH route accepts hosts only",
	} {
		_, err := Parse(text)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want an error holding %q", text, err, want)
		}
	}
	if _, err := Normalize(Route{Hosts: []string{"github.com"}, Git: &Git{}}); err == nil {
		t.Error("a Git block with no operation normalized")
	}
}

func gitRequest(method, rawURL string) Request {
	u := strings.TrimPrefix(rawURL, "https://")
	host, _, _ := strings.Cut(u, "/")
	header := http.Header{}
	if method == http.MethodPost {
		header.Set("Content-Type", "application/x-git-upload-pack-request")
	}
	return Request{Method: method, Host: host, URL: rawURL, Header: header, Body: func() ([]byte, bool) { return []byte("0000"), true }}
}

func TestGitRouteMatchesOnlySmartHTTPForItsRepository(t *testing.T) {
	fetch := [][]Route{{mustParse(t, "github.com/acme/web git=fetch")}}
	push := [][]Route{{mustParse(t, "github.com/acme/web git=push")}}
	for _, c := range []struct {
		lists         [][]Route
		method, url   string
		want          bool
		reasonHolding string
	}{
		{fetch, "GET", "https://github.com/acme/web/info/refs?service=git-upload-pack", true, ""},
		{fetch, "GET", "https://github.com/acme/web.git/info/refs?service=git-upload-pack", true, ""},
		{fetch, "POST", "https://github.com/acme/web/git-upload-pack", true, ""},
		{fetch, "POST", "https://github.com/acme/web.git/git-upload-pack", true, ""},
		// A push is not a fetch.
		{fetch, "GET", "https://github.com/acme/web/info/refs?service=git-receive-pack", false, "does not allow a Git push"},
		{fetch, "POST", "https://github.com/acme/web.git/git-receive-pack", false, "does not allow a Git push"},
		{push, "POST", "https://github.com/acme/web.git/git-receive-pack", true, ""},
		{push, "GET", "https://github.com/acme/web/info/refs?service=git-receive-pack", true, ""},
		{push, "POST", "https://github.com/acme/web/git-upload-pack", false, "does not allow a Git fetch"},
		// The wrong method for the request.
		{fetch, "POST", "https://github.com/acme/web/info/refs?service=git-upload-pack", false, "does not allow POST"},
		{fetch, "GET", "https://github.com/acme/web/git-upload-pack", false, "does not allow GET"},
		{fetch, "PUT", "https://github.com/acme/web/git-upload-pack", false, "does not allow PUT"},
		// info/refs names exactly one service.
		{fetch, "GET", "https://github.com/acme/web/info/refs", false, "not one"},
		{fetch, "GET", "https://github.com/acme/web/info/refs?service=git-upload-pack&service=git-upload-pack", false, "not one"},
		{fetch, "GET", "https://github.com/acme/web/info/refs?service=git-upload-archive", false, "not one"},
		// Anything else under the repository is no Git request.
		{fetch, "GET", "https://github.com/acme/web", false, "not one"},
		{fetch, "GET", "https://github.com/acme/web/archive/refs/heads/main.zip", false, "not one"},
		{fetch, "GET", "https://github.com/acme/web/issues", false, "not one"},
		{fetch, "GET", "https://api.github.com/repos/acme/web", false, "no route"},
		// Another repository, or one beneath this one, is not this one.
		{fetch, "GET", "https://github.com/acme/webapp/info/refs?service=git-upload-pack", false, "no route"},
		{fetch, "GET", "https://github.com/acme/web/x/info/refs?service=git-upload-pack", false, "no route"},
		{fetch, "GET", "https://github.com/acme/web.git.git/info/refs?service=git-upload-pack", false, "no route"},
		// A path an upstream may read another way carries nothing.
		{fetch, "GET", "https://github.com/acme/x/../web/info/refs?service=git-upload-pack", false, "names a path"},
		{fetch, "GET", "https://github.com/acme/web%2Finfo/refs?service=git-upload-pack", false, ""},
		// A method named some other way is held to the same method.
		{fetch, "POST", "https://github.com/acme/web/git-upload-pack?_method=DELETE", false, "does not allow DELETE"},
	} {
		got, reason := Decide(c.lists, gitRequest(c.method, c.url))
		if got != c.want || !strings.Contains(reason, c.reasonHolding) {
			t.Errorf("%s %s: allowed=%v reason=%q, want allowed=%v with %q", c.method, c.url, got, reason, c.want, c.reasonHolding)
		}
	}
}

func TestGitRouteWithoutPathsMatchesEveryRepository(t *testing.T) {
	lists := [][]Route{{mustParse(t, "*.example.com git=fetch")}}
	for _, url := range []string{
		"https://git.example.com/info/refs?service=git-upload-pack",
		"https://git.example.com/a/b/c.git/info/refs?service=git-upload-pack",
	} {
		if ok, reason := Decide(lists, gitRequest("GET", url)); !ok {
			t.Errorf("%s: %s", url, reason)
		}
	}
	if ok, _ := Decide(lists, gitRequest("GET", "https://git.example.com/a/b")); ok {
		t.Error("a Git route without paths allowed a request that is not Git's")
	}
	// A Git route with no paths, or with every path, still restricts the
	// path to a smart-HTTP request: a path an upstream may read as another
	// request, such as the forge's API, carries nothing.
	for _, route := range []string{"*.example.com git=fetch", "git.example.com/** git=fetch"} {
		lists := [][]Route{{mustParse(t, route)}}
		for _, url := range []string{
			"https://git.example.com/api/v4/user%3F/info/refs?service=git-upload-pack",
			"https://git.example.com/api/v4/user%23/info/refs?service=git-upload-pack",
			"https://git.example.com/api/x/../v4/user/info/refs?service=git-upload-pack",
			"https://git.example.com/api%5Cv4/info/refs?service=git-upload-pack",
		} {
			if ok, reason := Decide(lists, gitRequest("GET", url)); ok {
				t.Errorf("%s allowed %s, an ambiguous path", route, url)
			} else if !strings.Contains(reason, "names a path") {
				t.Errorf("%s refused %s for %q, want the ambiguous path named", route, url, reason)
			}
		}
	}
}

func TestGitRouteIsHeldWithEveryList(t *testing.T) {
	secret := []Route{mustParse(t, "github.com")}
	binding := []Route{mustParse(t, "github.com/acme/web git=fetch")}
	req := gitRequest("GET", "https://github.com/acme/web.git/info/refs?service=git-upload-pack")
	if ok, reason := Decide([][]Route{secret, binding}, req); !ok {
		t.Fatalf("refused: %s", reason)
	}
	narrower := []Route{mustParse(t, "github.com/other/**")}
	if ok, _ := Decide([][]Route{secret, binding, narrower}, req); ok {
		t.Fatal("a list that does not allow the fetch did not refuse it")
	}
	// A credential in the body or a WebSocket message has no Git route.
	body := req
	body.At = []string{"/token"}
	if ok, _ := Decide([][]Route{binding}, body); ok {
		t.Fatal("a Git route allowed a body place")
	}
}

func TestGitRouteContainment(t *testing.T) {
	for _, c := range []struct {
		child, parent string
		want          bool
	}{
		{"github.com/acme/web git=fetch", "github.com/acme/web git=fetch,push", true},
		{"github.com/acme/web git=fetch,push", "github.com/acme/web git=fetch", false},
		{"github.com/acme/web git=fetch", "github.com/acme/** git=fetch", true},
		{"github.com/acme/** git=fetch", "github.com/acme/web git=fetch", false},
		{"github.com/acme/web git=fetch", "github.com", true},
		{"github.com/acme/web git=fetch", "github.com/acme/**", true},
		{"github.com/acme/web git=fetch", "github.com/acme/web/**", false},
		{"github.com/acme/web git=fetch", "github.com/acme/web/**,/acme/web.git/**", true},
		{"github.com/acme/* git=fetch", "github.com/acme/*/**", true},
		{"github.com git=fetch", "github.com/acme/**", false},
		{"github.com/acme/web git=fetch", "GET,POST github.com", true},
		{"github.com/acme/web git=fetch", "GET github.com", false},
		{"github.com/acme/web git=fetch", "github.com graphql=query", false},
		{"github.com/acme/web git=fetch", "gitlab.com", false},
		{"github.com/acme/web", "github.com/acme/web git=fetch", false},
	} {
		child, parent := mustParse(t, c.child), mustParse(t, c.parent)
		err := ProveContained([]Route{mustParse(t, "*")}, []Route{child}, []Route{parent})
		if (err == nil) != c.want {
			t.Errorf("%q within %q: %v, want contained=%v", c.child, c.parent, err, c.want)
		}
	}
}
