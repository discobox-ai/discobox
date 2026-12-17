package sandboxruntime

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// What an accepted operation does, as ADR 26-12-12-825 §9 lists it, is tested on
// the core both runtimes share, with operations whose bodies the test holds.

func newOperationCore(t *testing.T) *sandboxCore {
	t.Helper()
	return &sandboxCore{root: layout.ContainerAt(t.TempDir())}
}

// operation is a test's accepted operation: body runs on the agent's own
// context, counts its runs, and waits for release before it returns result.
type operation struct {
	runs    atomic.Int32
	started chan struct{}
	release chan struct{}
	result  error
	ctx     atomic.Value
}

func newOperation(result error) *operation {
	return &operation{started: make(chan struct{}, 8), release: make(chan struct{}), result: result}
}

func (o *operation) body(ctx context.Context) (struct{}, error) {
	o.runs.Add(1)
	o.ctx.Store(ctx)
	o.started <- struct{}{}
	select {
	case <-o.release:
	case <-ctx.Done():
		return struct{}{}, ctx.Err()
	}
	return struct{}{}, o.result
}

func runTestOperation(ctx context.Context, c *sandboxCore, id string, kind opKind, a admission, body func(context.Context) (struct{}, error)) error {
	_, err := runOp(ctx, c, opRun[struct{}]{
		id: id, kind: kind, admission: a,
		lock: func(ctx context.Context) (func(), error) { return c.lockPower(ctx, id, string(kind)) },
		body: body,
	})
	return err
}

func epochAdmission(epoch int64, wake int64) admission {
	return admission{hasEpoch: true, epoch: epoch, wake: wake}
}

func awaitStarted(t *testing.T, o *operation) {
	t.Helper()
	select {
	case <-o.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the operation never started")
	}
}

func awaitNoOperation(t *testing.T, c *sandboxCore, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := c.operationInFlight(id); !ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the operation never ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAnAcceptedOperationRunsToItsEndWhenItsCallerGoesAway(t *testing.T) {
	c := newOperationCore(t)
	op := newOperation(nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() { done <- runTestOperation(ctx, c, "box", opStart, admission{}, op.body) }()
	awaitStarted(t, op)
	cancel(errors.New("the server restarted"))
	err := <-done
	if !errors.Is(err, ErrOperationRunning) || !errors.Is(err, context.Canceled) {
		t.Fatalf("the caller's answer = %v, want the operation running, ended by its context", err)
	}
	if opCtx, _ := op.ctx.Load().(context.Context); opCtx.Err() != nil {
		t.Fatalf("the operation's context ended with its caller's: %v", opCtx.Err())
	}
	close(op.release)
	awaitNoOperation(t, c, "box")
	if err := c.background.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAFailureIsReadByTheRetryOfItsAdmissionAndNotRunAgain(t *testing.T) {
	c := newOperationCore(t)
	boom := errors.New("apply failed")
	op := newOperation(boom)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runTestOperation(ctx, c, "box", opStart, epochAdmission(5, 7), op.body) }()
	awaitStarted(t, op)
	cancel()
	<-done
	close(op.release)
	awaitNoOperation(t, c, "box")

	again := newOperation(nil)
	err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 7), again.body)
	if !errors.Is(err, boom) || again.runs.Load() != 0 {
		t.Fatalf("retry of the same admission = %v after %d runs, want the failure read with nothing run", err, again.runs.Load())
	}
	// Reading does not remove it: an answer lost again is read again.
	if err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 7), again.body); !errors.Is(err, boom) {
		t.Fatalf("second read = %v", err)
	}
	// A new epoch is a new start. It runs.
	close(again.release)
	if err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(6, 7), again.body); err != nil || again.runs.Load() != 1 {
		t.Fatalf("a start at a new epoch = %v after %d runs, want it run", err, again.runs.Load())
	}
}

