//go:build unix

package consolepty

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// session runs the helper with args, feeding it the frames written to its
// returned writer, and collects what it writes.
type session struct {
	in     *io.PipeWriter
	out    *io.PipeReader
	status chan int
}

func start(t *testing.T, args ...string) *session {
	t.Helper()
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	s := &session{in: inWriter, out: outReader, status: make(chan int, 1)}
	go func() {
		s.status <- Run(args, inReader, outWriter, io.Discard)
		_ = outWriter.Close()
	}()
	t.Cleanup(func() { _ = inWriter.Close(); _ = outReader.Close() })
	return s
}

func (s *session) send(t *testing.T, kind byte, payload []byte) {
	t.Helper()
	if err := frame.Write(s.in, kind, payload); err != nil {
		t.Fatalf("write frame %d: %v", kind, err)
	}
}

// readUntil reads frames until the terminal's output holds want, and
// returns that output.
func (s *session) readUntil(t *testing.T, want string) string {
	t.Helper()
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() {
		for {
			next, err := frame.Read(s.out)
			if err != nil {
				done <- err
				return
			}
			if next.Type == frame.Stdout {
				output.Write(next.Payload)
				if strings.Contains(output.String(), want) {
					done <- nil
					return
				}
			}
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("output ended before %q: %v; got %q", want, err, output.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no %q in the terminal's output", want)
	}
	return output.String()
}

// exit reads frames until the Exit frame, and returns it and the output
// before it.
func (s *session) exit(t *testing.T) (frame.ExitPayload, string, []string) {
	t.Helper()
	var output bytes.Buffer
	var errs []string
	for {
		next, err := frame.Read(s.out)
		if err != nil {
			t.Fatalf("no Exit frame: %v; output %q", err, output.String())
		}
		switch next.Type {
		case frame.Stdout:
			output.Write(next.Payload)
		case frame.Error:
			errs = append(errs, string(next.Payload))
		case frame.Exit:
			exit, err := frame.DecodeExit(next.Payload)
			if err != nil {
				t.Fatal(err)
			}
			return exit, output.String(), errs
		default:
			t.Fatalf("unexpected frame %d", next.Type)
		}
	}
}

func TestRunsTheProgramOnATerminalOfTheSizeAsked(t *testing.T) {
	s := start(t, "--rows", "31", "--cols", "97", "--", "sh", "-c", `stty size; [ -t 0 ] && echo on-a-tty; echo "term=$TERM"; exit 3`)
	exit, output, _ := s.exit(t)
	if exit.Status != "exited" || exit.ExitCode == nil || *exit.ExitCode != 3 {
		t.Fatalf("exit = %+v, want exited 3", exit)
	}
	for _, want := range []string{"31 97", "on-a-tty", "term="} {
		if !strings.Contains(output, want) {
			t.Fatalf("output %q lacks %q", output, want)
		}
	}
	if status := <-s.status; status != 0 {
		t.Fatalf("helper status = %d, want 0", status)
	}
}

func TestInputAndResizeReachTheTerminal(t *testing.T) {
	s := start(t, "--rows", "24", "--cols", "80", "--", "sh", "-c", `echo ready; read line; echo "got:$line"; stty size`)
	s.readUntil(t, "ready")
	resize, err := frame.EncodeResize(132, 50)
	if err != nil {
		t.Fatal(err)
	}
	s.send(t, frame.Resize, resize)
	s.send(t, frame.Input, []byte("hello\r"))
	exit, output, _ := s.exit(t)
	if exit.ExitCode == nil || *exit.ExitCode != 0 {
		t.Fatalf("exit = %+v, want 0", exit)
	}
	if !strings.Contains(output, "got:hello") || !strings.Contains(output, "50 132") {
		t.Fatalf("output %q lacks the line read or the new size", output)
	}
}

func TestCtrlCTypedReachesTheForegroundJob(t *testing.T) {
	s := start(t, "--", "sh", "-c", `echo ready; sleep 30`)
	s.readUntil(t, "ready")
	// Ctrl-C is a byte on a terminal: the line discipline makes it SIGINT.
	s.send(t, frame.Input, []byte{0x03})
	exit, _, _ := s.exit(t)
	if exit.ExitCode == nil || *exit.ExitCode != 130 {
		t.Fatalf("exit = %+v, want 130", exit)
	}
}

func TestTheEndOfInputHangsUpTheProgram(t *testing.T) {
	s := start(t, "--", "sh", "-c", `echo ready; sleep 30`)
	s.readUntil(t, "ready")
	_ = s.in.Close()
	select {
	case status := <-s.status:
		if status != 0 {
			t.Fatalf("helper status = %d, want 0", status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the helper did not end with its input")
	}
}

func TestAProgramThatCannotStartIsAnErrorThenAFailedExit(t *testing.T) {
	s := start(t, "--", "/nonexistent/program")
	exit, _, errs := s.exit(t)
	if exit.Status != "failed" || len(errs) != 1 || !strings.Contains(errs[0], "/nonexistent/program") {
		t.Fatalf("exit = %+v, errors %q; want a failed exit naming the program", exit, errs)
	}
	if status := <-s.status; status == 0 {
		t.Fatal("helper status = 0 for a program that never started")
	}
}

func TestUnknownArgumentsAreAFailedExit(t *testing.T) {
	s := start(t, "--bogus")
	exit, _, errs := s.exit(t)
	if exit.Status != "failed" || len(errs) != 1 {
		t.Fatalf("exit = %+v, errors %q; want one error and a failed exit", exit, errs)
	}
	if _, err := frame.Read(s.out); !errors.Is(err, io.EOF) {
		t.Fatalf("frame after the exit: %v", err)
	}
}

// A program that stops reading its terminal does not stop the helper reading
// frames: typed input waits in its queue, and a Resize sent after a flood of
// it still reaches the terminal.
func TestFramesAreReadPastAProgramNotReading(t *testing.T) {
	s := start(t, "--rows", "24", "--cols", "80", "--", "sh", "-c", `stty -icanon; echo ready; sleep 3; stty size`)
	s.readUntil(t, "ready")
	flood := bytes.Repeat([]byte("x"), 4096)
	for range 512 {
		s.send(t, frame.Input, flood)
	}
	resize, err := frame.EncodeResize(111, 44)
	if err != nil {
		t.Fatal(err)
	}
	s.send(t, frame.Resize, resize)
	exit, output, _ := s.exit(t)
	if exit.ExitCode == nil || *exit.ExitCode != 0 || !strings.Contains(output, "44 111") {
		t.Fatalf("exit %+v, output tail %q; want the size sent after the flood", exit, output[max(0, len(output)-200):])
	}
}

// Input a program leaves unread past the helper's limit ends the console, and
// says why, rather than any of it being dropped.
func TestUnreadInputPastTheLimitEndsTheConsole(t *testing.T) {
	s := start(t, "--", "sh", "-c", `stty -icanon; echo ready; sleep 30`)
	s.readUntil(t, "ready")
	exited := make(chan struct{})
	var exit frame.ExitPayload
	var errs []string
	go func() {
		defer close(exited)
		exit, _, errs = s.exit(t)
	}()
	// Sent apart from waiting: past the limit the helper stops reading, and
	// a write to it then waits until the test's cleanup closes the pipe.
	// The program's terminal takes a little, and the writer one chunk.
	go func() {
		flood := bytes.Repeat([]byte("x"), 64*1024)
		for sent := 0; sent <= 2*inputLimit; sent += len(flood) {
			if err := frame.Write(s.in, frame.Input, flood); err != nil {
				return
			}
		}
	}()
	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatal("the console did not end past the input limit")
	}
	if exit.Status != "failed" || len(errs) != 1 || !strings.Contains(errs[0], "unread") {
		t.Fatalf("exit %+v, errors %q; want a failed exit saying input went unread", exit, errs)
	}
}
