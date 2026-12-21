package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// claim is one row this node is executing: the partition its admission
// counted against, and how its run is stopped once the claim is no longer
// this node's to act on.
type claim struct {
	partitionKey string
	// cancel ends the run's context. Fenced off (the cause wraps errFenced):
	// the claim passed to another worker, or was not renewed in time to be
	// sure it had not.
	cancel context.CancelCauseFunc
	// lapse fires a third of the lease before the lease last written for this
	// claim expires. Each successful renewal pushes it back; if it fires, the
	// run is canceled before any other worker can claim the row, with the
	// third left over for the servers' clocks to disagree by. Nil under
	// SingleNode: no other process can claim the row, so a stalled renewal
	// (a long write holding SQLite's one write connection) must not cancel
	// anything.
	lapse *time.Timer
	// settling is set, under Engine.mu, once the run has returned and its
	// settle is being written: the claim is neither renewed nor fenced any
	// more, but stays in running, so this node cannot claim the row again
	// before the settle lands.
	settling bool
	// fenced is set, under Engine.mu, once the run has been canceled for its
	// claim: it is canceled, and warned about, once. Its lapse is not pushed
	// back again, and a lapsed claim is still renewed while the run winds
	// down, so no other worker takes the row before it has stopped.
	fenced bool
	// lost is set, under Engine.mu, once a renewal found the row held by
	// another worker: the claim is not this node's, so it is not renewed.
	lost bool
}

// errFenced is the cause of a run's cancellation when its claim is no longer
// this node's to act on. A fenced run is released as a failure (see execute).
var errFenced = errors.New("reconcile claim no longer held")

type registration struct {
	reconciler   Reconciler
	concurrency  int
	partitionKey func(*gorm.DB) clause.Expression
	errorType    func(error) string
}

// Engine owns the dirty set and runs registered reconcilers. Every node runs
// one Engine over the shared database; nodes are competing consumers (no
// leader election), so adding nodes scales reconcile throughput.
type Engine struct {
	db  *gorm.DB
	opt Options
	log *slog.Logger
	// failures counts failed runs (CountFailure).
	failures metric.Int64Counter

	mu   sync.Mutex
	regs map[string]*registration
	// running holds the rows this node is executing, by type then id: its
	// size per type is that type's concurrency in use, its rows are the only
	// claims leaseLoop renews, and claimOne never claims one of them again.
	running map[string]map[string]*claim
	started bool

	notify chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Migrate creates the dirty set's table. The database upgrade runs it too, so
// a writer marking in its transaction (MarkAtTx) finds the table whether or
// not an engine has started yet.
func Migrate(db *gorm.DB) error {
	if err := db.AutoMigrate(&dirtyRow{}); err != nil {
		return fmt.Errorf("reconcile: migrate dirty table: %w", err)
	}
	return nil
}

// New creates an Engine. Call Register for each resource type, then Start.
func New(db *gorm.DB, opt Options) (*Engine, error) {
	if db == nil {
		return nil, errors.New("reconcile: db is required")
	}
	if err := Migrate(db); err != nil {
		return nil, err
	}
	failures, err := newFailureCounter()
	if err != nil {
		return nil, err
	}
	return &Engine{
		db:       db,
		opt:      opt.withDefaults(),
		log:      slog.Default().With("component", "reconcile"),
		failures: failures,
		regs:     map[string]*registration{},
		running:  map[string]map[string]*claim{},
		notify:   make(chan struct{}, 1),
	}, nil
}

// WorkerID returns this engine's claim identity.
func (e *Engine) WorkerID() string { return e.opt.WorkerID }

// Register installs the reconciler for a resource type. Must be called before
// Start.
func (e *Engine) Register(resourceType string, r Reconciler, opts ...RegisterOption) error {
	if resourceType == "" || r == nil {
		return errors.New("reconcile: resource type and reconciler are required")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return errors.New("reconcile: register before Start")
	}
	if _, ok := e.regs[resourceType]; ok {
		return fmt.Errorf("reconcile: %q already registered", resourceType)
	}
	// A reconciler becomes a Scanner by type assertion, so a ScanDirty whose
	// signature has drifted registers happily and is never called: the
	// level-triggered backstop silently stops existing, and nothing says so
	// until something that relied on it does not happen. Caught here instead,
	// at boot, where it is one error rather than an investigation.
	if _, ok := r.(Scanner); !ok {
		// Both method sets: a ScanDirty declared on the pointer and registered
		// by value is not in the value's method set at all, which is the same
		// silent non-scanning by a different route — and the likelier of the
		// two to be written by accident.
		declared := reflect.TypeOf(r)
		method, found := declared.MethodByName(scanDirtyMethod)
		if !found {
			method, found = reflect.PointerTo(declared).MethodByName(scanDirtyMethod)
		}
		if found {
			return fmt.Errorf("reconcile: %s has %s%s, which does not satisfy Scanner (ScanDirty(context.Context) ([]string, error)), so it would register and never scan",
				resourceType, scanDirtyMethod, signatureWithoutReceiver(method))
		}
	}
	reg := &registration{reconciler: r, concurrency: e.opt.DefaultConcurrency}
	for _, opt := range opts {
		opt(reg)
	}
	if reg.partitionKey != nil && reg.concurrency < 2 {
		return fmt.Errorf("reconcile: %q requires at least two slots for partitioned concurrency", resourceType)
	}
	e.regs[resourceType] = reg
	return nil
}

// Start launches the claim loop, lease renewal, and scanners. It returns
// immediately; Stop shuts down gracefully.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return nil
	}
	e.started = true
	e.mu.Unlock()
	e.ctx, e.cancel = context.WithCancel(ctx)

	if e.opt.SingleNode {
		// No other process can hold a valid lease: recover instantly instead of
		// waiting out leases from a previous crashed run.
		if err := e.db.WithContext(e.ctx).Model(&dirtyRow{}).
			Where("claimed_by IS NOT NULL").
			Updates(map[string]any{"claimed_by": nil, "lease_expires": nil}).Error; err != nil {
			return fmt.Errorf("reconcile: reset claims: %w", err)
		}
	}

	e.wg.Add(2)
	go e.claimLoop()
	go e.leaseLoop()

	e.mu.Lock()
	for resourceType, reg := range e.regs {
		if scanner, ok := reg.reconciler.(Scanner); ok {
			e.wg.Add(1)
			go e.scanLoop(resourceType, scanner)
		}
	}
	e.mu.Unlock()
	return nil
}

