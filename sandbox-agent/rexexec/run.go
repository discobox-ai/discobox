package rexexec

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// Run is one rex run's live state in the agent (ADR 26-12-08-817 §5): what
// a shim held for its run and reported on each status read, here gathered
// from rex's events and the keeper's watch.
type Run struct {
	rt     *Runtime
	unit   string
	block  string
	socket string
	pid    int

	mu sync.Mutex
	// title is the window title, as rex last reported it.
	title  string
	status programstatus.Set
	// outputAt is when the program last wrote output (the keeper's),
	// inputAt when the agent last wrote input, sentAt when the input route
	// did (shimruntime.ScreenText.SentAt), and accessAt when a client last
	// acted on the run.
	outputAt, inputAt, sentAt, accessAt time.Time
	// The screen's change, as the shim's emulator dated it (ADR 0124): a
	// burst of output is compared once it pauses, and no more often than
	// compareSpacing.
	changedAt, comparedAt time.Time
	// burstAt is when the output not yet compared began.
	burstAt      time.Time
	textSum      uint64
	compareTimer *time.Timer
	// activity closes, and is replaced, whenever output, input or a status
	// report arrives: what a wait wakes on.
	activity chan struct{}
	// exited closes once the program has exited and its output is recorded:
	// the keeper's watch has ended.
	exited     chan struct{}
	exitedOnce sync.Once
	closed     chan struct{}
	closeOnce  sync.Once
}

// compareSpacing bounds how often a run's screen is read to see whether it
// changed. rex has no screen-only read and no screen-changed event (U5), so
// each comparison renders the scrollback with the screen: the idle stop needs
// to know a screen is changing, not each frame.
const compareSpacing = time.Second

// screenBurstGap is how long output pauses before the screen it left is
// compared, as the shim's emulator has it: the end of one frame.
const screenBurstGap = 50 * time.Millisecond

// track starts keeping a run's live state, if it is not kept already. A
// retired run is not taken up again: it has ended.
func (r *Runtime) track(unit, block, socket string, pid int) (*Run, error) {
	r.mu.Lock()
	if run, ok := r.runs[unit]; ok {
		r.mu.Unlock()
		return run, nil
	}
	if _, ok := r.retired[unit]; ok {
		r.mu.Unlock()
		return nil, ErrEnded
	}
	run := &Run{
		rt: r, unit: unit, block: block, socket: socket, pid: pid,
		activity: make(chan struct{}), exited: make(chan struct{}), closed: make(chan struct{}),
	}
	r.runs[unit] = run
	r.mu.Unlock()
	go run.load()
	go run.watch()
	return run, nil
}

// RunRef is what the agent's record says of a rex run.
type RunRef struct {
	Unit   string
	Block  string
	Socket string
	PID    int64
	// Kept is a run with a keeper, which the agent signals itself.
	Kept bool
}

// run is a live run's state, taken up when the agent did not launch it this
// process's life (an agent restart).
func (r *Runtime) run(ref RunRef) (*Run, error) {
	if ref.Block == "" {
		return nil, errors.New("the run has no rex block yet")
	}
	return r.track(ref.Unit, ref.Block, ref.Socket, int(ref.PID))
}

// load reads what rex already holds of the run: what was reported before the
// agent was there to see the events. After an agent restart a run is taken
// up before the session is, so it waits for the session, for as long as the
// run is kept.
func (run *Run) load() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-run.closed:
			cancel()
		case <-ctx.Done():
		}
	}()
	current, err := run.rt.awaitSession(ctx)
	if err != nil {
		return
	}
	// A context of its own name: the goroutine above reads ctx.
	call, cancelCall := context.WithTimeout(ctx, callTimeout)
	defer cancelCall()
	if title, err := current.ctl.title(call, current.id, run.block); err == nil {
		run.mu.Lock()
		if run.title == "" {
			run.title = title
		}
		run.mu.Unlock()
	}
	if records, err := current.ctl.programStatus(call, current.id, run.block); err == nil {
		run.mu.Lock()
		if run.status.Len() == 0 {
			for _, record := range records {
				run.applyLocked(record)
			}
		}
		run.mu.Unlock()
	}
}

// watchRetry paces dialing a run's launcher again after its watch stream
// broke while the launcher may still be there.
const watchRetry = time.Second

