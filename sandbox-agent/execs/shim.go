package execs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/procio"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

type ShimConfig struct {
	ExecID         string
	Unit           string
	Command        []string
	StartupCommand []string
	Workdir        string
	SocketPath     string
	RuntimePath    string
	// Logs is an already-open sink, not a path: the exec-shim process opens
	// its own connection to the sandbox's sqlite database (a separate OS
	// process from the main sandbox-agent server, see docs/adr/0028) before
	// constructing this config, the same way the main process opens its
	// store before constructing execs.ManagerConfig.
	Logs LogSink
	// OnLogFlushError, if set, is called when a background transcript flush to
	// Logs fails (see AsyncLogger) — otherwise that bucket's data is dropped
	// with no signal at all.
	OnLogFlushError func(error)
	// Events records what this exec's shim alone sees in the exec's audit
	// trail: a signal the platform could not deliver as asked, and what it
	// delivered instead. Like Logs it is the shim's own connection to the
	// sandbox's database.
	Events ExecEventRecorder
	Rows   uint16
	Cols   uint16
	TTY    bool
	Env    map[string]string
	// RawEnv is StartRequest.RawEnv: each env-delivered raw secret and the
	// file its value is read from as the command starts. The value goes into
	// the command's environment and into nothing the shim records.
	RawEnv   map[string]string
	User     *User
	Metadata map[string]string
}

type shimRuntime struct {
	cfg ShimConfig
	// proc is the command, nil until it starts. It, started and identity are
	// set once, by startProcess, holding both startMu and mu; read them
	// holding either. The start path and stop hold startMu, which waits out a
	// start in flight; everything else (attach frames, status, wait, the
	// shutdown path) takes mu, which never waits on a start.
	proc     *procio.Process
	logger   *AsyncLogger
	server   *http.Server
	listener net.Listener
	done     chan struct{}
	doneOnce sync.Once
	// exited closes once the process has exited and its output is all read,
	// which is well before done: the shim lingers after exit for late attachers.
	exited    chan struct{}
	closeOnce sync.Once
	outputWG  sync.WaitGroup
	startMu   sync.Mutex
	stream    *shimruntime.Runtime
	// started is when proc was started, and identity the kernel's identity for
	// it; guarded like proc.
	started  time.Time
	identity string
	// left is what is known to be alive in the command's session since the
	// command exited: listed by wait at the exit, then kept current until the
	// shim is done (keepLeftKnown). Guarded by mu.
	left []member
	// listing serializes refreshLeft's read, listing and write, since both
	// keepLeftKnown and endWhatTheCommandLeft call it: a listing never
	// replaces one taken after it.
	listing sync.Mutex
	mu      sync.Mutex
	// inputClosed records that stdin has been closed, so a later write reports
	// it rather than failing on a closed descriptor.
	inputClosed bool
	status      Exec
	// lastAccess is the last time a client acted on this exec: an attach
	// connecting, any frame it sent, or it leaving. Kept here rather than
	// derived, because the stream does not timestamp its traffic.
	lastAccess time.Time
}

// touchAccess records that a client just acted on this exec.
func (r *shimRuntime) touchAccess() {
	r.mu.Lock()
	r.lastAccess = time.Now().UTC()
	r.mu.Unlock()
}

func RunShim(ctx context.Context, cfg ShimConfig) error {
	r := &shimRuntime{cfg: cfg, done: make(chan struct{}), exited: make(chan struct{})}
	r.stream = shimruntime.New("discobox-sandbox-exec", r.done, r.handleAttachFrame)
	if err := r.start(ctx); err != nil {
		return err
	}
	defer r.close()
	go r.serve()
	select {
	case <-ctx.Done():
		r.stop()
		return ctx.Err()
	case <-r.done:
		r.endWhatTheCommandLeft()
		return nil
	}
}