// scanDirtyMethod is the name Scanner is recognized by, which is what makes a
// drifted signature findable at all.
const scanDirtyMethod = "ScanDirty"

// signatureWithoutReceiver prints a method as it was written. reflect puts the
// receiver first, which would read as a parameter nobody declared, so the
// parameters are walked rather than cut out of the printed type — the drift
// most worth naming is a missing one, and a string cut on the first comma
// finds that comma inside the results and invents a parameter instead.
func signatureWithoutReceiver(method reflect.Method) string {
	signature := method.Type
	var out strings.Builder
	out.WriteByte('(')
	for i := 1; i < signature.NumIn(); i++ {
		if i > 1 {
			out.WriteString(", ")
		}
		if signature.IsVariadic() && i == signature.NumIn()-1 {
			out.WriteString("...")
			out.WriteString(signature.In(i).Elem().String())
			continue
		}
		out.WriteString(signature.In(i).String())
	}
	out.WriteByte(')')
	switch signature.NumOut() {
	case 0:
	case 1:
		out.WriteString(" ")
		out.WriteString(signature.Out(0).String())
	default:
		out.WriteString(" (")
		for i := range signature.NumOut() {
			if i > 0 {
				out.WriteString(", ")
			}
			out.WriteString(signature.Out(i).String())
		}
		out.WriteByte(')')
	}
	return out.String()
}

// Stop cancels background loops and waits for in-flight reconciles.
func (e *Engine) Stop(ctx context.Context) error {
	if e.cancel != nil {
		e.cancel()
	}
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// wake nudges the claim loop without waiting for the next poll tick.
func (e *Engine) wake() {
	select {
	case e.notify <- struct{}{}:
	default:
	}
}

func (e *Engine) claimLoop() {
	defer e.wg.Done()
	ticker := time.NewTicker(e.opt.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
		case <-e.notify:
		}
		e.claimAvailable()
	}
}

