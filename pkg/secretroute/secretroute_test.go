package secretroute

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      Route
		want    Route
		wantErr string
	}{
		{
			name: "lower-cases, sorts and dedupes",
			in: Route{
				Hosts:   []string{"GitHub.com:443", "*.GitHub.com", "github.com"},
				Methods: []string{"post", " GET", "POST"},
				Paths:   []string{"/b/", "/a/**", "/b"},
			},
			want: Route{Hosts: []string{"*.github.com", "github.com"}, Methods: []string{"GET", "POST"}, Paths: []string{"/a/**", "/b", "/b/"}},
		},
		{name: "any host", in: Route{Hosts: []string{"*"}}, want: Route{Hosts: []string{"*"}}},
		{
			name: "a fully qualified host is the host",
			in:   Route{Hosts: []string{"GitHub.com.", "*.github.com.", "github.com"}},
			want: Route{Hosts: []string{"*.github.com", "github.com"}},
		},
		{name: "a dotted wildcard is no wildcard", in: Route{Hosts: []string{"*.:443"}}, wantErr: "must name a host"},
		{name: "two trailing dots", in: Route{Hosts: []string{"github.com.."}}, wantErr: "empty label"},
		{name: "root path stays", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/"}}, want: Route{Hosts: []string{"x.test"}, Paths: []string{"/"}}},
		{
			name: "graphql operations lower-cased, fields sorted",
			in:   Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{Operations: []string{"Mutation", "query", "query"}, Fields: []string{"viewer", "create*"}}},
			want: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{Operations: []string{"mutation", "query"}, Fields: []string{"create*", "viewer"}}},
		},
		{
			name: "a * field or tool is every one",
			in:   Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{Fields: []string{"viewer", "*"}}},
			want: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{}},
		},
		{
			name: "mcp tools",
			in:   Route{Hosts: []string{"x.test"}, MCP: &MCP{Tools: []string{"get_*", "search_code", "a.b/c-d"}}},
			want: Route{Hosts: []string{"x.test"}, MCP: &MCP{Tools: []string{"a.b/c-d", "get_*", "search_code"}}},
		},
		{name: "no hosts", in: Route{}, wantErr: "must name a host"},
		{name: "empty host", in: Route{Hosts: []string{" "}}, wantErr: "must name a host"},
		{name: "wildcard inside", in: Route{Hosts: []string{"api.*.com"}}, wantErr: "may hold *"},
		{name: "wildcard twice", in: Route{Hosts: []string{"*.*.com"}}, wantErr: "may hold *"},
		{name: "wildcard suffix", in: Route{Hosts: []string{"github.*"}}, wantErr: "may hold *"},
		{name: "bare *.", in: Route{Hosts: []string{"*."}}, wantErr: "must name a host"},
		{name: "host with path", in: Route{Hosts: []string{"github.com/x"}}, wantErr: "not a host name"},
		{name: "host with comma", in: Route{Hosts: []string{"a.com,b.com"}}, wantErr: "not a host name"},
		{name: "empty label", in: Route{Hosts: []string{"a..com"}}, wantErr: "empty label"},
		{name: "method", in: Route{Hosts: []string{"x.test"}, Methods: []string{"GE T"}}, wantErr: "not an HTTP method"},
		{name: "relative path", in: Route{Hosts: []string{"x.test"}, Paths: []string{"mcp"}}, wantErr: "must start with /"},
		{name: "query in path", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/mcp?x=1"}}, wantErr: "plain path"},
		{name: "= in path", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a=b"}}, wantErr: "plain path"},
		{name: "path separator in path", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a,/b"}}, wantErr: "plain path"},
		{name: "empty segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a//b"}}, wantErr: "empty segment"},
		{name: "dot segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a/../b"}}, wantErr: `".." segment`},
		{name: "** not last", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a/**/b"}}, wantErr: "** before"},
		{name: "** before a trailing /", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a/**/"}}, wantErr: "** before"},
		// An encoded "/" is kept by one reading, so its reason says so and
		// points at **; any other escape every reading decodes.
		{name: "encoded slash in a segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a%2Fb"}}, wantErr: "read both with it kept and decoded"},
		{name: "lower-case encoded slash", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/projects/g%2fp/**"}}, wantErr: "encoded /"},
		{name: "escape in a segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a%41"}}, wantErr: "every reading of a request decodes it"},
		{name: "escape in a segment, IIS form", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a%u0062"}}, wantErr: "every reading of a request decodes it"},
		{name: "non-ASCII segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/docs/café"}}, wantErr: "outside ASCII"},
		{name: "backslash segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{`/a\b`}}, wantErr: "no request matches"},
		{name: "dots and + segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a/.+/b"}}, wantErr: "dots"},
		{name: "cookieless token segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a/(S(x))/b"}}, wantErr: "ASP.NET"},
		{name: "* inside a segment", in: Route{Hosts: []string{"x.test"}, Paths: []string{"/a/b*"}}, wantErr: "inside a segment"},
		{name: "graphql operation", in: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{Operations: []string{"fragment"}}}, wantErr: "query, mutation or subscription"},
		{name: "graphql field", in: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{Fields: []string{"a*b"}}}, wantErr: "GraphQL field"},
		{name: "mcp tool", in: Route{Hosts: []string{"x.test"}, MCP: &MCP{Tools: []string{"a b"}}}, wantErr: "MCP tool"},
		{name: "both protocols", in: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{}, MCP: &MCP{}}, wantErr: "not both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Normalize(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Normalize(%+v) error = %v, want one containing %q", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize(%+v): %v", tc.in, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Normalize(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseAndFormat(t *testing.T) {
	for _, tc := range []struct {
		text      string
		want      Route
		canonical string // Format(want), when it differs from text
	}{
		{text: "*", want: Route{Hosts: []string{"*"}}},
		{text: "api.github.com", want: Route{Hosts: []string{"api.github.com"}}},
		{text: "x.test/a,/", want: Route{Hosts: []string{"x.test"}, Paths: []string{"/", "/a"}}, canonical: "x.test/,/a"},
		{text: "*/v1", want: Route{Hosts: []string{"*"}, Paths: []string{"/v1"}}},
		{text: "GitHub.com,*.github.com", want: Route{Hosts: []string{"*.github.com", "github.com"}}, canonical: "*.github.com,github.com"},
		{
			text: "github.com/discobox-ai/discobox.git/**,/discobox-ai/discobox/**",
			want: Route{Hosts: []string{"github.com"}, Paths: []string{"/discobox-ai/discobox.git/**", "/discobox-ai/discobox/**"}},
		},
		{text: "GET api.github.com/repos/discobox-ai/discobox/**", want: Route{Hosts: []string{"api.github.com"}, Methods: []string{"GET"}, Paths: []string{"/repos/discobox-ai/discobox/**"}}},
		{text: "HEAD,GET api.github.com", want: Route{Hosts: []string{"api.github.com"}, Methods: []string{"GET", "HEAD"}}, canonical: "GET,HEAD api.github.com"},
		{text: "api.github.com/graphql graphql=query", want: Route{Hosts: []string{"api.github.com"}, Paths: []string{"/graphql"}, GraphQL: &GraphQL{Operations: []string{"query"}}}},
		{
			text:      "api.github.com/graphql graphql=mutation:createPullRequest,addComment",
			want:      Route{Hosts: []string{"api.github.com"}, Paths: []string{"/graphql"}, GraphQL: &GraphQL{Operations: []string{"mutation"}, Fields: []string{"addComment", "createPullRequest"}}},
			canonical: "api.github.com/graphql graphql=mutation:addComment,createPullRequest",
		},
		{text: "x.test graphql=*", want: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{}}},
		{text: "x.test graphql=*:viewer", want: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{Fields: []string{"viewer"}}}},
		{text: "x.test graphql=query,mutation,*", want: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{}}, canonical: "x.test graphql=*"},
		{text: "api.githubcopilot.com/mcp mcp=get_*,search_code", want: Route{Hosts: []string{"api.githubcopilot.com"}, Paths: []string{"/mcp"}, MCP: &MCP{Tools: []string{"get_*", "search_code"}}}},
		{text: "x.test mcp=*", want: Route{Hosts: []string{"x.test"}, MCP: &MCP{}}},
		// A tool named "blocked" reads as written, and a blocked route
		// calling it carries the suffix after it.
		{text: "x.test mcp=blocked", want: Route{Hosts: []string{"x.test"}, MCP: &MCP{Tools: []string{"blocked"}}}},
		{text: "x.test graphql=query:blocked", want: Route{Hosts: []string{"x.test"}, GraphQL: &GraphQL{Operations: []string{"query"}, Fields: []string{"blocked"}}}},
	} {
		got, err := Parse(tc.text)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.text, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("Parse(%q) = %+v, want %+v", tc.text, got, tc.want)
		}
		canonical := tc.canonical
		if canonical == "" {
			canonical = tc.text
		}
		if formatted := Format(got); formatted != canonical {
			t.Fatalf("Format(Parse(%q)) = %q, want %q", tc.text, formatted, canonical)
		}
		if again, err := Parse(Format(got)); err != nil || !reflect.DeepEqual(again, got) {
			t.Fatalf("Format did not round-trip %q: %+v, %v", tc.text, again, err)
		}
	}
}