// endWhatTheCommandLeft ends what is still running in the command's session
// when the shim finishes after its command exited on its own: a `server &`, a
// `nohup` job. An exec owns everything it started (#1579). Under systemd the
// unit's control group ends all of it when the shim exits, a process that
// left the session (`setsid`) too, and this finds nothing left to do; the
// Supervisor has no control group, and there this is best effort (the owner,
// 2026-12-16): it reaches only what it can prove is still in the command's
// session (below), so a `setsid` process, and one whose starter exited
// between two listings, escape (#3142). It is the stop's sequence, with the
// grace spent waiting for every known member to go rather than for a command
// that has already gone: SIGTERM (and, for a terminal, SIGHUP) and SIGCONT to
// the whole session, then, if a known member is still there when the grace
// runs out, SIGKILL to everything in the session. The listing just before the
// kill proves the session is still this exec's, so the kill takes what it
// finds there, known or not.
//
// It acts only while the session is still provably this exec's: while a
// process known to be in it (r.left, listed at the command's exit and kept
// current since, refreshLeft) is still alive and still in it. A session id
// stays reserved while any member is alive, so that member proves the session
// is still this exec's after the linger, when its leader is long gone and the
// number could otherwise have been reused by another session — another
// exec's, or a service's — whose processes this must never touch. A session
// that emptied during the linger, the usual case, is sent nothing.
func (r *shimRuntime) endWhatTheCommandLeft() {
	r.mu.Lock()
	proc, identity := r.proc, r.identity
	r.mu.Unlock()
	if proc == nil || identity == "" {
		return
	}
	// Only after the command's exit: wait writes r.left before it closes
	// exited. The shim can also finish while its command still runs — its
	// server failed (serve) — and then nothing was left behind yet, and the
	// command is close's to end.
	select {
	case <-r.exited:
	default:
		return
	}
	sid := int(proc.PID())
	// Listed again just before the signals, so what a known member started
	// since is asked too, and is still known — and so killed — if it ignores
	// the ask and outlives every process that was known before it.
	if !r.refreshLeft() {
		return
	}
	if err := askSessionToStop(sid, identity, proc.TTY() != nil); err != nil {
		slog.Warn("ask what the exec left running to end", "execID", r.cfg.ExecID, "session", sid, "error", err)
	}
	// The grace watches what is known for the session to empty, a check of a
	// few pids, and lists the whole session again only each
	// leftoverRefreshInterval, as the linger does: so what a known member
	// starts during the grace is known too when the SIGKILL comes.
	deadline := time.Now().Add(shimStopGrace)
	relist := time.Now().Add(leftoverRefreshInterval)
	for time.Now().Before(deadline) {
		if !r.knownStillInSession() {
			return
		}
		if time.Now().After(relist) {
			if !r.refreshLeft() {
				return
			}
			relist = time.Now().Add(leftoverRefreshInterval)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !r.refreshLeft() {
		return
	}
	if err := endSession(sid, identity); err != nil {
		slog.Warn("end what the exec left running", "execID", r.cfg.ExecID, "session", sid, "error", err)
	}
}

// refreshLeft lists the command's session again while it is still provably
// this exec's, so r.left also holds what a known member started since the
// last listing, and reports whether anything is known to be left. Once no
// known member is alive and in the session, the session can no longer be
// proven this exec's, and r.left is emptied for good: anything still in it
// was started by a process that exited between two listings, and ends only
// where a control group ends it (systemd). An exec that left nothing at its
// exit is never listed again: nothing can join an empty session.
func (r *shimRuntime) refreshLeft() bool {
	r.listing.Lock()
	defer r.listing.Unlock()
	r.mu.Lock()
	proc, left := r.proc, r.left
	r.mu.Unlock()
	if proc == nil || len(left) == 0 {
		return false
	}
	current := sessionMembersProvenBy(int(proc.PID()), left)
	r.mu.Lock()
	r.left = current
	r.mu.Unlock()
	return len(current) > 0
}

// knownStillInSession reports whether a process known to be in the command's
// session is still alive and in it, without listing the session: the cheap
// check between two listings.
func (r *shimRuntime) knownStillInSession() bool {
	r.mu.Lock()
	proc, left := r.proc, r.left
	r.mu.Unlock()
	return proc != nil && anyStillInSession(int(proc.PID()), left)
}

// keepLeftKnown lists the command's session again each
// leftoverRefreshInterval from the command's exit until the shim is done —
// through the output drain, the linger and the attach drain — so that
// endWhatTheCommandLeft also reaches what a known member starts later. It
// stops once nothing is provably left (refreshLeft), since nothing can join
// an empty session and a session that is no longer provably the exec's is
// never listed again.
func (r *shimRuntime) keepLeftKnown() {
	refresh := time.NewTicker(leftoverRefreshInterval)
	defer refresh.Stop()
	for {
		select {
		case <-refresh.C:
			if !r.refreshLeft() {
				return
			}
		case <-r.done:
			return
		}
	}
}

// leftoverRefreshInterval is how often a shim whose command exited and left
// something running lists the command's session again (keepLeftKnown, and
// the grace of endWhatTheCommandLeft).
const leftoverRefreshInterval = time.Second

// shimStopGrace is how long a shim asked to stop gives its command to end on
// SIGTERM before it kills the command's session.
const shimStopGrace = 5 * time.Second

// shimKillDrain bounds the wait, after the kill, for the command's exit to be
// recorded; shimShutdownTimeout bounds closing the shim's own server. With
// shimStopGrace they are the longest a stop can take, which is what the
// Supervisor's stop timeout is built from.
const (
	shimKillDrain       = 2 * time.Second
	shimShutdownTimeout = 2 * time.Second
)

// stop ends the command because the shim was asked to stop, and does not
// return while anything the command started is still there. SIGTERM to the
// command's whole session first, so everything in it can clean up; SIGKILL to
// all of it once the command has exited or the grace runs out. That is what
// systemd's control group does to a unit, and the Supervisor has none, so the
// shim is what keeps a stop honest there.
//
// What the session is sent first — SIGTERM, a terminal's SIGHUP, and the
// SIGCONT that lets a stopped process act on them — is askSessionToStop's. A
// terminal is then hung up for real, by closing its PTY master.
//
// It is the session rather than the process group because an interactive
// shell puts each job in a group of its own: a terminal's `npm run dev &`
// would outlive a group kill and keep its port. The command leads its session
// (agentSysProcAttr), so the session id is its pid — but the shim lingers
// after its command exits, and by the time a stop arrives that number may be
// another command's. askSessionToStop and endSession settle which it is from
// the start time recorded here.
func (r *shimRuntime) stop() {
	// startMu, not mu, so a stop that lands while the command is starting
	// waits for it and stops it, rather than finding nothing to stop.
	r.startMu.Lock()
	proc, identity := r.proc, r.identity
	r.startMu.Unlock()
	if proc == nil {
		return
	}
	sid := int(proc.PID())
	// Never procio's Terminate, which names the group by number: the shim
	// lingers after its command exits, and a stop that lands then would
	// SIGTERM whichever group took the number since. askSessionToStop reaches
	// the command's group as part of its session, and only while the session
	// is still the command's.
	// One that could not be asked — its session could not be listed — is
	// left to a terminal's hangup below, or else to the kill once the grace
	// runs out; the log is what says why the stop took that long.
	if err := askSessionToStop(sid, identity, proc.TTY() != nil); err != nil {
		slog.Warn("ask the stopped exec's session to end", "execID", r.cfg.ExecID, "session", sid, "error", err)
	}
	if proc.TTY() != nil {
		// And then the terminal really hangs up. A shell still starting up —
		// its rc file run, its line editor not yet reading — only records
		// the SIGHUP and acts on it when a key arrives, which would leave it
		// waiting out the whole grace (#1142). Closing the master hangs the
		// terminal up, so the read it then blocks on ends instead. The close
		// lands only once copyOutput's pending read returns (Hangup says
		// why), which the shell's prompt, drawn before that read, makes it
		// do. A program that only records the SIGHUP and then reads without
		// writing anything still waits out the grace. What the session writes
		// after the hangup goes to a terminal that is gone, as on a real one.
		// The runtime gives the handle up first, as close does, so no resize
		// or repaint reaches for a descriptor being closed.
		r.stream.ReleaseTTY()
		proc.Hangup()
	}
	grace := time.NewTimer(shimStopGrace)
	defer grace.Stop()
	select {
	case <-r.exited:
	case <-grace.C:
	}
	// Whether the command ended on SIGTERM or not, what it left running in
	// its session was asked to stop too. A session that could not be ended
	// is said so in the shim's log, which outlives it; the shim still goes.
	// Holding the unit up until the session is empty would make a process in
	// uninterruptible sleep, or one that cannot be listed, a stop that never
	// returns — and the SIGKILL is already pending on whatever is left.
	if identity == "" {
		// Without the command's identity nothing can tell its session from a
		// later one holding the same number, so only the command itself is
		// ended, through Go's handle on it (procio.Process.Kill), which never
		// reaches another process and does nothing once the command has
		// already exited. What it left in its session is not reached.
		if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			slog.Warn("kill the stopped exec", "execID", r.cfg.ExecID, "error", err)
		}
	} else if err := endSession(sid, identity); err != nil {
		// Either the session could not be listed, and nothing in it was
		// killed, or something in it outlived the SIGKILL (a process in
		// uninterruptible sleep). Whichever, the command at least is ended,
		// through the same handle as above.
		slog.Warn("end the stopped exec's session", "execID", r.cfg.ExecID, "session", sid, "error", err)
		if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			slog.Warn("kill the stopped exec", "execID", r.cfg.ExecID, "error", err)
		}
	}
	// The exit is recorded once the output is drained, which a killed session
	// leaves nothing to hold up; the bound is for a process that left the
	// session with the output still open.
	select {
	case <-r.exited:
	case <-time.After(shimKillDrain):
	}
}

