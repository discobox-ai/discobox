package sandboxruntime

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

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

// A start made for a wake that finds the machine running, or frozen, and
// restarts it because its bus refused apply (#2443) boots it: its agent is
// told it was woken, and a frozen one is not told it resumed, since nothing
// of its memory survived the restart.
func TestMachineWakeStartRestartedForARefusedBusIsABoot(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		id := "sbx_w5"
		if frozen {
			id = "sbx_w6"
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
		f.driver.applyBusRefusals.Store(1)
		if err := r.StartSandbox(ctx, id, wakeStart(wakeTime)); err != nil {
			t.Fatalf("frozen=%v: wake: %v", frozen, err)
		}
		told := f.agents.get(t, id).told()
		if !slices.Contains(told, "woken 2026-12-05T12:00:00Z") {
			t.Fatalf("frozen=%v: a machine restarted for a refused bus was told %v, want the wake", frozen, told)
		}
		for _, call := range told {
			if strings.HasPrefix(call, "resumed") {
				t.Fatalf("frozen=%v: a machine restarted for a refused bus was told %q", frozen, call)
			}
		}
	}
}
