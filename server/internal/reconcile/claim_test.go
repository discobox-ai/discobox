package reconcile

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

// A row armed for the future between the claim's candidate read and its
// guarded write is not claimed: it would run ahead of its timer, and read
// running with a next run a day out, as the reporter of #1728 saw.
func TestClaimRechecksNotBefore(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	if err := e.MarkDirty(e.ctx, "sandbox", "sbx_1"); err != nil {
		t.Fatalf("mark: %v", err)
	}

	// Arm the row for tomorrow just before the claim's write, after its read:
	// the window a complete with a RequeueAt lands in.
	armed := false
	if err := db.Callback().Update().Before("gorm:update").Register("test:arm", func(tx *gorm.DB) {
		if armed {
			return
		}
		armed = true
		if err := tx.Session(&gorm.Session{NewDB: true, SkipHooks: true}).Exec(
			"UPDATE reconcile_dirty SET not_before = ? WHERE resource_id = ?", time.Now().Add(24*time.Hour), "sbx_1").Error; err != nil {
			t.Errorf("arm: %v", err)
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:arm") })

	if row, ok := e.claimOne([]string{"sandbox"}); ok {
		t.Fatalf("claimed %s/%s after it was armed for the future", row.ResourceType, row.ResourceID)
	}
	if !armed {
		t.Fatal("the claim made no guarded write to race")
	}
	var row dirtyRow
	if err := db.Where("resource_id = ?", "sbx_1").First(&row).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.ClaimedBy != nil {
		t.Fatalf("row claimed by %q", *row.ClaimedBy)
	}
}

// Only the claims of rows in flight are renewed. A claim whose settle write
// failed is no longer running here, and renewing it kept the row claimed, and
// reading running, until restart; left alone it lapses at its lease and the row
// is claimed again.
func TestLeaseRenewalCoversOnlyRowsInFlight(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	me := e.WorkerID()
	old := time.Now().Add(time.Second).Truncate(time.Millisecond)
	for _, id := range []string{"running", "settle-failed"} {
		if err := db.Create(&dirtyRow{ResourceType: "sandbox", ResourceID: id, NotBefore: time.Now(), ClaimedBy: &me, LeaseExpires: &old}).Error; err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	e.running["sandbox"] = map[string]*claim{"running": heldClaim(t, func(error) {})}

	if !e.renewLeases(time.Second) {
		t.Fatal("renewal failed")
	}

	lease := func(id string) time.Time {
		var row dirtyRow
		if err := db.Where("resource_id = ?", id).First(&row).Error; err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return *row.LeaseExpires
	}
	if got := lease("running"); !got.After(old) {
		t.Fatalf("lease of the row in flight = %v, want renewed past %v", got, old)
	}
	if got := lease("settle-failed"); !got.Equal(old) {
		t.Fatalf("lease of a row not in flight = %v, want left at %v", got, old)
	}
}

// A worker whose lease renewals fail stops its reconcile before its lease
// lapses and the row is claimed again: two servers sharing one database, or
// one server claiming its own lapsed row, must never reconcile one resource
// twice at once.
func TestReconcileWhoseRenewalsFailIsCanceledBeforeTheRowIsClaimedAgain(t *testing.T) {
	db := testDB(t)
	var runs atomic.Int32
	firstStarted := make(chan struct{})
	var firstCanceled, secondStarted atomic.Int64
	reconciler := &fakeReconciler{onRun: func(ctx context.Context, _ string) Result {
		if runs.Add(1) > 1 {
			secondStarted.CompareAndSwap(0, time.Now().UnixNano())
			return Result{}
		}
		close(firstStarted)
		<-ctx.Done()
		firstCanceled.Store(time.Now().UnixNano())
		return Result{}
	}}
	engine := func(id string) *Engine {
		e, err := New(db, Options{WorkerID: id, PollInterval: 20 * time.Millisecond, Lease: 1500 * time.Millisecond, BackoffBase: 50 * time.Millisecond})
		if err != nil {
			t.Fatalf("New %s: %v", id, err)
		}
		if err := e.Register("sandbox", reconciler); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
		return e
	}
	a, b := engine("a"), engine("b")

	// Every lease renewal fails once armed: the database refuses them, as it
	// would a server cut off from it.
	var failRenewals atomic.Bool
	if err := db.Callback().Update().Before("gorm:update").Register("test:fail-renewals", func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(map[string]any); ok && len(m) == 1 && failRenewals.Load() {
			if _, renewal := m["lease_expires"]; renewal {
				_ = tx.AddError(errors.New("renewal refused"))
			}
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:fail-renewals") })

	start(t, a)
	if err := a.MarkDirty(context.Background(), "sandbox", "sbx_1"); err != nil {
		t.Fatalf("mark: %v", err)
	}
	<-firstStarted
	failRenewals.Store(true)
	start(t, b)

	waitFor(t, "the row to be claimed again once the first claim lapsed", func() bool { return secondStarted.Load() != 0 })
	if firstCanceled.Load() == 0 {
		t.Fatal("the first reconcile, whose renewals failed, was still running when the row was claimed again")
	}
	if firstCanceled.Load() > secondStarted.Load() {
		t.Fatal("the first reconcile was canceled only after the row was claimed again")
	}
}

// A reconcile that succeeds after its claim passed to another worker leaves
// the row to that worker: settling it would delete a row another worker is
// running, and a mark during that run would make a new row any worker claims.
func TestCompleteLeavesARowAnotherWorkerClaimed(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	if err := e.MarkDirty(e.ctx, "sandbox", "sbx_1"); err != nil {
		t.Fatalf("mark: %v", err)
	}
	row, ok := e.claimOne([]string{"sandbox"})
	if !ok {
		t.Fatal("claim failed")
	}
	// The lease lapsed and another worker claimed the row, its seq unchanged.
	if err := db.Model(&dirtyRow{}).Where("resource_id = ?", "sbx_1").
		Updates(map[string]any{"claimed_by": "other", "lease_expires": time.Now().Add(time.Minute)}).Error; err != nil {
		t.Fatalf("reclaim: %v", err)
	}

	e.complete(row, Result{})

	var rows []dirtyRow
	if err := db.Where("resource_id = ?", "sbx_1").Find(&rows).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if len(rows) != 1 {
		t.Fatal("the row another worker holds was deleted by the worker that lost it")
	}
	if rows[0].ClaimedBy == nil || *rows[0].ClaimedBy != "other" {
		t.Fatalf("row claimed by %v, want other", rows[0].ClaimedBy)
	}
}

// heldClaim is an in-flight entry for a test that renews by hand: its lapse
// is far off, and canceling its run calls cancel.
func heldClaim(t *testing.T, cancel context.CancelCauseFunc) *claim {
	t.Helper()
	c := &claim{cancel: cancel, lapse: time.AfterFunc(time.Hour, func() {})}
	t.Cleanup(func() { c.lapse.Stop() })
	return c
}

// A renewal that finds a row in flight here claimed by another worker cancels
// that run at once, and leaves the runs whose claims it renewed alone.
func TestRenewalCancelsARunWhoseClaimAnotherWorkerTook(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	me, other := e.WorkerID(), "other"
	lease := time.Now().Add(time.Second)
	for id, by := range map[string]*string{"kept": &me, "taken": &other} {
		if err := db.Create(&dirtyRow{ResourceType: "sandbox", ResourceID: id, NotBefore: time.Now(), ClaimedBy: by, LeaseExpires: &lease}).Error; err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	var keptCanceled, takenCanceled atomic.Bool
	e.running["sandbox"] = map[string]*claim{
		"kept":  heldClaim(t, func(error) { keptCanceled.Store(true) }),
		"taken": heldClaim(t, func(error) { takenCanceled.Store(true) }),
	}

	if !e.renewLeases(time.Second) {
		t.Fatal("renewal failed")
	}

	if !takenCanceled.Load() {
		t.Fatal("the run whose claim another worker took was not canceled")
	}
	if keptCanceled.Load() {
		t.Fatal("the run whose claim was renewed was canceled")
	}
	var taken dirtyRow
	if err := db.Where("resource_id = ?", "taken").First(&taken).Error; err != nil {
		t.Fatalf("read taken: %v", err)
	}
	if *taken.ClaimedBy != other || !taken.LeaseExpires.Equal(lease) {
		t.Fatalf("the row another worker holds was changed: claimed by %s until %v", *taken.ClaimedBy, taken.LeaseExpires)
	}
}

// A row this node is running is not claimed by it again, even once its own
// lease on it has expired: the resource would run twice at once here.
func TestClaimSkipsARowInFlightHere(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	me := e.WorkerID()
	expired := time.Now().Add(-time.Second)
	if err := db.Create(&dirtyRow{ResourceType: "sandbox", ResourceID: "sbx_1", NotBefore: time.Now().Add(-time.Minute), ClaimedBy: &me, LeaseExpires: &expired}).Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	e.running["sandbox"] = map[string]*claim{"sbx_1": heldClaim(t, func(error) {})}

	if row, ok := e.claimOne([]string{"sandbox"}); ok {
		t.Fatalf("claimed %s/%s, which is in flight here", row.ResourceType, row.ResourceID)
	}
	// A run that has returned stays in flight while its settle is written:
	// claimed_by names this node, not the claim, so that settle would clear a
	// claim made of the row meanwhile.
	e.running["sandbox"]["sbx_1"].settling = true
	if row, ok := e.claimOne([]string{"sandbox"}); ok {
		t.Fatalf("claimed %s/%s while its last run's settle was being written", row.ResourceType, row.ResourceID)
	}

	delete(e.running["sandbox"], "sbx_1")
	if _, ok := e.claimOne([]string{"sandbox"}); !ok {
		t.Fatal("the lapsed row was not claimed once it was no longer in flight")
	}
}

// A renewal that fails once is tried again well inside the hold: a database
// blip costs no run.
func TestARenewalBlipDoesNotCancelTheRun(t *testing.T) {
	db := testDB(t)
	e, err := New(db, Options{PollInterval: 20 * time.Millisecond, Lease: 1500 * time.Millisecond, BackoffBase: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	started := make(chan struct{})
	var once sync.Once
	var canceled atomic.Bool
	if err := e.Register("sandbox", &fakeReconciler{onRun: func(ctx context.Context, _ string) Result {
		once.Do(func() { close(started) })
		select {
		case <-ctx.Done():
			canceled.Store(true)
		case <-time.After(2500 * time.Millisecond):
		}
		return Result{}
	}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	var refused atomic.Int32
	var armed atomic.Bool
	if err := db.Callback().Update().Before("gorm:update").Register("test:blip", func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(map[string]any); ok && len(m) == 1 && armed.Load() {
			if _, renewal := m["lease_expires"]; renewal && refused.Add(1) == 1 {
				_ = tx.AddError(errors.New("renewal refused once"))
			}
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:blip") })

	start(t, e)
	if err := e.MarkDirty(context.Background(), "sandbox", "sbx_1"); err != nil {
		t.Fatalf("mark: %v", err)
	}
	<-started
	armed.Store(true)
	waitFor(t, "the run to finish", func() bool { return rowCount(t, db) == 0 })
	if refused.Load() < 2 {
		t.Fatalf("%d renewals tried, want the refused one and a retry", refused.Load())
	}
	if canceled.Load() {
		t.Fatal("one refused renewal canceled the run")
	}
}

// A claim whose run has returned is left to its settle: renewal neither
// renews it nor cancels it, whoever holds the row.
func TestRenewalLeavesASettlingClaimAlone(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	other := "other"
	lease := time.Now().Add(time.Second)
	if err := db.Create(&dirtyRow{ResourceType: "sandbox", ResourceID: "settling", NotBefore: time.Now(), ClaimedBy: &other, LeaseExpires: &lease}).Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	var canceled atomic.Bool
	c := heldClaim(t, func(error) { canceled.Store(true) })
	c.settling = true
	e.running["sandbox"] = map[string]*claim{"settling": c}

	if !e.renewLeases(time.Second) {
		t.Fatal("renewal failed")
	}
	if canceled.Load() {
		t.Fatal("a settling claim was fenced")
	}
}

// A single node has no other worker to fence against: a renewal stalled past
// the hold (a long write holding SQLite's one write connection) waits, and
// cancels nothing.
func TestSingleNodeRenewalStalledPastTheHoldCancelsNothing(t *testing.T) {
	db := testDB(t)
	e, err := New(db, Options{SingleNode: true, PollInterval: 20 * time.Millisecond, Lease: 600 * time.Millisecond, BackoffBase: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	started := make(chan struct{})
	var once sync.Once
	var canceled atomic.Bool
	if err := e.Register("sandbox", &fakeReconciler{onRun: func(ctx context.Context, _ string) Result {
		once.Do(func() { close(started) })
		select {
		case <-ctx.Done():
			canceled.Store(true)
		case <-time.After(1500 * time.Millisecond):
		}
		return Result{}
	}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Every renewal stalls for longer than the whole lease, as one behind a
	// long write would.
	var stalled atomic.Int32
	var armed atomic.Bool
	if err := db.Callback().Update().Before("gorm:update").Register("test:stall", func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(map[string]any); ok && len(m) == 1 && armed.Load() {
			if _, renewal := m["lease_expires"]; renewal {
				stalled.Add(1)
				time.Sleep(time.Second)
			}
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:stall") })

	start(t, e)
	if err := e.MarkDirty(context.Background(), "sandbox", "sbx_1"); err != nil {
		t.Fatalf("mark: %v", err)
	}
	<-started
	armed.Store(true)
	waitFor(t, "the run to finish", func() bool { return rowCount(t, db) == 0 })
	if stalled.Load() == 0 {
		t.Fatal("no renewal stalled")
	}
	if canceled.Load() {
		t.Fatal("a stalled renewal canceled the run on a single node")
	}
}

// A settle that hangs, as one on a connection that died without a word does,
// gives up at the lease instead of holding the row in flight until TCP gives
// up, and is bounded even when the engine is stopping (#2288 rebase review).
func TestHungSettleGivesUpAtTheLease(t *testing.T) {
	e, db := testEngine(t)
	e.opt.Lease = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	e.ctx = ctx
	if err := e.MarkDirty(ctx, "sandbox", "sbx_1"); err != nil {
		t.Fatalf("mark: %v", err)
	}
	row, ok := e.claimOne([]string{"sandbox"})
	if !ok {
		t.Fatal("claim failed")
	}
	// Every settle write hangs until its context ends.
	var hung atomic.Int32
	hang := func(tx *gorm.DB) {
		hung.Add(1)
		<-tx.Statement.Context.Done()
		_ = tx.AddError(tx.Statement.Context.Err())
	}
	if err := db.Callback().Delete().Before("gorm:delete").Register("test:hang", hang); err != nil {
		t.Fatalf("register delete callback: %v", err)
	}
	if err := db.Callback().Update().Before("gorm:update").Register("test:hang", hang); err != nil {
		t.Fatalf("register update callback: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Delete().Remove("test:hang")
		_ = db.Callback().Update().Remove("test:hang")
	})
	cancel() // the engine is stopping: the settle must not be on e.ctx

	for name, settle := range map[string]func(){
		"complete": func() { e.complete(row, Result{}) },
		"release":  func() { e.release(row, errors.New("failed")) },
	} {
		before := hung.Load()
		done := make(chan time.Duration, 1)
		began := time.Now()
		go func() { settle(); done <- time.Since(began) }()
		select {
		case took := <-done:
			if took < e.opt.Lease/2 {
				t.Fatalf("%s returned after %v: its write ended with e.ctx, not at the lease", name, took)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s hung past its lease", name)
		}
		if hung.Load() == before {
			t.Fatalf("%s made no settle write", name)
		}
	}
}