func (r *shimRuntime) start(ctx context.Context) error {
	if len(r.cfg.Command) == 0 || strings.TrimSpace(r.cfg.Command[0]) == "" {
		return fmt.Errorf("command is required")
	}
	if strings.TrimSpace(r.cfg.ExecID) == "" {
		return fmt.Errorf("exec id is required")
	}
	if strings.TrimSpace(r.cfg.Workdir) == "" {
		return fmt.Errorf("workdir is required")
	}
	logger, err := NewAsyncLogger(r.cfg.Logs, r.cfg.ExecID, r.cfg.OnLogFlushError)
	if err != nil {
		return err
	}
	r.logger = logger

	now := time.Now().UTC()
	r.status = Exec{
		ID:             r.cfg.ExecID,
		Status:         StatusStarting,
		Command:        append([]string{}, r.cfg.Command...),
		StartupCommand: append([]string{}, r.cfg.StartupCommand...),
		Workdir:        r.cfg.Workdir,
		Env:            cloneMap(r.cfg.Env),
		User:           r.cfg.User.Clone(),
		TTY:            r.cfg.TTY,
		Unit:           r.cfg.Unit,
		CreatedAt:      now,
		Metadata:       cloneMap(r.cfg.Metadata),
		SocketPath:     r.cfg.SocketPath,
		RuntimePath:    r.cfg.RuntimePath,
	}
	if err := r.writeStatus(); err != nil {
		logger.Close()
		return err
	}
	ln, err := shimruntime.ListenUnix(ctx, r.cfg.SocketPath)
	if err != nil {
		r.terminate()
		logger.Close()
		return err
	}
	r.listener = ln
	r.server = &http.Server{
		Handler:           r.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       shimWriteTimeout,
		WriteTimeout:      shimWriteTimeout,
		IdleTimeout:       120 * time.Second,
	}
	return nil
}