func TestParseRefuses(t *testing.T) {
	for _, tc := range []struct {
		text, wantErr string
	}{
		{"", "must name a host"},
		{"=blocked", "a route no longer carries a use"},
		{"api.github.com=blocked", "blocked routes have been removed"},
		{"api.github.com/mcp mcp=read*=blocked", "blocked routes have been removed"},
		// What a route once carried after its "=" is refused, not read as
		// blocked or dropped: either would change what the person meant.
		{"github.com=read-only queries", "no longer carries a use"},
		{"github.com=read-only", "no longer carries a use"},
		{"*.github.com/a*", "inside a segment"},
		{"api.*.com", "may hold *"},
		{"get api.github.com", "methods are upper case: GET"},
		{"x.test foo=bar", "not part of a route"},
		{"x.test graphql", "graphql=OPS"},
		{"x.test graphql=", "graphql=OPS"},
		{"x.test graphql=query:", "graphql=OPS:FIELDS"},
		{"x.test graphql=read", "query, mutation or subscription"},
		{"x.test graphql=query graphql=mutation", "one graphql="},
		{"x.test mcp", "mcp=TOOLS"},
		{"x.test mcp=a,,b", "mcp=TOOLS"},
		{"x.test mcp=a mcp=b", "one mcp="},
		{"x.test mcp=a graphql=query", "not both"},
		{"x.test/a,//b", "empty segment"},
		{"GET,,POST x.test", "not an HTTP method"},
		{"evil\x1b]0;x\x07.com", "not a host name"},
		{"github.com/a\x1b[2Jb", "plain path"},
		{"github.com/\u009b31m", "plain path"},
	} {
		_, err := Parse(tc.text)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("Parse(%q) error = %v, want one containing %q", tc.text, err, tc.wantErr)
		}
	}
}

