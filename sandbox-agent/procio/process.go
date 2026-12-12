// Package procio runs a process and owns its input and output, whether that is
// a PTY or a set of pipes.
//
// It exists as its own package because the details here are subtle in ways that
// are invisible at the call site and expensive to discover in production: which
// end of a pipe each side owns, what a signal name means for a process group
// the kernel treats as orphaned, and what exit status a signal death should
// report. Isolating them makes each one testable with a real process and
// nothing else — no sockets, no attach protocol, no sandbox.
package procio

import (
	"context"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/creack/pty"
)

// Options describes a process to start. The caller supplies a fully resolved
// environment and SysProcAttr; resolving a sandbox user into credentials is not
// this package's business.
type Options struct {
	Command []string
	Dir     string
	// Env is the complete environment, as exec.Cmd expects it.
	Env         []string
	SysProcAttr *syscall.SysProcAttr
	// TTY starts the process on a pseudo-terminal instead of pipes. Its stdout
	// and stderr are merged by the kernel onto the PTY, so Stderr is nil.
	TTY     bool
	Winsize *pty.Winsize
	// Terminal starts the process on a terminal the caller already holds,
	// as its controlling terminal and the foreground of a session of its
	// own, instead of on pipes or a new PTY. The caller keeps the terminal:
	// it is neither read nor closed here, and its output is the terminal's
	// owner's to read. A rex launcher starts its program on the terminal rex
	// gave the launcher (ADR 26-12-08-817 §4); the launcher must have given
	// that terminal up as its own controlling terminal first.
	Terminal *os.File
}

// Process is a started process and the descriptors the parent holds for it.
type Process struct {
	cmd *exec.Cmd
	tty *os.File
	// borrowed marks a tty the caller holds (Options.Terminal): Hangup and
	// Close leave it open.
	borrowed bool
	stdin    io.WriteCloser
	stdout   *os.File
	stderr   *os.File

	// handleMu guards handle, which Signal uses while Close may release it.
	handleMu sync.Mutex
	// handle is the platform's own hold on the process, taken at Start and
	// kept until Close (holdProcess): on Windows the handle signals are sent
	// through, so a late one cannot reach another process given the same PID.
	handle processHandle
}

// Start launches the process.
func Start(opts Options) (*Process, error) {
	if len(opts.Command) == 0 {
		return nil, os.ErrInvalid
	}
	// The process's lifetime belongs to its owner, which stops it explicitly;
	// it is deliberately not tied to a request context.
	cmd := exec.CommandContext(context.Background(), opts.Command[0], opts.Command[1:]...) //nolint:gosec // the command is caller-supplied by design.
	cmd.Dir = opts.Dir
	cmd.Env = opts.Env
	cmd.SysProcAttr = opts.SysProcAttr

	start := startPipes
	switch {
	case opts.Terminal != nil:
		start = func(cmd *exec.Cmd) (*Process, error) { return startOnTerminal(cmd, opts.Terminal) }
	case opts.TTY:
		start = func(cmd *exec.Cmd) (*Process, error) { return startTTY(cmd, opts.Winsize) }
	}
	proc, err := start(cmd)
	if err != nil {
		return nil, notRunnable(opts, err)
	}
	// Taken now, before anyone can Wait: until then os/exec holds the process
	// open, so its PID still names this child and nothing else.
	handle, err := holdProcess(cmd.Process)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		proc.Close()
		return nil, err
	}
	proc.handle = handle
	return proc, nil
}

// NotRunnableError is a start that failed because the program itself could
// not be run: it is not there, or it is there and cannot be executed. Every
// other start failure (the working directory, the terminal, the process
// handle) is returned as it came.
type NotRunnableError struct {
	// Code is the exit status a shell gives a command it could not run: 127
	// for one that is not there, 126 for one that cannot be executed.
	Code int64
	// Reason says why, as a shell's message does after the command's name.
	Reason string
	Err    error
}

func (e *NotRunnableError) Error() string { return e.Reason + ": " + e.Err.Error() }

func (e *NotRunnableError) Unwrap() error { return e.Err }

// The exit statuses of a NotRunnableError.
const (
	NotFoundExit      = 127
	NotExecutableExit = 126
)

func startTTY(cmd *exec.Cmd, winsize *pty.Winsize) (*Process, error) {
	tty, err := pty.StartWithSize(cmd, winsize)
	if err != nil {
		return nil, err
	}
	// One device carries both directions, and the kernel has already merged
	// stdout and stderr onto it before the parent can see them.
	return &Process{cmd: cmd, tty: tty, stdin: tty, stdout: tty}, nil
}

