package reconcile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/discobox-ai/x/gormdb"
)

// databases runs fn against SQLite, and against PostgreSQL when
// DISCOBOX_TEST_POSTGRES_DSN names one: servers that share a database share a
// PostgreSQL one, and the claim and renewal SQL must hold there too.
func databases(t *testing.T, fn func(t *testing.T, db *gorm.DB)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, testDB(t)) })
	t.Run("postgres", func(t *testing.T) { fn(t, testPostgres(t)) })
}

// testPostgres is a schema of its own in the PostgreSQL
// DISCOBOX_TEST_POSTGRES_DSN names, dropped when the test ends.
func testPostgres(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DISCOBOX_TEST_POSTGRES_DSN to run against PostgreSQL")
	}
	open := func(dsn string) *gorm.DB {
		pools, err := gormdb.Open(gormdb.Config{Driver: gormdb.DriverPostgres, DSN: dsn, Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			t.Fatalf("open postgres: %v", err)
		}
		t.Cleanup(func() { _ = pools.Close() })
		return pools.Write
	}
	admin := open(dsn)
	schema := fmt.Sprintf("reconcile_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return open(dsn + sep + "search_path=" + schema)
}

// The renewal and the claim's notInFlight clause, built across several
// resource types, renew this worker's rows, find the one another worker took,
// and skip the rows in flight here, on each database the server runs on.
func TestRenewalAndClaimAcrossTypes(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		e, err := New(db, Options{WorkerID: "me", Lease: 2 * time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		e.ctx = context.Background()
		me, other := "me", "other"
		lease := time.Now().Add(time.Second)
		past := time.Now().Add(-time.Minute)
		rows := []struct {
			resourceType, id string
			by               *string
		}{
			{"sandbox", "sbx_1", &me}, {"sandbox", "sbx_2", &me}, {"pool", "pool_1", &me},
			{"pool", "pool_2", &other},
		}
		for _, r := range rows {
			if err := db.Create(&dirtyRow{ResourceType: r.resourceType, ResourceID: r.id, NotBefore: past, ClaimedBy: r.by, LeaseExpires: &lease}).Error; err != nil {
				t.Fatalf("insert %s: %v", r.id, err)
			}
		}
		canceled := map[string]*atomic.Bool{}
		for _, r := range rows {
			canceled[r.id] = &atomic.Bool{}
			c := heldClaim(t, func(error) { canceled[r.id].Store(true) })
			if e.running[r.resourceType] == nil {
				e.running[r.resourceType] = map[string]*claim{}
			}
			e.running[r.resourceType][r.id] = c
		}

		if !e.renewLeases(time.Second) {
			t.Fatal("renewal failed")
		}
		for _, r := range rows {
			if got, want := canceled[r.id].Load(), *r.by == other; got != want {
				t.Fatalf("%s canceled = %v, want %v", r.id, got, want)
			}
		}
		var renewed int64
		if err := db.Model(&dirtyRow{}).Where("claimed_by = ? AND lease_expires > ?", me, lease).Count(&renewed).Error; err != nil {
			t.Fatalf("count renewed: %v", err)
		}
		if renewed != 3 {
			t.Fatalf("%d of this worker's 3 rows renewed", renewed)
		}

		// Every row is in flight here, the expired ones included: none is
		// claimed. Out of flight, an expired one is.
		expired := time.Now().Add(-time.Second)
		if err := db.Model(&dirtyRow{}).Where("1 = 1").Update("lease_expires", expired).Error; err != nil {
			t.Fatalf("expire: %v", err)
		}
		if row, ok := e.claimOne([]string{"sandbox", "pool"}); ok {
			t.Fatalf("claimed %s/%s, which is in flight here", row.ResourceType, row.ResourceID)
		}
		delete(e.running["pool"], "pool_2")
		row, ok := e.claimOne([]string{"sandbox", "pool"})
		if !ok || row.ResourceID != "pool_2" {
			t.Fatalf("claimed %q (%v), want pool_2, the one row out of flight", row.ResourceID, ok)
		}
	})
}

// The same rows make the same statement, text and arguments alike, whatever
// order the maps holding them iterate in: the claim query's notInFlight
// clause is built from a map of the rows in flight.
func TestRowsOfIsStable(t *testing.T) {
	ids := map[string][]string{"sandbox": {"b", "a", "c"}, "pool": {"y", "x"}, "provider": {"p"}}
	want := rowsOf(ids)
	for range 20 {
		got := rowsOf(ids)
		if got.SQL != want.SQL || fmt.Sprint(got.Vars) != fmt.Sprint(want.Vars) {
			t.Fatalf("rowsOf changed: %s %v, then %s %v", want.SQL, want.Vars, got.SQL, got.Vars)
		}
	}
	if fmt.Sprint(want.Vars) != "[pool [x y] provider [p] sandbox [a b c]]" {
		t.Fatalf("vars %v, want types and ids sorted", want.Vars)
	}
}

// A run whose lapse fired is canceled once: a renewal that succeeds after it
// does not arm the lapse again, which would cancel and warn a second time,
// and it still renews the claim, so no other worker takes the row while the
// run winds down.
func TestALapsedRunIsCanceledOnceAndStillRenewed(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	if err := e.MarkDirty(e.ctx, "sandbox", "sbx_1"); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if _, ok := e.claimOne([]string{"sandbox"}); !ok {
		t.Fatal("claim failed")
	}
	var cancels atomic.Int32
	c := heldClaim(t, func(error) { cancels.Add(1) })
	e.running["sandbox"] = map[string]*claim{"sbx_1": c}

	c.lapse.Stop() // stands in for the timer having fired
	e.lapsed("sandbox", "sbx_1", c)
	e.lapsed("sandbox", "sbx_1", c)
	if cancels.Load() != 1 {
		t.Fatalf("lapse canceled the run %d times, want once", cancels.Load())
	}
	before := time.Now()
	if !e.renewLeases(time.Second) {
		t.Fatal("renewal failed")
	}
	var row dirtyRow
	if err := db.Where("resource_id = ?", "sbx_1").First(&row).Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	if !row.LeaseExpires.After(before.Add(e.opt.Lease / 2)) {
		t.Fatalf("the lapsed claim was not renewed: lease to %v", row.LeaseExpires)
	}
	if c.lapse.Stop() {
		t.Fatal("the renewal re-armed the fired lapse, which would cancel the run and warn again")
	}
}

// A claim found taken by another worker is canceled once, and not renewed
// again: it is not this node's, and every renewal would otherwise miss it.
func TestALostClaimIsNotRenewedAgain(t *testing.T) {
	e, db := testEngine(t)
	e.ctx = context.Background()
	other := "other"
	lease := time.Now().Add(time.Second)
	if err := db.Create(&dirtyRow{ResourceType: "sandbox", ResourceID: "sbx_1", NotBefore: time.Now(), ClaimedBy: &other, LeaseExpires: &lease}).Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	var cancels atomic.Int32
	e.running["sandbox"] = map[string]*claim{"sbx_1": heldClaim(t, func(error) { cancels.Add(1) })}

	var statements atomic.Int32
	count := func(*gorm.DB) { statements.Add(1) }
	if err := db.Callback().Update().Before("gorm:update").Register("test:count", count); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := db.Callback().Query().Before("gorm:query").Register("test:count", count); err != nil {
		t.Fatalf("register: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Update().Remove("test:count")
		_ = db.Callback().Query().Remove("test:count")
	})

	for range 3 {
		if !e.renewLeases(time.Second) {
			t.Fatal("renewal failed")
		}
	}
	if cancels.Load() != 1 {
		t.Fatalf("the lost claim's run was canceled %d times, want once", cancels.Load())
	}
	if statements.Load() != 1 {
		t.Fatalf("%d statements over three renewals, want the first's renewal of the row only", statements.Load())
	}
}

// reconcileFunc is a Reconciler whose run is fn.
type reconcileFunc func(ctx context.Context, id string) (Result, error)

func (f reconcileFunc) Reconcile(ctx context.Context, id string) (Result, error) { return f(ctx, id) }

// A fenced run is released as a failure whatever it returns: attempts counts
// it, last_error names the fence, followed by the run's own error when it
// failed too, and the row backs off rather than running again at once.
func TestAFencedRunIsReleasedAsAFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error // what the cut-short run returns
		want []string
	}{
		"success": {nil, []string{errFenced.Error()}},
		"its own failure": {errors.New("provider refused the create"),
			[]string{errFenced.Error(), "provider refused the create"}},
	} {
		t.Run(name, func(t *testing.T) {
			db := testDB(t)
			e, err := New(db, Options{PollInterval: 20 * time.Millisecond, Lease: 1500 * time.Millisecond, BackoffBase: time.Hour, BackoffMax: time.Hour})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := e.Register("sandbox", reconcileFunc(func(ctx context.Context, _ string) (Result, error) {
				<-ctx.Done()
				return Result{}, tc.err
			})); err != nil {
				t.Fatalf("register: %v", err)
			}
			if err := db.Callback().Update().Before("gorm:update").Register("test:fail-renewals", func(tx *gorm.DB) {
				if m, ok := tx.Statement.Dest.(map[string]any); ok && len(m) == 1 {
					if _, renewal := m["lease_expires"]; renewal {
						_ = tx.AddError(errors.New("renewal refused"))
					}
				}
			}); err != nil {
				t.Fatalf("register callback: %v", err)
			}
			t.Cleanup(func() { _ = db.Callback().Update().Remove("test:fail-renewals") })

			start(t, e)
			if err := e.MarkDirty(context.Background(), "sandbox", "sbx_1"); err != nil {
				t.Fatalf("mark: %v", err)
			}
			var row dirtyRow
			waitFor(t, "the fenced run to be released", func() bool {
				return db.Where("resource_id = ?", "sbx_1").First(&row).Error == nil && row.Attempts > 0
			})
			if row.Attempts != 1 || row.LastError == nil || !strings.HasPrefix(*row.LastError, errFenced.Error()) {
				t.Fatalf("released with attempts %d and last_error %v, want 1 and the fence first", row.Attempts, row.LastError)
			}
			for _, part := range tc.want {
				if !strings.Contains(*row.LastError, part) {
					t.Fatalf("last_error %q does not say %q", *row.LastError, part)
				}
			}
			if row.ClaimedBy != nil {
				t.Fatalf("still claimed by %s", *row.ClaimedBy)
			}
			if !row.NotBefore.After(time.Now().Add(time.Minute)) {
				t.Fatalf("not_before %v: the row did not back off", row.NotBefore)
			}
		})
	}
}

