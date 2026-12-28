package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/internal/hostid"
)

// protectTestServer serves rmTestServer's listing, records each protect and
// unprotect as "verb id", and refuses the unprotect of rmAPIID with a 403, as
// the server refuses one from a caller that is not a person.
func protectTestServer(t *testing.T, calls *[]string) *httptest.Server {
	t.Helper()
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	listing := namedSandboxJSON(rmDocsID, "docs", "Fixing the flaky test", "present") + `,` +
		namedSandboxJSON(rmAPIID, "api", "api", "present")
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api")
		const collection = "/projects/project-1/sandboxes"
		switch {
		case r.Method == http.MethodGet && path == collection:
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"sandboxes":[` + listing + `]}`))
		case r.Method == http.MethodPost && strings.HasPrefix(path, collection+"/"):
			id, verb, _ := strings.Cut(strings.TrimPrefix(path, collection+"/"), "/")
			*calls = append(*calls, verb+" "+id)
			if verb == "unprotect" && id == rmAPIID {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"status":403,"title":"Forbidden","detail":"refused for this test"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// protect takes each argument as rm does, the NAME the listing prints or an
// ID, and posts a protect for each.
func TestProtectCommandProtectsEveryArgument(t *testing.T) {
	var calls []string
	server := protectTestServer(t, &calls)
	out, _, err := runRM(t, server.URL, "protect", "Fixing the flaky test", "sbx_2f7p")
	if err != nil {
		t.Fatalf("execute protect: %v", err)
	}
	if got, want := strings.Join(calls, ","), "protect "+rmDocsID+",protect "+rmAPIID; got != want {
		t.Fatalf("calls = %q, want %q", got, want)
	}
	if got, want := out, rmDocsID+" protected\n"+rmAPIID+" protected\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

// unprotect reports each argument on its own: one the server refuses fails
// with the server's reason, and the rest are still cleared.
func TestUnprotectCommandReportsARefusal(t *testing.T) {
	var calls []string
	server := protectTestServer(t, &calls)
	out, errOut, err := runRM(t, server.URL, "unprotect", "api", "docs")
	if err == nil {
		t.Fatal("unprotect succeeded with a refused argument")
	}
	if got, want := strings.Join(calls, ","), "unprotect "+rmAPIID+",unprotect "+rmDocsID; got != want {
		t.Fatalf("calls = %q, want %q", got, want)
	}
	if got, want := out, rmDocsID+" unprotected\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if !strings.Contains(errOut, "refused for this test") {
		t.Fatalf("stderr = %q, want the server's refusal", errOut)
	}
}
