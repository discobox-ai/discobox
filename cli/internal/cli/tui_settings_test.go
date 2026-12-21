package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The settings form draws the name it opens on, and a name stored before the
// server checked names can hold a bidirectional override.
func TestSettingsOpenOnAnEscapedName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", `old\u202ebox`, "running")))
	}))
	defer server.Close()
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := (&apiDataSource{app: &App{serverURL: server.URL}, client: client, projectID: "project-1"}).BoxSettings(t.Context(), "sbx_1")
	if err != nil {
		t.Fatal(err)
	}
	if settings.Name != `old\u202ebox` {
		t.Fatalf("name = %q, want the override escaped", settings.Name)
	}
}
