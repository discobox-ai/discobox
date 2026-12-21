package execs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/procio"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// fakeRex is a rex-server that launches every run at once.
type fakeRex struct {
	mu     sync.Mutex
	ready  bool
	launch chan struct{} // when set, each launch waits on it
	// launching, when set, is sent to as each launch begins, before it
	// waits on launch.
	launching chan struct{}
	fail      error
	notRun    *int64
	specs     []rexexec.LaunchSpec
	sizes     [][2]uint16
	typed     []string
	// typeErrs fail the typing calls in turn, before any succeeds.
	typeErrs []error
	closed   []string
	// endedScreens are the blocks an ended screen was read from;
	// endedScreenErr fails each read.
	endedScreens   []string
	endedScreenErr error
	// awaiting, when set, runs inside each wait, which then ends on the
	// program's exit, as the run's end reaching a wait in flight does.
	awaiting func()
	release  int
	// writing, when set, runs in place of each write.
	writing func(context.Context) error
	// open opens an attach's data connection; nil has none to give.
	open func(context.Context, rexexec.RunRef) (*rexexec.RunData, error)
	// done is closed by a test to end the run.
	done chan struct{}
	// launched delivers the launch's data stream to an attach made before
	// the start; nil never does.
	launched chan rexexec.DataBlock
	// signalErr fails each signal.
	signalErr error
	// written is an attach's input, and writeErrs fail its writes in turn,
	// before any succeeds.
	written   []string
	writeErrs []error
	// typedUnreleased counts typing calls made while the launch was still
	// unreleased: its launcher holding the run's end.
	typedUnreleased int
}

func (f *fakeRex) Ready(context.Context) bool { return f.ready }