// watch follows the keeper's watch stream until the program has exited:
// the stream says so, or the launcher is gone — its socket is not there or
// nothing listens on it, since it serves the stream for as long as the
// program runs. Any other failure to reach it says nothing of the program,
// and the stream is dialed again (an error reaching a run's own process is
// not its end).
func (run *Run) watch() {
	for {
		exited, takeoverFailed, err := run.follow()
		if exited {
			run.markExited()
			if takeoverFailed && run.rt.cfg.Runs != nil {
				run.rt.cfg.Runs.TakeoverFailed(context.Background(), run.block)
			}
			return
		}
		slog.Debug("watch a rex run's launcher", "unit", run.unit, "error", err)
		select {
		case <-run.closed:
			return
		case <-time.After(watchRetry):
		}
	}
}

// follow reads one connection's worth of the keeper's watch stream, and
// reports whether it ended on the program's exit, and whether that was a failed takeover.
func (run *Run) follow() (exited, takeoverFailed bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", run.socket)
	cancel()
	if err != nil {
		return launcherGone(err), false, err
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-run.closed:
		case <-stop:
		}
		_ = conn.Close()
	}()
	reader := NewLineReader(conn)
	for {
		var update WatchUpdate
		if err := reader.Read(&update); err != nil {
			return false, false, err
		}
		if update.OutputAt != nil {
			run.noteOutput(*update.OutputAt)
		}
		if update.Exited {
			return true, update.TakeoverFailed, nil
		}
	}
}

// launcherGone reports whether a failed dial says the launcher is gone: its
// socket removed, or left with nothing listening.
func launcherGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func (run *Run) markExited() {
	run.exitedOnce.Do(func() {
		close(run.exited)
		run.mu.Lock()
		run.signalLocked()
		run.mu.Unlock()
	})
}

// close forgets a run that has ended or is being deleted: CloseBlock is its
// only caller. Its program is over either way, so a wait holding the run
// ends on its exit, as one on a shim does when the shim goes, even when the
// launcher's last watch line never came.
func (run *Run) close() {
	run.markExited()
	run.closeOnce.Do(func() {
		close(run.closed)
		run.mu.Lock()
		if run.compareTimer != nil {
			run.compareTimer.Stop()
		}
		run.mu.Unlock()
	})
}

func (run *Run) signalLocked() {
	close(run.activity)
	run.activity = make(chan struct{})
}

// noteOutput records output, and schedules the screen's comparison for when
// it pauses, or, in a burst that does not pause, once it has run for
// compareSpacing, as the shim compares one at least that often.
func (run *Run) noteOutput(at time.Time) {
	run.mu.Lock()
	defer run.mu.Unlock()
	if !at.After(run.outputAt) {
		return
	}
	run.outputAt = at
	run.signalLocked()
	if run.burstAt.IsZero() {
		run.burstAt = at
	}
	if run.compareTimer != nil {
		if at.Sub(run.burstAt) >= compareSpacing {
			// The comparison already due is left to run, not put off again.
			return
		}
		run.compareTimer.Stop()
	}
	delay := screenBurstGap
	if wait := time.Until(run.comparedAt.Add(compareSpacing)); wait > delay {
		delay = wait
	}
	run.compareTimer = time.AfterFunc(delay, run.compare)
}

// compare reads the screen and dates a change in it to the output that made
// it.
func (run *Run) compare() {
	// Output from here on is a burst of its own, whatever this comparison
	// finds, so a failed one does not leave the next put off for good.
	run.mu.Lock()
	run.burstAt = time.Time{}
	run.compareTimer = nil
	run.mu.Unlock()
	current, err := run.rt.connected()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	screen, err := current.ctl.screen(ctx, current.id, run.block, 0)
	if err != nil {
		return
	}
	sum := screenSum(screen)
	run.mu.Lock()
	defer run.mu.Unlock()
	run.comparedAt = time.Now()
	if sum != run.textSum {
		run.textSum = sum
		if run.outputAt.After(run.changedAt) {
			run.changedAt = run.outputAt
		}
	}
}