// A renewal does not deadlock with a transaction that marks two rows this
// node is running in the reverse of the order a scan meets them, across types
// or within one (a secret change marks many sandboxSentinels rows, in no
// sorted order). A renewal that updated several rows in one statement locked
// them in scan order, took the first, waited on the second the transaction
// held, and PostgreSQL aborted one side (40P01) when the transaction went on
// to the first, failing the user's request. The rows are inserted in sorted
// order, so the heap and the primary key index agree on that order. Only
// PostgreSQL: SQLite has one writer and no row locks.
func TestRenewalDoesNotDeadlockWithAMarkOfTwoRows(t *testing.T) {
	type row struct{ resourceType, id string }
	for name, tc := range map[string]struct {
		// sorted, and inserted in this order; the transaction marks them in
		// the reverse order.
		rows []row
	}{
		"two types": {[]row{{"sandbox", "X"}, {"sandboxPower", "X"}}},
		"one type":  {[]row{{"sandboxSentinels", "S1"}, {"sandboxSentinels", "S2"}}},
	} {
		t.Run(name, func(t *testing.T) {
			db := testPostgres(t)
			e, err := New(db, Options{WorkerID: "me", Lease: 30 * time.Second})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			e.ctx = context.Background()
			me := "me"
			lease := time.Now().Add(time.Minute)
			for _, r := range tc.rows {
				if err := db.Create(&dirtyRow{ResourceType: r.resourceType, ResourceID: r.id, NotBefore: time.Now(), ClaimedBy: &me, LeaseExpires: &lease}).Error; err != nil {
					t.Fatalf("insert %s/%s: %v", r.resourceType, r.id, err)
				}
				if e.running[r.resourceType] == nil {
					e.running[r.resourceType] = map[string]*claim{}
				}
				e.running[r.resourceType][r.id] = heldClaim(t, func(error) {
					t.Errorf("the run of %s/%s was canceled", r.resourceType, r.id)
				})
			}

			mark := func(tx *gorm.DB, r row) error {
				return tx.Model(&dirtyRow{}).Where("resource_type = ? AND resource_id = ?", r.resourceType, r.id).
					Update("seq", gorm.Expr("seq + 1")).Error
			}
			first, second := tc.rows[1], tc.rows[0]
			tx := db.Begin()
			// Released whatever happens, or a failure below would leave the row
			// locked and the schema's drop waiting on it until the package
			// times out.
			t.Cleanup(func() { tx.Rollback() })
			if err := mark(tx, first); err != nil {
				t.Fatalf("mark %s/%s: %v", first.resourceType, first.id, err)
			}
			renewed := make(chan bool, 1)
			go func() { renewed <- e.renewLeases(10 * time.Second) }()
			// Let the renewal reach the lock the transaction holds and wait on it.
			waitFor(t, "the renewal to wait on the transaction's lock", func() bool {
				var waiting int64
				db.Raw("SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'UPDATE%reconcile_dirty%lease_expires%'").Scan(&waiting)
				return waiting > 0
			})
			if err := mark(tx, second); err != nil {
				_ = tx.Rollback()
				t.Fatalf("the transaction's second mark failed against the renewal: %v", err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatalf("commit: %v", err)
			}
			select {
			case ok := <-renewed:
				if !ok {
					t.Fatal("the renewal failed")
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the renewal did not finish")
			}
		})
	}
}

// A renewal that fails for some rows still applies what the others answered:
// a row whose statement hangs is bounded on its own and costs the rest
// nothing, the claims renewed have their lapses pushed back, and a claim found
// lost is canceled. The rows that failed keep their lapses, and the renewal
// reports failure so it is tried again soon.
func TestARenewalPastAFailingRowRenewsTheRest(t *testing.T) {
	e, db := testEngine(t)
	e.opt.Lease = 3 * time.Second
	e.ctx = context.Background()
	me, other := e.WorkerID(), "other"
	lease := time.Now().Add(time.Second)
	owners := map[string]*string{"a_hangs": &me, "b_fails": &me, "c_renewed": &me, "d_lost": &other}
	for id, by := range owners {
		if err := db.Create(&dirtyRow{ResourceType: "sandbox", ResourceID: id, NotBefore: time.Now(), ClaimedBy: by, LeaseExpires: &lease}).Error; err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	// Filled before any lapse is armed: a timer reads them.
	fired, canceled := map[string]*atomic.Bool{}, map[string]*atomic.Bool{}
	for id := range owners {
		fired[id], canceled[id] = &atomic.Bool{}, &atomic.Bool{}
	}
	e.running["sandbox"] = map[string]*claim{}
	for id := range owners {
		c := &claim{
			cancel: func(error) { canceled[id].Store(true) },
			// Due before the renewal could be retried: only a renewal that
			// answered for the row pushes it back.
			lapse: time.AfterFunc(700*time.Millisecond, func() { fired[id].Store(true) }),
		}
		t.Cleanup(func() { c.lapse.Stop() })
		e.running["sandbox"][id] = c
	}
	if err := db.Callback().Update().Before("gorm:update").Register("test:rows", func(tx *gorm.DB) {
		where := fmt.Sprint(tx.Statement.Clauses["WHERE"].Expression)
		switch {
		case strings.Contains(where, "a_hangs"):
			<-tx.Statement.Context.Done()
			_ = tx.AddError(tx.Statement.Context.Err())
		case strings.Contains(where, "b_fails"):
			_ = tx.AddError(errors.New("refused"))
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:rows") })

	if e.renewLeases(300 * time.Millisecond) {
		t.Fatal("a renewal with rows that failed reported success")
	}
	var renewed dirtyRow
	if err := db.Where("resource_id = ?", "c_renewed").First(&renewed).Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	if !renewed.LeaseExpires.After(lease) {
		t.Fatal("the row after the hung one was not renewed")
	}
	if !canceled["d_lost"].Load() {
		t.Fatal("the claim found lost was not canceled")
	}
	time.Sleep(time.Second)
	for id, want := range map[string]bool{"a_hangs": true, "b_fails": true, "c_renewed": false} {
		if fired[id].Load() != want {
			t.Fatalf("%s's lapse fired = %v, want %v", id, fired[id].Load(), want)
		}
	}
	for _, id := range []string{"a_hangs", "b_fails", "c_renewed"} {
		if canceled[id].Load() {
			t.Fatalf("%s's run was canceled by the renewal", id)
		}
	}
}

// Renewals that are slow but succeed keep every claim held: the next renewal
// is due an interval after the last one began, not after it ended. Each lease
// is measured from the start of the renewal that wrote it, so with renewals
// an interval plus a pass apart, the later rows of a pass were renewed past
// the hold the previous pass gave them, and their runs were fenced.
func TestSlowRenewalsKeepEveryClaimHeld(t *testing.T) {
	db := testDB(t)
	e, err := New(db, Options{WorkerID: "me", Lease: 6 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.ctx = ctx
	me := "me"
	lease := time.Now().Add(e.opt.Lease)
	ids := []string{"sbx_1", "sbx_2", "sbx_3"}
	var canceled atomic.Int32
	e.running["sandbox"] = map[string]*claim{}
	e.mu.Lock()
	for _, id := range ids {
		if err := db.Create(&dirtyRow{ResourceType: "sandbox", ResourceID: id, NotBefore: time.Now(), ClaimedBy: &me, LeaseExpires: &lease}).Error; err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		c := &claim{cancel: func(error) { canceled.Add(1) }}
		c.lapse = time.AfterFunc(e.holdLeft(lease), func() { e.lapsed("sandbox", id, c) })
		t.Cleanup(func() { c.lapse.Stop() })
		e.running["sandbox"][id] = c
	}
	e.mu.Unlock()
	// Each row's renewal takes 360ms: a pass of three is 1.08s, with about
	// 250ms to spare inside its bound (two ninths of the lease, 1.33s).
	// Passes 2s apart renew the last row 3.08s after the previous pass
	// began, inside its 4s hold; 2s after the previous pass ended, it would
	// be 4.16s, past it. A pass has to fall between a sixth and two ninths
	// of the lease for the test to tell the two apart.
	if err := db.Callback().Update().Before("gorm:update").Register("test:slow", func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(map[string]any); ok && len(m) == 1 {
			if _, renewal := m["lease_expires"]; renewal {
				time.Sleep(360 * time.Millisecond)
			}
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:slow") })

	e.wg.Add(1)
	go e.leaseLoop()
	time.Sleep(6500 * time.Millisecond)
	cancel()
	e.wg.Wait()
	if n := canceled.Load(); n != 0 {
		t.Fatalf("%d runs fenced while every renewal succeeded", n)
	}
}
