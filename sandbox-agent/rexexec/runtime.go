package rexexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// ServerSocket is where the box's rex-server listens: a socket private to the
// user it runs as and root (ADR 26-12-12-338 §1).
const ServerSocket = "/run/discobox/rex/server.sock"

// FeatureName is the provisioning feature that installs and runs rex.
const FeatureName = "rex"

// The services rex-server runs as. Unit is the run user's, which the agent
// starts; RootUnit is the one of before, which a box running across an
// upgrade keeps until it starts again (ADR 26-12-12-338 §7).
const (
	Unit     = "discobox-rex-user.service"
	RootUnit = "discobox-rex.service"
)

// InstancePath is where the agent keeps the instance it last finished a hold
// for: under /run, so a box's start has none.
const InstancePath = "/run/discobox/rex-instance"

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
	// Keep starts a run's keeper, and returns once it holds the run (ADR
	// 26-12-12-338 §2).
	Keep func(context.Context, KeeperSpec) error
	// Runs is what the exec manager knows of rex runs. Nil claims every block
	// and records nothing.
	Runs Runs
	// Unit controls the box's rex unit. Nil is a rex the agent does not run:
	// a root rex left across an upgrade, whose session is taken as it is.
	Unit UnitControl
	// Prepare waits for the box to be ready for a terminal and writes what
	// the unit is to run as, before the unit is started.
	Prepare func(context.Context) (Plan, error)
	// Sessions keeps the ID of the session the agent created.
	Sessions SessionStore
	// InstancePath is where the finished instance is kept; empty is
	// InstancePath.
	InstancePath string
	// InRexGroup reports whether a pid is in rex-server's control group, and
	// InUnit whether it is in a unit's. Nil reads /proc.
	InRexGroup func(pid int) bool
	InUnit     func(pid int, unit string) bool
	// Identity is who a process runs as. Nil reads /proc.
	Identity func(pid int) (uid, gid uint32, groups []uint32, err error)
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

	// held closes when the hold on new terminals is released; nil while there
	// is none. disabled sends every new run to the shim.
	held     chan struct{}
	disabled bool
	planned  Plan
	// window is the restore under way, and moved closes, and is replaced,
	// whenever it moves.
	window *takeoverWindow
	moved  chan struct{}
	// opening is held for reading while a block is opened and claimed, and
	// for writing by a sweep.
	opening sync.RWMutex
	// resumes orders reads of resume records.
	resumes sync.Mutex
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
}

