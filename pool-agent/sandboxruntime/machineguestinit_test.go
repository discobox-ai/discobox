package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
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

// A start whose apply the guest's systemd ends or re-executes under (#2287)
// places again once the init answers: the start succeeds, the retry is
// logged, and the guest is not recorded lost. archil's supervisor runs an
// ended systemd again within seconds, and its job then reads canceled; a
// dpkg recovery configuring systemd re-executes it, and the bus drops.
func TestAStartWhoseApplyTheGuestsInitEndsUnderIsPlacedAgain(t *testing.T) {
	for i, stderr := range []string{
		"Job for discobox-wire-in-place.service canceled.",
		"Reload daemon failed: Transport endpoint is not connected",
		"D-Bus connection terminated while waiting for jobs",
	} {
		t.Run(stderr, func(t *testing.T) {
			logged := captureLog(t)
			id := fmt.Sprintf("sbx_45%d", i)
			f, inst := freezeFixture(t, nil, id)
			ctx := context.Background()
			r := f.runtime
			if err := r.StopSandbox(ctx, id, nil); err != nil {
				t.Fatal(err)
			}
			f.driver.takeEvents(inst.Name)
			f.driver.applyInitEndsStderr = stderr
			f.driver.applyInitEnds.Store(1)
			if err := r.StartSandbox(ctx, id, nil); err != nil {
				t.Fatalf("start whose apply the guest's init ended under: %v", err)
			}
			events := f.driver.takeEvents(inst.Name)
			cut := slices.Index(events, "apply under an ending init")
			if cut < 0 || !slices.Contains(events[cut+1:], "apply") {
				t.Fatalf("events %v: want the apply the init ended under, then an apply that ran", events)
			}
			requireGuestRepair(t, r, id, false)
			if line := logged.String(); !strings.Contains(line, "ended or re-executed under provision apply") || !strings.Contains(line, "placing it again") {
				t.Fatalf("the retry is not logged: %q", line)
			}
		})
	}
}

// An apply the guest's systemd ends under at every placement fails the start
// with apply's own failure once place has tried guestInitPlacements times,
// and records nothing lost: the init answered each time.
func TestAnApplyCutShortAtEveryPlacementFailsTheStart(t *testing.T) {
	f, inst := freezeFixture(t, nil, "sbx_46")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_46", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents(inst.Name)
	f.driver.applyInitEnds.Store(guestInitPlacements)
	err := r.StartSandbox(ctx, "sbx_46", nil)
	if err == nil || !strings.Contains(err.Error(), "Job for discobox-wire-in-place.service canceled.") || strings.Contains(err.Error(), "admin box repair") {
		t.Fatalf("start whose every apply was cut short = %v, want apply's failure, with no repair", err)
	}
	if got := countEvents(f.driver.takeEvents(inst.Name), "apply under an ending init"); got != guestInitPlacements {
		t.Fatalf("applies cut short = %d, want %d", got, guestInitPlacements)
	}
	requireGuestRepair(t, r, "sbx_46", false)
}

// Only apply's own systemctl step failing on a canceled job or a dropped
// bus is its init cut short: the same words in an apply that failed on
// anything else, as a feature or a dead mount printed them, are not, and
// that failure is returned as it is.
func TestApplyInitCutShortReadsOnlyApplysFailingSystemctl(t *testing.T) {
	for _, c := range []struct {
		stderr string
		want   bool
	}{
		{"Job for discobox-wire-in-place.service canceled.\ndiscobox-provision: systemctl start discobox-wire-in-place.service: exit status 1", true},
		{"Reload daemon failed: Transport endpoint is not connected\ndiscobox-provision: systemctl daemon-reload: exit status 1", true},
		// What systemd 263's systemctl printed when PID 1 re-executed
		// under its start, on an archil guest.
		{"D-Bus connection terminated while waiting for jobs.\nFailed to wait for response: Connection reset by peer\ndiscobox-provision: systemctl start discobox-wire-in-place.service: exit status 1", true},
		{"Job for discobox-wire-in-place.service failed because the control process exited with error code.\nSee \"systemctl status discobox-wire-in-place.service\" and \"journalctl -xeu discobox-wire-in-place.service\" for details.\ndiscobox-provision: systemctl start discobox-wire-in-place.service: exit status 1", false},
		{"feature foo: D-Bus connection terminated\ndiscobox-provision: feature foo failed", false},
		{"ls: cannot access '/mnt/fuse': Transport endpoint is not connected\ndiscobox-provision: feature foo failed", false},
		{"Job for discobox-wire-in-place.service canceled.", false},
		{"", false},
	} {
		if got := applyInitCutShort(c.stderr); got != c.want {
			t.Errorf("applyInitCutShort(%q) = %v, want %v", c.stderr, got, c.want)
		}
	}
}

