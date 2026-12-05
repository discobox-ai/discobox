// discobox-dev-server is the dev loop's run step: it runs the freshly built
// server and keeps its output in the server log as well as on the terminal.
//
// A dev server's terminal is the only account of what it did, and a terminal's
// scrollback keeps an hour at best — less when slow-statement lines fill it,
// and nothing of the process before the last hot-reload restart. So every
// restart's output is also appended to the file an autolaunched server writes
// (endpoint.ServerLogPath: `discobox admin server logs` reads it back), under a
// banner naming the pid and the commit the server was built from, and closed by
// a line saying how that process ended.
//
// It is a program rather than a `| tee` in .wnb.yaml because the loop runs on
// Windows too, and a pipeline's status is its last command's: watchnbuild
// would read every crash as a clean exit and stop retrying it.
package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
)

// outputSettleWait bounds how long the output is drained after the server
// exits. The pipes close with it; only a descendant that inherited them and
// outlived it keeps them open, and the loop must not wait on that.
const outputSettleWait = time.Second

func main() {
	// The server handles its own interrupt. watchnbuild signals the whole
	// process group, and a terminal's Ctrl-C reaches every process in the
	// foreground one, so the server already has the signal; this process stays
	// to copy what the server says while it shuts down, and exits with it.
	signal.Ignore(os.Interrupt, syscall.SIGTERM)

	code, err := run(os.Args[1:], serverLogPath(), os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "discobox-dev-server: "+err.Error())
		os.Exit(1)
	}
	os.Exit(code)
}

// serverLogPath is the server log in the state directory the server itself
// will resolve.
func serverLogPath() string {
	// The server reads DISCOBOX_STATE_DIR from its env file (.env, in the dev
	// loop) as well as from the environment; loading the same file the same
	// way here is what puts the log in the state directory the server uses.
	// The server inherits the result and loads the file over it, which
	// changes nothing.
	endpoint.LoadServerEnvFile()
	return endpoint.ServerLogPath()
}

// run starts the server named by args, copies its stdout and stderr to the
// given writers and to the log at logPath, and returns the exit code the
// server ended with. A log that cannot be opened is reported and skipped: the
// dev loop still runs a server without its history.
func run(args []string, logPath string, stdout, stderr io.Writer) (int, error) {
	if len(args) < 1 {
		return 0, errors.New("usage: discobox-dev-server <server> [args...]")
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return 0, err
	}
	child := exec.Command(args[0], args[1:]...) //nolint:gosec,noctx // The command is this tool's own argv, written in .wnb.yaml; the server is stopped by its signal, not a context.
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, outW, errW
	err = child.Start()
	// The child holds its own copies; closing ours is what lets the copies
	// below see EOF once the server is gone.
	_ = outW.Close()
	_ = errW.Close()
	if err != nil {
		_ = outR.Close()
		_ = errR.Close()
		return 0, err
	}

	// Opened after the start, so the banner carries the pid; what the server
	// wrote meanwhile waits in the pipe and lands below the banner.
	log := &serverLog{}
	launch := fmt.Sprintf("%s (pid %d, commit %s)", strings.Join(args, " "), child.Process.Pid, commitOf(args[0]))
	if file, err := endpoint.OpenServerLog(logPath, launch); err != nil {
		fmt.Fprintf(stderr, "discobox-dev-server: %v; this server's output is on the terminal only\n", err)
	} else {
		log.file = file
		fmt.Fprintf(stderr, "discobox-dev-server: server output is also kept in %s (discobox admin server logs)\n", logPath)
	}

	var copiers sync.WaitGroup
	for _, stream := range []struct {
		dst io.Writer
		src *os.File
	}{{stdout, outR}, {stderr, errR}} {
		copiers.Go(func() {
			_, _ = io.Copy(tee{stream.dst, log}, stream.src)
		})
	}
	waitErr := child.Wait()
	drained := make(chan struct{})
	go func() {
		copiers.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(outputSettleWait):
	}

	var exit *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exit) {
		log.close(fmt.Sprintf("pid %d: %v", child.Process.Pid, waitErr))
		return 0, waitErr
	}
	log.close(fmt.Sprintf("pid %d %s", child.Process.Pid, child.ProcessState))
	code := child.ProcessState.ExitCode()
	if code < 0 {
		// Killed by a signal: still a failure to the loop, which retries it.
		code = 1
	}
	return code, nil
}

// commitOf is the revision the server binary was built from, as the Go
// toolchain stamped it, marked when the tree had uncommitted changes. A dev
// build is usually dirty; the revision still says which commit it sat on.
func commitOf(path string) string {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	revision, modified := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if revision == "" {
		return "unknown"
	}
	if modified {
		revision += "+dirty"
	}
	return revision
}

// serverLog is the log both output streams write to. Writes are serialized so
// a stdout line and a stderr line are not interleaved mid-write, and a log
// that failed once is dropped rather than retried for every line.
type serverLog struct {
	mu   sync.Mutex
	file *os.File
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		if _, err := l.file.Write(p); err != nil {
			_ = l.file.Close()
			l.file = nil
		}
	}
	return len(p), nil
}

// close records how the process ended and closes the log. Output still
// arriving from a descendant afterwards is dropped.
func (l *serverLog) close(status string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return
	}
	_ = endpoint.WriteServerLogExit(l.file, status)
	_ = l.file.Close()
	l.file = nil
}

// tee copies to the terminal and the log, and never fails: an error from
// either must not stop the copy, or the server blocks on a full pipe.
type tee struct {
	terminal io.Writer
	log      *serverLog
}

func (t tee) Write(p []byte) (int, error) {
	_, _ = t.terminal.Write(p)
	_, _ = t.log.Write(p)
	return len(p), nil
}
