package execs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/host"
	"github.com/discobox-ai/discobox/pkg/execstream/resume"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec/ghostsnp"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// An attach to a run in a rex block (ADR 26-12-08-817 §7). A shim is one host
// stream for all of a run's clients; here each client has its own, fed by its
// own data connection to the block, because rex sends a terminal's state only
// as the start of a data connection: a repaint is a new connection, and it
// repaints only the client that asked. The clients of one run share a rexRun,
// so a client reconnects to the run, not to a connection.

const (
	// rexAttachHistory is how many lines of scrollback a repaint carries, as
	// a shim's emulator keeps (shimruntime.DefaultScrollbackLines).
	rexAttachHistory = shimruntime.DefaultScrollbackLines
	// rexAttachPending bounds what is queued for a client that is not reading:
	// a repaint of wide, styled scrollback and the output behind it. A client
	// over it is detached, reconnects and is repainted.
	rexAttachPending = 32 << 20
	// rexFrameChunk is the most of a repaint sent in one frame.
	rexFrameChunk = 4 << 20
	// rexInputChunk is the most input written to rex in one call.
	rexInputChunk = 64 << 10
	// rexStartPoll paces looking for a starting run's block, and
	// rexStartWait bounds how long input and a signal wait for one.
	rexStartPoll = 50 * time.Millisecond
	rexStartWait = time.Minute
	// rexAttachCall bounds each call to rex or the launcher for a client.
	rexAttachCall = 10 * time.Second
	// rexReopenDelay paces opening a data connection again after one ended
	// under a running program.
	rexReopenDelay = time.Second
	// rexDrain bounds how long an ended run's last output is waited for, and
	// rexQuiet is the pause taken for its end.
	rexDrain = 2 * time.Second
	rexQuiet = 100 * time.Millisecond
)

// rexRun is what the attaches to one run on rex share, and outlives each of
// them: what a client that reconnects must find as it left it. What a client
// was told arrived outlives the agent too, kept beside the run's record
// (rexRunState), as a shim outlives it.
type rexRun struct {
	// load guards the first attach's taking up of what is kept.
	load sync.Once
	// resume holds each logical session's applied input position.
	resume *resume.Server
	// held is partial as it is kept, under a lock of its own: a write can
	// hold mu for as long as rex takes.
	heldMu sync.Mutex
	held   []byte

	// mu orders the run's input.
	mu sync.Mutex
	// partial holds the start of a character split between two input frames,
	// which its client has been told arrived, so it is kept until the rest
	// comes, on this connection or the client's next.
	partial []byte
	// failed is the input that failed part of the way, and typed how much of
	// it had been typed, so that the frame sent again does not type that twice.
	failed []byte
	typed  int
}

// rexRunState is a rexRun as it is kept, in the runtime directory.
type rexRunState struct {
	// Unit is the run's: an exec's next run starts with none of this.
	Unit    string       `json:"unit"`
	Resume  resume.State `json:"resume"`
	Partial []byte       `json:"partial,omitempty"`
}

func (m *Manager) rexRunPath(id string) string {
	// Not .json, which the exec records are read and watched by.
	return filepath.Join(m.runtimeDir, safeName(id)+".attach")
}

