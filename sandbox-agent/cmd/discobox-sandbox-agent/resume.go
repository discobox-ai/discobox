package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

// runResume is what a revived terminal's shell runs to resume the program
// that reported itself over OSC 7577 (ADR 26-12-04-219): it executes the
// reported argv, from the environment, in the reported directory, with the
// shell's environment otherwise. No element of the argv passes through a
// shell, and its first is found on PATH, so no shell function, alias or
// builtin can stand in for it. A failure says so and returns to the shell: a
// resume is not tried again.
func runResume(_ []string) int {
	encoded, ok := os.LookupEnv(terminal.ResumeEnv)
	// Not passed on: the resumed program reports itself anew.
	_ = os.Unsetenv(terminal.ResumeEnv)
	var resume terminal.Resume
	if !ok || json.Unmarshal([]byte(encoded), &resume) != nil || len(resume.Argv) == 0 || resume.Argv[0] == "" {
		fmt.Fprintf(os.Stderr, "discobox: nothing to resume\n")
		return 2
	}
	if resume.Cwd != "" {
		if !filepath.IsAbs(resume.Cwd) {
			fmt.Fprintf(os.Stderr, "discobox: resume %q: directory %q is not absolute\n", resume.Argv[0], resume.Cwd)
			return 2
		}
		if err := os.Chdir(resume.Cwd); err != nil {
			fmt.Fprintf(os.Stderr, "discobox: resume %q: %v\n", resume.Argv[0], err)
			return 1
		}
		_ = os.Setenv("PWD", resume.Cwd)
	}
	path, err := exec.LookPath(resume.Argv[0])
	if err == nil {
		err = syscall.Exec(path, resume.Argv, os.Environ())
	}
	fmt.Fprintf(os.Stderr, "discobox: resume %q: %v\n", resume.Argv[0], err)
	return 127
}
