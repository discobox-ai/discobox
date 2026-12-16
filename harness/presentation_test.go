package harness

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIconPathAcceptsPathDataAlone(t *testing.T) {
	for _, d := range []string{
		"M0 0h24v24H0z",
		"M12 2L2 22h20Z",
		"m1,2l3-4.5.5e1-1E-2z",
		"M12 0C5.37 0 0 5.37 0 12s5.37 12 12 12 12-5.37 12-12S18.63 0 12 0zm0 4a8 8 0 110 16 8 8 0 010-16z",
		"M2 2 4 4 6 2",      // implicit lineto after a moveto
		"M3 3a2 2 0 01.5.5", // arc flags run into the next number
		"M1 1q2 2 3 3t4 4",
		"  M1 1 V5 H3 z  ",
	} {
		if err := ValidateIconPath(d); err != nil {
			t.Errorf("%q: %v", d, err)
		}
	}
}

func TestIconPathRefusesAnythingElse(t *testing.T) {
	for name, d := range map[string]string{
		"empty":            "",
		"blank":            "   ",
		"svg markup":       `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0"/></svg>`,
		"script":           "M0 0\"/><script>alert(1)</script>",
		"url":              "url(https://evil.example/x)",
		"no moveto":        "L1 1",
		"short params":     "M1",
		"bad arc flag":     "M0 0a1 1 0 2 1 3 3",
		"stray letter":     "M0 0 X1 1",
		"bad number":       "M0 0 L1. .",
		"bad exponent":     "M1e 2",
		"nonascii":         "M0 0 L1 1 ✓",
		"semicolon":        "M0 0;L1 1",
		"too many bytes":   "M0 0" + strings.Repeat(" L1 1", MaxIconBytes/5+1),
		"too many numbers": "M0 0" + strings.Repeat("l1 1", MaxIconNumbers/2+1),
	} {
		if err := ValidateIconPath(d); err == nil {
			t.Errorf("%s: accepted %.60q", name, d)
		}
	}
}

