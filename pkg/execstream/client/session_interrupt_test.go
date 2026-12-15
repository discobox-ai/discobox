package client

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// compressInterruptStall makes the escape's patience test-sized. The rule it
// enforces is "the interrupt before this one has gone unanswered", not a
// particular number of seconds.
func compressInterruptStall(t *testing.T) {
	t.Helper()
	previous := interruptStall
	interruptStall = 10 * time.Millisecond
	t.Cleanup(func() { interruptStall = previous })
}

// deliveryPipe is a transport that acknowledges, like the resumable stream the
// CLI attaches terminals over. Positions are counted per frame written, which
// is all the escape needs: a position it recorded, and whether the host has
// caught up to it.
type deliveryPipe struct {
	*pipeConn
	mu           sync.Mutex
	accepted     uint64
	acknowledged uint64
}

func (c *deliveryPipe) WriteFrame(typ byte, payload []byte) error {
	c.mu.Lock()
	c.accepted++
	c.mu.Unlock()
	return c.pipeConn.WriteFrame(typ, payload)
}

func (c *deliveryPipe) Positions() (uint64, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.accepted, c.acknowledged
}

// applyAll is the host acknowledging everything written so far.
func (c *deliveryPipe) applyAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.acknowledged = c.accepted
}

// A remote that never answers leaves the caller nothing that ends the attach,
// so repeated interrupts end it here instead — after warning that they will.
func TestUnansweredInterruptsEndTheSession(t *testing.T) {
	compressInterruptStall(t)
	conn, remote := newPipe(t)
	console := newFakeConsole()
	notices := make(chan struct{}, 4)
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Console: console, Kind: "test",
		InterruptNotice: func() { notices <- struct{}{} },
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	// The first two are forwarded like any other signal; only the third, with
	// both of them still unanswered, escapes.
	for range 2 {
		console.deliver(t, os.Interrupt)
		if got := readFrames(t, remote, 1); len(got) != 1 || string(got[0].Payload) != "INT" {
			t.Fatalf("frame = %+v, want an INT signal", got)
		}
		time.Sleep(2 * interruptStall)
	}
	console.deliver(t, os.Interrupt)

	select {
	case err := <-done:
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("Run err = %v, want ErrInterrupted", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session did not end on repeated interrupts")
	}
	if len(notices) != 1 {
		t.Fatalf("notices = %d, want exactly one warning before the escape", len(notices))
	}
}

// A remote that is answering is not stalled, whatever it does about the
// interrupt itself, so the run starts over and the session stays up.
func TestAnsweredInterruptsNeverEscape(t *testing.T) {
	compressInterruptStall(t)
	conn, remote := newPipe(t)
	console := newFakeConsole()
	output := make(chan string, 4)
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: writerFunc(func(p []byte) { output <- string(p) }),
		Stderr: io.Discard, Console: console, Kind: "test",
		InterruptNotice: func() { t.Error("warned about a remote that was answering") },
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	for range 3 {
		console.deliver(t, os.Interrupt)
		readFrames(t, remote, 1)
		// The remote reacts, which is the only evidence a transport without
		// acknowledgements offers. Wait for the session to have taken it in
		// before the next interrupt asks whether it arrived.
		if err := frame.Write(remote, frame.Stdout, []byte("^C")); err != nil {
			t.Fatalf("write frame: %v", err)
		}
		select {
		case <-output:
		case <-time.After(3 * time.Second):
			t.Fatal("session never read the remote's answer")
		}
		time.Sleep(2 * interruptStall)
	}

	exit, _ := frame.EncodeExit("exited", ptr(int64(0)), "")
	_ = frame.Write(remote, frame.Exit, exit)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session did not finish")
	}
}

