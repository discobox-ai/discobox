package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// wakeStart is the start the control plane sends for a scheduled wake: the
// wake's time beside its epoch. The fixture authorizes no epoch, so it names
// the wake alone.
func wakeStart(at time.Time) *workerapimodel.PoolSandboxOperationRequest {
	req := &workerapimodel.PoolSandboxOperationRequest{}
	req.WakeAt.SetTo(at)
	return req
}

var wakeTime = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// A start made for a wake that thaws a frozen machine tells its agent which
// wake, on the resumed call, so the agent sets it aside whatever its clock
// says (ADR 26-12-05-903 §2).
func TestMachineWakeStartThatThawsNamesTheWake(t *testing.T) {
	f, _ := freezeFixture(t, nil, "sbx_w1")
	ctx := context.Background()
	r := f.runtime
	agent := f.agents.get(t, "sbx_w1")
	if _, err := r.PowerDownSandbox(ctx, "sbx_w1", PowerDownSleep); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	before := len(agent.told())
	if err := r.StartSandbox(ctx, "sbx_w1", wakeStart(wakeTime)); err != nil {
		t.Fatalf("wake: %v", err)
	}
	requireStatus(t, r, "sbx_w1", StatusRunning, "woken")
	if got, want := agent.told()[before:], []string{"runtime-config", "resumed 2026-12-05T12:00:00Z"}; !slices.Equal(got, want) {
		t.Fatalf("the thaw told the agent %v, want %v", got, want)
	}
}

// A start made for a wake that boots a stopped machine tells its agent which
// wake once it answers, before its document is delivered, so the wake can
// join what the boot hands its primary (ADR 26-12-05-903 §3). A start no wake
// made tells it nothing of the kind.
func TestMachineWakeStartThatBootsNamesTheWake(t *testing.T) {
	f, _ := freezeFixture(t, nil, "sbx_w2")
	ctx := context.Background()
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_w2", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.StartSandbox(ctx, "sbx_w2", wakeStart(wakeTime)); err != nil {
		t.Fatalf("wake: %v", err)
	}
	// Each boot runs a new agent.
	got := f.agents.get(t, "sbx_w2").told()
	if len(got) < 2 || got[0] != "woken 2026-12-05T12:00:00Z" || got[1] != "runtime-config" {
		t.Fatalf("the boot told the agent %v, want the wake and then its document", got)
	}
	if err := r.StopSandbox(ctx, "sbx_w2", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.StartSandbox(ctx, "sbx_w2", nil); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.agents.get(t, "sbx_w2").told() {
		if call != "runtime-config" {
			t.Fatalf("a start no wake made told the agent %q", call)
		}
	}
}

