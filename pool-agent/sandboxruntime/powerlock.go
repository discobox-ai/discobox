package sandboxruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pool-agent/handover"
)

// A sandbox's power lock, boot mark and proxy-record lock hold across the two
// agents of a handover (ADR 26-11-26-536 §4): a power operation the old agent
// still has in flight, or a boot it is still waiting out, is seen by the new
// one, which waits for it. Each is a file of the pool's lock tree
// (layout.PoolLocks), locked (handover.Acquire, Mark), in front of which this
// process keeps its own semaphore, so its own waiters queue without polling
// the file.
//
// The proxy-record lock orders the writes and the removal of a sandbox's
// entries in the proxy's secrets file (ADR 26-12-10-861): a push takes it
// alone, and never the power lock while it holds it; a removal takes it inside
// the power lock. So a push never waits for a power operation.

// lockSemaphore is this process's half of the lock locks holds for sandboxID.
func lockSemaphore(locks *sync.Map, sandboxID string) chan struct{} {
	actual, _ := locks.LoadOrStore(sandboxID, make(chan struct{}, 1))
	semaphore, _ := actual.(chan struct{})
	return semaphore
}

// The lock tree's four files per sandbox: its power lock, its boot mark, its
// proxy-record lock, and the mark of a diagnostic snapshot being taken of it.
const (
	powerLockSuffix       = ".power"
	bootMarkSuffix        = ".boot"
	proxyRecordLockSuffix = ".proxy"
	captureMarkSuffix     = ".capture"
)

func (r *sandboxCore) powerLockPath(sandboxID string) string {
	return filepath.Join(r.root.PoolLocks(r.projectID, r.poolID), sandboxID+powerLockSuffix)
}

func (r *sandboxCore) bootMarkPath(sandboxID string) string {
	return filepath.Join(r.root.PoolLocks(r.projectID, r.poolID), sandboxID+bootMarkSuffix)
}

func (r *sandboxCore) proxyRecordLockPath(sandboxID string) string {
	return filepath.Join(r.root.PoolLocks(r.projectID, r.poolID), sandboxID+proxyRecordLockSuffix)
}

// captureMarkPath is held while a diagnostic snapshot reads the sandbox's
// provider and guest, past the snapshot's own deadline while either has not
// answered (captureOutside).
func (r *sandboxCore) captureMarkPath(sandboxID string) string {
	return filepath.Join(r.root.PoolLocks(r.projectID, r.poolID), sandboxID+captureMarkSuffix)
}

