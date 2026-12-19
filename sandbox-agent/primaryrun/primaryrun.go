// Package primaryrun is the agent's half of `discobox-primary-run`, the shell
// script every Linux harness terminal runs its harness under, and of the hook
// that takes back a shell rex restored (ADR 26-12-12-338 §§3-4): the steps
// those scripts cannot do themselves. The script runs the harness as its own
// child, so that rex sees the program that reports; it calls here to run the
// source's pre-harness gate (ADR 26-11-05-719), to say the harness started, and
// to report how it ended over OSC 7501, so a harness that ends without saying
// so is still seen to have ended (ADR 26-12-01-895).
package primaryrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/discobox-ai/discobox/pkg/programstatus"
)

// Command is the subcommand of the agent binary the two scripts run.
const Command = "runner"

// App is the app the runner's reports name: the platform's, not the
// harness's.
const App = "discobox"

// Run is one step of the runner or the restore hook: args name it. Reports go
// to stdout, the terminal; messages go to stderr.
func Run(args []string) int {
	return run(args, os.Stdout, os.Stderr)
}

func run(args []string, stdout, stderr io.Writer) int {
	var verb string
	if len(args) > 0 {
		verb, args = args[0], args[1:]
	}
	switch {
	case verb == "gate" && len(args) > 0:
		return gate(args[0], len(args) > 1 && args[1] == "--harness", stdout, stderr)
	case verb == "report" && len(args) == 1:
		status, err := strconv.Atoi(args[0])
		if err != nil {
			break
		}
		reportExit(stdout, status)
		return 0
	case verb == "started" && len(args) == 0:
		started()
		return 0
	case verb == "takeover":
		return takeover(len(args) == 1 && args[0] == "--fish", stdout, stderr)
	case verb == "confirm" && len(args) == 1:
		return confirm(args[0] == "true", stderr)
	}
	fmt.Fprintln(stderr, "usage: discobox-sandbox-agent runner gate <source> [--harness] | started | report <status> | takeover [--fish] | confirm <true|false>")
	return 2
}

// gate runs the source's pre-harness hook, if it has one. A failure is
// reported as the harness not starting where one was to start.
func gate(root string, harness bool, stdout, stderr io.Writer) int {
	// The signals a shell keeps from ending it while its foreground child
	// runs. The terminal sends them to the job's whole group, so the hook gets
	// them itself; this process stays to say how it ended.
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGHUP, syscall.SIGTERM)
	defer signal.Stop(signals)

	hook := filepath.Join(root, ".discobox", "scripts", "pre-harness")
	code, err := primaryGate(root, hook, signals)
	if err != nil {
		fmt.Fprintf(stderr, "discobox: %s failed (status %d): %v\n", hook, code, err)
		if harness {
			report(stdout, programstatus.Error, fmt.Sprintf("the harness did not start: %s failed (status %d)", hook, code))
		}
	}
	return code
}

// reportExit reports the status the runner's shell has for its harness.
func reportExit(stdout io.Writer, status int) {
	switch {
	case status == 0:
		// A clean end says nothing beside done: the msg follows the box's
		// name in every listing, and a finished session's has none.
		report(stdout, programstatus.Done, "")
	case status == 126 || status == 127:
		report(stdout, programstatus.Error, fmt.Sprintf("the harness did not start: status %d", status))
	case status > 128:
		sig := syscall.Signal(status - 128)
		report(stdout, programstatus.Error, fmt.Sprintf("the harness was killed by signal %d (%s)", int(sig), sig))
	default:
		report(stdout, programstatus.Error, fmt.Sprintf("the harness exited with status %d", status))
	}
}

// report writes one OSC 7501 root record to the terminal. A terminal that
// does not speak the protocol ignores it, and the shim keeps it as the
// terminal's status (ADR 26-10-16-424 §2).
func report(stdout io.Writer, state programstatus.State, msg string) {
	_, _ = io.WriteString(stdout, programstatus.Record{State: state, Progress: -1, App: App, Msg: msg}.Sequence())
}

func primaryGate(root, hook string, signals <-chan os.Signal) (int, error) {
	_, err := os.Lstat(hook)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 126, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return 126, err
	}
	resolved, err := filepath.EvalSymlinks(hook)
	if err != nil {
		return 126, err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(rel) {
		return 126, fmt.Errorf("the hook must resolve inside the source checkout")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return 126, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return 126, fmt.Errorf("the hook must be a regular executable file")
	}
	// Both processes share the shell's foreground process group. The child
	// receives terminal signals; this process, which catches them, prints the
	// failure and prevents continuation even if the hook catches an interrupt.
	cmd := exec.CommandContext(context.Background(), resolved)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	select {
	case sig := <-signals:
		number, _ := sig.(syscall.Signal)
		return 128 + int(number), fmt.Errorf("interrupted by %s", sig)
	default:
	}
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			status, _ := exited.Sys().(syscall.WaitStatus)
			if status.Signaled() {
				return 128 + int(status.Signal()), err
			}
			return exited.ExitCode(), err
		}
		return 126, err
	}
	return 0, nil
}
