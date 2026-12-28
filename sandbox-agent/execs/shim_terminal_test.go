package execs

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/shimproxy"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// A terminal is typed into, waited on, and read through its shim with nothing
// attached (ADR 0137).
func TestShimTerminalIsTypedWaitedOnAndRead(t *testing.T) {
	dir := shimDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	socketPath := filepath.Join(dir, "shim.sock")
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunShim(ctx, ShimConfig{
			ExecID:      "exec_terminal_io",
			Command:     []string{"sh", "-c", "stty -echo; while read line; do echo \"got $line\"; done"},
			Workdir:     dir,
			SocketPath:  socketPath,
			RuntimePath: filepath.Join(dir, "runtime.json"),
			Logs:        newFakeLogSink(),
			Rows:        10,
			Cols:        40,
			TTY:         true,
		})
	}()
	conn, err := shimproxy.Dial(ctx, socketPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial shim: %v", err)
	}
	_ = conn.Close()
	if _, err := shimproxy.StartJSON[Exec](ctx, socketPath); err != nil {
		t.Fatalf("start shim: %v", err)
	}

	input := ShimInput{Input: []shimruntime.InputPart{{Text: "hello"}, {Key: "Enter"}}}
	if _, err := shimproxy.CallJSON[struct{}](ctx, socketPath, http.MethodPost, "/input", input); err != nil {
		t.Fatalf("input: %v", err)
	}
	wait, err := shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{QuietSeconds: 1, TimeoutSeconds: 10})
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if wait.Reason != shimruntime.WaitQuiet || wait.OutputAt == nil {
		t.Fatalf("wait = %+v, want quiet with an output time", wait)
	}
	screen, err := shimproxy.CallJSON[shimruntime.ScreenText](ctx, socketPath, http.MethodGet, "/screen", nil)
	if err != nil {
		t.Fatalf("screen: %v", err)
	}
	if screen.Exited {
		t.Fatal("screen reports exited while the process runs")
	}
	if !slices.ContainsFunc(screen.Lines, func(line string) bool { return strings.TrimSpace(line) == "got hello" }) {
		t.Fatalf("screen lines = %q, want a line reading got hello", screen.Lines)
	}

	_, err = shimproxy.CallJSON[struct{}](ctx, socketPath, http.MethodPost, "/input", ShimInput{Input: []shimruntime.InputPart{{Key: "Hyper"}}})
	var shimErr *shimproxy.ShimError
	if !errors.As(err, &shimErr) || shimErr.Status != http.StatusBadRequest {
		t.Fatalf("unknown key err = %v, want a 400", err)
	}

	if _, err := shimproxy.CallJSON[struct{}](ctx, socketPath, http.MethodPost, "/input", ShimInput{Input: []shimruntime.InputPart{{Key: "C-d"}}}); err != nil {
		t.Fatalf("input C-d: %v", err)
	}
	wait, err = shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{TimeoutSeconds: 10})
	if err != nil {
		t.Fatalf("wait exit: %v", err)
	}
	if wait.Reason != shimruntime.WaitExit {
		t.Fatalf("wait = %+v, want exit", wait)
	}
	// The last screen stays readable through the linger, and says it is final.
	screen, err = shimproxy.CallJSON[shimruntime.ScreenText](ctx, socketPath, http.MethodGet, "/screen", nil)
	if err != nil {
		t.Fatalf("screen after exit: %v", err)
	}
	if !screen.Exited {
		t.Fatalf("screen after exit = %+v, want exited", screen)
	}

	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
}

