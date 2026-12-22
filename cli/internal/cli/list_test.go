package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/internal/hostid"
)

// A directory's discoboxes are filed under its repository root, so ls from a
// subdirectory lists what was cut from the repository.
func TestSourceRootIsTheRepositoryRootForASubdirectory(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	subdir := filepath.Join(repo, "nested", "work")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(subdir)

	root, err := sandboxcreate.SourceRoot(context.Background(), ".")
	if err != nil {
		t.Fatalf("SourceRoot: %v", err)
	}
	if root != repo {
		t.Fatalf("source root = %q, want repo root %q", root, repo)
	}
}

// A remote source is filed under its URL, as the create request carries it —
// with the ref dropped, since every ref of a repository is one place (ADR
// 0111).
func TestSourceRootForARemoteSourceIsItsURL(t *testing.T) {
	root, err := sandboxcreate.SourceRoot(context.Background(), "https://github.com/discobox-ai/discobox.git@main")
	if err != nil {
		t.Fatalf("SourceRoot: %v", err)
	}
	if want := "https://github.com/discobox-ai/discobox.git"; root != want {
		t.Fatalf("source root = %q, want %q", root, want)
	}
}

// Outside a repository the directory itself is the place, so listing still
// works there rather than failing.
func TestSourceRootOutsideARepositoryIsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	root, err := sandboxcreate.SourceRoot(context.Background(), ".")
	if err != nil {
		t.Fatalf("SourceRoot outside a git repository: %v", err)
	}
	// t.TempDir may hand back a symlinked path; compare what the OS resolves.
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("source root = %q, want %q", got, want)
	}
}

// A repository URL has no directory on this machine, so the launcher's own —
// where its prompt draft is kept — is the working directory's repository root.
func TestLocalProjectDirectoryForARemoteSourceIsTheWorkingDirectory(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	t.Chdir(repo)

	dir, err := sandboxcreate.LocalProjectDirectory(context.Background(), "https://github.com/discobox-ai/discobox.git@main")
	if err != nil {
		t.Fatalf("LocalProjectDirectory: %v", err)
	}
	if dir != repo {
		t.Fatalf("local project directory = %q, want working directory repo root %q", dir, repo)
	}
}

// ls lists every discobox in the project, whatever it was cut from: no origin
// key is sent, and the directory it runs in does not narrow it (ADR
// 26-10-10-954). The commands that take a discobox by name
// list the same way, so a name is matched against everything ls shows.
func TestListingsAreNotScopedToADirectory(t *testing.T) {
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(newRunSourceTestRepo(t))

	for _, args := range [][]string{{"ls"}, {"ls", "--tag", "wip"}, {"rm", "no-such-name"}, {"stop", "no-such-name"}, {"tag", "no-such-name", "wip"}, {"rename", "no-such-name", "other"}} {
		if got := listedOriginKeys(t, args...); len(got) != 0 {
			t.Fatalf("%v: originKey query = %q, want none", args, got)
		}
	}
}