// claimAvailable claims and launches every currently runnable row, respecting
// per-type concurrency, until nothing more is claimable.
func (e *Engine) claimAvailable() {
	for {
		types := e.typesWithCapacity()
		if len(types) == 0 {
			return
		}
		row, ok := e.claimOne(types)
		if !ok {
			return
		}
		ctx, cancel := context.WithCancelCause(e.ctx)
		c := &claim{partitionKey: row.PartitionKey, cancel: cancel}
		e.mu.Lock()
		if e.running[row.ResourceType] == nil {
			e.running[row.ResourceType] = map[string]*claim{}
		}
		e.running[row.ResourceType][row.ResourceID] = c
		if !e.opt.SingleNode {
			c.lapse = time.AfterFunc(e.holdLeft(*row.LeaseExpires), func() { e.lapsed(row.ResourceType, row.ResourceID, c) })
		}
		e.mu.Unlock()
		e.wg.Add(1)
		go e.execute(ctx, row, c)
	}
}

// holdLeft is how long a claim whose lease runs to expires still counts as
// this node's: until a third of the lease before it expires.
func (e *Engine) holdLeft(expires time.Time) time.Duration {
	return time.Until(expires.Add(-e.opt.Lease / 3))
}

// lapsed cancels a run whose claim was not renewed in time: another worker can
// claim the row a third of the lease from now, and the run must have stopped
// by then.
func (e *Engine) lapsed(resourceType, id string, c *claim) {
	// Canceled under the lock, as renewLeases cancels: a run either is
	// canceled before execute marks it settling, and settles as fenced, or has
	// returned first and is left to its settle.
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running[resourceType][id] != c || c.settling || c.fenced {
		return
	}
	c.fenced = true
	if e.ctx.Err() == nil {
		e.log.Warn("reconcile claim not renewed in time; canceling the run before the lease expires",
			"type", resourceType, "id", id)
	}
	c.cancel(fmt.Errorf("%w: not renewed in time", errFenced))
}

func (e *Engine) typesWithCapacity() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	types := make([]string, 0, len(e.regs))
	for t, reg := range e.regs {
		if len(e.running[t]) < reg.concurrency {
			types = append(types, t)
		}
	}
	return types
}

// claimCandidates excludes saturated partitions before claimOne limits its
// candidate window. Only the claim loop adds running entries, so concurrent
// completions can only free capacity between this snapshot and a claim.
func (e *Engine) claimCandidates(query *gorm.DB, types []string) *gorm.DB {
	var expressions []string
	var args []any
	var exclusions []clause.Expression
	e.mu.Lock()
	for _, resourceType := range types {
		reg := e.regs[resourceType]
		if reg == nil || reg.partitionKey == nil {
			continue
		}
		expressions = append(expressions, "WHEN ? THEN (?)")
		args = append(args, resourceType, reg.partitionKey(e.db))
		counts := make(map[string]int)
		for _, c := range e.running[resourceType] {
			counts[c.partitionKey]++
		}
		for key, count := range counts {
			if key != "" && count >= reg.concurrency/2 {
				exclusions = append(exclusions, clause.Expr{
					SQL:  "NOT (resource_type = ? AND partition_key = ?)",
					Vars: []any{resourceType, key},
				})
			}
		}
	}
	e.mu.Unlock()
	if len(expressions) == 0 {
		return query
	}
	partitions := query.Select("reconcile_dirty.*, COALESCE(CASE resource_type "+
		strings.Join(expressions, " ")+" END, '') AS partition_key", args...)
	return e.db.WithContext(e.ctx).Table("(?) AS eligible", partitions).Where(clause.And(exclusions...))
}

