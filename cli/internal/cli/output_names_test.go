package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// A name stored before the server refused control characters is escaped where
// a listing or a single resource prints it.
func TestStoredNamesArePrintedEscaped(t *testing.T) {
	const bad = "Bad\x1b[31mName"
	app := &App{}
	provider := apimodel.SandboxProviderInstance{ID: "prov_1", Name: bad, Type: "docker"}
	key := apimodel.SSHKey{ID: "key_1", Name: apiclientgen.NewOptString(bad), Comment: apiclientgen.NewOptString(bad)}
	peer := apimodel.Peer{ID: "peer_1", Name: apiclientgen.NewOptString(bad)}
	for what, write := range map[string]func(*cobra.Command) error{
		"provider ls": func(c *cobra.Command) error {
			return app.writeProviders(c, []apimodel.SandboxProviderInstance{provider})
		},
		"provider":   func(c *cobra.Command) error { return app.writeProvider(c, &provider) },
		"ssh-key ls": func(c *cobra.Command) error { return app.writeSSHKeys(c, []apimodel.SSHKey{key}) },
		"ssh-key":    func(c *cobra.Command) error { return app.writeSSHKey(c, &key) },
		"peer ls":    func(c *cobra.Command) error { return app.writePeers(c, []apimodel.Peer{peer}) },
	} {
		t.Run(what, func(t *testing.T) {
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := write(cmd); err != nil {
				t.Fatal(err)
			}
			if strings.ContainsRune(out.String(), '\x1b') {
				t.Fatalf("printed a raw escape: %q", out.String())
			}
		})
	}
}

// A provider's config is another person's text too, and JSON may hold a C1
// control or a bidirectional override unescaped.
func TestProviderConfigIsPrintedEscaped(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	provider := apimodel.SandboxProviderInstance{ID: "prov_1", Name: "docker", Config: []byte("{\"network\":\"a\u009b31m\u202eb\"}")}
	if err := (&App{}).writeProvider(cmd, &provider); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(out.String(), "\u009b\u202e") || !strings.Contains(out.String(), "31m") {
		t.Fatalf("printed %q, want the config with its control characters as escapes", out.String())
	}
}

// A saved OAuth credential's scopes and plan are what the box it was saved from
// wrote, and the rest of a secret's text is another person's.
func TestSecretFieldsArePrintedEscaped(t *testing.T) {
	const bad = "a\x1b[31mb"
	secret := apimodel.Secret{ID: "sec_1", Name: "login", Type: "oauth"}
	secret.OAuth = apiclientgen.NewOptSecretOAuth(apiclientgen.SecretOAuth{
		TokenUrl: apiclientgen.NewOptString(bad), ClientId: apiclientgen.NewOptString(bad),
		Scopes: apiclientgen.NewOptNilStringArray([]string{bad}), SubscriptionType: apiclientgen.NewOptString(bad),
	})
	secret.Format = apiclientgen.NewOptString(bad)
	secret.RefreshCommand = apiclientgen.NewOptNilStringArray([]string{bad})
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := (&App{}).writeSecret(cmd, &secret); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(out.String(), '\x1b') || strings.Count(out.String(), "31m") != 6 {
		t.Fatalf("printed %q, want all six fields escaped", out.String())
	}
}

// JSON carries the stored name exactly, with every rune a terminal acts on
// written as an escape: Go's encoder leaves C1 controls and bidirectional
// overrides raw.
func TestStoredNamesInJSONAreEscaped(t *testing.T) {
	const bad = "Bad\u009b31m\u202eName"
	app := &App{output: "json"}
	provider := apimodel.SandboxProviderInstance{ID: "prov_1", Name: bad, Type: "docker"}
	key := apimodel.SSHKey{ID: "key_1", Name: apiclientgen.NewOptString(bad)}
	peer := apimodel.Peer{ID: "peer_1", Name: apiclientgen.NewOptString(bad)}
	for what, write := range map[string]func(*cobra.Command) error{
		"provider ls": func(c *cobra.Command) error {
			return app.writeProviders(c, []apimodel.SandboxProviderInstance{provider})
		},
		"provider":   func(c *cobra.Command) error { return app.writeProvider(c, &provider) },
		"ssh-key ls": func(c *cobra.Command) error { return app.writeSSHKeys(c, []apimodel.SSHKey{key}) },
		"ssh-key":    func(c *cobra.Command) error { return app.writeSSHKey(c, &key) },
		"peer ls":    func(c *cobra.Command) error { return app.writePeers(c, []apimodel.Peer{peer}) },
		"peer":       func(c *cobra.Command) error { return app.writePeer(c, &peer) },
	} {
		t.Run(what, func(t *testing.T) {
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := write(cmd); err != nil {
				t.Fatal(err)
			}
			if strings.ContainsAny(out.String(), "\u009b\u202e") || !strings.Contains(out.String(), `\u009b`) {
				t.Fatalf("printed %q, want the name's control characters as escapes", out.String())
			}
		})
	}
}

// A discobox's handle is escaped wherever the CLI and the console say it.
func TestStoredHandleIsEscapedWhereItIsSaid(t *testing.T) {
	const escaped = `Bad\x1b[31mName`
	sandbox := apimodel.Sandbox{ID: "sbx_1"}
	sandbox.Config.Name = "Bad\x1b[31mName"
	for what, got := range map[string]string{
		"message label":  sandboxLabel(&sandbox),
		"console handle": toTUISandbox(sandbox, "host_1").ConfigName,
		"picker title":   sandboxPickerItem(sandbox, "host_1").title,
	} {
		if got != escaped {
			t.Errorf("%s = %q, want %q", what, got, escaped)
		}
	}
	if name := exportDefaultFileName(&sandbox); strings.ContainsRune(name, '\x1b') {
		t.Errorf("export file name = %q, want no raw escape", name)
	}
}

// The console draws the same OAuth fields on a secret's card.
func TestConsoleSecretOAuthFieldsAreEscaped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"secrets":[{"id":"sec_1","projectId":"project-1","name":"login","type":"oauth","anonymous":false,"maxBindingTTLSeconds":0,"formatSet":false,
			"createdAt":"2026-12-21T00:00:00Z","updatedAt":"2026-12-21T00:00:00Z",
			"oauth":{"tokenUrl":"a\u001b[31mb","clientId":"a\u001b[31mb","scopes":["a\u001b[31mb"],"subscriptionType":"a\u001b[31mb","refreshable":true}}]}`))
	}))
	defer server.Close()
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := (&apiDataSource{app: &App{serverURL: server.URL}, client: client, projectID: "project-1"}).Secrets(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	const want = `a\x1b[31mb`
	if len(secrets) != 1 || secrets[0].OAuth == nil {
		t.Fatalf("secrets = %+v, want the one login", secrets)
	}
	oauth := secrets[0].OAuth
	if oauth.TokenURL != want || oauth.ClientID != want || oauth.SubscriptionType != want || len(oauth.Scopes) != 1 || oauth.Scopes[0] != want {
		t.Fatalf("oauth = %+v, want each field %q", oauth, want)
	}
	// The card saves what is stored, so it is carried beside the shown text.
	const raw = "a\x1b[31mb"
	if stored := oauth.Stored; stored.TokenURL != raw || stored.ClientID != raw || len(stored.Scopes) != 1 || stored.Scopes[0] != raw {
		t.Fatalf("stored = %+v, want each field %q", stored, raw)
	}
}