// A lone word is the hosts, unless it is an HTTP method, which a person
// typed where a host belongs.
func TestALoneWordIsHosts(t *testing.T) {
	for _, host := range []string{"localhost", "intranet", "GITBOX"} {
		if got, err := Parse(host); err != nil || len(got.Hosts) != 1 || got.Hosts[0] != strings.ToLower(host) {
			t.Fatalf("Parse(%q) = %+v, %v", host, got, err)
		}
	}
	for text, want := range map[string]string{
		"GET":     "GET is a method; a route needs a host: `GET api.example.com/...`",
		"delete":  "DELETE is a method; a route needs a host: `DELETE api.example.com/...`",
		"Options": "OPTIONS is a method",

		"GET,POST": "GET,POST are methods; a route needs a host: `GET,POST api.example.com/...`",
		"get,Head": "GET,HEAD are methods",
	} {
		if _, err := Parse(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Parse(%q) error = %v, want one containing %q", text, err, want)
		}
	}
}

// Methods are upper case; a list of method names in any other case is told
// so rather than read as hosts.
func TestMethodsAreUpperCase(t *testing.T) {
	for text, want := range map[string]string{
		"POST,get api.github.com": "methods are upper case: POST,GET",
		"get api.github.com":      "methods are upper case: GET",
		"Put,Patch x.test/a":      "methods are upper case: PUT,PATCH",
	} {
		if _, err := Parse(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Parse(%q) error = %v, want one containing %q", text, err, want)
		}
	}
}

