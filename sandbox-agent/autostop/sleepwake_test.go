package autostop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeRequest puts a sleep or wake file in place dated at.
func writeRequest(t *testing.T, dir, name string, at time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("note"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEvaluateReportsIdleSleepAndTheNextWake(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	if state := p.Evaluate(context.Background(), epoch.Add(time.Minute)); state.Idle || !state.Sleep.IsZero() || !state.NextWake.IsZero() {
		t.Fatalf("state = %+v, want nothing to report", state)
	}
	writeRequest(t, p.sleepDir, "agent", epoch.Add(2*time.Minute))
	writeRequest(t, p.wakeDir, "ci", epoch.Add(3*time.Hour))
	writeRequest(t, p.wakeDir, "review", epoch.Add(time.Hour))
	writeRequest(t, p.wakeDir, "past", epoch.Add(-time.Hour))
	writeRequest(t, p.wakeDir, ".draft", epoch.Add(30*time.Minute))
	state := p.Evaluate(context.Background(), epoch.Add(30*time.Minute))
	if state.Idle {
		t.Fatal("pending sleep must suppress idle shutdown")
	}
	if state.Sleep.Name != "agent" {
		t.Fatalf("sleep = %+v, want the agent's request", state.Sleep)
	}
	if state.NextWake.Name != "review" || !state.NextWake.At.Equal(epoch.Add(time.Hour)) {
		t.Fatalf("next wake = %+v, want the earliest one in the future, ignoring dot files and past ones", state.NextWake)
	}
}

// A client who attached since the idle report must not be cut off.
func TestConfirmIdleRefusesASandboxThatIsNoLongerIdle(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	c.Set(epoch.Add(31 * time.Minute))
	if _, err := p.Confirm(context.Background(), ReasonIdle); err != nil {
		t.Fatalf("confirm idle = %v, want confirmed", err)
	}
	release := p.Hold("attach to exec primary")
	defer release()
	if _, err := p.Confirm(context.Background(), ReasonIdle); !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("confirm idle with a client connected = %v, want ErrNotConfirmed", err)
	}
}

// A frozen sandbox keeps /run, so a confirmed sleep must consume its request
// or the sandbox would resume straight into another sleep.
func TestConfirmSleepConsumesEveryPendingRequest(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	if _, err := p.Confirm(context.Background(), ReasonSleep); !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("confirm sleep with none pending = %v, want ErrNotConfirmed", err)
	}
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	writeRequest(t, p.sleepDir, "other", epoch.Add(-SleepGrace))
	if _, err := p.Confirm(context.Background(), ReasonSleep); err != nil {
		t.Fatalf("confirm sleep = %v", err)
	}
	if state := p.Evaluate(context.Background(), epoch); !state.Sleep.IsZero() {
		t.Fatalf("sleep = %+v after confirming, want consumed", state.Sleep)
	}
	if _, err := p.Confirm(context.Background(), ReasonSleep); !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("second confirm = %v, want ErrNotConfirmed", err)
	}
}

// A wake that fell due while the sandbox ran is still owed: it is what the
// confirmation hands over, ahead of any later one.
func TestConfirmCarriesTheEarliestPendingWakeDueOnesFirst(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	writeRequest(t, p.wakeDir, "later", epoch.Add(time.Hour))
	if wake, err := p.Confirm(context.Background(), ReasonSleep); err != nil || wake.Name != "later" {
		t.Fatalf("confirm = %+v, %v, want the future wake", wake, err)
	}
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	writeRequest(t, p.wakeDir, "missed", epoch.Add(-time.Hour))
	if wake, err := p.Confirm(context.Background(), ReasonSleep); err != nil || wake.Name != "missed" {
		t.Fatalf("confirm = %+v, %v, want the due wake no boot handed over", wake, err)
	}
}