type launchResult struct {
	report LaunchReport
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
	if cfg.InstancePath == "" {
		cfg.InstancePath = InstancePath
	}
	if cfg.InUnit == nil {
		cfg.InUnit = func(pid int, unit string) bool { return inUnitGroup(unit)(pid) }
	}
	if cfg.Identity == nil {
		cfg.Identity = processUser
	}
	if cfg.InRexGroup == nil {
		unit := RootUnit
		if cfg.Unit != nil {
			unit = Unit
		}
		cfg.InRexGroup = inUnitGroup(unit)
	}
	r := &Runtime{cfg: cfg, up: make(chan struct{}), moved: make(chan struct{}), pending: map[string]*pending{}, runs: map[string]*Run{}, awaiting: map[string][]chan DataBlock{}, retired: map[string]retiredRun{}}
	// From the box's start: nothing starts a terminal before rex has restored
	// it, or the box is found to run no rex that restores.
	if cfg.Unit != nil {
		if wanted, _ := r.wanted(); wanted {
			r.hold()
		}
	}
	return r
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

// Accepts reports whether a new terminal run as uid, gid and groups goes to
// rex: the box asked for rex, its feature is ready, the agent holds a session
// in it, and rex runs as that user with those groups (ADR 26-12-12-338 §1).
// It waits for the hold to be released, and does not wait for a feature still
// provisioning: a terminal's launch waits for that first, on its caller's
// context (AwaitFeature), and one that finds it still provisioning here runs
// on the shim.
func (r *Runtime) Accepts(ctx context.Context, uid, gid uint32, groups []uint32) bool {
	if wanted, _ := r.wanted(); !wanted {
		return false
	}
	if state, _ := r.cfg.Feature(); state != provisionspec.StateReady && !r.live() {
		return false
	}
	if err := r.AwaitRelease(ctx); err != nil {
		return false
	}
	if state, _ := r.cfg.Feature(); state != provisionspec.StateReady {
		return false
	}
	r.mu.Lock()
	disabled := r.disabled
	r.mu.Unlock()
	if disabled {
		return false
	}
	waitCtx, cancel := context.WithTimeout(ctx, sessionWait)
	defer cancel()
	if _, err := r.awaitSession(waitCtx); err != nil {
		return false
	}
	// Who rex runs as is read before there is a session in it, so it is
	// compared only once there is one: with restore off nothing else holds a
	// start until then.
	return r.cfg.Unit == nil || r.plan().SameUser(uid, gid, groups)
}

// serving reports whether rex serves the box's Rex routes.
func (r *Runtime) serving(ctx context.Context) bool {
	if wanted, _ := r.wanted(); !wanted {
		return false
	}
	if state, _ := r.cfg.Feature(); state != provisionspec.StateReady {
		return false
	}
	r.mu.Lock()
	disabled := r.disabled
	r.mu.Unlock()
	if disabled {
		return false
	}
	waitCtx, cancel := context.WithTimeout(ctx, sessionWait)
	defer cancel()
	_, err := r.awaitSession(waitCtx)
	return err == nil
}

// live reports whether the agent holds a session in rex.
func (r *Runtime) live() bool {
	_, err := r.connected()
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

// Bind gives the runtime the exec manager's side of its runs, which is made
// after it. Call it before Run.
func (r *Runtime) Bind(runs Runs) { r.cfg.Runs = runs }

// Run brings the runtime up once the box's rex feature is ready, and keeps
// its control connection and session up until ctx ends. A box that did not
// ask for rex returns at once.
//
// A rex the agent runs is started once the box is ready for a terminal
// (Config.Prepare). One it does not run, that already answers, comes up at
// once: an agent restarted under live runs provisions again, and those runs
// are read and typed into meanwhile. A new run still goes to rex only once
// the feature reads ready (Accepts).
func (r *Runtime) Run(ctx context.Context) {
	if r.cfg.Unit != nil {
		r.runUnit(ctx)
		return
	}
	r.release()
	if !r.answering(ctx) && !r.awaitFeatureReady(ctx) {
		return
	}
	listener, err := listenLaunch(ctx, r.cfg.LaunchSocket, 0, 0)
	if err != nil {
		slog.Error("listen for rex launchers; terminals stay on the exec shim", "socket", r.cfg.LaunchSocket, "error", err)
		return
	}
	defer func() { _ = listener.Close() }()
	go r.serveLaunch(ctx, listener)
	r.keepSession(ctx)
}

// resumable is what the agent kept of a rex that is still the instance it
// finished restoring: one an agent restarted under it takes up at once, with
// nothing to prepare again, so its live runs are read and typed into while
// the box provisions.
func (r *Runtime) resumable(ctx context.Context) (Plan, bool) {
	kept := r.kept()
	if wanted, _ := r.wanted(); !wanted || kept.Instance == "" {
		return Plan{}, false
	}
	state, err := r.cfg.Unit.State(ctx)
	return kept.Plan, err == nil && state.Instance == kept.Instance
}

func (r *Runtime) runUnit(ctx context.Context) {
	plan, resume := r.resumable(ctx)
	if !resume && !r.awaitFeatureReady(ctx) {
		r.disable()
		return
	}
	for !resume {
		var reprovisioned <-chan struct{}
		if r.cfg.Reprovisioned != nil {
			reprovisioned = r.cfg.Reprovisioned()
		}
		var err error
		if plan, err = r.cfg.Prepare(ctx); err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		slog.Warn("the box is not ready for rex; terminals use the exec shim", "error", err)
		r.disable()
		select {
		case <-reprovisioned:
		case <-ctx.Done():
			return
		}
	}
	listener, err := listenLaunch(ctx, r.cfg.LaunchSocket, int(plan.UID), int(plan.GID))
	if err != nil {
		slog.Error("listen for rex launchers; terminals stay on the exec shim", "socket", r.cfg.LaunchSocket, "error", err)
		r.disable()
		return
	}
	defer func() { _ = listener.Close() }()
	go r.serveLaunch(ctx, listener)
	r.mu.Lock()
	r.planned, r.disabled = plan, false
	r.mu.Unlock()
	// A box whose rex has restore off has no hold (ADR 26-12-12-338 §3).
	if !plan.Restore {
		r.release()
	}
	r.keepUnit(ctx)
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
		// Nothing is restored into a box whose rex did not provision.
		r.release()
		select {
		case <-reprovisioned:
		case <-ctx.Done():
			return false
		}
	}
}

// reconnectDelay paces dialing rex again after it went away or refused.
const reconnectDelay = time.Second

// keepSession holds the control connection and session of a rex the agent
// does not run, dialing again whenever it goes away. That rex runs with
// restore off, so a restarted one has no session and no block: the runs it
// held have ended, and what held them records that (ADR 26-12-08-817 §3).
func (r *Runtime) keepSession(ctx context.Context) {
	for ctx.Err() == nil {
		current, err := r.openSession(ctx, 0)
		if err != nil {
			slog.Debug("rex session", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(reconnectDelay):
			}
			continue
		}
		r.setSession(current)
		r.sweep(ctx, current)
		select {
		case <-ctx.Done():
			current.ctl.close()
		case <-current.ctl.done:
			slog.Warn("rex control connection ended", "error", current.ctl.err)
		}
		r.setSession(nil)
	}
}

type sessionEntry struct {
	ID string `json:"session_id"`
}

type sessionList struct {
	Sessions []sessionEntry `json:"sessions"`
}

// openSession dials rex and attaches to the box's session, creating it if it
// is not there. A rex the agent runs can hold sessions others made, so only
// the one the agent stored is taken up.
//
// The socket's directory is the run user's, so main, when set, is the only
// process taken for rex: rex-server.
func (r *Runtime) openSession(ctx context.Context, main int) (*session, error) {
	ctl, err := dialControlFrom(ctx, r.cfg.Socket, main, r.dispatch)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*session, error) {
		ctl.close()
		return nil, err
	}
	var list sessionList
	if err := ctl.call(ctx, "session.list", nil, &list); err != nil {
		return fail(err)
	}
	var stored string
	if r.cfg.Sessions != nil {
		if stored, err = r.cfg.Sessions.RexSession(ctx); err != nil {
			return fail(err)
		}
	}
	var id string
	switch {
	case stored != "" && slices.ContainsFunc(list.Sessions, func(s sessionEntry) bool { return s.ID == stored }):
		id = stored
	case r.cfg.Unit == nil && len(list.Sessions) > 0:
		id = list.Sessions[0].ID
	default:
		var created sessionEntry
		label := r.cfg.Label
		if label == "" {
			label = "discobox"
		}
		if err := ctl.call(ctx, "session.create", map[string]any{"label": truncate(label, 128)}, &created); err != nil {
			return fail(err)
		}
		id = created.ID
		if r.cfg.Sessions != nil {
			if err := r.cfg.Sessions.SetRexSession(ctx, id); err != nil {
				return fail(err)
			}
		}
	}
	if err := ctl.call(ctx, "session.attach", map[string]any{"session_id": id}, nil); err != nil {
		return fail(err)
	}
	return &session{ctl: ctl, id: id}, nil
}