// Ctrl-C typed into a raw terminal is opaque data, so it counts only where the
// transport can prove the host never applied it.
func TestRawInterruptsEscapeWhenUnacknowledged(t *testing.T) {
	compressInterruptStall(t)
	pipe, remote := newPipe(t)
	conn := &deliveryPipe{pipeConn: pipe}
	console := newFakeConsole()
	copied := make(chan struct{})
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Console: console, RawMode: true, Kind: "test",
		CopyInput: typedInterrupts(3, nil, copied),
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	readFrames(t, remote, 2)
	select {
	case err := <-done:
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("Run err = %v, want ErrInterrupted", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session did not end on repeated raw interrupts")
	}
	waitForClose(t, copied, "typed interrupts to finish")
}

// The same keystrokes against a host that is applying them are an impatient
// caller in a healthy session, and must reach the remote untouched.
func TestAcknowledgedRawInterruptsStayForwarded(t *testing.T) {
	compressInterruptStall(t)
	pipe, remote := newPipe(t)
	conn := &deliveryPipe{pipeConn: pipe}
	console := newFakeConsole()
	copied := make(chan struct{})
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Console: console, RawMode: true, Kind: "test",
		InterruptNotice: func() { t.Error("warned about a host that was applying input") },
		CopyInput:       typedInterrupts(3, conn.applyAll, copied),
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	readFrames(t, remote, 3)
	waitForClose(t, copied, "typed interrupts to finish")
	exit, _ := frame.EncodeExit("exited", ptr(int64(0)), "")
	_ = frame.Write(remote, frame.Exit, exit)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session did not finish")
	}
}

// Interrupts typed faster than any answer could arrive are one keypress as far
// as the escape is concerned: nothing has had time to go unanswered.
func TestBurstedInterruptsDoNotEscape(t *testing.T) {
	// Not compressed: the point is that presses closer together than the stall
	// never count, so the window has to be wider than the test's own timing.
	previous := interruptStall
	interruptStall = time.Minute
	t.Cleanup(func() { interruptStall = previous })
	conn, remote := newPipe(t)
	console := newFakeConsole()
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Console: console, Kind: "test",
		InterruptNotice: func() { t.Error("warned on a burst that could not have been answered yet") },
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	for range 5 {
		console.deliver(t, os.Interrupt)
		readFrames(t, remote, 1)
	}

	exit, _ := frame.EncodeExit("exited", ptr(int64(0)), "")
	_ = frame.Write(remote, frame.Exit, exit)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session did not finish")
	}
}

// writerFunc reports each write to a test without the buffering a builder adds.
type writerFunc func([]byte)

func (f writerFunc) Write(p []byte) (int, error) {
	f(p)
	return len(p), nil
}

// typedInterrupts is a CopyInput that types count Ctrl-C keystrokes at the
// cadence the escape measures, running applied (when set) after each one as the
// host would. The stall is read here, on the test's own goroutine, so nothing
// the session runs races the cleanup that restores it; closing done lets a test
// wait for the goroutine it started rather than leaving it running past its
// cleanup.
func typedInterrupts(count int, applied func(), done chan struct{}) func(context.Context, *Session) error {
	stall := interruptStall
	return func(_ context.Context, s *Session) error {
		defer close(done)
		for i := range count {
			if i > 0 {
				time.Sleep(2 * stall)
			}
			if err := s.WriteFrame(frame.Input, []byte{interruptByte}); err != nil {
				return err
			}
			if applied != nil {
				applied()
			}
		}
		return nil
	}
}