// loadRexRun takes up a run of an exec, continuing what an agent before this
// one kept of it. It saves at once, under the record's lock, so the caller
// holds neither that nor recordsMu.
func (m *Manager) loadRexRun(run *rexRun, id, unit string) {
	path := m.rexRunPath(id)
	var kept rexRunState
	if data, err := readRuntimeFile(path); err == nil {
		if err := json.Unmarshal(data, &kept); err != nil || kept.Unit != unit {
			kept = rexRunState{}
		}
	}
	run.partial, run.held = kept.Partial, kept.Partial
	run.resume = resume.NewKeptServer(kept.Resume, func(state resume.State) {
		// A deleted exec keeps nothing, and a run it has replaced does not
		// write over the file of the one now running. The record's lock keeps
		// a delete from landing between this check and the write.
		record := m.lockRecord(id)
		defer record.Unlock()
		if exec, ok := m.readRuntime(id); !ok || unitBaseName(exec.Unit) != unit {
			return
		}
		run.heldMu.Lock()
		partial := run.held
		run.heldMu.Unlock()
		data, err := json.Marshal(rexRunState{Unit: unit, Resume: state, Partial: partial})
		if err == nil {
			err = writeRuntimeData(path, data)
		}
		if err != nil {
			// A file left behind the clients would have the next agent reject
			// them for good; with none, it starts a new host and they go on.
			_ = os.Remove(path)
			slog.Warn("keep a rex run's attach state; an agent restart would drop unacknowledged input", "execID", id, "error", err)
		}
	})
}

// rexAttach is one client's attach to a run on rex.
type rexAttach struct {
	m *Manager
	// caller is who is attached, on whose word its signals are sent.
	caller execcaller.Caller
	id     string
	unit   string
	run    *rexRun
	// ctx ends once the attach is over.
	ctx    context.Context //nolint:containedctx // The attach's own life, which its frame callbacks run in.
	cancel context.CancelFunc
	stream *host.Stream
	// launched delivers the data stream opened before the program started,
	// for an attach made before that; nil for any other.
	launched <-chan rexexec.DataBlock
	forget   func()
	// joined closes once the client is in the stream, repaint takes a request
	// for one, and up closes once the run's block is known, or the run is over
	// without one.
	joined  chan struct{}
	repaint chan struct{}
	up      chan struct{}

	mu sync.Mutex
	// ref is the run, once started.
	ref     rexexec.RunRef
	started bool
	// size is what the client last asked the terminal to be.
	size *frame.ResizePayload

	logger *AsyncLogger

	// leave takes the attach off the exec's count and records the access,
	// once. left, when set, is what else the client's going releases. Both
	// run when the client has gone, which is before serve returns when input
	// is still being written for it.
	leave func()
	left  func()
}

// newRexAttach prepares an attach to an exec's current run. It is made before
// the client is told it is connected: a client that then starts the exec
// misses none of the output. close ends it.
func (m *Manager) newRexAttach(ctx context.Context, caller execcaller.Caller, exec Exec) *rexAttach {
	a := &rexAttach{
		m: m, caller: caller, id: exec.ID, unit: unitBaseName(exec.Unit),
		joined: make(chan struct{}), repaint: make(chan struct{}, 1), up: make(chan struct{}),
		forget: func() {},
	}
	a.leave = sync.OnceFunc(a.uncount)
	a.ctx, a.cancel = context.WithCancel(ctx)
	if exec.Status == StatusStarting {
		a.launched, a.forget = m.rex.AwaitData(a.unit)
	}
	m.recordsMu.Lock()
	run := m.rexRuns[a.unit]
	if run == nil {
		run = &rexRun{}
		m.rexRuns[a.unit] = run
	}
	a.run = run
	m.rexAttached[a.id]++
	m.recordsMu.Unlock()
	run.load.Do(func() { m.loadRexRun(run, a.id, a.unit) })
	a.stream = host.New(host.Options{OnFrame: a.onFrame, Replay: a, Resume: run.resume, MaxPendingBytes: rexAttachPending})
	if m.logs != nil {
		logger, err := NewAsyncLogger(m.logs, a.id, func(err error) {
			slog.Error("flush an attach's input to the transcript", "execID", a.id, "error", err)
		})
		if err == nil {
			a.logger = logger
		}
	}
	return a
}

func (a *rexAttach) close() {
	a.cancel()
	a.forget()
	if a.logger != nil {
		a.logger.Close()
	}
	a.leave()
}

func (a *rexAttach) uncount() {
	a.m.recordsMu.Lock()
	if a.m.rexAttached[a.id]--; a.m.rexAttached[a.id] <= 0 {
		delete(a.m.rexAttached, a.id)
	}
	a.m.recordsMu.Unlock()
	a.touch()
}

