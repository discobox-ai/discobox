package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type registration struct {
	reconciler   Reconciler
	concurrency  int
	partitionKey func(*gorm.DB) clause.Expression
}

// Engine owns the dirty set and runs registered reconcilers. Every node runs
// one Engine over the shared database; nodes are competing consumers (no
// leader election), so adding nodes scales reconcile throughput.
type Engine struct {
	db  *gorm.DB
	opt Options
	log *slog.Logger

	mu   sync.Mutex
	regs map[string]*registration
	// running holds the rows this node is executing, by type then id: its
	// size per type is that type's concurrency in use, and its rows are the
	// only claims leaseLoop renews.
	running map[string]map[string]string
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
	return &Engine{
		db:      db,
		opt:     opt.withDefaults(),
		log:     slog.Default().With("component", "reconcile"),
		regs:    map[string]*registration{},
		running: map[string]map[string]string{},
		notify:  make(chan struct{}, 1),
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
		e.mu.Lock()
		if e.running[row.ResourceType] == nil {
			e.running[row.ResourceType] = map[string]string{}
		}
		e.running[row.ResourceType][row.ResourceID] = row.PartitionKey
		e.mu.Unlock()
		e.wg.Add(1)
		go e.execute(row)
	}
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
		for _, key := range e.running[resourceType] {
			counts[key]++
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
// race costs one retry, not correctness.
func (e *Engine) claimOne(types []string) (dirtyRow, bool) {
	now := time.Now()
	var candidates []dirtyRow
	query := e.db.WithContext(e.ctx).Model(&dirtyRow{}).
		Where("resource_type IN ?", types).
		Where("not_before <= ?", now).
		Where("claimed_by IS NULL OR lease_expires < ?", now)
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
			return c, true
		}
	}
	return dirtyRow{}, false
}

// execute runs one reconcile and settles the row: delete on success (unless
// re-marked mid-run), backoff on failure. Panics are failures.
func (e *Engine) execute(row dirtyRow) {
	defer e.wg.Done()
	defer e.wake() // capacity freed; look for more work

	e.mu.Lock()
	reg := e.regs[row.ResourceType]
	e.mu.Unlock()

	result, err := func() (result Result, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("reconcile panic: %v", r)
			}
		}()
		// withInFlight is what makes a self-mark detectable anywhere under this
		// call, however deep: MarkDirtyAtTx reads it off the context.
		return reg.reconciler.Reconcile(withInFlight(e.ctx, row.ResourceType, row.ResourceID), row.ResourceID)
	}()

	// Out of flight before the settle, not after it: a settle that wakes the
	// claim loop can see this row claimed again at once, and that run's entry
	// must not be the one removed here. Until the settle clears it, this
	// worker's unexpired claim keeps the row from being claimed again.
	e.mu.Lock()
	delete(e.running[row.ResourceType], row.ResourceID)
	e.mu.Unlock()

	if err != nil {
		if e.ctx.Err() == nil {
			e.log.Warn("reconcile failed",
				"type", row.ResourceType, "id", row.ResourceID,
				"attempts", row.Attempts+1, "err", err)
		}
		e.release(row, err)
		return
	}
	e.complete(row, result)
}

// complete settles a row after a successful reconcile.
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
	settled := map[string]any{"claimed_by": nil, "lease_expires": nil, "attempts": 0, "last_error": nil}

	var res *gorm.DB
	if result.RequeueAt.IsZero() {
		res = e.db.Model(&dirtyRow{}).
			Where("resource_type = ? AND resource_id = ? AND seq = ?", row.ResourceType, row.ResourceID, row.Seq).
			Delete(&dirtyRow{})
	} else {
		// The run settled the row, so the timer is a new wait: created_at
		// restarts with it, and a scheduled job's age is the timer's, not the
		// first mark's from before every run that re-armed it.
		armed := map[string]any{"not_before": result.RequeueAt, "created_at": time.Now()}
		for k, v := range settled {
			armed[k] = v
		}
		res = e.db.Model(&dirtyRow{}).
			Where("resource_type = ? AND resource_id = ? AND seq = ? AND claimed_by = ?",
				row.ResourceType, row.ResourceID, row.Seq, e.opt.WorkerID).
			Updates(armed)
	}
	if res.Error == nil && res.RowsAffected == 1 {
		// Settled, or armed for the future. Either way there is nothing to run
		// now, so deliberately no wake.
		return
	}

	// Re-marked during the run (or a transient error): clear our claim and reset
	// attempts — this run succeeded — and let the newer mark drive the re-run.
	if err := e.db.Model(&dirtyRow{}).
		Where("resource_type = ? AND resource_id = ? AND claimed_by = ?", row.ResourceType, row.ResourceID, e.opt.WorkerID).
		Updates(settled).Error; err != nil {
		e.logSettleFailure(row, err)
	}
	e.wake()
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
	backoff := Backoff(e.opt.BackoffBase, e.opt.BackoffMax, row.Attempts)
	if err := e.db.Model(&dirtyRow{}).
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

// leaseLoop renews this worker's claims on the rows it is executing at a
// fraction of the lease, so long-running reconciles are not stolen by other
// nodes. Only those: a claim whose settle write failed is no longer in flight,
// and renewing it would keep the row claimed, reading running, until restart.
func (e *Engine) leaseLoop() {
	defer e.wg.Done()
	interval := e.opt.Lease / 3
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.renewLeases()
		}
	}
}

// renewLeases extends the lease of every row this worker has in flight.
func (e *Engine) renewLeases() {
	e.mu.Lock()
	inFlight := make(map[string][]string, len(e.running))
	for resourceType, ids := range e.running {
		for id := range ids {
			inFlight[resourceType] = append(inFlight[resourceType], id)
		}
	}
	e.mu.Unlock()
	lease := time.Now().Add(e.opt.Lease)
	for resourceType, ids := range inFlight {
		if err := e.db.Model(&dirtyRow{}).
			Where("claimed_by = ? AND resource_type = ? AND resource_id IN ?", e.opt.WorkerID, resourceType, ids).
			Update("lease_expires", lease).Error; err != nil && e.ctx.Err() == nil {
			e.log.Warn("reconcile lease renewal failed", "type", resourceType, "err", err)
		}
	}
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