// acquireLockFile waits, until ctx ends, to hold semaphore and the lock file
// at path, sandboxID's lock called name. Its holder lets go of both.
func acquireLockFile(ctx context.Context, semaphore chan struct{}, path, sandboxID, name string) (*handover.Lock, error) {
	select {
	case semaphore <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	lock, err := handover.Acquire(ctx, path)
	if err != nil {
		<-semaphore
		return nil, fmt.Errorf("sandbox %s's %s: %w", sandboxID, name, err)
	}
	return lock, nil
}

// tryAcquireLockFile holds semaphore and the lock file at path if nothing
// holds either now, and reports whether it does. A lock file it cannot make
// or lock is an error, never "held elsewhere". Its holder lets go of both.
func tryAcquireLockFile(semaphore chan struct{}, path string) (*handover.Lock, bool, error) {
	select {
	case semaphore <- struct{}{}:
	default:
		return nil, false, nil
	}
	lock, held, err := handover.TryAcquire(path)
	if err != nil || !held {
		<-semaphore
		return nil, false, err
	}
	return lock, true, nil
}

// powerHolder is what holds a sandbox's power lock, as it wrote into the lock
// file when it took it (ADR 26-12-12-243 §1).
type powerHolder struct {
	// Operation is the op the lock was taken for.
	Operation string    `json:"operation"`
	Began     time.Time `json:"began"`
	// OperationID is a power operation's ID, once it is accepted.
	OperationID string `json:"operationId,omitempty"`
}

// powerHold is a sandbox's power lock, held.
type powerHold struct {
	sandboxID, op string
	began         time.Time
	lock          *handover.Lock
	semaphore     chan struct{}
	overdue       func()
}

func newPowerHold(sandboxID, op string, lock *handover.Lock, semaphore chan struct{}) *powerHold {
	h := &powerHold{sandboxID: sandboxID, op: op, began: time.Now(), lock: lock, semaphore: semaphore, overdue: watchPowerHold(sandboxID, op)}
	h.note("")
	return h
}

// note writes what holds the lock into its file, for either agent of the pool
// to read (powerHolder). A lock whose file does not take it is held all the
// same.
func (h *powerHold) note(operationID string) {
	data, err := json.Marshal(powerHolder{Operation: h.op, Began: h.began.UTC(), OperationID: operationID})
	if err == nil {
		err = h.lock.Note(data)
	}
	if err != nil {
		slog.Warn("a sandbox's power lock does not name its holder", "sandboxId", h.sandboxID, "operation", h.op, "error", err)
	}
}

// release lets go of the lock, naming no holder.
func (h *powerHold) release() {
	h.overdue()
	if err := h.lock.Note(nil); err != nil {
		slog.Warn("a sandbox's power lock still names its last holder", "sandboxId", h.sandboxID, "operation", h.op, "error", err)
	}
	_ = h.lock.Release()
	<-h.semaphore
}

// powerHolder is what holds sandboxID's power lock now, in this process or
// another, if anything does and it says.
func (r *sandboxCore) powerHolder(sandboxID string) (powerHolder, bool) {
	note, err := handover.ReadNote(r.powerLockPath(sandboxID))
	if err != nil || len(note) == 0 {
		return powerHolder{}, false
	}
	var holder powerHolder
	if json.Unmarshal(note, &holder) != nil {
		return powerHolder{}, false
	}
	return holder, true
}

// powerWaiting is how many operations of this process wait for sandboxID's
// power lock.
func (r *sandboxCore) powerWaiting(sandboxID string) int64 {
	value, _ := r.powerWaiters.Load(sandboxID)
	if waiters, ok := value.(*atomic.Int64); ok {
		return waiters.Load()
	}
	return 0
}

// takePower waits, until ctx ends, to hold sandboxID's power lock for op (the
// operation that will hold it, as the overdue log and the lock file name it).
// A caller that gives up is logged with what held the lock.
func (r *sandboxCore) takePower(ctx context.Context, sandboxID, op string) (*powerHold, error) {
	value, _ := r.powerWaiters.LoadOrStore(sandboxID, new(atomic.Int64))
	if waiters, ok := value.(*atomic.Int64); ok {
		waiters.Add(1)
		defer waiters.Add(-1)
	}
	began := time.Now()
	semaphore := lockSemaphore(&r.powerLocks, sandboxID)
	lock, err := acquireLockFile(ctx, semaphore, r.powerLockPath(sandboxID), sandboxID, "power lock")
	if err != nil {
		if ctx.Err() != nil {
			r.logUnheld(ctx, sandboxID, op, time.Since(began), err)
		}
		return nil, err
	}
	return newPowerHold(sandboxID, op, lock, semaphore), nil
}

// takePowerOp is takePower for a power operation that is not one of the four
// runOp accepts (a stop, archive, removal, suspend, power-down or harness
// change). It registers on the sandbox's operation record first, so a start
// that arrives while it queues does not join the operation in flight past it,
// and its acceptance drops a kept outcome (825 §2). A stop, archive or removal
// whose wait ends behind an accepted operation says so (BehindOperationError,
// 825 §3).
func (r *sandboxCore) takePowerOp(ctx context.Context, sandboxID, op string) (*powerHold, error) {
	unregister := r.registerWaiter(sandboxID)
	defer unregister()
	hold, err := r.takePower(ctx, sandboxID, op)
	if err != nil {
		switch op {
		case powerStop, powerArchive, powerRemoval:
			return nil, r.behindOperation(sandboxID, err)
		}
		return nil, err
	}
	r.dropKept(sandboxID)
	return hold, nil
}

// lockPower waits, until ctx ends, to hold sandboxID's power lock for op (the
// operation that will hold it, as the overdue log names it), and returns what
// lets go of it. It takes no place on the sandbox's operation record, so it
// neither blocks a join nor drops a kept outcome (ADR 26-12-12-825 §2):
// housekeeping waits through it.
func (r *sandboxCore) lockPower(ctx context.Context, sandboxID, op string) (func(), error) {
	hold, err := r.takePower(ctx, sandboxID, op)
	if err != nil {
		return nil, err
	}
	return hold.release, nil
}

// lockProxyRecord waits, until ctx ends, to hold sandboxID's proxy-record
// lock, and returns what lets go of it. A push takes it alone; a removal of
// the record takes it while it holds the power lock.
func (r *sandboxCore) lockProxyRecord(ctx context.Context, sandboxID string) (func(), error) {
	semaphore := lockSemaphore(&r.proxyRecordLocks, sandboxID)
	lock, err := acquireLockFile(ctx, semaphore, r.proxyRecordLockPath(sandboxID), sandboxID, "proxy-record lock")
	if err != nil {
		return nil, err
	}
	return func() {
		_ = lock.Release()
		<-semaphore
	}, nil
}

// powerHoldWarnAfter is how long a power operation holds its sandbox's power
// lock before the agent logs that it still does, and how often it logs it
// again until it lets go (ADR 26-12-02-430 §3): the server's teardown
// deadline, and half a machine boot's own bound, so a slow healthy start logs
// once or twice and a hung holder keeps logging. A variable so tests can
// shorten it.
var powerHoldWarnAfter = 5 * time.Minute

// watchPowerHold logs, every powerHoldWarnAfter for as long as op holds
// sandboxID's power lock, that it still does, and returns what stops it. The
// log is all it does: a holder is never cut short for being slow.
func watchPowerHold(sandboxID, op string) (stop func()) {
	began := time.Now()
	var mu sync.Mutex
	stopped := false
	var timer *time.Timer
	mu.Lock()
	defer mu.Unlock()
	timer = time.AfterFunc(powerHoldWarnAfter, func() {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		slog.Warn("a power operation still holds its sandbox's power lock",
			"sandboxId", sandboxID, "operation", op, "heldFor", time.Since(began).Round(time.Second))
		timer.Reset(powerHoldWarnAfter)
	})
	return func() {
		mu.Lock()
		defer mu.Unlock()
		stopped = true
		timer.Stop()
	}
}

// forgetLocks removes sandboxID's power lock, boot mark, proxy-record lock and
// capture mark, as its removal ends, holding its power lock; a waiter for its lock locks a
// new file (handover.Remove). A later operation on the removed sandbox (a
// reaper, an update, that waiter) makes its lock file again, which
// reapLockFiles reaps, as it does a boot mark or proxy-record lock left below.
//
// The boot mark stays while a boot still holds it, in this process or
// another: removing it would have a probe of the path find no boot while that
// boot runs. No boot begins meanwhile, since one begins only under the power
// lock the removal holds. The proxy-record lock stays while a push holds it,
// since only its holder may remove it; that push finds no container and writes
// nothing.
func (r *sandboxCore) forgetLocks(sandboxID string) {
	paths := []string{r.powerLockPath(sandboxID)}
	if !r.bootHeld(sandboxID) {
		paths = append(paths, r.bootMarkPath(sandboxID))
	}
	unlockRecord, recordLocked, err := r.tryLockProxyRecord(sandboxID)
	if err != nil {
		slog.Warn("lock a removed sandbox's proxy record to remove its lock", "sandboxID", sandboxID, "error", err)
	}
	if recordLocked {
		defer unlockRecord()
		paths = append(paths, r.proxyRecordLockPath(sandboxID))
	}
	// Kept while a snapshot's reading has not returned, as the boot mark is.
	if reading, err := handover.Held(r.captureMarkPath(sandboxID)); err == nil && !reading {
		paths = append(paths, r.captureMarkPath(sandboxID))
	}
	for _, path := range paths {
		if err := handover.Remove(path); err != nil {
			slog.Warn("remove a removed sandbox's lock", "sandboxID", sandboxID, "error", err)
		}
	}
}

// bootHeld reports whether a boot of sandboxID still holds its mark, in this
// process or another. One that cannot be read is held.
func (r *sandboxCore) bootHeld(sandboxID string) bool {
	if _, ok := r.booting.Load(sandboxID); ok {
		return true
	}
	held, err := r.bootMarked(sandboxID)
	return err != nil || held
}

// tryLockPower holds sandboxID's power lock for op if nothing holds it now,
// in this process or another, and reports whether it does. A lock file it cannot make
// or lock is an error, never "held elsewhere": its caller would otherwise
// step aside from the sandbox for good.
func (r *sandboxCore) tryLockPower(sandboxID, op string) (func(), bool, error) {
	semaphore := lockSemaphore(&r.powerLocks, sandboxID)
	lock, held, err := tryAcquireLockFile(semaphore, r.powerLockPath(sandboxID))
	if err != nil {
		return nil, false, fmt.Errorf("sandbox %s's power lock: %w", sandboxID, err)
	}
	if !held {
		return nil, false, nil
	}
	return newPowerHold(sandboxID, op, lock, semaphore).release, true, nil
}

// tryLockProxyRecord holds sandboxID's proxy-record lock if nothing holds it
// now, and reports whether it does, as tryLockPower does the power lock.
func (r *sandboxCore) tryLockProxyRecord(sandboxID string) (func(), bool, error) {
	semaphore := lockSemaphore(&r.proxyRecordLocks, sandboxID)
	lock, held, err := tryAcquireLockFile(semaphore, r.proxyRecordLockPath(sandboxID))
	if err != nil {
		return nil, false, fmt.Errorf("sandbox %s's proxy-record lock: %w", sandboxID, err)
	}
	if !held {
		return nil, false, nil
	}
	return func() {
		_ = lock.Release()
		<-semaphore
	}, true, nil
}

// reapLockFiles removes the lock files of sandboxes the pool no longer has:
// no box among live, and no tree. The reapers and convergence lock every
// sandbox they look at, orphans included, and only a removal that succeeds
// removes its files, so without this they would pile up in a lock tree that
// outlives a boot (a host root's, under its state). Each is removed holding
// its power lock, so one held is skipped, and a proxy-record lock file only
// while its own lock is held too (forgetLocks), so one a push holds stays
// for a later pass; a locker re-checks that the path still names the file it
// locked, so a file removed under it never splits a lock.
func (r *sandboxCore) reapLockFiles(logger *slog.Logger, live []string) {
	entries, err := os.ReadDir(r.root.PoolLocks(r.projectID, r.poolID))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		logger.Warn("list the pool's lock files", "error", err)
		return
	}
	alive := make(map[string]bool, len(live))
	for _, id := range live {
		alive[id] = true
	}
	seen := make(map[string]bool)
	for _, entry := range entries {
		var sandboxID string
		ok := false
		for _, suffix := range []string{powerLockSuffix, bootMarkSuffix, proxyRecordLockSuffix, captureMarkSuffix} {
			if sandboxID, ok = strings.CutSuffix(entry.Name(), suffix); ok {
				break
			}
		}
		if !ok || seen[sandboxID] || alive[sandboxID] || layout.IsSnapshotID(sandboxID) {
			continue
		}
		seen[sandboxID] = true
		if r.hasTree(sandboxID) {
			continue
		}
		unlock, locked, err := r.tryLockPower(sandboxID, "lock file reap")
		if err != nil {
			logger.Warn("lock a removed sandbox to reap its lock files", "sandboxID", sandboxID, "error", err)
			continue
		}
		if !locked {
			continue
		}
		// Looked at again under the lock: a create that held it meanwhile
		// made the tree.
		if !r.hasTree(sandboxID) {
			r.forgetLocks(sandboxID)
		}
		unlock()
	}
}

// hasTree reports whether sandboxID has a tree in this pool; one that
// cannot be looked at is taken to have one.
func (r *sandboxCore) hasTree(sandboxID string) bool {
	_, err := os.Stat(r.root.Sandbox(r.projectID, r.poolID, sandboxID))
	return !errors.Is(err, os.ErrNotExist)
}
