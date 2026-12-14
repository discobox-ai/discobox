package hostscope_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/discobox-ai/discobox/pkg/hostscope"
)

func TestCoversIsOneWay(t *testing.T) {
	for _, tc := range []struct {
		scope, host string
		want        bool
		why         string
	}{
		{"github.com", "github.com", true, "a scope covers itself"},
		{"github.com", "api.github.com", true, "a scope covers what is beneath it"},
		{"github.com", "uploads.github.com", true, "however deep the label"},
		{"github.com", "a.b.github.com", true, "at any depth"},
		{"api.github.com", "github.com", false, "a child is not authority over its parent"},
		{"api.github.com", "uploads.github.com", false, "siblings are different hosts"},
		{"github.com", "notgithub.com", false, "a suffix is not a subdomain"},
		{"github.com", "evilgithub.com", false, "nor is a longer label ending the same way"},
		{"", "api.github.com", true, "the wildcard covers everything"},
		{"github.com", "", false, "a destination nothing named is not covered"},
		{"API.GitHub.com", "api.github.com:443", true, "case and port are not what decides it"},
		{"github.com", "api.github.com.", true, "nor is a fully qualified name's trailing dot"},
		{"github.com.", "github.com", true, "on either side"},
		{".", "evil.com", false, "a lone dot is no scope at all, not the wildcard"},
		{"[::1]:443", "[::1]", true, "an IPv6 literal is one address with or without its brackets"},
	} {
		if got := hostscope.Covers(tc.scope, tc.host); got != tc.want {
			t.Errorf("Covers(%q, %q) = %v, want %v: %s", tc.scope, tc.host, got, tc.want, tc.why)
		}
	}
}

func TestSpecificityPrefersTheNarrowerScope(t *testing.T) {
	exact := hostscope.Specificity("api.github.com", "api.github.com")
	parent := hostscope.Specificity("github.com", "api.github.com")
	wildcard := hostscope.Specificity("", "api.github.com")
	if exact >= parent || parent >= wildcard {
		t.Fatalf("ranks = %d, %d, %d; want the host itself, then a parent, then the wildcard", exact, parent, wildcard)
	}
}

func TestTooBroadCatchesASingleLabel(t *testing.T) {
	for _, scope := range []string{"com", "internal", "localhost"} {
		if !hostscope.TooBroad(scope) {
			t.Errorf("%q is not reported as too broad", scope)
		}
	}
	for _, scope := range []string{"", "github.com", "api.github.com"} {
		if hostscope.TooBroad(scope) {
			t.Errorf("%q is reported as too broad", scope)
		}
	}
}

func TestCommonParentNamesTheBindingThatWouldWork(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"api.github.com", "github.com", "github.com"},
		{"github.com", "api.github.com", "github.com"},
		{"api.github.com", "uploads.github.com", "github.com"},
		{"a.b.github.com", "c.github.com", "github.com"},
		{"api.github.com", "api.openai.com", ""},
		{"github.com", "example.com", ""},
		{"", "github.com", ""},
	} {
		if got := hostscope.CommonParent(tc.a, tc.b); got != tc.want {
			t.Errorf("CommonParent(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestList(t *testing.T) {
	got := hostscope.List(" API.GitHub.com:443", "", "api.githubcopilot.com", "api.github.com")
	want := []string{"api.github.com", "api.githubcopilot.com"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("List = %q, want %q: normalized, deduplicated, in the order given", got, want)
	}
	if got := hostscope.List("", " "); got != nil {
		t.Fatalf("List of nothing = %q, want nil", got)
	}
}

func TestCoversAny(t *testing.T) {
	scopes := []string{"api.github.com", "githubcopilot.com"}
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"api.github.com", true},
		{"api.githubcopilot.com", true},
		{"github.com", false},
		{"evil.example.com", false},
	} {
		if got := hostscope.CoversAny(scopes, tc.host); got != tc.want {
			t.Errorf("CoversAny(%q, %q) = %v, want %v", scopes, tc.host, got, tc.want)
		}
	}
	if !hostscope.CoversAny(nil, "anything.example.com") {
		t.Error("no scopes is the wildcard")
	}
	if scope, ok := hostscope.Covering(scopes, "api.individual.githubcopilot.com"); !ok || scope != "githubcopilot.com" {
		t.Errorf("Covering = %q, %v; want githubcopilot.com, true", scope, ok)
	}
	if _, ok := hostscope.Covering(scopes, "github.com"); ok {
		t.Error("Covering found a scope for a host none covers")
	}
}