// serve serves the client on conn until it leaves or the run's exit has been
// sent to it.
func (a *rexAttach) serve(conn execstream.Conn, replay bool) error {
	var wg sync.WaitGroup
	wg.Go(a.awaitRun)
	wg.Go(func() { a.pump(replay) })
	err := a.stream.Attach(a.ctx, conn, host.AttachOptions{
		Replay: replay,
		Ready:  func() error { close(a.joined); return nil },
		// The client has gone. Input still waiting for a start or a session
		// gives up; a write rex has been sent is waited for whatever its
		// context (rexexec.Runtime.Write), so what the client's going
		// releases cannot wait for serve to return.
		Ended: func() {
			a.cancel()
			a.leave()
			if a.left != nil {
				a.left()
			}
		},
	})
	wg.Wait()
	// A viewer the stream detached for not keeping up is the one ending worth
	// a line, as a shim's is.
	if errors.Is(err, host.ErrFellBehind) || errors.Is(err, host.ErrStalled) {
		slog.Warn("detached a slow exec viewer", "execID", a.id, "error", err)
	}
	return nil
}

// Observe and Snapshot implement host.Replayer. The terminal's state is rex's,
// sent by AfterReplay over a new data connection, so the stream holds none.
func (a *rexAttach) Observe([]byte)   {}
func (a *rexAttach) Snapshot() []byte { return nil }

// AfterReplay asks the pump for a repaint.
func (a *rexAttach) AfterReplay() {
	select {
	case a.repaint <- struct{}{}:
	default:
	}
}

// awaitRun waits for the run's block and takes the run up: its size is set to
// the client's.
func (a *rexAttach) awaitRun() {
	defer close(a.up)
	for {
		exec, ok := a.m.readRuntime(a.id)
		switch {
		case !ok || unitBaseName(exec.Unit) != a.unit:
			return
		case exec.Status != StatusStarting && exec.BlockID != "":
			a.mu.Lock()
			a.ref, a.started = rexRef(exec), true
			size := a.size
			a.mu.Unlock()
			if size != nil {
				a.resizeRun(rexRef(exec), *size)
			}
			a.touch()
			return
		case exec.Status.Ended():
			return
		}
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(rexStartPoll):
		}
	}
}

func (a *rexAttach) block() (rexexec.RunRef, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ref, a.started
}

// awaitStarted is block, once there is one to have.
func (a *rexAttach) awaitStarted() (rexexec.RunRef, bool, error) {
	select {
	case <-a.up:
	case <-a.ctx.Done():
		return rexexec.RunRef{}, false, a.ctx.Err()
	case <-time.After(rexStartWait):
		return rexexec.RunRef{}, false, errors.New("exec has not started")
	}
	ref, started := a.block()
	return ref, started, nil
}

func (a *rexAttach) touch() {
	if ref, ok := a.block(); ok {
		a.m.rex.Touch(ref)
	}
}

// rexFeed is one data connection's output on its way to the client.
type rexFeed struct {
	cancel context.CancelFunc
	done   chan struct{}
	// outputAt is when output was last passed on, in Unix nanoseconds: zero
	// until the connection has got past its snapshot, so that one still on
	// its way there is not taken for one with no more to say.
	outputAt atomic.Int64
}

func (f *rexFeed) stop() {
	if f == nil {
		return
	}
	f.cancel()
	<-f.done
}