// A wait counting from the terminal's last input ends on the program's report
// after it, never on the state that held before it (ADR 26-11-04-204 §§4-5).
func TestShimWaitEndsOnAProgramReportAfterTheInput(t *testing.T) {
	dir := shimDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	socketPath := filepath.Join(dir, "shim.sock")
	errCh := make(chan error, 1)
	idle, working, done := `printf '\033]7501;state=idle\033\\'`, `printf '\033]7501;state=working\033\\'`, `printf '\033]7501;state=done\033\\'`
	go func() {
		errCh <- RunShim(ctx, ShimConfig{
			ExecID:      "exec_program_wait",
			Command:     []string{"sh", "-c", "stty -echo; " + idle + "; while read line; do " + working + "; " + done + "; done"},
			Workdir:     dir,
			SocketPath:  socketPath,
			RuntimePath: filepath.Join(dir, "runtime.json"),
			Logs:        newFakeLogSink(),
			Rows:        10,
			Cols:        40,
			TTY:         true,
		})
	}()
	conn, err := shimproxy.Dial(ctx, socketPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial shim: %v", err)
	}
	_ = conn.Close()
	started := time.Now().UTC()
	if _, err := shimproxy.StartJSON[Exec](ctx, socketPath); err != nil {
		t.Fatalf("start shim: %v", err)
	}
	finished := []shimruntime.ProgramMatch{{State: programstatus.Idle}, {State: programstatus.Done}, {State: programstatus.Error}}

	// Observe the initial report through the shim before choosing the boundary.
	// Starting the process alone does not mean its output has been consumed.
	initial, err := shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{Since: &started, Program: []shimruntime.ProgramMatch{{State: programstatus.Idle}}, TimeoutSeconds: 5})
	if err != nil || initial.Reason != shimruntime.WaitProgram || initial.Program == nil || initial.Program.State != programstatus.Idle {
		t.Fatalf("initial report = %+v, %v; want idle", initial, err)
	}
	// Idle before anything was sent: a wait counting from now does not end on it.
	now := time.Now().UTC()
	wait, err := shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{Since: &now, Program: finished, TimeoutSeconds: 1})
	if err != nil || wait.Reason != shimruntime.WaitTimeout {
		t.Fatalf("wait before input = %+v, %v; want timeout", wait, err)
	}

	if _, err := shimproxy.CallJSON[struct{}](ctx, socketPath, http.MethodPost, "/input", ShimInput{Input: []shimruntime.InputPart{{Text: "go"}, {Key: "Enter"}}}); err != nil {
		t.Fatalf("input: %v", err)
	}
	screen, err := shimproxy.CallJSON[shimruntime.ScreenText](ctx, socketPath, http.MethodGet, "/screen", nil)
	if err != nil || screen.SentAt == nil {
		t.Fatalf("screen after input = %+v, %v; want a sent time", screen.SentAt, err)
	}
	// Observe completion before making the late wait; no scheduler delay can
	// leave this call racing the program's final report.
	completed, err := shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{Since: screen.SentAt, Program: []shimruntime.ProgramMatch{{State: programstatus.Done}}, TimeoutSeconds: 5})
	if err != nil || completed.Reason != shimruntime.WaitProgram || completed.Program == nil || completed.Program.State != programstatus.Done {
		t.Fatalf("completion report = %+v, %v; want done", completed, err)
	}
	// Made after the turn ended: counting from the input still finds the report.
	wait, err = shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{Since: screen.SentAt, Program: finished, TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("wait after input: %v", err)
	}
	if wait.Reason != shimruntime.WaitProgram || wait.Program == nil || wait.Program.State != programstatus.Done || !wait.Program.ReportedAt.After(*screen.SentAt) {
		t.Fatalf("wait after input = %+v (%+v), want the done reported after the input", wait, wait.Program)
	}

	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
}

// A wait may hold longer than this server bounds an ordinary response at, so
// it sets its own deadline; without one the caller reads an unexpected EOF
// instead of the answer (ADR 0137 §3).
func TestShimWaitOutlivesTheServerWriteTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the shim's write timeout")
	}
	dir := shimDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	socketPath := filepath.Join(dir, "shim.sock")
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunShim(ctx, ShimConfig{
			ExecID:      "exec_long_wait",
			Command:     []string{"sh", "-c", "stty -echo; sleep 600"},
			Workdir:     dir,
			SocketPath:  socketPath,
			RuntimePath: filepath.Join(dir, "runtime.json"),
			Logs:        newFakeLogSink(),
			Rows:        10,
			Cols:        40,
			TTY:         true,
		})
	}()
	conn, err := shimproxy.Dial(ctx, socketPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial shim: %v", err)
	}
	_ = conn.Close()
	if _, err := shimproxy.StartJSON[Exec](ctx, socketPath); err != nil {
		t.Fatalf("start shim: %v", err)
	}

	quiet := int(shimWriteTimeout/time.Second) + 5
	began := time.Now()
	wait, err := shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{QuietSeconds: quiet, TimeoutSeconds: maxWaitSeconds})
	if err != nil {
		t.Fatalf("wait longer than the write timeout: %v", err)
	}
	if wait.Reason != shimruntime.WaitQuiet {
		t.Fatalf("wait = %+v, want quiet", wait)
	}
	if elapsed := time.Since(began); elapsed < shimWriteTimeout {
		t.Fatalf("answered after %v, which did not outlast the %v write timeout", elapsed, shimWriteTimeout)
	}

	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
}

