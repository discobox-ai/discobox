package sandboxruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pool-agent/handover"
)

// A driver that ignores its context keeps a call to it running for as long
// as it hangs, and the power lock its caller holds with it (ADR 26-12-02-430).
// The calls that take a machine down, its stop and its removal, are run so
// that their caller stops waiting once its context ends: the call is
// abandoned, left running on its own goroutine, and its caller returns and
// lets go of the lock. Each is safe to abandon because the machine ends off
// or gone whoever finishes it. Until an abandoned call returns, nothing drives
// its machine again but a stop that finds the machine already off: every
// other driving of it waits, while its own context lives, for that call.
//
// An abandoned call is marked in the pool's lock tree, beside the power lock
// and boot mark (handover.Mark on <machine>.abandoned), for as long as it
// runs, so another agent of the pool, the one a handover starts, sees it
// too. The process's own record wakes its waiters at once; another
// process's waiters poll the mark. A process that exits takes its abandoned
// call, and the mark, with it.

// abandonedSuffix names a machine's abandoned-call mark in the lock tree.
const abandonedSuffix = ".abandoned"

// The driver calls driveDown runs, as its logs and errors name them.
const (
	driverStop    = "stop"
	driverRemoval = "removal"
)

// abandonedMarkWait bounds taking an abandoned call's mark, as bootMarkWait
// does a boot's: nothing locks the file alone for longer than a removal of
// it.
const abandonedMarkWait = 5 * time.Second

// abandonedCall is a machine's driver call whose caller stopped waiting for
// it.
type abandonedCall struct {
	op    string
	began time.Time
	// done is closed when the call returns.
	done chan struct{}
	// by is the power operation that abandoned it, nil for none.
	by *powerAttempt
	// mark is the call's mark on disk, whose file names the call; mu orders
	// its notes with its release.
	mu   sync.Mutex
	mark *handover.Lock
	// diagnostic is the snapshot of the operation that abandoned the call,
	// empty until it is taken (name).
	diagnostic string
}

// abandonedNote is what an abandoned call's mark says of it.
type abandonedNote struct {
	Operation string    `json:"operation"`
	Began     time.Time `json:"began"`
	// Diagnostic is the diagnostic snapshot of the operation that abandoned
	// it, which every operation stalled behind the call names.
	Diagnostic string `json:"diagnostic,omitempty"`
}

// note writes the call into its mark. The caller holds mu.
func (c *abandonedCall) note() {
	data, err := json.Marshal(abandonedNote{Operation: c.op, Began: c.began.UTC(), Diagnostic: c.diagnostic})
	if err == nil {
		err = c.mark.Note(data)
	}
	if err != nil {
		slog.Warn("an abandoned machine driver call's mark does not say what it is", "operation", c.op, "error", err)
	}
}

// name keeps the diagnostic snapshot of the operation that abandoned the call
// with it.
func (c *abandonedCall) name(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.diagnostic = id
	c.note()
}

func (c *abandonedCall) named() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.diagnostic
}

// readAbandoned is what the mark at path says of the abandoned call holding
// it, in this process or another.
func readAbandoned(path string) (abandonedNote, bool) {
	data, err := handover.ReadNote(path)
	if err != nil || len(data) == 0 {
		return abandonedNote{}, false
	}
	var note abandonedNote
	return note, json.Unmarshal(data, &note) == nil
}

func (r *MachineSandboxRuntime) abandonedMarkPath(name string) string {
	return filepath.Join(r.root.PoolLocks(r.projectID, r.poolID), name+abandonedSuffix)
}