func (f *fakeRex) Launch(_ context.Context, req rexexec.LaunchRequest) (rexexec.Launched, error) {
	if f.launching != nil {
		f.launching <- struct{}{}
	}
	if f.launch != nil {
		<-f.launch
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs = append(f.specs, req.Spec)
	f.sizes = append(f.sizes, [2]uint16{req.Rows, req.Cols})
	if f.fail != nil {
		return rexexec.Launched{}, f.fail
	}
	// Once, as rexexec's release is.
	launched := rexexec.Launched{BlockID: "block-" + req.Label, Release: sync.OnceFunc(func() {
		f.mu.Lock()
		f.release++
		f.mu.Unlock()
	})}
	if f.notRun != nil {
		launched.NotRunnable, launched.Error = f.notRun, "no such file"
		return launched, nil
	}
	launched.Started = &rexexec.LaunchStarted{PID: 4242, Identity: "boot:1", StartedAt: time.Now().UTC()}
	return launched, nil
}

func (f *fakeRex) Screen(context.Context, rexexec.RunRef, int) (shimruntime.ScreenText, error) {
	return shimruntime.ScreenText{Rows: 1, Cols: 1, Lines: []string{"x"}}, nil
}

func (f *fakeRex) EndedScreen(_ context.Context, ref rexexec.RunRef, _ int) (shimruntime.ScreenText, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endedScreens = append(f.endedScreens, ref.Block)
	if f.endedScreenErr != nil {
		return shimruntime.ScreenText{}, f.endedScreenErr
	}
	return shimruntime.ScreenText{Rows: 1, Cols: 1, Lines: []string{"bye"}, Exited: true}, nil
}

func (f *fakeRex) Input(_ context.Context, _ rexexec.RunRef, parts []shimruntime.InputPart) ([]byte, error) {
	return []byte(parts[0].Text), nil
}

func (f *fakeRex) Type(_ context.Context, _ rexexec.RunRef, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.release < len(f.specs) {
		f.typedUnreleased++
	}
	if len(f.typeErrs) > 0 {
		err := f.typeErrs[0]
		f.typeErrs = f.typeErrs[1:]
		return err
	}
	f.typed = append(f.typed, text)
	return nil
}

func (f *fakeRex) Await(context.Context, rexexec.RunRef, shimruntime.Await) (shimruntime.AwaitResult, *time.Time, error) {
	if f.awaiting != nil {
		f.awaiting()
		return shimruntime.AwaitResult{Reason: shimruntime.WaitExit}, nil, nil
	}
	return shimruntime.AwaitResult{Reason: "quiet"}, nil, nil
}

func (f *fakeRex) Live(rexexec.RunRef) rexexec.Live { return rexexec.Live{Title: "live title"} }

func (f *fakeRex) AwaitData(string) (<-chan rexexec.DataBlock, func()) { return f.launched, func() {} }

func (f *fakeRex) OpenData(ctx context.Context, ref rexexec.RunRef) (*rexexec.RunData, error) {
	if f.open == nil {
		return nil, errors.New("no data connections here")
	}
	return f.open(ctx, ref)
}

func (f *fakeRex) Done(rexexec.RunRef) <-chan struct{} { return f.done }

func (f *fakeRex) Touch(rexexec.RunRef) {}

func (f *fakeRex) Write(ctx context.Context, _ rexexec.RunRef, text string) error {
	if f.writing != nil {
		return f.writing(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.writeErrs) > 0 {
		err := f.writeErrs[0]
		f.writeErrs = f.writeErrs[1:]
		if err != nil {
			return err
		}
	}
	f.written = append(f.written, text)
	return nil
}

func (f *fakeRex) Resize(context.Context, rexexec.RunRef, uint16, uint16) error { return nil }

func (f *fakeRex) Signal(context.Context, rexexec.RunRef, string) (procio.Delivery, error) {
	return procio.Delivery{}, f.signalErr
}

func (f *fakeRex) CloseBlock(unit, block string, _ time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, unit+" "+block)
}

// rexUnits is systemd as a rex run's scope looks to it: active until
// stopped.
type rexUnits struct {
	fakeUnitManager
	mu      sync.Mutex
	stopped []string
	// hold, when set, is called before each stop: a stop that takes time.
	hold func(n int)
	// starting, when set, is called as a shim's unit starts.
	starting func()
}

func (u *rexUnits) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	u.mu.Lock()
	starting := u.starting
	u.mu.Unlock()
	if starting != nil {
		starting()
	}
	return u.fakeUnitManager.Start(ctx, req)
}

func (u *rexUnits) Stop(_ context.Context, unit string) error {
	u.mu.Lock()
	hold, n := u.hold, len(u.stopped)
	u.mu.Unlock()
	if hold != nil {
		hold(n)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.stopped = append(u.stopped, unit)
	return nil
}

func (u *rexUnits) Status(_ context.Context, unit string) (UnitStatus, error) {
	return UnitStatus{Unit: unitBaseName(unit), Loaded: true, Active: true, Status: StatusRunning}, nil
}

func newRexManager(t *testing.T, rex *fakeRex) (*Manager, *rexUnits) {
	t.Helper()
	units := &rexUnits{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       units,
		Rex:         rex,
	})
	if err != nil {
		t.Fatal(err)
	}
	return manager, units
}

// An exec with a terminal goes to rex once rex is ready; a pipe exec, or any
// exec while rex is not ready, stays on the shim.
func TestPlaceRun(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()

	terminal, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true, Rows: 30, Cols: 90})
	if err != nil {
		t.Fatal(err)
	}
	if terminal.Runtime != RuntimeRex || terminal.Status != StatusStarting || len(units.starts) != 0 {
		t.Fatalf("terminal: %s %s, %d shim starts", terminal.Runtime, terminal.Status, len(units.starts))
	}
	pipe, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if pipe.Runtime != RuntimeShim || len(units.starts) != 1 {
		t.Fatalf("pipe: %s, %d shim starts", pipe.Runtime, len(units.starts))
	}
	rex.ready = false
	shim, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	if shim.Runtime != RuntimeShim || len(units.starts) != 2 {
		t.Fatalf("terminal without rex: %s, %d shim starts", shim.Runtime, len(units.starts))
	}

	started, err := manager.Start(ctx, testCaller, terminal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != StatusRunning || started.BlockID == "" || started.PID != 4242 {
		t.Fatalf("started: %+v", started)
	}
	spec := rex.specs[0]
	if spec.Unit != terminal.Unit+".scope" || spec.ExecID != terminal.ID || rex.sizes[0] != [2]uint16{30, 90} {
		t.Fatalf("spec %+v, size %v", spec, rex.sizes[0])
	}
	if rex.release != 1 {
		t.Fatalf("the launch was released %d times", rex.release)
	}
	got, _ := manager.Get(context.Background(), terminal.ID)
	if got.Title != "live title" || got.Runtime != RuntimeRex || got.BlockID != started.BlockID {
		t.Fatalf("got %+v", got)
	}
}

