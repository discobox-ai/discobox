package sandboxruntime

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pool-agent/handover"
	"github.com/discobox-ai/vm/pkg/engine"
)

// holdPower holds sandboxID's power lock for the test, and returns what lets
// go of it.
func holdPower(t *testing.T, r interface {
	lockPower(context.Context, string, string) (func(), error)
}, sandboxID string) func() {
	t.Helper()
	unlock, err := r.lockPower(context.Background(), sandboxID, "test")
	if err != nil {
		t.Fatal(err)
	}
	return unlock
}

// Two agents of one pool, as during a handover, share each sandbox's power
// lock: an operation the old agent still holds it for keeps the new one's
// waiting, and it is the new one's once the old lets go.
func TestThePowerLockHoldsAcrossTwoAgentsOfAPool(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	old := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	next := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}

	release := holdPower(t, old, "sbx_1")
	if _, locked, _ := next.tryLockPower("sbx_1", "test"); locked {
		t.Fatal("the new agent took a power lock the old one holds")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := next.lockPower(ctx, "sbx_1", "test"); err == nil {
		t.Fatal("the new agent's wait for the lock ended while the old one held it")
	}
	release()
	unlock := holdPower(t, next, "sbx_1")
	defer unlock()
	if _, locked, _ := old.tryLockPower("sbx_1", "test"); locked {
		t.Fatal("the old agent took the lock back from the new one")
	}
}

