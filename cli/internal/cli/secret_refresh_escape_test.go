package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A refresh command is what a person reads before running it here, so every
// place that prints one shows its control characters rather than sending them
// to the terminal. An erase-line and a carriage return would hide the words
// before them. The sentinel format beside it is a person's text too.
func TestARefreshCommandIsPrintedEscaped(t *testing.T) {
	//nolint:gosec // G101: a test fixture naming a command, not a credential.
	const secret = `{"id":"secret-1","projectId":"project-1","name":"github","type":"token","maxBindingTTLSeconds":3600,"ttlSeconds":300,"format":"x\u001b[2K{alnum:36}","formatSet":true,"oauth":{"tokenUrl":"https://example.com/\u001b[2K","clientId":"c\u001b[2K","scopes":["s\u001b[2K"],"subscriptionType":"p\u001b[2K"},"refreshCommand":["discobox-no-such-program","hidden\u001b[2K\rgh auth token","a\u009b\u202eb"],"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/secrets") {
			_, _ = w.Write([]byte(`{"secrets":[` + secret + `]}`))
			return
		}
		_, _ = w.Write([]byte(secret))
	}))
	t.Cleanup(server.Close)

	for name, args := range map[string][]string{
		"refresh":       {"secret", "refresh", "github"},
		"refresh --run": {"secret", "refresh", "github", "--run"},
		"get":           {"secret", "get", "github"},
		"get as JSON":   {"secret", "get", "github", "-o", "json"},
		"list as JSON":  {"secret", "ls", "-o", "json"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := NewRootCommand()
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1"}, args...))
			printed := ""
			if err := cmd.Execute(); err != nil {
				printed = err.Error()
			}
			printed += out.String()
			want := `hidden\x1b[2K\rgh auth token`
			if strings.HasSuffix(name, "JSON") {
				want = `hidden\u001b[2K\rgh auth token`
			}
			if strings.ContainsAny(printed, "\x1b\r\u009b\u202e") || !strings.Contains(printed, want) {
				t.Errorf("printed %q, want the command with its escapes visible", printed)
			}
		})
	}
}

// A create the server would refuse is refused before its command runs, which
// would lose the value the command printed.
func TestCreateRefusesBeforeRunningTheCommand(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("%s %s was sent", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"hidden character in the command": {[]string{"--refresh-command", "discobox-no-such-program 'a\nb'"}, "control or invisible"},
		"hidden character in the format":  {[]string{"--refresh-command", "discobox-no-such-program", "--format", "x\u202e{alnum:36}"}, "control or invisible"},
		"an oauth secret":                 {[]string{"--refresh-command", "discobox-no-such-program", "--type", "oauth"}, "for a token secret"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := NewRootCommand()
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1", "secret", "create", "--name", "github", "--route", "github.com"}, tc.args...))
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want a refusal", err)
			}
			if strings.Contains(out.String(), "running ") {
				t.Errorf("the command ran: %s", out.String())
			}
		})
	}
}
