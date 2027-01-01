package secretformat

import (
	"math"
	"strings"
	"testing"
)

func TestParseErrors(t *testing.T) {
	for _, format := range []string{"", "   ", "sk-{unknown:4}", "sk-{hex:0}", "sk-{hex:}", "sk-{hex}"} {
		if _, err := Parse(format); err == nil {
			t.Fatalf("Parse(%q) expected error", format)
		}
	}
}

func TestGenerateMatchesValidate(t *testing.T) {
	formats := []string{
		"sk-ant-oat01-{base64url:93}",
		"ghp_{base62:36}",
		"AKIA{base32:16}",
		"{hex:64}",
		"xoxb-{digits:13}-{digits:13}-{base62:24}",
	}
	for _, format := range formats {
		tmpl, err := Parse(format)
		if err != nil {
			t.Fatalf("Parse(%q) error = %v", format, err)
		}
		for i := 0; i < 50; i++ {
			value, err := tmpl.Generate()
			if err != nil {
				t.Fatalf("Generate() error = %v", err)
			}
			if !tmpl.Validate(value) {
				t.Fatalf("generated %q does not validate against %q", value, format)
			}
		}
	}
}

func TestGenerateIsRandom(t *testing.T) {
	tmpl, err := Parse("sk-{base64url:40}")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := tmpl.Generate()
	b, _ := tmpl.Generate()
	if a == b {
		t.Fatal("two generated values collided; not random")
	}
	if !strings.HasPrefix(a, "sk-") || !strings.HasPrefix(b, "sk-") {
		t.Fatalf("generated values missing literal prefix: %q %q", a, b)
	}
}

func TestValidateRejectsWrongShape(t *testing.T) {
	tmpl, err := Parse("ghp_{base62:8}")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"ghp_short", "ghp_toolongvalue", "gho_abcd1234", "ghp_abc!1234"} {
		if tmpl.Validate(bad) {
			t.Fatalf("Validate(%q) = true, want false", bad)
		}
	}
	if !tmpl.Validate("ghp_abcd1234") {
		t.Fatal("Validate rejected a well-shaped value")
	}
}

// A described value keeps the shape its provider is recognized by, and says
// nothing about where the credential belongs: the host is a binding somebody
// sets on the secret, never a guess from a prefix.
func TestProviderDescribeKeepsTheShapeAndClaimsNoHost(t *testing.T) {
	cases := map[string]string{
		"sk-ant-api03-" + strings.Repeat("a", 95):                     "sk-ant-api03-",
		"sk-ant-oat01-" + strings.Repeat("e", 95):                     "sk-ant-oat01-",
		"sk-ant-xyz99-" + strings.Repeat("f", 95):                     "sk-ant-",
		"sk-proj-" + strings.Repeat("b", 48):                          "sk-proj-",
		"github_pat_" + strings.Repeat("c", 82):                       "github_pat_",
		"xoxb-1111111111111-2222222222222-" + strings.Repeat("d", 24): "xoxb-",
	}
	for value, prefix := range cases {
		format := Describe(value)
		tmpl, err := Parse(format)
		if err != nil {
			t.Fatalf("format %q does not parse: %v", format, err)
		}
		if !strings.HasPrefix(format, prefix) {
			t.Fatalf("Describe(%q) = %q, want it to keep %q — an SDK that checks the prefix rejects a sentinel without it", value, format, prefix)
		}
		gen, err := tmpl.Generate()
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		if !strings.HasPrefix(gen, prefix) {
			t.Fatalf("generated %q does not wear %q", gen, prefix)
		}
		if !tmpl.Validate(gen) {
			t.Fatalf("generated %q does not satisfy its own template", gen)
		}
	}
}

// A value the table does not know is described structurally, and the template
// it produces must carry none of the value's own bytes past its scheme marker:
// the format is stored on the secret, and a credential that leaks into it is a
// credential leaked wherever that record goes.
func TestInferredFormatCarriesNoCredentialBytes(t *testing.T) {
	// A random tail that happens to contain an early separator is the case
	// that used to bake real bytes in: "AIzal5lf-" was kept as a literal.
	for _, value := range []string{
		"AIzal5lf-abcdefghijklmnopqrstuvwxyz012345",
		"ghp_ab-cdefghijklmnopqrstuvwxyz0123456789",
		"tok_secret-tail-here0123456789",
	} {
		format := Describe(value)
		tmpl, err := Parse(format)
		if err != nil {
			t.Fatalf("format %q does not parse: %v", format, err)
		}
		gen, err := tmpl.Generate()
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		// Every literal in the template has to appear in the same place in a
		// freshly generated value; what must not survive is any run of the
		// original's entropy. Compare the two: past the scheme marker they may
		// not share a byte position.
		marker := schemeMarker(value)
		for i := len(marker); i < len(value) && i < len(gen); i++ {
			if value[i] == gen[i] && isLiteralAt(format, i) {
				t.Fatalf("Describe(%q) = %q keeps the value's own byte at %d", value, format, i)
			}
		}
	}
}

