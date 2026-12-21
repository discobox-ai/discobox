package rexexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// ServerSocket is where the box's rex-server listens: discobox-rex.service's
// socket, which only root can open (ADR 26-12-08-817 §2).
const ServerSocket = "/run/discobox/rex/server.sock"

// FeatureName is the provisioning feature that installs and runs rex.
const FeatureName = "rex"

// rexUnit is the service rex-server runs as. A launcher's peer is checked
// to be in its control group.
const rexUnit = "discobox-rex.service"

// Config is a Runtime's.
type Config struct {
	// Socket is rex's control socket; empty is ServerSocket.
	Socket string
	// LaunchSocket is where launchers connect; empty is LaunchSocket.
	LaunchSocket string
	// Launcher is the agent binary a block runs as its launcher.
	Launcher string
	// Label names the box's session.
	Label string
	// Feature is the rex feature's state in the box's provisioning, and
	// whether the box's plan has the feature at all.
	Feature func() (provisionspec.State, bool)
	// AwaitFeature waits for the rex feature to finish provisioning.
	AwaitFeature func(context.Context) error
	// FeatureWait bounds how long terminals wait for that; zero is
	// featureWait.
	FeatureWait time.Duration
	// Reprovisioned is closed when the next reprovision's run ends, which
	// can make a failed feature ready: what the runtime waits on to look
	// again. Taken before looking. Nil never reprovisions.
	Reprovisioned func() <-chan struct{}
	// Adopt puts a launcher into its run's unit, a scope, before it starts
	// anything (ADR 26-12-08-817 §4): the exec manager's unit manager does,
	// which owns the unit from then on.
	Adopt func(ctx context.Context, unit string, pid int) error
	// Claimed reports whether a block an exec run was opened in still
	// belongs to a run, by the run's unit: a block that does not is closed
	// when the session is taken up. Nil claims every block.
	Claimed func(unit string) bool
	// InRexGroup reports whether a pid is in rex-server's control group.
	// Nil reads /proc.
	InRexGroup func(pid int) bool
	// Record makes the recorder of one Rex client's connection through the
	// box's Rex route, opened by caller. Nil records nothing.
	Record func(caller execcaller.Caller) ClientRecorder
}

// ClientRecorder records what one Rex client does to the box's runs through
// the box's Rex route, naming each by its unit. Its calls are not concurrent.
type ClientRecorder interface {
	// Input records what the client typed into a run as its exec's input
	// (ADR 26-12-08-817 §4).
	Input(ctx context.Context, unit string, data []byte)
	// Close records that the client asked for a run's block to be closed,
	// which ends the run (ADR 26-12-21-903 §4).
	Close(ctx context.Context, unit string)
}

// Runtime is the agent's side of the box's rex-server: its one control
// connection, the box's one session, and the launch socket.
type Runtime struct {
	cfg Config

	mu sync.Mutex
	// current is the session the control connection is attached to; nil
	// while there is none. up closes when there is one.
	current *session
	// featureBy is when terminals stop waiting for the rex feature; zero
	// until one first waits.
	featureBy time.Time
	up        chan struct{}
	pending   map[string]*pending
	runs      map[string]*Run
	// awaiting are those to hand a data stream to the next block launched
	// for a label (AwaitData).
	awaiting map[string][]chan DataBlock
	// retired are the units whose runs CloseBlock forgot: never taken up
	// again, so a late call on an ended run cannot keep its state alive.
	// Each keeps what its run's ended screen reports (EndedScreen).
	retired map[string]retiredRun
}

// retiredRun is what the agent still holds of a run CloseBlock forgot: what
// its ended screen reports beside the block's text, as a shim's screen does
// through its linger. known is false when the agent held no live state of
// the run, as after an agent restart.
type retiredRun struct {
	known            bool
	title            string
	outputAt, sentAt time.Time
}

type session struct {
	ctl *control
	id  string
}

// pending is a launch waiting for its launcher.
type pending struct {
	spec       LaunchSpec
	block      string
	blockReady chan struct{}
	result     chan launchResult
	// released closes once the agent has recorded the launch's outcome. The
	// launcher holds the run's end until then (Launched.Release).
	released chan struct{}
}

type launchResult struct {
	report LaunchReport
	editor *bool
	err    error
}

