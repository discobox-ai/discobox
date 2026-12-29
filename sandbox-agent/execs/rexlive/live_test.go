//go:build linux

// Package rexlive runs terminal execs under a real rex-server, as a box with
// the rex feature does (ADR 26-12-08-817): the exec manager, the box's
// discobox-rex-user.service, systemd for the run's scope, and the launcher and keeper
// in processes of their own. It is its own package because the keeper writes the
// transcript through the agent's store, which imports execs.
package rexlive_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
)

// rexEnv opts in, as for the rex conformance tests: these need root,
// systemd, and discobox-rex-user.service running.
const rexEnv = "DISCOBOX_TEST_REX"

// TestMain makes this binary the launcher a block runs, as the agent's own
// binary is in a box.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == rexexec.LauncherCommand {
		os.Exit(execs.RunRexLauncher(os.Args[2], os.Args[3]))
	}
	// And the keeper a run's unit runs.
	if len(os.Args) == 3 && os.Args[1] == execs.KeeperCommand {
		os.Exit(execs.RunRexKeeper(os.Args[2], func(ctx context.Context, path string) (execs.RexKeeperStore, error) {
			return agentstore.Open(ctx, path)
		}))
	}
	os.Exit(m.Run())
}

type box struct {
	manager *execs.Manager
	rex     *rexexec.Runtime
	store   *agentstore.Store
	// stop ends this agent: its rex connection and its store.
	stop func()
}

func newBox(t *testing.T) box {
	t.Helper()
	if os.Getenv(rexEnv) == "" {
		t.Skipf("set %s, and run as root with discobox-rex-user.service running, to run execs under rex", rexEnv)
	}
	if os.Geteuid() != 0 {
		t.Fatal("rex runs need root: the launcher is adopted into a scope of its own")
	}
	if _, err := os.Stat(rexexec.ServerSocket); err != nil {
		t.Fatalf("discobox-rex-user.service is not running: %v", err)
	}
	// Short: a Unix socket's path has about a hundred bytes.
	dir, err := os.MkdirTemp("", "rexlive")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return reopenBox(t, dir, provisionspec.StateReady)
}

// reopenBox starts an agent over a box's state, as a restart does, with the
// box's rex feature in state: one other than ready is still provisioning,
// and stays so.
func reopenBox(t *testing.T, dir string, feature provisionspec.State) box {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	databasePath := filepath.Join(dir, "agent.db")
	store, err := agentstore.Open(ctx, databasePath)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		cancel()
		_ = store.Close()
	})
	t.Cleanup(stop)
	launcher, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var manager *execs.Manager
	rex := rexexec.New(rexexec.Config{
		// Its own, not a box agent's: one may be running here.
		LaunchSocket: filepath.Join(dir, "launch.sock"),
		Launcher:     launcher,
		Label:        "rexlive",
		Feature:      func() (provisionspec.State, bool) { return feature, true },
		AwaitFeature: func(ctx context.Context) error {
			if feature == provisionspec.StateReady {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		},
		Adopt: func(ctx context.Context, unit string, pid int) error {
			return manager.AdoptRun(ctx, unit, pid)
		},
		Keep: func(ctx context.Context, spec rexexec.KeeperSpec) error {
			return manager.KeepRun(ctx, spec)
		},
		// The box's unit, which CI runs as root with restore off; no unit
		// control, so the test's runtime takes the session as it is.
		InRexGroup: func(pid int) bool {
			data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
			return err == nil && strings.HasSuffix(strings.TrimSpace(string(data)), "/"+rexexec.Unit)
		},
		// No Runs, so no sweep: the session may be a box agent's, whose
		// blocks are not this test's to close.
		Record: func(caller execcaller.Caller) rexexec.ClientRecorder { return manager.RexClient(caller) },
	})
	go rex.Run(ctx)
	manager, err = execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot:  dir,
		RuntimeDir:   filepath.Join(dir, "execs"),
		DatabasePath: databasePath,
		Units:        execs.NewSystemdRunner(),
		Audit:        store,
		Logs:         store,
		Rex:          rex,
		RexStore:     store,
	})
	if err != nil {
		t.Fatal(err)
	}
	return box{manager: manager, rex: rex, store: store, stop: stop}
}

