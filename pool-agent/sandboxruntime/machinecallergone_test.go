package sandboxruntime

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A start whose caller goes away partway, as the server's request does when
// the server restarts and its control-plane channel drops, is not cut off: the
// pool agent owns the start once it accepted it, its in-guest apply runs to
// the end, and the box ends up running (ADR 26-12-12-825 §1).
func TestAStartRunsToTheEndWhenItsCallerGoesAway(t *testing.T) {
	f, inst := freezeFixture(t, nil, "sbx_42")
	r := f.runtime
	if err := r.StopSandbox(context.Background(), "sbx_42", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents(inst.Name)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.driver.applying = func(machine.Machine) { cancel() }
	startErr := r.StartSandbox(ctx, "sbx_42", nil)
	f.driver.applying = nil

	deadline := time.Now().Add(10 * time.Second)
	for {
		sb, err := r.GetSandbox(context.Background(), "sbx_42")
		if err == nil && sb.Status == StatusRunning {
			break
		}
		if time.Now().After(deadline) {
			status := Status("")
			if sb != nil {
				status = sb.Status
			}
			t.Fatalf("start whose caller went away during apply: start = %v, status = %q (get: %v), events %v; want the start to finish and the box running",
				startErr, status, err, f.driver.takeEvents(inst.Name))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if events := f.driver.takeEvents(inst.Name); !slices.Contains(events, "apply") {
		t.Fatalf("events %v: want the apply to have run", events)
	}
}

// A restart whose caller goes away during its stop runs the stop and the
// start to the end, and a retry of the same restart is not asked of anyone
// else: a restart never joins, so the control plane does not send it again.
func TestARestartRunsToTheEndWhenItsCallerGoesAway(t *testing.T) {
	f, inst := freezeFixture(t, nil, "sbx_43")
	r := f.runtime
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.driver.applying = func(machine.Machine) { cancel() }
	_ = r.RestartSandbox(ctx, "sbx_43", nil)
	f.driver.applying = nil
	f.awaitOperationEnd(t, "sbx_43")
	sb := requireStatus(t, r, "sbx_43", StatusRunning, "after a restart whose caller went away")
	if events := f.driver.takeEvents(inst.Name); !slices.Contains(events, "apply") {
		t.Fatalf("events %v (box %v): want the restart's start to have applied", events, sb.Status)
	}
}
