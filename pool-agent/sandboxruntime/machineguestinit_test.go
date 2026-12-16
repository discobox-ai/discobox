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
	"github.com/discobox-ai/vm/pkg/machine/fake"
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
	if repair := (*GuestRepairError)(nil); !errors.As(err, &repair) || !strings.Contains(err.Error(), "admin box repair sbx_41") {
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
	err = r.StartSandbox(ctx, "sbx_41", nil)
	if repair := (*GuestRepairError)(nil); !errors.As(err, &repair) || !strings.Contains(err.Error(), "admin box repair sbx_41") {
		t.Fatalf("a later start = %v, want it refused until a repair", err)
	}
	if line := logged.String()[before:]; !strings.Contains(line, "start failed") || !strings.Contains(line, "admin box repair sbx_41") {
		t.Fatalf("a start refused for the repair it needs is not logged: %q", line)
	}
}

// A start the driver fails because the guest has no service to run its init
// (machine.ErrGuestInitMissing, archil's guest whose provider lost its root
// and booted a blank one) records the root lost, logged with its cause, and
// says so without advising a repair, which starts the same root again
// (#2613). A later start or restart is refused the same way without asking
// the driver, and the outcome is a definite failure, not a stall.
func TestAStartOfAGuestWithNoInitServiceReportsItsRootLost(t *testing.T) {
	logged := captureLog(t)
	f, inst := freezeFixture(t, nil, "sbx_47")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_47", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.initMissing.Store(true)
	f.driver.takeEvents(inst.Name)
	err := r.StartSandbox(ctx, "sbx_47", nil)
	requireRootLostError(t, err, "sbx_47")
	if errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("a start whose root is lost = %v, reported stalled", err)
	}
	requireRootLost(t, r, "sbx_47", true)
	if line := logged.String(); !strings.Contains(line, "may have lost its disk") || !strings.Contains(line, "sandboxId=sbx_47") || !strings.Contains(line, "no service to run its init") {
		t.Fatalf("the lost root is not logged with the sandbox and its cause: %q", line)
	}
	if events := f.driver.takeEvents(inst.Name); !slices.Equal(events, []string{"start without an init service"}) {
		t.Fatalf("driver events of the start = %v, want the one start that failed", events)
	}

	if err := r.StartSandbox(ctx, "sbx_47", nil); err == nil || strings.Contains(err.Error(), "admin box repair") || !errors.Is(err, ErrRootLost) {
		t.Fatalf("a later start = %v, want it refused as a lost root", err)
	}
	if err := r.RestartSandbox(ctx, "sbx_47", nil); err == nil || strings.Contains(err.Error(), "admin box repair") || !errors.Is(err, ErrRootLost) {
		t.Fatalf("a restart = %v, want it refused as a lost root", err)
	}
	if events := f.driver.takeEvents(inst.Name); len(events) != 0 {
		t.Fatalf("a refused start or restart reached the driver: %v", events)
	}
}

// A machine its provider leaves running after the start that found its root
// lost reads as running, which it is, and a request into it is refused with
// the lost root without reaching the driver: answered as running, the server
// would forward a Git fetch or an exec into a guest where nothing answers
// (#2613).
func TestAMachineLeftRunningWithALostRootIsRefusedOnUse(t *testing.T) {
	f, inst := freezeFixture(t, nil, "sbx_44")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_44", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.initMissing.Store(true)
	f.driver.initMissingLeavesRunning.Store(true)
	requireRootLostError(t, r.StartSandbox(ctx, "sbx_44", nil), "sbx_44")
	sb, err := r.GetSandbox(ctx, "sbx_44")
	if err != nil {
		t.Fatal(err)
	}
	if sb.Status != StatusRunning {
		t.Fatalf("a machine left running with a lost root reads %q, want %q", sb.Status, StatusRunning)
	}
	f.driver.takeEvents(inst.Name)
	requireRootLostError(t, r.EnsureSandboxRunning(ctx, "sbx_44"), "sbx_44")
	if events := f.driver.takeEvents(inst.Name); len(events) != 0 {
		t.Fatalf("a request into a lost root reached the driver: %v", events)
	}
}