// New makes a runtime; Run brings it up.
func New(cfg Config) *Runtime {
	if cfg.Socket == "" {
		cfg.Socket = ServerSocket
	}
	if cfg.LaunchSocket == "" {
		cfg.LaunchSocket = LaunchSocket
	}
	if cfg.FeatureWait == 0 {
		cfg.FeatureWait = featureWait
	}
	if cfg.InRexGroup == nil {
		cfg.InRexGroup = inUnitGroup(rexUnit)
	}
	return &Runtime{cfg: cfg, up: make(chan struct{}), pending: map[string]*pending{}, runs: map[string]*Run{}, awaiting: map[string][]chan DataBlock{}, retired: map[string]retiredRun{}}
}

// wanted reports whether this box asked for rex, and whether that is
// settled: a feature still provisioning is wanted but not settled.
func (r *Runtime) wanted() (wanted, settled bool) {
	if r == nil || r.cfg.Feature == nil {
		return false, true
	}
	state, ok := r.cfg.Feature()
	if !ok || state == provisionspec.StateOff {
		return false, true
	}
	return true, state.Done()
}

// featureWait bounds how long terminals wait for a rex feature still being
// provisioned, counted from the first that waits, so that a stalled install
// costs a delay and not the terminal. It is one bound for them all: a launch
// asks more than once, and waits of its own would add up. It is under the 90
// seconds a caller waits for a terminal once blocking provisioning is done
// (server's terminalReadyTimeout), which leaves an attach made during a stall
// time to get one. A rex install takes well under it, unless it waits its turn
// behind other features' apt work, and then the terminal runs on the shim.
const featureWait = time.Minute

// sessionWait bounds how long a run waits for the control connection to
// come up once the feature is ready.
const sessionWait = 10 * time.Second

// Ready reports whether a new terminal run goes to rex: the box asked for
// rex, its feature is ready, and the agent holds a session in it. It does not
// wait for a feature still provisioning: a terminal's launch waits for it
// first, on its caller's context (AwaitFeature), and one that finds it still
// provisioning here runs on the shim.
func (r *Runtime) Ready(ctx context.Context) bool {
	if wanted, _ := r.wanted(); !wanted {
		return false
	}
	if state, _ := r.cfg.Feature(); state != provisionspec.StateReady {
		return false
	}
	waitCtx, cancel := context.WithTimeout(ctx, sessionWait)
	defer cancel()
	_, err := r.awaitSession(waitCtx)
	return err == nil
}

// AwaitFeature waits, within ctx, for the box's rex feature while it is
// still being provisioned, so that a box that asked for rex has its terminals
// there rather than on the shim while rex installs. It is nil once the
// feature is settled, failed included, or Config.FeatureWait has passed since
// the first wait began (the terminal then runs on the shim), and for a box
// that did not ask for rex; otherwise ctx's error.
func (r *Runtime) AwaitFeature(ctx context.Context) error {
	wanted, settled := r.wanted()
	if !wanted || settled || r.cfg.AwaitFeature == nil {
		return nil
	}
	r.mu.Lock()
	if r.featureBy.IsZero() {
		r.featureBy = time.Now().Add(r.cfg.FeatureWait)
	}
	by := r.featureBy
	r.mu.Unlock()
	waitCtx, cancel := context.WithDeadline(ctx, by)
	defer cancel()
	if err := r.cfg.AwaitFeature(waitCtx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("rex feature is not ready; terminals use the exec shim", "error", err)
	}
	return nil
}

// awaitSession is the session, once there is one.
func (r *Runtime) awaitSession(ctx context.Context) (*session, error) {
	for {
		r.mu.Lock()
		current, up := r.current, r.up
		r.mu.Unlock()
		if current != nil {
			return current, nil
		}
		select {
		case <-up:
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ErrNotUp, ctx.Err())
		}
	}
}

// Run brings the runtime up once the box's rex feature is ready, and keeps
// its control connection and session up until ctx ends. A box that did not
// ask for rex returns at once. One whose rex-server already answers comes up
// at once: an agent restarted under live runs provisions again, and those
// runs are read and typed into meanwhile. A new run still goes to rex only
// once the feature reads ready (Ready).
func (r *Runtime) Run(ctx context.Context) {
	if !r.answering(ctx) && !r.awaitFeatureReady(ctx) {
		return
	}
	listener, err := listenLaunch(ctx, r.cfg.LaunchSocket)
	if err != nil {
		slog.Error("listen for rex launchers; terminals stay on the exec shim", "socket", r.cfg.LaunchSocket, "error", err)
		return
	}
	defer func() { _ = listener.Close() }()
	go r.serveLaunch(ctx, listener)
	r.keepSession(ctx)
}

