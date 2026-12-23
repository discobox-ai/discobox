// Package client attaches a caller's stdio to a remote process over an
// execstream connection.
//
// Everything this package does to the machine it runs on — raw mode, terminal
// size, signal delivery, stopping and resuming, and putting the display back
// the way it was lent — goes through Console. That is
// what makes the parts worth testing testable: the order a suspend does things
// in, or which signals become frames, are properties of this package, while
// actually stopping a process is the platform's. The real implementation is
// OSConsole; tests supply their own.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/inputwindow"
)

// Console is every interaction with the terminal and signals this session
// makes. A nil Console means the caller has no terminal to lend: no raw mode,
// no resize tracking, no signal forwarding.
type Console interface {
	// MakeRaw puts the terminal into raw mode and returns a func restoring the
	// mode it was in, and whether there was a terminal to put into raw mode at
	// all. When there is none it returns a no-op restore, raw false, and no
	// error, so callers need not special-case it. raw is what tells a session
	// whether an 0x03 byte arriving on stdin is a keystroke or ordinary data.
	MakeRaw() (restore func(), raw bool, err error)
	// Size reports the terminal size, or ok=false when there is no terminal.
	Size() (cols, rows int, ok bool)
	// ResetTerminal writes undo, the sequence that turns off the display modes
	// the remote program turned on and had no chance to turn off — the
	// alternate screen, mouse reporting, bracketed paste, and the rest. It runs
	// when the session hands the terminal back, and does nothing when undo is
	// empty or there is no terminal to hand back.
	ResetTerminal(undo string)
	// Suspend stops this process and returns once it is resumed.
	Suspend()
	// NotifySignals starts delivering the signals worth forwarding to ch.
	NotifySignals(ch chan<- os.Signal)
	// StopSignals stops delivery to ch.
	StopSignals(ch chan<- os.Signal)
	// IsSuspendSignal reports whether sig means "stop this job".
	IsSuspendSignal(sig os.Signal) bool
	// IsHangupSignal reports whether sig means this side's terminal went away.
	IsHangupSignal(sig os.Signal) bool
	// SignalName is the wire name for sig, or ok=false to drop it.
	SignalName(sig os.Signal) (string, bool)
}

// Options configures a Session.
type Options struct {
	Conn   execstream.Conn
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Console is the terminal and signal environment. Nil disables raw mode,
	// resize tracking, and signal forwarding.
	Console Console
	// Kind names the remote thing in error messages ("sandbox exec").
	Kind string
	// Action names what failed in error messages ("attach exec").
	Action string
	// InputWindow is Conn's flow control for stdin, when the remote agreed it
	// (inputwindow.Subprotocol), and nil otherwise. Conn feeds it the
	// remote's acknowledgements and closes it.
	InputWindow *inputwindow.Window
	// RawMode asks for the terminal to be put in raw mode for the session, so
	// keystrokes reach the remote process instead of the local line discipline.
	// It is about this side's input alone: a stream can come from a terminal on
	// the far end without the caller's own keys being taken.
	RawMode bool
	// Terminal reports that the remote is drawing on a terminal: it runs under
	// a PTY, and what it writes is display state on the caller's screen rather
	// than bytes in a stream. The size is tracked and sent while the session
	// runs, and the display is put back when it ends.
	Terminal bool
	// SignalReady sends a Ready frame once the output reader is running, telling
	// the remote it is safe to stream replay history. Set for replay attaches.
	SignalReady bool
	// RequireExit requires an explicit exit code before reporting successful
	// completion. Interactive attaches may detach; one-off commands must finish.
	// A stream that ends without one, by closing or with an Error frame no
	// ErrorFrame handles, ends Run with an error wrapping ErrNoExit.
	RequireExit bool
	// CopyInput moves stdin to the remote. It owns the policy — detach
	// sequences, whether EOF closes the remote's stdin — which differs per
	// caller and is not the protocol's business.
	CopyInput func(context.Context, *Session) error
	// ErrorFrame handles an error frame from the remote. Nil ends the session.
	ErrorFrame func(payload []byte) error
	// OtherErr inspects a non-output error before it ends the session,
	// reporting whether it was handled.
	OtherErr func(error) (bool, error)
	// DetachOnHangup makes a hangup end the session as a detach, sending the
	// remote nothing, instead of forwarding it. It is for sessions that outlive
	// their attach, such as a terminal the caller comes back to: losing the
	// terminal the attach runs in is the attach going away, not a signal for
	// the program it was showing. A one-off command leaves it unset, so its
	// hangup is forwarded like any other signal, as ssh does; whether it then
	// reaches the command is the remote's business.
	DetachOnHangup bool
	// InterruptNotice is called on the interrupt that arms the local escape:
	// the remote has not answered the ones before it, and one more ends the
	// session with ErrInterrupted. It runs on the goroutine that counted the
	// interrupt: the input copier for a keystroke, and for a forwarded signal
	// the one taking signals in, never the one writing them. So it can run
	// while a Ctrl-Z on that other goroutine has handed the terminal back in
	// its pre-attach mode, for as long as the hand-back and the stop take. A
	// caller writing a line ends it the way the session's mode requires; one
	// ended with "\r\n" reads right in either mode. Nil leaves the escape
	// silent, not disabled.
	InterruptNotice func()
}

