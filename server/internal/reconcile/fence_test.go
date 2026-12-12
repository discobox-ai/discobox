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

// The same rows make the same SQL text, whatever order the maps holding them
// iterate in, so the driver's statement cache prepares a renewal once.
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
// again: it is not this node's, and every renewal would otherwise miss it and
// read the rows back to find out why.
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
	if statements.Load() != 2 {
		t.Fatalf("%d statements over three renewals, want the first's renewal and read only", statements.Load())
	}
}

// A fenced run is released as a failure whatever it returns: attempts counts
// it, last_error names the fence, and the row backs off rather than running
// again at once.
func TestAFencedRunIsReleasedAsAFailure(t *testing.T) {
	db := testDB(t)
	e, err := New(db, Options{PollInterval: 20 * time.Millisecond, Lease: 1500 * time.Millisecond, BackoffBase: time.Hour, BackoffMax: time.Hour})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Register("sandbox", &fakeReconciler{onRun: func(ctx context.Context, _ string) Result {
		<-ctx.Done()
		return Result{} // success, cut short: says nothing about the resource
	}}); err != nil {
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
	if row.Attempts != 1 || row.LastError == nil || !strings.Contains(*row.LastError, errFenced.Error()) {
		t.Fatalf("released with attempts %d and last_error %v, want 1 and the fence", row.Attempts, row.LastError)
	}
	if row.ClaimedBy != nil {
		t.Fatalf("still claimed by %s", *row.ClaimedBy)
	}
	if !row.NotBefore.After(time.Now().Add(time.Minute)) {
		t.Fatalf("not_before %v: the row did not back off", row.NotBefore)
	}
}
