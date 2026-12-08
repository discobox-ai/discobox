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

	"github.com/discobox-ai/discobox/harness/internal/launchertest"
	"github.com/discobox-ai/discobox/pkg/programresume"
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

// hookRun is what one run of a hook tree reached the terminal with.
type hookRun struct {
	out []byte
	// claude is the pid of the process playing claude, and dir its directory.
	claude int
	dir    string
}

// runHook runs tree, one of the shapes above, with input on the hook's stdin
// and token in the file the launcher keeps it in (none for ""), and returns
// what reached the terminal of the process playing claude.
func runHook(t *testing.T, tree, input, token string) hookRun {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skipf("no node to read the hook input with: %v", err)
	}
	master, slave := openPTY(t)
	dir := t.TempDir()
	script, err := filepath.Abs("restart.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", strings.ReplaceAll(tree, "restart.sh", script)) //nolint:gosec // G204: the hook under test, at its path in this checkout.
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.Env = os.Environ()
	if token != "" {
		file := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd.Env = append(cmd.Env, "DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE="+file)
	}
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
	return hookRun{out: out.Bytes(), claude: cmd.Process.Pid, dir: dir}
}

// reports checks every OSC 7577 report in out under token, as a terminal
// does, and returns those it accepts.
func reports(t *testing.T, out []byte, token string) []programresume.Report {
	t.Helper()
	var accepted []programresume.Report
	for rest := out; ; {
		start := bytes.Index(rest, []byte("\x1b]7577;"))
		if start < 0 {
			return accepted
		}
		end := bytes.Index(rest[start:], []byte("\x1b\\"))
		if end < 0 {
			t.Fatalf("terminal got %q, an unterminated report", out)
		}
		report, verdict, err := programresume.Check(rest[start+2:start+end], token, time.Now())
		if verdict != programresume.Accepted {
			t.Fatalf("terminal got %q, which it does not accept (%v): %v", rest[start:start+end], verdict, err)
		}
		accepted = append(accepted, report)
		rest = rest[start+end:]
	}
}