// dispatch hands a block event to the run it is about.
func (r *Runtime) dispatch(event Event) {
	if event.Name == "program_resume_changed" && r.cfg.Runs != nil {
		// Not on the reading goroutine: the read is a call it has to answer.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
			defer cancel()
			current, err := r.awaitSession(ctx)
			if err != nil {
				return
			}
			r.readResume(ctx, current, event.BlockID)
		}()
		return
	}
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
// adoption, its keeper starting, and the program starting. The line editor's
// wait is bounded on its own by the keeper.
const launchTimeout = 30 * time.Second

// LaunchRequest is one run to launch in a new block.
type LaunchRequest struct {
	Spec LaunchSpec
	// Label names the block and its window: the run's unit.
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
	// Recorded gives up the launch's claim on the block. Call it once the
	// run's record holds the block, or the block is closed: until then the
	// sweep leaves it to the launch.
	Recorded func()
}

// Launch opens a block for a run, and returns once its launcher has become
// the program, in the run's scope and held by its keeper, and, when asked,
// the line editor is ready. It waits for a hold to be released first. A
// launch that fails closes the block it opened.
func (r *Runtime) Launch(ctx context.Context, req LaunchRequest) (Launched, error) {
	if err := r.AwaitRelease(ctx); err != nil {
		return Launched{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, launchTimeout)
	defer cancel()
	current, err := r.awaitSession(ctx)
	if err != nil {
		return Launched{}, err
	}
	p := &pending{spec: req.Spec, blockReady: make(chan struct{}), result: make(chan launchResult, 1)}
	r.mu.Lock()
	if _, busy := r.pending[req.Spec.ExecID]; busy {
		r.mu.Unlock()
		return Launched{}, fmt.Errorf("exec %s is already being launched", req.Spec.ExecID)
	}
	r.pending[req.Spec.ExecID] = p
	r.mu.Unlock()
	release := func() {
		r.mu.Lock()
		delete(r.pending, req.Spec.ExecID)
		r.mu.Unlock()
	}
	launchedOK := false
	defer func() {
		if !launchedOK {
			release()
		}
	}()

	// A block an earlier launch of this run left, by an agent that did not
	// live to record it, is closed first: never two blocks for one run.
	if err := current.ctl.closeLabelled(ctx, current.id, req.Label); err != nil {
		return Launched{}, fmt.Errorf("close the run's earlier rex block: %w", err)
	}
	command := []string{r.cfg.Launcher, LauncherCommand, r.cfg.LaunchSocket, req.Spec.ExecID}
	r.opening.RLock()
	block, err := current.ctl.openTerminal(ctx, current.id, req.Label, command, map[string]string{"DISCOBOX_EXEC_ID": req.Spec.ExecID}, req.Rows, req.Cols)
	if err != nil {
		r.opening.RUnlock()
		return Launched{}, fmt.Errorf("open the run's rex block: %w", err)
	}
	r.mu.Lock()
	p.block = block
	r.mu.Unlock()
	r.opening.RUnlock()
	// Before the launcher is answered, and so before the program starts.
	r.serveAwaiting(ctx, current, req.Label, block)
	close(p.blockReady)
	fail := func(err error) (Launched, error) {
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
	launched := Launched{BlockID: block, Started: result.report.Started, NotRunnable: result.report.NotRunnable, Error: result.report.Error}
	if launched.Started == nil && launched.NotRunnable == nil {
		return fail(fmt.Errorf("launch the run: %s", result.report.Error))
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
		if req.Spec.WaitLineEditor {
			launched.LineEditor = lineEditor(ctx, req.Spec.SocketPath)
		}
	}
	launchedOK, launched.Recorded = true, release
	return launched, nil
}

// launchConnTimeout bounds each step of the launch protocol on the agent's
// side but the program's start, which launchTimeout bounds.
const launchConnTimeout = 10 * time.Second

// lineEditor asks a run's keeper whether the program reads its terminal with
// a line editor yet, which it waits a moment for.
func lineEditor(ctx context.Context, socket string) bool {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := WriteLine(conn, RunRequest{LineEditor: true}); err != nil {
		return false
	}
	reader := NewLineReader(conn)
	for {
		var update WatchUpdate
		if err := reader.Read(&update); err != nil || update.Exited {
			return false
		}
		if update.LineEditor != nil {
			return *update.LineEditor
		}
	}
}

// listenLaunch listens on the launch socket, which root and uid can open.
func listenLaunch(ctx context.Context, path string, uid, gid int) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	err = os.Chmod(path, 0o600)
	if err == nil && uid != 0 {
		err = os.Chown(path, uid, gid)
	}
	if err != nil {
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

// handleLaunch takes one caller of the launch socket through the protocol
// (launchproto.go).
func (r *Runtime) handleLaunch(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := NewLineReader(conn)
	_ = conn.SetDeadline(time.Now().Add(launchConnTimeout))
	var hello LaunchHello
	if err := reader.Read(&hello); err != nil {
		slog.Warn("read a rex launcher's hello", "error", err)
		return
	}
	switch {
	case hello.Role == "":
	case r.cfg.Runs == nil:
		_ = WriteLine(conn, Ack{Error: "nothing keeps runs"})
		return
	case hello.Role == HelloTakeover:
		_ = conn.SetDeadline(time.Now().Add(listWait + confirmWait))
		r.handleTakeover(ctx, conn, hello)
		return
	case hello.Role == HelloConfirm:
		_ = conn.SetDeadline(time.Now().Add(confirmWait))
		r.handleConfirm(ctx, conn, hello)
		return
	case hello.Role == HelloStarted:
		r.handleStarted(ctx, conn, hello)
		return
	default:
		_ = WriteLine(conn, Ack{Error: "unknown caller"})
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
	waitCtx, cancel := context.WithTimeout(ctx, launchTimeout)
	defer cancel()
	select {
	case <-p.blockReady:
	case <-waitCtx.Done():
		report(launchResult{err: errors.New("the run's block did not open")})
		return
	}
	_ = conn.SetDeadline(time.Now().Add(launchTimeout))
	spec, pid, err := r.admit(waitCtx, conn, p)
	if err != nil {
		_ = WriteLine(conn, LaunchReport{Error: err.Error()})
		report(launchResult{err: err})
		return
	}
	if err := WriteLine(conn, spec); err != nil {
		report(launchResult{err: fmt.Errorf("send the launch spec: %w", err)})
		return
	}
	var started LaunchReport
	if err := reader.Read(&started); err != nil {
		report(launchResult{err: fmt.Errorf("read the launcher's report: %w", err)})
		return
	}
	if started.Started != nil {
		// The kernel's word for who started, not the caller's.
		started.Started.PID, started.Started.Identity = int64(pid), ""
		// The connection closes as the launcher becomes the program. Anything
		// more on it says it did not.
		var failed LaunchReport
		switch err := reader.Read(&failed); {
		case errors.Is(err, io.EOF):
		case err != nil:
			report(launchResult{err: fmt.Errorf("wait for the program to start: %w", err)})
			return
		default:
			// Only why it did not: who started is the kernel's word, above.
			failed.Started = nil
			started = failed
		}
	}
	report(launchResult{report: started})
}

// admit checks a launcher is the program of the block its launch opened, and
// in rex's control group, then adopts it into the run's scope and starts the
// run's keeper. The socket is the run user's too, so both are read from the
// kernel and /proc, never from what the caller says.
func (r *Runtime) admit(ctx context.Context, conn net.Conn, p *pending) (LaunchSpec, int, error) {
	pid, err := peerPID(conn)
	if err != nil {
		return LaunchSpec{}, 0, fmt.Errorf("identify the launcher: %w", err)
	}
	current, err := r.awaitSession(ctx)
	if err != nil {
		return LaunchSpec{}, 0, err
	}
	if !r.cfg.InRexGroup(pid) {
		return LaunchSpec{}, 0, fmt.Errorf("launcher pid %d is not rex-server's", pid)
	}
	r.mu.Lock()
	block := p.block
	r.mu.Unlock()
	child, err := current.ctl.childPID(ctx, current.id, block)
	if err != nil {
		return LaunchSpec{}, 0, fmt.Errorf("read the block's program: %w", err)
	}
	if child != pid {
		return LaunchSpec{}, 0, fmt.Errorf("launcher pid %d is not the program of block %s (%d)", pid, block, child)
	}
	if err := r.cfg.Adopt(ctx, p.spec.Unit, pid); err != nil {
		return LaunchSpec{}, 0, fmt.Errorf("adopt the launcher into %s: %w", p.spec.Unit, err)
	}
	spec := p.spec
	spec.RexSocket, spec.RexSession, spec.RexBlock = r.cfg.Socket, current.id, block
	if r.cfg.Keep != nil {
		if err := r.cfg.Keep(ctx, KeeperSpec{
			ExecID: spec.ExecID, Unit: spec.Unit, PID: pid,
			RuntimePath: spec.RuntimePath, DatabasePath: spec.DatabasePath, SocketPath: spec.SocketPath, LogPath: spec.LogPath,
			RexSocket: spec.RexSocket, RexSession: spec.RexSession, RexBlock: spec.RexBlock,
		}); err != nil {
			return LaunchSpec{}, 0, fmt.Errorf("start the run's keeper: %w", err)
		}
	}
	return spec, pid, nil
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
	// What is true now need not be then: a restore takes a lost run's block
	// back, under the next run of the exec (ADR 26-12-12-338 §3). What a run
	// holds by then, or a restore in progress may, is left to the sweep.
	time.AfterFunc(linger, func() {
		if r.cfg.Runs != nil && (r.holding() || r.cfg.Runs.Claimed(block)) {
			return
		}
		closeNow()
	})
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
