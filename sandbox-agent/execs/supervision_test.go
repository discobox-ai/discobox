//go:build !windows

package execs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	osexec "os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/shimproxy"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// TestMain lets this test binary be its own exec shim. Both unit managers
// start a shim by running the agent's own executable with "exec-shim", and
// under `go test` that executable is this binary — so the contract below runs
// real shims, in processes of their own, exactly as a sandbox does. It is also
// the program the repaint test runs on a PTY: see runSizeRecorder; and the
// primary runner a harness terminal's shell runs its harness under.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == UnixDialCommand {
		if err := RunUnixDialHelper(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "exec-shim" {
		os.Exit(runTestShim(os.Args[2:]))
	}
	if len(os.Args) == 3 && os.Args[1] == sizeRecorderCommand {
		os.Exit(runSizeRecorder(os.Args[2]))
	}
	os.Exit(m.Run())
}

// runTestShim is the agent's exec-shim entry point without the transcript
// store, which is the agent's to open and no part of supervision.
func runTestShim(args []string) int {
	parsed, err := ParseShimArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if parsed.Lifetime != nil {
		if err := HoldLifetime(*parsed.Lifetime); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := RunShim(ctx, parsed.Config); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestSupervisorPassesTheUnitManagerContract(t *testing.T) {
	testUnitManagerContract(t, func(_ *testing.T, runtimeDir string) UnitManager {
		return NewSupervisor(filepath.Join(runtimeDir, supervisorDirName))
	})
}

// testUnitManagerContract is what every unit manager must do for the exec
// manager above it, run through that manager against real shims: start,
// stop, the shim's exit status, and convergence across an agent restart.
// newUnits is called once per agent lifetime, with the runtime directory both
// lifetimes share.
func testUnitManagerContract(t *testing.T, newUnits func(t *testing.T, runtimeDir string) UnitManager) {
	t.Run("ExitStatus", func(t *testing.T) {
		agent := startContractAgent(t, newUnits, contractRuntimeDir(t), newContractAudit())
		exec := agent.run(t, "exit 7")
		// A command that exits non-zero reads failed, and either way the run is
		// over and carries the code the shim recorded.
		got := agent.waitFor(t, exec.ID, "the shim's exit status", settled)
		if got.ExitCode == nil || *got.ExitCode != 7 {
			t.Fatalf("exit code = %v, want 7: the shim's write is the exit status", got.ExitCode)
		}
	})

	t.Run("Stop", func(t *testing.T) {
		agent := startContractAgent(t, newUnits, contractRuntimeDir(t), newContractAudit())
		// A command that ignores SIGTERM, a child that inherits that, and a job
		// in a process group of its own — what an interactive shell makes of
		// `cmd &`. A stop has to end all three, which takes more than asking
		// and more than a group kill.
		// It says when the trap is in place, because a stop that lands before
		// it would be answered by SIGTERM alone.
		trapped := filepath.Join(t.TempDir(), "trapped")
		exec := agent.run(t, fmt.Sprintf("set -m; trap '' TERM; sleep 600 & : > %q; sleep 600; :", trapped))
		waitUntil(t, "the command to ignore SIGTERM", func() bool {
			_, err := os.Stat(trapped)
			return err == nil
		})
		running := agent.waitFor(t, exec.ID, "running", func(exec Exec) bool {
			return exec.Status == StatusRunning && exec.PID > 0
		})
		stopped, err := agent.manager.Stop(context.Background(), testCaller, exec.ID)
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
		if stopped.Status != StatusExited || !stopped.Stopped {
			t.Fatalf("stopped exec = %s (stopped %v), want exited and stopped", stopped.Status, stopped.Stopped)
		}
		status, err := agent.units.Status(context.Background(), exec.Unit)
		if err != nil {
			t.Fatalf("unit status: %v", err)
		}
		if status.Loaded {
			t.Fatalf("unit %s is still loaded after a stop", exec.Unit)
		}
		// The command, not only the shim: stopping a unit ends what it ran, all
		// of its session.
		waitUntil(t, "the stopped command's session to exit", func() bool {
			return sessionGone(int(running.PID))
		})
		// And the stop is the last word: what the unit going away reports
		// afterwards does not turn a requested stop into a lost exec.
		time.Sleep(200 * time.Millisecond)
		if got, _ := agent.manager.Get(context.Background(), exec.ID); got.Status != StatusExited || !got.Stopped {
			t.Fatalf("exec after the unit went away = %s (stopped %v), want exited and stopped", got.Status, got.Stopped)
		}
	})

	// A terminal's stop is a terminal going away. An interactive shell ignores
	// SIGTERM, so a stop that only asked would sit out the shim's whole grace
	// on every terminal deleted, relaunched or revived; it hangs up instead.
	t.Run("StopATerminal", func(t *testing.T) {
		bash, err := osexec.LookPath("bash")
		if err != nil {
			t.Skip("bash not available")
		}
		agent := startContractAgent(t, newUnits, contractRuntimeDir(t), newContractAudit())
		// The stop lands on the shell a terminal really holds: one at its
		// prompt, readline's handlers in place, with nothing more to write.
		// There only the SIGHUP can end it: the master's close (Hangup) waits
		// on output that never comes. Its rc file is too early for that: bash
		// only records a SIGHUP until readline has installed its handlers,
		// which it does after the rc file, and a stop landing there is the
		// hangup's case, StopATerminalAsItsShellStarts. The prompt is drawn
		// after those handlers are in place, so the test waits to see it.
		const prompt = "stop-me$ "
		rc := filepath.Join(t.TempDir(), "rc")
		if err := os.WriteFile(rc, fmt.Appendf(nil, "PS1=%q\n", prompt), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		exec, err := agent.manager.Create(ctx, testCaller, CreateRequest{
			Command: []string{bash, "--noprofile", "--rcfile", rc, "-i"},
			TTY:     true,
			Rows:    24,
			Cols:    80,
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if _, err := agent.manager.Start(ctx, testCaller, exec.ID); err != nil {
			t.Fatalf("start: %v", err)
		}
		running := agent.waitFor(t, exec.ID, "running", func(exec Exec) bool {
			return exec.Status == StatusRunning && exec.PID > 0
		})
		// Each read bounded on its own, so a slow prompt is reported with the
		// last screen read, not a context that ran out under the poll.
		var screen []string
		var screenErr error
		waitUntilSaying(t, "the shell's prompt", func() bool {
			readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancelRead()
			read, err := shimproxy.CallJSON[shimruntime.ScreenText](readCtx, running.SocketPath, http.MethodGet, "/screen", nil)
			if screenErr = err; err != nil {
				return false
			}
			screen = read.Lines
			return slices.ContainsFunc(screen, func(line string) bool {
				return strings.HasPrefix(line, strings.TrimSpace(prompt))
			})
		}, func() string { return fmt.Sprintf("screen %q, last error %v", screen, screenErr) })
		began := time.Now()
		if _, err := agent.manager.Stop(context.Background(), testCaller, exec.ID); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if took := time.Since(began); took >= shimStopGrace/2 {
			// The shim's log says whether it could read the shell's identity
			// and list its session; the shell's version, which one this was.
			version, _ := osexec.CommandContext(context.Background(), bash, "--version").Output() //nolint:gosec // the bash this test ran, asked its version.
			t.Fatalf("stopping a terminal took %s; an interactive shell has to be hung up, not waited out\n%s: %s\n%s",
				took, bash, firstLine(version), shimLog(agent.units, exec.Unit))
		}
		waitUntil(t, "the terminal's session to exit", func() bool {
			return sessionGone(int(running.PID))
		})
	})

	t.Run("StopATerminalAsItsShellStarts", func(t *testing.T) {
		bash, err := osexec.LookPath("bash")
		if err != nil {
			t.Skip("bash not available")
		}
		agent := startContractAgent(t, newUnits, contractRuntimeDir(t), newContractAudit())
		// A long inputrc widens that stretch from the millisecond or two a
		// fast machine gives it to one a stop through the shim reliably lands
		// in: readline reads it after the rc file, before the first prompt.
		inputrc := filepath.Join(t.TempDir(), "inputrc")
		if err := os.WriteFile(inputrc, []byte(strings.Repeat("set bell-style none\n", 200_000)), 0o600); err != nil {
			t.Fatal(err)
		}
		for try := range 5 {
			dir := t.TempDir()
			ready := filepath.Join(dir, "interactive")
			rc := filepath.Join(dir, "rc")
			if err := os.WriteFile(rc, fmt.Appendf(nil, ": > %q\n", ready), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			exec, err := agent.manager.Create(ctx, testCaller, CreateRequest{
				Command: []string{bash, "--noprofile", "--rcfile", rc, "-i"},
				Env:     map[string]string{"INPUTRC": inputrc},
				TTY:     true,
				Rows:    24,
				Cols:    80,
			})
			if err != nil {
				cancel()
				t.Fatalf("create: %v", err)
			}
			if _, err := agent.manager.Start(ctx, testCaller, exec.ID); err != nil {
				cancel()
				t.Fatalf("start: %v", err)
			}
			cancel()
			deadline := time.Now().Add(15 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("timed out waiting for the shell to run its rc file")
				}
				time.Sleep(time.Millisecond)
			}
			began := time.Now()
			if _, err := agent.manager.Stop(context.Background(), testCaller, exec.ID); err != nil {
				t.Fatalf("stop: %v", err)
			}
			if took := time.Since(began); took >= shimStopGrace/2 {
				t.Fatalf("try %d: stopping a terminal as its shell started took %s; it has to be hung up, not waited out", try, took)
			}
		}
	})

	// A process started outside the manager — a rex run's launcher — is
	// adopted into a unit the manager then stops like its own, everything in
	// it included. A manager with no rex runs says so.
	t.Run("Adopt", func(t *testing.T) {
		units := newUnits(t, contractRuntimeDir(t))
		// It ignores the polite signals, so its stop takes the scope's whole
		// grace and two stops meet on one job.
		//nolint:gosec // G204: a fixed script this test wrote.
		cmd := osexec.CommandContext(t.Context(), "/bin/sh", "-c", "trap '' TERM HUP; sleep 600 & wait")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waited := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(waited)
		}()
		unit := "discobox-exec-ex_adopt" + strconv.Itoa(os.Getpid())
		err := units.Adopt(t.Context(), AdoptRequest{ID: "ex_adopt", Unit: unit, PID: cmd.Process.Pid})
		if errors.Is(err, errors.ErrUnsupported) {
			t.Skip("this unit manager has no rex runs")
		}
		if err != nil {
			t.Fatalf("adopt: %v", err)
		}
		status, err := units.Status(t.Context(), unit+scopeType)
		if err != nil || !status.Loaded || !status.Active {
			t.Fatalf("adopted unit: %+v, %v", status, err)
		}
		// A run's end and a caller's stop meet on one scope: systemd merges
		// them into one job, and both stops return when it ends.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		stopped := make(chan error, 2)
		for range 2 {
			go func() { stopped <- units.Stop(ctx, unit+scopeType) }()
		}
		for range 2 {
			if err := <-stopped; err != nil {
				t.Fatalf("stop: %v", err)
			}
		}
		select {
		case <-waited:
		case <-time.After(15 * time.Second):
			t.Fatal("the adopted process outlived its unit's stop")
		}
	})

	t.Run("WhatTheCommandLeftEndsWithTheExec", func(t *testing.T) {
		// It waits out the shim's linger, so it runs beside the others.
		t.Parallel()
		agent := startContractAgent(t, newUnits, contractRuntimeDir(t), newContractAudit())
		// `nohup server &` from a shell with job control, as a terminal's is:
		// a job in a process group of its own, left running in the command's
		// session after the command itself returned, and one that ignores
		// SIGTERM. An exec owns everything it started (#1579), so it ends with
		// the exec's unit, whichever manager runs it.
		unit, pid := leaveRunning(t, agent, `set -m; nohup sh -c 'trap "" TERM; echo $$ > %q; while :; do sleep 1; done' </dev/null >/dev/null 2>&1 &`)
		waitForUnitToEnd(t, agent, unit, pid)
	})

	t.Run("WhatALeftoverStartsLaterEndsWithTheExec", func(t *testing.T) {
		// It waits out the shim's linger, so it runs beside the others.
		t.Parallel()
		agent := startContractAgent(t, newUnits, contractRuntimeDir(t), newContractAudit())
		// A job the command left running starts a server a second after the
		// command returned, then goes on a little longer and exits. The server
		// was not alive when the command exited, and it ignores SIGTERM, so it
		// ends with the exec only if the shim learned of it while its starter
		// was still there, and still knows it once the SIGTERM has ended
		// everything it knew before. The starter stays past the next listing
		// on purpose: one that exits right after the fork escapes the
		// Supervisor, which is best effort there (#3142).
		unit, pid := leaveRunning(t, agent, `(sleep 1; nohup sh -c 'trap "" TERM; echo $$ > %q; while :; do sleep 1; done' </dev/null >/dev/null 2>&1 & sleep 3) </dev/null >/dev/null 2>&1 &`)
		waitForUnitToEnd(t, agent, unit, pid)
	})

	t.Run("WhatALeftoverHoldingTheOutputStartsEndsWithTheExec", func(t *testing.T) {
		t.Parallel()
		agent := startContractAgent(t, newUnits, contractRuntimeDir(t), newContractAudit())
		// The same, but the job keeps the exec's output open until it exits,
		// so the exit is not published, and the linger not begun, until after
		// the server started and the job that proves the session is gone. The
		// server is known only if the shim listed the session again while the
		// output was still draining.
		unit, pid := leaveRunning(t, agent, `(sleep 1; nohup sh -c 'trap "" TERM; echo $$ > %q; while :; do sleep 1; done' </dev/null >/dev/null 2>&1 & sleep 3) &`)
		waitForUnitToEnd(t, agent, unit, pid)
	})

	t.Run("ConvergesAfterAgentRestart", func(t *testing.T) {
		runtimeDir := contractRuntimeDir(t)
		audit := newContractAudit()
		release := filepath.Join(t.TempDir(), "release")
		first := startContractAgent(t, newUnits, runtimeDir, audit)
		survivor := first.run(t, "sleep 600")
		finisher := first.run(t, fmt.Sprintf("while [ ! -e %q ]; do sleep 0.05; done; exit 3", release))
		isRunning := func(exec Exec) bool { return exec.Status == StatusRunning && exec.PID > 0 }
		survivorCommand := first.waitFor(t, survivor.ID, "running", isRunning).PID
		first.waitFor(t, finisher.ID, "running", isRunning)
		// The agent goes away. Its shims do not.
		first.stop()

		second := startContractAgent(t, newUnits, runtimeDir, audit)
		if got, _ := second.manager.Get(context.Background(), survivor.ID); got.Status != StatusRunning {
			t.Fatalf("an exec still running across the restart reads %s", got.Status)
		}

		// An ordinary exit, which the shim writes.
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		got := second.waitFor(t, finisher.ID, "the exit after the restart", settled)
		if got.ExitCode == nil || *got.ExitCode != 3 {
			t.Fatalf("exit code = %v, want 3", got.ExitCode)
		}

		// An end the shim could not write: only the unit manager can report it.
		status, err := second.units.Status(context.Background(), survivor.Unit)
		if err != nil || !status.Loaded || status.PID <= 0 {
			t.Fatalf("surviving unit = %+v, %v; want a loaded unit with its shim's pid", status, err)
		}
		if err := syscall.Kill(int(status.PID), syscall.SIGKILL); err != nil {
			t.Fatalf("kill the shim: %v", err)
		}
		second.waitFor(t, survivor.ID, "the killed shim's exec to read lost", func(exec Exec) bool {
			return exec.Status == StatusLost
		})
		// A shim that went without ending its command does not leave it behind.
		waitUntil(t, "the killed shim's command to exit", func() bool {
			return sessionGone(int(survivorCommand))
		})
	})
}

// shimLog is what a unit's shim logged, for a failure to show. Only the
// Supervisor keeps it in a file; it removes one the shim wrote nothing to.
func shimLog(units UnitManager, unit string) string {
	supervisor, ok := units.(*Supervisor)
	if !ok {
		return "shim log: in the journal of unit " + unit
	}
	data, err := os.ReadFile(supervisor.logPath(unit))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "shim log: empty (the shim logged nothing)"
	case err != nil:
		return "shim log: " + err.Error()
	}
	return "shim log:\n" + string(data)
}

// firstLine is the first line of out.
func firstLine(out []byte) string {
	line, _, _ := strings.Cut(string(out), "\n")
	return line
}

// sessionGone reports whether nothing in session sid is alive.
func sessionGone(sid int) bool {
	members, err := sessionMembers(sid)
	return err == nil && len(members) == 0
}

// What a command left running is listed again only while one process already
// known to be in its session is still there: that process is what proves the
// session id was not reused by another session, whose processes an exec must
// never signal. Once every known process has gone, nothing is listed, however
// much the session still holds — the shim then sends nothing.
func TestSessionMembersAreListedOnlyWhileAKnownMemberProvesTheSession(t *testing.T) {
	cmd := osexec.CommandContext(t.Context(), "sh", "-c", "sleep 600 & sleep 600 & wait") //nolint:gosec // a fixed command, as a session with members of its own.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = killSession(sid)
		_ = cmd.Wait()
	})
	var sleeps []member
	waitUntil(t, "both sleeps to start", func() bool {
		members, err := sessionMembers(sid)
		if err != nil {
			return false
		}
		sleeps = slices.DeleteFunc(members, func(m member) bool { return m.pid == sid })
		return len(sleeps) == 2
	})
	known, other := sleeps[:1], sleeps[1]

	if got := sessionMembersProvenBy(sid, known); len(got) != 3 {
		t.Fatalf("listed %v while a known member is alive; want all three of the session", got)
	}

	if err := syscall.Kill(known[0].pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the known member to end", func() bool { return !anyStillInSession(sid, known) })
	if !anyStillInSession(sid, []member{other}) {
		t.Fatal("the session should still hold a member the caller does not know")
	}
	if got := sessionMembersProvenBy(sid, known); got != nil {
		t.Fatalf("listed %v once no known member is left; want nothing", got)
	}
}

// A shim that went without recording its command's exit has the command's
// session ended — but only while the pid is still that command. The shim may
// have gone while the agent was down, or before a reboot left its unit behind,
// and by then the number can be another exec's command, which also leads a
// session of its own.
func TestOrphanedCommandIsEndedOnlyWhileItIsStillThatCommand(t *testing.T) {
	dir := t.TempDir()
	start := func(t *testing.T) *osexec.Cmd {
		t.Helper()
		cmd := osexec.CommandContext(t.Context(), "sleep", "600") //nolint:gosec // a fixed command, as a stand-in for an orphaned exec.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd
	}
	identity := func(t *testing.T, pid int) string {
		t.Helper()
		id, err := processIdentity(pid)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	orphanAs := func(t *testing.T, status Status, pid int, identity string) unitState {
		t.Helper()
		started := time.Now().UTC()
		runtimePath := filepath.Join(dir, fmt.Sprintf("%d.json", pid))
		if err := writeRuntime(runtimePath, Exec{ID: "ex", Status: status, PID: int64(pid), ProcessIdentity: identity, StartedAt: &started}); err != nil {
			t.Fatal(err)
		}
		return unitState{RuntimePath: runtimePath}
	}
	orphan := func(t *testing.T, pid int, identity string) unitState {
		t.Helper()
		return orphanAs(t, StatusRunning, pid, identity)
	}

	other := start(t)
	// Recorded for some earlier process: the number was reused. Not a near
	// miss — an identity is exact, so any other value is another process.
	endOrphanedCommand(orphan(t, other.Process.Pid, identity(t, other.Process.Pid)+"0"))
	time.Sleep(100 * time.Millisecond)
	if sessionGone(other.Process.Pid) {
		t.Fatal("a process that reused an orphan's pid was killed")
	}

	// A session whose leader is gone, with a member still running: what
	// another exec looks like after its command started a server and exited.
	// The orphan's record cannot say whose session that is any more.
	// Its identity is the real one, taken while it ran, so the record would
	// match if the leader were still there.
	leaderless := osexec.CommandContext(t.Context(), "sh", "-c", "sleep 600 & read _; exit 0") //nolint:gosec // a fixed command.
	leaderless.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	release, err := leaderless.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := leaderless.Start(); err != nil {
		t.Fatal(err)
	}
	sid := leaderless.Process.Pid
	t.Cleanup(func() { _ = killSession(sid) })
	leaderIdentity := identity(t, sid)
	release.Close()
	if err := leaderless.Wait(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the leaderless session's member", func() bool { return !sessionGone(sid) })
	endOrphanedCommand(orphan(t, sid, leaderIdentity))
	time.Sleep(100 * time.Millisecond)
	if sessionGone(sid) {
		t.Fatal("a session whose leader was gone was killed on the strength of an old record")
	}

	command := start(t)
	endOrphanedCommand(orphan(t, command.Process.Pid, identity(t, command.Process.Pid)))
	waitUntil(t, "the orphaned command to be killed", func() bool {
		return sessionGone(command.Process.Pid)
	})

	// A record the agent already demoted to lost, the shim having gone first:
	// lost is the shim's end, not the command's, which is still to be ended.
	lost := start(t)
	endOrphanedCommand(orphanAs(t, StatusLost, lost.Process.Pid, identity(t, lost.Process.Pid)))
	waitUntil(t, "the lost record's command to be killed", func() bool {
		return sessionGone(lost.Process.Pid)
	})

	// One whose command recorded its own end is left alone: its pid may be
	// someone else's by now.
	exited := start(t)
	endOrphanedCommand(orphanAs(t, StatusExited, exited.Process.Pid, identity(t, exited.Process.Pid)))
	time.Sleep(100 * time.Millisecond)
	if sessionGone(exited.Process.Pid) {
		t.Fatal("the session of a command that recorded its own exit was killed")
	}
}

// contractAgent is one lifetime of an agent: a unit manager, the exec manager
// over it, and the watcher converging the two.
type contractAgent struct {
	units   UnitManager
	manager *Manager
	audit   *contractAudit
	stop    func()
}

func startContractAgent(t *testing.T, newUnits func(*testing.T, string) UnitManager, runtimeDir string, audit *contractAudit) *contractAgent {
	t.Helper()
	units := newUnits(t, runtimeDir)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: t.TempDir(),
		RuntimeDir:  runtimeDir,
		Units:       units,
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	watcher := NewWatcher(WatcherConfig{Manager: manager, Logger: slog.New(slog.DiscardHandler)})
	go func() {
		defer close(done)
		watcher.Run(ctx)
	}()
	agent := &contractAgent{units: units, manager: manager, audit: audit}
	var stopped bool
	agent.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		<-done
	}
	t.Cleanup(agent.stop)
	// Whatever a test leaves running is stopped, through the unit manager
	// whichever lifetime it was started under.
	t.Cleanup(func() {
		for _, exec := range manager.List(context.Background()) {
			_ = units.Stop(context.Background(), exec.Unit)
		}
	})
	return agent
}

// run starts a shell command as an exec, the way the API does: create, then
// start.
func (a *contractAgent) run(t *testing.T, script string) Exec {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	exec, err := a.manager.Create(ctx, testCaller, CreateRequest{Command: []string{"sh", "-c", script}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := a.manager.Start(ctx, testCaller, exec.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	return exec
}

// waitFor waits on what the agent last *observed* of an exec, never asking the
// manager: a read refreshes the exec itself, and what this contract is about
// is that the agent converges with nobody asking (ADR 0115).
func (a *contractAgent) waitFor(t *testing.T, id, what string, done func(Exec) bool) Exec {
	t.Helper()
	var last Exec
	waitUntilSaying(t, what, func() bool {
		exec, ok := a.audit.latest(id)
		last = exec
		return ok && done(exec)
	}, func() string {
		return fmt.Sprintf("last read %s (exit code %v, error %q)", last.Status, last.ExitCode, last.Error)
	})
	return last
}

// leaveRunning runs script, which starts something in the background that
// writes its pid to the file named by script's %q, and returns; it gives the
// exec's unit and that pid once the command has settled. The process is killed
// when the test ends, in case the exec did not end it and it is still that
// process.
func leaveRunning(t *testing.T, agent *contractAgent, script string) (unit string, pid int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "server.pid")
	exec := agent.run(t, fmt.Sprintf(script, pidFile))
	agent.waitFor(t, exec.ID, "the command to return", settled)
	waitUntil(t, "the background process to record its pid", func() bool {
		data, err := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && pid > 0
	})
	identity, err := processIdentity(pid)
	if err != nil {
		t.Fatalf("background process (pid %d) gone before its exec ended: %v", pid, err)
	}
	// Only while it is still that process: on a passing run it ended long
	// ago, and the number may be someone else's by now.
	t.Cleanup(func() {
		if current, err := processIdentity(pid); err == nil && current == identity {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return exec.Unit, pid
}

// waitForUnitToEnd waits past the shim's linger for unit to unload, and fails
// if pid outlived it.
func waitForUnitToEnd(t *testing.T, agent *contractAgent, unit string, pid int) {
	t.Helper()
	limit := exitLingerTimeout + 30*time.Second
	deadline := time.Now().Add(limit)
	for {
		status, err := agent.units.Status(context.Background(), unit)
		if err == nil && !status.Loaded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unit %s still loaded %s after its command returned", unit, limit)
		}
		time.Sleep(250 * time.Millisecond)
	}
	// A process that has exited counts as ended though nothing has reaped it
	// yet: its parent is gone, and a box without a reaping init — a test
	// container — may keep its zombie.
	waitUntil(t, fmt.Sprintf("the background process (pid %d) to end with its exec", pid), func() bool {
		info, err := inspectProcess(pid)
		return err != nil || info.exited
	})
}

// contractAudit is the agent's store as the contract needs it: durable
// records that outlive an agent lifetime, and the latest status each exec was
// observed at. The watcher writes it from its own goroutine.
type contractAudit struct {
	mu       sync.Mutex
	records  map[string]Exec
	observed map[string]Exec
}

func newContractAudit() *contractAudit {
	return &contractAudit{records: map[string]Exec{}, observed: map[string]Exec{}}
}

func (a *contractAudit) latest(id string) (Exec, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	exec, ok := a.observed[id]
	return cloneExec(exec), ok
}

func (a *contractAudit) RecordExecEvent(context.Context, string, execcaller.Caller, string, string, map[string]any) error {
	return nil
}

func (a *contractAudit) ObserveExec(_ context.Context, exec Exec) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.observed[exec.ID] = cloneExec(exec)
	return nil
}

func (a *contractAudit) SaveExecRecord(_ context.Context, exec Exec) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.records[exec.ID]; !ok {
		a.records[exec.ID] = cloneExec(exec)
	}
	return nil
}

func (a *contractAudit) LoadExecRecords(context.Context) ([]Exec, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Exec, 0, len(a.records))
	for _, exec := range a.records {
		out = append(out, cloneExec(exec))
	}
	return out, nil
}

func (a *contractAudit) LoadExecRecord(_ context.Context, id string) (Exec, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	exec, ok := a.records[id]
	return cloneExec(exec), ok, nil
}

func (a *contractAudit) DeleteExecEventsBefore(context.Context, time.Time) error {
	return nil
}

func (a *contractAudit) DeleteExecRecord(_ context.Context, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.records, id)
	delete(a.observed, id)
	return nil
}

// contractRuntimeDir is short on purpose: a shim's socket lives in it, and a
// Unix socket path has a length limit t.TempDir's nested names can exceed.
func contractRuntimeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// An exec's start is when its process started, not when the shim finished
// typing its startup command into it. The shim waits for a line editor before
// it types — up to a bound, for a program that never runs one — and a start
// stamped after that wait sits seconds from the kernel's, which is what the
// supervisor checks a pid against before it kills anything (isCommand).
func TestShimRecordsTheStartBeforeTypingTheStartupCommand(t *testing.T) {
	dir := shimDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	socketPath := filepath.Join(dir, "shim.sock")
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunShim(ctx, ShimConfig{
			ExecID: "exec_started",
			// No line editor ever takes this terminal, so the shim waits its
			// whole bound before typing.
			Command:        []string{"sleep", "30"},
			StartupCommand: []string{"true"},
			Workdir:        dir,
			SocketPath:     socketPath,
			RuntimePath:    filepath.Join(dir, "runtime.json"),
			Rows:           24,
			Cols:           80,
			TTY:            true,
		})
	}()
	asked := time.Now()
	started, err := shimproxy.StartJSON[Exec](ctx, socketPath)
	if err != nil {
		t.Fatalf("start shim: %v", err)
	}
	if started.StartedAt == nil {
		t.Fatal("no start recorded")
	}
	if late := started.StartedAt.Sub(asked); late > time.Second {
		t.Fatalf("start recorded %s after the shim was asked to start; it must be the process's start", late)
	}
	if started.ProcessIdentity == "" || !isCommand(int(started.PID), started.ProcessIdentity) {
		t.Fatalf("the recorded identity %q does not identify the running command", started.ProcessIdentity)
	}
	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
}

// A shim records its own pid and identity in the unit it locks. The agent
// puts the unit in place before the shim starts and writes the pid once it
// has, but it can die in between, and a held unit naming no shim is one
// nothing could stop.
func TestAShimRecordsItselfInItsUnit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit.lock")
	written := unitState{StartedAt: time.Now().UTC().Truncate(time.Second), RuntimePath: "/run/discobox/execs/ex.json"}
	data, err := json.Marshal(written)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := holdLifetime(file.Fd()); err != nil {
		t.Fatalf("hold lifetime: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got unitState
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unit after the shim wrote it: %v (%q)", err, raw)
	}
	want, _ := processIdentity(os.Getpid())
	if got.PID != os.Getpid() || got.Identity != want {
		t.Fatalf("unit names pid %d identity %q, want this process: %d %q", got.PID, got.Identity, os.Getpid(), want)
	}
	if got.RuntimePath != written.RuntimePath || !got.StartedAt.Equal(written.StartedAt) {
		t.Fatalf("the shim lost what the agent wrote: %+v", got)
	}
}

// Stop signals a unit's pid only while it is still the shim the unit
// recorded. A held lock and a pid in a file say nothing about what the number
// is now.
func TestStopSignalsOnlyTheShimTheUnitRecorded(t *testing.T) {
	sv := NewSupervisor(filepath.Join(t.TempDir(), supervisorDirName))
	if err := os.MkdirAll(sv.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stranger := osexec.CommandContext(t.Context(), "sleep", "600") //nolint:gosec // a fixed command.
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stranger.Process.Kill()
		_ = stranger.Wait()
	})
	identity, err := processIdentity(stranger.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	const unit = "discobox-exec-ex_reused"
	data, err := json.Marshal(unitState{PID: stranger.Process.Pid, Identity: identity + "0", StartedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sv.lockPath(unit), data, 0o600); err != nil {
		t.Fatal(err)
	}
	// The lock is held, as a live shim would hold it — by this test.
	holder, err := os.Open(sv.lockPath(unit))
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if ok, err := lockFile(holder, true, false); err != nil || !ok {
		t.Fatalf("take the lock: %v %v", ok, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = sv.Stop(ctx, unit)
	// Still running, not merely unreaped: a zombie answers signal 0 too.
	time.Sleep(100 * time.Millisecond)
	if _, err := processIdentity(stranger.Process.Pid); err != nil {
		t.Fatalf("Stop signaled a process the unit did not record: %v", err)
	}
	if pid, err := sv.shim(context.Background(), unit); err != nil || pid != 0 {
		t.Fatalf("shim = %d, %v; want none for a pid whose identity moved on", pid, err)
	}
}

// The agent and the shim both write a unit's record, and their records need
// not be the same length — one may have read the shim's identity and the other
// not. Whatever order the writes land in, the file holds one whole record.
func TestAUnitRecordIsNeverTorn(t *testing.T) {
	file, err := os.OpenFile(filepath.Join(t.TempDir(), "unit.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	long := unitState{PID: 4242, Identity: "a7b30f68-cade-46d7-b516-911b9b767af8:434698162", RuntimePath: "/run/discobox/execs/ex_1.json"}
	short := unitState{PID: 4242, RuntimePath: "/run/discobox/execs/ex_1.json"}
	for _, order := range [][]unitState{{long, short}, {short, long}} {
		for _, state := range order {
			if err := writeUnitState(int(file.Fd()), state); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := os.ReadFile(file.Name())
		if err != nil {
			t.Fatal(err)
		}
		// Every record the same size is what makes a torn one impossible: no
		// write is followed by a truncate, so no writer can cut another's
		// record short or leave a longer one's tail behind it.
		if len(raw) != unitRecordSize {
			t.Fatalf("record is %d bytes, want every record exactly %d", len(raw), unitRecordSize)
		}
		var got unitState
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("record after writing %d then %d bytes is not whole: %v", len(order[0].Identity), len(order[1].Identity), err)
		}
		if got != order[1] {
			t.Fatalf("record = %+v, want the last written, %+v", got, order[1])
		}
	}
}