// Session is one attached stream.
type Session struct {
	opts Options
	// rawRestore returns the terminal to the mode it was in before the attach.
	// It is retained so a suspend can hand the terminal back and take it again
	// without disturbing the final restore.
	rawRestore func()
	// raw reports whether the caller's terminal really is in raw mode, which is
	// what makes an 0x03 byte on the way to the remote a Ctrl-C keystroke.
	raw     bool
	writeMu sync.Mutex
	// framesIn counts the frames that have arrived from the remote, and is the
	// only sign of life a transport without delivery acknowledgement offers.
	// A count rather than a timestamp: the comparison is "did anything arrive
	// after this interrupt was sent", and a wall clock coarse enough to stamp
	// both the same nanosecond — Windows regularly is — answers that wrongly.
	framesIn   atomic.Uint64
	interrupts interruptRun
	// hungUp is whether a hangup (SIGHUP or SIGTERM) was forwarded to the
	// remote, the caller's terminal or its process going away, with no input
	// sent after it: input after a hangup is the person still there.
	hungUp atomic.Bool
	// display is what the remote has turned on in the caller's terminal, and
	// so what handing it back turns off. Nil unless Options.Terminal.
	display *displayState
}

func New(opts Options) *Session {
	s := &Session{opts: opts}
	if opts.Terminal {
		s.display = newDisplayState()
	}
	return s
}

// Stdin is the caller's input, for CopyInput implementations.
func (s *Session) Stdin() io.Reader { return s.opts.Stdin }

// WriteFrame sends one frame to the remote.
//
// Interrupts are accounted for before the write rather than after it, so a
// stream stalled badly enough to block the write is still escapable: the
// goroutine that carries the interrupt returns ErrInterrupted instead of
// queueing behind the one already stuck.
//
// With Options.InputWindow, Input waits for room in the window before it takes
// writeMu, so no other frame, a Signal above all, queues behind input the
// remote's program is not reading. A payload larger than the room is sent in
// pieces.
func (s *Session) WriteFrame(typ byte, payload []byte) error {
	var interrupt uint64
	if s.isInterrupt(typ, payload) {
		var err error
		if interrupt, err = s.noteInterrupt(); err != nil {
			return err
		}
	}
	if typ == frame.Input && len(payload) > 0 {
		// Someone typed after the hangup: the terminal did not go away, and
		// whatever ends the program next is not that hangup.
		s.hungUp.Store(false)
	}
	if window := s.opts.InputWindow; typ == frame.Input && window != nil {
		for len(payload) > 0 {
			n, err := window.Take(len(payload))
			if err != nil {
				return err
			}
			if n == len(payload) {
				break
			}
			if err := s.writeFrame(typ, payload[:n], 0); err != nil {
				return err
			}
			payload = payload[n:]
		}
	}
	return s.writeFrame(typ, payload, interrupt)
}