// start creates and starts a terminal, which goes to rex: a bash, or with a
// startup command the user's login shell, which it is typed into.
func (b box) start(t *testing.T, startup ...string) execs.Exec {
	t.Helper()
	ctx := t.Context()
	req := execs.CreateRequest{
		Command: []string{"/bin/bash", "--norc", "--noprofile", "-i"},
		Env:     map[string]string{"PS1": "rexlive$ ", "TERM": "xterm-256color"},
		TTY:     true,
		Rows:    24,
		Cols:    100,
	}
	if len(startup) > 0 {
		req.Command, req.Shell, req.StartupCommand = nil, true, startup
	}
	created, err := b.manager.Create(ctx, testCaller, req)
	if err != nil {
		t.Fatal(err)
	}
	if created.Runtime != execs.RuntimeRex {
		t.Fatalf("a terminal went to %q, not rex", created.Runtime)
	}
	started, err := b.manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != execs.StatusRunning || started.BlockID == "" || started.PID == 0 {
		t.Fatalf("started: %+v", started)
	}
	t.Cleanup(func() { _ = b.manager.Delete(context.WithoutCancel(ctx), testCaller, created.ID) })
	return started
}

func (b box) send(t *testing.T, id string, parts ...shimruntime.InputPart) {
	t.Helper()
	if err := b.manager.Input(t.Context(), testCaller, id, parts); err != nil {
		t.Fatal(err)
	}
}

