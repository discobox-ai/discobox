package execs

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestExecIDFromUnit(t *testing.T) {
	for unit, want := range map[string]string{
		"discobox-exec-ex_1.service":    "ex_1",
		"discobox-exec-ex_1":            "ex_1",
		"discobox-exec-ex_1-g2.service": "ex_1",
		"discobox-exec-ex_1-g17":        "ex_1",
		// Not a generation suffix, so it is part of the id.
		"discobox-exec-ex_1-gx": "ex_1-gx",
		"sshd.service":          "",
	} {
		if got := ExecIDFromUnit(unit); got != want {
			t.Errorf("ExecIDFromUnit(%q) = %q, want %q", unit, got, want)
		}
	}
}

// The shim reads back exactly what a unit manager wrote for it: shimArgv and
// ParseShimArgs are the two ends of one contract, whichever unit manager
// starts the shim.
func TestShimArgsRoundTrip(t *testing.T) {
	uid, gid := int64(1000), int64(1001)
	req := StartRequest{
		ID:             "ex_1",
		Unit:           "discobox-exec-ex_1-g2",
		Command:        []string{"sh", "-c", "echo 'it''s'"},
		StartupCommand: []string{"claude", "--resume"},
		Workdir:        "/workspace",
		User:           &User{Name: "sandbox", UID: &uid, GID: &gid},
		TTY:            true,
		Metadata:       map[string]string{"harnessId": "shell"},
		SocketPath:     "/run/discobox/execs/ex_1.sock",
		RuntimePath:    filepath.Join(t.TempDir(), "ex_1.json"),
		DatabasePath:   "/var/lib/discobox/agent.db",
		Rows:           40,
		Cols:           120,
	}
	// The environment and the commands are not on the command line: the shim
	// reads them from the runtime record the Manager writes before every start.
	env := map[string]string{"A": "1"}
	if err := writeRuntime(req.RuntimePath, Exec{ID: req.ID, Command: req.Command, StartupCommand: req.StartupCommand, Env: env}); err != nil {
		t.Fatal(err)
	}
	argv, err := shimArgv("/bin/agent", req)
	if err != nil {
		t.Fatalf("shim argv: %v", err)
	}
	if argv[0] != "/bin/agent" || argv[1] != "exec-shim" {
		t.Fatalf("argv = %v, want this binary as the exec shim", argv[:2])
	}
	for _, flag := range []string{"--env", "--command", "--startup-command"} {
		if slices.Contains(argv, flag) {
			t.Fatalf("argv = %v, carries %s", argv, flag)
		}
	}
	parsed, err := ParseShimArgs(append(argv[2:], "--lifetime", "3"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := ShimConfig{
		ExecID:         req.ID,
		Unit:           req.Unit,
		Command:        req.Command,
		StartupCommand: req.StartupCommand,
		Workdir:        req.Workdir,
		SocketPath:     req.SocketPath,
		RuntimePath:    req.RuntimePath,
		Rows:           req.Rows,
		Cols:           req.Cols,
		TTY:            true,
		Env:            env,
		User:           req.User,
		Metadata:       req.Metadata,
	}
	if !reflect.DeepEqual(parsed.Config, want) {
		t.Errorf("config = %+v, want %+v", parsed.Config, want)
	}
	if parsed.DatabasePath != req.DatabasePath {
		t.Errorf("database = %q, want %q", parsed.DatabasePath, req.DatabasePath)
	}
	if parsed.Lifetime == nil || *parsed.Lifetime != 3 {
		t.Errorf("lifetime = %v, want descriptor 3", parsed.Lifetime)
	}

	withoutLifetime, err := ParseShimArgs(argv[2:])
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if withoutLifetime.Lifetime != nil {
		t.Errorf("lifetime = %v, want none when no supervisor passed one", *withoutLifetime.Lifetime)
	}
}

// A runtime record with no command gives the shim nothing to run.
func TestShimArgsRequireACommand(t *testing.T) {
	runtimePath := filepath.Join(t.TempDir(), "ex_1.json")
	if err := writeRuntime(runtimePath, Exec{ID: "ex_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseShimArgs([]string{"--exec-id", "ex_1", "--runtime", runtimePath}); err == nil {
		t.Fatal("a shim with no command parsed")
	}
}

// A shim whose runtime record is gone has no command and no environment to
// give it, and refuses to start rather than run without them.
func TestShimArgsRequireTheRuntimeRecord(t *testing.T) {
	req := StartRequest{ID: "ex_1", Unit: "discobox-exec-ex_1", Command: []string{"true"}, RuntimePath: filepath.Join(t.TempDir(), "ex_1.json")}
	argv, err := shimArgv("/bin/agent", req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseShimArgs(argv[2:]); err == nil {
		t.Fatal("a shim with no runtime record parsed")
	}
}
