package primaryrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// The calls on the agent's launch socket.

const (
	// execIDEnv names the exec a terminal's shell is a run of.
	execIDEnv = "DISCOBOX_EXEC_ID"
	// answerTimeout bounds a call the agent answers from what it knows.
	answerTimeout = 10 * time.Second
	// takeoverTimeout outlasts the agent's own bounds on a takeover: its wait
	// for rex's list, and for the shell's confirmation.
	takeoverTimeout = 3 * time.Minute
)

// launchSocket is a variable so a test can stand in for the agent.
var launchSocket = rexexec.LaunchSocket

// call sends hello and reads the one line the agent answers with.
func call(hello rexexec.LaunchHello, answer any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", launchSocket)
	if err != nil {
		return fmt.Errorf("reach the sandbox agent: %w", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if err := rexexec.WriteLine(conn, hello); err != nil {
		return fmt.Errorf("call the sandbox agent: %w", err)
	}
	if err := rexexec.NewLineReader(conn).Read(answer); err != nil {
		return fmt.Errorf("read the sandbox agent's answer: %w", err)
	}
	return nil
}

// started tells the agent the runner is about to start its harness. A box
// with no rex has no one to tell, and the harness starts either way.
func started() {
	id := os.Getenv(execIDEnv)
	if id == "" {
		return
	}
	var ack rexexec.Ack
	_ = call(rexexec.LaunchHello{Role: rexexec.HelloStarted, ExecID: id}, &ack, answerTimeout)
}

// takeover asks the agent to take this restored shell back, and prints what
// the shell evaluates to take on the environment it was given.
func takeover(fish bool, stdout, stderr io.Writer) int {
	var answer rexexec.TakeoverAnswer
	err := call(rexexec.LaunchHello{Role: rexexec.HelloTakeover, ExecID: os.Getenv(execIDEnv)}, &answer, takeoverTimeout)
	if err == nil && answer.Error != "" {
		err = errors.New(answer.Error)
	}
	if err != nil {
		fmt.Fprintf(stderr, "discobox: this terminal was not restored: %v\n", err)
		return 1
	}
	_, _ = io.WriteString(stdout, restoreScript(answer, fish))
	return 0
}

// unitEnv is what rex's unit gave rex and rex's blocks inherit, which a launched
// program is not given either.
var unitEnv = []string{"DISCOBOX_REX_RESTORE", "GODEBUG", "INVOCATION_ID", "JOURNAL_STREAM", "RUNTIME_DIRECTORY", "STATE_DIRECTORY", "SYSTEMD_EXEC_PID"}

// restoreScript drops what the shell has of rex's unit, exports the answer's
// environment, and runs its preparation, recording a failure in _discobox_ok.
// The preparation reads nothing: what rex types next waits in the terminal's
// input.
func restoreScript(answer rexexec.TakeoverAnswer, fish bool) string {
	quote := execs.QuoteShellArg
	export, or, unset := "export %s=%s\n", "|| _discobox_ok=false", "unset "
	if fish {
		quote = quoteFish
		export, or, unset = "set -gx %s %s\n", "; or set -g _discobox_ok false", "set -e "
	}
	var b strings.Builder
	b.WriteString(unset + strings.Join(unitEnv, " ") + "\n")
	for _, entry := range answer.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !isName(key) {
			continue
		}
		fmt.Fprintf(&b, export, key, quote(value))
	}
	if len(answer.Prepare) > 0 {
		words := make([]string, len(answer.Prepare))
		for i, word := range answer.Prepare {
			words[i] = quote(word)
		}
		fmt.Fprintf(&b, "%s </dev/null %s\n", strings.Join(words, " "), or)
	}
	return b.String()
}

// quoteFish is one literal word to fish, whose single quotes escape a
// backslash and a quote.
func quoteFish(word string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(word) + "'"
}

// isName reports whether a shell can export a variable of this name.
func isName(name string) bool {
	for i, r := range name {
		if r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return name != ""
}

// confirm tells the agent whether the shell's preparation succeeded, and
// waits for the takeover to be recorded.
func confirm(ok bool, stderr io.Writer) int {
	var ack rexexec.Ack
	err := call(rexexec.LaunchHello{Role: rexexec.HelloConfirm, ExecID: os.Getenv(execIDEnv), OK: ok}, &ack, takeoverTimeout)
	if err == nil && ack.Error != "" {
		err = errors.New(ack.Error)
	}
	if err != nil {
		fmt.Fprintf(stderr, "discobox: this terminal was not restored: %v\n", err)
		return 1
	}
	return 0
}