// A paused machine, frozen by the pool or paused by its provider, whose resume
// finds no service to run its init is a lost root, as a stopped one's start
// is. The resume records it whether the provider stopped the machine after
// the check or left it running, and nothing boots the same root again in the
// same start, which would also write back the record from before the resume
// and clear RootLost (#2613).
func TestAResumeOfALostRootRecordsItAndBootsNothingMore(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pause       func(*machineFixture, machine.Instance) error
		leftRunning bool
	}{
		{name: "the pool's freeze", pause: func(f *machineFixture, _ machine.Instance) error {
			return f.runtime.SuspendSandbox(context.Background(), "sbx_43", nil)
		}},
		{name: "a provider's pause", pause: func(f *machineFixture, inst machine.Instance) error {
			return fake.Pause(context.Background(), f.owner, inst)
		}},
		{name: "the pool's freeze, left running", pause: func(f *machineFixture, _ machine.Instance) error {
			return f.runtime.SuspendSandbox(context.Background(), "sbx_43", nil)
		}, leftRunning: true},
		{name: "a provider's pause, left running", pause: func(f *machineFixture, inst machine.Instance) error {
			return fake.Pause(context.Background(), f.owner, inst)
		}, leftRunning: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, inst := freezeFixture(t, nil, "sbx_43")
			ctx := context.Background()
			r := f.runtime
			if err := tc.pause(f, inst); err != nil {
				t.Fatal(err)
			}
			if _, err := r.GetSandbox(ctx, "sbx_43"); err != nil {
				t.Fatal(err)
			}
			f.driver.takeEvents(inst.Name)
			f.driver.initMissing.Store(true)
			f.driver.initMissingLeavesRunning.Store(tc.leftRunning)
			requireRootLostError(t, r.EnsureSandboxRunning(ctx, "sbx_43"), "sbx_43")
			requireRootLost(t, r, "sbx_43", true)
			requireFrozenRecord(t, r, "sbx_43", false, "resumed onto a lost root")
			if events := f.driver.takeEvents(inst.Name); !slices.Equal(events, []string{"start without an init service"}) {
				t.Fatalf("driver events of the resume = %v, want the one start that failed", events)
			}
			requireRootLostError(t, r.EnsureSandboxRunning(ctx, "sbx_43"), "sbx_43")
			if events := f.driver.takeEvents(inst.Name); len(events) != 0 {
				t.Fatalf("a request after the lost root reached the driver: %v", events)
			}
		})
	}
}

// A running machine whose placement cannot be applied in place is restarted
// onto it, and a restart that finds no service to run its init records the
// root lost, as a stopped machine's start does (#2613).
func TestARestartOntoAPlacementThatFindsTheRootLostRecordsIt(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_42")); err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents("sbx-42")
	f.driver.cannotMountInPlace = true
	f.driver.initMissing.Store(true)
	r.agentLayers = &fakeAgentLayers{digest: "sha256:" + strings.Repeat("e", 64), layer: gzippedAgentLayer(t, "agent-v2")}
	err := r.EnsureSandboxRunning(ctx, "sbx_42")
	if err == nil || !strings.Contains(err.Error(), "restart sandbox sbx_42's machine") {
		t.Fatalf("EnsureSandboxRunning = %v, want the restart onto the placement to fail", err)
	}
	requireRootLostError(t, err, "sbx_42")
	requireRootLost(t, r, "sbx_42", true)
}

// A repair is an archive and a create, and the create starts the machine on
// the root it has. A repair of a root that still has no service to run its
// init reports the root lost again, and does not advise the repair that just
// failed (#2613). One whose root is back (a provider that restored the disk)
// starts.
func TestARepairOfALostRootReportsItLostAndNeverAdvisesAnotherRepair(t *testing.T) {
	f, _ := freezeFixture(t, nil, "sbx_46")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_46", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.initMissing.Store(true)
	requireRootLostError(t, r.StartSandbox(ctx, "sbx_46", nil), "sbx_46")

	// The repair: archive, then the unarchiving create, on the same root.
	if err := r.ArchiveSandbox(ctx, "sbx_46"); err != nil {
		t.Fatal(err)
	}
	requireRootLost(t, r, "sbx_46", false)
	_, err := r.CreateSandbox(ctx, machineCreate("sbx_46"))
	requireRootLostError(t, err, "sbx_46")
	requireRootLost(t, r, "sbx_46", true)

	if err := r.ArchiveSandbox(ctx, "sbx_46"); err != nil {
		t.Fatal(err)
	}
	f.driver.initMissing.Store(false)
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_46")); err != nil {
		t.Fatalf("the repair of a root that is back: %v", err)
	}
	requireRootLost(t, r, "sbx_46", false)
	requireGuestRepair(t, r, "sbx_46", false)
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

