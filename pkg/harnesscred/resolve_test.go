package harnesscred

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestCredentialBindingsAreJSONData(t *testing.T) {
	d := Declaration{CredentialFiles: []string{"auth.json"}, CredentialSettings: []Setting{{Path: "auth.json", Fields: map[string]string{"token": "secret", "account": "string"}}}}
	const content = `{"token":{"$secret":"KEY"},"account":"{{ literal }}"}`
	sentinel := "sentinel\"\\\nwith escapes"
	got, err := d.ResolveCredential("auth.json", content, map[string]string{"KEY": sentinel})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["token"] != sentinel || doc["account"] != "{{ literal }}" {
		t.Fatalf("incorrect JSON: %#v", doc)
	}
	literal, err := d.ResolveCredential("settings.json", content, nil)
	if err != nil || literal != content {
		t.Fatal("ordinary settings were interpreted")
	}
	if _, err := d.ResolveCredential("auth.json", content, nil); err == nil {
		t.Fatal("missing binding installed an empty credential")
	}
	// Only a leaf the schema types as a secret resolves a reference.
	if _, err := d.ResolveCredential("auth.json", `{"account":{"$secret":"KEY"}}`, map[string]string{"KEY": sentinel}); err == nil {
		t.Fatal("a binding at a leaf the schema does not type as a secret resolved")
	}
	if _, err := d.ResolveCredential("auth.json", `{"other":{"$secret":"KEY"}}`, map[string]string{"KEY": sentinel}); err == nil {
		t.Fatal("a binding at an unregistered leaf resolved")
	}
	// An object with more than the reference is data, never a binding.
	extra, err := d.ResolveCredential("auth.json", `{"account":{"$secret":"KEY","extra":"raw"}}`, map[string]string{"KEY": sentinel})
	if err != nil || strings.Contains(extra, sentinel) {
		t.Fatalf("a reference with extra fields resolved: %q, %v", extra, err)
	}
}

// A declaration names each credential file once, home-relative, with a JSON
// schema of known field types, and settings only for a file it declares.
func TestDeclarationValidate(t *testing.T) {
	valid := Declaration{CredentialFiles: []string{"auth.json"}, CredentialSettings: []Setting{{Path: "auth.json", Format: "json", Fields: map[string]string{"*.key": "secret"}}}}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]Declaration{
		"absolute path":        {CredentialFiles: []string{"/auth.json"}},
		"command, no file":     {CredentialRestoreCommand: []string{"restore"}},
		"escaping path":        {CredentialFiles: []string{"../auth.json"}},
		"repeated path":        {CredentialFiles: []string{"auth.json", "auth.json"}},
		"undeclared settings":  {CredentialSettings: []Setting{{Path: "auth.json", Format: "json"}}},
		"not JSON":             {CredentialFiles: []string{"auth.toml"}, CredentialSettings: []Setting{{Path: "auth.toml", Format: "toml"}}},
		"unknown field type":   {CredentialFiles: []string{"auth.json"}, CredentialSettings: []Setting{{Path: "auth.json", Format: "json", Fields: map[string]string{"key": "password"}}}},
		"empty field segment":  {CredentialFiles: []string{"auth.json"}, CredentialSettings: []Setting{{Path: "auth.json", Format: "json", Fields: map[string]string{"a..b": "secret"}}}},
		"settings given twice": {CredentialFiles: []string{"auth.json"}, CredentialSettings: []Setting{{Path: "auth.json", Format: "json"}, {Path: "auth.json", Format: "json"}}},
	} {
		if err := d.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLegacyDeliveryUpgradeNeverExecutesTemplates(t *testing.T) {
	for _, suffix := range legacyCodexTrust {
		old, err := json.Marshal([]map[string]any{{"path": ".codex/config.toml", "template": true, "content": "model = \"saved\"\n" + suffix + "\n"}, {"path": "auth.json", "template": true, "content": `{"token":"{{ .secrets.KEY }}"}`}})
		if err != nil {
			t.Fatal(err)
		}
		next, err := UpgradeLegacyJSON(old)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(next), "{{") || strings.Contains(string(next), `"template"`) {
			t.Fatalf("legacy syntax survived: %s", next)
		}
		again, err := UpgradeLegacyJSON(next)
		if err != nil || string(again) != string(next) {
			t.Fatal("upgrade is not idempotent")
		}
	}
	raw := []byte(`{"files":[{"path":"custom","template":true,"content":"{{ .name }}"}]}`)
	if _, err := UpgradeLegacyJSON(raw); err == nil {
		t.Fatal("arbitrary template silently changed or executed")
	}
	data := []byte(`{"sequence":18446744073709551615,"templateSuffix":"retired","items":[null,1]}`)
	next, err := UpgradeLegacyJSON(data)
	if err != nil || !strings.Contains(string(next), "18446744073709551615") || !strings.Contains(string(next), "[null,1]") {
		t.Fatalf("durable data changed: %s %v", next, err)
	}
}