func TestPresentationValidate(t *testing.T) {
	ok := Presentation{Description: "Claude, in your terminal", Vendor: "Anthropic", Icon: "M0 0h24v24H0z", AccentColor: "#D97757", Homepage: "https://claude.com/claude-code"}
	if err := ok.ValidatePresentation(); err != nil {
		t.Fatal(err)
	}
	if err := (Presentation{}).ValidatePresentation(); err != nil {
		t.Fatalf("an absent presentation is valid: %v", err)
	}
	for name, mutate := range map[string]func(*Presentation){
		"long description":    func(p *Presentation) { p.Description = strings.Repeat("a", MaxDescriptionLength+1) },
		"newline":             func(p *Presentation) { p.Description = "two\nlines" },
		"bidi override":       func(p *Presentation) { p.Vendor = "a\u202eb" },
		"long vendor":         func(p *Presentation) { p.Vendor = strings.Repeat("v", MaxVendorLength+1) },
		"padded vendor":       func(p *Presentation) { p.Vendor = " Anthropic" },
		"invalid utf-8":       func(p *Presentation) { p.Vendor = "\xff" },
		"short color":         func(p *Presentation) { p.AccentColor = "#fff" },
		"named color":         func(p *Presentation) { p.AccentColor = "red" },
		"css injection":       func(p *Presentation) { p.AccentColor = "#D97757;background:url(x)" },
		"http homepage":       func(p *Presentation) { p.Homepage = "http://claude.com" },
		"javascript homepage": func(p *Presentation) { p.Homepage = "javascript:alert(1)" },
		"markup icon":         func(p *Presentation) { p.Icon = "<svg/>" },
	} {
		p := ok
		mutate(&p)
		if err := p.ValidatePresentation(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The presentation fields sit inline in the harness declaration, beside its
// name, and a manifest declaring a bad one is refused.
func TestImagePresentationIsInlineAndValidated(t *testing.T) {
	var m ImageMetadata
	if err := json.Unmarshal([]byte(`{"harness":{"id":"x","name":"X","description":"An X","vendor":"X Inc","accentColor":"#123456","homepage":"https://x.example","icon":"M0 0h1"}}`), &m); err != nil {
		t.Fatal(err)
	}
	if m.Harness.Vendor != "X Inc" || m.Harness.Description != "An X" || m.Harness.Icon != "M0 0h1" {
		t.Fatalf("presentation = %+v", m.Harness.Presentation)
	}
	if err := m.ValidateFor("linux"); err != nil {
		t.Fatal(err)
	}
	m.Harness.AccentColor = "blue"
	if err := m.ValidateFor("linux"); err == nil || !strings.Contains(err.Error(), "accentColor") {
		t.Fatalf("ValidateFor = %v, want an accentColor refusal", err)
	}
}

func TestLayersMergePresentationFieldByField(t *testing.T) {
	merged := mergeHarness(
		&Image{Presentation: Presentation{Description: "base", Vendor: "Base", Icon: "M0 0"}},
		&Image{Presentation: Presentation{Vendor: "Over", AccentColor: "#000000"}},
	)
	want := Presentation{Description: "base", Vendor: "Over", Icon: "M0 0", AccentColor: "#000000"}
	if merged.Presentation != want {
		t.Fatalf("merged = %+v, want %+v", merged.Presentation, want)
	}
}

// Every built-in bundle's manifest declares a presentation and providers
// that pass the validation a server applies when it registers the bundle,
// every save-back provider among them, and exactly the sign-ins ADR
// 26-12-15-359 §1 names, by flow kind.
func TestBuiltInManifestsDeclarePresentationAndSignIn(t *testing.T) {
	signIns := map[string]map[string]string{
		"claude-code": {"anthropic": SignInPKCEPaste},
		"codex-cli":   {"openai": SignInCodexDeviceCode},
		"copilot":     {"github": SignInDeviceCode},
		"omp":         {"anthropic": SignInPKCEPaste, "openai-codex": SignInCodexDeviceCode, "xai-oauth": SignInDeviceCode},
		"opencode":    {"openai": SignInCodexDeviceCode, "xai": SignInDeviceCode},
		"pi":          {"anthropic": SignInPKCEPaste, "xai": SignInDeviceCode},
	}
	for folder, want := range signIns {
		raw, err := os.ReadFile(filepath.Join(folder, "image.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m ImageMetadata
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s: %v", folder, err)
		}
		if err := m.ValidateFor("linux"); err != nil {
			t.Fatalf("%s: %v", folder, err)
		}
		if m.Harness.Description == "" || m.Harness.Homepage == "" {
			t.Errorf("%s declares no description or homepage", folder)
		}
		if len(m.Harness.Providers) == 0 || len(m.Harness.Providers) != len(m.Harness.SaveBack.Providers) {
			t.Errorf("%s declares %d providers for %d save-back providers", folder, len(m.Harness.Providers), len(m.Harness.SaveBack.Providers))
		}
		got := map[string]string{}
		for _, p := range m.Harness.Providers {
			if p.SignIn != nil {
				got[p.ID] = p.SignIn.Flow.Kind
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s sign-ins = %v, want %v", folder, got, want)
		}
		if strings.Contains(string(raw), `"saveBack"`) && strings.Count(string(raw), `"signIn"`) != len(want) {
			t.Errorf("%s still declares a sign-in on save-back", folder)
		}
	}
}

// A layer that names another harness starts its presentation afresh: a
// bundle built from Claude Code's shows nothing of Anthropic's unless it says
// so itself.
func TestLayerNamingAnotherHarnessDropsInheritedPresentation(t *testing.T) {
	base := &Image{ID: "claude-code", Presentation: Presentation{Description: "Claude", Vendor: "Anthropic", Icon: "M0 0", AccentColor: "#D97757"}}
	merged := mergeHarness(base, &Image{ID: "acme", Presentation: Presentation{Vendor: "Acme"}})
	if want := (Presentation{Vendor: "Acme"}); merged.Presentation != want {
		t.Fatalf("merged = %+v, want %+v", merged.Presentation, want)
	}
	unnamed := mergeHarness(&Image{Presentation: Presentation{Icon: "M0 0"}}, &Image{ID: "acme", Presentation: Presentation{Vendor: "Acme"}})
	if unnamed.Icon != "M0 0" || unnamed.Vendor != "Acme" {
		t.Fatalf("a layer beneath that named no harness lost its fields: %+v", unnamed.Presentation)
	}
	same := mergeHarness(base, &Image{ID: "claude-code", Presentation: Presentation{Vendor: "Anthropic PBC"}})
	if same.Icon != "M0 0" || same.Vendor != "Anthropic PBC" {
		t.Fatalf("a layer of the same harness lost its base's fields: %+v", same.Presentation)
	}
}