// Two starts of one run open one block: the second waits for the first and
// returns its run, as a shim's start does.
func TestStartRexOnce(t *testing.T) {
	rex := &fakeRex{ready: true, launch: make(chan struct{}), launching: make(chan struct{}, 1)}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan Exec, 2)
	for range 2 {
		go func() {
			started, err := manager.Start(ctx, testCaller, created.ID)
			if err != nil {
				t.Error(err)
			}
			results <- started
		}()
	}
	<-rex.launching
	close(rex.launch)
	for range 2 {
		if started := <-results; started.Status != StatusRunning || started.BlockID == "" {
			t.Errorf("started: %s %q", started.Status, started.BlockID)
		}
	}
	if len(rex.specs) != 1 {
		t.Fatalf("%d launches", len(rex.specs))
	}
}

// A startup command is typed once the run is up, and its input is the run's.
func TestStartRexTypesStartupCommand(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, _ := newRexManager(t, rex)
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{Shell: true, StartupCommand: []string{"claude", "--resume"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	if !rex.specs[0].WaitLineEditor || len(rex.typed) != 1 || rex.typed[0] != "'claude' '--resume'\n" {
		t.Fatalf("wait %v, typed %q", rex.specs[0].WaitLineEditor, rex.typed)
	}
}

// A program rex could not run ends as a shell gives it; a launch that failed
// fails the run and stops its scope.
func TestStartRexFailures(t *testing.T) {
	code := int64(127)
	rex := &fakeRex{ready: true, notRun: &code}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"nope"}, TTY: true})
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil || started.Status != StatusFailed || started.ExitCode == nil || *started.ExitCode != 127 || started.StartedAt != nil {
		t.Fatalf("not runnable: %+v, %v", started, err)
	}

	rex.notRun, rex.fail = nil, errors.New("rex went away")
	created, _ = manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	started, err = manager.Start(ctx, testCaller, created.ID)
	if err == nil || started.Status != StatusFailed {
		t.Fatalf("failed launch: %+v, %v", started, err)
	}
	if len(units.stopped) == 0 || units.stopped[len(units.stopped)-1] != created.Unit+".scope" {
		t.Fatalf("stopped %q", units.stopped)
	}
}

