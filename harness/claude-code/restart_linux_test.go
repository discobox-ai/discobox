package claudecode

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/discobox-ai/discobox/pkg/restartcommand"
)

// openPTY opens a pseudo-terminal pair, the master to read what the hook
// writes to its terminal and the slave to be that terminal.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

// The shapes a hook's process tree takes. In each, an outer `sh` plays the
// claude the launcher started: its pid is DISCOBOX_CLAUDE_CODE_PID (or not,
// where the case says), and its output is the terminal. The hook itself runs
// with no controlling terminal, as Claude Code starts its hooks.
const (
	// Claude Code runs a hook through `/bin/sh -c`, and Ubuntu's dash stays
	// the hook's parent: the hook's grandparent is claude.
	underClaudesShell = `export DISCOBOX_CLAUDE_CODE_PID=$$; sh -c 'sh restart.sh; exit $?'; exit $?`
	// A shell that execs its command leaves claude the hook's parent.
	underClaude = `export DISCOBOX_CLAUDE_CODE_PID=$$; sh restart.sh; exit $?`
	// A `claude -p` that one of claude's tools runs: its hooks are a shell
	// further down, under a claude that is not the launcher's.
	underANestedClaude = `export DISCOBOX_CLAUDE_CODE_PID=$$; sh -c "sh -c 'sh restart.sh; exit \$?'; exit \$?"; exit $?`
	// A claude the launcher did not start, with another's pid or none.
	underAnotherClaude = `export DISCOBOX_CLAUDE_CODE_PID=1; sh -c 'sh restart.sh; exit $?'; exit $?`
	underNoLauncher    = `unset DISCOBOX_CLAUDE_CODE_PID; sh -c 'sh restart.sh; exit $?'; exit $?`
)

// runRestartHook runs restart.sh under claude's shell, as Claude Code runs a
// hook, with input on its stdin and token the one the terminal gave it. state
// is its TMPDIR, where it remembers what it registered. It returns what
// reached the terminal.
func runRestartHook(t *testing.T, input, token, state string) []byte {
	t.Helper()
	return runHook(t, underClaudesShell, input, token, state)
}

// runHook runs tree, one of the shapes above, and returns what reached the
// terminal of the process playing claude.
func runHook(t *testing.T, tree, input, token, state string) []byte {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skipf("no node to read the hook input with: %v", err)
	}
	master, slave := openPTY(t)
	cmd := exec.CommandContext(t.Context(), "sh", "-c", tree)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.Env = append(os.Environ(), restartcommand.TokenEnv+"="+token, "TMPDIR="+state)
	// A session of its own and no controlling terminal: /dev/tty is nothing
	// the hook can write to, as under Claude Code.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Run(); err != nil {
		t.Fatalf("restart hook: %v", err)
	}
	_ = slave.Close()
	_ = master.SetReadDeadline(time.Now().Add(2 * time.Second))
	var out bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, err := master.Read(buf)
		out.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return out.Bytes()
}

// The hook registers the session a prompt was sent in, as the launcher's own
// `--resume-session`, over OSC 7577 on claude's terminal with the terminal's
// token, and writes nothing again until the session changes.
func TestRestartHookRegistersTheSession(t *testing.T) {
	state, prompts := t.TempDir(), t.TempDir()
	other := "99999999-0000-0000-0000-000000000000"
	for name, session := range map[string]string{"1": sessionID, "2": sessionID, "3": other} {
		input := fmt.Sprintf(`{"session_id":%q,"hook_event_name":"UserPromptSubmit"}`, session)
		if err := os.WriteFile(filepath.Join(prompts, name), []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Three prompts to one claude: two in a session, then one in another.
	t.Setenv("PROMPTS", prompts)
	threePrompts := `export DISCOBOX_CLAUDE_CODE_PID=$$; for n in 1 2 3; do sh -c 'sh restart.sh < "$PROMPTS/$1"; exit $?' _ $n; done; exit $?`
	out := runHook(t, threePrompts, "", "t0k", state)
	var registered [][]string
	for rest := out; ; {
		start := bytes.Index(rest, []byte("\x1b]7577;"))
		if start < 0 {
			break
		}
		end := bytes.Index(rest[start:], []byte("\x1b\\"))
		if end < 0 {
			t.Fatalf("terminal got %q, an unterminated report", out)
		}
		report, ok := restartcommand.Parse(rest[start+2 : start+end])
		if !ok || report.Token != "t0k" {
			t.Fatalf("terminal got %q, want reports with the terminal's token", out)
		}
		registered = append(registered, report.Command)
		rest = rest[start+end:]
	}
	want := [][]string{
		{"discobox-harness-run", "--resume-session", sessionID},
		{"discobox-harness-run", "--resume-session", other},
	}
	if !slices.EqualFunc(registered, want, slices.Equal) {
		t.Fatalf("registered %q, want %q: each session once, as it is prompted", registered, want)
	}
	// A later run (the box restarted, and the pid came round again) has its
	// own token, and registers even the session the earlier run last did.
	input := fmt.Sprintf(`{"session_id":%q}`, other)
	if later := runRestartHook(t, input, "n3xt", state); !bytes.Contains(later, []byte("\x1b]7577;")) {
		t.Fatalf("the same session in a later run wrote %q, want it registered", later)
	}
	names, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if strings.Contains(name.Name(), "t0k") || strings.Contains(name.Name(), "n3xt") {
			t.Fatalf("state file %q names the run's token, which is its secret", name.Name())
		}
	}
}

// A hook command claude's shell execs has claude as its parent, and registers
// all the same.
func TestRestartHookRegistersUnderClaudeItself(t *testing.T) {
	input := fmt.Sprintf(`{"session_id":%q}`, sessionID)
	if out := runHook(t, underClaude, input, "t0k", t.TempDir()); !bytes.Contains(out, []byte("\x1b]7577;")) {
		t.Fatalf("terminal got %q, want an OSC 7577 report", out)
	}
}

// A claude that something under the launcher's claude started (a `claude -p`
// one of its tools runs) inherits the launcher's variables, and its hooks run
// one shell further down: they register nothing.
func TestRestartHookIgnoresANestedClaude(t *testing.T) {
	input := fmt.Sprintf(`{"session_id":%q}`, sessionID)
	if out := runHook(t, underANestedClaude, input, "t0k", t.TempDir()); bytes.Contains(out, []byte("7577")) {
		t.Fatalf("terminal got %q, want nothing registered", out)
	}
}

// The hook registers nothing for a claude the launcher did not start, nor for
// input that names no session it can use.
func TestRestartHookRegistersOnlyTheLaunchersSession(t *testing.T) {
	valid := fmt.Sprintf(`{"session_id":%q}`, sessionID)
	for _, tc := range []struct {
		name, tree, input, token string
	}{
		{"another claude", underAnotherClaude, valid, "t0k"},
		{"no launcher", underNoLauncher, valid, "t0k"},
		{"no token", underClaudesShell, valid, ""},
		{"no session", underClaudesShell, `{"hook_event_name":"UserPromptSubmit"}`, "t0k"},
		{"a session id that is a path", underClaudesShell, `{"session_id":"../x"}`, "t0k"},
		{"no JSON", underClaudesShell, `not json`, "t0k"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if out := runHook(t, tc.tree, tc.input, tc.token, t.TempDir()); bytes.Contains(out, []byte("7577")) {
				t.Fatalf("terminal got %q, want nothing registered", out)
			}
		})
	}
}
