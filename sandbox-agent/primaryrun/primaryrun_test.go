package primaryrun

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/programstatus"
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

// The runner reports how the harness ended, as the terminal's root record, and
// exits with the status the shell would have seen from the harness itself.
func TestRunReportsHowTheHarnessEnded(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux primary runner")
	}
	for _, tc := range []struct {
		name  string
		argv  []string
		hook  string
		code  int
		state programstatus.State
		msg   string
	}{
		{"exit 0", []string{"sh", "-c", "exit 0"}, "", 0, programstatus.Done, ""},
		{"exit 1", []string{"sh", "-c", "echo 'error: unknown option' >&2; exit 1"}, "", 1, programstatus.Error, "the harness exited with status 1"},
		{"killed", []string{"sh", "-c", "kill -KILL $$"}, "", 137, programstatus.Error, "the harness was killed by signal 9 (killed)"},
		{"not found", []string{"discobox-no-such-harness"}, "", 127, programstatus.Error, "the harness did not start: "},
		{"hook failed", []string{"sh", "-c", "exit 0"}, "#!/bin/sh\nexit 7\n", 7, programstatus.Error, "the harness did not start: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.hook != "" {
				scripts := filepath.Join(root, ".discobox", "scripts")
				if err := os.MkdirAll(scripts, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(scripts, "pre-harness"), []byte(tc.hook), 0755); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			code := run(append([]string{root}, tc.argv...), &stdout, &stderr)
			if code != tc.code {
				t.Fatalf("run = %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			report := reported(t, stdout.String())
			if report.State != tc.state || report.ID != "" || report.App != App || !strings.HasPrefix(report.Msg, tc.msg) || tc.msg == "" && report.Msg != "" {
				t.Fatalf("reported %+v, want the root record %s from %s, msg starting %q", report, tc.state, App, tc.msg)
			}
		})
	}
}

// With no harness to run there is nothing to report: the runner is the gate
// alone, and returns to the shell.
func TestRunWithNoHarnessReportsNothing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux primary runner")
	}
	root := t.TempDir()
	scripts := filepath.Join(root, ".discobox", "scripts")
	if err := os.MkdirAll(scripts, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "pre-harness"), []byte("#!/bin/sh\nexit 3\n"), 0755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{root}, &stdout, &stderr); code != 3 || stdout.Len() != 0 {
		t.Fatalf("run = %d, stdout %q; want 3 and no report", code, stdout.String())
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
