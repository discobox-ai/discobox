package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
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

// A guest whose init is recorded lost has what its driver reports of it
// logged with the sandbox, before a repair wipes it (#2283): on archil the
// supervisor's state, events and logs of the service that runs systemd.
func TestALostGuestInitLogsItsDriversReport(t *testing.T) {
	shortenGuestInitWait(t, 50*time.Millisecond)
	logged := captureLog(t)
	f, lost := freezeFixture(t, nil, "sbx_46")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_46", nil); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	report := func(inst machine.Instance) (machine.Report, error) {
		asked.Add(1)
		if inst.Name != lost.Name {
			return machine.Report{}, fmt.Errorf("reported %s, want %s", inst.Name, lost.Name)
		}
		return machine.Report{Components: []machine.Component{{
			Kind:    machine.ComponentGuestInit,
			Name:    "disco-vm-systemd",
			Health:  machine.HealthDown,
			Summary: "failed: exit-code",
			Details: []machine.Detail{
				{Name: "state", Source: "archil-client services get disco-vm-systemd", MediaType: "application/json", Text: `{"enabled":true,"restarts":1}`},
				{Name: "events", MediaType: "application/x-ndjson", Text: `{"service":"disco-vm-systemd","event":"failed","message":"exit-code"}`},
				{Name: "logs", Error: "exit status 1", Text: "no logs"},
			},
		}}}, nil
	}
	f.driver.report.Store(&report)
	f.driver.initGone.Store(true)
	err := r.StartSandbox(ctx, "sbx_46", nil)
	if err == nil || !strings.Contains(err.Error(), "admin box repair sbx_46") {
		t.Fatalf("start of a guest whose init stays gone = %v, want the repair it needs", err)
	}
	requireGuestRepair(t, r, "sbx_46", true)
	if asked.Load() != 1 {
		t.Fatalf("the driver's report was read %d times, want once", asked.Load())
	}
	lines := logLines(logged, "as its driver reports it")
	if len(lines) != 4 {
		t.Fatalf("want the component and its three details logged, a record each: %q", lines)
	}
	for _, want := range [][]string{
		{"sandboxId=sbx_46", "kind=guest-init", "name=disco-vm-systemd", "health=down", `summary="failed: exit-code"`},
		{"sandboxId=sbx_46", "name=disco-vm-systemd", "detail=state", `text="{\"enabled\":true,\"restarts\":1}"`},
		{"sandboxId=sbx_46", "name=disco-vm-systemd", "detail=events", `\"event\":\"failed\"`},
		{"sandboxId=sbx_46", "name=disco-vm-systemd", "detail=logs", `error="exit status 1"`, `text="no logs"`},
	} {
		if !slices.ContainsFunc(lines, func(l string) bool {
			return !slices.ContainsFunc(want, func(w string) bool { return !strings.Contains(l, w) })
		}) {
			t.Fatalf("no record of the lost guest's report holds all of %q: %q", want, lines)
		}
	}
}

// A detail as long as a driver keeps (machine.ReportDetailLimit), of the
// bytes the text handler writes longest (a control byte as \xNN), with
// an error and a summary as long, is logged in records journald keeps
// whole (within its default LineMax, 48K), each with the sandbox and the
// detail's end: a line it split would start an entry with the guest's own
// text, and no sandbox.
func TestALostGuestInitLogsALongDetailBounded(t *testing.T) {
	shortenGuestInitWait(t, 50*time.Millisecond)
	logged := captureLog(t)
	f, _ := freezeFixture(t, nil, "sbx_48")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_48", nil); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("\x1b", machine.ReportDetailLimit-len("the last line")) + "the last line"
	report := func(machine.Instance) (machine.Report, error) {
		return machine.Report{Components: []machine.Component{{
			Kind: machine.ComponentGuestInit, Name: "disco-vm-systemd", Health: machine.HealthDown, Summary: long,
			Details: []machine.Detail{{Name: "logs", Text: long, Error: long}},
		}}}, nil
	}
	f.driver.report.Store(&report)
	f.driver.initGone.Store(true)
	if err := r.StartSandbox(ctx, "sbx_48", nil); err == nil {
		t.Fatal("start of a guest whose init stays gone succeeded")
	}
	const journalLineMax = 48 << 10
	lines := logLines(logged, "as its driver reports it")
	if len(lines) != 2 {
		t.Fatalf("want the component and its detail logged, a record each: %d records", len(lines))
	}
	for _, l := range lines {
		if len(l) >= journalLineMax || !strings.Contains(l, "sandboxId=sbx_48") || !strings.Contains(l, "the last line") {
			t.Fatalf("a record is logged in %d bytes, want under %d, with the sandbox and the text's end: %.200q", len(l), journalLineMax, l)
		}
	}
}

// logLines is the records logged that hold want.
func logLines(logged *lockedBuffer, want string) []string {
	var lines []string
	for l := range strings.SplitSeq(logged.String(), "\n") {
		if strings.Contains(l, want) {
			lines = append(lines, l)
		}
	}
	return lines
}

// A report that cannot be read is a warning, and changes nothing of the
// start: it fails with the repair it needs, the guest recorded lost, as it
// would with no report to read.
func TestALostGuestInitWhoseReportFailsFailsAsBefore(t *testing.T) {
	shortenGuestInitWait(t, 50*time.Millisecond)
	logged := captureLog(t)
	f, _ := freezeFixture(t, nil, "sbx_47")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_47", nil); err != nil {
		t.Fatal(err)
	}
	report := func(machine.Instance) (machine.Report, error) {
		return machine.Report{}, errors.New("archil is not answering")
	}
	f.driver.report.Store(&report)
	f.driver.initGone.Store(true)
	err := r.StartSandbox(ctx, "sbx_47", nil)
	if err == nil || !strings.Contains(err.Error(), "admin box repair sbx_47") || strings.Contains(err.Error(), "archil is not answering") {
		t.Fatalf("start of a guest whose init stays gone, its report failing = %v, want the repair it needs alone", err)
	}
	requireGuestRepair(t, r, "sbx_47", true)
	warned := logLines(logged, "could not read a lost guest's report")
	if len(warned) != 1 || !strings.Contains(warned[0], "level=WARN") || !strings.Contains(warned[0], "sandboxId=sbx_47") || !strings.Contains(warned[0], "archil is not answering") {
		t.Fatalf("the failed report is not logged as a warning with the sandbox and why: %q", warned)
	}
	if lines := logLines(logged, "as its driver reports it"); len(lines) != 0 {
		t.Fatalf("a failed report logged components: %q", lines)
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