// waitForClose blocks until done is closed, so a test never leaves a goroutine of
// its own running into cleanup.
func waitForClose(t *testing.T, done chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A stream stalled behind the caller's own input is the case the escape exists
// for: an input write holds the transport, so a forwarded interrupt's frame
// cannot reach the wire, and the interrupt still has to count when it is raised.
func TestInterruptsEscapeAWriterStuckBehindInput(t *testing.T) {
	compressInterruptStall(t)
	// Nothing reads the remote end, so the first write into the pipe blocks
	// until the session closes the connection.
	conn, _ := newPipe(t)
	console := newFakeConsole()
	inputStuck := make(chan struct{})
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Console: console, Kind: "test",
		CopyInput: func(_ context.Context, s *Session) error {
			close(inputStuck)
			return s.WriteFrame(frame.Input, []byte("y\n"))
		},
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	waitForClose(t, inputStuck, "the input write to start")
	stall := interruptStall
	for i := range interruptEscapeAt {
		time.Sleep(2 * stall)
		console.deliver(t, os.Interrupt)
		if i < interruptEscapeAt-1 {
			waitForCounted(t, s, uint64(i+1))
		}
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("Run err = %v, want ErrInterrupted", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session did not end on repeated interrupts while its input write was blocked")
	}
}

// Output arriving is no answer to an interrupt that never left this process:
// with the transport stuck behind the caller's input, the remote cannot have
// seen it, however much it is still saying.
func TestInterruptsStuckBehindInputAreUnansweredByOutput(t *testing.T) {
	compressInterruptStall(t)
	conn, remote := newPipe(t)
	console := newFakeConsole()
	inputStuck := make(chan struct{})
	output := make(chan struct{}, interruptEscapeAt)
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""),
		Stdout: writerFunc(func([]byte) { output <- struct{}{} }), Stderr: io.Discard,
		Console: console, Kind: "test",
		CopyInput: func(_ context.Context, s *Session) error {
			close(inputStuck)
			return s.WriteFrame(frame.Input, []byte("y\n"))
		},
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	waitForClose(t, inputStuck, "the input write to start")
	stall := interruptStall
	for i := range interruptEscapeAt {
		if i > 0 {
			// The remote is still talking, which on this transport would
			// otherwise be taken as an answer.
			if err := frame.Write(remote, frame.Stdout, []byte("y")); err != nil {
				t.Fatalf("write frame: %v", err)
			}
			select {
			case <-output:
			case <-time.After(3 * time.Second):
				t.Fatal("session never read the remote's output")
			}
		}
		time.Sleep(2 * stall)
		console.deliver(t, os.Interrupt)
		if i < interruptEscapeAt-1 {
			waitForCounted(t, s, uint64(i+1))
		}
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("Run err = %v, want ErrInterrupted", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("output from the remote reset interrupts it could never have received")
	}
}

// A write stuck behind input can finish after later interrupts were counted.
// What it accepted is that interrupt's position, not the latest one's, so
// recording it against the run would let the host's acknowledgement of an
// older interrupt answer a newer one it has never seen.
func TestALateInterruptWriteDoesNotAnswerALaterInterrupt(t *testing.T) {
	compressInterruptStall(t)
	pipe, _ := newPipe(t)
	conn := &deliveryPipe{pipeConn: pipe}
	s := New(Options{Conn: conn, Kind: "test"})

	first, err := s.noteInterrupt()
	if err != nil || first == 0 {
		t.Fatalf("first interrupt = %d, %v; want it counted", first, err)
	}
	time.Sleep(2 * interruptStall)
	second, err := s.noteInterrupt()
	if err != nil || second == 0 || second == first {
		t.Fatalf("second interrupt = %d, %v; want it counted apart from %d", second, err, first)
	}

	// The first interrupt's write lands now, and the host applies it.
	conn.mu.Lock()
	conn.accepted = 1
	conn.acknowledged = 1
	conn.mu.Unlock()
	s.recordInterruptWritten(first, 0)

	s.interrupts.mu.Lock()
	answered := s.interruptAnswered(&s.interrupts)
	s.interrupts.mu.Unlock()
	if answered {
		t.Fatal("the second interrupt reads as answered by the first one's acknowledgement")
	}
}

// waitForCounted blocks until the session has counted n interrupts, so a test
// spaces the next one from when the session took this one in, not from when
// the test handed it over: the stall is measured from the count.
func waitForCounted(t *testing.T, s *Session, n uint64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.interrupts.mu.Lock()
		last := s.interrupts.last
		s.interrupts.mu.Unlock()
		if last >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session counted %d interrupts, want %d", last, n)
		}
		time.Sleep(time.Millisecond)
	}
}