// feed passes a data connection's output to the client: its snapshot, as VT,
// when a repaint is wanted, and all that follows.
func (a *rexAttach) feed(stream *rexexec.RunData, repaint bool) *rexFeed {
	ctx, cancel := context.WithCancel(a.ctx)
	feed := &rexFeed{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(feed.done)
		defer func() { _ = stream.Close() }()
		var filter rexexec.QueryFilter
		send := func(data []byte) {
			for data = filter.Filter(data); len(data) > 0; {
				n := min(len(data), rexFrameChunk)
				a.stream.Broadcast(frame.Stdout, data[:n])
				data = data[n:]
				feed.outputAt.Store(time.Now().UnixNano())
			}
		}
		if repaint {
			snapshot, err := stream.Snapshot(ctx, ghostsnp.Options{MaxHistory: rexAttachHistory})
			switch {
			case err == nil:
				send(snapshot.VT())
			case ctx.Err() == nil:
				// The screen is not painted; the output goes on.
				slog.Warn("read a rex block's snapshot", "execID", a.id, "error", err)
			}
		} else if err := stream.Skip(ctx); err != nil {
			return
		}
		feed.outputAt.Store(time.Now().UnixNano())
		for {
			data, err := stream.Read(ctx)
			if err != nil {
				if ctx.Err() == nil {
					slog.Debug("an attach's rex data connection ended", "execID", a.id, "error", err)
				}
				return
			}
			send(data)
		}
	}()
	return feed
}

// pump keeps the client fed: from the stream the launch opened, and from a new
// one for each repaint, until the run ends.
func (a *rexAttach) pump(replay bool) {
	select {
	case <-a.joined:
	case <-a.ctx.Done():
		return
	}
	var (
		feed     *rexFeed
		launched = a.launched
		up       = a.up
		exited   <-chan struct{}
		reopen   <-chan time.Time
		// wanted is a data connection to be opened, and repaint whether it is
		// to paint the screen. An attach that asked for no replay opens its
		// first without, and one made before the start has it from the
		// launch.
		wanted, repaint = !replay && a.launched == nil, false
		// joinRepaint is set until the stream has asked for the repaint it
		// asks for as a client joins, which a stream fed since the program
		// started has no need of.
		joinRepaint     = replay
		fromStart, over bool
		ref             rexexec.RunRef
	)
	defer func() { feed.stop() }()
	for {
		if wanted && ref.Block != "" {
			wanted = false
			feed.stop()
			feed = nil
			ctx, cancel := context.WithTimeout(a.ctx, rexAttachCall)
			stream, err := a.m.rex.OpenData(ctx, ref)
			cancel()
			switch {
			case err == nil:
				feed, fromStart = a.feed(stream, repaint), false
			case over:
				// The block is closed: there is no screen left to send.
				a.finish()
				return
			default:
				slog.Warn("open a rex block's data for an attach", "execID", a.id, "error", err)
				reopen = time.After(rexReopenDelay)
			}
		}
		if over && feed != nil {
			a.drain(feed)
			a.finish()
			return
		}
		var ended <-chan struct{}
		if feed != nil {
			ended = feed.done
		}
		select {
		case <-a.ctx.Done():
			return
		case block := <-launched:
			launched = nil
			feed.stop()
			feed, fromStart = a.feed(block.Stream, false), true
			wanted = false
		case <-up:
			up = nil
			if launched != nil {
				select {
				case block := <-launched:
					feed.stop()
					feed, fromStart = a.feed(block.Stream, false), true
					wanted = false
				default:
					// The run started without a stream for this attach.
					if feed == nil {
						wanted, repaint = true, true
					}
				}
				launched = nil
			}
			run, started := a.block()
			if !started {
				// Over before it had a block: stopped, or its start failed.
				if feed != nil {
					a.drain(feed)
				}
				a.finish()
				return
			}
			ref, exited = run, a.m.rex.Done(run)
		case <-a.repaint:
			join := joinRepaint
			joinRepaint = false
			if join && (launched != nil || fromStart) {
				continue
			}
			wanted, repaint = true, true
		case <-exited:
			exited, over = nil, true
		case <-ended:
			feed.stop()
			feed = nil
			reopen = time.After(rexReopenDelay)
		case <-reopen:
			reopen = nil
			wanted, repaint = true, true
		}
	}
}