// Stopping a run stops its scope; relaunching it closes the old block and
// launches the next generation's.
func TestStopAndRelaunchRex(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Stop(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	if len(units.stopped) == 0 || units.stopped[0] != created.Unit+".scope" {
		t.Fatalf("stopped %q", units.stopped)
	}
	// The launcher's write, as the scope's stop ends the program.
	ended, _ := manager.readRuntime(created.ID)
	ended.Status, ended.ExitedAt = StatusExited, ptrTime(time.Now())
	if err := writeRuntime(ended.RuntimePath, ended); err != nil {
		t.Fatal(err)
	}
	relaunched, err := manager.Relaunch(ctx, testCaller, RelaunchRequest{ID: created.ID, Rows: 10, Cols: 20})
	if err != nil {
		t.Fatal(err)
	}
	if relaunched.Runtime != RuntimeRex || relaunched.BlockID != "" || relaunched.Unit != created.Unit+"-g2" {
		t.Fatalf("relaunched: %+v", relaunched)
	}
	if !containsString(rex.closed, created.Unit+".scope "+started.BlockID) {
		t.Fatalf("closed %q", rex.closed)
	}
	next, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if next.BlockID == started.BlockID || rex.specs[1].Unit != created.Unit+"-g2.scope" || rex.sizes[1] != [2]uint16{10, 20} {
		t.Fatalf("next: %+v, spec %+v", next, rex.specs[1])
	}
	if !manager.RexClaims(created.Unit+"-g2") || manager.RexClaims(created.Unit) {
		t.Fatal("claims: only the current generation's block is the run's")
	}
}

// A stop that lands while the launch is in flight stands: the launch ends
// the block and scope it made rather than recording the run as running.
func TestStopDuringARexLaunchStands(t *testing.T) {
	rex := &fakeRex{ready: true, launch: make(chan struct{}), launching: make(chan struct{}, 1)}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		exec Exec
		err  error
	}
	results := make(chan result, 1)
	go func() {
		started, err := manager.Start(ctx, testCaller, created.ID)
		results <- result{started, err}
	}()
	<-rex.launching
	if _, err := manager.Stop(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	close(rex.launch)
	got := <-results
	if got.err != nil || got.exec.Status != StatusExited || !got.exec.Stopped {
		t.Fatalf("start after a stop: %+v, %v", got.exec, got.err)
	}
	current, _ := manager.Get(context.Background(), created.ID)
	if current.Status != StatusExited || !current.Stopped || current.BlockID != "" {
		t.Fatalf("record: %s stopped=%v block %q", current.Status, current.Stopped, current.BlockID)
	}
	scope := created.Unit + ".scope"
	units.mu.Lock()
	stops := 0
	for _, unit := range units.stopped {
		if unit == scope {
			stops++
		}
	}
	units.mu.Unlock()
	// The start's own stop of what an earlier start left, the Stop, and the
	// launch's stop of the scope it made.
	if stops < 3 {
		t.Fatalf("scope stopped %d times: %q", stops, units.stopped)
	}
	if !containsString(rex.closed, scope+" block-"+unitBaseName(created.Unit)) {
		t.Fatalf("launched block not closed: %q", rex.closed)
	}
}

// A stop whose scope stop outlasts the launch, which records its run in that
// time, closes that run's block: it writes over the record as it is then,
// not as it read it.
func TestStopOutlastingARexLaunchClosesItsBlock(t *testing.T) {
	rex := &fakeRex{ready: true, launch: make(chan struct{}), launching: make(chan struct{}, 1)}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	// The start's own stop of what an earlier start left is the first; the
	// Stop's is held until the launch has recorded its run.
	held, holding := make(chan struct{}), make(chan struct{})
	units.mu.Lock()
	units.hold = func(n int) {
		if n == 1 {
			close(holding)
			<-held
		}
	}
	units.mu.Unlock()
	starts := make(chan Exec, 1)
	go func() {
		started, _ := manager.Start(ctx, testCaller, created.ID)
		starts <- started
	}()
	<-rex.launching
	stops := make(chan Exec, 1)
	go func() {
		stopped, err := manager.Stop(ctx, testCaller, created.ID)
		if err != nil {
			t.Error(err)
		}
		stops <- stopped
	}()
	<-holding
	close(rex.launch)
	started := <-starts
	if started.BlockID == "" {
		t.Fatalf("the launch recorded no run: %+v", started)
	}
	close(held)
	stopped := <-stops
	if stopped.Status != StatusExited || !stopped.Stopped || stopped.BlockID != started.BlockID {
		t.Fatalf("stopped: %s stopped=%v block %q", stopped.Status, stopped.Stopped, stopped.BlockID)
	}
	if !containsString(rex.closed, created.Unit+".scope "+started.BlockID) {
		t.Fatalf("the run's block was not closed: %q", rex.closed)
	}
}

// A stop that ends the launcher mid-launch fails the launch, and the stop's
// record still stands.
func TestStopThatFailsARexLaunchStands(t *testing.T) {
	rex := &fakeRex{ready: true, launch: make(chan struct{}), launching: make(chan struct{}, 1), fail: errors.New("launcher went away")}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		exec Exec
		err  error
	}
	results := make(chan result, 1)
	go func() {
		started, err := manager.Start(ctx, testCaller, created.ID)
		results <- result{started, err}
	}()
	<-rex.launching
	if _, err := manager.Stop(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	close(rex.launch)
	got := <-results
	if got.err != nil || got.exec.Status != StatusExited || !got.exec.Stopped {
		t.Fatalf("start after a stop: %+v, %v", got.exec, got.err)
	}
	if current, _ := manager.Get(context.Background(), created.ID); current.Status != StatusExited || !current.Stopped || current.Error != "" {
		t.Fatalf("record: %s stopped=%v %q", current.Status, current.Stopped, current.Error)
	}
}

// A startup command is typed again while rex has no session, and one that
// cannot be typed leaves the started run running: ending it now would read as
// the program's own end.
func TestRexStartupCommandFailureLeavesTheRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		errs  []error
		typed bool
	}{
		{name: "rex coming back", errs: []error{rexexec.ErrNotUp, rexexec.ErrNotUp}, typed: true},
		{name: "refused", errs: []error{errors.New("block is gone")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rex := &fakeRex{ready: true, typeErrs: tc.errs}
			manager, _ := newRexManager(t, rex)
			ctx := context.Background()
			created, err := manager.Create(ctx, testCaller, CreateRequest{Shell: true, StartupCommand: []string{"claude"}, TTY: true})
			if err != nil {
				t.Fatal(err)
			}
			started, err := manager.Start(ctx, testCaller, created.ID)
			if err != nil || started.Status != StatusRunning {
				t.Fatalf("started: %s, %v", started.Status, err)
			}
			if current, _ := manager.Get(context.Background(), created.ID); current.Status != StatusRunning || current.ExitedAt != nil {
				t.Fatalf("record: %s, ended %v", current.Status, current.ExitedAt)
			}
			if got := len(rex.typed) == 1; got != tc.typed {
				t.Fatalf("typed %q", rex.typed)
			}
			// The launcher may record the run's end while the command is
			// typed: a rex that never comes back cannot hold it.
			if rex.typedUnreleased != 0 {
				t.Fatalf("%d typing calls before the launch was released", rex.typedUnreleased)
			}
		})
	}
}

