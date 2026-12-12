package workload

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary is the workload-hold subcommand when it is started as
// one, as the agent's binary is.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == HoldCommand {
		os.Exit(RunHold(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func self(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// The program does not run until contain has returned: whatever it forks is
// started after the scope took the process (ADR 26-12-12-200 §2). Its argv,
// argv[0] included, its environment, names a shell would drop included, its
// standard streams and its extra files reach it as cmd.Start would give
// them, and neither of the hold's pipes does.
func TestStartHeldRunsTheProgramOnlyOnceContained(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	extra, err := os.Create(filepath.Join(dir, "extra"))
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	script := `touch "$1"
fds=; for fd in 4 5; do [ -e /proc/$$/fd/$fd ] && fds="$fds$fd"; done
printf '%s|%s|%s' "$2" "$fds" "$(tr '\0' '\n' </proc/$$/environ | sort | tr '\n' ' ')"
echo out >&3`
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script, "prog", ran, "two words")
	cmd.Env = []string{"a-b=1", "KEEP=yes"}
	cmd.ExtraFiles = []*os.File{extra}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	var contained int
	contain := func(_ context.Context, pid int) error {
		contained = pid
		if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the program ran before it was contained: %v", err)
		}
		return nil
	}
	if err := startHeld(context.Background(), cmd, self(t), contain, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if contained != cmd.Process.Pid {
		t.Errorf("contained %d, want the started process %d", contained, cmd.Process.Pid)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(stdout.String(), "|", 3)
	if len(parts) != 3 {
		t.Fatalf("output %q", stdout.String())
	}
	if parts[0] != "two words" {
		t.Errorf("argument = %q, want %q", parts[0], "two words")
	}
	if parts[1] != "" {
		t.Errorf("the hold's descriptors reached the program: %q", parts[1])
	}
	// The shell the program is adds PWD; what it was given is exactly cmd.Env.
	if env := strings.Fields(parts[2]); !slicesContain(env, "a-b=1") || !slicesContain(env, "KEEP=yes") {
		t.Errorf("environment = %q, want cmd.Env's", parts[2])
	}
	data, _ := os.ReadFile(extra.Name())
	if string(data) != "out\n" {
		t.Errorf("extra file got %q", data)
	}
}

func slicesContain(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// The agent starts the hold as /proc/self/exe, its own binary however it was
// started.
func TestStartHeldFromSelfExe(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 3")
	if err := startHeld(context.Background(), cmd, selfExe, func(context.Context, int) error { return nil }, slog.Default()); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("wait = %v, want the program's exit 3", err)
	}
}

// The program's argv[0] is cmd's, not its path.
func TestStartHeldKeepsArgv0(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `cat /proc/$$/cmdline | tr '\0' ' '`)
	cmd.Args[0] = "named"
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := startHeld(context.Background(), cmd, self(t), func(context.Context, int) error { return nil }, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.HasPrefix(got, "named -c ") {
		t.Fatalf("cmdline = %q, want argv[0] named", got)
	}
}

// An exec that fails is Start's error, as cmd.Start's is: a file with no
// interpreter line is not run as a shell script.
func TestStartHeldReportsAFailedExec(t *testing.T) {
	script := filepath.Join(t.TempDir(), "noshebang")
	if err := os.WriteFile(script, []byte("echo ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), script)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := startHeld(context.Background(), cmd, self(t), func(context.Context, int) error { return nil }, slog.Default())
	if !errors.Is(err, syscall.ENOEXEC) {
		t.Fatalf("start = %v, want ENOEXEC as cmd.Start gives", err)
	}
	if want := exec.CommandContext(t.Context(), script).Start(); !errors.Is(want, syscall.ENOEXEC) {
		t.Fatalf("cmd.Start itself gives %v", want)
	}
	if stdout.Len() != 0 {
		t.Fatalf("the file ran: %q", stdout.String())
	}
}

// A contain that fails leaves the program to run where it is.
func TestStartHeldRunsTheProgramWhenContainFails(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 7")
	if err := startHeld(context.Background(), cmd, self(t), func(context.Context, int) error { return errors.New("no systemd") }, slog.Default()); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("wait = %v, want the program's exit 7", err)
	}
}

// A contain that never returns is given up on, and the program runs.
func TestStartHeldBoundsContain(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/true")
	contain := func(ctx context.Context, _ int) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > callTimeout {
			t.Errorf("contain has no deadline within %s", callTimeout)
		}
		return nil
	}
	if err := startHeld(context.Background(), cmd, self(t), contain, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// The held process's score is reset before the program runs, and a raised
// score is left alone.
func TestStartHeldResetsTheScore(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "cat /proc/self/oom_score_adj")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	contain := func(_ context.Context, pid int) error {
		// A score below 0 needs privilege a test may not have.
		return os.WriteFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", []byte("100"), 0)
	}
	if err := startHeld(context.Background(), cmd, self(t), contain, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "100" {
		t.Fatalf("score = %q, want a raised score kept", got)
	}
}

// What is reported is the limit the slice's group holds: none where systemd
// accepted one it could not write, and an earlier start's where this one's
// write failed.
func TestEnforcedReadsTheLimitBack(t *testing.T) {
	planned := Plan(8 * gib)
	root := t.TempDir()
	if got := enforced(planned, root, slog.Default()); got.Cap != 0 || got.Terminals != 0 {
		t.Errorf("no groups: %+v, want no limits", got)
	}
	write := func(path, value string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, Slice, "memory.max"), "max\n")
	if got := enforced(planned, root, slog.Default()); got.Cap != 0 {
		t.Errorf("uncapped group: cap %d, want 0", got.Cap)
	}
	write(filepath.Join(root, Slice, "memory.max"), "7516188672\n")
	write(filepath.Join(root, AgentSlice, TerminalsSlice, "memory.max"), "536870912\n")
	if got := enforced(planned, root, slog.Default()); got.Cap != 7516188672 || got.Terminals != 512*mib || got.Memory != 8*gib {
		t.Errorf("capped: %+v", got)
	}
}
