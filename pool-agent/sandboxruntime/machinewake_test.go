package sandboxruntime

import (
	"context"
	"errors"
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
// stopped. The next use of the machine, still in the boot it slept in, tells
// its agent it resumed, and a use after that tells it nothing more. Neither
// use begins a run of this pool's, so neither records one: an unconfirmed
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
	requirePoweredDownRecord(t, r, "sbx_w7", true, "after the stop that did not stop it")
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
	if resumed, _ := resumedAndWoken(agent.told()[before:]); !slices.Equal(resumed, []string{"resumed"}) {
		t.Fatalf("the use told the agent resumed %v, want one resumed with no wake", resumed)
	}
	requirePoweredDownRecord(t, r, "sbx_w7", false, "used")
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