// answering reports whether the box asked for rex and its rex-server already
// accepts a connection: one that a run may be live in.
func (r *Runtime) answering(ctx context.Context) bool {
	if wanted, _ := r.wanted(); !wanted {
		return false
	}
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "unix", r.cfg.Socket)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// awaitFeatureReady waits for the box's rex feature to be ready: through
// provisioning, and, should it fail, through each reprovision until one
// makes it ready (`discobox-provision retry`). It is false once the box does
// not want rex, or ctx ends.
func (r *Runtime) awaitFeatureReady(ctx context.Context) bool {
	for {
		var reprovisioned <-chan struct{}
		if r.cfg.Reprovisioned != nil {
			reprovisioned = r.cfg.Reprovisioned()
		}
		wanted, settled := r.wanted()
		if !wanted {
			return false
		}
		if !settled && r.cfg.AwaitFeature != nil {
			if err := r.cfg.AwaitFeature(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("rex feature did not provision; terminals stay on the exec shim until it does", "error", err)
			}
		}
		if state, _ := r.cfg.Feature(); state == provisionspec.StateReady {
			return true
		}
		if reprovisioned == nil {
			return false
		}
		select {
		case <-reprovisioned:
		case <-ctx.Done():
			return false
		}
	}
}

// reconnectDelay paces dialing rex again after it went away or refused.
const reconnectDelay = time.Second

// keepSession holds the control connection and the box's session, dialing
// again whenever rex goes away. rex runs with restore off, so a restarted
// rex has no session and no block: the runs it held have ended, and their
// launchers record that (ADR 26-12-08-817 §3).
func (r *Runtime) keepSession(ctx context.Context) {
	for ctx.Err() == nil {
		current, err := r.openSession(ctx)
		if err != nil {
			slog.Debug("rex session", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(reconnectDelay):
			}
			continue
		}
		r.mu.Lock()
		r.current = current
		close(r.up)
		r.mu.Unlock()
		r.sweep(ctx, current)
		select {
		case <-ctx.Done():
			current.ctl.close()
		case <-current.ctl.done:
			slog.Warn("rex control connection ended", "error", current.ctl.err)
		}
		r.mu.Lock()
		r.current = nil
		r.up = make(chan struct{})
		r.mu.Unlock()
	}
}

