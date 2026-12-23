package harnesscred

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// restored is what Restore leaves at a document: its content decoded, or nil
// when it is kept or removed.
func restored(t *testing.T, d Declaration, r Restore) (any, RestoreAction) {
	t.Helper()
	content, action := d.Restore(r)
	if action != RestoreWrite {
		return nil, action
	}
	var tree any
	if err := json.Unmarshal([]byte(content), &tree); err != nil {
		t.Fatalf("content = %s: %v", content, err)
	}
	return tree, action
}

func decoded(t *testing.T, content string) any {
	t.Helper()
	var tree any
	if err := json.Unmarshal([]byte(content), &tree); err != nil {
		t.Fatal(err)
	}
	return tree
}

func holds(values ...string) func(string) bool {
	return func(value string) bool { return slices.Contains(values, value) }
}

// An element of a list is found by its index, so a list that got shorter is
// written whole rather than left with a second copy of the login that moved.
func TestRestoreWritesAShorterListWhole(t *testing.T) {
	for name, tc := range map[string]struct {
		fields map[string]string
		doc    func(entries string) string
	}{
		"a root list": {
			fields: map[string]string{"*.id": "string", "*.value.key": "secret"},
			doc:    func(entries string) string { return `[` + entries + `]` },
		},
		"a list under a key": {
			fields: map[string]string{"version": "number", "credentials.*.id": "string", "credentials.*.value.key": "secret"},
			doc:    func(entries string) string { return `{"version":1,"credentials":[` + entries + `]}` },
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := Declaration{CredentialFiles: []string{"a.json"}, CredentialSettings: []Setting{{Path: "a.json", Format: "json", Fields: tc.fields}}}
			delivered := tc.doc(`{"id":"b","value":{"key":"sentinel-b"}}`)
			entries, err := d.CredentialEntries(File{Path: "a.json", Content: tc.doc(`{"id":"b","value":{"key":{"$secret":"B"}}}`)})
			if err != nil {
				t.Fatal(err)
			}
			got, action := restored(t, d, Restore{
				Path:      "a.json",
				Existing:  tc.doc(`{"id":"a","value":{"key":"sentinel-a"}},{"id":"b","value":{"key":"sentinel-b"}}`),
				Delivered: delivered, Entries: entries, LoggedIn: true,
				Current: holds("sentinel-b"), Stale: holds("sentinel-a"),
			})
			if action != RestoreWrite || !reflect.DeepEqual(got, decoded(t, delivered)) {
				t.Fatalf("restored = %v, %v; want %s", got, action, delivered)
			}
		})
	}
}

// A value the CLI derived from a login that is gone does not make the login
// the box's own.
func TestRestoreRemovesAnEntryDespiteItsDerivedValue(t *testing.T) {
	d := Declaration{CredentialFiles: []string{"a.json"}, CredentialSettings: []Setting{{
		Path: "a.json", Format: "json", Derived: []string{"copilot.access"},
		Fields: map[string]string{"*.access": "secret", "*.refresh": "secret"},
	}}}
	_, action := restored(t, d, Restore{
		Path:     "a.json",
		Existing: `{"copilot":{"access":"exchanged","refresh":"sentinel-a"}}`,
		Stale:    holds("sentinel-a"),
	})
	if action != RestoreRemove {
		t.Fatalf("action = %v, want the file removed", action)
	}
}

// A file is removed only when no secret is left in it, however deep.
func TestRestoreKeepsAFileThatStillHoldsANestedSecret(t *testing.T) {
	d := Declaration{CredentialFiles: []string{"a.json"}, CredentialSettings: []Setting{{
		Path: "a.json", Format: "json", Competing: []string{"tokens"},
		Fields: map[string]string{"api_key": "secret-or-null", "tokens.access_token": "secret"},
	}}}
	got, action := restored(t, d, Restore{
		Path:     "a.json",
		Existing: `{"api_key":"sentinel-a","tokens":{"access_token":"the box's own"}}`,
		Stale:    holds("sentinel-a"),
	})
	if want := decoded(t, `{"tokens":{"access_token":"the box's own"}}`); action != RestoreWrite || !reflect.DeepEqual(got, want) {
		t.Fatalf("restored = %v, %v; want %v", got, action, want)
	}
}

// A field the CLI would use instead is kept while it holds only current
// sentinels, which a sign-in or a launcher's import wrote, and goes once it
// holds anything else.
func TestRestoreKeepsACompetingFieldOfCurrentSentinels(t *testing.T) {
	d := Declaration{CredentialFiles: []string{"a.json"}, CredentialSettings: []Setting{{
		Path: "a.json", Format: "json", Competing: []string{"oauth"},
		Fields: map[string]string{"oauth.access": "secret", "oauth.refresh": "placeholder", "oauth.scope": "string"},
	}}}
	r := Restore{Path: "a.json", LoggedIn: true, Current: holds("current")}
	r.Existing = `{"oauth":{"access":"current","refresh":"placeholder","scope":"all"}}`
	if got, action := restored(t, d, r); action != RestoreKeep {
		t.Fatalf("restored = %v, %v; want it kept", got, action)
	}
	r.Existing = `{"oauth":{"access":"a real token","refresh":"placeholder"}}`
	if got, action := restored(t, d, r); action != RestoreWrite || !reflect.DeepEqual(got, map[string]any{}) {
		t.Fatalf("restored = %v, %v; want the field removed", got, action)
	}
}