func TestSpecificityAnyIsTheClosest(t *testing.T) {
	if got := hostscope.SpecificityAny([]string{"github.com", "api.github.com"}, "api.github.com"); got != 0 {
		t.Errorf("SpecificityAny = %d, want 0 from the exact host", got)
	}
	if got := hostscope.SpecificityAny(nil, "api.github.com"); got != 2 {
		t.Errorf("SpecificityAny(nil) = %d, want 2, the wildcard", got)
	}
}

func TestCoversEvery(t *testing.T) {
	scopes := []string{"github.com", "githubcopilot.com"}
	if !hostscope.CoversEvery(scopes, []string{"api.github.com", "api.githubcopilot.com"}) {
		t.Error("every host is beneath one of the scopes")
	}
	if hostscope.CoversEvery(scopes, []string{"api.github.com", "evil.example.com"}) {
		t.Error("one host outside the scopes is not covered")
	}
	if hostscope.CoversEvery(scopes, nil) {
		t.Error("the wildcard is covered only by the wildcard")
	}
	if !hostscope.CoversEvery(nil, nil) || !hostscope.CoversEvery(nil, []string{"anything.example.com"}) {
		t.Error("the wildcard covers everything")
	}
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"API.GitHub.com":      "api.github.com",
		" api.github.com:443": "api.github.com",
		"localhost.":          "localhost",
		"localhost.:8080":     "localhost",
		"Example.COM.":        "example.com",
		"a-.":                 "a-",
		"[::1]:443":           "::1",
		"[::1]":               "::1",
		"[FE80::1]":           "fe80::1",
		"[not-an-ip]":         "[not-an-ip]",
		// Every spelling of one IP address is that address.
		"::ffff:192.0.2.1":           "192.0.2.1",
		"[::ffff:192.0.2.1]":         "192.0.2.1",
		"[::ffff:c000:201]:443":      "192.0.2.1",
		"[0:0:0:0:0:ffff:192.0.2.1]": "192.0.2.1",
		"[::FFFF:C000:0201]":         "192.0.2.1",
		"192.0.2.1.":                 "192.0.2.1",
		"[2001:DB8:0:0:0:0:0:1]":     "2001:db8::1",
		// A zone names the link of a link-scoped address, so it stays there:
		// fe80::1 on another link is another machine. Anywhere else the
		// kernel ignores it, so it goes.
		"[2001:db8::1%eth0]:443":  "2001:db8::1",
		"[ff02::1%eth0]":          "ff02::1%eth0",
		"[ff01::1%eth0]":          "ff01::1%eth0",
		"[ff05::1%eth0]":          "ff05::1",
		"[fe80::1%eth0]:443":      "fe80::1%eth0",
		"[FE80:0::1%eth0]":        "fe80::1%eth0",
		"fe80::1%eth0":            "fe80::1%eth0",
		"[::ffff:192.0.2.1%eth0]": "192.0.2.1",
		"::192.0.2.1":             "::c000:201",
		"0192.0.2.1":              "0192.0.2.1",
		// So is an IPv4 address in any spelling inet_aton, and so
		// getaddrinfo, reads: one number, short forms, octal and hex parts.
		"3221225985":         "192.0.2.1",
		"3221225985.":        "192.0.2.1",
		"3221225985:443":     "192.0.2.1",
		"0xC0000201":         "192.0.2.1",
		"030000001001":       "192.0.2.1",
		"192.513":            "192.0.2.1",
		"192.0.513":          "192.0.2.1",
		"0300.0.02.01":       "192.0.2.1",
		"0xc0.0.2.1":         "192.0.2.1",
		"0x00c0.00.0x2.0001": "192.0.2.1",
		"192.0.2.01":         "192.0.2.1",
		"0":                  "0.0.0.0",
		"00":                 "0.0.0.0",
		"0x0":                "0.0.0.0",
		"4294967295":         "255.255.255.255",
		"127.1":              "127.0.0.1",
		"0x7f000001":         "127.0.0.1",
		"1.2.3.0xff":         "1.2.3.255",
		"1.0xffffff":         "1.255.255.255",
		"1.2.0xffff":         "1.2.255.255",
		// What inet_aton refuses is not an address, and stays as written.
		"4294967296":        "4294967296",
		"0x100000000":       "0x100000000",
		"1.16777216":        "1.16777216",
		"1.2.65536":         "1.2.65536",
		"1.2.3.256":         "1.2.3.256",
		"256.1":             "256.1",
		"1.2.3.4.5":         "1.2.3.4.5",
		"1..2":              "1..2",
		"08":                "08",
		"0x":                "0x",
		"0x.1":              "0x.1",
		"0xg":               "0xg",
		"+1":                "+1",
		"1_000":             "1_000",
		"1e3":               "1e3",
		"1.2.3.4a":          "1.2.3.4a",
		"192.0.2.1.example": "192.0.2.1.example",
		// An address in NAT64's well-known prefix is the IPv4 address it
		// embeds; one in any other prefix stays IPv6.
		"[64:ff9b::c000:201]":     "192.0.2.1",
		"64:ff9b::192.0.2.1":      "192.0.2.1",
		"[64:FF9B:0::C000:201%x]": "192.0.2.1",
		"[64:ff9b:1::c000:201]":   "64:ff9b:1::c000:201",
		"[2001:db8::c000:201]":    "2001:db8::c000:201",
		// A host that is not ASCII is read as Go's transport maps it before
		// it dials (UTS 46): a fullwidth digit or letter is its ASCII one,
		// U+3002 is a dot, and an internationalized name is its punycode.
		// The mapping reads the host as written, before it is lowercased.
		// What it refuses stays as written, but a leading `*.` is kept and
		// the name after it mapped (#2491).
		"１２７.0.0.1": "127.0.0.1",
		"127。0。0。1": "127.0.0.1",
		"127.0.0.１": "127.0.0.1",
		"１６９.２５４.１６９.２５４:80": "169.254.169.254",
		"１２７.0.0.1.":         "127.0.0.1",
		"１２７.1":              "127.0.0.1",
		"[::ｆｆｆｆ:192.0.2.1]": "[::ｆｆｆｆ:192.0.2.1]",
		"ＡＰＩ.h":              "api.h",
		"api。h。":             "api.h",
		"Bücher.de":          "xn--bcher-kva.de",
		"İ.h":                "xn--i-9bb.h",
		"*.ｈ":                "*.h",
		"*.ＡＰＩ.h":            "*.api.h",
		"_svc.ｈ":             "_svc.ｈ",
		"ｈ：80":               "ｈ：80",
		"a\u200db.h":         "a\u200db.h",
		// Only a dot that ends a name goes; nothing else is rewritten.
		".":    ".",
		"..":   "..",
		"a..":  "a..",
		"*.":   "*.",
		"a .":  "a .",
		"":     "",
		"*":    "*",
		"*.a.": "*.a",
	} {
		got := hostscope.Normalize(in)
		if got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
		if again := hostscope.Normalize(got); again != got {
			t.Errorf("Normalize(Normalize(%q)) = %q, want it unchanged at %q", in, again, got)
		}
	}
}