// The hook reports the session that started, as the launcher's own
// `--resume-session` in claude's directory, under claude's pid, over OSC 7577
// on claude's terminal, signed with the terminal's token as the protocol
// says, and each time a session starts.
func TestRestartHookReportsTheSession(t *testing.T) {
	sessions := t.TempDir()
	other := "99999999-0000-0000-0000-000000000000"
	for name, session := range map[string]string{"1": sessionID, "2": other} {
		input := fmt.Sprintf(`{"session_id":%q,"hook_event_name":"SessionStart","source":"startup"}`, session)
		if err := os.WriteFile(filepath.Join(sessions, name), []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Two sessions in one claude: it started, then `/clear` began another.
	t.Setenv("SESSIONS", sessions)
	twoSessions := `export DISCOBOX_CLAUDE_CODE_PID=$$; for n in 1 2; do sh -c 'sh restart.sh < "$SESSIONS/$1"; exit $?' _ $n; done; exit $?`
	run := runHook(t, twoSessions, "", "dummy-token-replace-me")
	got := reports(t, run.out, "dummy-token-replace-me")
	want := [][]string{
		{"discobox-harness-run", "--resume-session", sessionID},
		{"discobox-harness-run", "--resume-session", other},
	}
	if !slices.EqualFunc(got, want, func(r programresume.Report, argv []string) bool { return slices.Equal(r.Argv, argv) }) {
		t.Fatalf("reported %+v, want %q", got, want)
	}
	for _, report := range got {
		if report.PID != run.claude || report.Cwd != run.dir || report.Clear {
			t.Fatalf("report %+v, want claude's pid %d and directory %q", report, run.claude, run.dir)
		}
	}
	// What the terminal does not hold the token of, it ignores.
	if _, verdict, _ := programresume.Check(bytes.TrimPrefix(run.out[bytes.Index(run.out, []byte("\x1b]")):], []byte("\x1b]")), "another-token-of-22-chars", time.Now()); verdict != programresume.Ignored {
		t.Fatalf("a report checked under another token is %v, want it ignored", verdict)
	}
}

// A session claude started on the box's prompt reports the prompt after its
// id, whole, so a terminal stopped before it was saved still sends it; a
// session begun by `/clear` or resumed does not. A report that cannot carry
// the prompt, too long for the terminal or with a control character the
// protocol refuses, is not made.
func TestRestartHookReportsThePromptItStartedOn(t *testing.T) {
	const token = "dummy-token-replace-me" //nolint:gosec // G101: the spec's test token.
	prompt := "fix the tests: all of them --now  "
	for _, tc := range []struct {
		name, source, prompt string
		want                 []string
	}{
		{"startup", "startup", prompt, []string{"discobox-harness-run", "--resume-session", sessionID, prompt}},
		{"startup with no prompt", "startup", "", []string{"discobox-harness-run", "--resume-session", sessionID}},
		{"clear", "clear", prompt, []string{"discobox-harness-run", "--resume-session", sessionID}},
		{"resume", "resume", prompt, []string{"discobox-harness-run", "--resume-session", sessionID}},
		{"too long", "startup", strings.Repeat("x", programresume.MaxSequence), nil},
		{"a newline", "startup", "fix the tests\nall of them", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DISCOBOX_CLAUDE_CODE_PROMPT", tc.prompt)
			input := fmt.Sprintf(`{"session_id":%q,"source":%q}`, sessionID, tc.source)
			got := reports(t, runHook(t, underClaudesShell, input, token).out, token)
			if tc.want == nil {
				if len(got) != 0 {
					t.Fatalf("reported %+v, want nothing", got)
				}
				return
			}
			if len(got) != 1 || !slices.Equal(got[0].Argv, tc.want) {
				t.Fatalf("reported %+v, want argv %q", got, tc.want)
			}
		})
	}
}

// A hook command claude's shell execs has claude as its parent, and reports
// all the same.
func TestRestartHookReportsUnderClaudeItself(t *testing.T) {
	input := fmt.Sprintf(`{"session_id":%q}`, sessionID)
	run := runHook(t, underClaude, input, "dummy-token-replace-me")
	if got := reports(t, run.out, "dummy-token-replace-me"); len(got) != 1 {
		t.Fatalf("terminal got %q, want one report", run.out)
	}
}

// A claude that something under the launcher's claude started (a `claude -p`
// one of its tools runs) inherits the launcher's variables, and its hooks run
// one shell further down: they report nothing.
func TestRestartHookIgnoresANestedClaude(t *testing.T) {
	input := fmt.Sprintf(`{"session_id":%q}`, sessionID)
	if run := runHook(t, underANestedClaude, input, "dummy-token-replace-me"); bytes.Contains(run.out, []byte("7577")) {
		t.Fatalf("terminal got %q, want nothing reported", run.out)
	}
}

// The hook reports nothing for a claude the launcher did not start, without
// the token, nor for input that names no session it can use.
func TestRestartHookReportsOnlyTheLaunchersSession(t *testing.T) {
	valid := fmt.Sprintf(`{"session_id":%q}`, sessionID)
	const token = "dummy-token-replace-me" //nolint:gosec // G101: the spec's test token.
	for _, tc := range []struct {
		name, tree, input, token string
	}{
		{"another claude", underAnotherClaude, valid, token},
		{"no launcher", underNoLauncher, valid, token},
		{"no token", underClaudesShell, valid, ""},
		{"no session", underClaudesShell, `{"hook_event_name":"SessionStart"}`, token},
		{"a session id that is a path", underClaudesShell, `{"session_id":"../x"}`, token},
		{"no JSON", underClaudesShell, `not json`, token},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if run := runHook(t, tc.tree, tc.input, tc.token); bytes.Contains(run.out, []byte("7577")) {
				t.Fatalf("terminal got %q, want nothing reported", run.out)
			}
		})
	}
}

// The launcher keeps the terminal's OSC 7577 token from claude, and so from
// every command claude runs, and hands it to the SessionStart hook in a file
// only the user can read. Linux only: the launcher runs in a Linux box, and a
// file mode means nothing on Windows.
func TestLaunchKeepsTheTokenFromClaude(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(programresume.TokenEnv, "dummy-token-replace-me")
	stub := `printf '%s\n' "${` + programresume.TokenEnv + `-unset}" "$DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE"`
	out, status := launchertest.Run(t, "claude", map[string]string{"claude": stub}, nil, nil)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if status != 0 || len(lines) != 2 || lines[0] != "unset" {
		t.Fatalf("claude saw %q (status %d), want no token and the token's file", out, status)
	}
	info, err := os.Stat(lines[1])
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode = %v, want 0600", info.Mode().Perm())
	}
	if token, _ := os.ReadFile(lines[1]); string(token) != "dummy-token-replace-me" {
		t.Fatalf("token file holds %q, want the terminal's token", token)
	}
}