func TestTakeDueWakesMovesThemAsideOldestFirst(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	writeRequest(t, p.wakeDir, "second", epoch.Add(-time.Minute))
	writeRequest(t, p.wakeDir, "first", epoch.Add(-time.Hour))
	writeRequest(t, p.wakeDir, "future", epoch.Add(time.Hour))
	paths, err := p.TakeDueWakes()
	if err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(p.wakeDir, WakeDoneDir)
	want := []string{filepath.Join(done, "first"), filepath.Join(done, "second")}
	if len(paths) != 2 || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if data, err := os.ReadFile(paths[0]); err != nil || string(data) != "note" {
		t.Fatalf("handed-over wake = %q, %v, want its note kept", data, err)
	}
	if paths, err := p.TakeDueWakes(); err != nil || len(paths) != 0 {
		t.Fatalf("second take = %v, %v, want nothing: a wake is handed over once", paths, err)
	}
	if state := p.Evaluate(context.Background(), epoch); state.NextWake.Name != "future" {
		t.Fatalf("next wake = %+v, want the future one left in place", state.NextWake)
	}
}

// A note for the next start is handed over with the wakes that fell due, in
// time order, by the boot that comes next whatever started it, and asks for no
// start of its own (ADR 26-11-17-583).
func TestTakeDueWakesHandsOverTheNotesForTheNextStart(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	next := filepath.Join(p.wakeDir, WakeNextDir)
	writeRequest(t, next, "done-for-now", epoch.Add(-time.Minute))
	writeRequest(t, p.wakeDir, "check-ci", epoch.Add(-time.Hour))
	writeRequest(t, p.wakeDir, "future", epoch.Add(time.Hour))
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	if wake, err := p.Confirm(context.Background(), ReasonSleep); err != nil || wake.Name != "check-ci" {
		t.Fatalf("confirm = %+v, %v, want the due wake: a note is not one", wake, err)
	}
	paths, err := p.TakeDueWakes()
	if err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(p.wakeDir, WakeDoneDir)
	want := []string{filepath.Join(done, "check-ci"), filepath.Join(done, "done-for-now")}
	if len(paths) != 2 || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if left := ReadRequests(next); len(left) != 0 {
		t.Fatalf("notes left = %v, want every one handed over", left)
	}
}

// A note does not ask for a start: alone, it leaves the confirmation with no
// wake to schedule, so a box that sleeps with one stays asleep.
func TestANoteAloneSchedulesNoStart(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	writeRequest(t, filepath.Join(p.wakeDir, WakeNextDir), "sleep", epoch)
	if state := p.Evaluate(context.Background(), epoch); !state.NextWake.IsZero() {
		t.Fatalf("next wake = %+v, want none", state.NextWake)
	}
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	if wake, err := p.Confirm(context.Background(), ReasonSleep); err != nil || !wake.IsZero() {
		t.Fatalf("confirm = %+v, %v, want no wake", wake, err)
	}
}

// A pending "sleep" wake and a later "sleep" note handed over together both
// reach .done: the note steps aside to a free name rather than overwrite.
func TestANoteNamedLikeADueWakeIsNotLost(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	writeRequest(t, p.wakeDir, "sleep", epoch.Add(-time.Hour))
	writeRequest(t, p.wakeDir, "sleep.1", epoch.Add(-time.Hour))
	writeRequest(t, filepath.Join(p.wakeDir, WakeNextDir), "sleep", epoch.Add(-time.Minute))
	paths, err := p.TakeDueWakes()
	if err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(p.wakeDir, WakeDoneDir)
	if len(paths) != 3 || paths[2] != filepath.Join(done, "sleep.2") {
		t.Fatalf("paths = %v, want the note last, at sleep.2", paths)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("handed over %s, which is not there: %v", path, err)
		}
	}
}

func TestRunNeverPowersOffOnceTheControlPlaneHoldsThePower(t *testing.T) {
	c := &clock{now: epoch}
	p, calls, _ := runPolicy(t, c, nil, func() error { return nil })
	p.SetControlPlanePower(true)
	c.Set(epoch.Add(time.Hour))
	select {
	case <-calls:
		t.Fatal("powered off while the control plane holds the power")
	case <-time.After(50 * time.Millisecond):
	}
	if state, ok := p.Status(context.Background()); !ok || !state.Idle || !state.ControlPlanePower {
		t.Fatalf("status = %+v, %v, want idle reported for the control plane", state, ok)
	}
}

