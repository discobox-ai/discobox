package primaryrun

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

func TestPrimaryGate(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux source hooks")
	}
	for _, tc := range []struct {
		name, script string
		mode         os.FileMode
		code         int
	}{
		{"success", "#!/bin/sh\nexit 0\n", 0755, 0},
		{"failure", "#!/bin/sh\nexit 7\n", 0755, 7},
		{"signal", "#!/bin/sh\nkill -TERM $$\n", 0755, 143},
		{"not executable", "#!/bin/sh\nexit 0\n", 0644, 126},
		{"no interpreter", "exit 0\n", 0755, 126},
		{"invalid interpreter", "#!/no/such/interpreter\n", 0755, 126},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			hook := filepath.Join(root, "hook")
			if err := os.WriteFile(hook, []byte(tc.script), tc.mode); err != nil {
				t.Fatal(err)
			}
			code, err := primaryGate(root, hook, nil)
			if code != tc.code || (err == nil) != (tc.code == 0) {
				t.Fatalf("gate = %d, %v; want %d", code, err, tc.code)
			}
		})
	}
}

func TestPrimaryGatePaths(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux source hooks")
	}
	root := t.TempDir()
	hook := filepath.Join(root, "hook")
	if code, err := primaryGate(root, hook, nil); code != 0 || err != nil {
		t.Fatalf("absent hook: %d, %v", code, err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, hook); err != nil {
		t.Fatal(err)
	}
	if code, err := primaryGate(root, hook, nil); code != 126 || err == nil {
		t.Fatalf("escaping link: %d, %v", code, err)
	}
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	if code, err := primaryGate(root, hook, nil); code != 126 || err == nil {
		t.Fatalf("dangling link: %d, %v", code, err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(hook, 0755); err != nil {
		t.Fatal(err)
	}
	if code, err := primaryGate(root, hook, nil); code != 126 || err == nil {
		t.Fatalf("directory: %d, %v", code, err)
	}
}

// TestMain is also the agent the runner script calls, when the test binary is
// run under the agent's name.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "discobox-sandbox-agent" && len(os.Args) > 1 && os.Args[1] == Command {
		os.Exit(Run(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// runScript runs the runner script itself, with this test binary as its agent.
func runScript(t *testing.T, gate, command, relaunch string, args ...string) (int, string, string) {
	t.Helper()
	script, err := filepath.Abs("../features/core/discobox-primary-run")
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(self, filepath.Join(bin, "discobox-sandbox-agent")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", append([]string{script}, args...)...) //nolint:gosec // The test's own script.
	cmd.Env = []string{
		"PATH=" + bin + ":/usr/bin:/bin",
		"DISCOBOX_HARNESS_COMMAND=" + command,
		"DISCOBOX_HARNESS_RELAUNCH=" + relaunch,
		"DISCOBOX_HARNESS_GATE=" + gate,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var exited *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exited) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

func writeGate(t *testing.T, root, script string) {
	t.Helper()
	scripts := filepath.Join(root, ".discobox", "scripts")
	if err := os.MkdirAll(scripts, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "pre-harness"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

// The runner reports how the primary's harness ended, as the terminal's root
// record, and exits with the status the shell saw from the harness itself.
func TestRunnerReportsHowTheHarnessEnded(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux primary runner")
	}
	for _, tc := range []struct {
		name, command string
		hook          string
		code          int
		state         programstatus.State
		msg           string
	}{
		{"exit 0", `'sh' '-c' 'exit 0'`, "", 0, programstatus.Done, ""},
		{"exit 1", `'sh' '-c' 'exit 1'`, "", 1, programstatus.Error, "the harness exited with status 1"},
		{"killed", `'sh' '-c' 'kill -KILL $$'`, "", 137, programstatus.Error, "the harness was killed by signal 9 (killed)"},
		{"not found", `'discobox-no-such-harness'`, "", 127, programstatus.Error, "the harness did not start: "},
		{"hook failed", `'sh' '-c' 'exit 0'`, "#!/bin/sh\nexit 7\n", 7, programstatus.Error, "the harness did not start: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.hook != "" {
				writeGate(t, root, tc.hook)
			}
			code, stdout, stderr := runScript(t, root, tc.command, "")
			if code != tc.code {
				t.Fatalf("runner = %d, want %d (stderr %q)", code, tc.code, stderr)
			}
			report := reported(t, stdout)
			if report.State != tc.state || report.ID != "" || report.App != App || !strings.HasPrefix(report.Msg, tc.msg) || tc.msg == "" && report.Msg != "" {
				t.Fatalf("reported %+v, want the root record %s from %s, msg starting %q", report, tc.state, App, tc.msg)
			}
		})
	}
}

// The harness's words reach it as they are, --resume runs the relaunch command,
// and a terminal that is not the primary reports nothing.
func TestRunnerRunsTheCommandFromItsEnvironment(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux primary runner")
	}
	command := execs.QuoteShellArg("printf") + " " + execs.QuoteShellArg("%s|") + " " + execs.QuoteShellArg("a b") + " " + execs.QuoteShellArg("$HOME;'")
	if code, stdout, stderr := runScript(t, "", command, "'echo' 'again'"); code != 0 || stdout != "a b|$HOME;'|" {
		t.Fatalf("runner = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, stdout, stderr := runScript(t, "", command, "'echo' 'again'", "--resume"); code != 0 || stdout != "again\n" {
		t.Fatalf("runner --resume = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// With no harness to run there is nothing to report: the runner is the gate
// alone, and returns to the shell.
func TestRunnerWithNoHarnessReportsNothing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux primary runner")
	}
	root := t.TempDir()
	writeGate(t, root, "#!/bin/sh\nexit 3\n")
	if code, stdout, _ := runScript(t, root, "", ""); code != 3 || stdout != "" {
		t.Fatalf("runner = %d, stdout %q; want 3 and no report", code, stdout)
	}
}

// A restored shell evaluates what the helper prints: the environment as it was
// given, and the preparation, whose failure it records.
func TestRestoreScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux restore hook")
	}
	value := "a 'b' $HOME `c` \\ \n d"
	for _, tc := range []struct {
		prepare []string
		ok      string
	}{
		{nil, "true"},
		{[]string{"true"}, "true"},
		{[]string{"false"}, "false"},
	} {
		script := restoreScript(rexexec.TakeoverAnswer{Env: []string{"A=" + value, "BASH_FUNC_x%%=() { :; }"}, Prepare: tc.prepare}, false)
		out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", "_discobox_ok=true\n"+script+`printf '%s|%s' "$_discobox_ok" "$A"`).Output() //nolint:gosec // The test's own script.
		if err != nil {
			t.Fatal(err)
		}
		if want := tc.ok + "|" + value; string(out) != want {
			t.Fatalf("prepare %q: %q, want %q", tc.prepare, out, want)
		}
	}
}

// reported parses the one OSC 7501 sequence out.
func reported(t *testing.T, out string) programstatus.Record {
	t.Helper()
	body, ok := strings.CutPrefix(out, "\x1b]7501;")
	if !ok {
		t.Fatalf("output %q is not an OSC 7501 report", out)
	}
	body, ok = strings.CutSuffix(body, "\x1b\\")
	if !ok {
		t.Fatalf("output %q is not one terminated report", out)
	}
	report, ok := programstatus.Parse([]byte(body))
	if !ok || report.Query || report.Clear {
		t.Fatalf("output %q is not a record", out)
	}
	return report.Record
}