// writeFrame sends one frame that has already been accounted for. interrupt is
// the counted interrupt the frame carries, as noteInterrupt numbered it, or
// zero.
func (s *Session) writeFrame(typ byte, payload []byte, interrupt uint64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// What the remote had said before this frame was offered to it, so that
	// nothing it said while the frame waited its turn reads as an answer.
	framesIn := s.framesIn.Load()
	err := s.opts.Conn.WriteFrame(typ, payload)
	if interrupt != 0 && err == nil {
		// Under writeMu, and so before any other frame this session sends, the
		// transport's accepted position is this interrupt's own.
		s.recordInterruptWritten(interrupt, framesIn)
	}
	return err
}

// CloseInput tells the remote no more input is coming, without detaching.
func (s *Session) CloseInput() error { return s.WriteFrame(frame.CloseInput, nil) }

// WriteInitialResize sends the current terminal size, if there is one.
func (s *Session) WriteInitialResize() error {
	cols, rows, ok := s.size()
	if !ok {
		return nil
	}
	return s.writeResize(cols, rows)
}

// Run serves the session until the remote exits, the caller detaches, or ctx is
// canceled. A remote process that exited non-zero is reported as an ExitError.
// A hangup under Options.DetachOnHangup detaches, and returns ErrHungUp.
// When it returns, nothing it started still uses the Console; only
// Options.CopyInput may still be reading Stdin.
func (s *Session) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	outputErr := make(chan error, 1)
	outputDone := make(chan struct{})
	// One for each goroutine that reports here: the input copier, the resize
	// watcher, the signal proxy and the signal forwarder.
	otherErr := make(chan error, 4)
	hungUp := make(chan struct{}, 1)

	// The terminal goes back the way it was lent: the display state the remote
	// left on it, and the mode this side took. Deferred in that order and run in
	// the other, because a mode is handed back once the screen is done with.
	if s.opts.Console != nil {
		if s.opts.RawMode {
			restore, raw, err := s.opts.Console.MakeRaw()
			if err != nil {
				return err
			}
			s.raw = raw
			s.rawRestore = restore
			defer restore()
		}
		if s.opts.Terminal {
			// The reset waits for the output reader first so it is the last
			// thing written: a session that ends while a frame is being drawn
			// would otherwise reset the terminal and then hand it the tail of
			// what the remote was in the middle of saying.
			defer func() {
				waitForOutput(outputDone)
				s.opts.Console.ResetTerminal(s.display.undo())
			}()
		}
	}

	go func() {
		defer close(outputDone)
		outputErr <- s.copyOutput()
	}()
	if s.opts.SignalReady {
		// The output reader is running; tell the remote the tunnel is
		// established so it can stream replay history without losing bytes to
		// the handshake.
		if err := s.WriteFrame(frame.Ready, nil); err != nil {
			return err
		}
	}
	go func() {
		if s.opts.CopyInput != nil {
			if err := s.opts.CopyInput(ctx, s); err != nil {
				otherErr <- err
			}
		}
	}()
	// The resize watcher and the signal proxy and forwarder use the console, so
	// Run does not hand it back until all of them have stopped: a caller closes
	// its stdin once the session ends, and a watcher still asking that file for
	// its size would read a closed descriptor. Deferred after the terminal's
	// reset and restore, so it runs before them. Every path out of the loop
	// below closes the connection, which ends a write any of them is blocked
	// in (execstream.Conn's contract). CopyInput is not waited for: it can be
	// blocked in a read of stdin that only the caller can end.
	var consoleUsers sync.WaitGroup
	defer func() {
		cancel()
		consoleUsers.Wait()
	}()
	if s.opts.Terminal {
		consoleUsers.Go(func() {
			if err := s.watchResize(ctx); err != nil {
				otherErr <- err
			}
		})
	}
	if s.opts.Console != nil {
		signals := newSignalQueue()
		consoleUsers.Go(func() {
			if err := s.proxySignals(ctx, signals, hungUp); err != nil {
				otherErr <- err
			}
		})
		consoleUsers.Go(func() {
			if err := s.forwardSignals(ctx, signals); err != nil {
				otherErr <- err
			}
		})
	}

	for {
		select {
		case err := <-outputErr:
			cancel()
			_ = s.opts.Conn.Close()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case err := <-otherErr:
			if s.opts.OtherErr != nil {
				handled, out := s.opts.OtherErr(err)
				if handled {
					continue
				}
				cancel()
				_ = s.opts.Conn.Close()
				return out
			}
			if IsDone(err) && s.opts.RequireExit {
				// The input or a watcher found the stream closed. Only the
				// output reader knows whether the exit frame came first, so it
				// decides; it ends once the stream does.
				continue
			}
			cancel()
			_ = s.opts.Conn.Close()
			if IsDone(err) {
				return nil
			}
			return err
		case <-hungUp:
			cancel()
			_ = s.opts.Conn.Close()
			return ErrHungUp
		case <-ctx.Done():
			_ = s.opts.Conn.Close()
			return ctx.Err()
		}
	}
}