func countEvents(events []string, event string) int {
	n := 0
	for _, e := range events {
		if e == event {
			n++
		}
	}
	return n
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

// A start whose apply finds systemd's bus refusing it once, after apply's
// own wait let a systemd that was stopping through (#2443), restarts the
// machine and places again: one refusal straight after a start is not a
// lost init. The start succeeds, and nothing records the guest lost.
func TestOneBusRefusalAfterAStartIsPlacedAgainNotRecordedLost(t *testing.T) {
	shortenGuestInitWait(t, 5*time.Second)
	logged := captureLog(t)
	f, inst := freezeFixture(t, nil, "sbx_47")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_47", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents(inst.Name)
	f.driver.applyBusRefusals.Store(1)
	err := r.StartSandbox(ctx, "sbx_47", nil)
	requireGuestRepair(t, r, "sbx_47", false)
	if err != nil {
		t.Fatalf("start through one refused bus: %v", err)
	}
	events := f.driver.takeEvents(inst.Name)
	refused := slices.Index(events, "apply refused by the bus")
	if refused < 0 || !slices.Contains(events[refused+1:], "boot") || !slices.Contains(events[refused+1:], "apply") {
		t.Fatalf("events %v: want the apply the bus refused, then a boot, then an apply that ran", events)
	}
	if line := logged.String(); !strings.Contains(line, "refused its bus") {
		t.Fatalf("the restart is not logged: %q", line)
	}
}

// A bus that refuses apply again after the machine was restarted for it is
// an init that runs and does not answer: the guest is recorded lost, with
// the repair it needs, after one restart and no more.
func TestABusRefusedAgainAfterARestartIsRecordedLost(t *testing.T) {
	f, inst := freezeFixture(t, nil, "sbx_48")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_48", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents(inst.Name)
	f.driver.applyBusRefusals.Store(3)
	err := r.StartSandbox(ctx, "sbx_48", nil)
	if err == nil || !strings.Contains(err.Error(), "admin box repair") || !strings.Contains(err.Error(), "Connection refused") {
		t.Fatalf("start whose bus refused apply again after a restart = %v, want the repair, with the refusal", err)
	}
	if got := countEvents(f.driver.takeEvents(inst.Name), "apply refused by the bus"); got != 2 {
		t.Fatalf("applies the bus refused = %d, want 2: one, then one after the restart", got)
	}
	requireGuestRepair(t, r, "sbx_48", true)
}

// An apply under way when the start's caller goes (the server's channel
// dropped as it restarted) runs to its end rather than be killed part way,
// which left `apply --restart-agent`'s guest half wired (#2443): it is
// recorded placed, and nothing records the guest lost.
func TestAnApplyRunsOnPastItsStartsCaller(t *testing.T) {
	f, inst := freezeFixture(t, nil, "sbx_49")
	r := f.runtime
	if err := r.StopSandbox(context.Background(), "sbx_49", nil); err != nil {
		t.Fatal(err)
	}
	// Placed in another instance, so this start's placement moved and
	// applies with the agent restarted.
	if err := r.writePlaced("sbx_49", placedRecord{Container: "another"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.driver.applying = func(machine.Machine) { cancel() }
	err := r.StartSandbox(ctx, "sbx_49", nil)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "provision sandbox") {
		t.Fatalf("start whose caller went during its apply = %v, want its cancellation after the apply", err)
	}
	if placed, ok, err := r.readPlaced("sbx_49"); err != nil || !ok || placed.Container != inst.ID {
		t.Fatalf("placement after an apply that ran on = %+v, %v, %v; want it recorded", placed, ok, err)
	}
	requireGuestRepair(t, r, "sbx_49", false)
}