// claimOne atomically claims a runnable row for this worker. The two-step
// select-then-guarded-update is portable across SQLite and Postgres; losing a
// race costs one retry, not correctness. The returned row carries the claim
// and lease it wrote.
func (e *Engine) claimOne(types []string) (dirtyRow, bool) {
	now := time.Now()
	var candidates []dirtyRow
	query := e.db.WithContext(e.ctx).Model(&dirtyRow{}).
		Where("resource_type IN ?", types).
		Where("not_before <= ?", now).
		Where("claimed_by IS NULL OR lease_expires < ?", now).
		Where(e.notInFlight(types))
	err := e.claimCandidates(query, types).
		Order("not_before ASC").
		Limit(8).
		Find(&candidates).Error
	if err != nil {
		if e.ctx.Err() == nil {
			e.log.Warn("read reconcile candidates", "err", err)
		}
		return dirtyRow{}, false
	}
	for _, c := range candidates {
		lease := now.Add(e.opt.Lease)
		res := e.db.WithContext(e.ctx).Model(&dirtyRow{}).
			Where("resource_type = ? AND resource_id = ? AND seq = ?", c.ResourceType, c.ResourceID, c.Seq).
			// Re-checked, not only selected on: a complete that armed the row
			// for the future between the read and this write moved it out of
			// reach, and claiming it now would run it ahead of its timer.
			Where("not_before <= ?", now).
			Where("claimed_by IS NULL OR lease_expires < ?", now).
			Updates(map[string]any{"claimed_by": e.opt.WorkerID, "lease_expires": lease})
		if res.Error == nil && res.RowsAffected == 1 {
			c.ClaimedBy, c.LeaseExpires = &e.opt.WorkerID, &lease
			return c, true
		}
	}
	return dirtyRow{}, false
}

// notInFlight excludes the rows this node is executing, settling included.
// Its own claim on one lapses when its renewals fail for longer than the
// lease, and claiming it again would run the resource twice at once here; and
// claimed_by names the node, not the claim, so the first run's settle would
// then clear or delete the second run's claim. The run is canceled when its
// hold lapses; the row is claimable again, by any worker, once it is settled.
func (e *Engine) notInFlight(types []string) clause.Expression {
	e.mu.Lock()
	ids := make(map[string][]string, len(types))
	for _, resourceType := range types {
		if len(e.running[resourceType]) > 0 {
			ids[resourceType] = slices.Collect(maps.Keys(e.running[resourceType]))
		}
	}
	e.mu.Unlock()
	if len(ids) == 0 {
		return clause.And()
	}
	rows := rowsOf(ids)
	return clause.Expr{SQL: "NOT " + rows.SQL, Vars: rows.Vars}
}

// rowsOf matches the given ids of each resource type. Types and ids are in
// sorted order, so the same rows make the same statement, text and arguments
// alike, whatever order the maps holding them iterate in.
func rowsOf(ids map[string][]string) clause.Expr {
	var conditions []string
	var vars []any
	for _, resourceType := range slices.Sorted(maps.Keys(ids)) {
		conditions = append(conditions, "(resource_type = ? AND resource_id IN ?)")
		vars = append(vars, resourceType, slices.Sorted(slices.Values(ids[resourceType])))
	}
	return clause.Expr{SQL: "(" + strings.Join(conditions, " OR ") + ")", Vars: vars}
}

// execute runs one reconcile and settles the row: delete on success (unless
// re-marked mid-run), backoff on failure. Panics are failures.
//
// ctx is the run's own: it ends when the claim is no longer this node's (see
// leaseLoop). A run fenced off that way is released as a failure, whatever it
// returns: cut short, its success says nothing about the resource, and the
// fence is recorded (last_error, attempts, backoff) so a node that keeps
// losing its hold neither hot-loops the row nor hides it from the jobs view.
// Every settle is fenced by claimed_by besides, so no run settles a row
// another worker now holds.
func (e *Engine) execute(ctx context.Context, row dirtyRow, c *claim) {
	defer e.wg.Done()
	defer e.wake() // capacity freed; look for more work

	e.mu.Lock()
	reg := e.regs[row.ResourceType]
	e.mu.Unlock()

	result, err := func() (result Result, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%w: %v", errPanic, r)
			}
		}()
		// withInFlight is what makes a self-mark detectable anywhere under this
		// call, however deep: MarkDirtyAtTx reads it off the context.
		return reg.reconciler.Reconcile(withInFlight(ctx, row.ResourceType, row.ResourceID), row.ResourceID)
	}()

	// In flight until settled, not only until the run returns: claimed_by
	// names this node, not this claim, so a claim of the row this node made
	// before the settle landed would have its claim cleared, or its row
	// deleted, by this settle. A run canceled by its lapse returns with its
	// lease nearly gone, so its own claim does not keep the row from being
	// claimed again; being in flight does (notInFlight). A wake the settle
	// makes finds the row still in flight and passes it over; the deferred
	// wake runs once it is out of flight.
	e.mu.Lock()
	c.settling = true
	e.mu.Unlock()
	if c.lapse != nil {
		c.lapse.Stop()
	}
	// The fence leads, and the run's own failure, if it had one, follows: the
	// row is released for the fence either way, and what went wrong is kept.
	if cause := context.Cause(ctx); errors.Is(cause, errFenced) {
		if err != nil {
			err = errors.Join(cause, err)
		} else {
			err = cause
		}
	}
	c.cancel(nil)

	// A run cut short by this server stopping says nothing of the resource, so
	// it is neither counted nor logged, though its row is still released.
	if e.ctx.Err() == nil {
		failure := err
		if failure == nil {
			failure = result.Failure
		}
		e.CountFailure(ctx, row.ResourceType, failure)
	}

	switch {
	case err != nil:
		if e.ctx.Err() == nil {
			e.log.Warn("reconcile failed",
				"type", row.ResourceType, "id", row.ResourceID,
				"attempts", row.Attempts+1, "err", err)
		}
		e.release(row, err)
	default:
		e.complete(row, result)
	}

	e.mu.Lock()
	delete(e.running[row.ResourceType], row.ResourceID)
	e.mu.Unlock()
}

