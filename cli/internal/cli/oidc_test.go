package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