func TestUnitNames(t *testing.T) {
	rex := Exec{Unit: "discobox-exec-ex_a-g2", Runtime: RuntimeRex}
	if got := unitName(rex); got != "discobox-exec-ex_a-g2.scope" {
		t.Fatalf("rex unit %q", got)
	}
	if got := unitName(Exec{Unit: "discobox-exec-ex_a"}); got != "discobox-exec-ex_a" {
		t.Fatalf("shim unit %q", got)
	}
	for _, name := range []string{"discobox-exec-ex_a-g2.scope", "discobox-exec-ex_a-g2.service", "discobox-exec-ex_a-g2"} {
		if got := unitBaseName(name); got != "discobox-exec-ex_a-g2" {
			t.Errorf("%s: base %q", name, got)
		}
		if got := ExecIDFromUnit(name); got != "ex_a" {
			t.Errorf("%s: exec %q", name, got)
		}
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// A start stops whatever an earlier, unrecorded start of the run left in its
// scope before launching: one scope and one block per run.
func TestStartRexStopsWhatAnEarlierStartLeft(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	created, _ := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if _, err := manager.Start(context.Background(), testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	if len(units.stopped) != 1 || units.stopped[0] != created.Unit+".scope" {
		t.Fatalf("stopped before the launch: %q", units.stopped)
	}
}

// An ended run has no terminal: input and wait are refused as a shim's are
// once its socket is gone, without asking rex. Its last screen stays
// readable, as a shim's does for its linger: from the block while it is
// open, for retireLinger, and refused once the block is closed or the linger
// is over.
func TestEndedRexRunIsRefused(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	end := func(status Status, at time.Time) Exec {
		t.Helper()
		ended, _ := manager.readRuntime(created.ID)
		code := int64(0)
		ended.Status, ended.ExitCode, ended.ExitedAt = status, &code, &at
		if err := writeRuntime(ended.RuntimePath, ended); err != nil {
			t.Fatal(err)
		}
		return ended
	}
	ended := end(StatusExited, time.Now())
	if err := manager.Input(ctx, testCaller, created.ID, []shimruntime.InputPart{{Text: "x"}}); !errors.Is(err, ErrSessionGone) {
		t.Errorf("input: %v", err)
	}
	if _, err := manager.AwaitTerminal(ctx, created.ID, ShimWait{TimeoutSeconds: 1}); !errors.Is(err, ErrSessionGone) {
		t.Errorf("wait: %v", err)
	}

	screen, err := manager.Screen(ctx, created.ID, 0)
	if err != nil || !screen.Exited || len(screen.Lines) != 1 || screen.Lines[0] != "bye" {
		t.Fatalf("screen within the linger = %+v, %v", screen, err)
	}
	if len(rex.endedScreens) != 1 || rex.endedScreens[0] != ended.BlockID || ended.BlockID == "" {
		t.Fatalf("ended screen read from %q, want block %q", rex.endedScreens, ended.BlockID)
	}

	rex.endedScreenErr = &rexexec.Error{Code: "not_found", Message: "no such block"}
	if _, err := manager.Screen(ctx, created.ID, 0); !errors.Is(err, ErrSessionGone) {
		t.Errorf("screen of a closed block: %v", err)
	}
	rex.endedScreenErr = nil

	end(StatusExited, time.Now().Add(-retireLinger))
	if _, err := manager.Screen(ctx, created.ID, 0); !errors.Is(err, ErrSessionGone) {
		t.Errorf("screen past the linger: %v", err)
	}
	end(StatusLost, time.Now())
	if _, err := manager.Screen(ctx, created.ID, 0); !errors.Is(err, ErrExecLost) {
		t.Errorf("screen of a lost run: %v", err)
	}
	if len(rex.endedScreens) != 2 {
		t.Errorf("rex asked for %d ended screens, want 2: past the linger and lost runs are refused without asking", len(rex.endedScreens))
	}
}

// A wait in flight when rex goes away under its run is refused as lost, as
// one on a shim lost meanwhile fails: the run's end reaches the wait as an
// exit, but its program did not exit. One whose program exited answers exit.
func TestAWaitOnARunLostMeanwhileIsRefused(t *testing.T) {
	for _, status := range []Status{StatusLost, StatusExited} {
		t.Run(string(status), func(t *testing.T) {
			rex := &fakeRex{ready: true}
			manager, _ := newRexManager(t, rex)
			ctx := context.Background()
			created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
			if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
				t.Fatal(err)
			}
			rex.awaiting = func() {
				ended, _ := manager.readRuntime(created.ID)
				ended.Status, ended.ExitedAt = status, ptrTime(time.Now())
				if err := writeRuntime(ended.RuntimePath, ended); err != nil {
					t.Error(err)
				}
			}
			result, err := manager.AwaitTerminal(ctx, created.ID, ShimWait{TimeoutSeconds: 5})
			switch status {
			case StatusLost:
				if !errors.Is(err, ErrExecLost) {
					t.Fatalf("wait on a run lost meanwhile = %+v, %v", result, err)
				}
			default:
				if err != nil || result.Reason != shimruntime.WaitExit {
					t.Fatalf("wait on a run that exited meanwhile = %+v, %v", result, err)
				}
			}
		})
	}
}

// A start must survive the observation the start itself provokes: adopting
// the launcher makes the run's scope appear, so the watcher reads the record
// (still starting) and asks systemd about the scope while the start goes on.
// Its answer lands after the start is recorded, and writing the conclusion
// drawn from the starting record pins the run at starting, with no block, for
// good: a primary nobody can read or type into.
func TestStartSurvivesAnInFlightUnitObservation(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	// What the watcher read before the start was recorded.
	observed, _ := manager.Get(context.Background(), created.ID)
	if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	manager.refreshExec(ctx, observed, true)

	current, _ := manager.Get(context.Background(), created.ID)
	if current.Status != StatusRunning || current.BlockID == "" || current.StartedAt == nil {
		t.Fatalf("after the observation: %s, block %q, started %v", current.Status, current.BlockID, current.StartedAt)
	}
}

// The end a run's own process writes is the last word on it: a rex run's
// launcher writes lost while it is still in the run's scope, and the scope
// systemd then reports live must not turn it back to running, or exited.
func TestALostRecordIsNotRevivedByItsLiveScope(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	lost := started
	exitedAt := time.Now().UTC()
	lost.Status, lost.Error, lost.ExitedAt = StatusLost, "its rex-server went away", &exitedAt
	if err := writeRuntime(lost.RuntimePath, lost); err != nil {
		t.Fatal(err)
	}
	manager.refreshExec(ctx, lost, true)
	if current, _ := manager.Get(context.Background(), created.ID); current.Status != StatusLost {
		t.Fatalf("after its live scope was observed: %s", current.Status)
	}
}

// A relaunch that lands while a stop is stopping the ended run's unit puts
// the exec in a new unit, here a shim's, rex having gone away: the stop stops
// that one too before it marks the record stopped, so no stopped record has
// a command running under it.
func TestStopOutlastedByARelaunchStopsTheNewUnit(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	ended, _ := manager.readRuntime(created.ID)
	ended.Status, ended.ExitedAt = StatusExited, ptrTime(time.Now())
	if err := writeRuntime(ended.RuntimePath, ended); err != nil {
		t.Fatal(err)
	}
	// The ended run retired, as an observation of it does, so the only
	// stop to come of the old scope is the Stop's own: the relaunch lands
	// in it.
	manager.retireRex(ctx, ended, 0)
	units.mu.Lock()
	stopsBefore := len(units.stopped)
	units.mu.Unlock()
	relaunched := make(chan Exec, 1)
	var once sync.Once
	units.hold = func(n int) {
		if n != stopsBefore {
			return
		}
		once.Do(func() {
			units.mu.Lock()
			units.hold = nil
			units.mu.Unlock()
			rex.ready = false
			got, err := manager.Relaunch(ctx, testCaller, RelaunchRequest{ID: created.ID})
			if err != nil {
				t.Error(err)
			}
			relaunched <- got
		})
	}
	stopped, err := manager.Stop(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	next := <-relaunched
	if next.Unit != created.Unit+"-g2" || next.Runtime != RuntimeShim {
		t.Fatalf("relaunched into %q", next.Unit)
	}
	if stopped.Unit != next.Unit || !stopped.Stopped || stopped.Status != StatusExited {
		t.Fatalf("stop recorded %q stopped=%v %s", stopped.Unit, stopped.Stopped, stopped.Status)
	}
	units.mu.Lock()
	defer units.mu.Unlock()
	if !containsString(units.stopped, unitName(next)) {
		t.Fatalf("the relaunched unit was not stopped: %q", units.stopped)
	}
}

// An observation of an ended rex run retires it, stopping its scope and
// closing its block, without waiting on the scope's stop: the watcher and
// sweep that observe it go on to other runs meanwhile.
func TestObservingAnEndedRexRunRetiresItInTheBackground(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	ended, _ := manager.readRuntime(created.ID)
	ended.Status, ended.ExitedAt = StatusExited, ptrTime(time.Now())
	if err := writeRuntime(ended.RuntimePath, ended); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	units.mu.Lock()
	units.hold = func(int) { <-release }
	units.mu.Unlock()
	observed := make(chan Exec, 1)
	go func() { observed <- manager.refreshExec(ctx, ended, true) }()
	select {
	case got := <-observed:
		if got.Status != StatusExited {
			t.Fatalf("observed %s", got.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the observation waited on the scope's stop")
	}
	close(release)
	scope := created.Unit + ".scope"
	deadline := time.Now().Add(5 * time.Second)
	for {
		units.mu.Lock()
		stopped := containsString(units.stopped, scope)
		units.mu.Unlock()
		rex.mu.Lock()
		closed := containsString(rex.closed, scope+" "+started.BlockID)
		rex.mu.Unlock()
		if stopped && closed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not retired: stopped %v, closed %v", stopped, closed)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A stop that lands while a relaunch onto the shim is starting its unit
// stands: the relaunch does not write the run back to starting over it, and
// the unit it started is stopped.
func TestStopDuringAShimRelaunchStands(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	ended, _ := manager.readRuntime(created.ID)
	ended.Status, ended.ExitedAt = StatusExited, ptrTime(time.Now())
	if err := writeRuntime(ended.RuntimePath, ended); err != nil {
		t.Fatal(err)
	}
	manager.retireRex(ctx, ended, 0)
	rex.ready = false
	units.mu.Lock()
	units.starting = func() {
		if _, err := manager.Stop(ctx, testCaller, created.ID); err != nil {
			t.Error(err)
		}
	}
	units.mu.Unlock()
	relaunched, err := manager.Relaunch(ctx, testCaller, RelaunchRequest{ID: created.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !relaunched.Stopped || relaunched.Status != StatusExited {
		t.Fatalf("relaunch returned %s stopped=%v", relaunched.Status, relaunched.Stopped)
	}
	current, _ := manager.Get(context.Background(), created.ID)
	if !current.Stopped || current.Status != StatusExited || current.Unit != created.Unit+"-g2" {
		t.Fatalf("record: %s stopped=%v unit %q", current.Status, current.Stopped, current.Unit)
	}
	if started, err := manager.Start(ctx, testCaller, created.ID); err != nil || started.Status != StatusExited {
		t.Fatalf("a start after the stop: %s, %v", started.Status, err)
	}
	units.mu.Lock()
	defer units.mu.Unlock()
	stops := 0
	for _, unit := range units.stopped {
		if unit == unitName(current) {
			stops++
		}
	}
	// The stop's own, and the relaunch's of the unit it started.
	if stops < 2 {
		t.Fatalf("the relaunched unit was stopped %d times: %q", stops, units.stopped)
	}
}

// A delete that lands while a relaunch onto the shim is starting its unit
// leaves no unit behind: the relaunch stops the one it started.
func TestDeleteDuringAShimRelaunchStopsItsUnit(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	ended, _ := manager.readRuntime(created.ID)
	ended.Status, ended.ExitedAt = StatusExited, ptrTime(time.Now())
	if err := writeRuntime(ended.RuntimePath, ended); err != nil {
		t.Fatal(err)
	}
	manager.retireRex(ctx, ended, 0)
	rex.ready = false
	var deletedAt int
	units.mu.Lock()
	units.starting = func() {
		if err := manager.Delete(ctx, testCaller, created.ID); err != nil {
			t.Error(err)
		}
		units.mu.Lock()
		deletedAt = len(units.stopped)
		units.mu.Unlock()
	}
	units.mu.Unlock()
	if _, err := manager.Relaunch(ctx, testCaller, RelaunchRequest{ID: created.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relaunch of a deleted exec: %v", err)
	}
	units.mu.Lock()
	defer units.mu.Unlock()
	if !containsString(units.stopped[deletedAt:], created.Unit+"-g2") {
		t.Fatalf("the relaunched unit was not stopped after the delete: %q", units.stopped)
	}
}