// screenSum hashes what a screen shows: its text and which screen it is,
// and not the cursor, so a program's own blinking cursor does not count.
func screenSum(screen Screen) uint64 {
	h := fnv.New64a()
	if screen.AltScreen {
		_, _ = h.Write([]byte{1})
	}
	for _, line := range screen.Lines {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{'\n'})
	}
	return h.Sum64()
}

// event takes one of the block's events.
func (run *Run) event(event Event) {
	switch event.Name {
	case "title_changed":
		var payload struct {
			Title string `json:"title"`
		}
		if decodeEvent(event.Payload, &payload) {
			// A new title is a change in what the terminal shows, as the
			// shim's screen counts it; the same title written again is not.
			run.mu.Lock()
			if payload.Title != run.title {
				run.title = payload.Title
				if now := time.Now().UTC(); now.After(run.changedAt) {
					run.changedAt = now
				}
				run.signalLocked()
			}
			run.mu.Unlock()
		}
	case "program_status_changed":
		var payload struct {
			Record programStatusRecord `json:"record"`
		}
		if decodeEvent(event.Payload, &payload) {
			run.mu.Lock()
			run.applyLocked(payload.Record)
			run.signalLocked()
			run.mu.Unlock()
		}
	case "program_status_removed":
		var payload struct {
			IDs []string `json:"ids"`
		}
		if decodeEvent(event.Payload, &payload) {
			run.mu.Lock()
			for _, id := range payload.IDs {
				run.status.Apply(programstatus.Report{Clear: true, Record: programstatus.Record{ID: id, Progress: -1}}, time.Now().UTC(), 0)
			}
			run.signalLocked()
			run.mu.Unlock()
		}
	}
}

// applyLocked holds one of rex's records under today's rules (ADR
// 26-10-16-424), with the process group of the process that reported it.
func (run *Run) applyLocked(record programStatusRecord) {
	state := programstatus.State(record.State)
	if !programstatus.KnownState(state) {
		return
	}
	rec := programstatus.Record{
		ID: record.ID, State: state, Progress: -1,
		App: record.App, Title: record.Title, Msg: record.Msg,
	}
	if state == programstatus.Blocked {
		if kind := programstatus.Kind(record.Kind); programstatus.KnownKind(kind) {
			rec.Kind = kind
		}
	}
	if record.Progress != nil && (state == programstatus.Working || state == programstatus.Blocked) {
		rec.Progress = *record.Progress
	}
	at, err := time.Parse(time.RFC3339Nano, record.UpdatedAt)
	if err != nil {
		at = time.Now()
	}
	group := 0
	if record.Owner != nil {
		group = processGroup(record.Owner.PID)
	}
	run.status.Apply(programstatus.Report{Record: rec}, at.UTC(), group)
}

// programStatusLocked is the status that stands for the terminal: the live
// records of a group no longer in the terminal's foreground are dropped
// first, as the shim's are (shimruntime.screenBuffer.programStatusNow).
func (run *Run) programStatusLocked() (programstatus.Status, bool) {
	if run.status.Len() == 0 {
		return programstatus.Status{}, false
	}
	return run.status.EffectiveIn(foregroundGroup(run.pid))
}

// Live is what a run reports beside its record, as a shim's /status did.
type Live struct {
	Title           string
	ScreenChangedAt *time.Time
	ProgramStatus   *programstatus.Status
	LastAccessedAt  *time.Time
}

