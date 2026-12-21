package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	idpkg "github.com/discobox-ai/x/id"
)

// callerServer is a server whose one running discobox has an exec and an event
// from each kind of caller. It answers a caller filter as told, "" being one
// that ignores it, and refuses the peer listing, as it does a reader who is no
// admin. It counts the listings asked for names.
func callerServer(t *testing.T, sandboxID string, filters bool, asked *[]string, looked *int) *httptest.Server {
	t.Helper()
	const callers = `[
		{"kind":"user","id":"user_1","credential":"ssh-key:key_1","reason":"ssh"},
		{"kind":"user","id":"user_1","credential":"peer:peer_1","reason":"exec create"},
		{"kind":"sandbox","id":"sbx_named","user":"user_1","reason":"exec create"},
		{"kind":"sandbox","id":"sbx_purged","user":"user_1","reason":"exec create"},
		{"kind":"agent","reason":"service API"},
		{"kind":"server","reason":"rex reconnect"},
		null]`
	records := func(shape string) string {
		var out []string
		for i, caller := range strings.Split(strings.Trim(strings.TrimSpace(callers), "[]"), ",\n") {
			field := `"caller":` + strings.TrimSpace(caller) + `,`
			if strings.TrimSpace(caller) == "null" {
				field = ""
			}
			out = append(out, strings.NewReplacer("CALLER", field, "_N", fmt.Sprintf("_%d", i+1)).Replace(shape))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	return httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		filter := r.URL.Query().Get("caller")
		if r.URL.Query().Has("caller") {
			*asked = append(*asked, r.URL.Path[strings.LastIndex(r.URL.Path, "/"):]+"="+filter)
		}
		tail := ""
		if filters && filter != "" {
			tail = `,"callerFilter":"` + filter + `"`
		}
		var body string
		switch {
		case strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID+"/execs"):
			if tail != "" {
				tail += `,"unknownCallers":2`
			}
			body = `{"execs":` + records(`{"id":"ex_N","status":"running","command":["true"],"workdir":"/w","tty":false,CALLER"createdAt":"2026-12-21T00:00:00Z"}`) + tail + `}`
		case strings.HasSuffix(r.URL.Path, "/exec-events"):
			body = `{"events":` + records(`{"id":"evt_N","execId":"ex_1","type":"exec.started","message":"started",CALLER"createdAt":"2026-12-21T00:00:00Z"}`) + tail + `}`
		case strings.HasSuffix(r.URL.Path, "/ssh-keys"):
			*looked++
			body = `{"sshKeys":[{"id":"key_1","name":"laptop","fingerprint":"SHA256:x","projectId":"project-1","publicKey":"k","createdAt":"2026-12-21T00:00:00Z","updatedAt":"2026-12-21T00:00:00Z"}]}`
		case strings.HasSuffix(r.URL.Path, "/sandboxes"):
			body = `{"sandboxes":[` + testSandboxJSON("sbx_named", `build\u001b[2J box`, "2026-06-17T00:00:00Z", "2026-06-17T00:00:01Z") + `]}`
		default:
			w.WriteHeader(http.StatusForbidden)
			body = `{"title":"Forbidden","status":403,"detail":"no"}`
		}
		_, _ = w.Write([]byte(body))
	}))
}

func runCallerCommand(t *testing.T, server *httptest.Server, args ...string) (string, string, error) {
	t.Helper()
	stdout, stderr := new(strings.Builder), new(strings.Builder)
	cmd := NewRootCommand()
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1", "admin"}, args...))
	err := cmd.ExecuteContext(t.Context())
	return stdout.String(), stderr.String(), err
}