// complete settles a row after a successful reconcile, and only a row this
// worker still holds: a run that outlived its claim leaves the row to the
// worker that claimed it since.
//
// Without a requeue the row is deleted. If it was re-marked while running the
// seq guard makes that delete miss, which means newer intent arrived mid-run:
// release the claim and leave the row dirty so the reconciler runs again
// against the newer state. That is the entire supersede story.
//
// With a requeue the row SURVIVES as the reconciler's timer, and not_before is
// assigned outright rather than pulled forward the way MarkDirtyAt does it.
// That is the point: the reconciler just read the resource, so it — not the
// stale value already on the row — is the authority on when it next needs
// attention. Doing this here, under the same seq guard, is also what keeps the
// timer honest about newer intent: a mid-run mark makes the guarded update miss
// and its own earlier not_before stands, so intent still beats the timer. The
// armed row's created_at restarts too: the run settled it, and what waits now
// is the timer.
func (e *Engine) complete(row dirtyRow, result Result) {
	ctx, cancel := e.settleContext()
	defer cancel()
	settled := map[string]any{"claimed_by": nil, "lease_expires": nil, "attempts": 0, "last_error": nil}

	var res *gorm.DB
	if result.RequeueAt.IsZero() {
		res = e.db.WithContext(ctx).Model(&dirtyRow{}).
			Where("resource_type = ? AND resource_id = ? AND seq = ? AND claimed_by = ?",
				row.ResourceType, row.ResourceID, row.Seq, e.opt.WorkerID).
			Delete(&dirtyRow{})
	} else {
		// The run settled the row, so the timer is a new wait: created_at
		// restarts with it, and a scheduled job's age is the timer's, not the
		// first mark's from before every run that re-armed it.
		armed := map[string]any{"not_before": result.RequeueAt, "created_at": time.Now()}
		for k, v := range settled {
			armed[k] = v
		}
		res = e.db.WithContext(ctx).Model(&dirtyRow{}).
			Where("resource_type = ? AND resource_id = ? AND seq = ? AND claimed_by = ?",
				row.ResourceType, row.ResourceID, row.Seq, e.opt.WorkerID).
			Updates(armed)
	}
	if res.Error == nil && res.RowsAffected == 1 {
		// Settled, or armed for the future. Either way there is nothing to run
		// now, so deliberately no wake.
		return
	}

	// Re-marked during the run, the claim lost, or a transient error: clear our
	// claim, if it is still ours, and reset
	// attempts — this run succeeded — and let the newer mark drive the re-run.
	if err := e.db.WithContext(ctx).Model(&dirtyRow{}).
		Where("resource_type = ? AND resource_id = ? AND claimed_by = ?", row.ResourceType, row.ResourceID, e.opt.WorkerID).
		Updates(settled).Error; err != nil {
		e.logSettleFailure(row, err)
	}
	e.wake()
}

// settleContext bounds one settle (complete's or release's writes) by the
// lease. A row stays in running until its settle is written, holding its
// type's concurrency and partition counts, and the fence fires when the
// database is least healthy: a settle on a connection that died without a word
// would otherwise hold them until TCP gives up. It is not e.ctx, so a run
// settled while the engine stops is still written. A settle that times out
// fails like any other (logSettleFailure).
func (e *Engine) settleContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), e.opt.Lease)
}

