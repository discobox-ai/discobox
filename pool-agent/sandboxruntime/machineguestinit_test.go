package sandboxruntime

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

// A start whose placement reaches the guest while its init is down for a
// moment, as archil's supervisor runs systemd again within seconds of its
// ending (#2276), waits for the init and places again: the start succeeds,
// and nothing records the guest lost, so the next start is not refused.
func TestAStartWaitsOutAMomentWithoutTheGuestsInit(t *testing.T) {
	f, inst := freezeFixture(t, nil, "sbx_40")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_40", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents(inst.Name)
	f.driver.applyGaps.Store(1)
	if err := r.StartSandbox(ctx, "sbx_40", nil); err != nil {
		t.Fatalf("start through a moment without the guest's init: %v", err)
	}
	events := f.driver.takeEvents(inst.Name)
	gap := slices.Index(events, "apply in an init gap")
	if gap < 0 || !slices.Contains(events[gap+1:], "apply") {
		t.Fatalf("events %v: want the apply that met the gap, then an apply that ran", events)
	}
	requireGuestRepair(t, r, "sbx_40", false)
	if err := r.StopSandbox(ctx, "sbx_40", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.StartSandbox(ctx, "sbx_40", nil); err != nil {
		t.Fatalf("the next start: %v", err)
	}
}

// A guest whose init stays gone past the wait is recorded lost, with why in
// the log, and every later start is refused with the repair it needs, even
// once the init would answer: only a repair clears it (ADR 26-12-07-469).
func TestAGuestInitThatStaysGoneNeedsARepair(t *testing.T) {
	shortenGuestInitWait(t, 50*time.Millisecond)
	logged := captureLog(t)
	f, _ := freezeFixture(t, nil, "sbx_41")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_41", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.initGone.Store(true)
	err := r.StartSandbox(ctx, "sbx_41", nil)
	if err == nil || !strings.Contains(err.Error(), "admin box repair sbx_41") {
		t.Fatalf("start of a guest whose init stays gone = %v, want the repair it needs", err)
	}
	requireGuestRepair(t, r, "sbx_41", true)
	line := logged.String()
	if !strings.Contains(line, "needs a repair") || !strings.Contains(line, "sandboxId=sbx_41") || !strings.Contains(line, "systemd is not running in the guest") {
		t.Fatalf("the recorded loss is not logged with the sandbox and its cause: %q", line)
	}
	if !strings.Contains(line, "start failed") {
		t.Fatalf("the failed start is not logged: %q", line)
	}

	f.driver.initGone.Store(false)
	before := len(logged.String())
	if err := r.StartSandbox(ctx, "sbx_41", nil); err == nil || !strings.Contains(err.Error(), "admin box repair sbx_41") {
		t.Fatalf("a later start = %v, want it refused until a repair", err)
	}
	if line := logged.String()[before:]; !strings.Contains(line, "start failed") || !strings.Contains(line, "admin box repair sbx_41") {
		t.Fatalf("a start refused for the repair it needs is not logged: %q", line)
	}
}

// A guest that stops answering while the start waits for its init has not
// said its init is gone: the start's outcome is not known, and nothing that
// needs a repair is recorded (ADR 26-12-12-853 §1).
func TestAGuestThatStopsAnsweringWhileItsInitIsAwaitedIsStalled(t *testing.T) {
	shortenGuestInitWait(t, 50*time.Millisecond)
	f, _ := freezeFixture(t, nil, "sbx_45")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_45", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.applyGaps.Store(1)
	f.driver.guestSilent.Store(true)
	err := r.StartSandbox(ctx, "sbx_45", nil)
	if !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("start of a guest that stopped answering = %v, want it stalled", err)
	}
	requireGuestRepair(t, r, "sbx_45", false)
}

// A start whose caller goes away while it waits for the guest's init records
// nothing: a caller gone says nothing of the guest.
func TestACallerGoneWhileWaitingForTheGuestsInitRecordsNothing(t *testing.T) {
	shortenGuestInitWait(t, time.Minute)
	f, _ := freezeFixture(t, nil, "sbx_42")
	r := f.runtime
	if err := r.StopSandbox(context.Background(), "sbx_42", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.initGone.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := r.StartSandbox(ctx, "sbx_42", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("start whose caller left while it waited = %v, want its deadline", err)
	}
	requireGuestRepair(t, r, "sbx_42", false)
}

// A power-down on the sandbox's own request logs how it ended: a stop that
// lands, or one that does not, so a power-down never ends unseen.
func TestAPowerDownLogsHowItEnded(t *testing.T) {
	logged := captureLog(t)
	f, _ := freezeFixture(t, nil, "sbx_43")
	if _, err := f.runtime.PowerDownSandbox(context.Background(), "sbx_43", PowerDownIdle); err != nil {
		t.Fatal(err)
	}
	if line := logged.String(); !strings.Contains(line, "stopped sandbox on its own request") || !strings.Contains(line, "sandboxId=sbx_43") {
		t.Fatalf("an idle power-down's stop is not logged: %q", line)
	}

	f2, _ := freezeFixture(t, nil, "sbx_44")
	ctx, cancel := context.WithCancel(context.Background())
	f2.driver.shutdownRefused.Store(true)
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	f2.driver.killHangs = hang
	reached := make(chan struct{}, 1)
	f2.driver.killReached = reached
	go func() {
		// Cancel once the forced stop is reached, however long the steps
		// before it take on a loaded machine.
		select {
		case <-reached:
		case <-time.After(time.Minute):
		}
		cancel()
	}()
	if _, err := f2.runtime.PowerDownSandbox(ctx, "sbx_44", PowerDownIdle); err == nil {
		t.Fatal("a power-down whose stop never landed succeeded")
	}
	if line := logged.String(); !strings.Contains(line, "ended in neither a freeze nor a stop") || !strings.Contains(line, "sandboxId=sbx_44") {
		t.Fatalf("a power-down that did not stop the sandbox is not logged: %q", line)
	}
}

func shortenGuestInitWait(t *testing.T, d time.Duration) {
	t.Helper()
	previous := guestInitWait
	guestInitWait = d
	t.Cleanup(func() { guestInitWait = previous })
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	logged := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logged
}

func requireGuestRepair(t *testing.T, r *MachineSandboxRuntime, sandboxID string, want bool) {
	t.Helper()
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok {
		t.Fatalf("read %s's machine record: ok=%v err=%v", sandboxID, ok, err)
	}
	if record.GuestRepairNeeded != want {
		t.Fatalf("%s's guestRepairNeeded = %v, want %v", sandboxID, record.GuestRepairNeeded, want)
	}
}