// --source is the SOURCE column's text matched exactly: a directory, a URL, or
// "-" for the discoboxes with no source. A prefix, a trailing slash, or the
// URL without its .git is another string and matches nothing.
func TestListCommandSourceMatchesTheSourceColumnExactly(t *testing.T) {
	row := func(id, source string) string {
		return fmt.Sprintf(`{"id":%q,"projectId":"project-1","createdByUserId":"user-1","displayName":%q,`+
			`"config":{"name":%q,"image":""%s},"runtime":%s,`+
			`"createdAt":"2026-08-19T00:00:00Z","updatedAt":"2026-08-19T00:00:01Z"}`, id, id, id, source, runningRuntime)
	}
	listing := `{"sandboxes":[` + strings.Join([]string{
		row("sbx_dir", `,"source":{"kind":"git","localDirectory":"/home/me/src/api"}`),
		row("sbx_url", `,"source":{"kind":"git","url":"https://github.com/acme/api.git"}`),
		row("sbx_none", ""),
	}, ",") + `]}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if keys := r.URL.Query()["originKey"]; len(keys) != 0 {
			t.Errorf("originKey query = %q, want none", keys)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(listing))
	}))
	defer server.Close()

	for source, want := range map[string]string{
		"/home/me/src/api":                "sbx_dir",
		"https://github.com/acme/api.git": "sbx_url",
		"-":                               "sbx_none",
		"/home/me/src/api/":               "",
		"/home/me/src":                    "",
		"https://github.com/acme/api":     "",
	} {
		cmd := NewRootCommand()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(new(strings.Builder))
		cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "ls", "-q", "--source", source})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("ls --source %s: %v", source, err)
		}
		if got := strings.TrimSpace(out.String()); got != want {
			t.Fatalf("ls --source %s listed %q, want %q", source, got, want)
		}
	}
}

// A source a discobox wrote is printed escaped, so an escape sequence in it
// is shown rather than obeyed, and --source matches the escaped text the
// column shows.
func TestListCommandEscapesTheSourceColumn(t *testing.T) {
	listing := `{"sandboxes":[{"id":"sbx_esc","projectId":"project-1","createdByUserId":"user-1","displayName":"esc",` +
		`"config":{"name":"esc","image":"","source":{"kind":"git","localDirectory":"/home/me/\u001b[2Jx"}},"runtime":` + runningRuntime + `,` +
		`"createdAt":"2026-08-19T00:00:00Z","updatedAt":"2026-08-19T00:00:01Z"}]}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(listing))
	}))
	defer server.Close()

	run := func(args ...string) string {
		t.Helper()
		cmd := NewRootCommand()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(new(strings.Builder))
		cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1", "ls"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("ls %v: %v", args, err)
		}
		return out.String()
	}
	table := run()
	if strings.Contains(table, "\x1b") {
		t.Fatalf("ls printed a raw escape:\n%q", table)
	}
	if !strings.Contains(table, `/home/me/\x1b[2Jx`) {
		t.Fatalf("ls = %q, want the escape shown as text", table)
	}
	if got := strings.TrimSpace(run("-q", "--source", `/home/me/\x1b[2Jx`)); got != "sbx_esc" {
		t.Fatalf("ls --source with the printed text listed %q, want sbx_esc", got)
	}
}

// An empty --source is refused rather than read as no filter, which would list
// everything for somebody who asked for one place.
func TestListCommandRefusesAnEmptySource(t *testing.T) {
	cmd := NewRootCommand()
	cmd.SetOut(new(strings.Builder))
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", "http://127.0.0.1:1", "--project", "project-1", "ls", "--source", ""})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--source") {
		t.Fatalf("ls --source '' error = %v, want it refused", err)
	}
}

// listedOriginKeys runs args, a command and its flags, against a server that
// records the origin keys its listing asked for. The command may fail: only
// what it asked is read.
func listedOriginKeys(t *testing.T, args ...string) []string {
	t.Helper()
	var got []string
	listed := false
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects/project-1/sandboxes" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		listed = true
		got = append(got, r.URL.Query()["originKey"]...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sandboxes":[]}`))
	}))
	defer server.Close()

	cmd := NewRootCommand()
	cmd.SetOut(new(strings.Builder))
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1"}, args...))
	_ = cmd.Execute()
	if !listed {
		t.Fatalf("%v listed nothing", args)
	}
	return got
}

