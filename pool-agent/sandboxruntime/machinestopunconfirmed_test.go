package sandboxruntime

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// foldingDriver reads as archil's does while its provider is stopping a
// machine: "stopping" is folded into stopped, though the machine still runs.
// Once a boot of the sandbox is under way the provider reports it running
// again, its stop given up.
type foldingDriver struct {
	*agentDriver
	running func() bool
}

func (d *foldingDriver) Name() string { return "archil" }

func (d *foldingDriver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	if !d.running() {
		return machine.StateStopped, nil
	}
	return d.agentDriver.State(ctx, inst)
}

// abandonedStopFixture is a running sandbox whose stop was abandoned with its
// machine left running. The abandoned kill fails once release is called.
func abandonedStopFixture(t *testing.T, sandboxID string) (f *machineFixture, release func()) {
	t.Helper()
	f = newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate(sandboxID)); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	f.driver.shutdownRefused.Store(true)
	f.driver.killHangs = hang
	f.driver.forcedOff = func(context.Context, machine.Machine) error {
		f.driver.killRefused.Store(true)
		return errors.New("not forced off, so it may still be running")
	}
	stop, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := r.StopSandbox(stop, sandboxID, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stop with a hung driver = %v, want its deadline", err)
	}
	r.engine.Driver = &foldingDriver{agentDriver: f.driver, running: func() bool { return r.SandboxBooting(sandboxID) }}
	t.Cleanup(func() { f.driver.killRefused.Store(false) })
	return f, func() { close(hang) }
}

// A stop behind an abandoned one is not done because a driver whose stopped
// read proves nothing (stoppedReadProves) reads stopped.
func TestAStopBehindAnAbandonedOneIsNotConfirmedByAReadThatProvesNothing(t *testing.T) {
	f, release := abandonedStopFixture(t, "sbx_9")
	defer release()
	retry, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := f.runtime.StopSandbox(retry, "sbx_9", nil); err == nil {
		t.Fatal("stop = nil while the abandoned stop is still running and the machine runs, want an error")
	}
}

// A restart whose stop was never confirmed, and whose start finds the machine
// running, does not fail: it places onto the machine, or its outcome is
// unknown.
func TestARestartWhoseStopIsUnconfirmedDoesNotFailOnARunningMachine(t *testing.T) {
	f, release := abandonedStopFixture(t, "sbx_9")
	time.AfterFunc(100*time.Millisecond, release)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := f.runtime.RestartSandbox(ctx, "sbx_9", nil)
	if err != nil && !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("restart of a machine that still runs = %v, want it placed or stalled", err)
	}
}

// A start that reads the machine stopped and then finds it running places onto
// it. It neither stops the machine nor boots it.
func TestAStartThatFindsTheMachineRunningKeepsIt(t *testing.T) {
	f, release := abandonedStopFixture(t, "sbx_9")
	release()
	if err := f.runtime.StartSandbox(context.Background(), "sbx_9", nil); err != nil {
		t.Fatalf("a start that finds the machine running = %v, want it placed", err)
	}
	boots := 0
	events := f.driver.takeEvents("sbx-9")
	for _, event := range events {
		if event == "boot" {
			boots++
		}
	}
	if boots != 1 {
		t.Fatalf("events %v: want the create's boot alone", events)
	}
}