// TestLegacyUpgradeAcceptsEveryShippedTemplate feeds the upgrade each templated
// harness file a release shipped, exactly as its harness/*/image.json declared
// it. A database left by any of those releases must migrate (#553).
func TestLegacyUpgradeAcceptsEveryShippedTemplate(t *testing.T) {
	raw, err := os.ReadFile("testdata/shipped-templates.json")
	if err != nil {
		t.Fatal(err)
	}
	var shipped []struct {
		Releases string         `json:"releases"`
		File     map[string]any `json:"file"`
	}
	if err := json.Unmarshal(raw, &shipped); err != nil {
		t.Fatal(err)
	}
	for _, s := range shipped {
		t.Run(s.Releases+" "+s.File["path"].(string), func(t *testing.T) {
			old, err := json.Marshal(map[string]any{"files": []any{s.File}})
			if err != nil {
				t.Fatal(err)
			}
			next, err := UpgradeLegacyJSON(old)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(next), "{{") || strings.Contains(string(next), `"template"`) {
				t.Fatalf("legacy syntax survived: %s", next)
			}
			if s.File["path"] == ".claude.json" && string(next) != `{"files":[]}` {
				t.Fatalf("Claude Code seed kept: %s", next)
			}
		})
	}
}

func TestNumberedAccount(t *testing.T) {
	for _, tc := range []struct {
		env, base string
		want      bool
	}{
		{"TOKEN_2", "TOKEN", true},
		{"TOKEN_12", "TOKEN", true},
		{"TOKEN", "TOKEN", false},
		{"TOKEN_", "TOKEN", false},
		{"TOKEN_2X", "TOKEN", false},
		{"TOKEN_FILE", "TOKEN", false},
		{"token_2", "TOKEN", false},
		{"_2", "", false},
	} {
		if got := NumberedAccount(tc.env, tc.base); got != tc.want {
			t.Errorf("NumberedAccount(%q, %q) = %v, want %v", tc.env, tc.base, got, tc.want)
		}
	}
}

func TestSignInCovers(t *testing.T) {
	declared := []Variable{
		{Name: "ANTHROPIC_API_KEY", OneOf: "anthropic"},
		{Name: "CLAUDE_CODE_OAUTH_TOKEN", OneOf: "anthropic"},
		{Name: "GH_TOKEN"},
	}
	for _, tc := range []struct {
		envName, name string
		want          bool
	}{
		{"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", true},
		{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", true},
		{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY_2", true},
		{"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN_3", true},
		{"CLAUDE_CODE_OAUTH_TOKEN", "GH_TOKEN", false},
		{"GH_TOKEN", "ANTHROPIC_API_KEY", false},
		{"CUSTOM_API_KEY", "CUSTOM_API_KEY", true},
		{"CUSTOM_API_KEY", "ANTHROPIC_API_KEY", false},
	} {
		if got := SignInCovers(declared, tc.envName, tc.name); got != tc.want {
			t.Errorf("SignInCovers(%q, %q) = %v, want %v", tc.envName, tc.name, got, tc.want)
		}
	}
}