// A terminal whose process has exited takes no more input, and a wait for it
// to go quiet does not answer quiet: the shim lingers for late attachers, not
// to be typed into.
func TestShimTerminalRefusesInputAndQuietAfterItsProcessExits(t *testing.T) {
	dir := shimDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	socketPath := filepath.Join(dir, "shim.sock")
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunShim(ctx, ShimConfig{
			ExecID:      "exec_terminal_exited",
			Command:     []string{"sh", "-c", "stty -echo; read line; echo bye"},
			Workdir:     dir,
			SocketPath:  socketPath,
			RuntimePath: filepath.Join(dir, "runtime.json"),
			Logs:        newFakeLogSink(),
			Rows:        10,
			Cols:        40,
			TTY:         true,
		})
	}()
	conn, err := shimproxy.Dial(ctx, socketPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial shim: %v", err)
	}
	_ = conn.Close()
	if _, err := shimproxy.StartJSON[Exec](ctx, socketPath); err != nil {
		t.Fatalf("start shim: %v", err)
	}
	if _, err := shimproxy.CallJSON[struct{}](ctx, socketPath, http.MethodPost, "/input", ShimInput{Input: []shimruntime.InputPart{{Text: "exit"}, {Key: "Enter"}}}); err != nil {
		t.Fatalf("input: %v", err)
	}
	wait, err := shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{TimeoutSeconds: 10})
	if err != nil || wait.Reason != shimruntime.WaitExit {
		t.Fatalf("wait exit = %+v, %v; want exit", wait, err)
	}

	_, err = shimproxy.CallJSON[struct{}](ctx, socketPath, http.MethodPost, "/input", ShimInput{Input: []shimruntime.InputPart{{Text: "echo AGAIN"}, {Key: "Enter"}}})
	var shimErr *shimproxy.ShimError
	if !errors.As(err, &shimErr) || shimErr.Status != http.StatusConflict || shimErr.Message != ExecEndedMessage {
		t.Errorf("input after exit err = %v, want a 409 saying the terminal has exited", err)
	}
	wait, err = shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{QuietSeconds: 1, TimeoutSeconds: 5})
	if err != nil || wait.Reason != shimruntime.WaitExit {
		t.Errorf("quiet wait after exit = %+v, %v; want exit, not quiet", wait, err)
	}

	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
}

// A harness typed into the terminal's login shell that exits before it reports
// anything leaves the shell at its prompt. Run under the primary runner, as
// every Linux primary harness is, its exit is reported as the program's error,
// so a wait for the program to finish ends on it, naming its status, rather
// than holding until its timeout with nothing ever reported (#1889). This is
// the shim's part, counting from before the start; that the wait route counts
// from there too, for a terminal never sent input, is
// server.TestWaitFromLastInputFindsAHarnessThatEndedBeforeIt.
func TestShimWaitEndsWhenTheStartupCommandExitsAtStart(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	runner, err := filepath.Abs("../features/core/discobox-primary-run")
	if err != nil {
		t.Fatal(err)
	}
	dir := shimDir(t)
	// The agent the runner calls, reporting as its `runner report 1` does,
	// which primaryrun's own tests hold to.
	bin := t.TempDir()
	report := programstatus.Record{State: programstatus.Error, Progress: -1, App: "discobox", Msg: "the harness exited with status 1"}.Sequence()
	reportPath := filepath.Join(bin, "report")
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := "#!/bin/sh\n[ \"$2 $3\" != \"report 1\" ] || cat " + QuoteShellArg(reportPath) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "discobox-sandbox-agent"), []byte(agent), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	socketPath := filepath.Join(dir, "shim.sock")
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunShim(ctx, ShimConfig{
			ExecID: "exec_startup_exits",
			Env: map[string]string{
				"PATH":                     bin + ":" + os.Getenv("PATH"),
				"DISCOBOX_HARNESS_COMMAND": QuoteShellArg("sh") + " -c " + QuoteShellArg("echo 'error: unknown option' >&2; exit 1"),
				"DISCOBOX_HARNESS_GATE":    dir,
			},
			Command:        []string{"bash", "--norc", "--noprofile", "-i"},
			StartupCommand: []string{runner},
			Workdir:        dir,
			SocketPath:     socketPath,
			RuntimePath:    filepath.Join(dir, "runtime.json"),
			Logs:           newFakeLogSink(),
			Rows:           10,
			Cols:           80,
			TTY:            true,
		})
	}()
	conn, err := shimproxy.Dial(ctx, socketPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial shim: %v", err)
	}
	_ = conn.Close()
	started := time.Now().UTC()
	if _, err := shimproxy.StartJSON[Exec](ctx, socketPath); err != nil {
		t.Fatalf("start shim: %v", err)
	}
	finished := []shimruntime.ProgramMatch{{State: programstatus.Idle}, {State: programstatus.Done}, {State: programstatus.Error}}
	wait, err := shimproxy.CallJSON[ShimWaitResult](ctx, socketPath, http.MethodPost, "/wait", ShimWait{Since: &started, Program: finished, TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if wait.Reason != shimruntime.WaitProgram || wait.Program == nil || wait.Program.State != programstatus.Error || wait.Program.Msg != "the harness exited with status 1" {
		t.Fatalf("wait after the startup command exited 1 = reason %q, program %+v; want the program's error (exit status 1)", wait.Reason, wait.Program)
	}

	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
}