// A start made for a wake that finds the machine running, or frozen, and
// places it in place without a restart boots nothing: its agent restarts
// under a harness that kept running, so it is not told it was woken. A frozen
// one is told it resumed, naming the wake (ADR 26-12-05-903 §§2–3).
func TestMachineWakeStartPlacedInPlaceIsNoBoot(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		id := "sbx_w3"
		if frozen {
			id = "sbx_w4"
		}
		f, _ := freezeFixture(t, nil, id)
		ctx := context.Background()
		r := f.runtime
		if frozen {
			if err := r.SuspendSandbox(ctx, id, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(r.placedRecordPath(id)); err != nil {
			t.Fatal(err)
		}
		if err := r.StartSandbox(ctx, id, wakeStart(wakeTime)); err != nil {
			t.Fatalf("frozen=%v: wake: %v", frozen, err)
		}
		var woken, resumed []string
		for _, call := range f.agents.get(t, id).told() {
			switch {
			case strings.HasPrefix(call, "woken"):
				woken = append(woken, call)
			case strings.HasPrefix(call, "resumed"):
				resumed = append(resumed, call)
			}
		}
		if len(woken) != 0 {
			t.Fatalf("frozen=%v: a machine placed in place was told %v", frozen, woken)
		}
		if want := []string{"resumed 2026-12-05T12:00:00Z"}; frozen && !slices.Equal(resumed, want) {
			t.Fatalf("a frozen machine placed in place was told %v, want %v", resumed, want)
		}
	}
}

func requirePoweredDownRecord(t *testing.T, r *MachineSandboxRuntime, sandboxID string, want bool, when string) {
	t.Helper()
	record, _, err := r.readMachineRecord(sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if record.PoweredDown != want {
		t.Fatalf("%s: the record says powered down = %v, want %v", when, record.PoweredDown, want)
	}
}

// resumedAndWoken splits what the agent was told into its resumed and woken
// calls.
func resumedAndWoken(calls []string) (resumed, woken []string) {
	for _, call := range calls {
		switch {
		case strings.HasPrefix(call, "resumed"):
			resumed = append(resumed, call)
		case strings.HasPrefix(call, "woken"):
			woken = append(woken, call)
		}
	}
	return resumed, woken
}

// A sleep whose freeze times out with the machine pending, and whose stop the
// driver then reports done without stopping anything, as archil's did
// (#2518), leaves the guest in the boot it slept in. The start made for its
// wake finds it running, and hands over the wake all the same: the agent is
// told it resumed, naming the wake, whether its placement is current or is
// placed in place.
func TestAWakeStartFindingAPoweredDownMachineRunningHandsOverTheWake(t *testing.T) {
	for _, placed := range []bool{true, false} {
		id := "sbx_w5"
		if !placed {
			id = "sbx_w6"
		}
		f, _ := freezeFixture(t, nil, id)
		ctx := context.Background()
		r := f.runtime
		f.driver.pausePending.Store(true)
		if _, err := r.PowerDownSandbox(ctx, id, PowerDownSleep); err != nil {
			t.Fatalf("placed=%v: sleep: %v", placed, err)
		}
		requireStatus(t, r, id, StatusStopped, "slept, as the driver reads it")
		requireFrozenRecord(t, r, id, false, "slept")
		requirePoweredDownRecord(t, r, id, true, "slept")
		// The provider finishes with the machine running, in the same boot.
		f.driver.pausePending.Store(false)
		f.driver.pending.Store(false)
		if !placed {
			if err := os.Remove(r.placedRecordPath(id)); err != nil {
				t.Fatal(err)
			}
		}
		before := len(f.agents.get(t, id).told())
		if err := r.StartSandbox(ctx, id, wakeStart(wakeTime)); err != nil {
			t.Fatalf("placed=%v: wake: %v", placed, err)
		}
		requireStatus(t, r, id, StatusRunning, "woken")
		resumed, woken := resumedAndWoken(f.agents.get(t, id).told()[before:])
		if want := []string{"resumed 2026-12-05T12:00:00Z"}; !slices.Equal(resumed, want) || len(woken) != 0 {
			t.Fatalf("placed=%v: the wake's start told the agent resumed %v and woken %v, want resumed %v", placed, resumed, woken, want)
		}
		requirePoweredDownRecord(t, r, id, false, "woken")
	}
}

// A stop the driver reports done on a machine that then reads running is not
// a stop: its outcome is unknown (stalled), and the sandbox is not recorded
// stopped. The power-down failed with the machine running, which never froze
// as far as the pool can tell, so it keeps no record of the power-down (ADR
// 26-12-19-095 §1): the next use tells its agent nothing, and neither use
// begins a run of this pool's, so neither records one: an unconfirmed
// power-down would otherwise wait for a run that never answers (#2254).
func TestAStopThatLeavesTheMachineRunningIsStalled(t *testing.T) {
	f, _ := freezeFixture(t, nil, "sbx_w7")
	ctx := context.Background()
	r := f.runtime
	f.driver.pausePending.Store(true)
	f.driver.pendingReadsRunning.Store(true)
	_, err := r.PowerDownSandbox(ctx, "sbx_w7", PowerDownSleep)
	if err == nil {
		t.Fatal("a sleep whose stop left the machine running succeeded")
	}
	if !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("the sleep ended %v, want a stalled outcome", err)
	}
	if status, ok := r.lastObserved("sbx_w7"); ok && status == StatusStopped {
		t.Fatal("a machine whose stop did not stop it was seen stopped")
	}
	requirePoweredDownRecord(t, r, "sbx_w7", false, "after the stop that left it running")
	f.driver.pausePending.Store(false)
	f.driver.pending.Store(false)
	agent := f.agents.get(t, "sbx_w7")
	before := len(agent.told())
	r.ObserveAgentReachability("sbx_w7", time.Now(), AgentAnswered)
	if err := r.EnsureSandboxRunning(ctx, "sbx_w7"); err != nil {
		t.Fatal(err)
	}
	value, _ := r.agentReachability.Load("sbx_w7")
	if evidence, ok := value.(*agentReachability); !ok || !evidence.answered {
		t.Fatalf("a start that found the machine running recorded a run of this pool's: %+v", value)
	}
	if resumed, woken := resumedAndWoken(agent.told()[before:]); len(resumed) != 0 || len(woken) != 0 {
		t.Fatalf("the use told the agent resumed %v and woken %v, want neither", resumed, woken)
	}
	before = len(agent.told())
	if err := r.EnsureSandboxRunning(ctx, "sbx_w7"); err != nil {
		t.Fatal(err)
	}
	if resumed, _ := resumedAndWoken(agent.told()[before:]); len(resumed) != 0 {
		t.Fatalf("a second use told the agent resumed %v", resumed)
	}
}

// A sleep whose freeze takes effect late, which the state poll then reads
// stopped (archil reads a sandbox it is resuming so) and the provider
// resumes, is no longer frozen, and nothing told its guest it resumed. The
// start made for its wake finds it running in the boot it slept in, and hands
// the wake over, once, as #2518's third occurrence (sbx_0efpr74hs5hg40w0)
// needed.
func TestAWakeStartAfterAFreezeClearedByAStoppedReadHandsOverTheWake(t *testing.T) {
	for _, placed := range []bool{true, false} {
		id := "sbx_w12"
		if !placed {
			id = "sbx_w13"
		}
		f, inst := freezeFixture(t, nil, id)
		ctx := context.Background()
		r := f.runtime
		f.driver.pauseLate.Store(true)
		if _, err := r.PowerDownSandbox(ctx, id, PowerDownSleep); err != nil {
			t.Fatalf("placed=%v: sleep: %v", placed, err)
		}
		requireFrozenRecord(t, r, id, true, "slept")
		// Read stopped as the provider resumes it, then running.
		f.driver.pending.Store(true)
		if err := r.settleFrozen(ctx, id); err != nil {
			t.Fatal(err)
		}
		f.driver.pending.Store(false)
		requireFrozenRecord(t, r, id, false, "read stopped")
		requirePoweredDownRecord(t, r, id, true, "read stopped")
		if _, err := f.owner.Start(ctx, inst, machine.BootOptions{}); err != nil {
			t.Fatalf("resume behind the pool's back: %v", err)
		}
		if !placed {
			if err := os.Remove(r.placedRecordPath(id)); err != nil {
				t.Fatal(err)
			}
		}
		agent := f.agents.get(t, id)
		before := len(agent.told())
		if err := r.StartSandbox(ctx, id, wakeStart(wakeTime)); err != nil {
			t.Fatalf("placed=%v: wake: %v", placed, err)
		}
		// Kept, the placement lets the start find the boot the sandbox
		// slept in; removed, the start restarts it in place, and the new
		// boot's agent is the one told.
		told := agent.told()[before:]
		if now := f.agents.get(t, id); placed != (now == agent) {
			t.Fatalf("placed=%v: the wake's start kept the agent = %v", placed, now == agent)
		} else if !placed {
			if len(told) != 0 {
				t.Fatalf("the boot the sandbox slept in was told %v before its restart", told)
			}
			told = now.told()
		}
		resumed, woken := resumedAndWoken(told)
		if want := []string{"resumed 2026-12-05T12:00:00Z"}; !slices.Equal(resumed, want) || len(woken) != 0 {
			t.Fatalf("placed=%v: the wake's start told the agent resumed %v and woken %v, want resumed %v", placed, resumed, woken, want)
		}
		requirePoweredDownRecord(t, r, id, false, "woken")
	}
}

// A sleep whose freeze is cleared while its machine stays paused reads as a
// provider's pause, and the state poll resumes it long before its wake
// (#2585). That resume gets the sandbox's document alone and tells its guest
// nothing, so the start made for the wake still finds the power-down
// recorded and hands the wake over, once: #2518's fourth and fifth
// occurrences (sbx_ja1v5edzb6nf71sy, sbx_qyaqmse8pjnq8mxc). It holds when
// the resume places the sandbox in place too; a resume that restarts the
// machine boots it, and a use ends the sleep (ADR 26-10-16-337 §7), and
// either hands over the wakes due then and clears the record.
func TestAPausedSleepTheStatePollResumesIsHeldForItsWake(t *testing.T) {
	poll := func(r *MachineSandboxRuntime, id string) error { return r.resumePaused(context.Background(), id) }
	use := func(r *MachineSandboxRuntime, id string) error {
		return r.StartSandbox(context.Background(), id, nil)
	}
	for i, c := range []struct {
		name string
		// unplaced removes the placement before the resume; restart makes
		// placing it restart the machine.
		unplaced, restart bool
		then              func(r *MachineSandboxRuntime, id string) error
		resume            func(r *MachineSandboxRuntime, id string) error
		// held is the resume (and then) leaving the record for the wake;
		// told is the resumed calls they make, none where it is held.
		held bool
		told []string
	}{
		{name: "the poll's resume", resume: poll, held: true},
		{name: "the poll's resume, placed in place", unplaced: true, resume: poll, held: true},
		// A restart boots the machine, and its boot is told nothing.
		{name: "the poll's resume, restarted onto its placement", unplaced: true, restart: true, resume: poll},
		// A use ends the sleep: the guest is told it resumed, once, with
		// no wake (ADR 26-10-16-337 §7).
		{name: "a use's resume", resume: use, told: []string{"resumed"}},
		{name: "the poll's resume, then a use", resume: poll, then: use, told: []string{"resumed"}},
	} {
		id := fmt.Sprintf("sbx_w2%d", i)
		f, _ := freezeFixture(t, nil, id)
		ctx := context.Background()
		r := f.runtime
		f.driver.pauseLate.Store(true)
		if _, err := r.PowerDownSandbox(ctx, id, PowerDownSleep); err != nil {
			t.Fatalf("%s: sleep: %v", c.name, err)
		}
		// The freeze is cleared on a stopped read; the pause holds.
		f.driver.pending.Store(true)
		if err := r.settleFrozen(ctx, id); err != nil {
			t.Fatal(err)
		}
		f.driver.pending.Store(false)
		requireStatus(t, r, id, StatusPaused, c.name)
		if c.unplaced {
			if err := os.Remove(r.placedRecordPath(id)); err != nil {
				t.Fatal(err)
			}
		}
		f.driver.cannotMountInPlace = c.restart
		slept := f.agents.get(t, id)
		before := len(slept.told())
		if err := c.resume(r, id); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.then != nil {
			if err := c.then(r, id); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		told := slept.told()[before:]
		if now := f.agents.get(t, id); now != slept {
			if !c.unplaced {
				t.Fatalf("%s replaced the agent", c.name)
			}
			told = append(told, now.told()...)
		}
		resumed, _ := resumedAndWoken(told)
		requirePoweredDownRecord(t, r, id, c.held, c.name)
		if !slices.Equal(resumed, c.told) {
			t.Fatalf("%s told the agent resumed %v, want %v", c.name, resumed, c.told)
		}
		if !c.held {
			continue
		}
		agent := f.agents.get(t, id)
		before = len(agent.told())
		if err := r.StartSandbox(ctx, id, wakeStart(wakeTime)); err != nil {
			t.Fatalf("%s: wake: %v", c.name, err)
		}
		if now := f.agents.get(t, id); now != agent {
			t.Fatalf("%s: the wake's start replaced the agent", c.name)
		}
		resumed, woken := resumedAndWoken(agent.told()[before:])
		if want := []string{"resumed 2026-12-05T12:00:00Z"}; !slices.Equal(resumed, want) || len(woken) != 0 {
			t.Fatalf("%s: the wake's start told the agent resumed %v and woken %v, want resumed %v", c.name, resumed, woken, want)
		}
		requirePoweredDownRecord(t, r, id, false, c.name+", then woken")
	}
}

// A start that boots a sleeping sandbox's machine clears the record of its
// power-down however it ends: its caller may leave mid-boot, and the boot
// hands over the wakes due itself, its handover going on detached. The next
// start, finding the machine running, then tells that boot nothing.
func TestAStartCutShortAfterItBootsLeavesNoPowerDownRecorded(t *testing.T) {
	id := "sbx_w30"
	f, _ := freezeFixture(t, nil, id)
	r := f.runtime
	f.driver.pauseRefused.Store(true)
	if _, err := r.PowerDownSandbox(context.Background(), id, PowerDownSleep); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	requireStatus(t, r, id, StatusStopped, "slept, its freeze refused")
	requirePoweredDownRecord(t, r, id, true, "slept, its freeze refused")
	f.agents.healthzHeld, f.agents.healthzAsked = make(chan struct{}), make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.StartSandbox(ctx, id, nil) }()
	select {
	case <-f.agents.healthzAsked:
	case err := <-done:
		t.Fatalf("the start returned %v before its agent was asked whether it is up", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the booted agent was never asked whether it is up")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("the start whose caller left = %v, want canceled", err)
	}
	// The start is the agent's own once accepted (ADR 26-12-12-825): it goes on
	// past its caller, and the record is cleared when it ends.
	close(f.agents.healthzHeld)
	f.agents.healthzHeld, f.agents.healthzAsked = nil, nil
	f.awaitOperationEnd(t, id)
	requirePoweredDownRecord(t, r, id, false, "booted, its caller gone")
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer waitCancel()
	if err := r.AwaitSandboxBoot(waitCtx, id); err != nil {
		t.Fatalf("the boot the caller left = %v, want it finished", err)
	}
	agent := f.agents.get(t, id)
	before := len(agent.told())
	if err := r.StartSandbox(context.Background(), id, nil); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if now := f.agents.get(t, id); now != agent {
		t.Fatal("the next start replaced the boot's agent")
	}
	if resumed, woken := resumedAndWoken(agent.told()[before:]); len(resumed) != 0 || len(woken) != 0 {
		t.Fatalf("the next start told the boot resumed %v and woken %v, want neither", resumed, woken)
	}
}

// A restart onto a placement that moved checks the stop it asked for: one the
// driver reports done that leaves the machine running, or paused, is a stalled
// start, not a restart (stopContradicted), and the record of the power-down
// stays for the start after it.
func TestARestartWhoseStopLeavesTheMachineUpIsStalled(t *testing.T) {
	for i, left := range []string{"running", "paused"} {
		id := fmt.Sprintf("sbx_w3%d", i+1)
		f, _ := freezeFixture(t, nil, id)
		ctx := context.Background()
		r := f.runtime
		f.driver.pausePending.Store(true)
		if _, err := r.PowerDownSandbox(ctx, id, PowerDownSleep); err != nil {
			t.Fatalf("%s: sleep: %v", left, err)
		}
		f.driver.pausePending.Store(false)
		f.driver.pending.Store(false)
		requirePoweredDownRecord(t, r, id, true, left+": slept")
		if err := os.Remove(r.placedRecordPath(id)); err != nil {
			t.Fatal(err)
		}
		f.driver.cannotMountInPlace = true
		f.driver.stopSkipped.Store(true)
		f.driver.stopLeavesPaused.Store(left == "paused")
		err := r.StartSandbox(ctx, id, wakeStart(wakeTime))
		if err == nil {
			t.Fatalf("%s: a restart whose stop left the machine %s succeeded", left, left)
		}
		if !errors.Is(PowerOutcome(err), ErrStalled) {
			t.Fatalf("%s: the restart ended %v, want a stalled outcome", left, err)
		}
		if !strings.Contains(err.Error(), "reads "+left) {
			t.Fatalf("%s: the restart ended %v, want it to say the machine reads %s", left, err, left)
		}
		requirePoweredDownRecord(t, r, id, true, left+": after the restart that did not stop it")
	}
}

// A power-down that ends in neither a freeze nor a stop keeps its record only
// when the machine does not read running after it (ADR 26-12-19-095 §1). One
// left running never froze as far as the pool can tell, and a use tells its
// agent nothing. One left paused may have frozen: the fake's pause is a read
// only, so the use finds it running again, and tells its agent it resumed,
// with no wake.
func TestAFailedPowerDownKeepsItsRecordOnlyOffARunningMachine(t *testing.T) {
	for i, left := range []string{"running", "paused"} {
		id := fmt.Sprintf("sbx_w4%d", i+1)
		f, _ := freezeFixture(t, nil, id)
		ctx := context.Background()
		r := f.runtime
		f.driver.pauseRefused.Store(true)
		f.driver.stopSkipped.Store(true)
		f.driver.stopLeavesPaused.Store(left == "paused")
		_, err := r.PowerDownSandbox(ctx, id, PowerDownSleep)
		if !errors.Is(PowerOutcome(err), ErrStalled) {
			t.Fatalf("%s: the sleep ended %v, want a stalled outcome", left, err)
		}
		held := left == "paused"
		requirePoweredDownRecord(t, r, id, held, left+": after the failed power-down")
		f.driver.stopSkipped.Store(false)
		f.driver.stopLeavesPaused.Store(false)
		f.driver.readsPaused.Store(false)
		agent := f.agents.get(t, id)
		before := len(agent.told())
		if err := r.EnsureSandboxRunning(ctx, id); err != nil {
			t.Fatalf("%s: use: %v", left, err)
		}
		want := []string(nil)
		if held {
			want = []string{"resumed"}
		}
		if resumed, woken := resumedAndWoken(f.agents.get(t, id).told()[before:]); !slices.Equal(resumed, want) || len(woken) != 0 {
			t.Fatalf("%s: the use told the agent resumed %v and woken %v, want resumed %v", left, resumed, woken, want)
		}
		requirePoweredDownRecord(t, r, id, false, left+": used")
	}
}

// A failed power-down clears only the record it wrote itself. One an earlier
// power-down left, its sleep resumed early by the state poll, stays for the
// wake start the control plane still holds for it, which then hands the wake
// over (#2645's merge review).
func TestAFailedPowerDownKeepsAnEarlierPowerDownsRecord(t *testing.T) {
	id := "sbx_w43"
	f, _ := freezeFixture(t, nil, id)
	ctx := context.Background()
	r := f.runtime
	record, ok, err := r.readMachineRecord(id)
	if err != nil || !ok {
		t.Fatalf("read the record: ok=%v err=%v", ok, err)
	}
	record.PoweredDown = true
	if err := r.writeMachineRecord(id, record); err != nil {
		t.Fatal(err)
	}
	f.driver.pauseRefused.Store(true)
	f.driver.stopSkipped.Store(true)
	if _, err := r.PowerDownSandbox(ctx, id, PowerDownSleep); !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("the second sleep ended %v, want a stalled outcome", err)
	}
	requirePoweredDownRecord(t, r, id, true, "after a failed power-down over an earlier one's record")
	f.driver.stopSkipped.Store(false)
	agent := f.agents.get(t, id)
	before := len(agent.told())
	if err := r.StartSandbox(ctx, id, wakeStart(wakeTime)); err != nil {
		t.Fatalf("the earlier sleep's wake start: %v", err)
	}
	if resumed, woken := resumedAndWoken(f.agents.get(t, id).told()[before:]); len(resumed) != 1 || len(woken) != 0 {
		t.Fatalf("the wake's start told the agent resumed %v and woken %v, want one resumed", resumed, woken)
	}
	requirePoweredDownRecord(t, r, id, false, "woken")
}
