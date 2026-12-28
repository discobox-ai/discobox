package execs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/daemon"
	"golang.org/x/sys/unix"

	"github.com/discobox-ai/discobox/sandbox-agent/procio"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// RunRexKeeper holds one rex run from outside its program (ADR 26-12-12-338
// §2): as root, in a unit of its own, it writes the run's transcript from a
// data connection of its own, serves the run's live state, and records the
// exit. It is started before the program is, and outlives an agent restart.
func RunRexKeeper(specPath string, openStore func(context.Context, string) (RexKeeperStore, error)) int {
	data, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "discobox: read the keeper spec: %v\n", err)
		return 1
	}
	var spec rexexec.KeeperSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "discobox: decode the keeper spec: %v\n", err)
		return 1
	}
	_ = os.Remove(specPath)
	if logFile, err := os.OpenFile(spec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		slog.SetDefault(slog.New(slog.NewTextHandler(logFile, nil)))
		defer func() {
			_ = logFile.Close()
			removeIfEmpty(spec.LogPath)
		}()
	}
	k := &rexKeeper{spec: spec, outputDone: make(chan struct{}), marked: make(chan struct{}), watchers: map[chan struct{}]struct{}{}, stopped: make(chan os.Signal, 1)}
	// A stop of this unit is the run's scope stopped first: the program's end
	// is still to be recorded.
	signal.Notify(k.stopped, syscall.SIGTERM)
	if err := k.run(openStore); err != nil {
		slog.Error("keep the exec's run", "execID", spec.ExecID, "error", err)
		return 1
	}
	return 0
}

type rexKeeper struct {
	spec    rexexec.KeeperSpec
	logger  *AsyncLogger
	stopped chan os.Signal

	mu          sync.Mutex
	outputAt    time.Time
	programDone bool
	// takeoverFailed is set when the run ended as a failed takeover.
	takeoverFailed bool
	watchers       map[chan struct{}]struct{}
	// watching counts the watches serving, and finishing is set once the
	// keeper waits on them (finishWatches): a watch accepted after that is
	// served, not waited on.
	watching  sync.WaitGroup
	finishing bool
	// tty is the program's terminal, held so that what it prints last can be
	// read back; nil once closed, which rex waits for to report the exit.
	tty *os.File
	// outputDone closes once the data connection has ended.
	outputDone chan struct{}
	// mark is what drainOutput wrote to the terminal, and marked closes once
	// the data connection has carried it.
	mark   []byte
	marked chan struct{}
}

func (k *rexKeeper) run(openStore func(context.Context, string) (RexKeeperStore, error)) error {
	ctx := context.Background()
	pidfd, err := unix.PidfdOpen(k.spec.PID, 0)
	if err != nil {
		return fmt.Errorf("hold the program: %w", err)
	}
	defer func() { _ = unix.Close(pidfd) }()
	if k.tty, err = openProgramTerminal(k.spec.PID); err != nil {
		return fmt.Errorf("open the program's terminal: %w", err)
	}
	defer k.closeTTY()
	store, err := openStore(ctx, k.spec.DatabasePath)
	if err != nil {
		return fmt.Errorf("open the transcript store: %w", err)
	}
	defer func() { _ = store.Close() }()
	if k.logger, err = NewAsyncLogger(store, k.spec.ExecID, func(err error) {
		slog.Error("flush exec log chunk", "execID", k.spec.ExecID, "error", err)
	}); err != nil {
		return err
	}
	closeLogger := sync.OnceFunc(k.logger.Close)
	defer closeLogger()

	// From before the program starts, so its transcript has no hole at the
	// start (ADR 26-12-08-817 §4).
	stream, err := rexexec.OpenRunData(ctx, k.spec.RexSocket, k.spec.RexSession, k.spec.RexBlock)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	go k.copyOutput(stream.DataStream)

	listener, err := listenRunSocket(k.spec.SocketPath)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(k.spec.SocketPath)
	}()
	go k.serveWatch(listener)
	if _, err := daemon.SdNotify(false, daemon.SdNotifyReady); err != nil {
		slog.Warn("say the keeper is ready", "execID", k.spec.ExecID, "error", err)
	}

	if err := awaitExit(pidfd); err != nil {
		return fmt.Errorf("wait for the program: %w", err)
	}
	k.mu.Lock()
	k.programDone = true
	k.mu.Unlock()
	k.drainOutput(k.tty)
	exit, rexGone := k.programExit(ctx, stream)
	// The transcript is whole before the record says the run ended, as a
	// shim's is: a caller reads the end as the output being complete.
	closeLogger()

	now := time.Now().UTC()
	record := Exec{Status: StatusExited, ExitedAt: &now}
	startFailed := false
	switch {
	case rexGone:
		// The terminal went away under the program, which is what ended it:
		// rex stopped. A run that rex ends is lost, as one a reboot ends is,
		// and a terminal revives; it never reads as the program exiting on
		// its own, which for the primary would power the box down (ADR
		// 26-12-08-817 §3).
		record = Exec{Status: StatusLost, Error: "its rex-server went away", ExitedAt: &now}
	case exit == nil:
		record = Exec{Status: StatusLost, Error: "rex did not say how it exited", ExitedAt: &now}
	case k.spec.Takeover && exit.Code == rexexec.TakeoverFailedExit:
		record = Exec{Status: StatusFailed, Error: "the restored shell was not taken back", ExitedAt: &now}
		// A failed start, never the harness exiting: it may have been
		// confirmed running before the hook found it was not acknowledged.
		startFailed = true
		k.mu.Lock()
		k.takeoverFailed = true
		k.mu.Unlock()
	default:
		// As the program's parent read it: a non-zero exit, or a signal, is
		// a failed run, as a shim records one.
		record.ExitCode = &exit.Code
		if exit.Error != "" {
			record.Status, record.Error = StatusFailed, exit.Error
		}
	}
	k.recordExit(ctx, store, record, startFailed)
	k.finishWatches()
	return nil
}