// Live reads a run's live state.
func (r *Runtime) Live(ref RunRef) Live {
	run, err := r.run(ref)
	if err != nil {
		return Live{}
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	live := Live{Title: run.title}
	if !run.changedAt.IsZero() {
		at := run.changedAt.UTC()
		live.ScreenChangedAt = &at
	}
	if status, ok := run.programStatusLocked(); ok {
		live.ProgramStatus = &status
	}
	if !run.accessAt.IsZero() {
		at := run.accessAt
		live.LastAccessedAt = &at
	}
	return live
}

// ErrEnded is a terminal read or write on a run whose program has exited.
var ErrEnded = errors.New("the program has exited")

// ErrNotUp is a terminal call made while the agent holds no session in
// rex-server: it is coming up, or dialing rex again after it went away. The
// run may still be live, so the call is for the caller to make again.
var ErrNotUp = errors.New("rex-server is not up")

// Exited reports whether a run's program has exited.
func (run *Run) Exited() bool {
	select {
	case <-run.exited:
		return true
	default:
		return false
	}
}

// Screen reads a run's screen and up to scrollback lines above it.
func (r *Runtime) Screen(ctx context.Context, ref RunRef, scrollback int) (shimruntime.ScreenText, error) {
	run, err := r.run(ref)
	if err != nil {
		return shimruntime.ScreenText{}, err
	}
	current, err := r.connected()
	if err != nil {
		return shimruntime.ScreenText{}, err
	}
	screen, err := current.ctl.screen(ctx, current.id, run.block, scrollback)
	if err != nil {
		return shimruntime.ScreenText{}, err
	}
	run.mu.Lock()
	text := shimruntime.ScreenText{
		Rows: screen.Rows, Cols: screen.Cols,
		CursorRow: screen.CursorRow, CursorCol: screen.CursorCol, CursorVisible: screen.CursorVisible,
		Title: run.title, AltScreen: screen.AltScreen,
		Lines: screen.Lines, Scrollback: screen.Scrollback,
	}
	if !run.outputAt.IsZero() {
		at := run.outputAt.UTC()
		text.OutputAt = &at
	}
	if !run.sentAt.IsZero() {
		at := run.sentAt
		text.SentAt = &at
	}
	run.mu.Unlock()
	text.Exited = run.Exited()
	return text, nil
}

// EndedScreen reads the screen of an ended run's block while it lingers
// (Runtime.CloseBlock): what its program printed as it ended, with the
// title, output and input times the agent held of it, as a shim serves its
// screen until its linger is over. A run not yet retired is read from its
// live state. One the agent holds nothing of (an agent restart since it
// was retired) is ErrEnded: without its input time, a wait counting from
// the last input would count from the run's start. A block already closed
// is rex's not-found error (IsNotFound).
func (r *Runtime) EndedScreen(ctx context.Context, ref RunRef, scrollback int) (shimruntime.ScreenText, error) {
	if ref.Block == "" {
		return shimruntime.ScreenText{}, errors.New("the run has no rex block")
	}
	r.mu.Lock()
	kept, retired := r.retired[ref.Unit]
	run := r.runs[ref.Unit]
	r.mu.Unlock()
	switch {
	case run != nil:
		run.mu.Lock()
		kept = retiredRun{known: true, title: run.title, outputAt: run.outputAt, sentAt: run.sentAt}
		run.mu.Unlock()
	case !retired || !kept.known:
		return shimruntime.ScreenText{}, ErrEnded
	}
	current, err := r.connected()
	if err != nil {
		return shimruntime.ScreenText{}, err
	}
	screen, err := current.ctl.screen(ctx, current.id, ref.Block, scrollback)
	if err != nil {
		return shimruntime.ScreenText{}, err
	}
	text := shimruntime.ScreenText{
		Rows: screen.Rows, Cols: screen.Cols,
		CursorRow: screen.CursorRow, CursorCol: screen.CursorCol, CursorVisible: screen.CursorVisible,
		Title: kept.title, AltScreen: screen.AltScreen,
		Lines: screen.Lines, Scrollback: screen.Scrollback,
		Exited: true,
	}
	if !kept.outputAt.IsZero() {
		at := kept.outputAt.UTC()
		text.OutputAt = &at
	}
	if !kept.sentAt.IsZero() {
		at := kept.sentAt
		text.SentAt = &at
	}
	return text, nil
}

// Input writes input to a run's terminal as the input route takes it (ADR
// 0137 §2): text typed as it is, in paste brackets when the program asked
// for them, and each named key pressed. It returns the bytes the program was
// sent, for the run's transcript.
func (r *Runtime) Input(ctx context.Context, ref RunRef, parts []shimruntime.InputPart) ([]byte, error) {
	run, err := r.run(ref)
	if err != nil {
		return nil, err
	}
	if run.Exited() {
		return nil, ErrEnded
	}
	current, err := r.connected()
	if err != nil {
		return nil, err
	}
	modes, err := current.ctl.modes(ctx, current.id, run.block)
	if err != nil {
		return nil, err
	}
	// Every part is checked before any is sent, so input the route refuses
	// sends nothing.
	type step struct {
		text string
		key  *keyEvent
	}
	steps := make([]step, 0, len(parts))
	var sent []byte
	for i, part := range parts {
		switch {
		case part.Text != "" && part.Key != "":
			return nil, fmt.Errorf("%w: part %d names both text and a key", shimruntime.ErrInvalidInput, i)
		case part.Key != "":
			key, ok := keyEventFor(part.Key)
			sequence, known := shimruntime.KeySequence(part.Key, modes.appCursor)
			if !ok || !known {
				return nil, fmt.Errorf("%w: part %d names unknown key %q", shimruntime.ErrInvalidInput, i, part.Key)
			}
			steps = append(steps, step{key: &key})
			sent = append(sent, sequence...)
		case part.Text != "":
			text := part.Text
			if modes.bracketedPaste {
				text = shimruntime.BracketPaste(text)
			}
			steps = append(steps, step{text: text})
			sent = append(sent, text...)
		default:
			return nil, fmt.Errorf("%w: part %d is empty", shimruntime.ErrInvalidInput, i)
		}
	}
	now := time.Now().UTC()
	run.mu.Lock()
	run.sentAt, run.accessAt = now, now
	run.mu.Unlock()
	for _, next := range steps {
		if next.key != nil {
			err = current.ctl.sendKey(ctx, current.id, run.block, *next.key)
		} else {
			err = current.ctl.write(ctx, current.id, run.block, next.text)
		}
		if err != nil {
			return nil, err
		}
	}
	run.noteInput()
	return sent, nil
}

// Type writes text to a run's terminal as it is, as a startup command is
// typed (ADR 0027): not input a client sent, so it is not access.
func (r *Runtime) Type(ctx context.Context, ref RunRef, text string) error {
	run, err := r.run(ref)
	if err != nil {
		return err
	}
	current, err := r.connected()
	if err != nil {
		return err
	}
	if err := current.ctl.write(ctx, current.id, run.block, text); err != nil {
		return err
	}
	run.noteInput()
	return nil
}

func (run *Run) noteInput() {
	run.mu.Lock()
	run.inputAt = time.Now().UTC()
	run.signalLocked()
	run.mu.Unlock()
}

// Await is a terminal wait on a run (ADR 0137 §3, ADR 26-11-04-204 §§4-5):
// shimruntime.Wait's rules, over what the agent holds of the run, with the
// output time the wait ended at.
func (r *Runtime) Await(ctx context.Context, ref RunRef, w shimruntime.Await) (shimruntime.AwaitResult, *time.Time, error) {
	run, err := r.run(ref)
	if err != nil {
		return shimruntime.AwaitResult{}, nil, err
	}
	w.Done = run.exited
	result := shimruntime.Wait(ctx, w, func(withStatus bool) shimruntime.AwaitView {
		run.mu.Lock()
		defer run.mu.Unlock()
		view := shimruntime.AwaitView{Changed: run.activity}
		for _, at := range []time.Time{run.outputAt, run.inputAt} {
			if at.After(view.Activity) {
				view.Activity = at
			}
		}
		if withStatus {
			view.Status, view.HasStatus = run.programStatusLocked()
		}
		return view
	})
	run.mu.Lock()
	defer run.mu.Unlock()
	var outputAt *time.Time
	if !run.outputAt.IsZero() {
		at := run.outputAt.UTC()
		outputAt = &at
	}
	return result, outputAt, nil
}

// processGroup is a process's group, or 0 when it is gone.
func processGroup(pid int) int {
	fields := procStat(pid)
	if len(fields) < 3 {
		return 0
	}
	group, _ := strconv.Atoi(fields[2])
	return group
}

// foregroundGroup is the foreground group of the terminal pid's program
// runs on, from the program's own stat: 0 when it cannot be read.
func foregroundGroup(pid int) int {
	fields := procStat(pid)
	if len(fields) < 6 {
		return 0
	}
	group, _ := strconv.Atoi(fields[5])
	return max(group, 0)
}

// procStat is /proc/<pid>/stat's fields after the command's name: state,
// ppid, pgrp, session, tty_nr, tpgid, and on.
func procStat(pid int) []string {
	if pid <= 0 {
		return nil
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	stat := string(data)
	at := strings.LastIndexByte(stat, ')')
	if at < 0 {
		return nil
	}
	return strings.Fields(stat[at+1:])
}
