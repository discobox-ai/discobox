package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// A deny command sends the person's message as the deny route's body, from -m
// or --message-file, and no body at all without one, as before
// (ADR 26-12-04-993 §5).
func TestDenyCommandsSendTheMessage(t *testing.T) {
	file := filepath.Join(t.TempDir(), "why.txt")
	if err := os.WriteFile(file, []byte("too wide:\nask for read-only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		args []string
		path string
		want string
	}{
		"trust, -m":            {[]string{"trust", "request", "deny", "treq_0123456789abcdef", "-m", "use the proxy"}, "/projects/project-1/trust-requests/treq_0123456789abcdef/deny", `{"message":"use the proxy"}`},
		"trust, none":          {[]string{"trust", "request", "deny", "treq_0123456789abcdef"}, "/projects/project-1/trust-requests/treq_0123456789abcdef/deny", ``},
		"api access, file":     {[]string{"api-access", "deny", "apireq_1", "--message-file", file}, "/projects/project-1/api-access-requests/apireq_1/deny", `{"message":"too wide:\nask for read-only\n"}`},
		"api access, blank -m": {[]string{"api-access", "deny", "apireq_1", "-m", "  "}, "/projects/project-1/api-access-requests/apireq_1/deny", ``},
		"secret, --message":    {[]string{"secret", "request", "deny", "sreq_0123456789abcdef", "--message", "ask for one repo"}, "/projects/project-1/secret-requests/sreq_0123456789abcdef/deny", `{"message":"ask for one repo"}`},
	} {
		t.Run(name, func(t *testing.T) {
			var got string
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				// The read-back after a denial with a message; what it
				// finds is TestDenyWarnsWhenTheServerDidNotKeepTheMessage's.
				if r.Method == http.MethodGet && strings.HasSuffix(tc.path, "/deny") && r.URL.Path == strings.TrimSuffix(tc.path, "/deny") {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != tc.path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				body, _ := io.ReadAll(r.Body)
				got = string(body)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			runCLI(t, server.URL, tc.args...)
			if strings.TrimSpace(got) != tc.want {
				t.Fatalf("body = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDenyRefusesBothMessageFlags(t *testing.T) {
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--server", "http://127.0.0.1:1", "--project", "project-1", "trust", "request", "deny", "treq_0123456789abcdef", "-m", "a", "--message-file", "-"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "message") {
		t.Fatalf("both flags: %v", err)
	}
}

// A box waiting on its request is told the message it was denied with, its
// escape sequences escaped.
func TestDeniedErrorCarriesTheMessage(t *testing.T) {
	if got := deniedError("API access request apireq_1", "").Error(); got != "API access request apireq_1 was denied" {
		t.Fatalf("no message: %q", got)
	}
	got := deniedError("adoption request adopt_1", "box b leads it\n\x1b[2Jask its lead").Error()
	if !strings.Contains(got, "was denied, with this message") || !strings.Contains(got, "box b leads it\n") || strings.Contains(got, "\x1b") {
		t.Fatalf("with a message: %q", got)
	}
}

// A server from before denial messages denies and answers 204 without reading
// the body; the command says the message was not kept, after reading the
// request back, and the denial stands.
func TestDenyWarnsWhenTheServerDidNotKeepTheMessage(t *testing.T) {
	for name, kept := range map[string]bool{"older server": false, "current server": true} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/api-access-requests/apireq_1/deny":
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/api-access-requests/apireq_1":
					w.Header().Set("Content-Type", "application/json")
					message := ""
					if kept {
						message = `"message":"not for this project",`
					}
					_, _ = w.Write([]byte(`{"id":"apireq_1","projectId":"project-1","requesterSandboxId":"sbx_1","justification":"x","status":"denied",` + message +
						`"createdAt":"2026-12-04T00:00:00Z","updatedAt":"2026-12-04T00:00:00Z"}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			out := runCLI(t, server.URL, "api-access", "deny", "apireq_1", "-m", "not for this project")
			if warned := strings.Contains(out, "did not keep the message"); warned == kept {
				t.Fatalf("output = %q", out)
			}
		})
	}
}

// A read-back that fails after the denial succeeded answers that the message
// is unconfirmed, never as a failure to deny.
func TestAFailedReadBackLeavesTheDenialStanding(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	client, err := apiclientgen.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	err = checkDenyMessageKept(context.Background(), client, "project-1", deniedTrustRequest, "treq_1")
	if !errors.Is(err, tui.ErrDenyMessageUnconfirmed) || errors.Is(err, tui.ErrDenyMessageNotKept) {
		t.Fatalf("read-back failure = %v", err)
	}
}