// Before the control plane holds the power, a sleep is still honored the only
// way the sandbox can: a power-off now, the request consumed.
func TestRunPowersOffOnASleepRequestWithoutTheControlPlane(t *testing.T) {
	c := &clock{now: epoch}
	p, calls, _ := runPolicy(t, c, nil, func() error { return nil })
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	select {
	case <-calls:
	case <-time.After(2 * time.Second):
		t.Fatal("never powered off on a sleep request")
	}
	if state := p.Evaluate(context.Background(), epoch); !state.Sleep.IsZero() {
		t.Fatalf("sleep = %+v after powering off, want consumed", state.Sleep)
	}
}

// The agent restarting within a boot takes nothing: the wakes it would move
// aside are for a primary launch that is not coming (ADR 26-10-16-337 §7).
func TestTakeDueWakesHandsOverOncePerBoot(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	if paths, err := p.TakeDueWakes(); err != nil || len(paths) != 0 {
		t.Fatalf("first take = %v, %v, want nothing due", paths, err)
	}
	writeRequest(t, p.wakeDir, "fell-due-while-running", epoch.Add(-time.Minute))
	again := New(Config{LeaseDir: p.leaseDir, SleepDir: p.sleepDir, WakeDir: p.wakeDir, ControlPlaneMarker: p.controlPlaneMarker, HandoverMarker: p.handoverMarker, Now: c.Now})
	if paths, err := again.TakeDueWakes(); err != nil || len(paths) != 0 {
		t.Fatalf("take after an agent restart = %v, %v, want nothing: this boot already handed over", paths, err)
	}
	if len(ReadRequests(p.wakeDir)) != 1 {
		t.Fatal("the wake that fell due while running was moved aside")
	}
}

func TestTheControlPlaneMarkerFollowsTheHandover(t *testing.T) {
	p := newPolicy(t, &clock{now: epoch}, nil)
	// At boot nothing has made its directory yet.
	p.controlPlaneMarker = filepath.Join(t.TempDir(), "fresh-run", "discobox", "control-plane-power")
	p.SetControlPlanePower(true)
	if _, err := os.Stat(p.controlPlaneMarker); err != nil {
		t.Fatalf("marker missing after the handover: %v", err)
	}
	p.SetControlPlanePower(false)
	if _, err := os.Stat(p.controlPlaneMarker); !os.IsNotExist(err) {
		t.Fatalf("marker still there after the power was taken back: %v", err)
	}
}

