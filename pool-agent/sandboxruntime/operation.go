package sandboxruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// A pool agent owns the power operations it accepts (ADR 26-12-12-825): a
// start, an admitted start, a restart, an ensure-running and a create run on a
// context of the agent's own once the request holding the sandbox's power lock
// is accepted, so a server restart that ends the request does not cut them. A
// retry finds the operation by its sandbox and joins it, or reads the outcome
// it kept, when it asks for the same thing.

// opKind is what an accepted operation does.
type opKind string

const (
	opStart   opKind = "start"
	opRestart opKind = "restart"
	opEnsure  opKind = "ensure-running"
	opCreate  opKind = "create"
)

// admission says which request a retry is of (825 §2). The zero admission is
// none: a start without an epoch, a restart and an ensure-running.
type admission struct {
	hasEpoch bool
	epoch    int64
	// wake is the wake time of a scheduled wake's start, in Unix nanoseconds.
	wake int64
	// create is a digest of the fields of a create that decide what is built.
	create string
}

func (a admission) none() bool { return a == admission{} }

func startAdmission(req *workerapimodel.PoolSandboxOperationRequest) admission {
	if req == nil || !req.StartEpoch.IsSet() {
		return admission{}
	}
	a := admission{hasEpoch: true, epoch: req.StartEpoch.Value}
	if wake := startWake(req); !wake.IsZero() {
		a.wake = wake.UnixNano()
	}
	return a
}

// createAdmission digests the fields of a create that decide what is built: the
// spec fingerprint, the bundle and harness pins, the harness change, Start and
// the epoch it was decided on, the size and the sources to pull. The credential and egress fields are left out:
// they change between attempts with nothing to rebuild, and the server delivers
// them again after the create (825 §2).
func createAdmission(req *workerapimodel.PoolSandboxCreateRequest) admission {
	key := []json.RawMessage{
		optJSON(req.PullSources), optJSON(req.Agent), optJSON(req.Bundles), optJSON(req.HarnessChangeId),
		optJSON(req.Config.SpecFingerprint), optJSON(req.Config.Start), optJSON(req.StartEpoch), optJSON(req.Config.Source),
		optJSON(req.Config.SourceCodeReferences), optJSON(req.Size),
	}
	data, err := canonicalJSON(key)
	if err != nil {
		// Never joined or read: a request that cannot be keyed is its own.
		return admission{create: fmt.Sprintf("unkeyed-%d", time.Now().UnixNano())}
	}
	sum := sha256.Sum256(data)
	return admission{create: hex.EncodeToString(sum[:])}
}

// optJSON is an optional request field as JSON, null when it is unset: a
// generated optional writes nothing for a field that is not set, which is not
// JSON, and a digest that failed on it would key no create at all.
func optJSON(v json.Marshaler) json.RawMessage {
	raw, err := v.MarshalJSON()
	if err != nil || len(raw) == 0 {
		return json.RawMessage("null")
	}
	return raw
}

// canonicalJSON encodes v with every object's keys sorted. The generated
// request types marshal their maps in Go's random map order, so the same create
// would otherwise digest differently each time.
func canonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	// Numbers stay as written: a float64 would merge integers past 2^53.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, err
	}
	return json.Marshal(tree)
}

// powerOp is an accepted operation in flight.
type powerOp struct {
	kind       opKind
	admissions []admission
	done       chan struct{}
	cancel     context.CancelFunc
	// result and err are the outcome, set before done is closed.
	result any
	err    error
}

func (o *powerOp) holds(a admission) bool {
	for _, held := range o.admissions {
		if held == a {
			return true
		}
	}
	return false
}

// keptOutcome is the known outcome of the last operation, kept for the
// admissions it answered (825 §2).
type keptOutcome struct {
	kind       opKind
	admissions []admission
	result     any
	err        error
}

