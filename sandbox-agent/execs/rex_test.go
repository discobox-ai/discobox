package execs

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// fakeRex is a rex-server that launches every run at once.
type fakeRex struct {
	mu      sync.Mutex
	ready   bool
	launch  chan struct{} // when set, each launch waits on it
	fail    error
	notRun  *int64
	specs   []rexexec.LaunchSpec
	sizes   [][2]uint16
	typed   []string
	closed  []string
	release int
}

func (f *fakeRex) Ready(context.Context) bool { return f.ready }

func (f *fakeRex) Launch(_ context.Context, req rexexec.LaunchRequest) (rexexec.Launched, error) {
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
	launched := rexexec.Launched{BlockID: "block-" + req.Label, Release: func() {
		f.mu.Lock()
		f.release++
		f.mu.Unlock()
	}}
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

func (f *fakeRex) Input(_ context.Context, _ rexexec.RunRef, parts []shimruntime.InputPart) ([]byte, error) {
	return []byte(parts[0].Text), nil
}

func (f *fakeRex) Type(_ context.Context, _ rexexec.RunRef, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.typed = append(f.typed, text)
	return nil
}

func (f *fakeRex) Await(context.Context, rexexec.RunRef, shimruntime.Await) (shimruntime.AwaitResult, *time.Time, error) {
	return shimruntime.AwaitResult{Reason: "quiet"}, nil, nil
}

func (f *fakeRex) Live(rexexec.RunRef) rexexec.Live { return rexexec.Live{Title: "live title"} }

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

// A terminal goes to rex once rex is ready; a pipe exec, an exec with a
// terminal that is not the terminal layer's (it is only ever attached to),
// or any exec while rex is not ready, stays on the shim.
func TestPlaceRun(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()

	terminal, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Rows: 30, Cols: 90, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	if terminal.Runtime != RuntimeRex || terminal.Status != StatusStarting || len(units.starts) != 0 {
		t.Fatalf("terminal: %s %s, %d shim starts", terminal.Runtime, terminal.Status, len(units.starts))
	}
	pipe, err := manager.Create(ctx, CreateRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if pipe.Runtime != RuntimeShim || len(units.starts) != 1 {
		t.Fatalf("pipe: %s, %d shim starts", pipe.Runtime, len(units.starts))
	}
	attached, err := manager.Create(ctx, CreateRequest{Shell: true, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	if attached.Runtime != RuntimeShim || len(units.starts) != 2 {
		t.Fatalf("an exec only attached to: %s, %d shim starts", attached.Runtime, len(units.starts))
	}
	rex.ready = false
	shim, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	if shim.Runtime != RuntimeShim || len(units.starts) != 3 {
		t.Fatalf("terminal without rex: %s, %d shim starts", shim.Runtime, len(units.starts))
	}

	started, err := manager.Start(ctx, terminal.ID)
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
	got, _ := manager.Get(terminal.ID)
	if got.Title != "live title" || got.Runtime != RuntimeRex || got.BlockID != started.BlockID {
		t.Fatalf("got %+v", got)
	}
	if err := manager.Attach(ctx, httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/", nil), terminal.ID, false); !errors.Is(err, ErrNoAttach) {
		t.Fatalf("attach: %v", err)
	}
}

// Two starts of one run open one block: the second waits for the first and
// returns its run, as a shim's start does.
func TestStartRexOnce(t *testing.T) {
	rex := &fakeRex{ready: true, launch: make(chan struct{})}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan Exec, 2)
	for range 2 {
		go func() {
			started, err := manager.Start(ctx, created.ID)
			if err != nil {
				t.Error(err)
			}
			results <- started
		}()
	}
	time.Sleep(50 * time.Millisecond)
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
	created, err := manager.Create(context.Background(), CreateRequest{Shell: true, StartupCommand: []string{"claude", "--resume"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), created.ID); err != nil {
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
	created, _ := manager.Create(ctx, CreateRequest{Command: []string{"nope"}, TTY: true, Terminal: true})
	started, err := manager.Start(ctx, created.ID)
	if err != nil || started.Status != StatusFailed || started.ExitCode == nil || *started.ExitCode != 127 || started.StartedAt != nil {
		t.Fatalf("not runnable: %+v, %v", started, err)
	}

	rex.notRun, rex.fail = nil, errors.New("rex went away")
	created, _ = manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	started, err = manager.Start(ctx, created.ID)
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
	created, _ := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	started, err := manager.Start(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Stop(ctx, created.ID); err != nil {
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
	relaunched, err := manager.Relaunch(ctx, RelaunchRequest{ID: created.ID, Rows: 10, Cols: 20, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	if relaunched.Runtime != RuntimeRex || relaunched.BlockID != "" || relaunched.Unit != created.Unit+"-g2" {
		t.Fatalf("relaunched: %+v", relaunched)
	}
	if !containsString(rex.closed, created.Unit+".scope "+started.BlockID) {
		t.Fatalf("closed %q", rex.closed)
	}
	next, err := manager.Start(ctx, created.ID)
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
	rex := &fakeRex{ready: true, launch: make(chan struct{})}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		exec Exec
		err  error
	}
	results := make(chan result, 1)
	go func() {
		started, err := manager.Start(ctx, created.ID)
		results <- result{started, err}
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := manager.Stop(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	close(rex.launch)
	got := <-results
	if got.err != nil || got.exec.Status != StatusExited || !got.exec.Stopped {
		t.Fatalf("start after a stop: %+v, %v", got.exec, got.err)
	}
	current, _ := manager.Get(created.ID)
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
	rex := &fakeRex{ready: true, launch: make(chan struct{})}
	manager, units := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	// The start's own stop of what an earlier start left is the first; the
	// Stop's is held until the launch has recorded its run.
	held := make(chan struct{})
	units.mu.Lock()
	units.hold = func(n int) {
		if n == 1 {
			<-held
		}
	}
	units.mu.Unlock()
	starts := make(chan Exec, 1)
	go func() {
		started, _ := manager.Start(ctx, created.ID)
		starts <- started
	}()
	time.Sleep(50 * time.Millisecond)
	stops := make(chan Exec, 1)
	go func() {
		stopped, err := manager.Stop(ctx, created.ID)
		if err != nil {
			t.Error(err)
		}
		stops <- stopped
	}()
	time.Sleep(50 * time.Millisecond)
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
	rex := &fakeRex{ready: true, launch: make(chan struct{}), fail: errors.New("launcher went away")}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		exec Exec
		err  error
	}
	results := make(chan result, 1)
	go func() {
		started, err := manager.Start(ctx, created.ID)
		results <- result{started, err}
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := manager.Stop(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	close(rex.launch)
	got := <-results
	if got.err != nil || got.exec.Status != StatusExited || !got.exec.Stopped {
		t.Fatalf("start after a stop: %+v, %v", got.exec, got.err)
	}
	if current, _ := manager.Get(created.ID); current.Status != StatusExited || !current.Stopped || current.Error != "" {
		t.Fatalf("record: %s stopped=%v %q", current.Status, current.Stopped, current.Error)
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
	created, _ := manager.Create(context.Background(), CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if _, err := manager.Start(context.Background(), created.ID); err != nil {
		t.Fatal(err)
	}
	if len(units.stopped) != 1 || units.stopped[0] != created.Unit+".scope" {
		t.Fatalf("stopped before the launch: %q", units.stopped)
	}
}

// An ended run has no terminal: screen, input and wait are refused as a
// shim's are once its socket is gone, without asking rex.
func TestEndedRexRunIsRefused(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, _ := newRexManager(t, rex)
	ctx := context.Background()
	created, _ := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if _, err := manager.Start(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	ended, _ := manager.readRuntime(created.ID)
	code := int64(0)
	ended.Status, ended.ExitCode, ended.ExitedAt = StatusExited, &code, ptrTime(time.Now())
	if err := writeRuntime(ended.RuntimePath, ended); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Screen(ctx, created.ID, 0); !errors.Is(err, ErrSessionGone) {
		t.Errorf("screen: %v", err)
	}
	if err := manager.Input(ctx, created.ID, []shimruntime.InputPart{{Text: "x"}}); !errors.Is(err, ErrSessionGone) {
		t.Errorf("input: %v", err)
	}
	if _, err := manager.AwaitTerminal(ctx, created.ID, ShimWait{TimeoutSeconds: 1}); !errors.Is(err, ErrSessionGone) {
		t.Errorf("wait: %v", err)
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
	created, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	// What the watcher read before the start was recorded.
	observed, _ := manager.Get(created.ID)
	if _, err := manager.Start(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	manager.refreshExec(ctx, observed, true)

	current, _ := manager.Get(created.ID)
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
	created, err := manager.Create(ctx, CreateRequest{Command: []string{"bash"}, TTY: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(ctx, created.ID)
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
	if current, _ := manager.Get(created.ID); current.Status != StatusLost {
		t.Fatalf("after its live scope was observed: %s", current.Status)
	}
}