// An archived discobox is left out of the plain listing, as the getting
// started guide says and the console does by default.
func TestListCommandLeavesOutArchivedDiscoboxes(t *testing.T) {
	const archivedRuntime = `{"state":"ready","desiredState":"archived","displayState":"archived","runtimeState":"stopped","generation":1,"observedGeneration":1}`
	row := func(id, runtime string) string {
		return fmt.Sprintf(`{"id":%q,"projectId":"project-1","createdByUserId":"user-1","displayName":%q,`+
			`"config":{"name":%q,"image":""},"runtime":%s,`+
			`"createdAt":"2026-08-19T00:00:00Z","updatedAt":"2026-08-19T00:00:01Z"}`, id, id, id, runtime)
	}
	listing := `{"sandboxes":[` + row("sbx_live", runningRuntime) + "," + row("sbx_gone", archivedRuntime) + `]}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(listing))
	}))
	defer server.Close()

	cmd := NewRootCommand()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "ls", "-q"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("ls: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "sbx_live" {
		t.Fatalf("ls listed %q, want only sbx_live", got)
	}
}

// --archived lists the archived discoboxes beside the rest, one still being
// archived among them, in every output: JSON is narrowed the same as the table.
// One whose archive failed displays error, and is listed either way, as the
// console lists it. The plain -q case is TestListCommandLeavesOutArchivedDiscoboxes.
func TestListCommandArchivedListsTheArchivedToo(t *testing.T) {
	const archivedRuntime = `{"state":"ready","desiredState":"archived","displayState":"archived","runtimeState":"stopped","generation":1,"observedGeneration":1}`
	const archivingRuntime = `{"state":"ready","desiredState":"archived","displayState":"archiving","runtimeState":"running","generation":2,"observedGeneration":1}`
	const failedArchiveRuntime = `{"state":"failed","desiredState":"archived","displayState":"error","runtimeState":"stopped","generation":2,"observedGeneration":1}`
	row := func(id, runtime string) string {
		return fmt.Sprintf(`{"id":%q,"projectId":"project-1","createdByUserId":"user-1","displayName":%q,`+
			`"config":{"name":%q,"image":""},"runtime":%s,`+
			`"createdAt":"2026-08-19T00:00:00Z","updatedAt":"2026-08-19T00:00:01Z"}`, id, id, id, runtime)
	}
	listing := `{"sandboxes":[` + row("sbx_live", runningRuntime) + "," + row("sbx_gone", archivedRuntime) + "," + row("sbx_going", archivingRuntime) + "," + row("sbx_stuck", failedArchiveRuntime) + `]}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(listing))
	}))
	defer server.Close()

	for _, tc := range []struct {
		args []string
		want []string
		gone []string
	}{
		{args: []string{"ls", "-q", "--archived"}, want: []string{"sbx_live", "sbx_stuck", "sbx_gone", "sbx_going"}},
		{args: []string{"ls", "-o", "json"}, want: []string{"sbx_live", "sbx_stuck"}, gone: []string{"sbx_gone", "sbx_going"}},
		{args: []string{"ls", "-o", "json", "--archived"}, want: []string{"sbx_live", "sbx_stuck", "sbx_gone", "sbx_going"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := NewRootCommand()
			var out strings.Builder
			cmd.SetOut(&out)
			cmd.SetErr(new(strings.Builder))
			cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1"}, tc.args...))
			if err := cmd.Execute(); err != nil {
				t.Fatalf("ls: %v", err)
			}
			for _, id := range tc.want {
				if !strings.Contains(out.String(), id) {
					t.Errorf("listing lacks %s:\n%s", id, out.String())
				}
			}
			for _, id := range tc.gone {
				if strings.Contains(out.String(), id) {
					t.Errorf("listing has %s:\n%s", id, out.String())
				}
			}
		})
	}
}