// The exec listing and the exec trail say who caused each record: by ID, with
// the name of what the reader may list, and with the ID alone where a lookup is
// refused or finds nothing. A deleted discobox shows whom it acted for, and a
// record that names nobody is unknown, never the agent's.
func TestExecsShowWhoStartedThem(t *testing.T) {
	sandboxID, err := idpkg.New(idpkg.PrefixSandbox)
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	var looked int
	server := callerServer(t, sandboxID, true, &asked, &looked)
	defer server.Close()
	for _, args := range [][]string{{"exec", "ls", sandboxID}, {"audit", "execs", sandboxID}} {
		stdout, stderr, err := runCallerCommand(t, server, args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, stderr)
		}
		for _, want := range []string{
			"user user_1 via ssh-key:key_1 (laptop) (ssh)", "user user_1 via peer:peer_1 (exec create)", "sandbox sbx_named (build", "sandbox sbx_purged for user_1 (exec create)",
			"agent (service API)", "server (rex reconnect)", "  unknown  ",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("%v does not show %q:\n%s", args, want, stdout)
			}
		}
		if strings.Contains(stdout, "\x1b") {
			t.Errorf("%v wrote a discobox's name as it is: %q", args, stdout)
		}
	}
	timeline, stderr, err := runCallerCommand(t, server, "audit", "ls", sandboxID, "--source", "execs")
	if err != nil || !strings.Contains(timeline, "agent (service API): ex_1 started") || strings.Contains(timeline, "unknown") {
		t.Errorf("timeline (%v, %s):\n%s", err, stderr, timeline)
	}
	looked = 0
	for _, args := range [][]string{{"audit", "ls", sandboxID, "--source", "execs", "-o", "json"}, {"audit", "ls", sandboxID, "--source", "execs", "-q"}, {"audit", "execs", sandboxID, "-o", "json"}} {
		if _, stderr, err := runCallerCommand(t, server, args...); err != nil || looked != 0 {
			t.Errorf("%v looked up %d listings of names it does not show (%v, %s)", args, looked, err, stderr)
		}
	}
	if len(asked) != 0 {
		t.Errorf("an unfiltered read asked for a caller: %v", asked)
	}
}

// --caller is the server's to apply, and an answer that does not say it was
// applied is refused: a discobox's agent too old to know the filter answers
// with everybody's.
func TestExecsAreFilteredByCallerOrRefused(t *testing.T) {
	sandboxID, err := idpkg.New(idpkg.PrefixSandbox)
	if err != nil {
		t.Fatal(err)
	}
	for _, filters := range []bool{true, false} {
		var asked []string
		server := callerServer(t, sandboxID, filters, &asked, new(int))
		for _, args := range [][]string{
			{"exec", "ls", sandboxID}, {"exec", "ls", sandboxID, "-o", "json"}, {"exec", "ls", sandboxID, "-q"},
			{"audit", "execs", sandboxID}, {"audit", "execs", sandboxID, "-o", "json"}, {"audit", "execs", sandboxID, "--follow"},
		} {
			if filters && args[len(args)-1] == "--follow" {
				continue
			}
			stdout, stderr, err := runCallerCommand(t, server, append(args, "--caller", "ssh-key:key_1")...)
			if !filters {
				if err == nil || !strings.Contains(err.Error(), "too old to filter by caller") || strings.Contains(stdout, "_1") {
					t.Errorf("%v showed an unfiltered answer (%v):\n%s", args, err, stdout)
				}
				continue
			}
			if err != nil {
				t.Errorf("%v: %v", args, err)
			}
			if args[len(args)-1] == "json" && !strings.Contains(stdout, `"callerFilter": "ssh-key:key_1"`) {
				t.Errorf("%v does not name its filter:\n%s", args, stdout)
			}
			if args[0] == "exec" && len(args) == 3 && !strings.Contains(stderr, "2 execs have no recorded caller") {
				t.Errorf("%v does not say what it could not judge: %q", args, stderr)
			}
		}
		if len(asked) == 0 {
			t.Error("the filter was never sent")
		}
		for _, sent := range asked {
			if !strings.HasSuffix(sent, "=ssh-key:key_1") {
				t.Errorf("sent %q", sent)
			}
		}
		asked = nil
		for _, args := range [][]string{{"exec", "ls", sandboxID, "--caller", ""}, {"audit", "execs", sandboxID, "--caller", " "}} {
			if _, _, err := runCallerCommand(t, server, args...); err == nil || !strings.Contains(err.Error(), "--caller needs a value") {
				t.Errorf("%q: %v", args, err)
			}
		}
		server.Close()
	}
}

// A filter that finds nothing is an empty list, not a null a script has to
// allow for.
func TestAFilterThatFindsNothingIsAnEmptyList(t *testing.T) {
	sandboxID, err := idpkg.New(idpkg.PrefixSandbox)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"execs":[],"callerFilter":"user_2","unknownCallers":0}`))
	}))
	defer server.Close()
	stdout, stderr, err := runCallerCommand(t, server, "exec", "ls", sandboxID, "--caller", "user_2", "-o", "json")
	if err != nil || !strings.Contains(stdout, `"execs": []`) {
		t.Errorf("%v %s\n%s", err, stderr, stdout)
	}
}
