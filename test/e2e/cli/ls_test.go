package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

// listedBoxes is what the tests read of `discobox ls -o json`.
type listedBoxes struct {
	Sandboxes []struct {
		ID      string         `json:"id"`
		Meta    map[string]any `json:"meta"`
		Runtime struct {
			DisplayState string `json:"displayState"`
		} `json:"runtime"`
	} `json:"sandboxes"`
}

// listJSON is the one box `discobox ls -o json` lists for the test.
func listJSON(t *testing.T) listedBoxes {
	t.Helper()
	out := list(t, "-o", "json")
	var got listedBoxes
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout = %q, want JSON: %v", out, err)
	}
	if len(got.Sandboxes) != 1 {
		t.Fatalf("stdout = %q, want one box", out)
	}
	return got
}

func TestLs(t *testing.T) {
	t.Parallel()
	t.Run("Listing a tag no box has prints the heading alone", func(t *testing.T) {
		t.Parallel()
		out := list(t)
		if strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "ID ") {
			t.Fatalf("stdout = %q, want the heading alone", out)
		}
		for _, column := range []string{"NAME", "STATE", "PROTECTED", "TAGS", "ERROR"} {
			if !strings.Contains(out, " "+column+" ") {
				t.Fatalf("stdout = %q, want a %s column", out, column)
			}
		}
		if out := list(t, "-q"); out != "" {
			t.Fatalf("stdout of ls -q = %q, want nothing", out)
		}
	})

	t.Run("Listing shows a new box as starting, and then as running", func(t *testing.T) {
		t.Parallel()
		res := createBox(t, "", "-H", "shell", "--no-source", "--name", boxName(t, "new"), "--", "hello")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		// No wait here: the state right after the run is what this checks, and a
		// box takes seconds to start.
		out := list(t)
		id := printedBox(t, out)
		if want := printedBox(t, res.stdout); id != want {
			t.Fatalf("ID = %q, want %q", id, want)
		}
		if got, err := tableCell(out, id, "NAME"); err != nil || got != boxName(t, "new") {
			t.Fatalf("NAME = %q, %v, want %q", got, err, boxName(t, "new"))
		}
		// TODO(#2941): accept "starting" alone. A new box can be listed as running,
		// and then as starting again.
		if got := boxState(t, out, id); got != "starting" && got != "running" {
			t.Fatalf("STATE = %q, want starting or running", got)
		}
		waitReady(t, id)
		waitState(t, id, "running")
	})

	t.Run("Listing shows a box as a table row, as a bare ID with -q, and as JSON with -o json", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		out := list(t)
		if got := printedBox(t, out); got != id {
			t.Fatalf("ID = %q, want %q", got, id)
		}
		if got := boxState(t, out, id); got != "running" {
			t.Fatalf("STATE = %q, want %q", got, "running")
		}
		if got, err := tableCell(out, id, "NAME"); err != nil || got != boxName(t, "box") {
			t.Fatalf("NAME = %q, %v, want %q", got, err, boxName(t, "box"))
		}
		if got, want := list(t, "-q"), id+"\n"; got != want {
			t.Fatalf("stdout of ls -q = %q, want %q", got, want)
		}
		box := listJSON(t).Sandboxes[0]
		if box.ID != id {
			t.Fatalf("id = %q, want %q", box.ID, id)
		}
		if box.Runtime.DisplayState != "running" {
			t.Fatalf("displayState = %q, want %q", box.Runtime.DisplayState, "running")
		}
	})

	t.Run("Listing as JSON names the pool and the harness config, and prints them and the agent report whole with --full", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		type jsonRow struct {
			Pool          map[string]any `json:"pool"`
			HarnessConfig map[string]any `json:"harnessConfig"`
			Runtime       struct {
				AgentStatus  map[string]any `json:"agentStatus"`
				AgentSummary map[string]any `json:"agentSummary"`
			} `json:"runtime"`
		}
		read := func(args ...string) jsonRow {
			t.Helper()
			out := list(t, append([]string{"-o", "json"}, args...)...)
			var got struct {
				Sandboxes []jsonRow `json:"sandboxes"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Sandboxes) != 1 {
				t.Fatalf("stdout = %q, %v, want one box", out, err)
			}
			return got.Sandboxes[0]
		}
		// A box can be ready before its primary terminal has started.
		wait(t, id, "running", func() (string, error) {
			primary, _ := read().Runtime.AgentSummary["primary"].(map[string]any)
			status, _ := primary["execStatus"].(string)
			return status, nil
		})
		row := read()
		if len(row.Pool) != 2 || row.Pool["id"] == nil || row.Pool["name"] == nil {
			t.Fatalf("pool = %v, want its id and name alone", row.Pool)
		}
		if len(row.HarnessConfig) != 3 || row.HarnessConfig["id"] == nil || row.HarnessConfig["slug"] != "shell" || row.HarnessConfig["name"] == nil {
			t.Fatalf("harnessConfig = %v, want the id, slug and name of shell alone", row.HarnessConfig)
		}
		if row.Runtime.AgentStatus != nil {
			t.Fatalf("runtime = %+v, want the summary of the agent's report in place of the report", row.Runtime)
		}
		full := read("--full")
		if full.Pool["id"] != row.Pool["id"] || full.Pool["state"] == nil {
			t.Fatalf("pool with --full = %v, want the whole of %v", full.Pool, row.Pool)
		}
		if full.HarnessConfig["id"] != row.HarnessConfig["id"] || full.HarnessConfig["revision"] == nil {
			t.Fatalf("harnessConfig with --full = %v, want the whole of %v", full.HarnessConfig, row.HarnessConfig)
		}
		if full.Runtime.AgentSummary != nil || full.Runtime.AgentStatus["sessions"] == nil {
			t.Fatalf("runtime with --full = %+v, want the agent's report in place of its summary", full.Runtime)
		}
	})

	t.Run("Listing leaves an archived box out unless --archived is given", func(t *testing.T) {
		t.Parallel()
		kept := newNamedBox(t, "kept")
		gone := newNamedBox(t, "gone")
		run(t, "rm", gone)
		// No wait here: a box that is still archiving is left out too.
		if got, want := list(t, "-q"), kept+"\n"; got != want {
			t.Fatalf("stdout of ls -q right after rm = %q, want %q", got, want)
		}
		if got := boxState(t, list(t, "--archived"), gone); got != "archiving" && got != "archived" {
			t.Fatalf("STATE = %q, want archiving or archived", got)
		}
		waitState(t, gone, "archived")
		waitColumn(t, gone, "ERROR", "")
		if got, want := list(t, "-q"), kept+"\n"; got != want {
			t.Fatalf("stdout of ls -q = %q, want %q", got, want)
		}
		out := list(t, "--archived")
		if got := boxState(t, out, kept); got != "running" {
			t.Fatalf("STATE of the box that was kept = %q, want %q", got, "running")
		}
		if got := boxState(t, out, gone); got != "archived" {
			t.Fatalf("STATE of the box that was archived = %q, want %q", got, "archived")
		}
	})

	t.Run("Listing with several --tag flags shows only the boxes that have every tag", func(t *testing.T) {
		t.Parallel()
		red := newNamedBox(t, "red")
		blue := newNamedBox(t, "blue")
		run(t, "tag", red, "color=red", "wip")
		run(t, "tag", blue, "color=blue", "wip")
		if got, want := list(t, "-q", "--tag", "wip", "--tag", "color=red"), red+"\n"; got != want {
			t.Fatalf("boxes tagged wip and color=red = %q, want %q", got, want)
		}
		if got, want := list(t, "-q", "--tag", "wip", "--tag", "color=blue"), blue+"\n"; got != want {
			t.Fatalf("boxes tagged wip and color=blue = %q, want %q", got, want)
		}
		if got := list(t, "-q", "--tag", "color=green"); got != "" {
			t.Fatalf("boxes tagged color=green = %q, want none", got)
		}
	})

	t.Run("Listing with --source - shows a box made with no source", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		if got, want := list(t, "-q", "--source", "-"), id+"\n"; got != want {
			t.Fatalf("boxes with no source = %q, want %q", got, want)
		}
		if got := list(t, "-q", "--source", "/nosuch/directory"); got != "" {
			t.Fatalf("boxes from /nosuch/directory = %q, want none", got)
		}
	})

	t.Run("Listing with an empty --source, an invalid tag, --full without JSON or an argument is refused", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"--source", ""}, "--source needs a value from the SOURCE column, or - for the discoboxes with no source\n"},
			{[]string{"--tag", "=value"}, `tag selector "=value": a tag key cannot be empty` + "\n"},
			{[]string{"--full"}, "--full changes only the JSON output; add -o json, without -q\n"},
			{[]string{"extra"}, `unknown command "extra" for "discobox ls"` + "\n"},
		} {
			res := try(t, append([]string{"ls"}, tc.args...)...)
			if res.code != 1 {
				t.Fatalf("exit code = %d, want 1", res.code)
			}
			if res.stdout != "" {
				t.Fatalf("stdout = %q, want nothing", res.stdout)
			}
			if res.stderr != tc.want {
				t.Fatalf("stderr = %q, want %q", res.stderr, tc.want)
			}
		}
	})
}