func TestAStartThatJoinedReadsTheFailureOfTheStartItJoined(t *testing.T) {
	c := newOperationCore(t)
	boom := errors.New("apply failed")
	first := newOperation(boom)
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { firstDone <- runTestOperation(firstCtx, c, "box", opStart, epochAdmission(5, 0), first.body) }()
	awaitStarted(t, first)
	cancelFirst()
	<-firstDone

	// The person starts again, at epoch 6, and joins the start in flight.
	second := newOperation(nil)
	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelSecond()
	err := runTestOperation(secondCtx, c, "box", opStart, epochAdmission(6, 0), second.body)
	if !errors.Is(err, ErrOperationRunning) || second.runs.Load() != 0 {
		t.Fatalf("a start that joined = %v after %d runs, want the operation running and nothing of its own run", err, second.runs.Load())
	}
	close(first.release)
	awaitNoOperation(t, c, "box")

	err = runTestOperation(context.Background(), c, "box", opStart, epochAdmission(6, 0), second.body)
	if !errors.Is(err, boom) || second.runs.Load() != 0 {
		t.Fatalf("the retry at epoch 6 = %v after %d runs, want the failure kept under 5 and 6", err, second.runs.Load())
	}
}

func TestAStartWithoutAnEpochNeverReadsAKeptFailure(t *testing.T) {
	c := newOperationCore(t)
	first := newOperation(errors.New("failed"))
	close(first.release)
	if err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 0), first.body); err == nil {
		t.Fatal("the first start succeeded")
	}
	second := newOperation(nil)
	close(second.release)
	if err := runTestOperation(context.Background(), c, "box", opEnsure, admission{}, second.body); err != nil || second.runs.Load() != 1 {
		t.Fatalf("an ensure-running after a failed start = %v after %d runs, want it run", err, second.runs.Load())
	}
}

func TestACreateJoinsTheCreateOfItsAdmissionAndQueuesOtherwise(t *testing.T) {
	c := newOperationCore(t)
	create := newOperation(nil)
	same := admission{create: "a"}
	done := make(chan error, 1)
	go func() { done <- runTestOperation(context.Background(), c, "box", opCreate, same, create.body) }()
	awaitStarted(t, create)

	joined := newOperation(nil)
	joinedDone := make(chan error, 1)
	go func() { joinedDone <- runTestOperation(context.Background(), c, "box", opCreate, same, joined.body) }()
	// Joined before anything queues behind the create: a join never passes a
	// waiter.
	time.Sleep(100 * time.Millisecond)

	other := newOperation(nil)
	otherDone := make(chan error, 1)
	go func() {
		otherDone <- runTestOperation(context.Background(), c, "box", opCreate, admission{create: "b"}, other.body)
	}()
	// A start never joins a create, which may leave the sandbox stopped.
	start := newOperation(nil)
	startDone := make(chan error, 1)
	go func() {
		startDone <- runTestOperation(context.Background(), c, "box", opStart, admission{}, start.body)
	}()
	time.Sleep(100 * time.Millisecond)
	if joined.runs.Load() != 0 || other.runs.Load() != 0 || start.runs.Load() != 0 {
		t.Fatalf("runs while the create ran: joined %d, other %d, start %d, want none", joined.runs.Load(), other.runs.Load(), start.runs.Load())
	}
	close(create.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-joinedDone; err != nil || joined.runs.Load() != 0 {
		t.Fatalf("the create that joined = %v after %d runs, want the first's outcome and nothing run", err, joined.runs.Load())
	}
	close(other.release)
	close(start.release)
	if err := <-otherDone; err != nil {
		t.Fatal(err)
	}
	if err := <-startDone; err != nil {
		t.Fatal(err)
	}
	if other.runs.Load() != 1 || start.runs.Load() != 1 {
		t.Fatalf("other %d, start %d runs, want one each once the create ended", other.runs.Load(), start.runs.Load())
	}
}

func TestAKeptCreateIsReadOnlyWhileItsBoxStands(t *testing.T) {
	c := newOperationCore(t)
	standing := true
	create := func(op *operation) error {
		_, err := runOp(context.Background(), c, opRun[struct{}]{
			id: "box", kind: opCreate, admission: admission{create: "a"},
			lock:   func(ctx context.Context) (func(), error) { return c.lockPower(ctx, "box", "create") },
			stands: func(context.Context) bool { return standing },
			body:   op.body,
		})
		return err
	}
	first := newOperation(nil)
	close(first.release)
	if err := create(first); err != nil {
		t.Fatal(err)
	}
	second := newOperation(nil)
	close(second.release)
	if err := create(second); err != nil || second.runs.Load() != 0 {
		t.Fatalf("a create resent after its success = %v after %d runs, want the answer read", err, second.runs.Load())
	}
	standing = false
	if err := create(second); err != nil || second.runs.Load() != 1 {
		t.Fatalf("a create whose box was removed = %v after %d runs, want it run", err, second.runs.Load())
	}
}

func TestAStalledOutcomeIsNeverKept(t *testing.T) {
	c := newOperationCore(t)
	first := newOperation(outcomeUnknown(errors.New("the driver did not answer")))
	close(first.release)
	err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 0), first.body)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("the first start = %v, want it stalled", err)
	}
	second := newOperation(nil)
	close(second.release)
	if err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 0), second.body); err != nil || second.runs.Load() != 1 {
		t.Fatalf("the retry after a stall = %v after %d runs, want it run again", err, second.runs.Load())
	}
}