// startProcess launches the command and wires its streams to the audit log and
// the attach stream. Everything about owning the process — PTY versus pipes,
// which descriptors the parent holds, signals, exit status — belongs to procio.
func (r *shimRuntime) startProcess(opts procio.Options) error {
	if opts.TTY {
		// A client that is already attached may have sent its size; starting at
		// the wrong one makes the program paint twice.
		if r.stream.HasAttachers() {
			resizeCtx, cancelResize := context.WithTimeout(context.Background(), 100*time.Millisecond)
			r.stream.WaitForResize(resizeCtx)
			cancelResize()
		}
		opts.Winsize = r.stream.InitialWinsize(r.cfg.Rows, r.cfg.Cols)
	}
	proc, err := procio.Start(opts)
	if err != nil {
		return err
	}
	// Taken the moment the process exists, before anything is typed into it,
	// which is what the exec records as its start.
	started := time.Now().UTC()
	// The kernel's identity for it, read while it is this process's unreaped
	// child and so cannot be anything else: what a stop, or the supervisor
	// collecting a dead shim, checks the pid against before signaling it
	// (isCommand). One that cannot be read means a stop signals nothing in
	// the session — no SIGHUP to a shell already at its prompt, which a
	// terminal's hangup alone does not end — and kills only the command
	// itself, at the grace's end: said in the shim's log, since a stop that
	// sits out its whole grace has nothing else to say why.
	//
	// A command that has already exited counts: nothing reaps it before wait
	// does, below, so its zombie is still it. A command that forks a job and
	// returns at once (`sh -c 'job &'`) often has, and without its identity
	// nothing it left is listed at the exit (wait), so none of it would be
	// ended with the exec.
	identity, err := childIdentity(int(proc.PID()))
	if err != nil {
		slog.Warn("read the exec's process identity", "execID", r.cfg.ExecID, "pid", proc.PID(), "error", err)
	}
	r.mu.Lock()
	r.proc = proc
	r.started = started
	r.identity = identity
	r.status.PID = proc.PID()
	r.status.ProcessIdentity = identity
	r.mu.Unlock()

	if tty := proc.TTY(); tty != nil {
		// Track the screen in memory at the PTY's real size so a late attacher
		// can be repainted with the current screen and recent scrollback, and so
		// the program's terminal queries are answered at the PTY while no client
		// is attached. Output cannot race this: broadcasting starts below.
		r.stream.EnableScreen(opts.Winsize.Rows, opts.Winsize.Cols, shimruntime.DefaultScrollbackLines, tty)
		r.outputWG.Add(1)
		go r.copyOutput(LogStreamStdout, proc.Stdout())
		return nil
	}
	r.outputWG.Add(2)
	go r.copyOutput(LogStreamStdout, proc.Stdout())
	go r.copyOutput(LogStreamStderr, proc.Stderr())
	return nil
}

func (r *shimRuntime) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", r.handleStatus)
	mux.HandleFunc("POST /attach", r.handleAttach)
	mux.HandleFunc("POST /start", r.handleStart)
	// A terminal read, typed into, and waited on without attaching (ADR 0137).
	mux.HandleFunc("GET /screen", r.handleScreen)
	mux.HandleFunc("POST /input", r.handleInput)
	mux.HandleFunc("POST /wait", r.handleWait)
	return mux
}

// ShimInput is the body of a shim's POST /input.
type ShimInput struct {
	Input []shimruntime.InputPart `json:"input"`
}

// ShimWait is the body of a shim's POST /wait: what to wait for, from when,
// and for how long. The shim answers quiet and the program's status, and exit
// once the program has exited, whatever the wait named: nothing else it
// waits on can hold after that. Hook events are the agent's to watch.
type ShimWait struct {
	// Since is the point the wait counts from (ADR 26-11-04-204 §4): quiet
	// from no earlier than it, and a program status only from a report after
	// it. Absent, the call.
	Since          *time.Time                 `json:"since,omitempty"`
	QuietSeconds   int                        `json:"quietSeconds,omitempty"`
	Program        []shimruntime.ProgramMatch `json:"program,omitempty"`
	TimeoutSeconds int                        `json:"timeoutSeconds"`
}

