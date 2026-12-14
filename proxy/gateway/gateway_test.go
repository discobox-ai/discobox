package gateway

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func anthropic() Route {
	return Normalize(Route{
		Name:   "anthropic",
		Match:  "https://API.anthropic.com:443/v1/",
		Target: "https://gateway.example.com/anthropic/v1",
		RequestHeaders: HeaderModifier{
			Remove: []string{"x-api-key"},
			Set: []Header{
				{Name: "cf-aig-authorization", Env: "DISCOBOX_GATEWAY_CF_TOKEN"},
				{Name: "x-team", Value: "platform"},
			},
		},
	})
}

func TestNormalizeWritesTheCanonicalForm(t *testing.T) {
	route := anthropic()
	if route.Match != "https://api.anthropic.com/v1" {
		t.Fatalf("match = %q", route.Match)
	}
	if route.RequestHeaders.Remove[0] != "X-Api-Key" || route.RequestHeaders.Set[0].Name != "Cf-Aig-Authorization" {
		t.Fatalf("headers = %+v", route.RequestHeaders)
	}
	if err := route.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMatchIsOnSegmentBoundariesAndKeepsTheRest(t *testing.T) {
	table := NewTable([]Route{anthropic()})
	cases := []struct {
		in, out string
	}{
		{"https://api.anthropic.com/v1/messages?beta=true", "https://gateway.example.com/anthropic/v1/messages?beta=true"},
		{"https://api.anthropic.com:443/v1/messages/count_tokens", "https://gateway.example.com/anthropic/v1/messages/count_tokens"},
		{"https://api.anthropic.com/v1", "https://gateway.example.com/anthropic/v1"},
		{"https://api.anthropic.com/v1beta/messages", ""},
		// The host as policy reads it, and the path as a server reads it: a
		// sandbox cannot spell its way around the gateway, nor out of the
		// target's prefix.
		{"https://api.anthropic.com./v1/messages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com//v1//messages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com/./v1/messages/", "https://gateway.example.com/anthropic/v1/messages/"},
		{"https://api.anthropic.com/x/../v1/messages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com/v1/%2e%2e/v1/messages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com/v1/../../admin", ""},
		{"https://api.anthropic.com/%761/messages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com/v%31/m%65ssages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com/v1/caf%C3%A9", "https://gateway.example.com/anthropic/v1/caf%C3%A9"},
		{"https://api.anthropic.com/v1/messages/../../../admin", ""},
		{"https://api.anthropic.com/v2/messages", ""},
		{"http://api.anthropic.com/v1/messages", ""},
		{"https://api.anthropic.com:8443/v1/messages", ""},
		{"https://other.example.com/v1/messages", ""},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		route, forwarded, ok, err := table.Match(u)
		if err != nil {
			t.Errorf("%s: %v", tc.in, err)
			continue
		}
		if tc.out == "" {
			if ok {
				t.Errorf("%s matched %s", tc.in, route.Name)
			}
			continue
		}
		if !ok {
			t.Errorf("%s matched nothing", tc.in)
			continue
		}
		if got := forwarded.String(); got != tc.out {
			t.Errorf("%s went to %s, want %s", tc.in, got, tc.out)
		}
	}
}

func TestTheLongestPrefixWins(t *testing.T) {
	table := NewTable([]Route{
		Normalize(Route{Name: "all", Match: "https://api.openai.com", Target: "https://gw.example.com/openai"}),
		Normalize(Route{Name: "chat", Match: "https://api.openai.com/v1/chat", Target: "https://chat.example.com"}),
	})
	u, _ := url.Parse("https://api.openai.com/v1/chat/completions")
	route, forwarded, ok, _ := table.Match(u)
	if !ok || route.Name != "chat" || forwarded.String() != "https://chat.example.com/completions" {
		t.Fatalf("got %v %v %v", route.Name, forwarded, ok)
	}
	u, _ = url.Parse("https://api.openai.com/v1/models")
	route, forwarded, ok, _ = table.Match(u)
	if !ok || route.Name != "all" || forwarded.String() != "https://gw.example.com/openai/v1/models" {
		t.Fatalf("got %v %v %v", route.Name, forwarded, ok)
	}
	u, _ = url.Parse("https://api.openai.com/v1/chat")
	if _, forwarded, _, _ = table.Match(u); forwarded.String() != "https://chat.example.com/" {
		t.Fatalf("an exact match onto a root target went to %v", forwarded)
	}
}

// A match or target is stored in the spelling requests are matched in.
func TestNormalizeCleansPaths(t *testing.T) {
	route := Normalize(Route{Name: "g", Match: "https://h.example.com.//%761/./x/../", Target: "https://gw.example.com/a/../b"})
	if route.Match != "https://h.example.com/v1" || route.Target != "https://gw.example.com/b" {
		t.Fatalf("normalized %s -> %s", route.Match, route.Target)
	}
	table := NewTable([]Route{route})
	u, _ := url.Parse("https://h.example.com/v1/messages")
	if _, forwarded, ok, _ := table.Match(u); !ok || forwarded.String() != "https://gw.example.com/b/messages" {
		t.Fatalf("matched %v %v", forwarded, ok)
	}
}

func TestValidateRefuses(t *testing.T) {
	base := func(mut func(*Route)) Route {
		route := anthropic()
		mut(&route)
		return Normalize(route)
	}
	cases := map[string]Route{
		"bad name":            base(func(r *Route) { r.Name = "Anthropic" }),
		"ftp match":           base(func(r *Route) { r.Match = "ftp://api.anthropic.com" }),
		"no host":             base(func(r *Route) { r.Target = "https:///v1" }),
		"query":               base(func(r *Route) { r.Target = "https://gw.example.com/?a=b" }),
		"encoded slash":       base(func(r *Route) { r.Match = "https://api.anthropic.com/v1%2Fx" }),
		"match parameters":    base(func(r *Route) { r.Match = "https://api.anthropic.com/v1;x" }),
		"target parameters":   base(func(r *Route) { r.Target = "https://gw.example.com/a/..;/b" }),
		"encoded parameters":  base(func(r *Route) { r.Target = "https://gw.example.com/a%3Bb" }),
		"user":                base(func(r *Route) { r.Target = "https://me:pw@gw.example.com" }),
		"host header":         base(func(r *Route) { r.RequestHeaders.Set = []Header{{Name: "Host", Value: "x"}} }),
		"hop-by-hop":          base(func(r *Route) { r.RequestHeaders.Remove = []string{"Connection"} }),
		"both value and env":  base(func(r *Route) { r.RequestHeaders.Add = []Header{{Name: "X", Value: "v", Env: "DISCOBOX_GATEWAY_X"}} }),
		"neither":             base(func(r *Route) { r.RequestHeaders.Add = []Header{{Name: "X"}} }),
		"unprefixed env":      base(func(r *Route) { r.RequestHeaders.Set = []Header{{Name: "X", Env: "DATABASE_URL"}} }),
		"bare prefix":         base(func(r *Route) { r.RequestHeaders.Set = []Header{{Name: "X", Env: EnvPrefix}} }),
		"value with newline":  base(func(r *Route) { r.RequestHeaders.Set = []Header{{Name: "X", Value: "a\nb"}} }),
		"header name a space": base(func(r *Route) { r.RequestHeaders.Remove = []string{"x y"} }),
	}
	for name, route := range cases {
		if err := route.Validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, route)
		}
	}
}