func TestAWaitThatGivesUpOnTheLockLeavesNoRegistrationBehind(t *testing.T) {
	c := newOperationCore(t)
	release, err := c.lockPower(context.Background(), "box", "start")
	if err != nil {
		t.Fatal(err)
	}
	gaveUp, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	skipped := newOperation(nil)
	if err := runTestOperation(gaveUp, c, "box", opStart, admission{}, skipped.body); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a start that gave up on the lock = %v", err)
	}
	if skipped.runs.Load() != 0 {
		t.Fatal("a request that was never accepted ran")
	}
	release()

	running := newOperation(nil)
	go func() { _ = runTestOperation(context.Background(), c, "box", opStart, admission{}, running.body) }()
	awaitStarted(t, running)
	retry := newOperation(nil)
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelRetry()
	// Joined, not queued: its own body never runs, and its wait ends running.
	if err := runTestOperation(retryCtx, c, "box", opStart, admission{}, retry.body); !errors.Is(err, ErrOperationRunning) || retry.runs.Load() != 0 {
		t.Fatalf("a retry of a start still running = %v after %d runs, want it to join", err, retry.runs.Load())
	}
	close(running.release)
	awaitNoOperation(t, c, "box")
}

func TestAStopQueuedBehindAStartKeepsALaterStartFromJoining(t *testing.T) {
	c := newOperationCore(t)
	running := newOperation(nil)
	go func() { _ = runTestOperation(context.Background(), c, "box", opStart, admission{}, running.body) }()
	awaitStarted(t, running)

	stopped := make(chan struct{})
	go func() {
		unlock, err := c.lockPowerOp(context.Background(), "box", "stop")
		if err == nil {
			unlock()
		}
		close(stopped)
	}()
	time.Sleep(50 * time.Millisecond)
	later := newOperation(nil)
	close(later.release)
	laterDone := make(chan error, 1)
	go func() {
		laterDone <- runTestOperation(context.Background(), c, "box", opStart, admission{}, later.body)
	}()
	time.Sleep(50 * time.Millisecond)
	if later.runs.Load() != 0 {
		t.Fatal("a start joined past a stop queued behind the first")
	}
	close(running.release)
	<-stopped
	if err := <-laterDone; err != nil || later.runs.Load() != 1 {
		t.Fatalf("the later start = %v after %d runs, want it queued behind the stop and run", err, later.runs.Load())
	}
}

func TestHousekeepingQueuedBehindAStartNeitherBlocksAJoinNorDropsAFailure(t *testing.T) {
	c := newOperationCore(t)
	boom := errors.New("failed")
	running := newOperation(boom)
	go func() {
		_ = runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 0), running.body)
	}()
	awaitStarted(t, running)
	settled := make(chan struct{})
	go func() {
		unlock, err := c.lockPower(context.Background(), "box", "freeze settle")
		if err == nil {
			unlock()
		}
		close(settled)
	}()
	time.Sleep(50 * time.Millisecond)
	joiner := newOperation(nil)
	joinCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := runTestOperation(joinCtx, c, "box", opStart, admission{}, joiner.body); !errors.Is(err, ErrOperationRunning) || joiner.runs.Load() != 0 {
		t.Fatalf("a start behind housekeeping = %v after %d runs, want it to join", err, joiner.runs.Load())
	}
	close(running.release)
	<-settled
	awaitNoOperation(t, c, "box")
	if err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 0), joiner.body); !errors.Is(err, boom) {
		t.Fatalf("housekeeping dropped the kept failure: %v", err)
	}
}