func (k *keptOutcome) holds(a admission) bool {
	for _, held := range k.admissions {
		if held == a {
			return true
		}
	}
	return false
}

// opRecord is a sandbox's operation record: at most one per sandbox.
type opRecord struct {
	// waiters counts the power operations registered for the lock and not yet
	// accepted.
	waiters int
	current *powerOp
	kept    *keptOutcome
}

func (r *opRecord) empty() bool { return r.waiters == 0 && r.current == nil && r.kept == nil }

// opTable holds every sandbox's record, under one mutex: its critical sections
// are map reads and writes, so a join and a waiter never pass each other
// unseen.
type opTable struct {
	mu      sync.Mutex
	records map[string]*opRecord
	running map[*powerOp]struct{}
	// canceling is set once the agent has begun to end its operations (its
	// exit): a request accepted after that would run on a context nothing
	// cancels.
	canceling bool
}

func (t *opTable) record(id string) *opRecord {
	if t.records == nil {
		t.records = map[string]*opRecord{}
	}
	rec := t.records[id]
	if rec == nil {
		rec = &opRecord{}
		t.records[id] = rec
	}
	return rec
}

func (t *opTable) tidy(id string) {
	if rec := t.records[id]; rec != nil && rec.empty() {
		delete(t.records, id)
	}
}

// OperationRunningError is what a request that waited on an accepted
// operation answers when its own wait ended first: the operation goes on, and
// a retry joins it or reads its outcome (825 §3).
type OperationRunningError struct {
	Kind string
	// Err is why the wait ended.
	Err error
}

func (e *OperationRunningError) Error() string {
	return fmt.Sprintf("the pool is still running this sandbox's %s, and goes on with it: %v", e.Kind, e.Err)
}

func (e *OperationRunningError) Unwrap() error { return e.Err }

// Is makes every OperationRunningError match ErrOperationRunning.
func (e *OperationRunningError) Is(target error) bool { return target == ErrOperationRunning }

// ErrOperationRunning matches an OperationRunningError.
var ErrOperationRunning = errors.New("the operation is running on the pool")

// BehindOperationError is what a stop, archive or removal answers when its
// budget ran out while an accepted operation held the sandbox's power lock:
// nothing of it was done (825 §3).
type BehindOperationError struct {
	Kind string
	Err  error
}

func (e *BehindOperationError) Error() string {
	return fmt.Sprintf("a %s of this sandbox is still running on the pool, and holds it: %v", e.Kind, e.Err)
}

func (e *BehindOperationError) Unwrap() error { return e.Err }

// Is makes every BehindOperationError match ErrBehindOperation.
func (e *BehindOperationError) Is(target error) bool { return target == ErrBehindOperation }

// ErrBehindOperation matches a BehindOperationError.
var ErrBehindOperation = errors.New("the sandbox's power lock is held by a running operation")

// registerWaiter registers a power operation on id's record before it waits
// for the lock, and returns what removes the registration. Removing it twice
// is harmless.
func (c *sandboxCore) registerWaiter(id string) func() {
	c.ops.mu.Lock()
	c.ops.record(id).waiters++
	c.ops.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.ops.mu.Lock()
			defer c.ops.mu.Unlock()
			if rec := c.ops.records[id]; rec != nil {
				rec.waiters--
				c.ops.tidy(id)
			}
		})
	}
}

// dropKept drops id's kept outcome: the power lock accepted another power
// operation.
func (c *sandboxCore) dropKept(id string) {
	c.ops.mu.Lock()
	defer c.ops.mu.Unlock()
	if rec := c.ops.records[id]; rec != nil {
		rec.kept = nil
		c.ops.tidy(id)
	}
}

// operationInFlight is the kind of the accepted operation holding id's lock.
func (c *sandboxCore) operationInFlight(id string) (opKind, bool) {
	c.ops.mu.Lock()
	defer c.ops.mu.Unlock()
	if rec := c.ops.records[id]; rec != nil && rec.current != nil {
		return rec.current.kind, true
	}
	return "", false
}