// A guest recorded lost is reached for no agent: the dial to it says the
// repair it needs rather than the transport error a guest with no init gives
// (#2610), so the status poll reports that repair, not an EOF.
func TestAGuestRecordedLostIsDialedForItsRepair(t *testing.T) {
	shortenGuestInitWait(t, 50*time.Millisecond)
	f, _ := freezeFixture(t, nil, "sbx_42")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_42", nil); err != nil {
		t.Fatal(err)
	}
	// The stop after the failed start is not carried out, so the machine
	// still runs, as the archil VM did (#2610).
	f.driver.initGone.Store(true)
	f.driver.shutdownRefused.Store(true)
	f.driver.killRefused.Store(true)
	if err := r.StartSandbox(ctx, "sbx_42", nil); err == nil {
		t.Fatal("start of a guest whose init stays gone succeeded")
	}
	requireGuestRepair(t, r, "sbx_42", true)
	if sb, err := r.GetSandbox(ctx, "sbx_42"); err != nil || sb.Status != StatusRunning {
		t.Fatalf("sbx_42 after the failed start = %+v, %v; want its machine running", sb, err)
	}

	dial, err := r.SandboxDialer(ctx, "sbx_42", SandboxAgentPort)
	if err == nil {
		var conn interface{ Close() error }
		conn, err = dial.DialContext(ctx)
		if err == nil {
			conn.Close()
		}
	}
	if err == nil || !errors.Is(err, machine.ErrGuestNotRunning) || !strings.Contains(err.Error(), "admin box repair sbx_42") {
		t.Fatalf("dial of a guest recorded lost = %v, want the repair it needs, as machine.ErrGuestNotRunning", err)
	}
}

// A provider that cannot be asked leaves the state last seen, and says so in
// the log once, then once when it answers again: a
// machine read running and one not read at all look alike otherwise (#2610).
func TestAStateReadThatFailsIsLoggedOnce(t *testing.T) {
	logged := captureLog(t)
	f, _ := freezeFixture(t, nil, "sbx_46")
	ctx := context.Background()
	r := f.runtime
	if sb, err := r.GetSandbox(ctx, "sbx_46"); err != nil || sb.Status != StatusRunning {
		t.Fatalf("sbx_46 = %+v, %v; want it running", sb, err)
	}
	f.driver.stateUnknown.Store(true)
	for range 2 {
		if sb, err := r.GetSandbox(ctx, "sbx_46"); err != nil || sb.Status != StatusRunning {
			t.Fatalf("sbx_46 while unread = %+v, %v; want the state last seen", sb, err)
		}
	}
	line := logged.String()
	if got := strings.Count(line, "state could not be read"); got != 1 {
		t.Fatalf("an outage of two reads logged %d times, want once: %q", got, line)
	}
	if !strings.Contains(line, "lastState=running") {
		t.Fatalf("the failed read is not logged with the state kept: %q", line)
	}
	f.driver.stateUnknown.Store(false)
	if _, err := r.GetSandbox(ctx, "sbx_46"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "state is read again") {
		t.Fatalf("the read that worked again is not logged: %q", logged.String())
	}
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

// requireRootLostError checks that err reports sandboxID's root lost, and
// advises no repair.
func requireRootLostError(t *testing.T, err error, sandboxID string) {
	t.Helper()
	switch {
	case err == nil:
		t.Fatalf("%s: a start whose root is lost succeeded", sandboxID)
	case strings.Contains(err.Error(), "admin box repair"):
		t.Fatalf("%s: %v: it advises a repair, which starts the same root", sandboxID, err)
	case !errors.Is(err, ErrRootLost) || !strings.Contains(err.Error(), "may have lost the disk") || !strings.Contains(err.Error(), "cannot put the service back"):
		t.Fatalf("%s: %v: want ErrRootLost, saying the disk may be lost and a repair cannot help", sandboxID, err)
	case strings.Contains(err.Error(), "Delete the box"):
		t.Fatalf("%s: %v: it advises deleting a root that may still hold the box's work", sandboxID, err)
	}
}

func requireRootLost(t *testing.T, r *MachineSandboxRuntime, sandboxID string, want bool) {
	t.Helper()
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok {
		t.Fatalf("read %s's machine record: ok=%v err=%v", sandboxID, ok, err)
	}
	if record.RootLost != want {
		t.Fatalf("%s's rootLost = %v, want %v", sandboxID, record.RootLost, want)
	}
}