// A suspended machine that reads stopped and is then found running is told it
// resumed, as one that read running from the beginning is.
func TestASuspendedMachineFoundRunningIsToldItResumed(t *testing.T) {
	id := "sbx_w8"
	f, _ := freezeFixture(t, nil, id)
	ctx := context.Background()
	r := f.runtime
	record, _, err := r.readMachineRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	record.Frozen = true
	if err := r.writeMachineRecord(id, record); err != nil {
		t.Fatal(err)
	}
	r.engine.Driver = &foldingDriver{agentDriver: f.driver, running: func() bool { return r.SandboxBooting(id) }}
	before := len(f.agents.get(t, id).told())
	if err := r.StartSandbox(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	told := f.agents.get(t, id).told()
	if resumed, _ := resumedAndWoken(told[min(before, len(told)):]); len(resumed) != 1 {
		t.Fatalf("the start told the agent resumed %v, want once", resumed)
	}
}

// The state poll's start that finds a machine the pool powered down running
// keeps the record of the power-down, for the start made for its wake (#2518).
func TestAPollThatFindsASleepingMachineRunningKeepsItsWake(t *testing.T) {
	id := "sbx_w7"
	f, _ := freezeFixture(t, nil, id)
	ctx := context.Background()
	r := f.runtime
	f.driver.pausePending.Store(true)
	if _, err := r.PowerDownSandbox(ctx, id, PowerDownSleep); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	f.driver.pausePending.Store(false)
	f.driver.pending.Store(false)
	r.engine.Driver = &foldingDriver{agentDriver: f.driver, running: func() bool { return r.SandboxBooting(id) }}
	before := len(f.agents.get(t, id).told())
	unlock, err := r.lockPower(ctx, id, "test")
	if err != nil {
		t.Fatal(err)
	}
	err = r.startLocked(ctx, id, time.Time{}, true)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	told := f.agents.get(t, id).told()
	if resumed, woken := resumedAndWoken(told[min(before, len(told)):]); len(resumed)+len(woken) != 0 {
		t.Fatalf("the poll told the agent resumed %v and woken %v, want neither", resumed, woken)
	}
	requirePoweredDownRecord(t, r, id, true, "resumed by the poll")
}

// A wake's start that finds a machine the pool powered down running after all
// hands it the wake, as one that read running from the first does.
func TestAWakeThatFindsTheMachineRunningAfterAllHandsItTheWake(t *testing.T) {
	id := "sbx_w9"
	f, _ := freezeFixture(t, nil, id)
	ctx := context.Background()
	r := f.runtime
	f.driver.pausePending.Store(true)
	if _, err := r.PowerDownSandbox(ctx, id, PowerDownSleep); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	requirePoweredDownRecord(t, r, id, true, "slept")
	f.driver.pausePending.Store(false)
	f.driver.pending.Store(false)
	r.engine.Driver = &foldingDriver{agentDriver: f.driver, running: func() bool { return r.SandboxBooting(id) }}
	before := len(f.agents.get(t, id).told())
	if err := r.StartSandbox(ctx, id, wakeStart(wakeTime)); err != nil {
		t.Fatalf("wake: %v", err)
	}
	told := f.agents.get(t, id).told()
	resumed, woken := resumedAndWoken(told[min(before, len(told)):])
	if want := []string{"resumed 2026-12-05T12:00:00Z"}; !slices.Equal(resumed, want) || len(woken) != 0 {
		t.Fatalf("the wake told the agent resumed %v and woken %v, want resumed %v", resumed, woken, want)
	}
	requirePoweredDownRecord(t, r, id, false, "woken")
}

// blinkingDriver reads a machine stopped once after each attach, and as it is
// from then on: a stop reported done that did not take.
type blinkingDriver struct {
	*agentDriver
	attached atomic.Bool
}

func (d *blinkingDriver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	d.attached.Store(true)
	return d.agentDriver.Attach(ctx, inst)
}

func (d *blinkingDriver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	if d.attached.Swap(false) {
		return machine.StateStopped, nil
	}
	return d.agentDriver.State(ctx, inst)
}

// A restart onto what was placed, whose start then finds the machine running,
// never booted on it: it is stalled, not failed, and not taken as placed.
func TestARestartOntoAPlacementThatFindsTheMachineRunningIsStalled(t *testing.T) {
	id := "sbx_9"
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate(id)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.placedRecordPath(id)); err != nil {
		t.Fatal(err)
	}
	f.driver.cannotMountInPlace = true
	f.driver.stopSkipped.Store(true)
	r.engine.Driver = &blinkingDriver{agentDriver: f.driver}
	err := r.StartSandbox(ctx, id, nil)
	if !errors.Is(PowerOutcome(err), ErrStalled) || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("the restart = %v, want it stalled on a machine still running", err)
	}
	if _, placed, err := r.readPlaced(id); err != nil || placed {
		t.Fatalf("placed = %v (%v), want no placement recorded", placed, err)
	}
}