// driveDown runs call, the driver call that takes the machine named name down
// (op names it: a stop or a removal), once any abandoned call of the machine
// has returned. It returns call's result, or, once ctx ends first, an error
// wrapping ctx's: the call is abandoned, and runs on until its driver
// returns. The caller of a sandbox's machine holds the sandbox's power lock, so
// at most one call per sandbox machine is ever abandoned; a snapshot's
// machine, removed with no lock of its own, may have two, each marked and
// each waited for.
func (r *MachineSandboxRuntime) driveDown(ctx context.Context, name, op string, call func(context.Context) error) error {
	step := stepStopping
	if op == driverRemoval {
		step = stepRemoving
	}
	attemptFrom(ctx).step(step, 0)
	// Inside an accepted operation the bound is that of the request that
	// began it (ADR 26-12-12-825 §4). An abandoned call keeps it, and its
	// timer ends with it.
	ctx, cancel := requestBound(ctx)
	if err := r.awaitAbandoned(ctx, name); err != nil {
		cancel()
		return err
	}
	began := time.Now()
	result := make(chan error, 1)
	go func() { result <- call(ctx) }()
	select {
	case err := <-result:
		cancel()
		return err
	case <-ctx.Done():
	}
	// A call that returned as ctx ended is not abandoned.
	select {
	case err := <-result:
		cancel()
		return err
	default:
	}
	abandoned := &abandonedCall{op: op, began: began, done: make(chan struct{}), by: attemptFrom(ctx)}
	r.abandoned.Store(name, abandoned)
	markCtx, cancel := context.WithTimeout(context.Background(), abandonedMarkWait)
	mark, markErr := handover.Mark(markCtx, r.abandonedMarkPath(name))
	cancel()
	if markErr != nil {
		slog.Warn("an abandoned machine driver call is not marked on disk", "machine", name, "operation", op, "error", markErr)
	}
	abandoned.mu.Lock()
	abandoned.mark = mark
	abandoned.note()
	abandoned.mu.Unlock()
	abandoned.by.abandons(abandoned)
	elapsed := time.Since(began).Round(time.Millisecond)
	slog.WarnContext(ctx, "abandoned a machine driver call its caller stopped waiting for", "machine", name, "operation", op, "after", elapsed, "error", ctx.Err())
	go func() {
		err := <-result
		abandoned.mu.Lock()
		_ = abandoned.mark.Release()
		abandoned.mark = nil
		abandoned.mu.Unlock()
		r.forgetAbandonedMark(name)
		r.abandoned.CompareAndDelete(name, abandoned)
		close(abandoned.done)
		slog.Warn("an abandoned machine driver call returned", "machine", name, "operation", op, "after", time.Since(began).Round(time.Millisecond), "error", err)
	}()
	return fmt.Errorf("%s of machine %s was abandoned after %s: %w", op, name, elapsed, ctx.Err())
}

// awaitAbandoned waits, until ctx ends, for the abandoned driver call of the
// machine named name to return, if it has one, in this process or another of
// the pool.
func (r *MachineSandboxRuntime) awaitAbandoned(ctx context.Context, name string) error {
	// Inside an accepted operation the wait is bound by the request that began
	// it, as it was on that request's own context (ADR 26-12-12-825 §4).
	ctx, cancel := requestBound(ctx)
	defer cancel()
	for {
		value, ok := r.abandoned.Load(name)
		if !ok {
			break
		}
		abandoned, _ := value.(*abandonedCall)
		select {
		case <-abandoned.done:
		case <-ctx.Done():
			return &earlierError{
				err:        fmt.Errorf("machine %s is still in a %s abandoned %s ago: %w", name, abandoned.op, time.Since(abandoned.began).Round(time.Second), ctx.Err()),
				diagnostic: abandoned.named(),
			}
		}
	}
	path := r.abandonedMarkPath(name)
	if err := handover.AwaitFree(ctx, path); err != nil {
		if ctx.Err() != nil {
			note, _ := readAbandoned(path)
			return &earlierError{
				err:        fmt.Errorf("machine %s is still in a driver call another agent of the pool abandoned: %w", name, err),
				diagnostic: note.Diagnostic,
			}
		}
		return fmt.Errorf("machine %s's abandoned-call mark: %w", name, err)
	}
	r.forgetAbandonedMark(name)
	return nil
}

// forgetAbandonedMark removes the machine's abandoned-call mark if nothing
// holds it: one whose call returned, or whose process exited with it.
func (r *MachineSandboxRuntime) forgetAbandonedMark(name string) {
	path := r.abandonedMarkPath(name)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return
	}
	lock, held, err := handover.TryAcquire(path)
	if err != nil || !held {
		return
	}
	if err := handover.Remove(path); err != nil {
		slog.Warn("remove a machine's abandoned-call mark", "machine", name, "error", err)
	}
	_ = lock.Release()
}

// awaitSandboxMachine is awaitAbandoned for sandboxID's machine, which a start,
// resume, freeze or create waits on before its first driver call: a machine
// is never started while a stop of it may still land.
func (r *MachineSandboxRuntime) awaitSandboxMachine(ctx context.Context, sandboxID string) error {
	name, err := machineName(sandboxID)
	if err != nil {
		return err
	}
	return r.awaitAbandoned(ctx, name)
}

// offUnderAbandoned reports whether the machine has an abandoned call still
// running, in this process or another, and reads stopped all the same: its
// stop is done, whatever its driver's wait for it says, and is not asked of
// the driver again.
func (r *MachineSandboxRuntime) offUnderAbandoned(ctx context.Context, inst machine.Instance) bool {
	if _, ok := r.abandoned.Load(inst.Name); !ok {
		held, err := handover.Held(r.abandonedMarkPath(inst.Name))
		if err != nil || !held {
			return false
		}
	}
	stateCtx, cancel := context.WithTimeout(ctx, machineStateReadTimeout)
	defer cancel()
	return r.engine.State(stateCtx, inst) == engine.Stopped
}