// A Parse error names the text it refused once.
func TestParseErrorsNameTheTextOnce(t *testing.T) {
	for _, text := range []string{"api.*.com=blocked", "x.test foo=bar", "x.test mcp=a graphql=query", "get api.github.com", "GET"} {
		_, err := Parse(text)
		if err == nil {
			t.Fatalf("Parse(%q) accepted it", text)
		}
		prefix := fmt.Sprintf("route %q: ", text)
		if !strings.HasPrefix(err.Error(), prefix) || strings.Count(err.Error(), fmt.Sprintf("%q", text)) != 1 {
			t.Fatalf("Parse(%q) error = %q, want it to start %q and name the text once", text, err, prefix)
		}
	}
}

func TestFromLegacy(t *testing.T) {
	for _, tc := range []struct {
		host, path string
		blocked    bool
		want       Route
		wantErr    bool
	}{
		{host: "GitHub.com", want: Route{Hosts: []string{"*.github.com", "github.com"}}},
		{host: "*", want: Route{Hosts: []string{"*"}}},
		{host: "*", path: "/v1", want: Route{Hosts: []string{"*"}, Paths: []string{"/v1/**"}}},
		{host: "x.test", path: "/", want: Route{Hosts: []string{"*.x.test", "x.test"}}},
		{host: "x.test", path: "/a/*", wantErr: true},
		{host: "*.x.test", wantErr: true},
		{host: "", wantErr: true},
	} {
		got, err := FromLegacy(tc.host, tc.path)
		if (err != nil) != tc.wantErr {
			t.Fatalf("FromLegacy(%q, %q) error = %v, want error %v", tc.host, tc.path, err, tc.wantErr)
		}
		if err == nil && !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("FromLegacy(%q, %q) = %+v, want %+v", tc.host, tc.path, got, tc.want)
		}
	}
}

// A URL typed where a route belongs is told that a route takes a host, not
// read as hosts "https:" and a path with an empty segment.
func TestParseRefusesAURL(t *testing.T) {
	_, err := Parse("https://example.com/x")
	if err == nil || strings.Contains(err.Error(), "empty segment") || !strings.Contains(err.Error(), "not a URL") {
		t.Fatalf("Parse(URL) error = %v, want one saying a route takes a host, not a URL", err)
	}
}

// The refusal shows the route the URL meant: no scheme, no query or
// fragment, the methods kept. A host written as a URL through the API is
// told the same, and shown its host.
func TestURLRefusalShowsTheRoute(t *testing.T) {
	for text, want := range map[string]string{
		"https://example.com/x":                                           "example.com/x",
		"http://Example.com/a/b?q=1#frag":                                 "example.com/a/b",
		"GET,POST https://api.example.com":                                "GET,POST api.example.com",
		"https://alice@example.com/x":                                     "example.com/x",
		"POST https://api.github.com/graphql graphql=mutation:addComment": "POST api.github.com/graphql graphql=mutation:addComment",
	} {
		_, err := Parse(text)
		if err == nil || !strings.Contains(err.Error(), "not a URL") || !strings.HasSuffix(err.Error(), fmt.Sprintf("%q", want)) {
			t.Fatalf("Parse(%q) error = %v, want a not-a-URL refusal ending %q", text, err, want)
		}
		// What it suggests is a route, and no wider than what was typed.
		if _, err := Parse(want); err != nil {
			t.Fatalf("suggested %q does not parse: %v", want, err)
		}
	}
	// A "://" inside a path is no scheme: the route is read, and refused, as
	// the path it is.
	if _, err := Parse("example.com/go/http://x"); err == nil || strings.Contains(err.Error(), "URL") {
		t.Fatalf("Parse(path holding ://) error = %v, want the path's own refusal", err)
	}
	_, err := Normalize(Route{Hosts: []string{"https://example.com/x?y"}})
	if err == nil || !strings.Contains(err.Error(), "is a URL") || !strings.HasSuffix(err.Error(), `"example.com"`) {
		t.Fatalf("Normalize(host URL) error = %v, want a URL refusal naming \"example.com\"", err)
	}
}