func TestAStopWhoseWaitEndsBehindAnAcceptedOperationSaysSo(t *testing.T) {
	c := newOperationCore(t)
	running := newOperation(nil)
	go func() { _ = runTestOperation(context.Background(), c, "box", opStart, admission{}, running.body) }()
	awaitStarted(t, running)
	budget, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := c.lockPowerOp(budget, "box", "stop")
	var behind *BehindOperationError
	if !errors.As(err, &behind) || behind.Kind != "start" || !errors.Is(err, ErrBehindOperation) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stop behind a start = %v, want it to say a start is running", err)
	}
	// A wait that ends on a lock no operation holds is as it was.
	close(running.release)
	awaitNoOperation(t, c, "box")
	release, err := c.lockPower(context.Background(), "box", "start")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	budget2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if _, err := c.lockPowerOp(budget2, "box", "stop"); errors.Is(err, ErrBehindOperation) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stop behind a lock no operation holds = %v", err)
	}
}

func TestCancellingTheOperationsLeavesEachStalledAndKeepsNothing(t *testing.T) {
	c := newOperationCore(t)
	running := newOperation(nil)
	done := make(chan error, 1)
	go func() {
		done <- runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 0), running.body)
	}()
	awaitStarted(t, running)
	bound, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.CancelOperations(bound)
	if err := <-done; !errors.Is(err, ErrStalled) {
		t.Fatalf("an operation the agent ended = %v, want it stalled", err)
	}
	// Nothing is kept of it, and nothing more is accepted once the agent ends
	// its operations.
	if rec := c.ops.records["box"]; rec != nil && rec.kept != nil {
		t.Fatalf("an operation the agent ended left %v kept", rec.kept)
	}
}

func TestADrainWaitsForAnOperationAcceptedWhileItDrained(t *testing.T) {
	c := newOperationCore(t)
	running := newOperation(nil)
	go func() { _ = runTestOperation(context.Background(), c, "box", opStart, admission{}, running.body) }()
	awaitStarted(t, running)
	waited := make(chan error, 1)
	go func() { waited <- c.AwaitBackground(context.Background()) }()
	select {
	case <-waited:
		t.Fatal("the drain's wait returned with an operation running")
	case <-time.After(50 * time.Millisecond):
	}
	close(running.release)
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
}

// awaitOperationEnd waits for the accepted operation of sandboxID, if any, to
// end.
func (f *machineFixture) awaitOperationEnd(t *testing.T, sandboxID string) {
	t.Helper()
	awaitNoOperation(t, &f.runtime.sandboxCore, sandboxID)
}

// Only a stop, archive or removal is told it waited behind an accepted
// operation: a start that gives up on the lock behind a create is the call
// that ran out of budget before it was accepted (ADR 26-12-12-825 §3).
func TestAStartThatGivesUpOnTheLockBehindACreateIsNotBehindOperation(t *testing.T) {
	c := newOperationCore(t)
	create := newOperation(nil)
	go func() {
		_ = runTestOperation(context.Background(), c, "box", opCreate, admission{create: "a"}, create.body)
	}()
	awaitStarted(t, create)
	budget, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := runTestOperation(budget, c, "box", opStart, admission{}, newOperation(nil).body)
	if errors.Is(err, ErrBehindOperation) || errors.Is(err, ErrOperationRunning) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a start that gave up on the lock = %v, want its own deadline", err)
	}
	close(create.release)
	awaitNoOperation(t, c, "box")
}

// A create's digest is the same each time for the same request: the generated
// request types marshal their maps in Go's random order, so two creates with
// several source references would otherwise never join or read a kept outcome.
func TestTheDigestOfACreateWithSeveralSourceReferencesIsStable(t *testing.T) {
	refs := workerclient.SandboxConfigSourceCodeReferences{}
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		refs[name] = workerclient.GitSource{}
	}
	req := &workerapimodel.PoolSandboxCreateRequest{}
	req.Config.SourceCodeReferences = workerclient.NewOptSandboxConfigSourceCodeReferences(refs)
	first := createAdmission(req)
	for range 50 {
		if got := createAdmission(req); got != first {
			t.Fatalf("the same create digested to %q then %q", first.create, got.create)
		}
	}
}