// behindOperation wraps err, a wait on id's power lock that ended, as
// BehindOperationError when an accepted operation holds the lock.
func (c *sandboxCore) behindOperation(id string, err error) error {
	if err == nil {
		return nil
	}
	if kind, ok := c.operationInFlight(id); ok {
		return &BehindOperationError{Kind: string(kind), Err: err}
	}
	return err
}

// opRun describes one accepted operation's way through acceptance.
type opRun[T any] struct {
	id        string
	kind      opKind
	admission admission
	// lock waits for what the operation holds (the start gate, the power
	// lock) on the request's context and returns what lets go of them. It is
	// run once the request has registered.
	lock func(ctx context.Context) (release func(), err error)
	// fence is what must still hold under the lock, on the request's context,
	// for the request to be accepted: the start epoch's authorization, a
	// create's early snapshot question.
	fence func(ctx context.Context) error
	// joinFence authorizes a request that joins: the start epoch alone. Nil is
	// none.
	joinFence func(ctx context.Context) error
	// stands reports, under the lock, whether a kept create success still
	// holds. Nil means a kept success is never answered.
	stands func(ctx context.Context) bool
	// body is the operation, run on the agent's own context with the lock held
	// until it returns.
	body func(ctx context.Context) (T, error)
}

// requestBoundKey carries on an accepted operation's context the deadline of
// the request that began it: the bound of a step that only its request bounds
// today (825 §4).
type requestBoundKey struct{}

// requestBound bounds ctx by the deadline of the request that began the
// accepted operation it belongs to, when there is one. A step that no window
// of its own bounds calls it, so it runs no shorter and no longer than it did
// on the request's own context.
func requestBound(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Value(requestBoundKey{}).(time.Time); ok {
		return context.WithDeadline(ctx, deadline)
	}
	return ctx, func() {}
}

// detach is ctx cut loose from the cancellation and the request bound of the
// operation it belongs to, for a cleanup that must run to its own end: a
// machine stopped because its start failed, a boot's wait for its agent. A
// cleanup that kept the bound would be abandoned at once when the request's
// deadline is the reason it runs.
func detach(ctx context.Context) context.Context {
	return context.WithValue(context.WithoutCancel(ctx), requestBoundKey{}, nil)
}

func canJoin(current, asked opKind) bool {
	switch asked {
	case opStart, opEnsure:
		return current == opStart || current == opRestart || current == opEnsure
	case opCreate:
		return current == opCreate
	}
	return false
}

// readsKept is whether a request of this kind reads a kept outcome: an
// admitted start and a create (825 §2). A start without an epoch, a restart
// and an ensure-running never do.
func (a admission) readsKept() bool { return !a.none() }

// begin settles, under the record's mutex, what a request does first: read a
// kept failure, join the operation in flight, or register as a waiter. A kept
// create success is read only under the lock (keptNow), where its box can be
// looked at.
func (c *sandboxCore) begin(id string, kind opKind, a admission) (join *powerOp, kept *keptOutcome) {
	c.ops.mu.Lock()
	defer c.ops.mu.Unlock()
	rec := c.ops.record(id)
	defer c.ops.tidy(id)
	if a.readsKept() && rec.kept != nil && rec.kept.err != nil && rec.kept.holds(a) {
		return nil, rec.kept
	}
	if cur := rec.current; cur != nil && rec.waiters == 0 && canJoin(cur.kind, kind) && (kind != opCreate || cur.holds(a)) {
		return cur, nil
	}
	rec.waiters++
	return nil, nil
}

// admit records a joiner's admission on the operation it joined, once its fence
// has passed: a joiner the fence refused is not answered by what the operation
// leaves kept. An operation that has ended keeps nothing for it.
func (c *sandboxCore) admit(op *powerOp, a admission) {
	if a.none() {
		return
	}
	c.ops.mu.Lock()
	defer c.ops.mu.Unlock()
	if _, running := c.ops.running[op]; running && !op.holds(a) {
		op.admissions = append(op.admissions, a)
	}
}