// outputDrain bounds the wait for the output reader before the terminal is
// handed back. Every path out of Run's loop closes the connection, which is
// what ends that read; the bound is for the one that returns before the loop
// is entered, when the Ready frame could not be written.
const outputDrain = 250 * time.Millisecond

func waitForOutput(done <-chan struct{}) {
	timer := time.NewTimer(outputDrain)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (s *Session) copyOutput() error {
	for {
		next, err := s.opts.Conn.ReadFrame()
		if err != nil {
			if s.opts.RequireExit && errors.Is(err, io.EOF) {
				return fmt.Errorf("%s: %w", s.opts.Kind, ErrNoExit)
			}
			return err
		}
		s.framesIn.Add(1)
		switch next.Type {
		case frame.Stdout:
			s.observeDisplay(next.Payload)
			if _, err := s.opts.Stdout.Write(next.Payload); err != nil {
				return err
			}
		case frame.Stderr:
			s.observeDisplay(next.Payload)
			if _, err := s.opts.Stderr.Write(next.Payload); err != nil {
				return err
			}
		case frame.Error:
			if s.opts.ErrorFrame != nil {
				return s.opts.ErrorFrame(next.Payload)
			}
			if s.opts.RequireExit {
				return fmt.Errorf("%s: %w: %q", s.opts.Kind, ErrNoExit, next.Payload)
			}
			return nil
		case frame.Exit:
			if s.opts.RequireExit {
				exit, err := frame.DecodeExit(next.Payload)
				if err != nil {
					return err
				}
				if exit.ExitCode == nil && !strings.EqualFold(exit.Status, "failed") {
					return fmt.Errorf("%s: %w", s.opts.Kind, ErrNoExit)
				}
			}
			return ExitErrorFromPayload(s.opts.Kind, next.Payload)
		default:
			return fmt.Errorf("%s: unexpected frame type %d", s.opts.Action, next.Type)
		}
	}
}

// observeDisplay reads output on its way to the caller's terminal for the modes
// it turns on. It is read before the write, so a write that fails part-way
// still counts as having reached the screen.
func (s *Session) observeDisplay(p []byte) {
	if s.display != nil {
		s.display.observe(p)
	}
}

func (s *Session) size() (cols, rows int, ok bool) {
	if s.opts.Console == nil {
		return 0, 0, false
	}
	return s.opts.Console.Size()
}

func (s *Session) watchResize(ctx context.Context) error {
	cols, rows, ok := s.size()
	if ok {
		if err := s.writeResize(cols, rows); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			nextCols, nextRows, ok := s.size()
			if !ok || (nextCols == cols && nextRows == rows) {
				continue
			}
			cols, rows = nextCols, nextRows
			if err := s.writeResize(cols, rows); err != nil {
				return err
			}
		}
	}
}

// Signals are taken in and sent out by two goroutines, so that taking one in
// never waits on the transport. The interrupt escape is for a stream stalled
// badly enough to block writes, often behind the caller's own input; a proxy
// that forwarded each signal before taking the next would sit behind that
// write with the interrupts that should end it still undelivered to it.

// signalAction is one signal on its way to the remote, in the order it was
// raised.
type signalAction struct {
	// suspend is Ctrl-Z, which the forwarder gives its local meaning.
	suspend bool
	// name is the wire name of a signal forwarded as it is.
	name string
	// interrupt is the counted interrupt this signal is, or zero.
	interrupt uint64
}

// signalQueue holds the signals raised and not yet forwarded. It is unbounded
// so that raising one never blocks; signals arrive at the rate someone presses
// keys, and a stalled stream ends on the third unanswered interrupt.
type signalQueue struct {
	mu      sync.Mutex
	pending []signalAction
	// ready holds a token while pending may be non-empty.
	ready chan struct{}
}

