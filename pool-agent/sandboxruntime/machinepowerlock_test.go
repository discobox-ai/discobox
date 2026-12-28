package sandboxruntime

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pool-agent/handover"
)

// A power operation whose driver call ignores its context must not keep the
// sandbox's power lock past its request: once the archive's request has
// ended, the next archive of the box takes the lock within its own deadline
// rather than waiting behind the hung stop for as long as the driver hangs.
func TestAPowerOperationWhoseDriverHangsDoesNotKeepThePowerLockPastItsRequest(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_9"), false); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	f.driver.shutdownRefused.Store(true)
	f.driver.killHangs = hang

	first, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	firstDone := make(chan error, 1)
	go func() { firstDone <- r.ArchiveSandbox(first, "sbx_9") }()
	<-first.Done()

	retry, cancelRetry := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRetry()
	unlock, err := r.lockPower(retry, "sbx_9", "test")
	if err != nil {
		select {
		case err := <-firstDone:
			t.Fatalf("first archive returned %v, yet the lock is still held", err)
		default:
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("power lock still held %s after the archive's request ended: its hung driver call keeps it", 2*time.Second)
		}
		t.Fatal(err)
	}
	unlock()
	if err := <-firstDone; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the abandoned archive returned %v, want its request's deadline", err)
	}
}

// A retried archive of a machine whose abandoned stop left it off completes
// at once, without waiting for the driver's hung call: in the reported case
// the machine was off and only the driver's wait for it was stuck.
func TestARetriedArchiveOfAMachineLeftOffByAnAbandonedStopCompletes(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_9"), false); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	f.driver.shutdownRefused.Store(true)
	f.driver.killHangsOff = hang

	first, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := r.ArchiveSandbox(first, "sbx_9"); err == nil {
		t.Fatal("the first archive, its stop hung, succeeded")
	}
	retry, cancelRetry := context.WithTimeout(ctx, 5*time.Second)
	defer cancelRetry()
	if err := r.ArchiveSandbox(retry, "sbx_9"); err != nil {
		t.Fatalf("retried archive: %v", err)
	}
	if !r.isArchived("sbx_9") {
		t.Fatal("the retried archive left no archive marker")
	}
}

// A machine whose abandoned stop has not returned and that does not read
// stopped is not started: the start waits for the stop while its own request
// lives, and starts the machine once the stop returns.
func TestAStartWaitsForAnAbandonedStopOfItsMachine(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_9"), false); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(hang)
		}
	})
	f.driver.shutdownRefused.Store(true)
	f.driver.killHangs = hang

	stop, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := r.StopSandbox(stop, "sbx_9", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stop with a hung driver = %v, want its deadline", err)
	}

	waiting, cancelWaiting := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelWaiting()
	err := r.StartSandbox(waiting, "sbx_9", nil)
	// The start is the agent's own once accepted (ADR 26-12-12-825): its caller
	// is answered that it goes on, and the start itself waits out the bound of
	// that request, which names the stop.
	if !errors.Is(err, context.DeadlineExceeded) || (!strings.Contains(err.Error(), "abandoned") && !errors.Is(err, ErrOperationRunning)) {
		t.Fatalf("start behind an abandoned stop = %v, want it to wait out its deadline", err)
	}
	f.awaitOperationEnd(t, "sbx_9")

	close(hang)
	released = true
	start, cancelStart := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStart()
	if err := r.StartSandbox(start, "sbx_9", nil); err != nil {
		t.Fatalf("start once the abandoned stop returned: %v", err)
	}
}