// keptNow reads, once the request holds the lock, a kept outcome for a.
func (c *sandboxCore) keptNow(id string, a admission) *keptOutcome {
	if !a.readsKept() {
		return nil
	}
	c.ops.mu.Lock()
	defer c.ops.mu.Unlock()
	if rec := c.ops.records[id]; rec != nil && rec.kept != nil && rec.kept.holds(a) {
		return rec.kept
	}
	return nil
}

// runOp takes a request through acceptance and runs its operation to its end
// on the agent's own context, as 825 §§1-2 say.
func runOp[T any](ctx context.Context, c *sandboxCore, run opRun[T]) (T, error) {
	var zero T
	join, kept := c.begin(run.id, run.kind, run.admission)
	switch {
	case kept != nil:
		result, _ := kept.result.(T)
		return result, kept.err
	case join != nil:
		if run.joinFence != nil {
			if err := run.joinFence(ctx); err != nil {
				return zero, err
			}
		}
		c.admit(join, run.admission)
		return waitOp[T](ctx, run, join)
	}
	unregister := func() {
		c.ops.mu.Lock()
		defer c.ops.mu.Unlock()
		if rec := c.ops.records[run.id]; rec != nil {
			rec.waiters--
			c.ops.tidy(run.id)
		}
	}
	registered := true
	defer func() {
		if registered {
			unregister()
		}
	}()
	release, err := run.lock(ctx)
	if err != nil {
		return zero, err
	}
	accepted := false
	defer func() {
		if !accepted {
			release()
		}
	}()
	// The operation this request queued behind may have ended meanwhile.
	if kept := c.keptNow(run.id, run.admission); kept != nil {
		// A kept create success is answered only while its box stands.
		if kept.err != nil || (run.stands != nil && run.stands(ctx)) {
			result, _ := kept.result.(T)
			return result, kept.err
		}
		c.dropKept(run.id)
	}
	if run.fence != nil {
		if err := run.fence(ctx); err != nil {
			return zero, err
		}
	}
	// Accepted: from here no step runs on the request's context.
	opCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if deadline, ok := ctx.Deadline(); ok {
		opCtx = context.WithValue(opCtx, requestBoundKey{}, deadline)
	}
	op := &powerOp{kind: run.kind, done: make(chan struct{}), cancel: cancel}
	if !run.admission.none() {
		op.admissions = []admission{run.admission}
	}
	// Counted before the operation is findable by CancelOperations, so an exit
	// that cancels it also waits for it.
	c.ops.mu.Lock()
	if c.ops.canceling {
		c.ops.mu.Unlock()
		return zero, &stalledError{err: errAgentEnding}
	}
	ended := c.background.Begin()
	rec := c.ops.record(run.id)
	rec.waiters--
	registered = false
	rec.kept = nil
	rec.current = op
	if c.ops.running == nil {
		c.ops.running = map[*powerOp]struct{}{}
	}
	c.ops.running[op] = struct{}{}
	c.ops.mu.Unlock()
	accepted = true
	go func() {
		defer ended()
		result, err := runBody(opCtx, run.body)
		if err != nil {
			err = PowerOutcome(err)
			// A context that ended under the operation (the agent's drain or
			// exit) leaves its outcome unknown (825 §4).
			if opCtx.Err() != nil && !errors.Is(err, ErrStalled) && !errors.Is(err, ErrSnapshotPending) && !definiteOutcome(err) {
				err = &stalledError{err: err}
			}
		}
		cancel()
		c.finishOp(run.id, op, any(result), err)
		release()
		close(op.done)
	}()
	return waitOp[T](ctx, run, op)
}