// logSettleFailure says why a row this node ran is left claimed: its settle
// write failed. The claim is no longer renewed (leaseLoop renews only rows in
// flight), so it lapses at its lease and the row is claimed again.
func (e *Engine) logSettleFailure(row dirtyRow, err error) {
	if e.ctx.Err() != nil {
		return
	}
	e.log.Warn("reconcile settle failed; the claim lapses at its lease",
		"type", row.ResourceType, "id", row.ResourceID, "err", err)
}

// release returns a failed row to the dirty set with exponential backoff and
// records why, so the dirty set itself says what is wrong rather than only the
// log.
func (e *Engine) release(row dirtyRow, cause error) {
	ctx, cancel := e.settleContext()
	defer cancel()
	backoff := Backoff(e.opt.BackoffBase, e.opt.BackoffMax, row.Attempts)
	if err := e.db.WithContext(ctx).Model(&dirtyRow{}).
		Where("resource_type = ? AND resource_id = ? AND claimed_by = ?", row.ResourceType, row.ResourceID, e.opt.WorkerID).
		Updates(map[string]any{
			"claimed_by":    nil,
			"lease_expires": nil,
			"attempts":      gorm.Expr("attempts + 1"),
			"last_error":    cause.Error(),
			"not_before":    time.Now().Add(backoff),
		}).Error; err != nil {
		e.logSettleFailure(row, err)
	}
}

// leaseLoop renews this worker's claims on the rows it is executing every third
// of the lease, so long-running reconciles are not stolen by other nodes. Only
// those: a claim whose settle write failed is no longer in flight, and
// renewing it would keep the row claimed, reading running, until restart.
//
// It is also what fences a run. A claim another worker now holds has its run
// canceled at once; a claim not renewed for two thirds of the lease has its
// run canceled at its lapse (claim.lapse), before the lease expires and
// another worker can claim the row. A renewal that fails, or has not answered
// within a third of the renewal interval, is tried again within a second, so
// the hold outlasts several attempts and a database blip costs no run.
//
// Under SingleNode there is no other worker to fence against, so there is no
// lapse: an attempt that times out (behind a long write on SQLite's one write
// connection) is tried again and cancels nothing. A claim found taken still
// cancels its run.
func (e *Engine) leaseLoop() {
	defer e.wg.Done()
	every := max(e.opt.Lease/3, 10*time.Millisecond)
	attempt := max(every/3, 10*time.Millisecond)
	retry := min(time.Second, max(every/5, 10*time.Millisecond))
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			// The next renewal is due an interval after this one began, not
			// after it ended: every lease it writes is measured from its
			// start, so a pass that took a while would otherwise leave the
			// next one's later rows renewed past their lapse.
			began := time.Now()
			if e.renewLeases(attempt) {
				ticker.Reset(max(every-time.Since(began), 10*time.Millisecond))
			} else {
				ticker.Reset(retry)
			}
		}
	}
}