// A power operation that holds its sandbox's power lock past
// powerHoldWarnAfter is logged, with the sandbox and the operation, until it
// lets go.
func TestAPowerLockHeldPastItsLimitIsLogged(t *testing.T) {
	previousAfter := powerHoldWarnAfter
	powerHoldWarnAfter = 20 * time.Millisecond
	t.Cleanup(func() { powerHoldWarnAfter = previousAfter })
	logged := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	core := &sandboxCore{root: layout.ContainerAt(t.TempDir()), projectID: "prj", poolID: "pool"}
	unlock, err := core.lockPower(context.Background(), "sbx_1", "archive")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(logged.String(), "still holds") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("a held power lock was not logged again; logged %q", logged.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	unlock()
	if line := logged.String(); !strings.Contains(line, "sandboxId=sbx_1") || !strings.Contains(line, "operation=archive") {
		t.Fatalf("the overdue log does not name the sandbox and operation: %q", line)
	}
	after := logged.String()
	time.Sleep(100 * time.Millisecond)
	if logged.String() != after {
		t.Fatalf("a power lock let go of is still logged: %q", strings.TrimPrefix(logged.String(), after))
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// An abandoned stop another agent of the pool still runs, as the old agent
// of a handover may, is seen through its mark in the lock tree: a start here
// waits for it, and starts once its mark goes.
func TestAStartWaitsForAnotherAgentsAbandonedStop(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_9"), false); err != nil {
		t.Fatal(err)
	}
	name, err := machineName("sbx_9")
	if err != nil {
		t.Fatal(err)
	}
	mark, err := handover.Mark(ctx, r.abandonedMarkPath(name))
	if err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = mark.Release()
		}
	})

	waiting, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := r.RestartSandbox(waiting, "sbx_9", nil); !errors.Is(err, context.DeadlineExceeded) || (!strings.Contains(err.Error(), "another agent") && !errors.Is(err, ErrOperationRunning)) {
		t.Fatalf("restart behind another agent's abandoned stop = %v, want it to wait out its deadline", err)
	}
	f.awaitOperationEnd(t, "sbx_9")

	_ = mark.Release()
	released = true
	start, cancelStart := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStart()
	if err := r.RestartSandbox(start, "sbx_9", nil); err != nil {
		t.Fatalf("restart once the other agent's mark went: %v", err)
	}
	if _, err := os.Stat(r.abandonedMarkPath(name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the released abandoned-call mark is still on disk: %v", err)
	}
}

// A delete behind an abandoned stop waits for it while its request lives,
// rather than removing the machine under it, and removes it once it returns.
func TestADeleteWaitsForAnAbandonedStop(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_9"), false); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(hang)
		}
	})
	f.driver.shutdownRefused.Store(true)
	f.driver.killHangs = hang

	stop, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := r.StopSandbox(stop, "sbx_9", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stop with a hung driver = %v, want its deadline", err)
	}
	waiting, cancelWaiting := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelWaiting()
	if err := r.DeleteSandbox(waiting, "sbx_9"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("delete behind an abandoned stop = %v, want it to wait out its deadline", err)
	}

	close(hang)
	released = true
	remove, cancelRemove := context.WithTimeout(ctx, 30*time.Second)
	defer cancelRemove()
	if err := r.DeleteSandbox(remove, "sbx_9"); err != nil {
		t.Fatalf("delete once the abandoned stop returned: %v", err)
	}
	if _, err := r.instance(ctx, "sbx_9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the deleted sandbox's machine is still there: %v", err)
	}
}

// The fixture's cleanup waits for a driver call its test abandoned. Once
// released, the call still removes its mark under the fixture's temp
// directories, and doing so while they are removed fails the test.
func TestAnAbandonedDriverCallReturnsBeforeItsFixtureIsRemoved(t *testing.T) {
	var r *MachineSandboxRuntime
	t.Run("abandoned call", func(t *testing.T) {
		// No machine is made, so the cleanup has none to stop, which would
		// take long enough to hide a missing wait.
		r = newMachineFixture(t, nil).runtime
		hang := make(chan struct{})
		t.Cleanup(func() { time.AfterFunc(100*time.Millisecond, func() { close(hang) }) })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		err := r.driveDown(ctx, "sbx-9", "stop", func(context.Context) error {
			cancel()
			<-hang
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a hung driver call = %v, want it abandoned with its context", err)
		}
	})
	if r == nil {
		// The fixture skips the subtest alone where the fake driver does not
		// run, which is Windows.
		t.Skip("the subtest made no machine fixture")
	}
	if _, running := r.abandoned.Load("sbx-9"); running {
		t.Fatal("the abandoned driver call was still running when the fixture's temp directories were removed")
	}
}
