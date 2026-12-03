package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// helperArgs runs this test binary as the server: TestHelperServer, selected by
// the environment the child inherits, writes to both streams and exits.
func helperArgs(t *testing.T, code int) []string {
	t.Helper()
	t.Setenv("DEV_SERVER_HELPER", fmt.Sprint(code))
	return []string{os.Args[0], "-test.run=^TestHelperServer$"}
}

func TestHelperServer(t *testing.T) {
	code := os.Getenv("DEV_SERVER_HELPER")
	if code == "" {
		t.Skip("helper process for the tests above")
	}
	fmt.Fprintln(os.Stdout, "server says hello")
	fmt.Fprintln(os.Stderr, "SLOW SQL >= 200ms")
	var n int
	_, _ = fmt.Sscan(code, &n)
	os.Exit(n)
}

// The issue this exists for: each restart's output survives the terminal, in
// the server log, told apart by a banner naming its pid and commit and closed
// by how it ended.
func TestRunKeepsEachRestartInTheLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "state", "server.log")
	var out, errOut bytes.Buffer
	for range 2 {
		code, err := run(helperArgs(t, 0), logPath, &out, &errOut)
		if err != nil || code != 0 {
			t.Fatalf("run = %d, %v; want 0, nil", code, err)
		}
	}

	// The terminal still gets the output, each stream on its own.
	if got := strings.Count(out.String(), "server says hello"); got != 2 {
		t.Fatalf("stdout = %q, want the server's stdout twice", out.String())
	}
	if got := strings.Count(errOut.String(), "SLOW SQL"); got != 2 {
		t.Fatalf("stderr = %q, want the server's stderr twice", errOut.String())
	}
	if !strings.Contains(errOut.String(), "also kept in "+logPath) {
		t.Fatalf("stderr = %q, want it to name the log", errOut.String())
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	launches := regexp.MustCompile(`(?m)^=== discobox server launch \S+: .* \(pid (\d+), commit \S+\)$`).FindAllStringSubmatch(log, -1)
	if len(launches) != 2 {
		t.Fatalf("log has %d launch banners, want one per restart:\n%s", len(launches), log)
	}
	if launches[0][1] == launches[1][1] {
		t.Fatalf("both banners name pid %s; each restart is its own process", launches[0][1])
	}
	for _, launch := range launches {
		if !strings.Contains(log, "pid "+launch[1]+" exit status 0") {
			t.Fatalf("log does not say how pid %s ended:\n%s", launch[1], log)
		}
	}
	if strings.Count(log, "server says hello") != 2 || strings.Count(log, "SLOW SQL") != 2 {
		t.Fatalf("log lacks the server's output:\n%s", log)
	}
}

// watchnbuild retries a server that failed; the exit code is how it knows.
func TestRunReportsTheServerExitCode(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "server.log")
	code, err := run(helperArgs(t, 3), logPath, &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil || code != 3 {
		t.Fatalf("run = %d, %v; want 3, nil", code, err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "exit status 3") {
		t.Fatalf("log does not record the failure:\n%s", data)
	}
}

// Losing the history is no reason to lose the server.
func TestRunStillRunsTheServerWithoutALog(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code, err := run(helperArgs(t, 0), filepath.Join(blocker, "server.log"), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v; want 0, nil", code, err)
	}
	if !strings.Contains(out.String(), "server says hello") {
		t.Fatalf("stdout = %q, want the server's output", out.String())
	}
	if !strings.Contains(errOut.String(), "on the terminal only") {
		t.Fatalf("stderr = %q, want it to say the log is missing", errOut.String())
	}
}

func TestRunRefusesNoCommand(t *testing.T) {
	if _, err := run(nil, filepath.Join(t.TempDir(), "server.log"), &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("run with no command succeeded")
	}
}

// A binary with no build info (here, not a Go binary) is still run; the banner
// just cannot name its commit.
func TestCommitOfUnknownBinary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-go")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := commitOf(path); got != "unknown" {
		t.Fatalf("commitOf = %q, want unknown", got)
	}
}

// The dev loop's server takes DISCOBOX_STATE_DIR from .env as well as from the
// environment; its log has to follow it there, or the history is kept
// somewhere nobody would look for it.
func TestServerLogPathFollowsTheEnvFile(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	stateDir := filepath.Join(dir, "state")
	if err := os.WriteFile(envFile, []byte("DISCOBOX_STATE_DIR="+stateDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISCOBOX_ENV_FILE", envFile)
	t.Setenv("DISCOBOX_STATE_DIR", "")
	if err := os.Unsetenv("DISCOBOX_STATE_DIR"); err != nil {
		t.Fatal(err)
	}
	if got, want := serverLogPath(), filepath.Join(stateDir, "server.log"); got != want {
		t.Fatalf("serverLogPath() = %q, want %q from the env file", got, want)
	}

	// The environment still wins over the file, as it does for the server.
	override := filepath.Join(dir, "override")
	t.Setenv("DISCOBOX_STATE_DIR", override)
	if got, want := serverLogPath(), filepath.Join(override, "server.log"); got != want {
		t.Fatalf("serverLogPath() = %q, want %q from the environment", got, want)
	}
}