func TestEnvAndHeaderNames(t *testing.T) {
	route := anthropic()
	route.RequestHeaders.Add = []Header{{Name: "X-Extra", Env: "DISCOBOX_GATEWAY_CF_TOKEN"}}
	if got := route.Env(); len(got) != 1 || got[0] != "DISCOBOX_GATEWAY_CF_TOKEN" {
		t.Fatalf("env = %v", got)
	}
	if got := strings.Join(route.HeaderNames(), ","); got != "X-Api-Key,Cf-Aig-Authorization,X-Team,X-Extra" {
		t.Fatalf("names = %s", got)
	}
}

// A path a server could read as another, under a gateway's origin, is refused
// rather than matched one way and read another.
func TestMatchRefusesAnAmbiguousPath(t *testing.T) {
	table := NewTable([]Route{anthropic()})
	for _, raw := range []string{
		"https://api.anthropic.com/v1/..%2F..%2Fadmin",
		"https://api.anthropic.com/v1/a%5Cb",
		"https://api.anthropic.com/other%2fpath",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		route, _, ok, err := table.Match(u)
		if !errors.Is(err, ErrAmbiguousPath) || ok || route.Name != "anthropic" {
			t.Errorf("%s: %v %v %v", raw, route.Name, ok, err)
		}
	}
	u, _ := url.Parse("https://other.example.com/a%2Fb")
	if _, _, ok, err := table.Match(u); ok || err != nil {
		t.Fatalf("another origin: %v %v", ok, err)
	}
}