func startPipes(cmd *exec.Cmd) (*Process, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Own the output pipes rather than using cmd.StdoutPipe/StderrPipe. Wait
	// closes the pipes it created as soon as the process exits — the os/exec
	// docs call it incorrect to Wait while reads are outstanding — and the
	// owner of a Process waits in parallel with draining it. Pipes created here
	// are never touched by Wait, so a reader always drains to EOF instead of
	// racing a fast command's output away.
	stdout, stdoutIn, err := os.Pipe()
	if err != nil {
		closeAll(stdin)
		return nil, err
	}
	stderr, stderrIn, err := os.Pipe()
	if err != nil {
		closeAll(stdin, stdout, stdoutIn)
		return nil, err
	}
	cmd.Stdout = stdoutIn
	cmd.Stderr = stderrIn
	if err := cmd.Start(); err != nil {
		closeAll(stdin, stdout, stdoutIn, stderr, stderrIn)
		return nil, err
	}
	// The child holds its own descriptors now; drop the parent's copies of the
	// write ends so the readers see EOF when the process exits.
	closeAll(stdoutIn, stderrIn)
	return &Process{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

// PID is the process id, which is also its process group id: every process
// starts in a new session (see the caller's SysProcAttr).
func (p *Process) PID() int64 { return int64(p.cmd.Process.Pid) }

// TTY is the PTY master, or nil for a pipe process.
func (p *Process) TTY() *os.File { return p.tty }

// Stdout is the process's output: the PTY for a TTY process, the stdout pipe
// otherwise. It reaches EOF when the process exits.
func (p *Process) Stdout() io.Reader { return p.stdout }

// Stderr is the process's error output, or nil for a TTY process, which has
// none to give: the kernel merged it onto the PTY.
func (p *Process) Stderr() io.Reader {
	if p.stderr == nil {
		return nil
	}
	return p.stderr
}

// WriteInput writes to the process's stdin.
func (p *Process) WriteInput(payload []byte) (int, error) { return p.stdin.Write(payload) }

// CloseInput closes stdin so a command reading to EOF terminates. It is a no-op
// for a TTY process, whose input side is the terminal itself and must stay open.
func (p *Process) CloseInput() {
	if p.tty != nil || p.stdin == nil {
		return
	}
	_ = p.stdin.Close()
}

// Hangup closes the PTY master, which is what a terminal going away is: the
// kernel hangs up the slave, so a read the program has blocked on it ends in
// EOF or EIO instead of waiting for a key. It is a no-op for a pipe process,
// and Close still releases everything else.
//
// The master is a blocking descriptor (the pty package's ioctls put it in
// blocking mode), and Go closes a blocking descriptor only once a read
// pending on it returns: the hangup lands with the next output the program
// writes, or at once when nothing is reading.
func (p *Process) Hangup() {
	if p.tty == nil || p.borrowed {
		return
	}
	_ = p.tty.Close()
}

// Close releases every descriptor the parent holds, and its hold on the
// process.
func (p *Process) Close() {
	p.handleMu.Lock()
	p.handle.release()
	p.handle = processHandle{}
	p.handleMu.Unlock()
	if p.tty != nil {
		if !p.borrowed {
			closeAll(p.tty)
		}
		return
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	closeAll(p.stdout, p.stderr)
}

// Status is how a process ended.
type Status struct {
	// ExitCode follows the shell convention: the process's own status, or
	// 128+signum when a signal killed it.
	ExitCode int64
	// Err is the error Wait reported, if any. A non-zero exit is an error here
	// as well as a code.
	Err error
	// Signal is the signal that killed the process, or 0 when it exited.
	Signal syscall.Signal
}

// Wait blocks until the process exits.
func (p *Process) Wait() Status {
	err := p.cmd.Wait()
	status := Status{Err: err}
	if state := p.cmd.ProcessState; state != nil {
		status.ExitCode = exitCodeFromState(state)
		if wait, ok := state.Sys().(syscall.WaitStatus); ok && wait.Signaled() {
			status.Signal = wait.Signal()
		}
	}
	return status
}

// Signal delivers a named signal to the process group, by the platform's
// nearest mechanism when it cannot deliver the signal itself, and reports what
// it became. On a POSIX PTY a signal that ends a program goes to the terminal's
// foreground group, where a local terminal's would land (ForegroundGroup);
// suspend and resume stay on the process's own group. A Delivery that is
// Mapped is something the exec's record has to say, because the client asked
// for something else.
func (p *Process) Signal(name string) (Delivery, error) {
	p.handleMu.Lock()
	defer p.handleMu.Unlock()
	return signalProcessGroup(p.cmd, p.handle, p.foregroundGroup, name)
}

// foregroundGroup is the group in front on the process's terminal, or zero. A
// borrowed terminal is one this process does not control, which only the
// program's own view of it tells.
func (p *Process) foregroundGroup() int {
	if p.borrowed {
		return foregroundGroupOf(int(p.PID()))
	}
	return ForegroundGroup(p.tty)
}

// Terminate asks the process group to stop.
func (p *Process) Terminate() { terminateProcessGroup(p.cmd) }

// Kill ends the process itself — not its group — through Go's own handle on
// it, which can never reach another process: once Wait has reaped it, Kill
// reports os.ErrProcessDone and signals nothing, and on Linux the signal goes
// through a pidfd. Signal, by contrast, names the group by number, which after
// the reap may be someone else's.
func (p *Process) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return os.ErrProcessDone
	}
	return p.cmd.Process.Kill()
}

// Resize sets the PTY size. It is a no-op for a pipe process.
func (p *Process) Resize(rows, cols uint16) error {
	if p.tty == nil {
		return nil
	}
	return pty.Setsize(p.tty, &pty.Winsize{Rows: rows, Cols: cols})
}

func closeAll(files ...io.Closer) {
	for _, file := range files {
		if file == nil {
			continue
		}
		_ = file.Close()
	}
}