// awaitScreen waits for a line of the screen to be want, which is what a
// command prints rather than the command line typed to print it.
func (b box) awaitScreen(t *testing.T, id, want string) shimruntime.ScreenText {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		screen, err := b.manager.Screen(t.Context(), id, 0)
		if err == nil && slices.Contains(screen.Lines, want) {
			return screen
		}
		if time.Now().After(deadline) {
			t.Fatalf("screen never showed %q: %q, %v", want, screen.Lines, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (b box) awaitEnd(t *testing.T, id string) execs.Exec {
	t.Helper()
	ended, err := b.manager.WaitForExit(t.Context(), id, 20*time.Second, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("%v: %+v", err, ended)
	}
	return ended
}

func unitActive(t *testing.T, unit string) bool {
	t.Helper()
	return exec.CommandContext(t.Context(), "systemctl", "is-active", "--quiet", unit).Run() == nil
}

func cgroupOf(t *testing.T, pid int64) string {
	t.Helper()
	data, err := os.ReadFile("/proc/" + strconv.FormatInt(pid, 10) + "/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// A terminal runs in a scope of its own, its startup command typed once its
// line editor is up; it is read, typed into and waited on as on the shim; its
// exit is recorded by its launcher; and its transcript is what it printed.
func TestTerminalUnderRex(t *testing.T) {
	b := newBox(t)
	run := b.start(t, "echo", "from-startup")
	scope := run.Unit + ".scope"
	if got := cgroupOf(t, run.PID); !strings.HasSuffix(got, "/"+scope) {
		t.Fatalf("program's cgroup is %q, not %s", got, scope)
	}
	b.awaitScreen(t, run.ID, "from-startup")

	// The title is read while the command still holds the foreground: a login
	// shell's own prompt may retitle the terminal (Ubuntu's root .bashrc puts
	// user@host: dir there).
	b.send(t, run.ID, shimruntime.InputPart{Text: "printf '\\033]0;rex title\\007'; echo sum-$((40+2)); sleep 2; echo slept-$((1+1))"}, shimruntime.InputPart{Key: "Enter"})
	screen := b.awaitScreen(t, run.ID, "sum-42")
	if screen.Rows != 24 || screen.Cols != 100 {
		t.Fatalf("size %dx%d", screen.Rows, screen.Cols)
	}
	for i := 0; ; i++ {
		got, _ := b.manager.Get(context.Background(), run.ID)
		if got.Title == "rex title" {
			break
		}
		if i == 100 {
			t.Fatalf("title %q: %+v", got.Title, got)
		}
		time.Sleep(50 * time.Millisecond)
	}
	b.awaitScreen(t, run.ID, "slept-2")
	waited, err := b.manager.AwaitTerminal(t.Context(), run.ID, execs.ShimWait{QuietSeconds: 1, TimeoutSeconds: 10})
	if err != nil || waited.Reason != "quiet" {
		t.Fatalf("wait: %+v, %v", waited, err)
	}

	// C-c reaches the foreground program, not the shell.
	b.send(t, run.ID, shimruntime.InputPart{Text: "sleep 600; echo after-sleep"}, shimruntime.InputPart{Key: "Enter"})
	time.Sleep(300 * time.Millisecond)
	b.send(t, run.ID, shimruntime.InputPart{Key: "C-c"})
	b.send(t, run.ID, shimruntime.InputPart{Text: "echo interrupted"}, shimruntime.InputPart{Key: "Enter"})
	screen = b.awaitScreen(t, run.ID, "interrupted")
	if slices.Contains(screen.Lines, "after-sleep") {
		t.Fatalf("C-c did not interrupt: %q", screen.Lines)
	}

	// A scrollback far longer than one format call is read from its end:
	// the screen and the last of the scrollback are the output's last rows.
	b.send(t, run.ID, shimruntime.InputPart{Text: "seq -f 'row-%06g' 1 60000; echo seq-done"}, shimruntime.InputPart{Key: "Enter"})
	b.awaitScreen(t, run.ID, "seq-done")
	long, err := b.manager.Screen(t.Context(), run.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(long.Scrollback) != 50 || !slices.Contains(long.Lines, "row-060000") || long.Scrollback[len(long.Scrollback)-1] == "" {
		t.Fatalf("long scrollback: %d rows ending %q, screen %q", len(long.Scrollback), long.Scrollback[len(long.Scrollback)-1:], long.Lines)
	}

	b.send(t, run.ID, shimruntime.InputPart{Text: "exit 7"}, shimruntime.InputPart{Key: "Enter"})
	ended := b.awaitEnd(t, run.ID)
	// As a shim records it: a non-zero exit is a failure, with its code.
	if ended.Status != execs.StatusFailed || ended.ExitCode == nil || *ended.ExitCode != 7 || ended.Error != "exit status 7" {
		t.Fatalf("ended: %s, code %v, %q", ended.Status, ended.ExitCode, ended.Error)
	}

	entries, err := b.manager.Logs(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var output, input strings.Builder
	for _, entry := range entries {
		switch entry.Stream {
		case execs.LogStreamStdout:
			output.Write(entry.Data)
		case execs.LogStreamInput:
			input.Write(entry.Data)
		}
	}
	for _, want := range []string{"from-startup", "sum-42", "interrupted"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("transcript has no %q: %q", want, output.String())
		}
	}
	if strings.Contains(output.String(), "GHOSTSNP") || strings.Contains(output.String(), "\x1b_rex1;") {
		t.Errorf("transcript carries rex's own: %q", output.String())
	}
	if !strings.Contains(input.String(), "exit 7") {
		t.Errorf("transcript's input has no exit: %q", input.String())
	}
}

// Stopping a run ends everything it started, not only its program.
func TestStopEndsTheRunsTree(t *testing.T) {
	b := newBox(t)
	run := b.start(t)
	scope := run.Unit + ".scope"
	b.awaitScreen(t, run.ID, "rexlive$")
	// Out of the shell's job table and session, deaf to the hangup the
	// shell's end sends: only the scope's stop can end it.
	b.send(t, run.ID, shimruntime.InputPart{Text: "nohup setsid sleep 6007 >/dev/null 2>&1 & disown; echo spawned"}, shimruntime.InputPart{Key: "Enter"})
	b.awaitScreen(t, run.ID, "spawned")
	// The shell prints "spawned" without waiting for the background job, which
	// still has to run nohup and setsid before it is the sleep.
	deadline := time.Now().Add(15 * time.Second)
	for !detachedSleepRuns(t) {
		if time.Now().After(deadline) {
			t.Fatal("the detached sleep never started")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := b.manager.Stop(t.Context(), testCaller, run.ID); err != nil {
		t.Fatal(err)
	}
	b.awaitEnd(t, run.ID)
	deadline = time.Now().Add(15 * time.Second)
	for unitActive(t, scope) || detachedSleepRuns(t) {
		if time.Now().After(deadline) {
			t.Fatalf("%s or its detached sleep outlived the stop", scope)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func detachedSleepRuns(t *testing.T) bool {
	t.Helper()
	return exec.CommandContext(t.Context(), "pgrep", "-fx", "sleep 6007").Run() == nil
}

// A run outlives the agent: what it prints while there is none is in its
// transcript, and the next agent reads, types into and sees the end of the
// same run.
func TestRunOutlivesTheAgent(t *testing.T) {
	first := newBox(t)
	run := first.start(t)
	first.awaitScreen(t, run.ID, "rexlive$")
	first.send(t, run.ID, shimruntime.InputPart{Text: "sleep 1; echo while-down"}, shimruntime.InputPart{Key: "Enter"})
	dir := filepath.Dir(filepath.Dir(run.RuntimePath))
	first.stop()

	time.Sleep(2 * time.Second)
	// The restarted agent provisions again: its runs are read and typed into
	// while the rex feature is still being provisioned.
	next := reopenBox(t, dir, provisionspec.StatePending)
	got, ok := next.manager.Get(context.Background(), run.ID)
	if !ok || got.Status != execs.StatusRunning || got.BlockID != run.BlockID {
		t.Fatalf("after the restart: %+v, %v", got, ok)
	}
	next.awaitScreen(t, run.ID, "while-down")
	next.send(t, run.ID, shimruntime.InputPart{Text: "echo after-restart; exit 3"}, shimruntime.InputPart{Key: "Enter"})
	ended := next.awaitEnd(t, run.ID)
	if ended.ExitCode == nil || *ended.ExitCode != 3 {
		t.Fatalf("ended: %+v", ended)
	}
	entries, err := next.manager.Logs(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, entry := range entries {
		if entry.Stream == execs.LogStreamStdout {
			output.Write(entry.Data)
		}
	}
	for _, want := range []string{"\rwhile-down\r\n", "\rafter-restart\r\n"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("transcript has no %q: %q", want, output.String())
		}
	}
}

// A program the launcher cannot run ends as a shell gives it, without a start.
func TestNotRunnable(t *testing.T) {
	b := newBox(t)
	created, err := b.manager.Create(t.Context(), testCaller, execs.CreateRequest{Command: []string{"/nonexistent/program"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.manager.Delete(context.WithoutCancel(t.Context()), testCaller, created.ID) })
	started, err := b.manager.Start(t.Context(), testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != execs.StatusFailed || started.ExitCode == nil || *started.ExitCode != 127 || started.StartedAt != nil {
		t.Fatalf("got %s, code %v, started %v, %q", started.Status, started.ExitCode, started.StartedAt, started.Error)
	}
	// What it printed stays readable while its block lingers, as a shim's
	// screen is: `capture` on it says why it ended.
	screen, err := b.manager.Screen(t.Context(), created.ID, 0)
	if err != nil || !screen.Exited || !slices.ContainsFunc(screen.Lines, func(line string) bool {
		return strings.Contains(line, "/nonexistent/program: ")
	}) {
		t.Fatalf("ended screen: %+v, %v", screen, err)
	}
}

// A wait in flight when the program exits ends on its exit, never on quiet
// or its timeout, as on the shim; and the screen it left stays readable.
func TestAWaitEndsOnTheExit(t *testing.T) {
	b := newBox(t)
	run := b.start(t)
	b.awaitScreen(t, run.ID, "rexlive$")
	waited := make(chan execs.ShimWaitResult, 1)
	go func() {
		result, err := b.manager.AwaitTerminal(t.Context(), run.ID, execs.ShimWait{QuietSeconds: 30, TimeoutSeconds: 20})
		if err != nil {
			t.Error(err)
		}
		waited <- result
	}()
	// The program outlasts the wait's start by a second.
	lastInput := time.Now()
	b.send(t, run.ID, shimruntime.InputPart{Text: "sleep 1; echo leaving; exit 3"}, shimruntime.InputPart{Key: "Enter"})
	if result := <-waited; result.Reason != "exit" {
		t.Fatalf("wait: %+v", result)
	}
	ended := b.awaitEnd(t, run.ID)
	if ended.ExitCode == nil || *ended.ExitCode != 3 {
		t.Fatalf("ended: %+v", ended)
	}
	screen, err := b.manager.Screen(t.Context(), run.ID, 0)
	// With its last input's time, which the wait route counts a wait from
	// the last input from: a hook from an earlier turn is not after it.
	if err != nil || !screen.Exited || !slices.Contains(screen.Lines, "leaving") || screen.SentAt == nil || screen.SentAt.Before(lastInput) {
		t.Fatalf("ended screen: %q exited=%v sent=%v, %v", screen.Lines, screen.Exited, screen.SentAt, err)
	}
}

// A rex-server that goes away ends its runs as lost, never as their programs
// exiting: a primary's would power the box down. Last: it restarts the box's
// rex-server.
func TestRexRestartLosesTheRun(t *testing.T) {
	// However the program ends when its terminal goes (killed by the hangup,
	// or exiting cleanly on it), and however rex goes: stopped, or killed
	// with nothing shut down in order.
	for _, tc := range []struct {
		name, setup string
		rex         []string
	}{
		{name: "hangup", rex: []string{"restart", "discobox-rex-user.service"}},
		{name: "clean exit on hangup", setup: "trap 'exit 0' HUP", rex: []string{"restart", "discobox-rex-user.service"}},
		{name: "rex killed", setup: "trap 'exit 0' HUP", rex: []string{"kill", "--signal=KILL", "discobox-rex-user.service"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBox(t)
			run := b.start(t)
			b.awaitScreen(t, run.ID, "rexlive$")
			if tc.setup != "" {
				b.send(t, run.ID, shimruntime.InputPart{Text: tc.setup + "; echo set-$((1+1))"}, shimruntime.InputPart{Key: "Enter"})
				b.awaitScreen(t, run.ID, "set-2")
			}
			if err := exec.CommandContext(t.Context(), "systemctl", tc.rex...).Run(); err != nil { //nolint:gosec // G204: this test's own fixed arguments.
				t.Fatalf("systemctl %v: %v", tc.rex, err)
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				got, _ := b.manager.Get(context.Background(), run.ID)
				if got.Status.Ended() {
					if got.Status != execs.StatusLost {
						t.Fatalf("ended as %s (%v, %q), not lost", got.Status, got.ExitCode, got.Error)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("still %s after rex restarted", got.Status)
				}
				time.Sleep(100 * time.Millisecond)
			}
			// The agent's side comes back with rex: the next terminal runs
			// there.
			b.awaitScreen(t, b.start(t).ID, "rexlive$")
		})
	}
}
