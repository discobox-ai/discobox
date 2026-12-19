package execs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/procio"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// RunRexLauncher is a rex block's program for one exec run (ADR 26-12-08-817
// §4, ADR 26-12-12-338 §2): it reports to the agent, is adopted into the run's
// scope, takes the run's spec, and execs the program in its own place. What
// held the program as its parent is its keeper's (RunRexKeeper), and rex sees
// the program as what it started, so it trusts what the program reports.
//
// It returns only when the program did not start. Its terminal is the
// program's, so once the spec arrives it writes nothing there to be seen but
// what a shell would say of a program that cannot be run.
func RunRexLauncher(launchSocket, execID string) int {
	conn, spec, err := takeLaunchSpec(launchSocket, execID)
	if err != nil {
		// Nothing runs yet, so the block's terminal is where this is seen.
		fmt.Fprintf(os.Stderr, "discobox: launch exec %s: %v\r\n", execID, err)
		return 1
	}
	// The exec below closes the connection, which is what says it happened.
	defer func() { _ = conn.Close() }()
	report := func(r rexexec.LaunchReport) { _ = rexexec.WriteLine(conn, r) }
	fail := func(err error) int {
		report(rexexec.LaunchReport{Error: err.Error()})
		return 1
	}
	// A program that could not be run ends as a shell ends it: the reason on
	// the terminal, and the exit a shell gives it (#1542).
	notRunnable := func(code int64, message string) int {
		_, _ = os.Stdout.WriteString(message + "\r\n")
		report(rexexec.LaunchReport{NotRunnable: &code, Error: message})
		return int(code)
	}

	env := launchEnv(os.Environ(), spec.Env)
	program, err := lookPath(spec.Command[0], env)
	if err != nil {
		return notRunnable(procio.NotFoundExit, spec.Command[0]+": command not found")
	}
	if err := becomeLaunchUser(spec); err != nil {
		return fail(err)
	}
	if spec.Workdir != "" {
		if err := os.Chdir(spec.Workdir); err != nil {
			return fail(err)
		}
	}
	identity, _ := processIdentity(os.Getpid())
	report(rexexec.LaunchReport{Started: &rexexec.LaunchStarted{PID: int64(os.Getpid()), Identity: identity, StartedAt: time.Now().UTC()}})
	command := append([]string{program}, spec.Command[1:]...)
	err = syscall.Exec(program, command, env)
	if notRunnableErr, ok := errors.AsType[*procio.NotRunnableError](procio.ExecError(procio.Options{Command: command, Dir: spec.Workdir}, err)); ok {
		return notRunnable(notRunnableErr.Code, spec.Command[0]+": "+notRunnableErr.Reason)
	}
	return fail(fmt.Errorf("exec %s: %w", spec.Command[0], err))
}

// becomeLaunchUser drops a launcher that runs as root, under a root rex, to
// the run's user. One that runs as the run user is it already.
func becomeLaunchUser(spec rexexec.LaunchSpec) error {
	if os.Getuid() != 0 || spec.UID == nil || spec.GID == nil {
		return nil
	}
	groups := make([]int, len(spec.Groups))
	for i, group := range spec.Groups {
		groups[i] = int(group)
	}
	if err := syscall.Setgroups(groups); err != nil {
		return fmt.Errorf("set the run's groups: %w", err)
	}
	if err := syscall.Setgid(int(*spec.GID)); err != nil {
		return fmt.Errorf("set the run's group: %w", err)
	}
	if err := syscall.Setuid(int(*spec.UID)); err != nil {
		return fmt.Errorf("set the run's user: %w", err)
	}
	return nil
}

// launchEnv is the program's environment: what a unit's process starts with,
// without what is rex's or the unit's own, with the spec's laid over it. Each
// name is there once, with its last value: an exec keeps every entry, and a
// program reads the first.
func launchEnv(base, spec []string) []string {
	all := append(launcherBaseEnv(base), spec...)
	at := make(map[string]int, len(all))
	out := make([]string, 0, len(all))
	for _, entry := range all {
		name, _, _ := strings.Cut(entry, "=")
		if i, ok := at[name]; ok {
			out[i] = entry
			continue
		}
		at[name] = len(out)
		out = append(out, entry)
	}
	return out
}

// takeLaunchSpec says which exec this is on the launch socket and takes the
// run's spec.
func takeLaunchSpec(launchSocket, execID string) (net.Conn, rexexec.LaunchSpec, error) {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "unix", launchSocket)
	if err != nil {
		return nil, rexexec.LaunchSpec{}, fmt.Errorf("reach the sandbox agent: %w", err)
	}
	// Past the wait the agent may make for the run's scope and keeper.
	_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	if err := rexexec.WriteLine(conn, rexexec.LaunchHello{ExecID: execID}); err != nil {
		_ = conn.Close()
		return nil, rexexec.LaunchSpec{}, err
	}
	var answer struct {
		rexexec.LaunchSpec
		Error string `json:"error"`
	}
	reader := rexexec.NewLineReader(conn)
	if err := reader.Read(&answer); err != nil {
		_ = conn.Close()
		return nil, rexexec.LaunchSpec{}, fmt.Errorf("take the launch spec: %w", err)
	}
	if answer.Error != "" {
		_ = conn.Close()
		return nil, rexexec.LaunchSpec{}, errors.New(answer.Error)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, answer.LaunchSpec, nil
}

// launcherBaseEnv is what a launcher keeps of its own environment for the
// program: what a unit's process starts with, without what is rex's or this
// unit's own. The spec's environment is laid over it, as a shim laid the
// exec's over its own.
func launcherBaseEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		switch {
		case strings.HasPrefix(name, "REX_"),
			strings.HasPrefix(name, "LISTEN_"),
			strings.HasPrefix(name, "WATCHDOG_"):
			continue
		}
		switch name {
		case "NOTIFY_SOCKET", "INVOCATION_ID", "JOURNAL_STREAM", "SYSTEMD_EXEC_PID", "MANAGERPID",
			"RUNTIME_DIRECTORY", "STATE_DIRECTORY", "GODEBUG", "SHELL", "PWD", "OLDPWD", "SHLVL", "_":
			continue
		}
		out = append(out, entry)
	}
	return out
}
