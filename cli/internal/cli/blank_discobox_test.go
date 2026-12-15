package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/internal/hostid"
)

// blankDiscoboxServer lists one discobox and records every other request, so a
// command that took a blank DISCOBOX for none, and acted on the only box, is
// seen doing so.
func blankDiscoboxServer(t *testing.T, acted *[]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method == http.MethodGet && strings.TrimPrefix(r.URL.Path, "/api") == "/projects/project-1/sandboxes" {
			_, _ = w.Write([]byte(`{"sandboxes":[` + namedSandboxJSON("sbx_9qk5n25t2hh2rv00", "only", "only", "present") + `]}`))
			return
		}
		*acted = append(*acted, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return server
}

// A DISCOBOX given blank is an argument that names nothing, so every command
// refuses it, required DISCOBOX or optional: it is never taken for no argument,
// whose pick needs no answer with one box listed, so `"$BOX"` with BOX unset
// would act on whatever box is there.
func TestABlankDiscoboxIsRefused(t *testing.T) {
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	var acted []string
	server := blankDiscoboxServer(t, &acted)

	for _, blank := range []string{"", "  "} {
		for _, args := range [][]string{
			// Required DISCOBOX.
			{"adopt", blank, "--reason", "r"},
			{"release", blank},
			{"send", blank, "x"},
			{"send-key", blank, "Enter"},
			{"capture", blank},
			{"wait", blank, "--until", "idle"},
			{"admin", "box", "get", blank},
			{"admin", "box", "update", blank},
			{"admin", "box", "stop", blank},
			{"admin", "box", "export", blank},
			{"admin", "box", "transfer", blank, "--to", "https://lab.invalid"},
			{"admin", "box", "reprovision", blank},
			{"admin", "box", "resources", blank},
			{"admin", "harness", "changes", blank},
			{"admin", "harness", "discard", blank, "candidate"},
			{"admin", "audit", "get", blank, "http_1"},
			{"admin", "exec", "logs", blank, "ex_1"},
			{"admin", "service", "restart", blank, "web"},
			{"admin", "service", "stop", blank, "web"},
			{"admin", "service", "logs", blank, "web"},
			{"admin", "terminal", "screen", blank, "term_1"},
			{"admin", "terminal", "input", blank, "term_1", "x"},
			{"admin", "terminal", "wait", blank, "term_1", "--exit"},
			{"admin", "terminal", "attach", blank, "term_1"},
			{"admin", "terminal", "logs", blank, "term_1"},
			{"admin", "terminal", "rm", blank, "term_1"},
			// Optional [DISCOBOX], given.
			{"attach", blank},
			{"push", blank},
			{"push", blank, "--skills", ".", "--skills-source", "local"},
			{"push", blank, "--source", "primary", "--reset"},
			{"pull", blank},
			{"proxy", blank},
			{"exec", blank, "--", "true"},
			{"tools", "git", blank, "--", "status"},
			{"admin", "exec", "ls", blank},
			{"admin", "exec", "create", blank, "--", "true"},
			{"admin", "service", "ls", blank},
			{"admin", "terminal", "ls", blank},
			{"admin", "terminal", "create", blank},
			{"admin", "audit", "ls", blank},
			{"admin", "audit", "hooks", blank},
			{"admin", "audit", "execs", blank},
			{"secret", "bind", "github", blank},
			{"secret", "unbind", "github", blank},
			{"secret", "bound", blank},
		} {
			acted = nil
			_, _, err := runRM(t, server.URL, args...)
			if err == nil || !strings.Contains(err.Error(), "DISCOBOX is blank") {
				t.Errorf("%q: err = %v, want DISCOBOX is blank (acted on: %v)", strings.Join(args, " "), err, acted)
			}
		}
	}
}

// A binding's [DISCOBOX] given blank is still given, so beside a flag that
// names a wider scope it is two targets, refused, and never the flag's scope
// alone.
func TestABlankBindingDiscoboxIsNotTheWiderScope(t *testing.T) {
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	var acted []string
	server := blankDiscoboxServer(t, &acted)

	for _, blank := range []string{"", "  "} {
		for _, args := range [][]string{
			{"secret", "bind", "github", blank, "--project-wide"},
			{"secret", "bind", "github", blank, "--harness", "claude-code"},
			{"secret", "unbind", "github", blank, "--project-wide"},
			{"secret", "bound", blank, "--project-wide"},
		} {
			acted = nil
			_, _, err := runRM(t, server.URL, args...)
			if err == nil || !strings.Contains(err.Error(), "name one of") || len(acted) > 0 {
				t.Errorf("%q: err = %v, acted on %v; want it refused as two targets", strings.Join(args, " "), err, acted)
			}
		}
	}
}

// No DISCOBOX at all is still the pick: with one box listed, a `[DISCOBOX]`
// form acts on it.
func TestNoDiscoboxPicksTheOnlyOne(t *testing.T) {
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	var acted []string
	server := blankDiscoboxServer(t, &acted)

	for _, args := range [][]string{
		{"admin", "service", "ls"},
		{"exec", "--", "true"},
	} {
		acted = nil
		_, _, err := runRM(t, server.URL, args...)
		if err != nil && strings.Contains(err.Error(), "DISCOBOX is blank") {
			t.Errorf("%q: err = %v, want the only discobox picked", strings.Join(args, " "), err)
		}
		if len(acted) == 0 || !strings.Contains(acted[0], "sbx_9qk5n25t2hh2rv00") {
			t.Errorf("%q: acted on %v, want the only discobox", strings.Join(args, " "), acted)
		}
	}
}

// A pool given blank on `admin pool console` names no pool either, and is
// never taken for the project's default pool.
func TestABlankPoolIsRefusedByPoolConsole(t *testing.T) {
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	var acted []string
	server := blankDiscoboxServer(t, &acted)

	for _, blank := range []string{"", "  "} {
		acted = nil
		_, _, err := runRM(t, server.URL, "admin", "pool", "console", blank, "docker", "ps")
		if err == nil || !strings.Contains(err.Error(), "pool ID is required") {
			t.Errorf("pool console %q: err = %v, want the blank pool refused (acted on: %v)", blank, err, acted)
		}
	}
}