// schemeMarker is the leading word plus separator a template may legitimately
// keep, by the same rule the inference uses: wholly alphabetic and short.
func schemeMarker(value string) string {
	for i, r := range value {
		if r == '-' || r == '_' {
			word := value[:i]
			if word == "" || len(word) > 10 {
				return ""
			}
			for _, c := range word {
				if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
					return ""
				}
			}
			return value[:i+1]
		}
	}
	return ""
}

// isLiteralAt reports whether the template holds a literal at that offset of a
// generated value, which is the only way a byte can be carried over.
//
// Only the leading literal is walked: past the first {...} the offsets are set
// by a run whose length this cannot know, and everything there is generated by
// definition.
func isLiteralAt(format string, offset int) bool {
	head, _, _ := strings.Cut(format, "{")
	return offset < len(head)
}

func TestInferRoundTrips(t *testing.T) {
	values := []string{
		"sk-mytool-abcDEF123456789",
		"tok_0123456789abcdef",
		"AKIAABCDEFGHIJKLMNOP",
		"deadbeefcafe0123",
		"header.payload.signature01",
		"1234567890",
	}
	for _, value := range values {
		tmpl := Infer(value)
		if !tmpl.Validate(value) {
			t.Fatalf("Infer(%q) => %q does not validate original", value, tmpl.String())
		}
	}
}

func TestInferDoesNotLeakEntropy(t *testing.T) {
	// A random body must not appear as a literal in the inferred template.
	value := "sk-Zx9Qw7Rt2Yu4Pl6"
	tmpl := Infer(value)
	format := tmpl.String()
	if !strings.HasPrefix(format, "sk-{") {
		t.Fatalf("Infer(%q) = %q, want only the low-entropy prefix kept literal", value, format)
	}
	// The generated sentinel should share only the literal prefix, not the body.
	gen, _ := tmpl.Generate()
	if gen == value {
		t.Fatal("generated sentinel equals the original value")
	}
	if !strings.HasPrefix(gen, "sk-") {
		t.Fatalf("generated %q missing prefix", gen)
	}
}

func TestClassifyTightest(t *testing.T) {
	cases := map[string]string{
		"0123":     "digits",
		"abcdef01": "hex",
		"ABCDEF01": "HEX",
		"abcxyz":   "lower",
		"ABCXYZ":   "upper",
		"aB3xY9":   "alnum",
		"aB3-_x":   "base64url",
		"aB3+/x":   "base64",
	}
	for seg, want := range cases {
		if got := classify(seg); got != want {
			t.Fatalf("classify(%q) = %q, want %q", seg, got, want)
		}
	}
}

// A template a person writes is bounded; one read from a value is not, since a
// long credential still has to mint a sentinel of its own shape.
func TestOnlyAChosenTemplateIsBounded(t *testing.T) {
	for _, format := range []string{"{alnum:4097}", "{alnum:4000}{alnum:100}"} {
		if _, err := ParseChosen(format); err == nil {
			t.Fatalf("ParseChosen(%q) expected error", format)
		}
	}
	if _, err := ParseChosen("sk-ant-oat01-{base64url:95}"); err != nil {
		t.Fatalf("ParseChosen refused an ordinary template: %v", err)
	}
	long := "eyJ" + strings.Repeat("a", 6000) + "." + strings.Repeat("b", 100)
	format := Describe(long)
	if _, err := Parse(format); err != nil {
		t.Fatalf("the format read from a %d-character value does not parse: %v", len(long), err)
	}
	sentinel, err := MintSentinel(format)
	if err != nil || len(sentinel) != len(long) {
		t.Fatalf("sentinel is %d characters (%v), want the value's %d", len(sentinel), err, len(long))
	}
}

// A JWT's later segments are random bytes, and a signature that opens on a
// letters-only word and an underscore is not a scheme marker: kept as one, it
// wrote nine real signature bytes into every sentinel minted for the token.
func TestAJWTsLaterSegmentsAreNeverLiterals(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjE3OTE0OTEwMDB9.hRNERQTz_" + strings.Repeat("A", 34)
	if got, want := Describe(jwt), "{alnum:20}.{alnum:24}.{base64url:43}"; got != want {
		t.Fatalf("Describe(jwt) = %q, want %q", got, want)
	}
	if got := Describe("a..b"); got != "{hex:1}..{hex:1}" {
		t.Fatalf("Describe with an empty segment = %q", got)
	}
}