// runBody runs an operation's body, and answers a panic in it as a failed
// outcome: the body no longer runs under a request's own recover, so a panic
// would end the agent and every sandbox it manages.
func runBody[T any](ctx context.Context, body func(context.Context) (T, error)) (result T, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "a power operation panicked", "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("the power operation panicked: %v", p)
		}
	}()
	return body(ctx)
}

// errAgentEnding is why a request is refused when the agent is ending its
// operations to exit, before it was accepted. It is answered stalled, as an
// operation the exit cut is (825 §6): the control plane retries, and the retry
// reaches the agent that replaces this one.
var errAgentEnding = errors.New("the pool agent is shutting down")

// finishOp records the operation's end: its known outcome is kept, a stalled
// one is not (825 §2).
func (c *sandboxCore) finishOp(id string, op *powerOp, result any, err error) {
	c.ops.mu.Lock()
	defer c.ops.mu.Unlock()
	op.result, op.err = result, err
	delete(c.ops.running, op)
	rec := c.ops.records[id]
	if rec == nil {
		return
	}
	if rec.current == op {
		rec.current = nil
	}
	if errors.Is(err, ErrStalled) || errors.Is(err, ErrSnapshotPending) {
		c.ops.tidy(id)
		return
	}
	switch {
	case op.kind == opCreate:
		rec.kept = &keptOutcome{kind: op.kind, admissions: op.admissions, result: result, err: err}
	case err != nil && len(op.admissions) > 0:
		rec.kept = &keptOutcome{kind: op.kind, admissions: op.admissions, err: err}
	}
	c.ops.tidy(id)
}