func newSignalQueue() *signalQueue {
	return &signalQueue{ready: make(chan struct{}, 1)}
}

func (q *signalQueue) push(action signalAction) {
	q.mu.Lock()
	q.pending = append(q.pending, action)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// take returns everything queued, oldest first.
func (q *signalQueue) take() []signalAction {
	q.mu.Lock()
	defer q.mu.Unlock()
	pending := q.pending
	q.pending = nil
	return pending
}

// proxySignals takes in the signals worth forwarding until ctx ends. An
// interrupt is counted toward the escape here, as it is raised, and not when
// its frame reaches the transport. A hangup under Options.DetachOnHangup is
// reported on hungUp instead, and the subscription is kept until Run ends, so a
// second hangup in the meantime is absorbed here rather than killing this
// process with the default action.
func (s *Session) proxySignals(ctx context.Context, queue *signalQueue, hungUp chan<- struct{}) error {
	signals := make(chan os.Signal, 8)
	s.opts.Console.NotifySignals(signals)
	defer s.opts.Console.StopSignals(signals)
	for {
		select {
		case <-ctx.Done():
			return nil
		case sig := <-signals:
			if s.opts.Console.IsSuspendSignal(sig) {
				queue.push(signalAction{suspend: true})
				continue
			}
			if s.opts.DetachOnHangup && s.opts.Console.IsHangupSignal(sig) {
				select {
				case hungUp <- struct{}{}:
				default:
				}
				continue
			}
			name, ok := s.opts.Console.SignalName(sig)
			if !ok {
				continue
			}
			if name == "HUP" || name == "TERM" {
				s.hungUp.Store(true)
			}
			action := signalAction{name: name}
			if s.isInterrupt(frame.Signal, []byte(name)) {
				interrupt, err := s.noteInterrupt()
				if err != nil {
					return err
				}
				action.interrupt = interrupt
			}
			queue.push(action)
		}
	}
}

// forwardSignals sends what proxySignals took in, in order. A write it is
// blocked in ends when Run closes the connection.
func (s *Session) forwardSignals(ctx context.Context, queue *signalQueue) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-queue.ready:
		}
		for _, action := range queue.take() {
			// A session that has ended forwards nothing more, and above all
			// does not stop this process for a Ctrl-Z still queued.
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			if action.suspend {
				if err := s.suspend(); err != nil {
					return err
				}
				continue
			}
			if err := s.writeFrame(frame.Signal, []byte(action.name), action.interrupt); err != nil {
				return err
			}
		}
	}
}

// HungUp reports whether the last thing the session forwarded to the remote
// was a hangup: a SIGHUP or SIGTERM this process got, which means its
// terminal, or the process itself, is going away rather than the person ending
// the program. A remote program that exits then was ended by it. Input sent
// after the hangup clears it: the hangup ended only the program in front (the
// attach stays on the terminal's shell), and the person is still typing, so a
// later exit is theirs. A SIGHUP under Options.DetachOnHangup is not
// forwarded, so it is not this: Run ends with ErrHungUp instead.
func (s *Session) HungUp() bool { return s.hungUp.Load() }

// Interrupt escape. A stalled stream swallows Ctrl-C: in raw mode it is a byte
// for the remote line discipline, and cooked-mode SIGINT is forwarded as a
// frame rather than acted on here, so a caller whose remote has stopped
// answering has nothing left that ends the attach. Repeating the interrupt is
// what everyone tries, so that is what the escape reads.
const (
	// interruptByte is Ctrl-C as a raw terminal delivers it, VINTR's default
	// everywhere. A remote that has remapped its own VINTR is not this side's
	// business: what matters is the key the caller pressed.
	interruptByte = 0x03
	// interruptSignalName is the wire name a proxied SIGINT travels under.
	interruptSignalName = "INT"
	// interruptEscapeAt is how many unanswered interrupts end the session
	// locally. The one before it arms the escape and notifies, so the caller
	// learns the escape exists at the moment it becomes useful.
	interruptEscapeAt = 3
)

