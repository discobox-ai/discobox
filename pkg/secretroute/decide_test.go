package secretroute

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// routes parses typed routes, failing the test on a bad one.
func routes(t *testing.T, texts ...string) []Route {
	t.Helper()
	out := make([]Route, 0, len(texts))
	for _, text := range texts {
		route, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, route)
	}
	return out
}

// get is a request with an empty body.
func get(method, rawURL string) Request {
	u, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	return Request{Method: method, Host: u.Hostname(), URL: rawURL, Body: func() ([]byte, bool) { return nil, true }}
}

// A path is read the ways upstreams read an ASCII path, and anything an
// upstream may read in more ways than those makes it ambiguous.
func TestRequestPaths(t *testing.T) {
	for raw, want := range map[string]struct {
		paths     []string
		ambiguous string // a word of why, or "" for none
	}{
		"https://x.test":                  {[]string{"/"}, ""},
		"https://x.test/mcp/readonly?q=1": {[]string{"/mcp/readonly"}, ""},
		"https://x.test/mcp/readonly/":    {[]string{"/mcp/readonly/"}, ""},
		"/relative/only":                  {[]string{"/relative/only"}, ""},
		"https://x.test/admin./x":         {[]string{"/admin./x"}, ""},
		"https://x.test/admin%20/x":       {[]string{"/admin /x"}, "escaped"},
		"https://x.test/v1/x:run":         {[]string{"/v1/x:run"}, ""},
		"https://x.test/public/x::$DATA":  {[]string{"/public/x::$DATA"}, ""},
		// A URL that does not parse is sent on as it is.
		"https://x.test/%zz":          {[]string{"/"}, "parse"},
		"https://x.test/admin/%u0061": {[]string{"/"}, "parse"},
		// An encoded "/" is read both ways: decoded, and kept in its segment
		// as a server routing on the path as sent would keep it.
		"https://x.test/mcp/x%2Freadonly": {[]string{"/mcp/x/readonly", "/mcp/x%2Freadonly"}, ""},
		// A ";" is read both ways too: as data, and as the start of path
		// parameters a servlet container drops, as sent or decoded.
		"https://x.test/admin;x/who.jsp":      {[]string{"/admin;x/who.jsp", "/admin/who.jsp"}, ""},
		"https://x.test/public;a/b;c=d/e?q=;": {[]string{"/public;a/b;c=d/e", "/public/b/e"}, ""},
		"https://x.test/admin%3Bx/who.jsp":    {[]string{"/admin;x/who.jsp", "/admin/who.jsp"}, ""},
		"https://x.test/public/x;%2Fy":        {[]string{"/public/x;/y", "/public/x/y", "/public/x;%2Fy", "/public/x"}, ""},
		// The steps in every order: decoded twice, then parameters removed.
		"https://x.test/admin%253Bx/y": {[]string{"/admin%3Bx/y", "/admin;x/y", "/admin/y"}, ""},
		// Dot segments, as sent, encoded, decoded twice or three times,
		// behind a ";" parameter, or from an IIS %u escape.
		"https://x.test/mcp/readonly/../write":         {[]string{"/mcp/write"}, "dots"},
		"https://x.test/mcp/%2e%2e/write":              {[]string{"/write"}, "dots"},
		"https://x.test/public/%252e%252e/admin":       {[]string{"/public/%2e%2e/admin", "/admin"}, "dots"},
		"https://x.test/public/%25252e%25252e/admin":   {[]string{"/public/%252e%252e/admin", "/public/%2e%2e/admin", "/admin"}, "dots"},
		"https://x.test/public/..;/admin/who.jsp":      {[]string{"/public/..;/admin/who.jsp", "/admin/who.jsp"}, "dots"},
		"https://x.test/public/%25u002e%25u002e/admin": {[]string{"/public/%u002e%u002e/admin", "/admin"}, "dots"},
		// Segments of dots and spaces Windows reads as dot segments, and
		// one ahead of an NTFS stream name.
		"https://x.test/public/..%20/admin": {[]string{"/public/.. /admin"}, "escaped"},
		"https://x.test/public/..+/admin":   {[]string{"/public/..+/admin"}, "dots"},
		"https://x.test/public/.../x":       {[]string{"/public/.../x"}, "dots"},
		"https://x.test/a/.:x/b":            {[]string{"/a/.:x/b"}, "dots"},
		// An empty segment.
		"https://x.test/a//b": {[]string{"/a/b"}, "empty"},
		// A "?" or "#" once decoded, which a server reading the decoded path
		// as a URL ends it at.
		"https://x.test/a/x%3F/b":   {[]string{"/a/x?/b"}, "ends it"},
		"https://x.test/a/x%23/b":   {[]string{"/a/x#/b"}, "ends it"},
		"https://x.test/a/x%253F/b": {[]string{"/a/x%3F/b", "/a/x?/b"}, "ends it"},
		// "\", a control byte, and a byte outside ASCII, however reached.
		"https://x.test/public/..%5Cadmin":         {[]string{"/public/..\\admin"}, "read as"},
		"https://x.test/admin%00/x":                {[]string{"/admin\x00/x"}, "control"},
		"https://x.test/admin%2500/x":              {[]string{"/admin%00/x", "/admin\x00/x"}, "control"},
		"https://x.test/public/%c0%ae%c0%ae/admin": {[]string{"/public/\xc0\xae\xc0\xae/admin"}, "ASCII"},
		"https://x.test/public/%EF%BC%A1":          {[]string{"/public/\uff21"}, "ASCII"},
		"https://x.test/public/%25u0101":           {[]string{"/public/%u0101", "/public/\u0101"}, "ASCII"},
		// A UTF-16 surrogate pair an IIS %u escape names, decoded to its
		// character (U+1D41F, which NFKC folds to "f"), and a lone surrogate.
		"https://x.test/public/%25uD835%25uDC1F": {[]string{"/public/%uD835%uDC1F", "/public/\U0001D41F"}, "ASCII"},
		"https://x.test/public/%25uD800":         {[]string{"/public/%uD800", "/public/\uFFFD"}, "ASCII"},
	} {
		got, ambiguous, err := RequestPaths(raw)
		if err != nil || !slices.Equal(got, want.paths) {
			t.Errorf("RequestPaths(%q) = %q (%v), want %q", raw, got, err, want.paths)
			continue
		}
		if want.ambiguous == "" && ambiguous != "" || !strings.Contains(ambiguous, want.ambiguous) {
			t.Errorf("RequestPaths(%q) ambiguous = %q, want %q", raw, ambiguous, want.ambiguous)
		}
		// BodyPlaces and WebSocketCandidate match the first reading alone.
		if decoded, ok := decodedPath(raw); !ok || decoded != got[0] {
			t.Errorf("decodedPath(%q) = %q, want RequestPaths' first, %q", raw, decoded, got[0])
		}
	}
}