// Host reads only the spelling: what a client named, which a certificate
// presented to it names and a request configured with it is sent to. An
// address stays as written; Normalize is what reads it as its address.
func TestHost(t *testing.T) {
	for in, want := range map[string]string{
		"API.GitHub.com.:443":         "api.github.com",
		"[64:FF9B::C000:201]:443":     "64:ff9b::c000:201",
		"[::ffff:192.0.2.1]":          "::ffff:192.0.2.1",
		"3221225985.":                 "3221225985",
		"0xC0.0.2.1:80":               "0xc0.0.2.1",
		"[fe80::1%eth0]:443":          "fe80::1%eth0",
		"[2001:DB8:0:0:0:0:0:1%eth0]": "2001:db8:0:0:0:0:0:1%eth0",
		"*.":                          "*.",
	} {
		if got := hostscope.Host(in); got != want {
			t.Errorf("Host(%q) = %q, want %q", in, got, want)
		}
	}
}

// Normalize reads a host as the address or name Go's HTTP transport dials
// for it: a policy that read the host one way while the transport dialed
// another would be stepped around by a request that wrote it so (#2491).
func TestNormalizeReadsAHostAsTheTransportDialsIt(t *testing.T) {
	var dialed string
	transport := &http.Transport{DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		return nil, errors.New("not dialing")
	}}
	defer transport.CloseIdleConnections()
	for _, host := range []string{
		"127.0.0.1", "１２７.0.0.1", "127。0。0。1", "127.0.0.１", "１６９.２５４.１６９.２５４",
		"ＡＰＩ.h", "api。h", "Bücher.de", "\u0130.h", "\u212a.h", "\ufb00.h", "_svc.ｈ", "a\u200db.h", "api.h",
	} {
		dialed = ""
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+"/", nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", host, err)
		}
		resp, err := transport.RoundTrip(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		if dialed == "" {
			t.Fatalf("RoundTrip(%q) dialed nothing: %v", host, err)
		}
		if got, want := hostscope.Normalize(host), hostscope.Normalize(dialed); got != want {
			t.Errorf("Normalize(%q) = %q, but the transport dials %q, read as %q", host, got, dialed, want)
		}
	}
}
