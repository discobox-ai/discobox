package harnesscapture

import (
	"encoding/json"
	"reflect"
	"testing"
)

// codexLike is a document holding one login of two kinds, with bookkeeping
// that only goes with a login.
func codexLike() Definition {
	return Definition{
		Providers:       []Provider{{ID: "key", EnvName: "KEY", Types: []string{"token"}}, {ID: "oauth", EnvName: "OAUTH", Types: []string{"oauth"}}},
		CredentialFiles: []string{"auth.json"},
		CredentialSettings: []Setting{{Path: "auth.json", Fields: map[string]string{
			"OPENAI_API_KEY": "secret-or-null", "tokens.access_token": "secret", "last_refresh": "string",
		}}},
	}
}

// A sandbox installs every entry but the ones a sign-in delivers or
// displaces, or that reference a variable with no sentinel; a document left
// with no login is not installed (ADR 26-12-15-359 §3).
func TestInstallableCredentialLeavesOutWithheldEntries(t *testing.T) {
	d := codexLike()
	file := File{Path: "auth.json", Content: `{"OPENAI_API_KEY":{"$secret":"KEY"},"tokens":{"access_token":{"$secret":"OAUTH"}},"last_refresh":"2100"}`}
	none := func(string) bool { return false }
	for name, tc := range map[string]struct {
		sentinels map[string]string
		withheld  func(string) bool
		want      map[string]any
		partial   bool
	}{
		"both":                {sentinels: map[string]string{"KEY": "k", "OAUTH": "o"}, withheld: none, want: map[string]any{"OPENAI_API_KEY": "k", "tokens": map[string]any{"access_token": "o"}, "last_refresh": "2100"}},
		"one has no sentinel": {sentinels: map[string]string{"OAUTH": "o"}, withheld: none, partial: true, want: map[string]any{"tokens": map[string]any{"access_token": "o"}, "last_refresh": "2100"}},
		"one is withheld":     {sentinels: map[string]string{"KEY": "k", "OAUTH": "o"}, withheld: func(env string) bool { return env == "OAUTH" }, partial: true, want: map[string]any{"OPENAI_API_KEY": "k", "last_refresh": "2100"}},
		"none is left":        {sentinels: map[string]string{"KEY": "k"}, withheld: func(env string) bool { return env == "KEY" }, partial: true},
	} {
		t.Run(name, func(t *testing.T) {
			content, partial, err := d.InstallableCredential(file, tc.sentinels, tc.withheld)
			if err != nil || partial != tc.partial {
				t.Fatalf("partial = %v, %v; want %v", partial, err, tc.partial)
			}
			if tc.want == nil {
				if content != "" {
					t.Fatalf("content = %s, want nothing to install", content)
				}
				return
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(content), &got); err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("content = %s, %v; want %v", content, err, tc.want)
			}
		})
	}
}

// What is left of a document is written into the file there, whose other
// fields stay; anything but two objects is replaced whole.
func TestMergeCredentialKeepsTheFilesOtherFields(t *testing.T) {
	got, err := MergeCredential(`{"mine":{"a":1},"login":"old"}`, `{"login":"new"}`)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(got), &doc); err != nil || doc["login"] != "new" || doc["mine"] == nil {
		t.Fatalf("merged = %s", got)
	}
	for _, existing := range []string{"not json", `["a"]`, "null"} {
		if got, err := MergeCredential(existing, `{"login":"new"}`); err != nil || got != `{"login":"new"}` {
			t.Fatalf("over %q = %q, %v; want the document whole", existing, got, err)
		}
	}
}