// A route the proxy cannot apply is skipped, and the others still apply.
func TestNewTableSkipsWhatItCannotApply(t *testing.T) {
	bad := anthropic()
	bad.Name = "Bad Name"
	other := Normalize(Route{Name: "openai", Match: "https://api.openai.com/v1", Target: "https://gw.example.com/openai/v1"})
	table := NewTable([]Route{bad, other})
	u, _ := url.Parse("https://api.anthropic.com/v1/messages")
	if _, _, ok, _ := table.Match(u); ok {
		t.Fatal("an invalid route applied")
	}
	u, _ = url.Parse("https://api.openai.com/v1/chat")
	if _, _, ok, _ := table.Match(u); !ok {
		t.Fatal("a valid route beside an invalid one did not apply")
	}
}

// A segment's ;parameters, sent as ";" or "%3B", are stripped by some servers
// (servlet containers) before they resolve dot segments, and kept by others.
// A path whose route depends on which, or whose forwarded path one of them
// would resolve differently, is refused, so a request can neither step out of
// a gateway's prefix with its headers nor around it.
func TestMatchRefusesAPathItsParametersReroute(t *testing.T) {
	table := NewTable([]Route{anthropic()})
	for _, raw := range []string{
		"https://api.anthropic.com/v1/..;/other",
		"https://api.anthropic.com/v1/..%3B/other",
		"https://api.anthropic.com/v1/..%3b/other",
		"https://api.anthropic.com/v1/x/..;/../../other",
		// Inside the prefix under every reading, but forwarded as
		// /anthropic/v1/..;/v1/x, which a stripping target reads as
		// /anthropic/v1/x after stepping out of and back into its prefix.
		"https://api.anthropic.com/v1/..;/v1/messages",
		"https://api.anthropic.com/v1/messages/.;/x",
		"https://api.anthropic.com/v1/messages/%2e%2e;x/x",
		// Around the gateway: /v1;/messages is /v1/messages to a stripping
		// server, and would reach the provider without the gateway.
		"https://api.anthropic.com/v1;/messages",
		"https://api.anthropic.com/v1%3Bx/messages",
		"https://api.anthropic.com/v1;/..%3B/messages",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		route, forwarded, ok, err := table.Match(u)
		if !errors.Is(err, ErrAmbiguousPath) || ok || route.Name != "anthropic" {
			t.Errorf("%s: %q %v %v %v", raw, route.Name, forwarded, ok, err)
		}
	}
}

// An empty segment is a segment to an upstream that resolves dot segments
// without merging slashes first (RFC 3986 §5.2.4), so the ".." after it
// removes it and nothing else: /v1//../messages is /v1/messages there, and
// /messages to a reading that merges slashes first. A path whose route depends
// on which is refused, so a request cannot step around a gateway.
func TestMatchRefusesAPathItsEmptySegmentsReroute(t *testing.T) {
	table := NewTable([]Route{anthropic()})
	for _, raw := range []string{
		"https://api.anthropic.com/v1//../messages",
		"https://api.anthropic.com/v1/a//../../messages",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		route, forwarded, ok, err := table.Match(u)
		if !errors.Is(err, ErrAmbiguousPath) || ok || route.Name != "anthropic" {
			t.Errorf("%s: route %q, forwarded %v, ok %v, err %v", raw, route.Name, forwarded, ok, err)
		}
	}
}