// ShimWaitResult is what a shim's wait ended on, with the program's status
// when that is what held.
type ShimWaitResult struct {
	Reason   string                `json:"reason"`
	OutputAt *time.Time            `json:"outputAt,omitempty"`
	Program  *programstatus.Status `json:"program,omitempty"`
}

func (r *shimRuntime) handleScreen(w http.ResponseWriter, req *http.Request) {
	scrollback, _ := strconv.Atoi(req.URL.Query().Get("scrollback"))
	screen, err := r.stream.ScreenText(max(scrollback, 0))
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	select {
	case <-r.exited:
		screen.Exited = true
	default:
	}
	writeJSON(w, screen)
}

// handleInput writes input to the terminal the way an attach's input frames
// are written, and counts as access for the same reason typing does. A
// terminal whose program has exited is refused as the agent refuses one whose
// shim is gone: the shim lingers for late attachers to replay its output, not
// to be typed into, and the PTY takes the write without anything reading it.
func (r *shimRuntime) handleInput(w http.ResponseWriter, req *http.Request) {
	select {
	case <-r.exited:
		http.Error(w, ExecEndedMessage, http.StatusConflict)
		return
	default:
	}
	var body ShimInput
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxShimInputBytes)).Decode(&body); err != nil {
		http.Error(w, "input body: "+err.Error(), http.StatusBadRequest)
		return
	}
	payload, err := r.stream.EncodeInput(body.Input)
	switch {
	case errors.Is(err, shimruntime.ErrNoScreen):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.touchAccess()
	r.stream.NoteSent()
	if err := r.writeInput(payload); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// maxShimInputBytes bounds one input call. It is a message to an agent, not a
// file transfer; a file goes in over an attach.
const maxShimInputBytes = 1 << 20

func (r *shimRuntime) handleWait(w http.ResponseWriter, req *http.Request) {
	var body ShimWait
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&body); err != nil {
		http.Error(w, "wait body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !r.stream.HasScreen() {
		http.Error(w, shimruntime.ErrNoScreen.Error(), http.StatusConflict)
		return
	}
	timeout := time.Duration(min(max(body.TimeoutSeconds, 0), maxWaitSeconds)) * time.Second
	// This server bounds a response at shimWriteTimeout, which is shorter than
	// a wait may hold (ADR 0137 §3): without its own deadline a wait that
	// outlasts it answers nothing, and the caller reads the connection closing
	// as an unexpected EOF. Every other route answers at once and keeps the
	// server's own bound.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + shimWriteTimeout)); err != nil {
		http.Error(w, "wait: "+err.Error(), http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	await := shimruntime.Await{
		Quiet:   time.Duration(max(body.QuietSeconds, 0)) * time.Second,
		Program: body.Program,
		Done:    r.exited,
	}
	if body.Since != nil {
		await.Since = *body.Since
	}
	held := r.stream.Await(ctx, await)
	result := ShimWaitResult{Reason: held.Reason, Program: held.Program}
	if screen, err := r.stream.ScreenText(0); err == nil {
		result.OutputAt = screen.OutputAt
	}
	writeJSON(w, result)
}

// maxWaitSeconds bounds one wait (ADR 0137 §3): a caller waiting longer asks
// again.
const maxWaitSeconds = 60

// shimWriteTimeout bounds a response on this socket. A wait holds the longest
// of any route and sets its own deadline on top of this one.
const shimWriteTimeout = 30 * time.Second

func (r *shimRuntime) handleStatus(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	status := r.status
	access := r.lastAccess
	r.mu.Unlock()
	// Computed live rather than tracked in r.status: attach/detach happens on
	// the stream directly and does not otherwise touch this shim's status
	// snapshot, so a query-time count is simpler and always current. The
	// title is the same shape of fact — the emulator holds the current one.
	status.AttacherCount = len(r.stream.Attachers())
	status.Title = r.stream.Title()
	if changed := r.stream.ScreenChangedAt(); !changed.IsZero() {
		status.ScreenChangedAt = &changed
	}
	if reported, ok := r.stream.ProgramStatus(); ok {
		status.ProgramStatus = &reported
	}
	// A client that is attached right now is accessing the exec right now,
	// even if it has not typed; otherwise access is the last time one
	// connected or sent a frame.
	if status.AttacherCount > 0 {
		now := time.Now().UTC()
		status.LastAccessedAt = &now
	} else if !access.IsZero() {
		at := access
		status.LastAccessedAt = &at
	}
	writeJSON(w, status)
}

func writeJSON(w http.ResponseWriter, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (r *shimRuntime) serve() {
	if err := r.server.Serve(r.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		r.finish()
	}
}

func (r *shimRuntime) handleAttach(w http.ResponseWriter, req *http.Request) {
	r.touchAccess()
	repaint, _ := strconv.ParseBool(req.URL.Query().Get("replay"))
	// Leaving is access too: the sandbox's idle stop starts its clock when the
	// last client left, not at that client's last keystroke (ADR 0108 §2).
	r.stream.HandleAttach(w, repaint, r.touchAccess)
}

func (r *shimRuntime) handleStart(w http.ResponseWriter, _ *http.Request) {
	if err := r.startCommand(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	r.mu.Lock()
	status := r.status
	r.mu.Unlock()
	writeJSON(w, status)
}

func (r *shimRuntime) startCommand() error {
	r.startMu.Lock()
	defer r.startMu.Unlock()

	r.mu.Lock()
	if r.proc != nil {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	select {
	case <-r.exited:
		// Already ended without a process: the command could not be run
		// (exitNotRunnable).
		return nil
	default:
	}

	env := append(os.Environ(), "DISCOBOX_EXEC_ID="+r.cfg.ExecID)
	userEnv, err := userEnvDefaults(r.cfg.User)
	if err != nil {
		r.markStartFailed(err)
		return err
	}
	for key, value := range userEnv {
		if strings.TrimSpace(key) != "" {
			env = append(env, key+"="+value)
		}
	}
	for key, value := range r.cfg.Env {
		if strings.TrimSpace(key) != "" {
			env = append(env, key+"="+value)
		}
	}
	env = append(env, rawEnvList(r.cfg.RawEnv)...)
	sysProcAttr, err := agentSysProcAttr(r.cfg.User)
	if err != nil {
		r.markStartFailed(err)
		return err
	}

	// Found on the command's PATH, not the shim's: the exec's environment is
	// not this process's (shimArgv), so os/exec's own lookup would search
	// whatever PATH the unit manager started the shim with.
	program, err := lookPath(r.cfg.Command[0], env)
	if err != nil {
		r.exitNotRunnable(procio.NotFoundExit, r.cfg.Command[0]+": command not found")
		return nil
	}
	command := append([]string{program}, r.cfg.Command[1:]...)
	if err := r.startProcess(procio.Options{
		Command:     command,
		Dir:         r.cfg.Workdir,
		Env:         env,
		SysProcAttr: sysProcAttr,
		TTY:         r.cfg.TTY,
	}); err != nil {
		if notRunnable, ok := errors.AsType[*procio.NotRunnableError](err); ok {
			r.exitNotRunnable(notRunnable.Code, r.cfg.Command[0]+": "+notRunnable.Reason)
			return nil
		}
		r.markStartFailed(err)
		return err
	}
	if err := r.writeStartupCommand(); err != nil {
		r.terminate()
		r.markStartFailed(err)
		return err
	}
	started := r.started
	r.mu.Lock()
	r.status.Status = StatusRunning
	r.status.StartedAt = &started
	r.mu.Unlock()
	if err := r.writeStatus(); err != nil {
		r.terminate()
		return err
	}
	go r.wait()
	return nil
}

// writeStartupCommand types the resolved startup command into the process's
// input once, exactly as attach input arrives — see Exec.StartupCommand for why
// this is how a harness terminal gets real job control.
//
// It waits for the shell's line editor first. Written the instant the process
// starts, the bytes reach a terminal whose ECHO is still on, so the kernel
// echoes them and then the editor displays the same line again once it has read
// them — the command appears twice, once above the prompt and once on it. The
// wait is bounded and costs about ten checks against a real shell; a process
// that never takes the terminal is written to anyway.
func (r *shimRuntime) writeStartupCommand() error {
	payload := QuoteShellCommand(r.cfg.StartupCommand)
	if len(payload) == 0 {
		return nil
	}
	r.proc.WaitForLineEditor()
	if _, err := r.proc.WriteInput(payload); err != nil {
		return err
	}
	r.logger.Record(LogStreamInput, payload)
	return nil
}

// exitNotRunnable ends an exec whose command could not be run with the exit
// status a shell gives it (procio.NotRunnableError): the reason on its stderr
// and a non-zero exit with code, not a failed start. A command name typed
// wrong is the user's error, and every client then sees what it sees for any
// command that ran and failed (#1542).
//
// No process ran, so the exec records no StartedAt or PID: what tells a launch
// that never ran apart from one that ran and ended (the primary terminal's
// exit, ADR 26-11-16-372 §1). The caller holds startMu.
func (r *shimRuntime) exitNotRunnable(code int64, message string) {
	stream, line := LogStreamStderr, message+"\n"
	if r.cfg.TTY {
		// A terminal has one stream, and its line discipline would have
		// turned the newline into CRLF.
		stream, line = LogStreamStdout, message+"\r\n"
	}
	r.logger.Record(stream, []byte(line))
	r.stream.Broadcast(attachFrameType(stream), []byte(line))
	now := time.Now().UTC()
	r.mu.Lock()
	// Failed with its code, as wait records a process that exited non-zero;
	// the error is the reason, since there is no process's status to give.
	r.status.Status = StatusFailed
	r.status.Error = message
	r.status.ExitCode = &code
	r.status.ExitedAt = &now
	status := r.status
	r.mu.Unlock()
	r.publishExit(status)
}

func (r *shimRuntime) markStartFailed(err error) {
	now := time.Now().UTC()
	r.mu.Lock()
	r.status.Status = StatusFailed
	r.status.Error = err.Error()
	r.status.ExitedAt = &now
	status := r.status
	r.mu.Unlock()
	_ = r.writeStatusValue(status)
}

func (r *shimRuntime) copyOutput(stream LogStream, reader io.Reader) {
	defer r.outputWG.Done()
	frameType := attachFrameType(stream)
	buf := make([]byte, 32*1024)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			r.logger.Record(stream, chunk)
			r.stream.Broadcast(frameType, chunk)
		}
		if err != nil {
			return
		}
	}
}

// attachFrameType is the attach frame a log stream is broadcast as, keeping the
// live stream and the audit log labeled identically. A TTY exec's single merged
// stream is stdout in both.
func attachFrameType(stream LogStream) byte {
	if stream == LogStreamStderr {
		return frame.Stderr
	}
	return frame.Stdout
}

func (r *shimRuntime) handleAttachFrame(next frame.Frame) error {
	r.touchAccess()
	switch next.Type {
	case frame.Input:
		return r.writeInput(next.Payload)
	case frame.Resize:
		resize, err := frame.DecodeResize(next.Payload)
		if err != nil {
			return err
		}
		r.stream.ApplyResize(resize)
		return nil
	case frame.Signal:
		r.mu.Lock()
		proc := r.proc
		r.mu.Unlock()
		if proc == nil {
			return fmt.Errorf("exec has not started")
		}
		delivery, err := proc.Signal(string(next.Payload))
		if delivery.Mapped() || err != nil {
			r.recordSignal(delivery, err)
		}
		return err
	case frame.CloseInput:
		r.closeInput()
		return nil
	default:
		return fmt.Errorf("unknown frame type %d", next.Type)
	}
}

// signalEventTimeout bounds recording a mapped signal, which happens on the
// attach stream's frame path: a busy database must not hold up the frames
// behind it for longer than the write is worth.
const signalEventTimeout = 5 * time.Second

// recordSignal says in the exec's audit trail that a signal a client sent was
// carried by something other than itself, or by nothing, or that the platform
// call carrying it failed -- and why. Without it an interrupt that ended a
// Windows process outright, or a request the platform could not carry at all,
// would look like the exec simply doing that on its own (ADR 0145 §4).
//
// A delivery is only recorded as made once the platform call succeeded: the
// Delivery names the mechanism chosen before it ran, so a failed kill or
// NtSuspendProcess is recorded as exec.signal.failed with its error, never as
// delivered. Failing to record is logged, not returned: whatever the platform
// could do has been done, and an attach must not fail over its audit row.
//
// The event names no caller: the shim does not know who is attached. The
// attach the signal came down has an event of its own that does (ADR
// 26-12-21-903 §4).
func (r *shimRuntime) recordSignal(delivery procio.Delivery, deliveryErr error) {
	if r.cfg.Events == nil {
		return
	}
	typ, message, details := signalEvent(delivery, deliveryErr)
	r.mu.Lock()
	status := r.status
	r.mu.Unlock()
	if what := describeExec(status); what != "" {
		message += ": " + what
	}
	ctx, cancel := context.WithTimeout(context.Background(), signalEventTimeout)
	defer cancel()
	if err := r.cfg.Events.RecordExecEvent(ctx, r.cfg.ExecID, noCaller, typ, message, details); err != nil {
		slog.Error("record exec signal", "execID", r.cfg.ExecID, "signal", delivery.Requested, "error", err)
	}
}

// signalEvent is the audit event for a signal that was not carried as asked,
// for a run in a shim or on rex.
func signalEvent(delivery procio.Delivery, deliveryErr error) (typ, message string, details map[string]any) {
	details = map[string]any{
		"signal":    delivery.Requested,
		"delivered": delivery.Delivered,
		"reason":    delivery.Reason,
	}
	message = "signal " + delivery.Requested + " delivered as " + delivery.Delivered
	typ = "exec.signal.mapped"
	switch {
	case deliveryErr != nil:
		message = "signal " + delivery.Requested + " failed"
		if delivery.Delivered != "" {
			message += " as " + delivery.Delivered
		}
		message += " (" + deliveryErr.Error() + ")"
		typ = "exec.signal.failed"
		details["error"] = deliveryErr.Error()
	case delivery.Delivered == "":
		message = "signal " + delivery.Requested + " not delivered"
		typ = "exec.signal.undelivered"
	}
	return typ, message, details
}

func (r *shimRuntime) writeInput(payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	r.mu.Lock()
	proc, closed := r.proc, r.inputClosed
	r.mu.Unlock()
	if proc == nil || closed {
		return fmt.Errorf("exec stdin is closed")
	}
	if _, err := proc.WriteInput(payload); err != nil {
		return err
	}
	r.stream.NoteInput()
	r.logger.Record(LogStreamInput, payload)
	return nil
}

// closeInput ends the process's stdin so a command reading to EOF terminates.
// procio makes it a no-op for a TTY exec, whose input side is the terminal.
func (r *shimRuntime) closeInput() {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		proc := r.proc
		r.inputClosed = proc != nil && proc.TTY() == nil
		r.mu.Unlock()
		if proc != nil {
			proc.CloseInput()
		}
	})
}

func (r *shimRuntime) wait() {
	r.mu.Lock()
	proc := r.proc
	r.mu.Unlock()
	if proc == nil {
		return
	}
	exit := proc.Wait()
	// What the command left running in its session, listed now, while its
	// exit is a moment old and the session is surely still its own:
	// endWhatTheCommandLeft acts on the session only while one of these
	// is still in it.
	r.mu.Lock()
	identity := r.identity
	r.mu.Unlock()
	if identity != "" {
		left := sessionLeftovers(int(proc.PID()), identity)
		r.mu.Lock()
		r.left = left
		r.mu.Unlock()
		if len(left) > 0 {
			// From the exit on, not from the linger: a job that holds the
			// exec's output keeps the exit from being published for as long
			// as it does, and what it starts meanwhile must be known too.
			go r.keepLeftKnown()
		}
	}
	r.closeInput()
	now := time.Now().UTC()
	r.mu.Lock()
	r.status.ExitedAt = &now
	r.status.Status = StatusExited
	if exit.Err != nil {
		r.status.Status = StatusFailed
		r.status.Error = exit.Err.Error()
	}
	code := exit.ExitCode
	r.status.ExitCode = &code
	status := r.status
	r.mu.Unlock()
	// Do not publish terminal status until every byte has been read from the
	// PTY/pipes and the asynchronous audit log has drained. Callers use terminal
	// status as the signal that output and logs are complete.
	r.outputWG.Wait()
	r.publishExit(status)
}

// publishExit records the exec's terminal status once its output is complete,
// hands every attacher the exit frame, and keeps it for those still to come.
func (r *shimRuntime) publishExit(status Exec) {
	r.logger.Close()
	_ = r.writeStatusValue(status)
	payload, _ := frame.EncodeExit(string(status.Status), status.ExitCode, status.Error)
	// Retain the exit frame so a client attaching after this point still receives
	// the final screen replay and exit code, then notify current attachers.
	r.stream.MarkExited(payload)
	close(r.exited)
	// The attachers are listed only now, after the exit frame is retained, so
	// every attach is told the process ended: one that registered before this
	// is on the list, and one that registers after finds the retained frame
	// itself (host.Stream.Attach). One that does both is sent it once, since a
	// closed attach takes nothing more. lingerThenFinish waits for each of them
	// to end, so one missed here would keep the shim up for good.
	for _, attach := range r.stream.Attachers() {
		_ = attach.WriteFrame(frame.Exit, payload)
		attach.Close()
	}
	// Linger so a late attacher (e.g. something that died immediately after start,
	// before its client attached) can still replay the buffer and read the exit
	// code, then shut the shim down.
	go r.lingerThenFinish()
}

// exitLingerTimeout is how long the shim keeps serving after the process exits
// so a late attacher can replay the final output and read the exit code.
const exitLingerTimeout = 60 * time.Second

// exitAttachPoll is how often a shim past its linger checks whether the last
// attach has ended.
const exitAttachPoll = time.Second

// lingerThenFinish shuts the shim down once the linger is over and no attach is
// still serving. An attach still taking its output is a client that is behind:
// a pipe exec's viewer is never cut off for that, and finishing would detach
// it and drop the end of the command's output and its exit status. A
// terminal's attach ends on its own, bounded by its write timeout.
func (r *shimRuntime) lingerThenFinish() {
	select {
	case <-time.After(exitLingerTimeout):
	case <-r.done:
		return
	}
	for r.stream.HasAttachers() {
		select {
		case <-time.After(exitAttachPoll):
		case <-r.done:
			return
		}
	}
	r.finish()
}

func (r *shimRuntime) terminate() {
	r.mu.Lock()
	proc := r.proc
	r.mu.Unlock()
	if proc != nil {
		proc.Terminate()
	}
}

func (r *shimRuntime) close() {
	r.terminate()
	if r.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), shimShutdownTimeout)
		_ = r.server.Shutdown(ctx)
		cancel()
	}
	if r.listener != nil {
		_ = r.listener.Close()
	}
	r.mu.Lock()
	proc := r.proc
	r.mu.Unlock()
	if proc != nil {
		// The runtime holds the same PTY handle for resizes and the repaint
		// jiggle. It gives it up first, so nothing is asking the file for its
		// descriptor while this closes it.
		r.stream.ReleaseTTY()
		proc.Close()
	}
	if r.logger != nil {
		r.logger.Close()
	}
}

func (r *shimRuntime) finish() {
	r.doneOnce.Do(func() {
		close(r.done)
	})
}

func (r *shimRuntime) writeStatus() error {
	r.mu.Lock()
	status := r.status
	r.mu.Unlock()
	return r.writeStatusValue(status)
}

func (r *shimRuntime) writeStatusValue(status Exec) error {
	defer lockRuntime(r.cfg.RuntimePath)()
	return writeRuntime(r.cfg.RuntimePath, status)
}