// A thaw sets aside the wakes now due though this boot already handed its
// wakes over: the wake that brought a frozen sandbox back would otherwise be
// returned by its next power-down and undo its next sleep at once
// (ADR 26-10-16-420 §4).
func TestResumedSetsAsideTheWakesDueWithinABoot(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	if _, err := p.TakeDueWakes(); err != nil {
		t.Fatal(err)
	}
	writeRequest(t, p.wakeDir, "check-ci", epoch.Add(-time.Minute))
	writeRequest(t, p.wakeDir, "later", epoch.Add(time.Hour))
	// The thaw is the next start a note was kept for.
	writeRequest(t, filepath.Join(p.wakeDir, WakeNextDir), "sleep", epoch.Add(-30*time.Second))
	paths, err := p.Resumed(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(p.wakeDir, WakeDoneDir)
	if want := []string{filepath.Join(done, "check-ci"), filepath.Join(done, "sleep")}; len(paths) != 2 || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	wake, err := p.Confirm(context.Background(), ReasonSleep)
	if err != nil {
		t.Fatal(err)
	}
	if wake.Name != "later" {
		t.Fatalf("the next sleep's confirmation carries %+v, want the future wake alone", wake)
	}
}

// A thaw is a start for the idle clock: a sandbox frozen for longer than its
// idle timeout is not idle the moment it thaws (ADR 26-10-16-420 §4).
func TestResumedRestartsTheIdleClock(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	c.Set(epoch.Add(3 * time.Hour))
	if !p.Evaluate(context.Background(), c.Now()).Idle {
		t.Fatal("not idle three hours after the agent's start")
	}
	if _, err := p.Resumed(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if state := p.Evaluate(context.Background(), c.Now()); state.Idle {
		t.Fatalf("idle the moment it thawed: %+v", state)
	}
	if _, err := p.Confirm(context.Background(), ReasonIdle); !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("confirm idle just after a thaw = %v, want ErrNotConfirmed", err)
	}
}

// The pool starts a frozen sandbox at the wake its confirmation carried, and
// that time reaches the control plane as an RFC 3339 date-time with whole
// seconds (what every generated client on the way encodes). A thaw at that
// instant still has to set aside the wake that brought it back, or the next
// sleep's confirmation carries it again and the sandbox is started the moment
// it goes down.
func TestResumedAtTheConfirmedWakeSetsItAside(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	if _, err := p.TakeDueWakes(); err != nil {
		t.Fatal(err)
	}
	// discobox-power dates a wake at now plus the duration asked for, to the
	// nanosecond.
	writeRequest(t, p.wakeDir, "sleep", epoch.Add(2*time.Minute+561*time.Millisecond))
	writeRequest(t, p.sleepDir, "agent", epoch.Add(-SleepGrace))
	wake, err := p.Confirm(context.Background(), ReasonSleep)
	if err != nil {
		t.Fatal(err)
	}
	onTheWire, err := time.Parse(time.RFC3339, wake.At.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	c.Set(onTheWire)
	paths, err := p.Resumed(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 {
		t.Fatalf("a thaw at the confirmed wake %s set aside %v, want the wake dated %s", onTheWire.Format(time.RFC3339Nano), paths, wake.At.Format(time.RFC3339Nano))
	}
}

// The control plane starts a sandbox for a wake once its own clock reaches it.
// A pool whose clock runs behind the control plane's is a thaw or a boot made
// for a wake not yet due by the sandbox's clock: that wake is still set aside,
// or the next sleep's confirmation hands it back as due and undoes the sleep
// (ADR 26-12-05-903 §§2–3).
func TestAStartForAWakeSetsItAsideWhenTheSandboxClockIsBehind(t *testing.T) {
	for _, start := range []struct {
		name string
		run  func(*Policy) ([]string, error)
	}{
		{"thaw", func(p *Policy) ([]string, error) { return p.Resumed(epoch) }},
		{"boot", func(p *Policy) ([]string, error) {
			if paths, err := p.TakeDueWakes(); err != nil || len(paths) != 0 {
				return paths, err
			}
			// The primary has not launched yet: its launch takes the wake.
			return p.Woken(epoch, func([]string) bool { return true })
		}},
	} {
		t.Run(start.name, func(t *testing.T) {
			// The sandbox's clock reads five seconds behind the control
			// plane's, which started it at the wake's own time.
			c := &clock{now: epoch.Add(-5 * time.Second)}
			p := newPolicy(t, c, nil)
			writeRequest(t, p.wakeDir, "check-ci", epoch)
			paths, err := start.run(p)
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(p.wakeDir, WakeDoneDir, "check-ci"); len(paths) != 1 || paths[0] != want {
				t.Fatalf("paths = %v, want %v: the start was made for that wake", paths, want)
			}
			writeRequest(t, p.sleepDir, "agent", c.Now().Add(-SleepGrace))
			wake, err := p.Confirm(context.Background(), ReasonSleep)
			if err != nil {
				t.Fatal(err)
			}
			if !wake.IsZero() {
				t.Fatalf("the next sleep's confirmation carries %+v, want no wake", wake)
			}
		})
	}
}

// A boot whose primary already launched without the wake its start was made
// for keeps that wake as a note for the next start: it no longer asks for a
// start, so the next sleep is kept, and the next start hands it over
// (ADR 26-12-05-903 §3). A note already waiting under its name is not
// replaced.
func TestAWakeTheBootsPrimaryMissedIsKeptForTheNextStart(t *testing.T) {
	c := &clock{now: epoch.Add(-5 * time.Second)}
	p := newPolicy(t, c, nil)
	if _, err := p.TakeDueWakes(); err != nil {
		t.Fatal(err)
	}
	writeRequest(t, p.wakeDir, "sleep", epoch)
	writeRequest(t, p.wakeDir, "later", epoch.Add(time.Hour))
	next := filepath.Join(p.wakeDir, WakeNextDir)
	writeRequest(t, next, "sleep", epoch.Add(-time.Minute))
	var offered []string
	paths, err := p.Woken(epoch, func(paths []string) bool {
		offered = paths
		return false
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(p.wakeDir, WakeDoneDir, "sleep"); len(offered) != 1 || offered[0] != want {
		t.Fatalf("offered %v to the handover, want %v", offered, want)
	}
	if want := filepath.Join(next, "sleep.1"); len(paths) != 1 || paths[0] != want {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if _, err := os.Stat(filepath.Join(p.wakeDir, WakeDoneDir, "sleep")); !os.IsNotExist(err) {
		t.Fatalf("the missed wake is still in %s: %v", WakeDoneDir, err)
	}
	notes := ReadRequests(next)
	if len(notes) != 2 {
		t.Fatalf("notes for the next start = %+v, want the old note and the missed wake", notes)
	}
	writeRequest(t, p.sleepDir, "agent", c.Now().Add(-SleepGrace))
	wake, err := p.Confirm(context.Background(), ReasonSleep)
	if err != nil {
		t.Fatal(err)
	}
	if wake.Name != "later" {
		t.Fatalf("the next sleep's confirmation carries %+v, want the future wake alone", wake)
	}
	// The next start hands both over, oldest first.
	c.Set(epoch.Add(time.Minute))
	handed, err := p.Resumed(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(p.wakeDir, WakeDoneDir)
	if want := []string{filepath.Join(done, "sleep"), filepath.Join(done, "sleep.1")}; len(handed) != 2 || handed[0] != want[0] || handed[1] != want[1] {
		t.Fatalf("the next start handed over %v, want %v", handed, want)
	}
}

// A start's wake sets aside only what was due by it: a later wake is the
// sandbox's next, and a start no wake made judges by the sandbox's own clock
// (ADR 26-12-05-903 §§2–3).
func TestAStartForAWakeLeavesTheWakesNotDueByIt(t *testing.T) {
	c := &clock{now: epoch.Add(-5 * time.Second)}
	p := newPolicy(t, c, nil)
	writeRequest(t, p.wakeDir, "check-ci", epoch)
	writeRequest(t, p.wakeDir, "later", epoch.Add(time.Second))
	if paths, err := p.Resumed(time.Time{}); err != nil || len(paths) != 0 {
		t.Fatalf("a thaw no wake made set aside %v, %v; want nothing", paths, err)
	}
	if paths, err := p.Woken(time.Time{}, func([]string) bool { return true }); err != nil || len(paths) != 0 {
		t.Fatalf("a boot with no wake named set aside %v, %v; want nothing", paths, err)
	}
	paths, err := p.Woken(epoch, func([]string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(p.wakeDir, WakeDoneDir, "check-ci"); len(paths) != 1 || paths[0] != want {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if wakes := ReadRequests(p.wakeDir); len(wakes) != 1 || wakes[0].Name != "later" {
		t.Fatalf("pending wakes = %+v, want later alone", wakes)
	}
}

// The control plane's wake time crosses the API in whole seconds, while
// discobox-power --in dates a wake file to the nanosecond: a wake in the same
// second as the start's wakeAt is the one it was made for, and one in the next
// second is not (ADR 26-12-05-903, sandbox-agent REVIEW.md).
func TestAStartForAWakeMatchesItAtWholeSeconds(t *testing.T) {
	for _, start := range []struct {
		name string
		run  func(*Policy) ([]string, error)
	}{
		{"thaw", func(p *Policy) ([]string, error) { return p.Resumed(epoch) }},
		{"boot", func(p *Policy) ([]string, error) { return p.Woken(epoch, func([]string) bool { return true }) }},
	} {
		t.Run(start.name, func(t *testing.T) {
			c := &clock{now: epoch.Add(-5 * time.Second)}
			p := newPolicy(t, c, nil)
			writeRequest(t, p.wakeDir, "check-ci", epoch.Add(400*time.Millisecond))
			writeRequest(t, p.wakeDir, "next", epoch.Add(time.Second))
			paths, err := start.run(p)
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(p.wakeDir, WakeDoneDir, "check-ci"); len(paths) != 1 || paths[0] != want {
				t.Fatalf("paths = %v, want %v", paths, want)
			}
			if wakes := ReadRequests(p.wakeDir); len(wakes) != 1 || wakes[0].Name != "next" {
				t.Fatalf("pending wakes = %+v, want next alone", wakes)
			}
		})
	}
}