// drain waits for an ended run's last output to have been passed on: it comes
// through rex, a moment after the program has gone. The pause that marks its
// end is counted only once the connection has output to give, which for a
// repaint of long scrollback can take longer than the pause.
func (a *rexAttach) drain(feed *rexFeed) {
	began := time.Now()
	for {
		at, waited := feed.outputAt.Load(), time.Since(began)
		switch {
		case at == 0:
			if waited >= rexAttachCall {
				return
			}
		case waited >= rexDrain, waited >= rexQuiet && time.Since(time.Unix(0, at)) >= rexQuiet:
			return
		}
		select {
		case <-feed.done:
			return
		case <-a.ctx.Done():
			return
		case <-time.After(rexQuiet / 4):
		}
	}
}

// finish ends the attach for a run that is over: with its exit, when its
// record says how it ended. A run that was lost, deleted or relaunched ends
// with no exit, as a shim that goes away does, and the client reconnects to
// what the exec is now.
func (a *rexAttach) finish() {
	var (
		exec Exec
		ok   bool
	)
	for deadline := time.Now().Add(rexDrain); ; {
		exec, ok = a.m.readRuntime(a.id)
		if !ok || unitBaseName(exec.Unit) != a.unit || exec.Status.Ended() || time.Now().After(deadline) {
			break
		}
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(rexStartPoll):
		}
	}
	var payload []byte
	if ok && unitBaseName(exec.Unit) == a.unit && exec.Status.Ended() && exec.Status != StatusLost {
		payload, _ = frame.EncodeExit(string(exec.Status), exec.ExitCode, exec.Error)
		a.stream.MarkExited(payload)
	}
	for _, attacher := range a.stream.Attachers() {
		if payload != nil {
			_ = attacher.WriteFrame(frame.Exit, payload)
		}
		attacher.Close()
	}
}

// onFrame applies what the client sends.
func (a *rexAttach) onFrame(next frame.Frame) error {
	switch next.Type {
	case frame.Input:
		return a.input(next.Payload)
	case frame.Resize:
		size, err := frame.DecodeResize(next.Payload)
		if err != nil {
			return err
		}
		a.resize(size)
		return nil
	case frame.Signal:
		return a.signal(string(next.Payload))
	case frame.CloseInput:
		// A terminal's input has no end of its own.
		return nil
	default:
		return fmt.Errorf("unknown frame type %d", next.Type)
	}
}

// input types the client's input into the terminal, and returns once rex has
// queued it, which is when a resumable client is told it arrived. Input for a
// run that is over is dropped: its exit is on the way to the client. A failed
// write is a transport error (host.ErrRetry): the input stays unacknowledged,
// and a resumable client reconnects and sends it again, as it does over any
// connection lost under it. A write rex answered and refused is no transport
// error: sent again it would be refused again, so the attach is told and ends.
func (a *rexAttach) input(payload []byte) error {
	ref, started, err := a.awaitStarted()
	if err != nil {
		return fmt.Errorf("%w: %w", host.ErrRetry, err)
	}
	if !started {
		return nil
	}
	a.run.mu.Lock()
	defer a.run.mu.Unlock()
	// The held bytes are the run's until what they begin has been written: a
	// frame whose write failed is sent again, and must find them as they were.
	data := append(append([]byte(nil), a.run.partial...), payload...)
	whole := wholeRunes(data)
	rest := data[whole:]
	data = data[:whole]
	sent := 0
	if bytes.Equal(data, a.run.failed) {
		sent = a.run.typed
	}
	for sent < len(data) {
		end := min(sent+rexInputChunk, len(data))
		for end < len(data) && end > sent+1 && !utf8.RuneStart(data[end]) {
			end--
		}
		// Bounds the wait for a session alone: Write waits out what it has
		// sent, this attach's end included.
		ctx, cancel := context.WithTimeout(a.ctx, rexAttachCall)
		err := a.m.rex.Write(ctx, ref, string(data[sent:end]))
		cancel()
		if errors.Is(err, rexexec.ErrEnded) || rexexec.IsNotFound(err) {
			return nil
		}
		if err != nil {
			slog.Warn("type into a rex terminal", "execID", a.id, "error", err)
			a.run.failed, a.run.typed = data, sent
			if rexexec.IsRefused(err) {
				return err
			}
			return fmt.Errorf("%w: %w", host.ErrRetry, err)
		}
		if a.logger != nil {
			a.logger.Record(LogStreamInput, data[sent:end])
		}
		sent = end
	}
	a.run.partial, a.run.failed, a.run.typed = rest, nil, 0
	// Kept with the position this frame is acknowledged at.
	a.run.heldMu.Lock()
	a.run.held = rest
	a.run.heldMu.Unlock()
	return nil
}

