package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
)

func TestAPITokenFileIsReadForEachRequest(t *testing.T) {
	observed := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "token")
	app := &App{serverURL: server.URL, token: "fallback", tokenFile: path}
	base, client, err := app.httpClientWithAutoStart(false)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, token := range []string{"first", "rotated"} {
		if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if got := <-observed; got != "Bearer "+token {
			t.Fatalf("request %d used %q", i+1, got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if response, err := client.Do(req); err == nil {
		response.Body.Close()
		t.Fatal("a missing configured token file must fail the request")
	}
}

func TestExplicitTokenOverridesEnvironmentTokenFile(t *testing.T) {
	t.Setenv("DISCOBOX_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer explicit" {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()
	cmd := NewRootCommand()
	cmd.SetArgs([]string{"--server", server.URL, "--token", "explicit", "admin", "oidc", "issuer", "ls"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
}

func TestDynamicProviderTokenFlags(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rootFile     bool
		args         []string
		wantFile     string
		wantConflict bool
	}{
		{name: "explicit token overrides environment file", args: []string{"--token", "explicit"}},
		{name: "explicit token conflicts with file", args: []string{"--token=explicit", "--token-file", "explicit-file"}, wantConflict: true},
		{name: "explicit token conflicts with root file flag", rootFile: true, args: []string{"--token=explicit"}, wantConflict: true},
		{name: "explicit file overrides environment file", args: []string{"--token-file=explicit-file"}, wantFile: "explicit-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &App{token: "env-token", tokenFile: "env-file"}
			cmd := &cobra.Command{}
			flags := cmd.PersistentFlags()
			flags.StringVar(&app.tokenFile, "token-file", app.tokenFile, "")
			if tc.rootFile {
				if err := flags.Set("token-file", "root-file"); err != nil {
					t.Fatal(err)
				}
			}
			args, err := app.consumeProviderCreateGlobalFlags(cmd, append(append([]string(nil), tc.args...), "provider"))
			if (err != nil) != tc.wantConflict {
				t.Fatalf("credential selection error = %v, want conflict %v", err, tc.wantConflict)
			}
			if !tc.wantConflict && (app.tokenFile != tc.wantFile || len(args) != 1 || args[0] != "provider") {
				t.Fatalf("token file = %q, args = %v", app.tokenFile, args)
			}
		})
	}
}