// interruptStall is how long the interrupt before it must have gone unanswered
// for another to count. A burst typed faster than any answer could arrive is
// one impatient caller, not a stalled stream — a round trip to a sandbox is
// tens or hundreds of milliseconds, and double-tapping Ctrl-C is ordinary.
// A var only so tests need not spend seconds proving it.
var interruptStall = time.Second

// ErrInterrupted reports that the caller escaped a session whose remote stopped
// answering: interrupts that demonstrably never reached the remote process end
// the attach locally instead of vanishing into the stream.
var ErrInterrupted = errors.New("interrupted: the remote stopped responding")

// ErrHungUp reports that a session under Options.DetachOnHangup detached on a
// hangup: the caller's terminal went away, sending the remote nothing, and the
// program it was showing is still running.
var ErrHungUp = errors.New("detached: the terminal hung up")

// ErrNoExit is a RequireExit stream that ended without the remote's exit
// status: the stream was cut, and the remote may still be running.
var ErrNoExit = errors.New("the stream ended without an exit status")

// interruptRun is the current run of interrupts the remote has not answered.
type interruptRun struct {
	mu    sync.Mutex
	count int
	// last numbers the last counted interrupt, so the write that carries it,
	// which can finish after later interrupts were counted, records its
	// position against that interrupt and no other. Never zero once one is
	// counted.
	last uint64
	// sentAt is when the last counted interrupt was raised.
	sentAt time.Time
	// written reports that the transport has accepted that interrupt. One it
	// has not is unanswered whatever else arrives: it never left this process.
	written bool
	// position is that interrupt's action position, or zero when the transport
	// does not carry acknowledgements or has not accepted it yet.
	position uint64
	// framesIn is how many frames had arrived when that interrupt was offered
	// to the transport, so a later one can tell whether the remote has said
	// anything since. Meaningful only once written.
	framesIn uint64
}

// isInterrupt reports whether this frame carries the caller pressing Ctrl-C.
//
// A raw-mode keystroke counts only where the transport acknowledges delivery.
// Ctrl-C typed into a raw terminal is opaque data addressed to the remote line
// discipline, and a full-screen program is entitled to swallow it in silence;
// without proof that it was never applied, counting it would end healthy
// sessions. A proxied signal is different: it was addressed to this process,
// and this process chose to forward it instead.
func (s *Session) isInterrupt(typ byte, payload []byte) bool {
	switch typ {
	case frame.Signal:
		return string(payload) == interruptSignalName
	case frame.Input:
		_, acknowledges := s.opts.Conn.(execstream.Delivery)
		return s.raw && acknowledges && bytes.IndexByte(payload, interruptByte) >= 0
	default:
		return false
	}
}

// noteInterrupt accounts for one interrupt on its way to the remote. It returns
// the interrupt's number when it advanced the run — and so when its delivery
// position is worth recording — or zero when it did not, and returns
// ErrInterrupted once the escape fires.
func (s *Session) noteInterrupt() (uint64, error) {
	now := time.Now()
	run := &s.interrupts
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.count > 0 {
		switch {
		case s.interruptAnswered(run):
			// The remote is alive and applying input, so nothing before this
			// interrupt is evidence of anything: start the run over.
			run.count = 0
		case now.Sub(run.sentAt) < interruptStall:
			// Too soon to call the one before it unanswered. It still reaches
			// the remote; it just does not count toward the escape.
			return 0, nil
		}
	}
	run.count++
	run.last++
	run.sentAt = now
	run.written = false
	run.position = 0
	if run.count >= interruptEscapeAt {
		return 0, ErrInterrupted
	}
	if run.count == interruptEscapeAt-1 && s.opts.InterruptNotice != nil {
		s.opts.InterruptNotice()
	}
	return run.last, nil
}

// interruptAnswered reports whether the remote answered the last counted
// interrupt. It runs under run.mu.
//
// Acknowledgement is the only positive proof and is preferred wherever the
// transport carries it: the host acknowledges an action after applying it, so
// an unacknowledged interrupt is one the process demonstrably never saw.
// Without acknowledgements the only evidence is a frame arriving after the
// interrupt was sent, which cannot tell a remote that ignored the interrupt
// from one that never received it — enough for a forwarded signal, whose local
// meaning was to end this process anyway, and not enough for a keystroke,
// which isInterrupt therefore never counts on such a transport.
func (s *Session) interruptAnswered(run *interruptRun) bool {
	if !run.written {
		return false
	}
	if delivery, ok := s.opts.Conn.(execstream.Delivery); ok && run.position > 0 {
		_, acknowledged := delivery.Positions()
		return acknowledged >= run.position
	}
	return s.framesIn.Load() > run.framesIn
}