// wholeRunes is how much of data ends on a whole character: a frame may split
// one, and rex takes input as text.
func wholeRunes(data []byte) int {
	for i := len(data) - 1; i >= 0 && i > len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				return i
			}
			break
		}
	}
	return len(data)
}

// resize sizes the terminal as the client asked, or holds the size for the
// run's start.
func (a *rexAttach) resize(size frame.ResizePayload) {
	a.mu.Lock()
	a.size = &size
	ref, started := a.ref, a.started
	a.mu.Unlock()
	if !started {
		a.m.holdLaunchSize(a.id, size.Rows, size.Cols)
		return
	}
	a.resizeRun(ref, size)
}

// resizeRun sizes a run's terminal. A failure ends nothing: the client's next
// size is asked for again.
func (a *rexAttach) resizeRun(ref rexexec.RunRef, size frame.ResizePayload) {
	ctx, cancel := context.WithTimeout(a.ctx, rexAttachCall)
	defer cancel()
	if err := a.m.rex.Resize(ctx, ref, size.Rows, size.Cols); err != nil && !rexexec.IsNotFound(err) {
		slog.Warn("resize a rex terminal", "execID", a.id, "error", err)
	}
	a.m.rex.Touch(ref)
}

// signal sends the program a signal, through its launcher. One that could not
// be delivered is recorded on the run and leaves the client attached.
func (a *rexAttach) signal(name string) error {
	ref, started, err := a.awaitStarted()
	if err != nil {
		return fmt.Errorf("%w: %w", host.ErrRetry, err)
	}
	if !started {
		return nil
	}
	ctx, cancel := context.WithTimeout(a.ctx, rexAttachCall)
	defer cancel()
	delivery, err := a.m.rex.Signal(ctx, ref, name)
	a.m.rex.Touch(ref)
	if errors.Is(err, rexexec.ErrEnded) {
		return nil
	}
	if delivery.Mapped() || err != nil {
		// Its own bound: a launcher that did not answer has used up the
		// signal's.
		record, stop := context.WithTimeout(context.WithoutCancel(a.ctx), signalEventTimeout)
		defer stop()
		exec, _ := a.m.readRuntime(a.id)
		typ, message, details := signalEvent(delivery, err)
		if recordErr := a.m.recordEvent(record, exec, a.caller, typ, message, details); recordErr != nil {
			slog.Error("record exec signal", "execID", a.id, "signal", name, "error", recordErr)
		}
	}
	if err != nil {
		// Recorded above; it ends no attach.
		slog.Warn("signal a rex run", "execID", a.id, "signal", name, "error", err)
	}
	return nil
}

// pipeAttach connects a one-shot attach to a run on rex over an in-memory
// connection.
func (m *Manager) pipeAttach(ctx context.Context, caller execcaller.Caller, exec Exec) net.Conn {
	client, server := net.Pipe()
	attach := m.newRexAttach(context.WithoutCancel(ctx), caller, exec)
	go func() {
		defer attach.close()
		_ = attach.serve(shimruntime.FrameConn(server, bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))), false)
	}()
	return client
}
