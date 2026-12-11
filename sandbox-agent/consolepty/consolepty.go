// Package consolepty is the agent's pool console helper (ADR 26-12-11-469 §1):
// a program run on a pty this process allocates, its terminal carried as
// execstream frames over this process's own stdin and stdout.
//
// It exists because the exec a pool console is opened through has no
// terminal on every backend: disco-vm's exec carries pipes only (its ADR
// 26-12-03-648). The pty is made here, on the pool's host, and the control
// plane relays the frames without reading them.
package consolepty

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/inputqueue"
	"github.com/discobox-ai/discobox/sandbox-agent/procio"
)

// outputGrace is how long the program's output is still read once it has
// exited. A process it left in the background can hold the terminal open, so
// the end of its output is not waited for past this.
const outputGrace = time.Second

// inputLimit is how many bytes of typed input wait for a program not reading
// its terminal while later frames are still read. Past it the console ends:
// input is never dropped, since what a pasted script loses is not visible.
const inputLimit = 8 << 20

// defaultTerm is the terminal type the program is given when this process was
// started with none, which an exec through a driver usually is.
const defaultTerm = "xterm-256color"

// Run is the helper, run with args (what follows agentlayer.ConsolePTYCommand):
// [--rows R --cols C] [-- CMD...]. It reads Input, Resize and Signal frames
// from in and writes Stdout frames and, last, one Exit frame to out. It
// returns this process's own status, not the program's, which the Exit frame
// carries.
//
// A failure before the program started is an Error frame, then an Exit frame
// saying it failed, so the control plane, which reads nothing, can still tell
// a helper that ran from one that never did: only the second writes nothing.
// When in ends (the control plane closed the exec) Run returns at once, and
// this process exiting closes the pty, which hangs the program up as a
// terminal going away does.
func Run(args []string, in io.Reader, out io.Writer, stderr io.Writer) int {
	w := &writer{out: out}
	command, size, err := parseArgs(args, stderr)
	if err != nil {
		return w.fail(err)
	}
	proc, err := procio.Start(procio.Options{
		Command: command,
		Env:     environ(),
		TTY:     true,
		Winsize: size,
	})
	if err != nil {
		return w.fail(fmt.Errorf("start %s on a terminal: %w", command[0], err))
	}
	// The pty is not closed here: its master is a blocking descriptor, which
	// Go closes only once the read pending on it returns. This process ending
	// is what closes it.

	output := make(chan struct{})
	go func() {
		defer close(output)
		buf := make([]byte, 32*1024)
		for {
			n, err := proc.Stdout().Read(buf)
			if n > 0 && w.write(frame.Stdout, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()

	// Typed input is written to the terminal apart from reading frames: a
	// program that stops reading its terminal fills it, and a write held
	// there must not keep a Resize or a Signal unread, nor the end of this
	// process's stdin unseen.
	typed := inputqueue.New(inputLimit)
	go func() {
		for {
			payload, ok := typed.Next()
			if !ok {
				return
			}
			_, _ = proc.WriteInput(payload)
		}
	}()
	overflowed := make(chan struct{})
	inputEnded := make(chan struct{})
	go func() {
		defer close(inputEnded)
		for {
			next, err := frame.Read(in)
			if err != nil {
				return
			}
			switch next.Type {
			case frame.Input:
				// Never dropped, and never waited on here, which would stop
				// reading frames: past the limit the console ends instead.
				if !typed.Push(next.Payload) {
					close(overflowed)
					return
				}
			case frame.Resize:
				if size, err := frame.DecodeResize(next.Payload); err == nil && size.Rows > 0 && size.Cols > 0 {
					_ = proc.Resize(size.Rows, size.Cols)
				}
			case frame.Signal:
				// On a terminal a signal goes to its foreground job, where a
				// local terminal's Ctrl-C would land.
				_, _ = proc.Signal(string(next.Payload))
			}
			// CloseInput is dropped: a terminal's input is never closed, and
			// the program reads end of input as ^D, typed as an Input frame.
		}
	}()

	exited := make(chan procio.Status, 1)
	go func() { exited <- proc.Wait() }()

	select {
	case <-inputEnded:
		// Nobody is left to read the terminal. The program is hung up as a
		// terminal going away hangs it up; this process ending then closes
		// the pty, which hangs up anything else still holding it.
		_, _ = proc.Signal("HUP")
		return 0
	case <-overflowed:
		// Ended as a terminal going away ends it, and said why, which only
		// this end of the stream can say: it owns the frames.
		_, _ = proc.Signal("HUP")
		return w.fail(fmt.Errorf("the program on the console's terminal left %d MiB of typed input unread; the console is ended rather than drop any of it", inputLimit>>20))
	case status := <-exited:
		select {
		case <-output:
		case <-time.After(outputGrace):
		}
		code := status.ExitCode
		return w.exit("exited", &code, "")
	}
}

func parseArgs(args []string, stderr io.Writer) ([]string, *pty.Winsize, error) {
	flags := flag.NewFlagSet("discobox-sandbox-agent --console-pty", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rows := flags.Uint("rows", 0, "the terminal's rows")
	cols := flags.Uint("cols", 0, "the terminal's columns")
	if err := flags.Parse(args); err != nil {
		return nil, nil, err
	}
	command := flags.Args()
	if len(command) == 0 {
		command = loginShell()
	}
	var size *pty.Winsize
	if *rows > 0 && *cols > 0 && *rows <= 0xffff && *cols <= 0xffff {
		size = &pty.Winsize{Rows: uint16(*rows), Cols: uint16(*cols)}
	}
	return command, size, nil
}

// loginShell is the program run when none is named: bash as a login shell,
// as the console was before its terminal was taken away, or sh where a base
// has no bash.
func loginShell() []string {
	for _, shell := range []string{"/bin/bash", "/usr/bin/bash"} {
		if _, err := os.Stat(shell); err == nil {
			return []string{shell, "-l"}
		}
	}
	return []string{"/bin/sh", "-l"}
}

// environ is this process's environment, with a terminal type when it has
// none: the exec that started it had no terminal to name.
func environ() []string {
	env := os.Environ()
	if os.Getenv("TERM") == "" {
		env = append(env, "TERM="+defaultTerm)
	}
	return env
}

// writer writes whole frames to out, one at a time, and nothing after Exit.
type writer struct {
	mu     sync.Mutex
	out    io.Writer
	closed bool
}

var errExited = errors.New("the exit was written")

func (w *writer) write(kind byte, payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errExited
	}
	return frame.Write(w.out, kind, payload)
}

// exit writes the Exit frame, last, and is what Run returns.
func (w *writer) exit(status string, code *int64, message string) int {
	payload, err := frame.EncodeExit(status, code, message)
	if err != nil {
		return 1
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if frame.Write(w.out, frame.Exit, payload) != nil {
		return 1
	}
	return 0
}

// fail reports a console that ended without its program's status (one that
// could not start, or whose input overflowed): an Error frame saying why, then
// an Exit frame saying it failed.
func (w *writer) fail(err error) int {
	_ = w.write(frame.Error, []byte(err.Error()))
	w.exit("failed", nil, err.Error())
	return 1
}