// recordInterruptWritten notes that the transport accepted the interrupt
// numbered interrupt, and retains the position it was accepted at, which is
// what a later interrupt compares the host's acknowledgements against, and
// framesIn, the frames that had arrived when it was offered, which is what a
// transport without acknowledgements is judged by. An interrupt counted since
// then has its own write to record, so this one's is dropped.
func (s *Session) recordInterruptWritten(interrupt, framesIn uint64) {
	var accepted uint64
	if delivery, ok := s.opts.Conn.(execstream.Delivery); ok {
		accepted, _ = delivery.Positions()
	}
	run := &s.interrupts
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.last != interrupt {
		return
	}
	run.written = true
	run.position = accepted
	run.framesIn = framesIn
}

// suspend gives Ctrl-Z its local meaning across the connection: the remote job
// stops, this process stops, and fg resumes both. Forwarding alone would leave
// the caller attached to a stopped job with no way to resume it; stopping alone
// would leave the remote running unattended.
//
// The terminal is handed back in its pre-attach mode before stopping, since the
// shell that regains it expects cooked mode, and taken again on resume. The
// remote may also have missed resizes while this process was stopped, so the
// current size is re-sent.
func (s *Session) suspend() error {
	if err := s.WriteFrame(frame.Signal, []byte("TSTP")); err != nil {
		return err
	}
	if s.rawRestore != nil {
		s.rawRestore()
	}
	s.opts.Console.Suspend()
	if s.rawRestore != nil {
		// Discard the new restore: s.rawRestore must stay the pre-attach mode so
		// Run's deferred restore leaves the terminal as the caller handed it over.
		if _, _, err := s.opts.Console.MakeRaw(); err != nil {
			return err
		}
	}
	if err := s.WriteFrame(frame.Signal, []byte("CONT")); err != nil {
		return err
	}
	if s.opts.Terminal {
		return s.WriteInitialResize()
	}
	return nil
}

func (s *Session) writeResize(cols, rows int) error {
	if cols <= 0 || rows <= 0 || cols > math.MaxUint16 || rows > math.MaxUint16 {
		return nil
	}
	payload, err := json.Marshal(frame.ResizePayload{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return err
	}
	return s.WriteFrame(frame.Resize, payload)
}

// ExitError reports that the remote process exited with a non-zero status.
type ExitError struct {
	Code int
}

func (e ExitError) Error() string { return fmt.Sprintf("process exited with code %d", e.Code) }

// ExitCode is the status the caller should exit with, clamped to what a process
// exit status can carry.
func (e ExitError) ExitCode() int {
	code := e.Code
	if code < 0 {
		code = 1
	}
	if code > 255 {
		code = 255
	}
	return code
}

// ExitErrorFromPayload decodes an exit frame. It returns nil for a clean exit,
// an ExitError for a non-zero status, and a plain error when the remote failed
// without producing a status.
func ExitErrorFromPayload(kind string, payload []byte) error {
	exit, err := frame.DecodeExit(payload)
	if err != nil {
		return fmt.Errorf("decode %s exit frame: %w", kind, err)
	}
	if exit.ExitCode != nil && *exit.ExitCode != 0 {
		return ExitError{Code: int(*exit.ExitCode)}
	}
	if strings.EqualFold(exit.Status, "failed") {
		if strings.TrimSpace(exit.Error) == "" {
			return fmt.Errorf("%s failed", kind)
		}
		return fmt.Errorf("%s failed: %s", kind, exit.Error)
	}
	return nil
}

// IsDone reports whether err is the ordinary end of an attach rather than a
// failure worth showing the caller.
func IsDone(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "closed network connection") ||
		strings.Contains(message, "broken pipe") ||
		strings.Contains(message, "connection reset by peer")
}