// Every charset a token may name is offered, each with the alphabet Parse
// accepts it by.
func TestCharsetsAreEveryCharsetTokensName(t *testing.T) {
	got := Charsets()
	if len(got) != len(charsets) {
		t.Fatalf("Charsets() = %d, want all %d", len(got), len(charsets))
	}
	for _, c := range got {
		if charsets[c.Name] != c.Alphabet {
			t.Errorf("%s alphabet = %q, want %q", c.Name, c.Alphabet, charsets[c.Name])
		}
		if _, err := Parse("{" + c.Name + ":4}"); err != nil {
			t.Errorf("{%s:4} does not parse: %v", c.Name, err)
		}
	}
}

// A template's randomness is its tokens' alone, and its literals are kept in
// order.
func TestRandomBitsAndLiterals(t *testing.T) {
	tmpl, err := Parse("ghp_{hex:4}.{digits:2}")
	if err != nil {
		t.Fatal(err)
	}
	if bits := tmpl.RandomBits(); math.Abs(bits-(4*4+2*math.Log2(10))) > 1e-9 {
		t.Errorf("RandomBits = %v", bits)
	}
	if got := strings.Join(tmpl.Literals(), "|"); got != "ghp_|." {
		t.Errorf("Literals = %q", got)
	}
}

// A template a person wrote is refused for what would mint bad sentinels, and
// the refusal says where.
func TestParseChosenRefusesWhatWouldMintBadSentinels(t *testing.T) {
	for _, tc := range []struct{ format, err string }{
		{"ghp_{alnum:36}", ""},
		{"ghp_{alnum:36", "never closed"},
		{"ghp_alnum:36}", "closes nothing"},
		{"ghp_{{alnum:3}}", "don't nest"},
		{"ghp_{alnum}", "needs a charset and a length"},
		{"ghp_{alpha:36}", "unknown charset"},
		{"ghp_{alnum:0}", "above 0"},
		{"fixed-token", "every sentinel would be the same"},
		{"ghp_{digits:4}", "random bits"},
		{"{hex:9999}", "more than 4096"},
	} {
		_, err := ParseChosen(tc.format)
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err = %v, want %q", tc.format, err, tc.err)
		}
	}
}

// A template may copy nothing of its value but the prefix inference keeps,
// and a value that does not have its shape is a warning, not a refusal.
func TestCheckValue(t *testing.T) {
	value := "ghp_" + strings.Repeat("A1b2", 9)
	for _, tc := range []struct{ format, err, warn string }{
		{"ghp_{alnum:36}", "", ""},
		{"ghp_A1b2A1b2{alnum:28}", "copied from the value", ""},
		{"{hex:40}", "", "doesn't have this shape"},
	} {
		tmpl, err := ParseChosen(tc.format)
		if err != nil {
			t.Fatal(err)
		}
		warn, err := CheckValue(tmpl, value)
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err = %v, want %q", tc.format, err, tc.err)
		}
		if (warn == "") != (tc.warn == "") || !strings.Contains(warn, tc.warn) {
			t.Errorf("%s: warning = %q, want %q", tc.format, warn, tc.warn)
		}
	}
	if warn, err := CheckValue(mustParseChosen(t, "ghp_{alnum:36}"), ""); warn != "" || err != nil {
		t.Errorf("no value: %q, %v, want nothing to hold it to", warn, err)
	}
}

func mustParseChosen(t *testing.T, format string) *Template {
	t.Helper()
	tmpl, err := ParseChosen(format)
	if err != nil {
		t.Fatal(err)
	}
	return tmpl
}

// A Stripe key's mode is part of its prefix: SDKs and code tell a test key
// from a live one by sk_test_ / sk_live_ (rk_ for a restricted key), so a
// sentinel that keeps only "sk_" reads as neither.
func TestDescribeKeepsAStripeKeysMode(t *testing.T) {
	cases := map[string]string{
		"sk_test_" + strings.Repeat("A1b2", 24) + "xyz": "sk_test_",
		"sk_live_" + strings.Repeat("A1b2", 24) + "xyz": "sk_live_",
		"rk_test_" + strings.Repeat("A1b2", 24) + "xyz": "rk_test_",
		"sk_test_" + strings.Repeat("A1b2", 6):          "sk_test_",
	}
	for value, prefix := range cases {
		format := Describe(value)
		tmpl, err := Parse(format)
		if err != nil {
			t.Fatalf("format %q does not parse: %v", format, err)
		}
		gen, err := tmpl.Generate()
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		if !strings.HasPrefix(gen, prefix) {
			t.Errorf("Describe(%q…) = %q generates %q, want it to keep %q", value[:12], format, gen[:12], prefix)
		}
	}
}