// openProgramTerminal opens the terminal on a program's standard input. The
// keeper is root and the program the run user's, which can put any file
// there, so what is opened is a handle, checked to be a pseudoterminal before
// it is opened for writing.
func openProgramTerminal(pid int) (*os.File, error) {
	handle, err := unix.Open(fmt.Sprintf("/proc/%d/fd/0", pid), unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(handle) }()
	var stat unix.Stat_t
	if err := unix.Fstat(handle, &stat); err != nil {
		return nil, err
	}
	// The majors of a UNIX98 pseudoterminal's replica.
	if major := unix.Major(stat.Rdev); stat.Mode&unix.S_IFMT != unix.S_IFCHR || major < 136 || major > 143 {
		return nil, fmt.Errorf("the standard input of pid %d is not a terminal", pid)
	}
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", handle), os.O_RDWR|syscall.O_NOCTTY, 0)
}

// awaitExit waits for the process a pidfd names to exit.
func awaitExit(pidfd int) error {
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}} //nolint:gosec // a file descriptor fits.
	for {
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

// exitReportWait bounds how long rex is given to report a program's exit
// before what still holds its terminal is ended.
const exitReportWait = time.Second

// programExit is the program's exit status as rex reports it, and whether rex
// went away instead.
//
// rex going away drops its clients before it hangs up its blocks' programs,
// and a rex that crashed answers nothing, so whether it still answers once the
// program has exited does not depend on what the program made of the hangup.
// rex reports an exit only once nothing holds the terminal, so what the
// program left running on it is ended, as the run's end ends it anyway.
func (k *rexKeeper) programExit(ctx context.Context, stream *rexexec.RunData) (exit *rexexec.ProgramExit, rexGone bool) {
	answer, cancel := context.WithTimeout(ctx, rexAnswerWait)
	defer cancel()
	if !stream.Answers(answer) {
		return nil, true
	}
	k.closeTTY()
	for _, end := range []syscall.Signal{syscall.SIGHUP, syscall.SIGKILL, 0} {
		deadline := time.Now().Add(exitReportWait)
		for {
			call, cancel := context.WithTimeout(ctx, rexAnswerWait)
			got, err := stream.Exit(call, k.spec.RexSession, k.spec.RexBlock)
			cancel()
			if err != nil {
				// Rex answers and has no such block: a client closed it, which
				// hangs the program up. That is how the run ended, as a signal
				// ends a program a shim ran, and not rex going away. The
				// program's own status is not recoverable once its block is
				// gone, so the keeper records the hangup as the end: 129 and
				// the text are the keeper's, not rex's.
				if rexexec.IsNotFound(err) && stream.Answers(answer) {
					return &rexexec.ProgramExit{Code: 128 + int64(syscall.SIGHUP), Error: "signal: hangup"}, false
				}
				slog.Warn("read the program's exit", "execID", k.spec.ExecID, "error", err)
				return nil, !stream.Answers(answer)
			}
			if got != nil {
				return got, false
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if end != 0 {
			rexexec.SignalUnit(k.spec.Unit, end)
		}
	}
	return nil, false
}

// rexAnswerWait bounds how long the keeper waits for rex to answer it once
// the program has exited. A rex slow to answer on a loaded box would read as
// gone, and a user's own exit would revive the terminal rather than end it,
// so it waits well past an answer's usual milliseconds.
const rexAnswerWait = 3 * time.Second

// launchRecordWait bounds the wait for the agent to record a run's start
// before its end is recorded: an agent that went away records nothing.
const launchRecordWait = 30 * time.Second

// outputDrain bounds the wait, after the program exits, for the output it
// wrote last to come round through rex.
const outputDrain = 2 * time.Second

// drainOutput waits for the program's last output to reach the transcript:
// it passes through rex first, so the data connection carries it some time
// after the program has gone, and rex says nothing of when. So the keeper
// writes a mark to the program's terminal after it, which the stream carries
// in the order written, and waits to read it back. A quiet stream says
// nothing: output that was slow to come round reads as no output.
func (k *rexKeeper) drainOutput(terminal io.Writer) {
	mark := rexexec.NewOutputMark()
	k.mu.Lock()
	k.mark = mark
	k.mu.Unlock()
	written := make(chan error, 1)
	// A terminal whose output is stopped (XOFF) holds the write.
	go func() {
		_, err := terminal.Write(mark)
		written <- err
	}()
	deadline := time.After(outputDrain)
	for {
		select {
		case <-k.marked:
			return
		case <-k.outputDone:
			return
		case err := <-written:
			if err != nil {
				// The terminal is gone, and the stream's end with it.
				slog.Warn("mark the end of the run's output", "execID", k.spec.ExecID, "error", err)
				written = nil
			}
		case <-deadline:
			slog.Warn("the end of the run's output did not come round in time", "execID", k.spec.ExecID)
			return
		}
	}
}

func (k *rexKeeper) closeTTY() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.tty != nil {
		_ = k.tty.Close()
		k.tty = nil
	}
}

func (k *rexKeeper) copyOutput(stream *rexexec.DataStream) {
	defer close(k.outputDone)
	marked := false
	for {
		data, err := stream.Read(context.Background())
		if err != nil {
			// Whenever it ends: the keeper closes it only once the run's end
			// is decided (programExit).
			slog.Warn("the run's rex data connection ended", "execID", k.spec.ExecID, "error", err)
			return
		}
		if len(data) > 0 {
			k.logger.Record(LogStreamStdout, data)
			k.mu.Lock()
			k.outputAt = time.Now().UTC()
			k.mu.Unlock()
			k.notify()
		}
		// After the record: what came before the mark is in the transcript.
		k.mu.Lock()
		mark := k.mark
		k.mu.Unlock()
		if !marked && stream.Marked(mark) {
			marked = true
			close(k.marked)
		}
	}
}

// recordExit writes the run's end into the exec's runtime record and the
// database, unless the record has moved on to another run. It waits first for
// the agent to record the run's start: written after, the start would
// overwrite a program's exit at once.
func (k *rexKeeper) recordExit(ctx context.Context, store RexKeeperStore, end Exec, startFailed bool) {
	deadline := time.Now().Add(launchRecordWait)
	for {
		current, err := readRuntime(k.spec.RuntimePath)
		if err != nil || current.Status != StatusStarting || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Held across the read and the write: an agent's observation of the run
	// still going must not land after this and write it back.
	defer lockRuntime(k.spec.RuntimePath)()
	current, err := readRuntime(k.spec.RuntimePath)
	if err != nil {
		slog.Error("read the exec's runtime record", "execID", k.spec.ExecID, "error", err)
		return
	}
	// A run already recorded failed is one the agent ended: a program that
	// could not run, or a takeover it gave up.
	if !k.ownsRecord(current) || current.Status == StatusFailed {
		return
	}
	current.Status = end.Status
	current.ExitCode = end.ExitCode
	current.Error = end.Error
	current.ExitedAt = end.ExitedAt
	if startFailed {
		current.StartedAt, current.PID, current.ProcessIdentity = nil, 0, ""
	}
	if err := writeRuntime(k.spec.RuntimePath, current); err != nil {
		slog.Error("record the exec's exit", "execID", k.spec.ExecID, "error", err)
	}
	// Kept past a reboot, which clears the runtime record: what a restore
	// reads to know the run had not ended.
	if end.Status != StatusLost {
		if err := store.RecordRexEnd(ctx, k.spec.ExecID, unitBaseName(k.spec.Unit), string(end.Status)); err != nil {
			slog.Error("keep the exec's exit", "execID", k.spec.ExecID, "error", err)
		}
	}
}

// notify wakes every watch.
func (k *rexKeeper) notify() {
	k.mu.Lock()
	defer k.mu.Unlock()
	for wake := range k.watchers {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// watchSpacing coalesces output reports on a watch: the agent needs when
// output last came, not each write.
const watchSpacing = 25 * time.Millisecond

// watchFinishWait bounds how long the keeper, its run's end recorded, waits
// for its watches to send the line that says so. The keeper's exit takes the
// watch socket with it, and a watch that heard only that would read the end a
// retry later, or never if the agent retires the run first.
const watchFinishWait = time.Second

// finishWatches wakes every watch to send its last line, the program's exit,
// and waits for them to send it, bounded by watchFinishWait.
func (k *rexKeeper) finishWatches() {
	k.mu.Lock()
	k.finishing = true
	k.mu.Unlock()
	k.notify()
	sent := make(chan struct{})
	go func() {
		k.watching.Wait()
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(watchFinishWait):
		slog.Warn("a watch did not take the run's end in time", "execID", k.spec.ExecID)
	}
}

func (k *rexKeeper) serveWatch(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		k.mu.Lock()
		waited := !k.finishing
		if waited {
			k.watching.Add(1)
		}
		k.mu.Unlock()
		go func() {
			if waited {
				defer k.watching.Done()
			}
			k.watch(conn)
		}()
	}
}

// watch streams the run's live state to one agent connection
// (rexexec.WatchUpdate) until the program has exited, and answers what the
// agent asks on it (rexexec.RunRequest).
func (k *rexKeeper) watch(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	wake := make(chan struct{}, 1)
	k.mu.Lock()
	k.watchers[wake] = struct{}{}
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		delete(k.watchers, wake)
		k.mu.Unlock()
	}()
	requests := make(chan rexexec.RunRequest)
	done := make(chan struct{})
	defer close(done)
	go func() {
		reader := rexexec.NewLineReader(conn)
		for {
			var request rexexec.RunRequest
			if err := reader.Read(&request); err != nil {
				return
			}
			select {
			case requests <- request:
			case <-done:
				return
			}
		}
	}()
	var sent time.Time
	var lineEditor *bool
	for {
		k.mu.Lock()
		outputAt, programDone := k.outputAt, k.programDone
		k.mu.Unlock()
		update := rexexec.WatchUpdate{LineEditor: lineEditor}
		lineEditor = nil
		if !outputAt.IsZero() && (outputAt.After(sent) || sent.IsZero()) {
			at := outputAt
			update.OutputAt = &at
			sent = outputAt
		}
		if programDone && k.exitRecorded() {
			update.Exited = true
			k.mu.Lock()
			update.TakeoverFailed = k.takeoverFailed
			k.mu.Unlock()
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := rexexec.WriteLine(conn, update); err != nil || update.Exited {
			return
		}
		select {
		case <-wake:
			k.mu.Lock()
			finishing := k.finishing
			k.mu.Unlock()
			if !finishing {
				// Output is coalesced; the end is sent at once, while the
				// keeper waits for it (finishWatches).
				time.Sleep(watchSpacing)
			}
		case request := <-requests:
			if request.LineEditor {
				ready := k.waitForLineEditor()
				lineEditor = &ready
			}
		}
	}
}

// waitForLineEditor waits a moment for the program to take its terminal for a
// line editor.
func (k *rexKeeper) waitForLineEditor() bool {
	k.mu.Lock()
	terminal := k.tty
	k.mu.Unlock()
	return terminal != nil && procio.WaitForLineEditorOn(terminal)
}

// exitRecorded reports whether the run's end is in its record: what the
// watch's last line waits for, so an agent that hears the program exited
// reads the record that says how.
func (k *rexKeeper) exitRecorded() bool {
	current, err := readRuntime(k.spec.RuntimePath)
	return err != nil || !k.ownsRecord(current) || current.Status.Ended()
}

// ownsRecord reports whether the record is still this run's: a relaunch
// gives the exec a new unit. The record names the unit bare; the spec, the
// scope in full.
func (k *rexKeeper) ownsRecord(current Exec) bool {
	return unitBaseName(current.Unit) == unitBaseName(k.spec.Unit)
}

func listenRunSocket(path string) (net.Listener, error) {
	_ = os.Remove(path)
	var config net.ListenConfig
	listener, err := config.Listen(context.Background(), "unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on the run's socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}