// Any method token stays a route method (ADR 26-12-02-140 §1): a method
// outside the registry is stored and matched as written, and only reported,
// in the route's order.
func TestUnregisteredMethods(t *testing.T) {
	for text, want := range map[string][]string{
		"GETX example.com":                              {"GETX"},
		"GET,POSTT example.com/a":                       {"POSTT"},
		"PURGE,BAN,GET cdn.example.com":                 {"BAN", "PURGE"},
		"PROPFIND,REPORT,MKCOL,QUERY dav.test":          nil,
		"example.com":                                   nil,
		"GET,POST,PUT,PATCH,DELETE,HEAD,OPTIONS x.test": nil,
	} {
		route, err := Parse(text)
		if err != nil {
			t.Fatalf("Parse(%q) error = %v, want any method token accepted", text, err)
		}
		if got := UnregisteredMethods(route); !reflect.DeepEqual(got, want) {
			t.Fatalf("UnregisteredMethods(%q) = %v, want %v", text, got, want)
		}
	}
	if got, err := Normalize(Route{Hosts: []string{"example.com"}, Methods: []string{"GETX"}}); err != nil || !reflect.DeepEqual(got.Methods, []string{"GETX"}) {
		t.Fatalf("Normalize(methods GETX) = %+v, %v, want it kept", got, err)
	}
	if got := UnregisteredMethods(Route{Hosts: []string{"x.test"}, Methods: []string{"POSTT", "GETX", "POSTT"}}); !reflect.DeepEqual(got, []string{"POSTT", "GETX"}) {
		t.Fatalf("UnregisteredMethods(unsorted) = %v, want the route's order, each once", got)
	}
}

// The warning names each unregistered method and says the route still
// stands; a route without one has none.
func TestMethodWarning(t *testing.T) {
	route, _ := Parse("GETX example.com")
	if got, want := MethodWarning(route), "GETX is not a registered HTTP method; the route matches only requests that use it"; got != want {
		t.Fatalf("MethodWarning(GETX) = %q, want %q", got, want)
	}
	route, _ = Parse("BAN,PURGE example.com")
	if got, want := MethodWarning(route), "BAN and PURGE are not registered HTTP methods; the route matches only requests that use them"; got != want {
		t.Fatalf("MethodWarning(BAN,PURGE) = %q, want %q", got, want)
	}
	route, _ = Parse("GET example.com")
	if got := MethodWarning(route); got != "" {
		t.Fatalf("MethodWarning(GET) = %q, want none", got)
	}
}

// The registry list is upper case, sorted, unique, and holds the seven
// common methods, so knownMethods is a subset of it.
func TestRegisteredMethods(t *testing.T) {
	for i, method := range registeredMethods {
		if method != strings.ToUpper(method) || (i > 0 && registeredMethods[i-1] >= method) {
			t.Fatalf("registeredMethods[%d] = %q: want upper case, sorted and unique", i, method)
		}
		if _, err := normalizeMethod(method); err != nil {
			t.Fatalf("registered method %q does not normalize: %v", method, err)
		}
	}
	for _, method := range knownMethods {
		if !registeredMethod(method) {
			t.Fatalf("known method %q is not in registeredMethods", method)
		}
	}
}