// Choosing a Stripe key's shape by hand may name its mode: "sk_test_" is the
// value's prefix, not credential bytes copied out of it.
func TestCheckValueAcceptsAStripeKeysModeInAChosenFormat(t *testing.T) {
	value := "sk_test_" + strings.Repeat("A1b2", 24) + "xyz"
	if warn, err := CheckValue(mustParseChosen(t, "sk_test_{alnum:99}"), value); warn != "" || err != nil {
		t.Errorf("CheckValue = %q, %v, want the mode accepted as the prefix", warn, err)
	}
}

// Stripe keys come in more than one length, so its rows fix the mode prefix
// and read the tail from the value: the sentinel has the value's own shape,
// and the console does not warn that a value fails the format it was given.
func TestDescribeReadsAStripeKeysTailFromTheValue(t *testing.T) {
	for value, want := range map[string]string{
		"sk_test_" + strings.Repeat("A1b2", 24) + "xyz": "sk_test_{alnum:99}",
		"rk_live_" + strings.Repeat("A1b2", 6):          "rk_live_{alnum:24}",
		"pk_test_" + strings.Repeat("a1", 12):           "pk_test_{alnum:24}",
	} {
		format := Describe(value)
		if format != want {
			t.Errorf("Describe(%q…) = %q, want %q", value[:12], format, want)
			continue
		}
		tmpl, err := Parse(format)
		if err != nil {
			t.Fatalf("format %q does not parse: %v", format, err)
		}
		if !tmpl.Validate(value) {
			t.Errorf("value %q… does not satisfy its own described format %q", value[:12], format)
		}
	}
	if got := Describe("sk_test_"); got != Infer("sk_test_").String() {
		t.Errorf(`Describe("sk_test_") = %q, want structural inference of a bare prefix`, got)
	}
}

// Every seed row says its shape one way: a whole template, or a tail charset
// that exists.
func TestEverySeedProviderHasAShape(t *testing.T) {
	for _, p := range providers {
		switch {
		case (p.Format == "") == (p.Tail == ""):
			t.Errorf("%s: want exactly one of Format and Tail, got %q and %q", p.Name, p.Format, p.Tail)
		case p.Tail != "":
			if _, ok := charsets[p.Tail]; !ok {
				t.Errorf("%s: tail charset %q is not a charset", p.Name, p.Tail)
			}
		default:
			if _, err := Parse(p.Format); err != nil {
				t.Errorf("%s: format %q does not parse: %v", p.Name, p.Format, err)
			}
		}
	}
}

// A format with too few random bits, such as the one read from a short value,
// cannot keep sentinels apart: it keeps its leading text and gets a long tail.
func TestMintSentinelLengthensAShortFormat(t *testing.T) {
	for format, prefix := range map[string]string{
		"fake-{digits:1}":  "fake-",
		"sk-{hex:3}":       "sk-",
		"{hex:1}..{hex:1}": "",
		"ghp_{hex:15}":     "ghp_", // 60 bits, just under the minimum
		"only-literal":     "only-literal",
	} {
		sentinel, err := MintSentinel(format)
		if err != nil {
			t.Fatalf("MintSentinel(%q) error = %v", format, err)
		}
		tail, ok := strings.CutPrefix(sentinel, prefix)
		tmpl, err := Parse(DefaultSentinelFormat)
		if err != nil {
			t.Fatal(err)
		}
		if !ok || !tmpl.Validate(tail) {
			t.Errorf("MintSentinel(%q) = %q, want %q then %s", format, sentinel, prefix, DefaultSentinelFormat)
		}
	}
}

func TestMintSentinelKeepsAFormatWithEnoughRandomBits(t *testing.T) {
	// {hex:16} is exactly MinChosenBits.
	for _, format := range []string{"ghp_{hex:16}", "AKIA{base32:16}", "{alnum:20}.{alnum:24}"} {
		tmpl, err := Parse(format)
		if err != nil {
			t.Fatal(err)
		}
		sentinel, err := MintSentinel(format)
		if err != nil || !tmpl.Validate(sentinel) {
			t.Errorf("MintSentinel(%q) = %q (%v), want the format's shape", format, sentinel, err)
		}
	}
}