func TestPercentUDecoded(t *testing.T) {
	for in, want := range map[string]string{
		"/a/%u002e%u002e":  "/a/..",
		"/a/%U0041":        "/a/A",
		"/a/%uD835%uDC1F":  "/a/\U0001D41F",
		"/a/%ud835%udc1fx": "/a/\U0001D41Fx",
		"/a/%uD800":        "/a/\uFFFD",
		"/a/%uD800x":       "/a/\uFFFDx",
		"/a/%uDC1F":        "/a/\uFFFD",
		"/a/%uDC1F%uD835":  "/a/\uFFFD\uFFFD",
		"/a/%uD835%uD835":  "/a/\uFFFD\uFFFD",
		"/a/%uD835%u0041":  "/a/\uFFFDA",
		"/a/%uD835%uDC1":   "/a/\uFFFD%uDC1",
		"/a/%u12":          "/a/%u12",
		"/a/b":             "/a/b",
	} {
		if got := percentUDecoded(in); got != want {
			t.Errorf("percentUDecoded(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHostPatterns(t *testing.T) {
	for _, tc := range []struct {
		pattern, host string
		want          bool
	}{
		{"api.github.com", "api.github.com", true},
		{"API.github.com", "api.github.com", true},
		// A host no longer covers the hosts beneath it: that is *.h.
		{"github.com", "api.github.com", false},
		{"*.github.com", "api.github.com", true},
		{"*.github.com", "a.b.github.com", true},
		{"*.github.com", "github.com", false},
		{"*.github.com", "github.com.evil.test", false},
		{"*.github.com", "evilgithub.com", false},
		{"*", "anything.test", true},
		{"*", "", false},
	} {
		_, got := hostPatternScore(tc.pattern, tc.host)
		if got != tc.want {
			t.Fatalf("host pattern %q on %q = %v, want %v", tc.pattern, tc.host, got, tc.want)
		}
	}
}

// A route's literal segment matches a request's exactly, trailing dots and
// spaces included: a route never reaches a path its writer did not name, and
// one naming a segment that ends in a dot (a DNS zone) matches it.
func TestPathPatternsTrailingDots(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"/admin/**", "/admin./x", false},
		{"/admin/**", "/admin .. /x", false},
		{"/admin./**", "/admin/x", false},
		{"/admin./**", "/admin./x", true},
		{"/admin/**", "/administrator", false},
		{"/admin/**", "/admin.x/y", false},
		{"/*/x", "/a./x", true},
	} {
		if got := pathMatches(splitPath(tc.pattern), splitPath(tc.path)); got != tc.want {
			t.Errorf("pattern %q on %q = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

// A path is read a bounded number of ways, none longer than it, and one past
// pathLimit, or one whose readings come to more than readingBytes, has no
// readings: Decide refuses it, and BodyPlaces and WebSocketCandidate name
// nothing past the length. The sandbox writes the path.
func TestRequestPathsAreBounded(t *testing.T) {
	// Every step changes something here, and each decoding level is a
	// reading of its own, so the readings multiply.
	crafted := "/a;x/" + strings.Repeat("%25", 24) + "3B/%2F/d%253B/%25u002f/"
	readings, _, err := RequestPaths("https://x.test" + crafted)
	if err != nil || len(readings) < 8 || len(readings) > 256 {
		t.Fatalf("a crafted path read %d ways (%v), want a bounded few hundred", len(readings), err)
	}
	for _, reading := range readings {
		if len(reading) > len(crafted) {
			t.Fatalf("reading %q is longer than its path %q", reading, crafted)
		}
	}
	list := [][]Route{routes(t, "x.test/** body=/k", "x.test/**")}
	// Long, so a few readings pass the bound.
	many := "https://x.test" + crafted + strings.Repeat("a/", (pathLimit-len(crafted))/2)
	if got, _, err := RequestPaths(many); got != nil || err == nil {
		t.Fatalf("a path reading too many ways read %d, want none and an error", len(got))
	}
	if allowed, reason := Decide(list, get("GET", many)); allowed || !strings.Contains(reason, "too many ways") {
		t.Fatalf("Decide on a path reading too many ways = %v (%s), want refused for it", allowed, reason)
	}
	// One ambiguity reads a long path a few ways, within the bound.
	if allowed, reason := Decide(list, get("GET", "https://x.test/a;x/"+strings.Repeat("a/", (pathLimit-8)/2))); !allowed {
		t.Fatalf("Decide on a long path with one ambiguity refused: %s", reason)
	}

	over := "https://x.test/public/" + strings.Repeat("a", pathLimit)
	if got, _, err := RequestPaths(over); got != nil || err == nil {
		t.Fatalf("a path past the limit read %d ways, want none and an error", len(got))
	}
	list = [][]Route{routes(t, "x.test/public/** body=/k", "x.test/public/**")}
	if allowed, reason := Decide(list, get("GET", over)); allowed || !strings.Contains(reason, "longer than 16 KiB") {
		t.Fatalf("Decide past the limit = %v (%s), want refused for its length", allowed, reason)
	}
	if allowed, reason := Decide(list, get("GET", "https://x.test/public/"+strings.Repeat("a", pathLimit-len("/public/")))); !allowed {
		t.Fatalf("Decide at the limit refused: %s", reason)
	}
	grants := []Grant{{Lists: list}}
	if got := BodyPlaces(grants, time.Now(), get("POST", over)); len(got) != 0 {
		t.Fatalf("BodyPlaces past the limit = %q, want none", got)
	}
	if got := BodyPlaces(grants, time.Now(), get("POST", "https://x.test/public/a")); len(got) != 1 {
		t.Fatalf("BodyPlaces under the limit = %q, want /k", got)
	}
}

func TestPathPatterns(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"/", "/", true},
		{"/", "/a", false},
		{"/a", "/a", true},
		{"/a", "/A", false},  // an upstream may mind case
		{"/a", "/a/", false}, // or serve /a/ apart from /a
		{"/a/*", "/a/", false},
		{"/a/**", "/a/", true},
		{"/a/*", "/a/b/", false},
		{"/a/*/**", "/a/b/", true},
		{"/a/", "/a/", true}, // a pattern's trailing "/" is the request's
		{"/a/", "/a", false},
		{"/a/", "/a/b", false},
		{"/a/*/", "/a/b/", true},
		{"/a/*/", "/a/b", false},
		{"/a", "/a/b", false}, // a literal path is the whole path
		{"/a", "/ab", false},
		{"/a/*", "/a/b", true},
		{"/a/*", "/a", false},
		{"/a/*", "/a/b/c", false},
		{"/a/*/c", "/a/b/c", true},
		{"/a/**", "/a", true},
		{"/a/**", "/a/b/c", true},
		{"/a/**", "/ab", false},
		{"/**", "/", true},
		{"/**", "/x/y", true},
		{"/*", "/", false},
	} {
		if got := pathMatches(splitPath(tc.pattern), splitPath(tc.path)); got != tc.want {
			t.Fatalf("path pattern %q on %q = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

// PathMayMatch is the lenient side: a meter must not miss a request any
// upstream might read as the pattern's path, so case, a trailing "/", ";"
// parameters, trailing dots, an ambiguous path and one too long to read all
// count, and a path read one way that is not the pattern's does not.
func TestPathMayMatch(t *testing.T) {
	patterns := []string{"/v1/messages"}
	for rawURL, want := range map[string]bool{
		"https://x.test/v1/messages":                                true,
		"https://x.test/V1/Messages":                                true,
		"https://x.test/v1/messages/":                               true,
		"https://x.test/v1/messages;x":                              true,
		"https://x.test/v1/messages.":                               true,
		"https://x.test/v1/../v1/messages":                          true,
		"https://x.test/v1%5Cmessages":                              true,
		"https://x.test/v1/messages/" + strings.Repeat("a", 17<<10): true,
		"https://x.test/v1/messages/count_tokens":                   false,
		"https://x.test/v1/models":                                  false,
		"https://x.test/":                                           false,
	} {
		if got := PathMayMatch(patterns, rawURL); got != want {
			t.Errorf("PathMayMatch(%q) = %v, want %v", rawURL[:min(len(rawURL), 60)], got, want)
		}
	}
	if !PathMayMatch(nil, "https://x.test/anything") {
		t.Error("PathMayMatch with no patterns = false, want true")
	}
}

// A route whose pattern ends in "/" matches the requests it names, and an
// ASP.NET cookieless token in place of a "*" segment does not carry a
// credential to the path ASP.NET routes once it is removed.
func TestDecidePathShapes(t *testing.T) {
	for _, tc := range []struct {
		route, path string
		want        bool
	}{
		{"x.test/v1/users/", "/v1/users/", true},
		{"x.test/v1/users/", "/v1/users", false},
		{"x.test/v1/users", "/v1/users/", false},
		{"x.test/a/*/b", "/a/x/b", true},
		{"x.test/a/*/b", "/a/(S(x))/b", false},
		{"x.test/a/*/b", "/a/(s(x)x)/b", false},
		{"x.test/odata/*", "/odata/Products(1)", true},
		{"x.test/**", "/a/(S(x))/b", true},
		{"x.test/a/100%", "/a/100%25", true}, // a "%" that starts no escape stays in the decoded path
		// An encoded "/" is read kept and decoded, and both must match: **
		// over the part that holds it does, the decoded path alone does not.
		{"x.test/projects/**", "/projects/g%2Fp/issues", true},
		{"x.test/projects/g/p/**", "/projects/g%2Fp/issues", false},
	} {
		req := Request{Method: "GET", Host: "x.test", URL: "https://x.test" + tc.path, Body: func() ([]byte, bool) { return nil, true }}
		if allowed, reason := Decide([][]Route{routes(t, tc.route)}, req); allowed != tc.want {
			t.Errorf("Decide(%s under %s) = %v (%s), want %v", tc.path, tc.route, allowed, reason, tc.want)
		}
	}
}

// An upstream that normalizes a path further before routing it cannot take a
// credential out of the open path it was granted for: every reading must be
// covered, and a path an upstream may read in a way none is matches no route
// that names a path. A route that names none, or only /**, allows them all.
func TestDecideHoldsUpstreamNormalizationsToAnOpenPath(t *testing.T) {
	list := routes(t, "x.test/public/**")
	unbounded := [][]Route{routes(t, "x.test"), routes(t, "x.test/**")}
	for request, want := range map[string]bool{
		"GET https://x.test/public/a.b~c":                       true,
		"GET https://x.test/public/a.b%20c":                     false,
		"GET https://x.test/PUBLIC/x":                           false,
		"GET https://x.test/public/..%5Cadmin":                  false,
		"GET https://x.test/public/..\\admin":                   false,
		"GET https://x.test/public/%252e%252e/admin":            false,
		"GET https://x.test/public/%25252e%25252e/admin":        false,
		"GET https://x.test/public/%c0%ae%c0%ae/admin":          false,
		"GET https://x.test/public/%c0%ae%c0%ae%c0%afadmin":     false,
		"GET https://x.test/public/..%20/admin":                 false,
		"GET https://x.test/public/..%2e/admin":                 false,
		"GET https://x.test/public/..%253B/admin":               false,
		"GET https://x.test/public/x%2500/..%5C..%5Cadmin":      false,
		"GET https://x.test/public/x%00/..%5C..%5Cadmin":        false,
		"GET https://x.test/public/%252e%252e%255c..%255cadmin": false,
		// A ";" parameter dropped before a decoding that makes a "/".
		"GET https://x.test/public/a%3B%5Cb%5Cc/..%5C..%5C..%5Cadmin": false,
		"GET https://x.test/public/a%3B%252Fb/..%252F..%252Fadmin":    false,
		"GET https://x.test/public/a%3B%c0%afb/..%c0%af..%c0%afadmin": false,
		// A NUL cut before a decoding that makes a "/".
		"GET https://x.test/public/a%00%252F../../../admin": false,
		// Dot segments resolved by a proxy in front, then "\" or "%2F" read
		// by the upstream behind it.
		"GET https://x.test/public/a%5Cb/../..%5Cadmin":                  false,
		"GET https://x.test/public/a%2Fb/../..%2Fadmin":                  false,
		"GET https://x.test/public/a%252fb/../c%252f..%252f..%252fadmin": false,
		"GET https://x.test/public/a%5C..%5C..%5Cx/../admin":             false,
		// IIS's %u escapes, and fullwidth forms Windows' best fit converts.
		"GET https://x.test/public/%25u002e%25u002e/admin": false,
		// A %u surrogate pair whose character folds to the "f" that ends a
		// "%2f", then decoded again; and lone or reversed surrogates.
		"GET https://x.test/public/..%252%25uD835%25uDC1Fadmin": false,
		"GET https://x.test/public/%25uD800":                    false,
		"GET https://x.test/public/%25uDC1F%25uD835":            false,
		"GET https://x.test/public/..%EF%BC%BCadmin":            false,
		"GET https://x.test/public/..%EF%BC%8Fadmin":            false,
		"GET https://x.test/public/%EF%BC%8E%EF%BC%8E/admin":    false,
		"GET https://x.test/public/%EF%BC%A1":                   false,
		// Characters some code page's best fit turns into "\\", "/", ".", ";"
		// or "%", and ordinary characters outside ASCII: none is read, so
		// all are refused under a route that names a path.
		"GET https://x.test/public/..%C2%A5admin":            false,
		"GET https://x.test/public/..%E2%82%A9admin":         false,
		"GET https://x.test/public/..%E2%88%95admin":         false,
		"GET https://x.test/public/..%EF%B9%A8admin":         false,
		"GET https://x.test/public/%E2%80%A4%E2%80%A4/admin": false,
		"GET https://x.test/public/..%CD%BE/admin":           false,
		"GET https://x.test/public/price%C2%A5100":           false,
		"GET https://x.test/public/..%EF%BC%852fadmin":       false,
		"GET https://x.test/public/%EF%BD%81dmin":            false,
		// Fullwidth digits and letters that finish an escape, and best-fit
		// spaces Windows then trims.
		"GET https://x.test/public/..%EF%BC%85%EF%BC%92%EF%BD%86admin":                                                                                 false,
		"GET https://x.test/public/%EF%BC%85%EF%BD%95%EF%BC%90%EF%BC%90%EF%BC%92%EF%BD%85%EF%BC%85%EF%BD%95%EF%BC%90%EF%BC%90%EF%BC%92%EF%BD%85/admin": false,
		"GET https://x.test/public/..%E3%80%80/admin":                                                                                                  false,
		"GET https://x.test/public/..%E2%80%83/admin":                                                                                                  false,
		// Best-fit look-alikes of hex digits that finish an escape: ² is 2,
		// Ē is E, Ć is C, ② is 2.
		"GET https://x.test/public/..%25%C2%B2fadmin":                      false,
		"GET https://x.test/public/%EF%B9%AA2%C4%92%EF%B9%AA2%C4%92/admin": false,
		"GET https://x.test/public/..%EF%B9%AA5%C4%86admin":                false,
		"GET https://x.test/public/%C4%92%C2%B2/x":                         false,
		"GET https://x.test/public/..%25%E2%91%A1fadmin":                   false,
		// Microsoft's published best-fit tables: ´ is "/" under cp1253 and
		// ٪ "%" under cp1252; φ, ε and ٢ are f, e and 2; ð is d under cp932
		// and e under cp936.
		"GET https://x.test/public/..%C2%B4admin":              false,
		"GET https://x.test/public/..%D9%AA2fadmin":            false,
		"GET https://x.test/public/..%252%CF%86admin":          false,
		"GET https://x.test/public/%252%CE%B5%252%CE%B5/admin": false,
		"GET https://x.test/public/..%25%D9%A2fadmin":          false,
		"GET https://x.test/public/%252%C3%B0%252%C3%B0/admin": false,
		"GET https://x.test/public/%CF%86%CE%B5%D9%A2/x":       false,
		// Overlong forms, read by old IIS without checking continuation bits.
		"GET https://x.test/public/..%c1%1cadmin": false,
		"GET https://x.test/public/..%c0%2fadmin": false,
		// One code page's best fit alone: cp932 turns ¥ into "\" and keeps
		// ／ as it is.
		"GET https://x.test/public/a/b%EF%BC%8Fc/..%C2%A5..%C2%A5..%C2%A5admin": false,
		// An overlong decoder that checks continuation bits keeps the "/"
		// after C1 that one ignoring them swallows.
		"GET https://x.test/public/a/x%C1/%C0%AE%C0%AE/%C0%AE%C0%AE/%C0%AE%C0%AE/admin": false,
		// Dot segments an upstream routes on unresolved (an Express router
		// mounted at /admin).
		"GET https://x.test/admin/../public/x": false,
		"GET https://x.test/public/./x":        false,
		// An empty segment, a URL that does not parse, and a double-byte
		// character whose second byte is "\" (ソ is 83 5C in cp932).
		"GET https://x.test/public//x":        false,
		"GET https://x.test/public/%u0061":    false,
		"GET https://x.test/public/%E3%82%BD": false,
		// A "?" or "#" once decoded, which a server reading the decoded path
		// as a URL (nginx proxy_pass with $uri, Apache mod_rewrite) ends it
		// at, and "+" read as a space.
		"GET https://x.test/public/..%3F/admin": false,
		"GET https://x.test/public/..%23/admin": false,
		"GET https://x.test/public/..+/admin":   false,
		// An ASP.NET cookieless token, removed before routing.
		"GET https://x.test/public/(S(x))/x":         false,
		"GET https://x.test/public/%28A%28x%29%29/x": false,
	} {
		method, rawURL, _ := strings.Cut(request, " ")
		req := Request{Method: method, Host: "x.test", URL: rawURL, Body: func() ([]byte, bool) { return nil, true }}
		allowed, reason := Decide([][]Route{list}, req)
		if allowed != want {
			t.Errorf("Decide(%s) = %v (%s), want %v", request, allowed, reason, want)
		}
		if !allowed && reason == "" {
			t.Errorf("Decide(%s) refused without a reason", request)
		}
		for _, open := range unbounded {
			if allowed, reason := Decide([][]Route{open}, req); !allowed {
				t.Errorf("Decide(%s) under %s refused: %s", request, Format(open[0]), reason)
			}
		}
	}
}

// Trailing dots and spaces are matched, not read: an open route naming a
// segment that ends in a dot matches it, and one naming the segment without
// the dot does not match it with one.
func TestDecideTrailingDotSegments(t *testing.T) {
	list := routes(t, "pdns.example/api/v1/servers/localhost/zones/example.org./**", "pdns.example/api/v1/servers/localhost/zones/x.test/**")
	for request, want := range map[string]bool{
		"GET https://pdns.example/api/v1/servers/localhost/zones/example.org.":         true,
		"GET https://pdns.example/api/v1/servers/localhost/zones/example.org./records": true,
		"GET https://pdns.example/api/v1/servers/localhost/zones/example.org/records":  false,
		"GET https://pdns.example/api/v1/servers/localhost/zones/x.test/records":       true,
		"GET https://pdns.example/api/v1/servers/localhost/zones/x.test./records":      false,
		"GET https://pdns.example/api/v1/servers/localhost/zones/x.test%20/records":    false,
	} {
		method, rawURL, _ := strings.Cut(request, " ")
		if allowed, reason := Decide([][]Route{list}, get(method, rawURL)); allowed != want {
			t.Fatalf("Decide(%s) = %v (%s), want %v", request, allowed, reason, want)
		}
	}
}

// A list allows a request only when an open route matches it and no blocked
// route does: a block refuses wherever it matches, however much more
// specific an open route beside it is (ADR 26-11-23-665 §1).
func TestDecideReasons(t *testing.T) {
	jsonType := http.Header{"Content-Type": {"application/json"}}
	withBody := func(req Request, header http.Header, body string, readable bool) Request {
		req.Header = header
		req.Body = func() ([]byte, bool) { return []byte(body), readable }
		return req
	}
	const graphql = "https://172.17.0.1/graphql"
	const mcp = "https://api.githubcopilot.com/mcp"
	for _, tc := range []struct {
		routes []string
		req    Request
		want   string
	}{
		{
			[]string{"x.test"},
			get("GET", "https://y.test/"),
			"this credential has no route to GET y.test/",
		},
		{
			[]string{"x.test/public/**"},
			get("GET", "https://x.test/public/..%5Cadmin"),
			`route x.test/public/** names a path, so does not allow one an upstream may read another way: the request's path holds a "\", which some servers read as "/"`,
		},
		{
			[]string{"x.test"},
			get("GET", "https://y.test/a%1b[2Jb"),
			`this credential has no route to GET "y.test/a\x1b[2Jb"`,
		},
		{
			[]string{"172.17.0.1/graphql graphql=query"},
			post(graphql, `{"query":"mutation { deleteRepository(input: {}) { x } }"}`),
			"route 172.17.0.1/graphql graphql=query does not allow a mutation",
		},
		{
			[]string{"172.17.0.1/graphql graphql=mutation:createPullRequest"},
			post(graphql, `{"query":"mutation { deleteRepository(input: {}) { x } }"}`),
			"route 172.17.0.1/graphql graphql=mutation:createPullRequest does not allow the root field deleteRepository",
		},
		{
			[]string{"172.17.0.1/graphql graphql=query"},
			withBody(get("POST", graphql), jsonType, "", false),
			"route 172.17.0.1/graphql graphql=query needs the body, which could not be read (too large, of undeclared length, or in an encoding the proxy cannot decode)",
		},
		{
			[]string{"172.17.0.1/graphql graphql=query"},
			post(graphql, `{"extensions":{}}`),
			"route 172.17.0.1/graphql graphql=query could not parse the GraphQL request (no document, a persisted query, or one that does not parse)",
		},
		{
			[]string{"api.githubcopilot.com/mcp mcp=get_*"},
			post(mcp, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file"}}`),
			"route api.githubcopilot.com/mcp mcp=get_* does not allow the tool write_file",
		},
		{
			// A tool name from the body is escaped.
			[]string{"api.githubcopilot.com/mcp mcp=get_*"},
			post(mcp, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x\u001b]0;y"}}`),
			`route api.githubcopilot.com/mcp mcp=get_* does not allow the tool "x\x1b]0;y"`,
		},
		{
			[]string{"api.githubcopilot.com/mcp mcp=*"},
			post(mcp, `{"jsonrpc":"2.0","id":1,"method":"resources/read"}`),
			"route api.githubcopilot.com/mcp mcp=* does not allow the MCP method resources/read",
		},
		{
			[]string{"POST api.x.test/things/*"},
			withBody(get("POST", "https://api.x.test/things/1?_method=DELETE"), nil, "", true),
			"route POST api.x.test/things/* does not allow DELETE, named by _method in the URL",
		},
		{
			[]string{"POST api.x.test/things/*"},
			withBody(get("POST", "https://api.x.test/things/1"), jsonType, `{"_method":"DELETE","_method":"DELETE"}`, true),
			"route POST api.x.test/things/* does not allow DELETE, named by _method in the body",
		},
		{
			// A body whose _method does not parse names the Content-Type it
			// was read by, so a client can tell what it was taken for.
			[]string{"POST api.x.test/things/*"},
			withBody(get("POST", "https://api.x.test/things/1"), http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, `{"a":"100%"}`, true),
			"route POST api.x.test/things/* cannot tell what method the body's _method names: its Content-Type is application/x-www-form-urlencoded, and the body does not parse as a URL-encoded form",
		},
		{
			[]string{"POST api.x.test/things/*"},
			withBody(get("POST", "https://api.x.test/things/1"), nil, "a=%zz", true),
			"route POST api.x.test/things/* cannot tell what method the body's _method names: it has no Content-Type, so it is read as a URL-encoded form, and the body does not parse as a URL-encoded form",
		},
		{
			// The Content-Type is the sandbox's, so it is escaped.
			[]string{"POST api.x.test/things/*"},
			withBody(get("POST", "https://api.x.test/things/1"), http.Header{"Content-Type": {"application/json; x=\x1b]0"}}, `{"_method":1}`, true),
			`route POST api.x.test/things/* cannot tell what method the body's _method names: its Content-Type is "application/json; x=\x1b]0", and the body does not parse as JSON, names _method more than once, or gives it a value that is not a string`,
		},
		{
			[]string{"POST api.x.test/things/*"},
			withBody(get("POST", "https://api.x.test/things/1"), nil, "", false),
			"route POST api.x.test/things/* needs the body, which could not be read (too large, of undeclared length, or in an encoding the proxy cannot decode)",
		},
		{
			[]string{"POST api.x.test/things/*"},
			get("PUT", "https://api.x.test/things/1"),
			"route POST api.x.test/things/* does not allow PUT",
		},
		{
			// The most specific near miss is named.
			[]string{"GET api.x.test", "POST api.x.test/things/*"},
			get("PUT", "https://api.x.test/things/1"),
			"route POST api.x.test/things/* does not allow PUT",
		},
	} {
		_, reason := Decide([][]Route{routes(t, tc.routes...)}, tc.req)
		if reason != tc.want {
			t.Errorf("Decide(%v) reason\n got %q\nwant %q", tc.routes, reason, tc.want)
		}
	}
}

// A credential is sent where its routes say and only there: no routes, or no
// lists at all, allows nothing (ADR 26-10-27-880 §1).
func TestDecideAllowsNothingWithoutRoutes(t *testing.T) {
	for _, lists := range [][][]Route{nil, {}, {nil}, {{{Hosts: []string{"example.com"}}}, {}}} {
		if allowed, reason := Decide(lists, get("GET", "https://example.com/")); allowed || reason == "" {
			t.Fatalf("Decide(%v) = %v %q, want a refusal", lists, allowed, reason)
		}
	}
}

// Every list must allow: a binding narrows its secret, and a parent narrows
// the binding handed on under it. No list unblocks what another blocks.
func TestDecideHoldsARequestToEveryList(t *testing.T) {
	secret := routes(t, "*.github.com", "github.com/acme/**")
	binding := routes(t, "api.github.com/repos/acme/**")
	parent := routes(t, "*")
	lists := [][]Route{secret, binding, parent}
	for _, tc := range []struct {
		url     string
		allowed bool
	}{
		{"https://api.github.com/repos/acme/web/pulls", true},
		{"https://api.github.com/repos/other/web", false}, // off the binding
		{"https://github.com/admin", false},               // off the binding, and blocked by the secret
	} {
		if allowed, reason := Decide(lists, get("GET", tc.url)); allowed != tc.allowed {
			t.Fatalf("Decide(%s) = %v (%s), want %v", tc.url, allowed, reason, tc.allowed)
		}
	}
	// A binding's open route cannot reopen a path its secret blocks.
	reopen := [][]Route{secret, routes(t, "github.com/admin/**")}
	if allowed, _ := Decide(reopen, get("GET", "https://github.com/admin/x")); allowed {
		t.Fatal("a binding reopened a path its secret blocks")
	}
	// A parent's method limit holds the binding under it.
	methods := [][]Route{routes(t, "api.github.com"), routes(t, "GET api.github.com")}
	if allowed, _ := Decide(methods, get("POST", "https://api.github.com/x")); allowed {
		t.Fatal("a list without the method allowed it")
	}
}

func TestHostAllowed(t *testing.T) {
	lists := [][]Route{
		routes(t, "*.github.com", "github.com/acme/**"),
		routes(t, "api.github.com"),
	}
	if !HostAllowed(lists, "API.github.com:443") {
		t.Fatal("a host every list opens was refused")
	}
	if HostAllowed(lists, "uploads.github.com") {
		t.Fatal("a host one list does not open was allowed")
	}
	if HostAllowed(nil, "api.github.com") || HostAllowed([][]Route{{}}, "api.github.com") {
		t.Fatal("no routes allowed a host")
	}
	for _, tc := range []struct {
		name   string
		routes []string
		host   string
		want   bool
	}{
		{"an exact host does not cover beneath it", []string{"github.com"}, "api.github.com", false},
		// A host Go's transport maps to ASCII before it dials is the host it
		// dials, on both sides: a route on api.github.com reads ＡＰＩ.github.com
		// as it, and a route written with fullwidth letters is the name they
		// map to (#2491).
		{"a fullwidth host is the host it maps to", []string{"api.github.com"}, "ＡＰＩ.github.com", true},
		{"a U+3002 dot is a dot", []string{"api.github.com"}, "api。github。com", true},
		{"a fullwidth route is the host it maps to", []string{"ａｐｉ.github.com"}, "api.github.com", true},
		{"a fullwidth suffix pattern is the suffix it maps to", []string{"*.ｇｉｔｈｕｂ.com"}, "api.github.com", true},
		{"a fullwidth host is not another name", []string{"api.github.com"}, "ａｐｉｓ.github.com", false},
	} {
		if got := HostAllowed([][]Route{routes(t, tc.routes...)}, tc.host); got != tc.want {
			t.Fatalf("%s: HostAllowed(%v, %s) = %v, want %v", tc.name, tc.routes, tc.host, got, tc.want)
		}
	}
	if HostAllowed([][]Route{RefusingList()}, "github.com") {
		t.Fatal("explicit empty host set allowed a host")
	}
}

func TestDecideRequiresEveryPathReading(t *testing.T) {
	allowed := routes(t, "api.github.com/repos/acme/**")
	req := get("GET", "https://api.github.com/repos/acme/%2e%2e/other")
	if ok, _ := Decide([][]Route{allowed}, req); ok {
		t.Fatal("granted an ambiguous path without coverage for all readings")
	}
}

func TestDecideReadsTheBodyLazilyAndOnce(t *testing.T) {
	calls := 0
	body := func() ([]byte, bool) {
		calls++
		return []byte(`{"query":"{ viewer { login } }"}`), true
	}
	plain := routes(t, "api.github.com")
	if allowed, _ := Decide([][]Route{plain}, Request{Method: "POST", Host: "api.github.com", URL: "https://api.github.com/graphql", Body: body}); !allowed || calls != 0 {
		t.Fatalf("allowed %v, body read %d times without a protocol block", allowed, calls)
	}
	offPath := routes(t, "api.github.com/other graphql=mutation", "api.github.com")
	if allowed, _ := Decide([][]Route{offPath}, Request{Method: "POST", Host: "api.github.com", URL: "https://api.github.com/graphql", Body: body}); !allowed || calls != 0 {
		t.Fatalf("allowed %v, body read %d times for a protocol route off the path", allowed, calls)
	}
	several := routes(t, "api.github.com/graphql graphql=mutation", "api.github.com/graphql graphql=query", "api.github.com/graphql graphql=*:viewer")
	lists := [][]Route{several, several}
	if allowed, reason := Decide(lists, Request{Method: "POST", Host: "api.github.com", URL: "https://api.github.com/graphql", Body: body}); !allowed || calls != 1 {
		t.Fatalf("allowed %v (%s), body read %d times, want once", allowed, reason, calls)
	}
}

// A request is held to every method it names: its request line's, its
// override headers', and _method in its URL or URL-encoded form body.
func TestDecideMethodOverrides(t *testing.T) {
	open := routes(t, "GET,POST api.example.com/**")
	form := http.Header{"Content-Type": {"application/x-www-form-urlencoded; charset=utf-8"}}
	request := func(method, rawURL string, header http.Header, body string, readable bool) Request {
		req := get(method, rawURL)
		req.Header = header
		req.Body = func() ([]byte, bool) { return []byte(body), readable }
		return req
	}
	jsonType := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	const files = "https://api.example.com/files/1"
	for _, tc := range []struct {
		name  string
		req   Request
		allow bool
	}{
		{"the request line alone", request("POST", files, nil, "", true), true},
		{"X-HTTP-Method-Override", request("POST", files, http.Header{"X-Http-Method-Override": {"DELETE"}}, "", true), false},
		{"X-HTTP-Method", request("POST", files, http.Header{"X-Http-Method": {"delete"}}, "", true), false},
		{"X-Method-Override", request("POST", files, http.Header{"X-Method-Override": {"DELETE"}}, "", true), false},
		{"an override the route lists", request("POST", files, http.Header{"X-Http-Method-Override": {"GET"}}, "", true), true},
		{"one of several overrides", request("POST", files, http.Header{"X-Http-Method-Override": {"GET", "PUT, DELETE"}}, "", true), false},
		{"_method in the URL", request("POST", files+"?_method=DELETE", nil, "", true), false},
		{"_method in a form body", request("POST", files, form, "a=1&_method=delete", true), false},
		{"a form body without _method", request("POST", files, form, "a=1", true), true},
		{"a form body that cannot be read", request("POST", files, form, "", false), false},
		{"a form body that does not parse", request("POST", files, form, "a=%zz", true), false},
		{"_method in a body that is neither a form nor JSON", request("POST", files, http.Header{"Content-Type": {"text/plain"}}, "_method=DELETE", true), true},
		{"a multipart upload", request("POST", files, http.Header{"Content-Type": {"multipart/form-data; boundary=x"}}, "--x\r\nContent-Disposition: form-data; name=\"_method\"\r\n\r\nDELETE\r\n--x--", true), false},
		{"a multipart/mixed body naming _method", request("POST", files, http.Header{"Content-Type": {"multipart/mixed; boundary=x"}}, "--x\r\nContent-Disposition: form-data; name=\"_method\"\r\n\r\nDELETE\r\n--x--", true), false},
		{"a multipart/related body", request("POST", files, http.Header{"Content-Type": {"Multipart/Related; boundary=x"}}, "", true), false},
		{"a multipart upload with an override header", request("POST", files, http.Header{"Content-Type": {"Multipart/Form-Data; boundary=x"}, "X-Http-Method-Override": {"DELETE"}}, "", true), false},
		{"_method in a PUT's JSON body", request("PUT", files, jsonType, `{"_method":"DELETE"}`, true), false},
		{"_method in a PUT's form body", request("PUT", files, form, "_method=DELETE", true), false},
		// A POST with no Content-Type is parsed as a form (Rack, Rails,
		// Sinatra); a GET with none is not read.
		{"_method in a POST without a Content-Type", request("POST", files, nil, "_method=DELETE", true), false},
		{"a POST without a Content-Type or _method", request("POST", files, nil, "a=1", true), true},
		{"a POST without a Content-Type that cannot be read", request("POST", files, nil, "", false), false},
		{"a POST without a Content-Type that does not parse", request("POST", files, nil, "a=%zz", true), false},
		{"a GET without a Content-Type", request("GET", files, nil, "_method=DELETE", false), true},
		// A JSON body's top-level _method (Laravel).
		{"_method in a JSON body", request("POST", files, jsonType, `{"a":1,"_method":"DELETE"}`, true), false},
		{"_method in a +json body", request("POST", files, http.Header{"Content-Type": {"application/vnd.api+json"}}, `{"_method":"delete"}`, true), false},
		{"_method the route lists in a JSON body", request("POST", files, jsonType, `{"_method":"GET"}`, true), true},
		{"a JSON body without _method", request("POST", files, jsonType, `{"a":{"_method":"DELETE"}}`, true), true},
		{"a null _method in a JSON body", request("POST", files, jsonType, `{"_method":null}`, true), true},
		{"a JSON array", request("POST", files, jsonType, `[{"_method":"DELETE"}]`, true), true},
		{"an empty JSON body", request("POST", files, jsonType, ``, true), true},
		{"a duplicate _method in a JSON body", request("POST", files, jsonType, `{"_method":"GET","_method":"DELETE"}`, true), false},
		{"a _method in another case in a JSON body", request("POST", files, jsonType, `{"_METHOD":"DELETE"}`, true), false},
		{"a _method that is not a string", request("POST", files, jsonType, `{"_method":["DELETE"]}`, true), false},
		{"a JSON body that does not parse", request("POST", files, jsonType, `{"_method":`, true), false},
		{"a JSON body that cannot be read", request("POST", files, jsonType, ``, false), false},
		{"a query string that does not parse", request("POST", files+"?_method=%zz", nil, "", true), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allowed, reason := Decide([][]Route{open}, tc.req); allowed != tc.allow {
				t.Errorf("open: Decide = %v (%s), want %v", allowed, reason, tc.allow)
			}
		})
	}
	large := request("POST", "https://api.x.test/v1/messages", jsonType, "", false)
	if allowed, _ := Decide([][]Route{routes(t, "POST api.x.test/v1/messages")}, large); allowed {
		t.Fatal("a method-scoped route allowed a POST with an unreadable body")
	}
	if allowed, reason := Decide([][]Route{routes(t, "api.x.test/v1/messages")}, large); !allowed {
		t.Fatalf("a route without a method constraint refused the POST: %s", reason)
	}
	// A body that was read is never ignored: what parsing refuses still
	// names its method, and an ambiguous one refuses an open route.
	things := routes(t, "POST api.x.test/things/*")
	for _, tc := range []struct {
		name string
		req  Request
	}{
		{"a duplicate JSON _method", request("POST", "https://api.x.test/things/1", jsonType, `{"_method":"DELETE","_method":"DELETE"}`, true)},
		{"a case-variant JSON _method", request("POST", "https://api.x.test/things/1", jsonType, `{"_method":"DELETE","_Method":"x"}`, true)},
		{"a form _method beside a pair ParseQuery refuses", request("POST", "https://api.x.test/things/1", form, "_method=DELETE&a=b;c", true)},
		{"an untyped _method beside a pair ParseQuery refuses", request("POST", "https://api.x.test/things/1", nil, "a=b;c&_method=DELETE", true)},
		{"a form body that cannot be read", request("POST", "https://api.x.test/things/1", form, "", false)},
		{"an untyped body that cannot be read", request("POST", "https://api.x.test/things/1", nil, "", false)},
	} {
		if allowed, _ := Decide([][]Route{things}, tc.req); allowed {
			t.Fatalf("%s was allowed under an open POST route", tc.name)
		}
	}
	for body, want := range map[string][]string{
		"_method=DELETE&a=b;c": {"DELETE"},
		"a=1;_method=put":      {"PUT"},
		"_method=%zz":          {"%ZZ"},
	} {
		if got, _ := formMethodOverride(body); !slices.Equal(got, want) {
			t.Fatalf("formMethodOverride(%q) = %q, want %q", body, got, want)
		}
	}
	if got, ok := jsonMethodOverride([]byte(`{"_method":"GET","_METHOD":"DELETE"}`)); ok || !slices.Equal(got, []string{"GET", "DELETE"}) {
		t.Fatalf("jsonMethodOverride named %q, %v; want every value seen, and unknown", got, ok)
	}
	// A PUT is judged as a PUT, whatever its body's _method says.
	put := request("PUT", "https://api.x.test/v1/files/1", jsonType, `{"_method":"DELETE"}`, true)
	if allowed, reason := Decide([][]Route{routes(t, "PUT api.x.test/v1/files/*")}, put); !allowed {
		t.Fatalf("a PUT with a body _method was refused under PUT: %s", reason)
	}
	// Neither reads a multipart body.
	read := false
	multipart := request("POST", files, http.Header{"Content-Type": {"multipart/form-data; boundary=x"}}, "", true)
	multipart.Body = func() ([]byte, bool) { read = true; return nil, false }
	Decide([][]Route{open}, multipart)
	if read {
		t.Fatal("a multipart body was read for its _method")
	}
	// A route without methods never reads a form body.
	read = false
	req := request("POST", files, form, "_method=DELETE", true)
	req.Body = func() ([]byte, bool) { read = true; return nil, false }
	if allowed, _ := Decide([][]Route{routes(t, "api.example.com")}, req); !allowed || read {
		t.Fatalf("allowed %v, body read %v, for a route without methods", allowed, read)
	}
}

func ExampleFormat() {
	route, _ := Parse("POST api.github.com/repos/*/*/pulls")
	fmt.Println(Format(route))
	// Output: POST api.github.com/repos/*/*/pulls
}

// A name a request makes up is cut short in a reason, so a box cannot make its
// refusal, and the audit row that keeps it, as long as its body.
func TestReasonsCutLongNamesShort(t *testing.T) {
	long := strings.Repeat("a", 4096)
	got := Safe(long)
	if n := len([]rune(got)); n != reasonNameLimit+1 || !strings.HasSuffix(got, "…") {
		t.Fatalf("Safe(4096 runes) = %d runes ending %q, want %d and an ellipsis", n, got[len(got)-8:], reasonNameLimit+1)
	}
	if got := Safe("write_file"); got != "write_file" {
		t.Fatalf("Safe(short) = %q, want it unchanged", got)
	}
}
