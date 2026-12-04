package procio

import (
	"bytes"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// A terminal is its user's, as login and sshd make it: a process of that user
// with no controlling terminal of its own (a hook Claude Code starts) can then
// open the terminal by name. Giving it away takes root, as the sandbox agent
// is.
func TestTerminalBelongsToTheUserItRunsAs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving a terminal to another user takes root")
	}
	const nobody = 65534
	p := start(t, Options{
		Command: []string{"sh", "-c", `stat -c "owner=%u" "$(tty)"`},
		Env:     os.Environ(),
		// The test's own directory is root's alone.
		Dir: "/",
		TTY: true,
		SysProcAttr: &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: nobody, Gid: nobody},
		},
	})
	out := readAvailable(p.Stdout(), 2*time.Second)
	p.Wait()
	if want := "owner=" + strconv.Itoa(nobody); !bytes.Contains(out, []byte(want)) {
		t.Fatalf("terminal reads %q, want %s", out, want)
	}
}

// A user without CAP_CHOWN cannot give its terminal to another: ownTerminal
// reports it, and startTerminal logs that and starts the process anyway (a
// refusal it cannot be made to meet inside a start without root, where it
// does not happen).
func TestATerminalThatCannotBeGivenAwayIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can give a terminal to anyone")
	}
	_, terminal, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	defer func() { _ = terminal.Close() }()
	if err := ownTerminal(terminal, 65534); err == nil {
		t.Fatal("a user gave its terminal to another without CAP_CHOWN")
	}
}