// renewLeases extends the lease of every row this worker is running, pushes
// back each renewed claim's lapse, and cancels the run of each claim it finds
// another worker holding. A run is canceled once (claim.fenced); a claim found
// lost is not renewed again, while a lapsed one is, until its run returns, so
// the row stays this node's while the run winds down. It reports whether every
// row's renewal reached the database. One that did not is tried again soon;
// what the rest found is applied first, so one slow or failing row does not
// leave every other claim to lapse. timeout bounds each row's statement, so a
// database that hangs rather than erroring is retried too.
func (e *Engine) renewLeases(timeout time.Duration) bool {
	e.mu.Lock()
	inFlight := make(map[string]map[string]*claim, len(e.running))
	ids := make(map[string][]string, len(e.running))
	for resourceType, claims := range e.running {
		for id, c := range claims {
			if c.settling || c.lost {
				continue
			}
			if inFlight[resourceType] == nil {
				inFlight[resourceType] = map[string]*claim{}
			}
			inFlight[resourceType][id] = c
			ids[resourceType] = append(ids[resourceType], id)
		}
	}
	e.mu.Unlock()
	if len(ids) == 0 {
		return true
	}
	lease := time.Now().Add(e.opt.Lease)
	held, err := e.renew(timeout, ids, lease)
	if err != nil && e.ctx.Err() == nil {
		e.log.Warn("reconcile lease renewal failed; trying again", "err", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for resourceType, claims := range inFlight {
		for id, c := range claims {
			// A run that has returned since the snapshot is left alone: its
			// lapse is stopped and must stay so, and its settle decides the
			// row.
			if e.running[resourceType][id] != c || c.settling {
				continue
			}
			// A row whose statement failed, or was never reached, keeps its
			// lapse where it was, to be tried again.
			renewed, answered := held[resourceType][id]
			if !answered {
				continue
			}
			if renewed {
				// A fenced run's lapse has fired; pushing it back would fire
				// it, and warn, again.
				if c.lapse != nil && !c.fenced {
					c.lapse.Reset(e.holdLeft(lease))
				}
				continue
			}
			c.lost = true
			if c.fenced {
				continue
			}
			c.fenced = true
			if e.ctx.Err() == nil {
				e.log.Warn("reconcile claim taken by another worker; canceling the run",
					"type", resourceType, "id", id)
			}
			c.cancel(fmt.Errorf("%w: claimed by another worker", errFenced))
		}
	}
	return err == nil
}

// renew writes the renewal of every row in ids, one statement per row, and
// returns what each answered, by type then id: true for a claim renewed, false
// for a row the statement did not touch, which has passed to another worker.
// A row whose statement failed is left out, and so is every row a pass that
// ran out of time did not reach; the error says why. timeout bounds each
// statement, so one locked row costs only its own. The whole pass is bounded
// by the renewal interval less one statement's bound (two ninths of the
// lease): leaseLoop starts the next pass an interval after this one began,
// and a row this pass renews is held until two thirds of the lease after
// that start, so the next pass's last row lands a ninth of the lease before
// that hold ends.
//
// One row per statement, never several: on PostgreSQL an UPDATE of several
// rows locks them in scan order, holding each while it waits on the next, and
// a transaction marking two of them in another order (an intent marks
// sandbox/X then sandboxPower/X; a secret change marks many sandboxSentinels
// rows) deadlocks with it (40P01), failing the user's request. A statement of
// one row holds no lock while it waits. A renewal is as many statements as
// rows in flight, up to the sum of the registered types' concurrencies.
func (e *Engine) renew(timeout time.Duration, ids map[string][]string, lease time.Time) (map[string]map[string]bool, error) {
	pass, cancel := context.WithTimeout(e.ctx, max(e.opt.Lease/3-timeout, timeout))
	defer cancel()
	held := make(map[string]map[string]bool, len(ids))
	var errs []error
	for _, resourceType := range slices.Sorted(maps.Keys(ids)) {
		held[resourceType] = make(map[string]bool, len(ids[resourceType]))
		for _, id := range slices.Sorted(slices.Values(ids[resourceType])) {
			if pass.Err() != nil {
				return held, errors.Join(append(errs, fmt.Errorf("renewal stopped with rows left: %w", pass.Err()))...)
			}
			ctx, cancel := context.WithTimeout(pass, timeout)
			res := e.db.WithContext(ctx).Model(&dirtyRow{}).
				Where("claimed_by = ? AND resource_type = ? AND resource_id = ?", e.opt.WorkerID, resourceType, id).
				Update("lease_expires", lease)
			cancel()
			if res.Error != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", resourceType, id, res.Error))
				continue
			}
			held[resourceType][id] = res.RowsAffected == 1
		}
	}
	return held, errors.Join(errs...)
}

// scanLoop periodically asks a Scanner reconciler for unconverged ids and
// marks them dirty. This is the level-triggered backstop: lost edges heal on
// the next scan.
func (e *Engine) scanLoop(resourceType string, scanner Scanner) {
	defer e.wg.Done()
	ticker := time.NewTicker(e.opt.ScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			ids, err := scanner.ScanDirty(e.ctx)
			if err != nil {
				if e.ctx.Err() == nil {
					e.log.Warn("scan failed", "type", resourceType, "err", err)
				}
				continue
			}
			for _, id := range ids {
				if err := e.MarkDirtyDrift(e.ctx, resourceType, id); err != nil && e.ctx.Err() == nil {
					e.log.Warn("scan mark failed", "type", resourceType, "id", id, "err", err)
				}
			}
		}
	}
}
