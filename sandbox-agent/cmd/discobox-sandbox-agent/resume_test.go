//go:build linux

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

// discobox-resume executes the reported argv as it is, in the reported
// directory, and without the record in its environment: an argument that a
// shell would expand reaches the program untouched, and a shell function
// named for the program stands in for nothing.
func TestResumeExecutesTheArgvAsReported(t *testing.T) {
	if os.Getenv("DISCOBOX_RESUME_TEST_CHILD") == "1" {
		os.Exit(runResume(nil))
	}
	dir := t.TempDir()
	argv := []string{"sh", "-c", `printf '%s|%s|%s|%s' "$1" "$PWD" "$(pwd)" "${DISCOBOX_RESUME-unset}"`, "sh", "$(touch pwned); `id` *"}
	encoded, err := json.Marshal(terminal.Resume{Argv: argv, Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestResumeExecutesTheArgvAsReported$") //nolint:gosec // G204: this test binary, run as discobox-resume.
	cmd.Env = append(os.Environ(), "DISCOBOX_RESUME_TEST_CHILD=1", terminal.ResumeEnv+"="+string(encoded))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if want := argv[4] + "|" + dir + "|" + dir + "|unset"; string(out) != want {
		t.Fatalf("resumed program printed %q, want %q", out, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Fatal("an argument was run as shell text")
	}
}

// With no record, or one naming a directory that is gone, it says so and
// returns to the shell.
func TestResumeWithoutARecordFails(t *testing.T) {
	if os.Getenv("DISCOBOX_RESUME_TEST_CHILD") == "1" {
		os.Exit(runResume(nil))
	}
	gone, err := json.Marshal(terminal.Resume{Argv: []string{"true"}, Cwd: filepath.Join(t.TempDir(), "gone")})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", "{}", string(gone)} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestResumeWithoutARecordFails$") //nolint:gosec // G204: this test binary, run as discobox-resume.
		cmd.Env = append(os.Environ(), "DISCOBOX_RESUME_TEST_CHILD=1")
		if value != "" {
			cmd.Env = append(cmd.Env, terminal.ResumeEnv+"="+value)
		}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "discobox:") {
			t.Fatalf("resume of %q = %v, %q; want a failure that says so", value, err, out)
		}
	}
}