// A cleanup that runs because the request's deadline passed is not bound by it:
// a stop that inherited the past deadline would be abandoned at once and leave
// the machine running.
func TestACleanupOfAnOperationIsNotBoundByItsRequestsDeadline(t *testing.T) {
	past := context.WithValue(context.Background(), requestBoundKey{}, time.Now().Add(-time.Minute))
	bounded, cancel := requestBound(past)
	cancel()
	if bounded.Err() == nil {
		t.Fatal("a step of the operation is not bound by the request's deadline")
	}
	cleanup, endCleanup := requestBound(detach(past))
	defer endCleanup()
	if err := cleanup.Err(); err != nil {
		t.Fatalf("a detached cleanup is bound by the request's deadline: %v", err)
	}
	if _, ok := cleanup.Deadline(); ok {
		t.Fatal("a detached cleanup has the request's deadline")
	}
}

// A panic in an operation's body is its failed outcome, not the agent's end.
func TestAPanicInAnOperationIsItsFailure(t *testing.T) {
	c := newOperationCore(t)
	err := runTestOperation(context.Background(), c, "box", opStart, admission{}, func(context.Context) (struct{}, error) {
		panic("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("a panicking operation = %v, want its failure", err)
	}
	awaitNoOperation(t, c, "box")
}

// A joiner the fence refuses leaves nothing on the operation it asked to join:
// when that operation fails, the same stale epoch is told it is not authorized,
// not answered with the operation's failure.
func TestARefusedJoinerLeavesNoAdmissionBehind(t *testing.T) {
	c := newOperationCore(t)
	boom := errors.New("apply failed")
	op := newOperation(boom)
	go func() { _ = runTestOperation(context.Background(), c, "box", opStart, epochAdmission(5, 0), op.body) }()
	awaitStarted(t, op)
	refused := errors.New("not authorized")
	_, err := runOp(context.Background(), c, opRun[struct{}]{
		id: "box", kind: opStart, admission: epochAdmission(4, 0),
		lock:      func(ctx context.Context) (func(), error) { return c.lockPower(ctx, "box", "start") },
		joinFence: func(context.Context) error { return refused },
		body:      op.body,
	})
	if !errors.Is(err, refused) {
		t.Fatalf("a stale joiner = %v, want the fence's refusal", err)
	}
	close(op.release)
	awaitNoOperation(t, c, "box")
	again := newOperation(nil)
	close(again.release)
	if err := runTestOperation(context.Background(), c, "box", opStart, epochAdmission(4, 0), again.body); err != nil || again.runs.Load() != 1 {
		t.Fatalf("the refused epoch's retry = %v after %d runs, want it run on its own", err, again.runs.Load())
	}
}

// Once the agent has begun to end its operations, a request accepted later
// would run on a context nothing cancels: it is refused.
func TestNothingIsAcceptedOnceTheOperationsAreBeingEnded(t *testing.T) {
	c := newOperationCore(t)
	c.CancelOperations(context.Background())
	again := newOperation(nil)
	err := runTestOperation(context.Background(), c, "box", opStart, admission{}, again.body)
	if !errors.Is(err, errAgentEnding) || !errors.Is(err, ErrStalled) || again.runs.Load() != 0 {
		t.Fatalf("a request after the agent began to end its operations = %v after %d runs", err, again.runs.Load())
	}
}

// Two creates of the same request, whose optional fields are mostly unset, are
// keyed: an unset optional is not a reason to key no create at all.
func TestACreateWithUnsetFieldsIsKeyed(t *testing.T) {
	a, b := createAdmission(&workerapimodel.PoolSandboxCreateRequest{}), createAdmission(&workerapimodel.PoolSandboxCreateRequest{})
	if a != b || strings.HasPrefix(a.create, "unkeyed") {
		t.Fatalf("empty creates digested to %q and %q, want one key", a.create, b.create)
	}
}
