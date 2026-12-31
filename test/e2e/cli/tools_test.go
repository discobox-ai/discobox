package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTools(t *testing.T) {
	t.Parallel()
	t.Run("Listing a box's tools shows where each runs and where it comes from", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		table := run(t, "tools", "ls", id)
		heading, _, _ := strings.Cut(table, "\n")
		if got, want := strings.Fields(heading), []string{"TOOL", "NAME", "KEY", "RUNS", "FROM", "DESCRIPTION"}; !slices.Equal(got, want) {
			t.Fatalf("columns = %q, want %q", got, want)
		}
		ids := strings.Split(run(t, "tools", "ls", id, "-q"), "\n")
		if got, want := len(ids), strings.Count(table, "\n"); got != want {
			t.Fatalf("-q printed %q, want one line for each of the table's %d tools", ids, want-1)
		}
		for _, tool := range []string{"vscode", "zed"} {
			checkTool(t, table, tool, "host", "builtin")
			if !slices.Contains(ids, tool) {
				t.Fatalf("-q printed %q, want %s among them", ids, tool)
			}
		}
	})

	t.Run("Listing the tools of a box that does not exist says so", func(t *testing.T) {
		t.Parallel()
		checkRefusedStart(t, try(t, "tools", "ls", noShortID), noShortIDError)
	})

	t.Run("Running a tool that does not exist says how to list them", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		checkRefused(t, try(t, "tools", "nosuchtool", id), "no tool \"nosuchtool\"; `discobox tools ls` lists them\n")
	})

	t.Run("Running git runs the box's own and exits as it does", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		want := run(t, "exec", id, "--", "git", "--version")
		if !strings.HasPrefix(want, "git version ") {
			t.Fatalf("the box's git --version = %q, want a version", want)
		}
		if got := run(t, "tools", "git", id, "--", "--version"); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		// The box has no source, so its working directory is in no repository.
		res := try(t, "tools", "git", id, "--", "status")
		if res.code != 128 {
			t.Fatalf("exit code = %d, want 128", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "fatal: not a git repository"; !strings.HasPrefix(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to start %q", res.stderr, want)
		}
	})

	t.Run("Running git with no arguments says where they go", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		checkRefused(t, try(t, "tools", "git", id), "git's arguments go after --: discobox tools git -- status\n")
	})

	t.Run("Running a command over ssh prints its output and exits as it does", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		if got, want := run(t, "tools", "ssh", id, "--", "echo", "hi-from-ssh"), "hi-from-ssh\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		res := try(t, "tools", "ssh", id, "--", "exit", "7")
		if res.code != 7 {
			t.Fatalf("exit code = %d, want 7", res.code)
		}
		if res.stdout != "" || res.stderr != "" {
			t.Fatalf("stdout = %q, stderr = %q, want nothing", res.stdout, res.stderr)
		}
	})

	t.Run("Running a user's own tool that runs in the sandbox runs it in the box", func(t *testing.T) {
		t.Parallel()
		addTool(t, "inbox", "sandbox", `echo "$* on $(uname -n)"`)
		id := newBox(t)
		checkTool(t, run(t, "tools", "ls", id), "inbox", "sandbox", "user")
		want := "x y on " + run(t, "exec", id, "--", "uname", "-n")
		if got := run(t, "tools", "inbox", id, "--", "x", "y"); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("Running a user's own tool that runs on the host runs it on this machine", func(t *testing.T) {
		t.Parallel()
		addTool(t, "onhost", "host", `echo "$* on $(uname -n) for $DISCOBOX_ID"`)
		id := newBox(t)
		checkTool(t, run(t, "tools", "ls", id), "onhost", "host", "user")
		host, err := os.Hostname()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := run(t, "tools", "onhost", id, "one", "two"), "one two on "+host+" for "+id+"\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})
}

// addTool adds a tool of the test's user: a shell script that runs in the
// "sandbox" or on the "host". `discobox tools` says which directory it goes in.
func addTool(t *testing.T, name, runs, script string) {
	t.Helper()
	var dir string
	for line := range strings.Lines(run(t, "tools")) {
		if path, ok := strings.CutPrefix(line, "  you  "); ok {
			dir = strings.TrimSpace(path)
		}
	}
	// Anywhere else is the real directory of whoever runs the tests.
	if home := me(t).Home(); !strings.HasPrefix(dir, home+string(filepath.Separator)) {
		t.Fatalf("the user's tool directory = %q, want one in the test's home, %s", dir, home)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	text := "#!/bin/sh\n#---\n# runs: " + runs + "\n#---\n" + script + "\n"
	//nolint:gosec // The CLI runs a tool only if it is executable.
	if err := os.WriteFile(filepath.Join(dir, name+".sh"), []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
}

// checkTool checks where the tool runs and comes from in table, which `discobox
// tools ls` printed.
func checkTool(t *testing.T, table, tool, runs, from string) {
	t.Helper()
	if got := cell(t, table, tool, "RUNS"); got != runs {
		t.Fatalf("RUNS of %s = %q, want %q", tool, got, runs)
	}
	if got := cell(t, table, tool, "FROM"); got != from {
		t.Fatalf("FROM of %s = %q, want %q", tool, got, from)
	}
}