// ls's NAME is the discobox's name alone, and what its program is doing has
// its own ACTIVITY column (#1462, ADR 26-11-19-075 §3). A server from before
// name was its own field sends none, and the name is worked out by the
// server's rule from what it does send, never from its joined displayName.
func TestListCommandShowsTheActivityBesideTheName(t *testing.T) {
	sandbox := func(id, names string) string {
		return `{"id":"` + id + `","projectId":"project-1","createdByUserId":"user-1",` + names + `,` +
			`"config":{"name":"` + id + `","image":""},"runtime":` + runningRuntime + `,` +
			`"createdAt":"2026-08-19T00:00:00Z","updatedAt":"2026-08-19T00:00:01Z"}`
	}
	listing := `{"sandboxes":[` +
		sandbox("sbx_new", `"name":"Fix the parser","activity":"1 shell still running","displayName":"Fix the parser: 1 shell still running"`) + `,` +
		sandbox("sbx_old", `"displayName":"Older server: Running tests","meta":{"name":"Older server"}`) + `]}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(listing))
	}))
	defer server.Close()

	cmd := NewRootCommand()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "ls"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("ls: %v", err)
	}
	lines := strings.Split(out.String(), "\n")
	header := strings.Fields(lines[0])
	if len(header) < 5 || header[1] != "NAME" || header[3] != "AGENT" || header[4] != "ACTIVITY" {
		t.Fatalf("header = %q, want ACTIVITY after AGENT", lines[0])
	}
	var newRow, oldRow string
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "sbx_new"):
			newRow = line
		case strings.HasPrefix(line, "sbx_old"):
			oldRow = line
		}
	}
	if !strings.Contains(newRow, "Fix the parser  ") || strings.Contains(newRow, "Fix the parser:") || !strings.Contains(newRow, "1 shell still running") {
		t.Fatalf("row = %q, want the name alone and the activity in its own column", newRow)
	}
	if !strings.Contains(oldRow, "Older server  ") || strings.Contains(oldRow, "Running tests") {
		t.Fatalf("row = %q, want an older server's box named by its given name alone", oldRow)
	}
}

// One discobox's details print its name escaped, as ls does: the name can be
// a window title the program inside the box set.
func TestWriteSandboxEscapesTheName(t *testing.T) {
	var sandbox apimodel.Sandbox
	sandbox.ID = "sbx_esc"
	sandbox.Name = apiclientgen.NewOptString("title\x1b[2J")
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out strings.Builder
	cmd.SetOut(&out)
	if err := app.writeSandbox(cmd, &sandbox); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "\x1b") || !strings.Contains(out.String(), `title\x1b[2J`) {
		t.Fatalf("output = %q, want the escape shown as text", out.String())
	}
}

// Against a server from before `name`, a box nobody named is called by its
// primary terminal's window title, else its configured name, else its ID, by
// the server's own rule, and never by the displayName that server joins the
// program's msg onto: the console prefills it into its rename dialog.
func TestSandboxNameFromAServerBeforeName(t *testing.T) {
	decode := func(raw string) apimodel.Sandbox {
		t.Helper()
		var sandbox apimodel.Sandbox
		if err := sandbox.UnmarshalJSON([]byte(raw)); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return sandbox
	}
	const head = `{"id":"sbx_abc12345000000p3","projectId":"project-1","createdByUserId":"user-1","displayName":"Fix the parser: 1 shell still running",`
	const tail = `"createdAt":"2026-08-19T00:00:00Z","updatedAt":"2026-08-19T00:00:01Z"}`
	titled := decode(head + `"config":{"name":"brave-otter","image":""},"runtime":{"state":"ready","desiredState":"present","generation":1,"observedGeneration":1,` +
		`"agentStatus":{"sessions":[{"terminalId":"exc_1","primary":true,"title":"Fix the parser","programStatus":{"state":"working","msg":"1 shell still running"}}]}},` + tail)
	if got := sandboxName(titled); got != "Fix the parser" {
		t.Fatalf("titled: sandboxName = %q, want the window title alone", got)
	}
	untitled := decode(head + `"config":{"name":"brave-otter","image":""},"runtime":{"state":"ready","desiredState":"present","generation":1,"observedGeneration":1},` + tail)
	if got := sandboxName(untitled); got != "brave-otter" {
		t.Fatalf("untitled: sandboxName = %q, want the configured name", got)
	}
	bare := decode(head + `"config":{"name":" ","image":""},"runtime":{"state":"ready","desiredState":"present","generation":1,"observedGeneration":1},` + tail)
	if got := sandboxName(bare); got != "sbx_abc12345000000p3" {
		t.Fatalf("bare: sandboxName = %q, want the ID", got)
	}
}

// A warning the server gives about a running box, such as a sign-in its agent
// may not honor, is said with the box wherever the box is shown: under one
// box's details, and as its row's message in the console when it has no
// error.
func TestABoxsWarningIsShownWithIt(t *testing.T) {
	var sandbox apimodel.Sandbox
	sandbox.ID = "sbx_warned"
	sandbox.Warnings = []string{"stop the discobox and start it again\x1b[2J"}
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out, errOut strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	if err := app.writeSandbox(cmd, &sandbox); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "warning: stop the discobox and start it again") || strings.Contains(errOut.String(), "\x1b") {
		t.Fatalf("stderr = %q, want the warning, escaped", errOut.String())
	}
	if row := toTUISandbox(sandbox, ""); !strings.Contains(row.Message, "stop the discobox and start it again") || strings.Contains(row.Message, "\x1b") {
		t.Fatalf("console message = %q, want the warning, escaped", row.Message)
	}
	sandbox.Runtime.ErrorMessage = apiclientgen.NewOptString("the build failed")
	if row := toTUISandbox(sandbox, ""); row.Message != "the build failed" {
		t.Fatalf("console message = %q, want the error before the warning", row.Message)
	}
}