// A server may both strip ;parameters and keep empty segments while it
// resolves dot segments, so the two are read together, and a segment stripped
// to nothing is an empty one. Under a longer match, the empty segment can also
// move a request from one route to another.
func TestMatchRefusesAPathItsEmptySegmentsRerouteWithOtherReadings(t *testing.T) {
	table := NewTable([]Route{
		anthropic(),
		Normalize(Route{Name: "files", Match: "https://api.anthropic.com/v1/files", Target: "https://gateway.example.com/files"}),
	})
	for _, raw := range []string{
		// Under /v1 only to a server that does both.
		"https://api.anthropic.com/;x/v1/;x/..",
		"https://api.anthropic.com/v1//..;/messages",
		"https://api.anthropic.com/v1//%2e%2e/messages",
		"https://api.anthropic.com/v1/files//../x",
		// Under /v1 only to a server that merges slashes, then strips
		// parameters, then resolves.
		"https://api.anthropic.com/x//../;p/v1/;p/..",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		_, forwarded, ok, err := table.Match(u)
		if !errors.Is(err, ErrAmbiguousPath) || ok {
			t.Errorf("%s: forwarded %v, ok %v, err %v", raw, forwarded, ok, err)
		}
	}
}

// Empty segments that change no reading's route are merged and forwarded, and
// a request under no route in any reading is left alone.
func TestMatchMergesEmptySegmentsThatRerouteNothing(t *testing.T) {
	table := NewTable([]Route{anthropic()})
	cases := []struct{ in, out string }{
		{"https://api.anthropic.com//v1//messages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com/v1/x//../y", "https://gateway.example.com/anthropic/v1/y"},
		{"https://api.anthropic.com//../v1/messages", "https://gateway.example.com/anthropic/v1/messages"},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		_, forwarded, ok, err := table.Match(u)
		if err != nil || !ok || forwarded.String() != tc.out {
			t.Errorf("%s: %v %v %v, want %s", tc.in, forwarded, ok, err, tc.out)
		}
	}
	u, _ := url.Parse("https://api.anthropic.com/other//../messages")
	if _, _, ok, err := table.Match(u); ok || err != nil {
		t.Errorf("no route: ok %v, err %v", ok, err)
	}
}

// Parameters that change no reading's route, nor what the forwarded path
// resolves to, are kept and forwarded.
func TestMatchKeepsParametersThatRerouteNothing(t *testing.T) {
	table := NewTable([]Route{anthropic()})
	cases := []struct{ in, out string }{
		{"https://api.anthropic.com/v1/messages;v=2", "https://gateway.example.com/anthropic/v1/messages;v=2"},
		{"https://api.anthropic.com/v1/a;x/../messages", "https://gateway.example.com/anthropic/v1/messages"},
		{"https://api.anthropic.com/v1/messages%3Bv=2", "https://gateway.example.com/anthropic/v1/messages%3Bv=2"},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		_, forwarded, ok, err := table.Match(u)
		if err != nil || !ok || forwarded.String() != tc.out {
			t.Errorf("%s: %v %v %v, want %s", tc.in, forwarded, ok, err, tc.out)
		}
	}
	// No route under any reading: sent as is.
	for _, raw := range []string{
		"https://api.anthropic.com/v1;x/../other",
		"https://api.anthropic.com/v2;x/../other",
	} {
		u, _ := url.Parse(raw)
		if _, _, ok, err := table.Match(u); ok || err != nil {
			t.Errorf("%s, outside every route: %v %v", raw, ok, err)
		}
	}
}

