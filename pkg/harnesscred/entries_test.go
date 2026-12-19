package harnesscred

import (
	"encoding/json"
	"reflect"
	"testing"
)

// An entry is one login, found from the document's field patterns: up to
// the first `*`, else the reference's top-level key. Every other field stays.
func TestWithoutCredentialEntriesLeavesOutWholeLogins(t *testing.T) {
	is := func(name string) func(string) bool { return func(env string) bool { return env == name } }
	for _, tc := range []struct {
		name   string
		fields map[string]string
		in     string
		drop   string
		want   string
	}{
		{
			name:   "a top-level object (Codex's tokens)",
			fields: map[string]string{"OPENAI_API_KEY": "secret-or-null", "tokens.access_token": "secret", "tokens.account_id": "string", "last_refresh": "string"},
			in:     `{"OPENAI_API_KEY":{"$secret":"OPENAI_API_KEY"},"tokens":{"access_token":{"$secret":"CODEX_OAUTH_TOKEN"},"account_id":"acct"},"last_refresh":"x"}`,
			drop:   "CODEX_OAUTH_TOKEN",
			want:   `{"OPENAI_API_KEY":{"$secret":"OPENAI_API_KEY"},"last_refresh":"x"}`,
		},
		{
			name:   "a lone field (Claude Code's primaryApiKey)",
			fields: map[string]string{"primaryApiKey": "secret", "hasCompletedOnboarding": "boolean"},
			in:     `{"primaryApiKey":{"$secret":"ANTHROPIC_API_KEY"},"hasCompletedOnboarding":true}`,
			drop:   "ANTHROPIC_API_KEY",
			want:   `{"hasCompletedOnboarding":true}`,
		},
		{
			name:   "one provider's object (pi)",
			fields: map[string]string{"*.type": "string", "*.key": "secret", "*.access": "secret-or-placeholder", "*.expires": "number"},
			in:     `{"anthropic":{"type":"oauth","access":{"$secret":"PI_ANTHROPIC_CREDENTIAL"},"expires":1},"xai":{"type":"api_key","key":{"$secret":"PI_XAI_CREDENTIAL"}}}`,
			drop:   "PI_ANTHROPIC_CREDENTIAL",
			want:   `{"xai":{"type":"api_key","key":{"$secret":"PI_XAI_CREDENTIAL"}}}`,
		},
		{
			name:   "one element of a list (omp), the others in order",
			fields: map[string]string{"version": "number", "credentials.*.provider": "string", "credentials.*.credential.key": "secret"},
			in: `{"version":1,"credentials":[` +
				`{"provider":"a","credential":{"key":{"$secret":"OMP_A"}}},` +
				`{"provider":"b","credential":{"key":{"$secret":"OMP_B"}}},` +
				`{"provider":"b","credential":{"key":{"$secret":"OMP_B"}}},` +
				`{"provider":"c","credential":{"key":{"$secret":"OMP_C"}}}]}`,
			drop: "OMP_B",
			want: `{"version":1,"credentials":[{"provider":"a","credential":{"key":{"$secret":"OMP_A"}}},{"provider":"c","credential":{"key":{"$secret":"OMP_C"}}}]}`,
		},
		{
			name:   "nothing referencing the variable",
			fields: map[string]string{"primaryApiKey": "secret"},
			in:     `{"primaryApiKey":{"$secret":"ANTHROPIC_API_KEY"}}`,
			drop:   "OTHER",
			want:   `{"primaryApiKey":{"$secret":"ANTHROPIC_API_KEY"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Declaration{CredentialFiles: []string{"auth.json"}, CredentialSettings: []Setting{{Path: "auth.json", Format: "json", Fields: tc.fields}}}
			got, changed, err := d.WithoutCredentialEntries(File{Path: "auth.json", Content: tc.in}, is(tc.drop))
			if err != nil {
				t.Fatal(err)
			}
			var gotTree, wantTree any
			if err := json.Unmarshal([]byte(got), &gotTree); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.want), &wantTree); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotTree, wantTree) {
				t.Fatalf("got %s\nwant %s", got, tc.want)
			}
			if changed != (tc.in != tc.want) {
				t.Fatalf("changed = %v", changed)
			}
		})
	}
}

// A file that is no credential document is never read or rewritten.
func TestWithoutCredentialEntriesLeavesOtherFilesAlone(t *testing.T) {
	d := Declaration{CredentialFiles: []string{"auth.json"}}
	in := `not json {"$secret":"X"}`
	got, changed, err := d.WithoutCredentialEntries(File{Path: "settings.json", Content: in}, func(string) bool { return true })
	if err != nil || changed || got != in {
		t.Fatalf("got %q, %v, %v", got, changed, err)
	}
}

// Each entry is listed once, in document order, with every reference in it:
// an element of a list by its index, a lone field by itself.
func TestCredentialEntriesGroupsReferencesByLogin(t *testing.T) {
	d := Declaration{CredentialFiles: []string{"omp.json"}, CredentialSettings: []Setting{{Path: "omp.json", Format: "json", Fields: map[string]string{
		"version": "number", "credentials.*.provider": "string", "credentials.*.credential.access": "secret-or-placeholder", "credentials.*.credential.refresh": "secret-or-placeholder",
	}}}}
	got, err := d.CredentialEntries(File{Path: "omp.json", Content: `{"version":1,"credentials":[` +
		`{"provider":"a","credential":{"access":{"$secret":"OMP_A"},"refresh":{"$secret":"OMP_A"}}},` +
		`{"provider":"b","credential":{"access":{"$secret":"OMP_B"},"refresh":"placeholder"}}]}`})
	if err != nil {
		t.Fatal(err)
	}
	want := []CredentialEntry{
		{Path: []string{"credentials", "0"}, Leaves: []CredentialLeaf{
			{Path: []string{"credentials", "0", "credential", "access"}, Env: "OMP_A"},
			{Path: []string{"credentials", "0", "credential", "refresh"}, Env: "OMP_A"},
		}},
		{Path: []string{"credentials", "1"}, Leaves: []CredentialLeaf{{Path: []string{"credentials", "1", "credential", "access"}, Env: "OMP_B"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %+v, want %+v", got, want)
	}
	if got, err := d.CredentialEntries(File{Path: "other.json", Content: `{"key":{"$secret":"KEY"}}`}); err != nil || got != nil {
		t.Fatalf("an undeclared file's entries = %+v, %v; want none", got, err)
	}
}

// The secret leaves of a document on disk are the leaves its schema types as
// a secret kind, whatever they hold, and no other.
func TestSecretValuesAreTheSchemasSecretLeaves(t *testing.T) {
	d := codexLike()
	got, err := d.SecretValues(File{Path: "auth.json", Content: `{"OPENAI_API_KEY":null,"tokens":{"access_token":"sk-local","refresh_token":"r"},"last_refresh":"2100"}`})
	if err != nil {
		t.Fatal(err)
	}
	want := []SecretValue{
		{Path: []string{"OPENAI_API_KEY"}, Value: nil},
		{Path: []string{"tokens", "access_token"}, Value: "sk-local"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("secret values = %+v, want %+v", got, want)
	}
	if _, err := d.SecretValues(File{Path: "auth.json", Content: `{`}); err == nil {
		t.Fatal("an unreadable document has no secret values to judge, and says so")
	}
}