// runningCreates are the sandboxes whose create was accepted and has not
// finished.
func (c *sandboxCore) runningCreates() []string {
	c.ops.mu.Lock()
	defer c.ops.mu.Unlock()
	var ids []string
	for id, rec := range c.ops.records {
		if rec.current != nil && rec.current.kind == opCreate {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// CancelOperations ends the context of every accepted operation still
// running, which leaves each stalled (825 §6), and waits until ctx ends for
// them to finish.
func (c *sandboxCore) CancelOperations(ctx context.Context) {
	c.ops.mu.Lock()
	c.ops.canceling = true
	ending := make([]*powerOp, 0, len(c.ops.running))
	for op := range c.ops.running {
		op.cancel()
		ending = append(ending, op)
	}
	c.ops.mu.Unlock()
	// Only the operations canceled are waited for: a detached boot that
	// nothing here cancels does not hold the exit.
	for _, op := range ending {
		select {
		case <-op.done:
		case <-ctx.Done():
			slog.Warn("operations still ending when the agent exits", "error", ctx.Err())
			return
		}
	}
}

func waitOp[T any](ctx context.Context, run opRun[T], op *powerOp) (T, error) {
	var zero T
	select {
	case <-op.done:
		result, _ := op.result.(T)
		return result, op.err
	case <-ctx.Done():
	}
	if run.kind == opCreate {
		return zero, ctx.Err()
	}
	return zero, &OperationRunningError{Kind: string(run.kind), Err: ctx.Err()}
}

// joinFence is the fence of a request that joins an operation in flight: its
// start epoch, asked of the server as it is when the request is accepted
// (authorizeStart), not the rest of authorizeExplicitStart, whose
// finishSuspend needs the power lock the joiner does not hold (825 §2).
func (c *sandboxCore) joinFence(sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) func(context.Context) error {
	if req == nil || !req.StartEpoch.IsSet() {
		return nil
	}
	return func(ctx context.Context) error { return c.checkStartEpoch(ctx, sandboxID, req.StartEpoch.Value) }
}

// checkStartEpoch asks the server whether epoch is still the sandbox's
// current one.
func (c *sandboxCore) checkStartEpoch(ctx context.Context, sandboxID string, epoch int64) error {
	if c.authorizeStart == nil {
		return fmt.Errorf("explicit start authorization is unavailable")
	}
	if err := c.authorizeStart(ctx, sandboxID, epoch); err != nil {
		return fmt.Errorf("%w: %w", ErrStartNotAuthorized, err)
	}
	return nil
}

// authorizeCreateStart is the fence of a create that asks for a start: the
// epoch the server decided the start on must still be current when the pool
// accepts the create. A stop the server admitted since moved it, so a create
// sent before that stop does not start the sandbox after it (#2734). The
// server then sends the create again on what it has recorded by then. A create
// that asks for no start, or that carries no epoch, is not checked.
func (c *sandboxCore) authorizeCreateStart(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest) error {
	if !createStarts(req) || !req.StartEpoch.IsSet() {
		return nil
	}
	return c.checkStartEpoch(ctx, sandboxID, req.StartEpoch.Value)
}

type sourcePullKey struct{}

// WithSourcePull marks ctx of a CreateSandbox with the pull of the create's
// sources, which the runtime runs beside the create from the moment it accepts
// it, and answers with the create's own outcome in Sandbox.SourceDeliveries
// (ADR 26-12-12-825 §1). A create cut or answered "pending" before it was
// accepted pulls nothing.
func WithSourcePull(ctx context.Context, pull func(context.Context) (map[string]sourcecache.Delivery, error)) context.Context {
	return context.WithValue(ctx, sourcePullKey{}, pull)
}

// pullError is a source pull's error, which is a failed create as it always
// was and is never read as stalled.
type pullError struct{ err error }

func (e *pullError) Error() string { return e.err.Error() }
func (e *pullError) Unwrap() error { return e.err }

// stagedKey marks a create's context with what tells the source pull beside
// it that the create has staged the sandbox's proxy policy (markStaged), and
// the pull's context with the channel that says so (AwaitStaged).
type (
	markStagedKey struct{}
	stagedKey     struct{}
)

// markStaged tells the source pull beside a create that the sandbox's proxy
// policy is written: its sentinels, their routes and its client certificate.
// It does nothing on a context no pull runs beside.
func markStaged(ctx context.Context) {
	if mark, ok := ctx.Value(markStagedKey{}).(func()); ok {
		mark()
	}
}

// AwaitStaged waits, in a create's source pull, until the create has staged
// the sandbox's proxy policy or has ended without it: a bound pull is decided
// from the box's bindings as the proxy holds them (ADR 26-12-21-520 §2). A
// pull no create runs beside does not wait.
func AwaitStaged(ctx context.Context) error {
	staged, ok := ctx.Value(stagedKey{}).(<-chan struct{})
	if !ok {
		return nil
	}
	select {
	case <-staged:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// withSourcePull runs create with the context's source pull beside it.
func withSourcePull(ctx context.Context, create func(context.Context) (*Sandbox, error)) (*Sandbox, error) {
	pull, _ := ctx.Value(sourcePullKey{}).(func(context.Context) (map[string]sourcecache.Delivery, error))
	if pull == nil {
		return create(ctx)
	}
	var deliveries map[string]sourcecache.Delivery
	var pullErr error
	staged := make(chan struct{})
	var once sync.Once
	mark := func() { once.Do(func() { close(staged) }) }
	done := make(chan struct{})
	go func() {
		defer close(done)
		deliveries, pullErr = pull(context.WithValue(ctx, stagedKey{}, (<-chan struct{})(staged)))
	}()
	sb, err := create(context.WithValue(ctx, markStagedKey{}, mark))
	mark()
	<-done
	if err == nil && pullErr != nil {
		err = pullErr
		// A pull the agent's own exit cut is no failure of the create: it
		// leaves the outcome unknown (825 §9).
		if ctx.Err() == nil {
			err = &pullError{err: pullErr}
		}
	}
	if err == nil && sb != nil {
		out := *sb
		out.SourceDeliveries = deliveries
		sb = &out
	}
	return sb, err
}