// A boot the old agent of a handover has under way is one the new agent
// sees and waits out, by the mark on disk.
func TestABootUnderWayInTheOtherAgentIsSeenAndWaitedOut(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	old := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	next := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}

	if next.SandboxBooting("sbx_1") {
		t.Fatal("a sandbox nobody boots reads booting")
	}
	boot := old.beginBoot("sbx_1")
	if !next.SandboxBooting("sbx_1") {
		t.Fatal("the new agent does not see the old one's boot")
	}
	waited := make(chan error, 1)
	go func() {
		booting, err := next.awaitBoot(context.Background(), "sbx_1")
		if err == nil && !booting {
			t.Error("awaitBoot found no boot under way")
		}
		waited <- err
	}()
	select {
	case err := <-waited:
		t.Fatalf("the wait ended while the boot was under way: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	old.endBoot("sbx_1", boot, nil)
	select {
	case err := <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end with the boot")
	}
	if next.SandboxBooting("sbx_1") {
		t.Fatal("a boot that ended still reads booting")
	}
	if err := old.AwaitBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Overlapping boots of one sandbox hold its mark until the newest ends, on
// disk as in this process: an older boot still waiting holds none, so no
// process reads the sandbox as booting once the newest has ended.
func TestTheBootMarkEndsWithTheNewestBoot(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	core := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	other := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	older := core.beginBoot("sbx_1")
	newer := core.beginBoot("sbx_1")
	core.endBoot("sbx_1", newer, nil)
	if core.SandboxBooting("sbx_1") {
		t.Fatal("the sandbox reads booting in its own process after the newest boot ended")
	}
	if other.SandboxBooting("sbx_1") {
		t.Fatal("another process reads the sandbox booting after the newest boot ended")
	}
	core.endBoot("sbx_1", older, nil)
	if other.SandboxBooting("sbx_1") || core.SandboxBooting("sbx_1") {
		t.Fatal("the sandbox reads booting once both boots ended")
	}
}

// Overlapping boots that end oldest first hold the mark until the newest
// ends, and a drain waits for each.
func TestOverlappingBootsHoldTheMarkUntilTheLastEnds(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	core := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	other := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	first := core.beginBoot("sbx_1")
	second := core.beginBoot("sbx_1")
	core.endBoot("sbx_1", first, nil)
	if !other.SandboxBooting("sbx_1") {
		t.Fatal("the mark ended with the older of two boots")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := core.AwaitBackground(ctx); err == nil {
		t.Fatal("AwaitBackground returned with a boot under way")
	}
	core.endBoot("sbx_1", second, nil)
	if other.SandboxBooting("sbx_1") {
		t.Fatal("the mark outlived the last boot")
	}
	if err := core.AwaitBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A removed sandbox leaves no lock file behind, and a waiter for its lock
// while it was removed holds the lock of the file the path names afterwards,
// the one any later locker takes too.
func TestARemovedSandboxsLocksAreReclaimedWithoutSplittingTheLock(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	old := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	next := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	release := holdPower(t, old, "sbx_1")
	boot := old.beginBoot("sbx_1")
	old.endBoot("sbx_1", boot, nil)
	waited := make(chan func(), 1)
	go func() {
		unlock, err := next.lockPower(context.Background(), "sbx_1", "test")
		if err != nil {
			t.Error(err)
		}
		waited <- unlock
	}()
	time.Sleep(100 * time.Millisecond)
	old.forgetLocks("sbx_1")
	release()
	unlock := <-waited
	if _, locked, _ := old.tryLockPower("sbx_1", "test"); locked {
		t.Fatal("the lock split in two over a removed file")
	}
	unlock()
	old.forgetLocks("sbx_1")
	entries, err := os.ReadDir(root.PoolLocks("prj", "pool"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a removed sandbox left %v in the lock tree", entries)
	}
}

// A power lock whose file cannot be made is an error, never "held elsewhere":
// a caller that steps aside from a held lock would step aside for good.
func TestALockTreeThatCannotBeMadeIsAnError(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	core := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	dir := root.PoolLocks("prj", "pool")
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	// A file where the lock tree's directory goes.
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, locked, err := core.tryLockPower("sbx_1", "test")
	if err == nil || locked || unlock != nil {
		t.Fatalf("tryLockPower = %v, %v; want an error", locked, err)
	}
	// The semaphore was given back: a lock that can be made again is taken.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	unlock, locked, err = core.tryLockPower("sbx_1", "test")
	if err != nil || !locked {
		t.Fatalf("tryLockPower once the tree can be made = %v, %v", locked, err)
	}
	unlock()
}

// A boot mark that cannot be read reads as a boot under way, and a wait on
// it fails: never as a boot ended, which would let this agent act on a box
// the other is booting.
func TestAnUnreadableBootMarkReadsAsBooting(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	core := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	// A directory where the mark's file goes: it cannot be opened to probe.
	if err := os.MkdirAll(core.bootMarkPath("sbx_1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !core.SandboxBooting("sbx_1") {
		t.Fatal("an unreadable boot mark reads as no boot")
	}
	if waited, err := core.awaitBoot(context.Background(), "sbx_1"); err == nil || !waited {
		t.Fatalf("awaitBoot on an unreadable mark = %v, %v; want an error", waited, err)
	}
}

// A removal leaves the boot mark of a boot that still holds it, in this
// process or another: a probe of the path would otherwise find no boot while
// it runs.
func TestARemovalKeepsABootMarkStillHeld(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	booting := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	removing := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	boot := booting.beginBoot("sbx_1")
	removing.forgetLocks("sbx_1")
	if !removing.SandboxBooting("sbx_1") {
		t.Fatal("the removal took the boot mark of a boot still under way")
	}
	booting.endBoot("sbx_1", boot, nil)
	removing.forgetLocks("sbx_1")
	if _, err := os.Stat(removing.bootMarkPath("sbx_1")); !os.IsNotExist(err) {
		t.Fatalf("a removal after the boot ended left its mark: %v", err)
	}
}

// One sandbox's boot mark that is slow to take holds up its own boot alone:
// another sandbox's boot begins at once, its mark taken with no lock shared
// by every sandbox held around the wait.
func TestASlowBootMarkHoldsUpNoOtherBoot(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	core := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	// The slow sandbox's mark file locked alone: its mark waits out
	// bootMarkWait.
	held, err := handover.Acquire(context.Background(), core.bootMarkPath("sbx_slow"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()
	slow := make(chan *sandboxBoot, 1)
	go func() { slow <- core.beginBoot("sbx_slow") }()
	time.Sleep(100 * time.Millisecond)

	began := time.Now()
	fast := core.beginBoot("sbx_fast")
	if took := time.Since(began); took > time.Second {
		t.Fatalf("a boot began %s after another sandbox's slow mark, want at once", took)
	}
	other := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	if !other.SandboxBooting("sbx_fast") {
		t.Fatal("the fast boot's mark is not on disk once beginBoot returned")
	}
	core.endBoot("sbx_fast", fast, nil)
	core.endBoot("sbx_slow", <-slow, nil)
}

// The lock files of a sandbox the pool no longer has, no box and no tree,
// are reaped; those of a sandbox with a tree, or whose lock is held, stay.
func TestLockFilesOfARemovedSandboxAreReaped(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	core := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	for _, id := range []string{"sbx_gone", "sbx_kept", "sbx_held", "sbx_live"} {
		unlock, err := core.lockPower(context.Background(), id, "test")
		if err != nil {
			t.Fatal(err)
		}
		unlock()
	}
	if err := os.MkdirAll(root.Sandbox("prj", "pool", "sbx_kept"), 0o700); err != nil {
		t.Fatal(err)
	}
	other := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	release := holdPower(t, other, "sbx_held")
	defer release()

	core.reapLockFiles(slog.New(slog.DiscardHandler), []string{"sbx_live"})
	for id, want := range map[string]bool{"sbx_gone": false, "sbx_kept": true, "sbx_held": true, "sbx_live": true} {
		_, err := os.Stat(core.powerLockPath(id))
		if got := err == nil; got != want {
			t.Errorf("%s's power lock file there = %v, want %v", id, got, want)
		}
	}
}

// An archive or delete queued behind a power operation that never finishes
// gives up when its request ends, and does nothing: the server stops waiting
// for its answer after a deadline (ADR 26-11-24-783 §3), and an archive marker
// written later, for a request nobody is waiting on, would be one more
// teardown run unasked for every retry the server sent.
func TestDockerTeardownsWaitForThePowerLockOnlyWhileTheirRequestLives(t *testing.T) {
	runtime := runningDaemon(t, "sbx_1")
	runtime.root = withTestRoot(t)
	root := runtime.sandboxRoot("sbx_1")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	defer holdPower(t, runtime, "sbx_1")() // a start that never finishes

	for name, teardown := range map[string]func(context.Context, string) error{
		"archive": runtime.ArchiveSandbox,
		"delete":  runtime.DeleteSandbox,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		err := teardown(ctx, "sbx_1")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s behind a held power lock = %v, want its request's deadline", name, err)
		}
	}
	if sandboxIsArchived(root) {
		t.Fatal("an abandoned archive wrote its marker")
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("an abandoned delete touched the tree: %v", err)
	}
}

// The machine runtime's teardowns give up on the lock as the Docker runtime's.
func TestMachineTeardownsWaitForThePowerLockOnlyWhileTheirRequestLives(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	if _, err := r.CreateSandbox(context.Background(), machineCreate("sbx_7"), false); err != nil {
		t.Fatal(err)
	}
	defer holdPower(t, r, "sbx_7")()

	for name, teardown := range map[string]func(context.Context, string) error{
		"archive": r.ArchiveSandbox,
		"delete":  r.DeleteSandbox,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		err := teardown(ctx, "sbx_7")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s behind a held power lock = %v, want its request's deadline", name, err)
		}
	}
	if sandboxIsArchived(r.sandboxRoot("sbx_7")) {
		t.Fatal("an abandoned archive wrote its marker")
	}
	inst, err := f.owner.Instance(context.Background(), "sbx-7")
	if err != nil {
		t.Fatalf("an abandoned delete removed the machine: %v", err)
	}
	if state := r.engine.State(context.Background(), inst); state != engine.Running {
		t.Fatalf("machine is %s after abandoned teardowns, want running", state)
	}
}

// A sandbox's proxy-record lock holds across the two agents of a handover, as
// its power lock does, and is apart from it: a push in one agent excludes a
// removal of the record in the other, whoever holds the power lock.
func TestTheProxyRecordLockHoldsAcrossTwoAgentsApartFromThePowerLock(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	old := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	next := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}

	defer holdPower(t, old, "sbx_1")()
	unlock, err := next.lockProxyRecord(context.Background(), "sbx_1")
	if err != nil {
		t.Fatalf("the proxy-record lock waited for the power lock: %v", err)
	}
	if _, locked, _ := old.tryLockProxyRecord("sbx_1"); locked {
		t.Fatal("the old agent took a proxy-record lock the new one holds")
	}
	unlock()
	release, locked, err := old.tryLockProxyRecord("sbx_1")
	if err != nil || !locked {
		t.Fatalf("tryLockProxyRecord once let go of = %v, %v", locked, err)
	}
	release()
}

// A push to a removed sandbox makes its proxy-record lock file again, as a
// later power operation makes its power lock's; the lock-file reaper reaps it,
// and leaves one a push holds.
func TestAProxyRecordLockFileOfARemovedSandboxIsReaped(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	core := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	for _, id := range []string{"sbx_gone", "sbx_held"} {
		unlock, err := core.lockProxyRecord(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
	}
	other := &sandboxCore{root: root, projectID: "prj", poolID: "pool"}
	release, err := other.lockProxyRecord(context.Background(), "sbx_held")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	core.reapLockFiles(slog.New(slog.DiscardHandler), nil)
	for id, want := range map[string]bool{"sbx_gone": false, "sbx_held": true} {
		_, err := os.Stat(core.proxyRecordLockPath(id))
		if got := err == nil; got != want {
			t.Errorf("%s's proxy-record lock file there = %v, want %v", id, got, want)
		}
	}
}
