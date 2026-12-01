// Package primaryrun is `discobox-primary-run`, the foreground job a Linux
// primary terminal's login shell runs its harness under: it runs the source's
// pre-harness gate (ADR 26-11-05-719), then the harness as its own child, and
// reports how the harness ended over OSC 7501 on the terminal, so a harness
// that ends without saying so is still seen to have ended
// (ADR 26-12-01-895).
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
	"syscall"

	"github.com/discobox-ai/discobox/pkg/programstatus"
)

// App is the app the runner's reports name: the platform's, not the
// harness's.
const App = "discobox"

// Run is the runner: args are the source root, then the harness argv, if any.
// It returns the status the shell's job exits with, which is the harness's own
// when one ran. Its reports go to stdout, the terminal; its messages to
// stderr.
func Run(args []string) int {
	return run(args, os.Stdout, os.Stderr)
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "discobox-primary-run: missing source root")
		return 2
	}
	// The signals a shell keeps from ending it while its foreground child
	// runs. The terminal sends them to the job's whole group, so the hook or
	// the harness gets them itself; the runner stays to say how it ended.
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGHUP, syscall.SIGTERM)
	defer signal.Stop(signals)

	hook := filepath.Join(args[0], ".discobox", "scripts", "pre-harness")
	if code, err := primaryGate(args[0], hook, signals); err != nil {
		fmt.Fprintf(stderr, "discobox: %s failed (status %d): %v\n", hook, code, err)
		if len(args) > 1 {
			report(stdout, programstatus.Error, fmt.Sprintf("the harness did not start: %s failed (status %d)", hook, code))
		}
		return code
	}
	if len(args) == 1 {
		return 0 // Return to the existing login shell, without nesting one.
	}
	code, msg := runHarness(args[1], args[2:], stderr)
	if code == 0 {
		report(stdout, programstatus.Done, msg)
	} else {
		report(stdout, programstatus.Error, msg)
	}
	return code
}

// runHarness runs the harness, name and its args, as this process's child, on
// the same terminal and in the same process group, and returns the status the
// shell would report for it with what the runner reports of it.
func runHarness(name string, args []string, stderr io.Writer) (int, string) {
	path, err := exec.LookPath(name)
	if err != nil {
		fmt.Fprintf(stderr, "discobox: start harness %q: %v\n", name, err)
		return 127, fmt.Sprintf("the harness did not start: %v", err)
	}
	cmd := exec.CommandContext(context.Background(), path, args...)
	cmd.Args[0] = name
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "discobox: start harness %q: %v\n", name, err)
		return 126, fmt.Sprintf("the harness did not start: %v", err)
	}
	err = cmd.Wait()
	var exited *exec.ExitError
	switch {
	case err == nil:
		// A clean end says nothing beside done: the msg follows the box's
		// name in every listing, and a finished session's has none.
		return 0, ""
	case errors.As(err, &exited):
		status, _ := exited.Sys().(syscall.WaitStatus)
		if status.Signaled() {
			return 128 + int(status.Signal()), fmt.Sprintf("the harness was killed by signal %d (%s)", int(status.Signal()), status.Signal())
		}
		return exited.ExitCode(), fmt.Sprintf("the harness exited with status %d", exited.ExitCode())
	default:
		return 1, fmt.Sprintf("the harness could not be waited on: %v", err)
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
	// receives terminal signals; the runner, kept alive by Run, prints the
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
