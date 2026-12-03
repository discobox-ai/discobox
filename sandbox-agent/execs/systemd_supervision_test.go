//go:build linux

package execs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/x/id"
)

// The same contract the Supervisor passes, against the sandbox's own systemd.
// Starting a transient unit needs root as well as the bus, so it runs where
// the agent itself would — in a sandbox, as root — and skips elsewhere.
func TestSystemdRunnerPassesTheUnitManagerContract(t *testing.T) {
	requireSystemBus(t)
	if os.Geteuid() != 0 {
		t.Skip("starting a transient unit needs root")
	}
	testUnitManagerContract(t, func(t *testing.T, _ string) UnitManager {
		runner := NewSystemdRunner()
		t.Cleanup(runner.Close)
		return runner
	})
}

// A shim that dies before it listens records nothing itself, so what became of
// its unit is read before the unit is released and collected.
func TestSystemdRunnerReportsAShimThatDiedUntilReleased(t *testing.T) {
	requireSystemBus(t)
	if os.Geteuid() != 0 {
		t.Skip("starting a transient unit needs root")
	}
	runner := NewSystemdRunner()
	t.Cleanup(runner.Close)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// A shim told to listen under a directory that is not one fails.
	blocked := filepath.Join(dir, "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	suffix, err := id.New("ex")
	if err != nil {
		t.Fatal(err)
	}
	unit := "discobox-exec-" + suffix
	if _, err := runner.Start(ctx, StartRequest{
		ID:          "ex_died",
		Unit:        unit,
		Command:     []string{"/bin/true"},
		Workdir:     dir,
		SocketPath:  filepath.Join(blocked, "s.sock"),
		RuntimePath: filepath.Join(blocked, "s.json"),
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Long enough that a unit nothing held would have been collected.
	time.Sleep(2 * time.Second)
	status, err := runner.Status(ctx, unit)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !status.Loaded || status.Active || status.ExitCode == nil || *status.ExitCode == 0 {
		t.Fatalf("status = %+v, want a loaded, failed unit with its exit status", status)
	}
	if err := runner.Release(ctx, unit); err != nil {
		t.Fatalf("release: %v", err)
	}
	for {
		status, err = runner.Status(ctx, unit)
		if err != nil {
			t.Fatalf("status after release: %v", err)
		}
		if !status.Loaded {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("unit %s is still loaded after its release", unit)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A process that left the command's session on purpose — what `discobox exec
// <box> -- sh -c 'setsid nohup server &'` starts — still ends with the exec
// (#1579): the unit's control group holds it whatever session it is in. An
// exec meant to keep a server up is one whose command is the server, started
// with `discobox exec -d`.
func TestSystemdRunnerEndsADetachedProcessWithItsExec(t *testing.T) {
	requireSystemBus(t)
	if os.Geteuid() != 0 {
		t.Skip("starting a transient unit needs root")
	}
	agent := startContractAgent(t, func(t *testing.T, _ string) UnitManager {
		runner := NewSystemdRunner()
		t.Cleanup(runner.Close)
		return runner
	}, contractRuntimeDir(t), newContractAudit())
	unit, pid := leaveRunning(t, agent, `setsid nohup sh -c 'echo $$ > %q; exec sleep 600' </dev/null >/dev/null 2>&1 &`)
	waitForUnitToEnd(t, agent, unit, pid)
}
