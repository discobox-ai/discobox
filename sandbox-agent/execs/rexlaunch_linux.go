package execs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/discobox-ai/discobox/sandbox-agent/procio"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// RexLauncherStore is what a launcher opens of the agent's database: the
// run's transcript sink. It runs as root, as the shim does, and opens its own
// connection as the shim does (ADR 0028).
type RexLauncherStore interface {
	LogSink
	io.Closer
}

// RunRexLauncher is a rex block's program for one exec run (ADR 26-12-08-817
// §4): it reports to the agent, is adopted into the run's scope, takes the
// run's spec, starts the program on the block's terminal as its child,
// writes the transcript from its own data connection, and records the exit.
// It returns the status the launcher exits with, which is the program's:
// rex's own report of the block's exit then agrees with the run's record.
// A program a signal ended is ended the same way: the launcher re-raises it.
//
// Its terminal is the program's, so once the spec arrives it writes nothing
// there to be seen: only what a shell would say of a program that cannot be
// run, and the mark drainOutput reads back. What goes wrong goes to the spec's
// log file.
func RunRexLauncher(launchSocket, execID string, openStore func(context.Context, string) (RexLauncherStore, error)) int {
	// Caught, not ignored: an ignored signal stays ignored in the program
	// started after it, and a caught one does not. A termination or job
	// control signal to the launcher is not the program's to take.
	caught := make(chan os.Signal, 16)
	signal.Notify(caught, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT,
		syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU, syscall.SIGPIPE)
	go func() {
		for sig := range caught {
			if sig == syscall.SIGTERM {
				launcherStopped.Store(true)
			}
		}
	}()

	conn, spec, err := takeLaunchSpec(launchSocket, execID)
	if err != nil {
		// Nothing runs yet, so the block's terminal is where this is seen.
		fmt.Fprintf(os.Stderr, "discobox: launch exec %s: %v\r\n", execID, err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	logFile, err := os.OpenFile(spec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		slog.SetDefault(slog.New(slog.NewTextHandler(logFile, nil)))
		defer func() {
			_ = logFile.Close()
			removeIfEmpty(spec.LogPath)
		}()
	}
	l := &rexLauncher{spec: spec, conn: conn, closeLogger: func() {}, outputDone: make(chan struct{}), marked: make(chan struct{}), watchers: map[chan struct{}]struct{}{}}
	status := l.run(openStore)
	if status.signal != 0 {
		signal.Reset(status.signal)
		_ = syscall.Kill(os.Getpid(), status.signal)
		// Still here: the signal does not end a process (a stop), or it was
		// blocked. Exit as a shell reports the signal's death.
	}
	return int(status.code)
}

// takeLaunchSpec says which exec this is on the launch socket and takes the
// run's spec.
func takeLaunchSpec(launchSocket, execID string) (net.Conn, rexexec.LaunchSpec, error) {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "unix", launchSocket)
	if err != nil {
		return nil, rexexec.LaunchSpec{}, fmt.Errorf("reach the sandbox agent: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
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

type rexLauncher struct {
	spec        rexexec.LaunchSpec
	conn        net.Conn
	logger      *AsyncLogger
	closeLogger func()

	mu sync.Mutex
	// proc is the program, once it has started.
	proc        *procio.Process
	outputAt    time.Time
	programDone bool
	watchers    map[chan struct{}]struct{}
	// watching counts the watches serving, and finishing is set once the
	// launcher waits on them (finishWatches): a watch accepted after that
	// is served, not waited on.
	watching  sync.WaitGroup
	finishing bool
	// outputDone closes once the data connection has ended.
	outputDone chan struct{}
	// mark is what drainOutput wrote to the terminal, and marked closes once
	// the data connection has carried it.
	mark   []byte
	marked chan struct{}
}

type launcherExit struct {
	code   int64
	signal syscall.Signal
}

func (l *rexLauncher) run(openStore func(context.Context, string) (RexLauncherStore, error)) launcherExit {
	report := func(r rexexec.LaunchReport) {
		if err := rexexec.WriteLine(l.conn, r); err != nil {
			slog.Warn("report to the sandbox agent", "execID", l.spec.ExecID, "error", err)
		}
	}
	fail := func(err error) launcherExit {
		slog.Error("launch the exec", "execID", l.spec.ExecID, "error", err)
		report(rexexec.LaunchReport{Error: err.Error()})
		now := time.Now().UTC()
		l.closeLogger()
		l.recordExit(Exec{Status: StatusFailed, Error: err.Error(), ExitedAt: &now})
		l.notify()
		return launcherExit{code: 1}
	}

	// The launcher leads the terminal's session as rex started it. The
	// program is to lead a session of its own on the same terminal, which
	// takes the terminal being given up first; the SIGHUP that sends is the
	// launcher's own, and caught.
	_ = unix.IoctlSetInt(0, unix.TIOCNOTTY, 0)

	ctx := context.Background()
	store, err := openStore(ctx, l.spec.DatabasePath)
	if err != nil {
		return fail(fmt.Errorf("open the transcript store: %w", err))
	}
	defer func() { _ = store.Close() }()
	if l.logger, err = NewAsyncLogger(store, l.spec.ExecID, func(err error) {
		slog.Error("flush exec log chunk", "execID", l.spec.ExecID, "error", err)
	}); err != nil {
		return fail(err)
	}
	l.closeLogger = sync.OnceFunc(l.logger.Close)
	defer l.closeLogger()

	// From before the program starts, so its transcript has no hole at the
	// start (ADR 26-12-08-817 §4).
	stream, err := rexexec.OpenRunData(ctx, l.spec.RexSocket, l.spec.RexSession, l.spec.RexBlock)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = stream.Close() }()
	go l.copyOutput(stream.DataStream)

	listener, err := listenRunSocket(l.spec.SocketPath)
	if err != nil {
		return fail(err)
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(l.spec.SocketPath)
	}()
	go l.serveWatch(listener)

	env := append(launcherBaseEnv(os.Environ()), l.spec.Env...)
	env = append(env, rawEnvList(l.spec.RawEnv)...)
	attr := &syscall.SysProcAttr{}
	if l.spec.UID != nil && l.spec.GID != nil {
		attr.Credential = &syscall.Credential{Uid: *l.spec.UID, Gid: *l.spec.GID, Groups: l.spec.Groups}
	}
	program, err := lookPath(l.spec.Command[0], env)
	if err != nil {
		return l.notRunnable(procio.NotFoundExit, l.spec.Command[0]+": command not found")
	}
	proc, err := procio.Start(procio.Options{
		Command:     append([]string{program}, l.spec.Command[1:]...),
		Dir:         l.spec.Workdir,
		Env:         env,
		SysProcAttr: attr,
		Terminal:    os.Stdin,
	})
	if err != nil {
		if notRunnable, ok := errors.AsType[*procio.NotRunnableError](err); ok {
			return l.notRunnable(notRunnable.Code, l.spec.Command[0]+": "+notRunnable.Reason)
		}
		return fail(err)
	}
	defer proc.Close()
	l.mu.Lock()
	l.proc = proc
	l.mu.Unlock()
	started := time.Now().UTC()
	identity, err := processIdentity(int(proc.PID()))
	if err != nil {
		slog.Warn("read the exec's process identity", "execID", l.spec.ExecID, "pid", proc.PID(), "error", err)
	}
	report(rexexec.LaunchReport{Started: &rexexec.LaunchStarted{PID: proc.PID(), Identity: identity, StartedAt: started}})
	if l.spec.WaitLineEditor {
		ready := proc.WaitForLineEditor()
		report(rexexec.LaunchReport{LineEditor: &ready})
	}

	exit := proc.Wait()
	l.mu.Lock()
	l.programDone = true
	l.mu.Unlock()
	l.drainOutput(os.Stdout)
	rexGone := l.rexWentAway(stream)
	// The transcript is whole before the record says the run ended, as a
	// shim's is: a caller reads the end as the output being complete.
	l.closeLogger()

	now := time.Now().UTC()
	code := exit.ExitCode
	record := Exec{Status: StatusExited, ExitCode: &code, ExitedAt: &now}
	switch {
	case rexGone:
		// The terminal went away under the program, which is what ended it:
		// rex stopped. A run that rex ends is lost, as one a reboot ends is,
		// and a terminal revives; it never reads as the program exiting on
		// its own, which for the primary would power the box down (ADR
		// 26-12-08-817 §3).
		record = Exec{Status: StatusLost, Error: "its rex-server went away", ExitedAt: &now}
	case exit.Err != nil:
		record.Status = StatusFailed
		record.Error = exit.Err.Error()
	}
	l.recordExit(record)
	l.finishWatches()
	return launcherExit{code: code, signal: exit.Signal}
}

// launcherStopped is set once the launcher has been sent SIGTERM, which only
// a stop of the run's scope sends it: a program a stop ended was stopped,
// whatever became of rex.
var launcherStopped atomic.Bool

// rexAnswerWait bounds how long the launcher waits for rex to answer it once
// the program has exited. A rex slow to answer on a loaded box would read as
// gone, and a user's own exit would revive the terminal rather than end it,
// so it waits well past an answer's usual milliseconds, and still inside a
// stop's grace before the scope is killed.
const rexAnswerWait = 3 * time.Second

// rexWentAway reports whether rex-server went away under the program, asked
// of rex itself once the program has exited (rexexec.RunData.Answers): rex
// going away drops its clients before it hangs up its blocks' programs, and
// a rex that crashed answers nothing. So the answer does not depend on what
// the program made of the hangup (killed by it, or exiting cleanly on it),
// nor on how quickly anything was seen. Neither the exit status nor the
// data stream decides it: rex may end a stream while it is up. A rex that
// does not answer in time reads as gone: a lost terminal revives, where one
// wrongly read as exited powers the box down.
func (l *rexLauncher) rexWentAway(stream *rexexec.RunData) bool {
	if launcherStopped.Load() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), rexAnswerWait)
	defer cancel()
	up := stream.Answers(ctx)
	return !up && !launcherStopped.Load()
}

// notRunnable ends a run whose program could not be run as a shell would:
// the reason on the terminal, and the exit a shell gives it (#1542). No
// process ran, so the record has no start.
func (l *rexLauncher) notRunnable(code int64, message string) launcherExit {
	_, _ = os.Stdout.WriteString(message + "\r\n")
	_ = rexexec.WriteLine(l.conn, rexexec.LaunchReport{NotRunnable: &code, Error: message})
	l.mu.Lock()
	l.programDone = true
	l.mu.Unlock()
	l.drainOutput(os.Stdout)
	l.closeLogger()
	now := time.Now().UTC()
	l.recordExit(Exec{Status: StatusFailed, Error: message, ExitCode: &code, ExitedAt: &now})
	l.finishWatches()
	return launcherExit{code: code}
}

// launchRecordWait bounds the wait for the agent to record a run's start
// before its end is recorded: an agent that went away records nothing.
const launchRecordWait = 30 * time.Second

// outputDrain bounds the wait, after the program exits, for the output it
// wrote last to come round through rex.
const outputDrain = 2 * time.Second

// drainOutput waits for the program's last output to reach the transcript:
// it passes through rex first, so the data connection carries it some time
// after the program has gone, and rex says nothing of when. So the launcher
// writes a mark to the program's terminal after it, which the stream carries
// in the order written, and waits to read it back. A quiet stream says
// nothing: output that was slow to come round reads as no output.
func (l *rexLauncher) drainOutput(terminal io.Writer) {
	mark := rexexec.NewOutputMark()
	l.mu.Lock()
	l.mark = mark
	l.mu.Unlock()
	written := make(chan error, 1)
	// A terminal whose output is stopped (XOFF) holds the write.
	go func() {
		_, err := terminal.Write(mark)
		written <- err
	}()
	deadline := time.After(outputDrain)
	for {
		select {
		case <-l.marked:
			return
		case <-l.outputDone:
			return
		case err := <-written:
			if err != nil {
				// The terminal is gone, and the stream's end with it.
				slog.Warn("mark the end of the run's output", "execID", l.spec.ExecID, "error", err)
				written = nil
			}
		case <-deadline:
			slog.Warn("the end of the run's output did not come round in time", "execID", l.spec.ExecID)
			return
		}
	}
}

func (l *rexLauncher) copyOutput(stream *rexexec.DataStream) {
	defer close(l.outputDone)
	marked := false
	for {
		data, err := stream.Read(context.Background())
		if err != nil {
			// Whenever it ends: the launcher closes it only once the run's
			// end is decided (rexWentAway).
			slog.Warn("the run's rex data connection ended", "execID", l.spec.ExecID, "error", err)
			return
		}
		if len(data) > 0 {
			l.logger.Record(LogStreamStdout, data)
			l.mu.Lock()
			l.outputAt = time.Now().UTC()
			l.mu.Unlock()
			l.notify()
		}
		// After the record: what came before the mark is in the transcript.
		l.mu.Lock()
		mark := l.mark
		l.mu.Unlock()
		if !marked && stream.Marked(mark) {
			marked = true
			close(l.marked)
		}
	}
}

// recordExit writes the run's end into the exec's runtime record, unless
// the record has moved on to another run. It waits first for the agent to
// close the launch connection, which it does once it has recorded the run's
// start: written after, the start would overwrite a program's exit at once.
func (l *rexLauncher) recordExit(end Exec) {
	_ = l.conn.SetReadDeadline(time.Now().Add(launchRecordWait))
	_, _ = io.Copy(io.Discard, l.conn)
	_ = l.conn.Close()
	// Held across the read and the write: an agent's observation of the run
	// still going must not land after this and write it back.
	defer lockRuntime(l.spec.RuntimePath)()
	current, err := readRuntime(l.spec.RuntimePath)
	if err != nil {
		slog.Error("read the exec's runtime record", "execID", l.spec.ExecID, "error", err)
		return
	}
	if !l.ownsRecord(current) {
		return
	}
	current.Status = end.Status
	current.ExitCode = end.ExitCode
	current.Error = end.Error
	current.ExitedAt = end.ExitedAt
	if err := writeRuntime(l.spec.RuntimePath, current); err != nil {
		slog.Error("record the exec's exit", "execID", l.spec.ExecID, "error", err)
	}
}

// notify wakes every watch.
func (l *rexLauncher) notify() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for wake := range l.watchers {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// watchSpacing coalesces output reports on a watch: the agent needs when
// output last came, not each write.
const watchSpacing = 25 * time.Millisecond

// watchFinishWait bounds how long the launcher, its run's end recorded,
// waits for its watches to send the line that says so. The launcher's exit
// takes the watch socket with it, and a watch that heard only that would
// read the end a retry later, or never if the agent retires the run first.
const watchFinishWait = time.Second

// finishWatches wakes every watch to send its last line, the program's exit,
// and waits for them to send it, bounded by watchFinishWait.
func (l *rexLauncher) finishWatches() {
	l.mu.Lock()
	l.finishing = true
	l.mu.Unlock()
	l.notify()
	sent := make(chan struct{})
	go func() {
		l.watching.Wait()
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(watchFinishWait):
		slog.Warn("a watch did not take the run's end in time", "execID", l.spec.ExecID)
	}
}

func (l *rexLauncher) serveWatch(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		l.mu.Lock()
		waited := !l.finishing
		if waited {
			l.watching.Add(1)
		}
		l.mu.Unlock()
		go func() {
			if waited {
				defer l.watching.Done()
			}
			l.watch(conn)
		}()
	}
}

// watch streams the run's live state to one agent connection
// (rexexec.WatchUpdate) until the program has exited, and answers what the
// agent asks on it (rexexec.RunRequest).
func (l *rexLauncher) watch(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	wake := make(chan struct{}, 1)
	l.mu.Lock()
	l.watchers[wake] = struct{}{}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.watchers, wake)
		l.mu.Unlock()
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
	var answer *rexexec.Signaled
	for {
		l.mu.Lock()
		outputAt, programDone := l.outputAt, l.programDone
		l.mu.Unlock()
		update := rexexec.WatchUpdate{Signaled: answer}
		answer = nil
		if !outputAt.IsZero() && (outputAt.After(sent) || sent.IsZero()) {
			at := outputAt
			update.OutputAt = &at
			sent = outputAt
		}
		if programDone && l.exitRecorded() {
			update.Exited = true
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := rexexec.WriteLine(conn, update); err != nil || update.Exited {
			return
		}
		select {
		case <-wake:
			l.mu.Lock()
			finishing := l.finishing
			l.mu.Unlock()
			if !finishing {
				// Output is coalesced; the end is sent at once, while the
				// launcher waits for it (finishWatches).
				time.Sleep(watchSpacing)
			}
		case request := <-requests:
			answer = l.signal(request.Signal)
		}
	}
}

// signal sends the program a signal a client asked for.
func (l *rexLauncher) signal(name string) *rexexec.Signaled {
	l.mu.Lock()
	proc, programDone := l.proc, l.programDone
	l.mu.Unlock()
	if proc == nil || programDone {
		return &rexexec.Signaled{Delivery: procio.Delivery{Requested: name}, Error: "the program is not running"}
	}
	delivery, err := proc.Signal(name)
	if err != nil {
		return &rexexec.Signaled{Delivery: delivery, Error: err.Error()}
	}
	return &rexexec.Signaled{Delivery: delivery}
}

// exitRecorded reports whether the run's end is in its record: what the
// watch's last line waits for, so an agent that hears the program exited
// reads the record that says how.
func (l *rexLauncher) exitRecorded() bool {
	current, err := readRuntime(l.spec.RuntimePath)
	return err != nil || !l.ownsRecord(current) || current.Status.Ended()
}

// ownsRecord reports whether the record is still this run's: a relaunch
// gives the exec a new unit. The record names the unit bare; the spec, the
// scope in full.
func (l *rexLauncher) ownsRecord(current Exec) bool {
	return unitBaseName(current.Unit) == unitBaseName(l.spec.Unit)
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