// openSession dials rex and attaches to the box's session, creating it if
// rex has none. There is one: nothing but the agent creates a session.
func (r *Runtime) openSession(ctx context.Context) (*session, error) {
	ctl, err := dialControl(ctx, r.cfg.Socket, r.dispatch)
	if err != nil {
		return nil, err
	}
	var list struct {
		Sessions []struct {
			ID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := ctl.call(ctx, "session.list", nil, &list); err != nil {
		ctl.close()
		return nil, err
	}
	var id string
	if len(list.Sessions) > 0 {
		id = list.Sessions[0].ID
	} else {
		var created struct {
			ID string `json:"session_id"`
		}
		label := r.cfg.Label
		if label == "" {
			label = "discobox"
		}
		if err := ctl.call(ctx, "session.create", map[string]any{"label": truncate(label, 128)}, &created); err != nil {
			ctl.close()
			return nil, err
		}
		id = created.ID
	}
	if err := ctl.call(ctx, "session.attach", map[string]any{"session_id": id}, nil); err != nil {
		ctl.close()
		return nil, err
	}
	return &session{ctl: ctl, id: id}, nil
}

// sweep closes the blocks of the session no run claims: one opened by a
// launch the agent did not live to finish.
func (r *Runtime) sweep(ctx context.Context, current *session) {
	if r.cfg.Claimed == nil {
		return
	}
	blocks, err := current.ctl.listBlocks(ctx, current.id)
	if err != nil {
		slog.Warn("list rex blocks", "error", err)
		return
	}
	for _, block := range blocks {
		if r.cfg.Claimed(block.Label) {
			continue
		}
		if err := current.ctl.closeBlock(ctx, current.id, block.ID); err != nil {
			slog.Warn("close an unclaimed rex block", "block", block.ID, "label", block.Label, "error", err)
		}
	}
}

// dispatch hands a block event to the run it is about.
func (r *Runtime) dispatch(event Event) {
	r.mu.Lock()
	var run *Run
	for _, candidate := range r.runs {
		if candidate.block == event.BlockID {
			run = candidate
			break
		}
	}
	r.mu.Unlock()
	if run != nil {
		run.event(event)
	}
}

// launchTimeout bounds a launch: the block opening, its launcher reporting,
// adoption, and the program starting. The line editor's wait is bounded on
// its own by the launcher.
const launchTimeout = 30 * time.Second

// LaunchRequest is one run to launch in a new block.
type LaunchRequest struct {
	Spec LaunchSpec
	// Label names the block and its window: the run's unit, which is how a
	// block is known to be a run's (Config.Claimed).
	Label      string
	Rows, Cols uint16
}

// Launched is a launch's outcome. A program that could not be run is not an
// error: it is reported here, as the exit a shell gives it.
type Launched struct {
	BlockID     string
	Started     *LaunchStarted
	NotRunnable *int64
	// Error says why a program could not be run.
	Error string
	// LineEditor is whether the program took its terminal for a line editor
	// in time, when the spec asked.
	LineEditor bool
	// Release lets the launcher record the run's end. Call it once the run's
	// start is recorded: until then a program that ends at once cannot have
	// its end overwritten by its start. Launch releases a launch it fails.
	Release func()
}

// Launch opens a block for a run, and returns once its launcher has started
// the program in the run's scope and, when asked, the line editor is ready.
// A launch that fails closes the block it opened.
func (r *Runtime) Launch(ctx context.Context, req LaunchRequest) (Launched, error) {
	ctx, cancel := context.WithTimeout(ctx, launchTimeout)
	defer cancel()
	current, err := r.awaitSession(ctx)
	if err != nil {
		return Launched{}, err
	}
	p := &pending{spec: req.Spec, blockReady: make(chan struct{}), result: make(chan launchResult, 1), released: make(chan struct{})}
	release := sync.OnceFunc(func() { close(p.released) })
	r.mu.Lock()
	if _, busy := r.pending[req.Spec.ExecID]; busy {
		r.mu.Unlock()
		return Launched{}, fmt.Errorf("exec %s is already being launched", req.Spec.ExecID)
	}
	r.pending[req.Spec.ExecID] = p
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, req.Spec.ExecID)
		r.mu.Unlock()
	}()

	// A block an earlier launch of this run left, by an agent that did not
	// live to record it, is closed first: never two blocks for one run.
	if err := current.ctl.closeLabelled(ctx, current.id, req.Label); err != nil {
		return Launched{}, fmt.Errorf("close the run's earlier rex block: %w", err)
	}
	command := []string{r.cfg.Launcher, LauncherCommand, r.cfg.LaunchSocket, req.Spec.ExecID}
	block, err := current.ctl.openTerminal(ctx, current.id, req.Label, command, req.Rows, req.Cols)
	if err != nil {
		return Launched{}, fmt.Errorf("open the run's rex block: %w", err)
	}
	r.mu.Lock()
	p.block = block
	r.mu.Unlock()
	// Before the launcher is answered, and so before the program starts.
	r.serveAwaiting(ctx, current, req.Label, block)
	close(p.blockReady)
	fail := func(err error) (Launched, error) {
		release()
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		defer cancel()
		_ = current.ctl.closeBlock(closeCtx, current.id, block)
		return Launched{}, err
	}
	var result launchResult
	select {
	case result = <-p.result:
	case <-ctx.Done():
		return fail(fmt.Errorf("the run's launcher did not report: %w", ctx.Err()))
	}
	if result.err != nil {
		return fail(result.err)
	}
	launched := Launched{BlockID: block, Started: result.report.Started, NotRunnable: result.report.NotRunnable, Error: result.report.Error, Release: release}
	if launched.Started == nil && launched.NotRunnable == nil {
		return fail(fmt.Errorf("launch the run: %s", result.report.Error))
	}
	if result.editor != nil {
		launched.LineEditor = *result.editor
	}
	// A new run of the unit, whatever became of an earlier one. One whose
	// program could not run ended as it launched: all there is of it is
	// what it printed saying why, and it was never sent input.
	r.mu.Lock()
	delete(r.retired, req.Spec.Unit)
	if launched.Started == nil {
		r.retired[req.Spec.Unit] = retiredRun{known: true}
	}
	r.mu.Unlock()
	if launched.Started != nil {
		_, _ = r.track(req.Spec.Unit, block, req.Spec.SocketPath, int(launched.Started.PID))
	}
	return launched, nil
}

// launchConnTimeout bounds each step of the launch protocol on the agent's
// side but the program's start, which launchTimeout bounds.
const launchConnTimeout = 10 * time.Second

func listenLaunch(ctx context.Context, path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

func (r *Runtime) serveLaunch(ctx context.Context, listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				slog.Warn("accept a rex launcher", "error", err)
			}
			return
		}
		go r.handleLaunch(ctx, conn)
	}
}