// A gateway on an IP address matches every spelling of that address: an
// IPv4 address in IPv6's mapped form is the IPv4 address, which the proxy's
// dialer connects to, so a sandbox cannot reach the origin around the
// gateway by writing it so (#1621); so is a global IPv6 address with a zone,
// which the kernel ignores on any address that is not link-scoped.
func TestMatchReadsAnIPLiteralAsItsAddress(t *testing.T) {
	table := NewTable([]Route{
		Normalize(Route{Name: "v4", Match: "http://192.0.2.1/v1", Target: "https://gateway.example.com/v4"}),
		Normalize(Route{Name: "v6", Match: "https://[2001:DB8:0::1]/v1", Target: "https://gateway.example.com/v6"}),
	})
	for in, want := range map[string]string{
		"http://192.0.2.1/v1/x":                    "v4",
		"http://192.0.2.1:80/v1/x":                 "v4",
		"http://[::ffff:192.0.2.1]/v1/x":           "v4",
		"http://[::ffff:c000:201]:80/v1/x":         "v4",
		"http://[0:0:0:0:0:ffff:192.0.2.1]/v1/x":   "v4",
		"https://[2001:db8::1]/v1/x":               "v6",
		"https://[2001:0db8:0:0:0:0:0:1]:443/v1/x": "v6",
		"https://[2001:db8::1%25eth0]/v1/x":        "v6",
		"http://[::ffff:192.0.2.1]:8080/v1/x":      "",
		"http://[::192.0.2.1]/v1/x":                "",
		// So are the numeric spellings an upstream proxy's getaddrinfo reads
		// as the address, and its well-known NAT64 form (#2021).
		"http://3221225985/v1/x":            "v4",
		"http://0xc0000201:80/v1/x":         "v4",
		"http://192.513/v1/x":               "v4",
		"http://0300.0.02.01/v1/x":          "v4",
		"http://0xc0.0.2.1/v1/x":            "v4",
		"http://[64:ff9b::c000:201]/v1/x":   "v4",
		"http://[64:ff9b::192.0.2.1]/v1/x":  "v4",
		"http://[64:ff9b:1::c000:201]/v1/x": "",
		// So are the spellings Go's transport maps to the address before it
		// dials: fullwidth digits, and U+3002 for a dot (#2491).
		"http://１９２.0.2.1/v1/x":    "v4",
		"http://192。0。2。1/v1/x":    "v4",
		"http://192.0.2.１:80/v1/x": "v4",
	} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		route, _, ok, err := table.Match(u)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got := map[bool]string{true: route.Name, false: ""}[ok]; got != want {
			t.Errorf("%s matched %q, want %q", in, got, want)
		}
	}
}

// A target is sent where it was configured to go, as written: a NAT64
// address is reachable only so, on the IPv6-only network it exists for, and
// is not rewritten to the IPv4 address policy reads it as (#2021).
func TestTargetIsSentAsWritten(t *testing.T) {
	route := Normalize(Route{Name: "nat64", Match: "https://api.example.com", Target: "https://[64:FF9B::A00:1]:8443/v1"})
	if route.Target != "https://[64:ff9b::a00:1]:8443/v1" {
		t.Fatalf("Normalize target = %q, want https://[64:ff9b::a00:1]:8443/v1", route.Target)
	}
	u, err := url.Parse("https://api.example.com/x")
	if err != nil {
		t.Fatal(err)
	}
	_, out, ok, err := NewTable([]Route{route}).Match(u)
	if err != nil || !ok {
		t.Fatalf("Match = %v, %v", ok, err)
	}
	if out.Host != "[64:ff9b::a00:1]:8443" {
		t.Fatalf("forwarded to %q, want [64:ff9b::a00:1]:8443", out.Host)
	}
}

// A port is a number: every spelling of it dials the same port, so every one
// is the same origin.
func TestMatchReadsAPortAsItsNumber(t *testing.T) {
	table := NewTable([]Route{
		anthropic(),
		Normalize(Route{Name: "other-port", Match: "https://api.openai.com:08443/v1", Target: "https://gw.example.com/openai"}),
		Normalize(Route{Name: "padded-default", Match: "https://api.example.com:0443/v1", Target: "https://gw.example.com/example"}),
	})
	for _, raw := range []string{
		"https://api.anthropic.com:0443/v1/messages",
		"https://api.anthropic.com:00443/v1/messages",
		"https://api.openai.com:8443/v1/chat",
		"https://api.openai.com:008443/v1/chat",
		"https://api.example.com/v1/x",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, ok, err := table.Match(u); !ok || err != nil {
			t.Errorf("%s matched no gateway (err %v)", raw, err)
		}
	}
}