// handleLaunch takes one launcher through the protocol (launchproto.go).
func (r *Runtime) handleLaunch(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := NewLineReader(conn)
	_ = conn.SetDeadline(time.Now().Add(launchConnTimeout))
	var hello LaunchHello
	if err := reader.Read(&hello); err != nil {
		slog.Warn("read a rex launcher's hello", "error", err)
		return
	}
	r.mu.Lock()
	p := r.pending[hello.ExecID]
	r.mu.Unlock()
	if p == nil {
		_ = WriteLine(conn, LaunchReport{Error: "no launch of exec " + hello.ExecID + " is waiting"})
		slog.Warn("a rex launcher named an exec nothing is launching", "execID", hello.ExecID)
		return
	}
	report := func(result launchResult) {
		select {
		case p.result <- result:
		default:
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, launchConnTimeout)
	defer cancel()
	select {
	case <-p.blockReady:
	case <-waitCtx.Done():
		report(launchResult{err: errors.New("the run's block did not open")})
		return
	}
	spec, err := r.admit(waitCtx, conn, p)
	if err != nil {
		_ = WriteLine(conn, LaunchReport{Error: err.Error()})
		report(launchResult{err: err})
		return
	}
	if err := WriteLine(conn, spec); err != nil {
		report(launchResult{err: fmt.Errorf("send the launch spec: %w", err)})
		return
	}
	_ = conn.SetDeadline(time.Now().Add(launchTimeout))
	var started LaunchReport
	if err := reader.Read(&started); err != nil {
		report(launchResult{err: fmt.Errorf("read the launcher's report: %w", err)})
		return
	}
	result := launchResult{report: started}
	if started.Started != nil && spec.WaitLineEditor {
		var editor LaunchReport
		if err := reader.Read(&editor); err == nil && editor.LineEditor != nil {
			result.editor = editor.LineEditor
		}
	}
	report(result)
	// The connection closing is what lets the launcher record the run's end.
	select {
	case <-p.released:
	case <-time.After(launchTimeout):
	}
}

// admit checks a launcher is the program of the block its launch opened, and
// in rex's control group, then adopts it into the run's scope and names its
// block for the data stream it opens. Only rex starts a launcher this admits:
// anything else that can open the socket is root already.
func (r *Runtime) admit(ctx context.Context, conn net.Conn, p *pending) (LaunchSpec, error) {
	pid, err := peerPID(conn)
	if err != nil {
		return LaunchSpec{}, fmt.Errorf("identify the launcher: %w", err)
	}
	current, err := r.awaitSession(ctx)
	if err != nil {
		return LaunchSpec{}, err
	}
	if !r.cfg.InRexGroup(pid) {
		return LaunchSpec{}, fmt.Errorf("launcher pid %d is not rex-server's", pid)
	}
	r.mu.Lock()
	block := p.block
	r.mu.Unlock()
	child, err := current.ctl.childPID(ctx, current.id, block)
	if err != nil {
		return LaunchSpec{}, fmt.Errorf("read the block's program: %w", err)
	}
	if child != pid {
		return LaunchSpec{}, fmt.Errorf("launcher pid %d is not the program of block %s (%d)", pid, block, child)
	}
	if err := r.cfg.Adopt(ctx, p.spec.Unit, pid); err != nil {
		return LaunchSpec{}, fmt.Errorf("adopt the launcher into %s: %w", p.spec.Unit, err)
	}
	spec := p.spec
	spec.RexSocket, spec.RexSession, spec.RexBlock = r.cfg.Socket, current.id, block
	return spec, nil
}

// CloseBlock closes a run's block, after linger: what a program printed as
// it ended stays readable that long, as the shim kept its screen for late
// readers. It forgets the run's live state at once.
func (r *Runtime) CloseBlock(unit, block string, linger time.Duration) {
	r.mu.Lock()
	run := r.runs[unit]
	delete(r.runs, unit)
	// A run retired before, or one that never ran, keeps what was kept of
	// it: forgetting it again knows no more.
	kept := r.retired[unit]
	if run != nil {
		run.mu.Lock()
		kept = retiredRun{known: true, title: run.title, outputAt: run.outputAt, sentAt: run.sentAt}
		run.mu.Unlock()
	}
	r.retired[unit] = kept
	r.mu.Unlock()
	if run != nil {
		run.close()
	}
	if block == "" {
		return
	}
	closeNow := func() {
		// A rex that is not up has no block left to close.
		current, err := r.connected()
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		if err := current.ctl.closeBlock(ctx, current.id, block); err != nil {
			slog.Warn("close a rex block", "block", block, "unit", unit, "error", err)
		}
	}
	if linger <= 0 {
		closeNow()
		return
	}
	time.AfterFunc(linger, closeNow)
}

// connected is the session when there is one, without waiting.
func (r *Runtime) connected() (*session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return nil, ErrNotUp
	}
	return r.current, nil
}
