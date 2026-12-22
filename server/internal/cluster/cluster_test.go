package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
)

// testTTL is the TTL of the tests that wait for a lease to expire. It is short
// so that those tests are fast: a member renews every 400ms, and gives a lease
// up 800ms after its last renewal.
const testTTL = 1200 * time.Millisecond

// keptTTL is the TTL of every other test. Those tests expect a member to keep
// its leases, including when a database write takes 600ms, which happened on a
// CI runner. testTTL is too short for that, because it gives each renewal
// 200ms. The renewals of several leases can also wait for each other: with a
// TTL of 6s, a lease was still lost when every write took 600ms.
const keptTTL = 12 * time.Second

// databases runs fn against SQLite, and against PostgreSQL when
// DISCOBOX_TEST_POSTGRES_DSN names one: the servers that share a database
// share a PostgreSQL one, and the lease SQL is the same on both.
func databases(t *testing.T, fn func(t *testing.T, db *gorm.DB)) {
	t.Run("sqlite", func(t *testing.T) {
		fn(t, openSQLite(t))
	})
	t.Run("postgres", func(t *testing.T) {
		fn(t, openPostgres(t))
	})
}

// dsns maps each test database to its DSN, so crashed can open a second
// handle on it.
var dsns sync.Map

// crashed joins a member on a handle of its own to db, and returns it with a
// crash: closing that handle, so the member stops renewing and its rows stay,
// as a server that died leaves them.
func crashed(t *testing.T, db *gorm.DB, opts cluster.Options) (*cluster.Member, func()) {
	t.Helper()
	dsn, ok := dsns.Load(db)
	if !ok {
		t.Fatal("not a test database")
	}
	own, err := database.New(database.Config{DSN: dsn.(string)})
	if err != nil {
		t.Fatal(err)
	}
	m, err := cluster.Join(context.Background(), own.Write, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Leave)
	return m, func() { _ = own.Close() }
}

func openSQLite(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "sqlite3://" + filepath.ToSlash(filepath.Join(t.TempDir(), "discobox.db"))
	db, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := cluster.Migrate(db.Write); err != nil {
		t.Fatal(err)
	}
	dsns.Store(db.Write, dsn)
	return db.Write
}

// openPostgres is a schema of its own in the PostgreSQL
// DISCOBOX_TEST_POSTGRES_DSN names, dropped when the test ends.
func openPostgres(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DISCOBOX_TEST_POSTGRES_DSN to run against PostgreSQL")
	}
	admin, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("cluster_%d", time.Now().UnixNano())
	if err := admin.Write.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Write.Exec("DROP SCHEMA " + schema + " CASCADE") })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	schemaDSN := dsn + sep + "search_path=" + schema
	db, err := database.New(database.Config{DSN: schemaDSN})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := cluster.Migrate(db.Write); err != nil {
		t.Fatal(err)
	}
	dsns.Store(db.Write, schemaDSN)
	return db.Write
}

func join(t *testing.T, db *gorm.DB, id string) *cluster.Member {
	t.Helper()
	return joinTTL(t, db, id, keptTTL)
}

func joinTTL(t *testing.T, db *gorm.DB, id string, ttl time.Duration) *cluster.Member {
	t.Helper()
	m, err := cluster.Join(context.Background(), db, cluster.Options{ID: id, TTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Leave)
	return m
}

func TestJoinSeesTheMembersAlreadyLive(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		a := join(t, db, "a")
		if a.OthersLiveAtJoin() {
			t.Fatal("the first member saw another live")
		}
		b := join(t, db, "b")
		if !b.OthersLiveAtJoin() {
			t.Fatal("the second member did not see the first")
		}
		live, err := a.LiveMembers(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(live) != 1 || live[0] != "b" {
			t.Fatalf("a sees %v live, want [b]", live)
		}
	})
}

func TestALeftMemberIsNotLive(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		join(t, db, "a").Leave()
		if b := join(t, db, "b"); b.OthersLiveAtJoin() {
			t.Fatal("a member that left was seen live")
		}
	})
}

func TestJoinSweepsTheLeasesOfMembersThatDied(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		_, crash := crashed(t, db, cluster.Options{ID: "dead", TTL: testTTL})
		crash()
		time.Sleep(2 * testTTL)
		join(t, db, "next")
		var rows int64
		if err := db.Table("server_leases").Where("name = ?", "member/dead").Count(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Fatal("a dead member's lease outlived the next join")
		}
	})
}

func TestASingleNodeJoinClearsAnEarlierRunsLeases(t *testing.T) {
	db := openSQLite(t)
	crashed, err := cluster.Join(context.Background(), db, cluster.Options{ID: "crashed", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, held, err := crashed.TryAcquire(context.Background(), "duty"); err != nil || !held {
		t.Fatalf("acquire: held %v, %v", held, err)
	}
	// The process died: nothing releases its leases, and an hour is a long
	// time to wait for them.
	m, err := cluster.Join(context.Background(), db, cluster.Options{ID: "restarted", TTL: time.Hour, SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Leave)
	if m.OthersLiveAtJoin() {
		t.Fatal("a single-node join saw its earlier run live")
	}
	lease, held, err := m.TryAcquire(context.Background(), "duty")
	if err != nil || !held {
		t.Fatalf("the restarted server could not take its earlier run's duty: held %v, %v", held, err)
	}
	lease.Release()
}

func TestOneHolderPerLease(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		members := []*cluster.Member{join(t, db, "a"), join(t, db, "b"), join(t, db, "c")}
		var holders atomic.Int32
		var wg sync.WaitGroup
		for _, m := range members {
			wg.Go(func() {
				lease, held, err := m.TryAcquire(context.Background(), "pool-channel/p1")
				if err != nil {
					t.Error(err)
					return
				}
				if held {
					holders.Add(1)
					t.Cleanup(lease.Release)
				}
			})
		}
		wg.Wait()
		if got := holders.Load(); got != 1 {
			t.Fatalf("%d members hold one lease, want 1", got)
		}
	})
}

func TestAReleasedLeaseIsTakenAtOnce(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		a, b := join(t, db, "a"), join(t, db, "b")
		lease, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("a: held %v, %v", held, err)
		}
		if _, held, _ := b.TryAcquire(context.Background(), "duty"); held {
			t.Fatal("b took a lease a holds")
		}
		lease.Release()
		taken, held, err := b.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("b could not take a released lease: held %v, %v", held, err)
		}
		taken.Release()
	})
}

// A holder that keeps renewing its lease keeps it past the TTL, even on a slow
// disk. Every renewal here holds its connection for 600ms.
func TestARenewedLeaseOutlivesItsTTL(t *testing.T) {
	t.Parallel()
	databases(t, func(t *testing.T, db *gorm.DB) {
		// Registered before anything renews: gorm's callbacks are not
		// safe to change while statements run.
		var slow atomic.Bool
		var slowed atomic.Int32
		if err := db.Callback().Update().After("gorm:begin_transaction").Before("gorm:update").Register("test:slow-renewals", func(tx *gorm.DB) {
			if slow.Load() && tx.Statement.Table == "server_leases" {
				slowed.Add(1)
				time.Sleep(600 * time.Millisecond)
			}
		}); err != nil {
			t.Fatal(err)
		}
		a, b := join(t, db, "a"), join(t, db, "b")
		lease, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("a: held %v, %v", held, err)
		}
		defer lease.Release()
		slow.Store(true)
		time.Sleep(3 * keptTTL / 2)
		if slowed.Load() == 0 {
			t.Fatal("no renewal was slow")
		}
		if _, held, err := b.TryAcquire(context.Background(), "duty"); held || err != nil {
			t.Fatalf("b asked for a lease a kept renewed: held %v, %v", held, err)
		}
		select {
		case <-lease.Lost():
			t.Fatal("a lease kept renewed reads lost")
		default:
		}
	})
}

// A holder that stops renewing (a server that died, or one cut off from the
// database) is replaced once its lease expires, and learns it lost it.
func TestAnExpiredLeaseIsTakenAndItsHolderToldItLostIt(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		var frozen atomic.Bool
		start := time.Now()
		// a's clock stops, so its renewals keep writing an expiry already
		// past: to b it is a holder that stopped renewing.
		aNow := func() time.Time {
			if frozen.Load() {
				return start
			}
			return time.Now()
		}
		a, err := cluster.Join(context.Background(), db, cluster.Options{ID: "a", TTL: testTTL, Now: aNow})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Leave)
		b := join(t, db, "b")
		lease, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("a: held %v, %v", held, err)
		}
		frozen.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		taken, err := b.Acquire(ctx, "duty")
		if err != nil {
			t.Fatalf("b never took an expired lease: %v", err)
		}
		defer taken.Release()
		select {
		case <-lease.Lost():
		case <-time.After(5 * time.Second):
			t.Fatal("a was never told it lost its lease")
		}
	})
}

func TestAcquireWaitsForTheHolderToRelease(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		a, b := join(t, db, "a"), join(t, db, "b")
		lease, _, err := a.TryAcquire(context.Background(), "duty")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(200 * time.Millisecond)
			lease.Release()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		taken, err := b.Acquire(ctx, "duty")
		if err != nil {
			t.Fatal(err)
		}
		taken.Release()
	})
}

func TestLockStartupAdmitsOneServerAtATime(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		unlock, err := cluster.LockStartup(context.Background(), openSQLite(t))
		if err != nil {
			t.Fatal(err)
		}
		unlock()
	})
	t.Run("postgres", func(t *testing.T) {
		db := openPostgres(t)
		unlock, err := cluster.LockStartup(context.Background(), db)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		if _, err := cluster.LockStartup(ctx, db); err == nil {
			t.Fatal("a second server started while the first held the startup lock")
		}
		unlock()
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		again, err := cluster.LockStartup(ctx, db)
		if err != nil {
			t.Fatalf("the lock was not released: %v", err)
		}
		again()
	})
}

// The lease is renewed until it is released, however short the context it
// was acquired under: that bounds the wait, not the hold.
func TestALeaseOutlivesTheContextItWasAcquiredUnder(t *testing.T) {
	t.Parallel()
	databases(t, func(t *testing.T, db *gorm.DB) {
		a, b := join(t, db, "a"), join(t, db, "b")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		lease, err := a.Acquire(ctx, "duty")
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		time.Sleep(3 * keptTTL / 2)
		if _, held, _ := b.TryAcquire(context.Background(), "duty"); held {
			t.Fatal("b took a lease a holds, once the context a acquired it under ended")
		}
	})
}

// A server that crashed and starts again on the same data directory is the
// same member: it is not taken for a peer still running, and the duties its
// earlier run held are free at once.
func TestAMemberThatRejoinsIsNotItsOwnPeer(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		first, crash := crashed(t, db, cluster.Options{ID: "a", TTL: time.Hour})
		if _, held, err := first.TryAcquire(context.Background(), "duty"); err != nil || !held {
			t.Fatalf("acquire: held %v, %v", held, err)
		}
		// The process died: nothing released its leases, and they have an
		// hour to run.
		crash()
		// testTTL, because Join waits two thirds of the TTL to see whether
		// the earlier run still renews.
		again := joinTTL(t, db, "a", testTTL)
		if again.OthersLiveAtJoin() {
			t.Fatal("a restarted server took its own earlier run for a peer")
		}
		if again.RunID() == first.RunID() {
			t.Fatal("two runs of one member share a run id")
		}
		lease, held, err := again.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("the restarted server could not take its earlier run's duty: held %v, %v", held, err)
		}
		lease.Release()
	})
}

// A second server live under the same id (a copied data directory) is
// refused, not let in to clear the first's leases.
func TestJoinRefusesASecondLiveServerUnderOneID(t *testing.T) {
	t.Parallel()
	databases(t, func(t *testing.T, db *gorm.DB) {
		join(t, db, "a")
		if twin, err := cluster.Join(context.Background(), db, cluster.Options{ID: "a", TTL: keptTTL}); err == nil {
			twin.Leave()
			t.Fatal("a second live server joined under the first's id")
		}
	})
}

// A member whose own lease lapsed (the database out for longer than a hold
// lasts) takes it again, so the servers that join after see it live.
func TestAMemberTakesItsLeaseAgainAfterLosingIt(t *testing.T) {
	db := openSQLite(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	joinTTL(t, db, "a", testTTL)
	holder := func() string {
		var holders []string
		if err := db.Table("server_leases").Where("name = ? AND expires_at >= ?", "member/a", time.Now().UTC()).
			Pluck("holder", &holders).Error; err != nil {
			t.Fatal(err)
		}
		if len(holders) == 0 {
			return ""
		}
		return holders[0]
	}
	before := holder()
	// The database hangs past the hold: the lease lapses.
	tx := db.Begin()
	time.Sleep(2 * testTTL)
	tx.Rollback()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if h := holder(); h != "" && h != before {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a member never took its lapsed lease again")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Each hold is its own: the same member asking twice gets the lease once, and
// a hold released after another took the lease leaves the new hold alone.
func TestAHoldIsItsOwn(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		a, b := join(t, db, "a"), join(t, db, "b")
		first, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("a: held %v, %v", held, err)
		}
		if _, held, _ := a.TryAcquire(context.Background(), "duty"); held {
			t.Fatal("a held one lease twice")
		}
		first.Release()
		second, held, err := b.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("b: held %v, %v", held, err)
		}
		defer second.Release()
		first.Release()
		if _, held, _ := a.TryAcquire(context.Background(), "duty"); held {
			t.Fatal("releasing an old hold again let go of the new one")
		}
	})
}

// A database that hangs rather than erroring (a partition, a stalled primary)
// ends the hold before the lease expires, so the holder has stopped before
// another member can take it. Here the renewal waits on the one connection a
// transaction holds.
func TestARenewalThatHangsLosesTheLeaseBeforeItExpires(t *testing.T) {
	db := openSQLite(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	const ttl = 1500 * time.Millisecond
	a, err := cluster.Join(context.Background(), db, cluster.Options{ID: "a", TTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Leave)
	acquired := time.Now()
	lease, held, err := a.TryAcquire(context.Background(), "duty")
	if err != nil || !held {
		t.Fatalf("acquire: held %v, %v", held, err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	select {
	case <-lease.Lost():
		if took := time.Since(acquired); took >= ttl {
			t.Fatalf("a hold whose renewal hung was given up %s after it was taken, not before it expired at %s", took, ttl)
		}
	case <-time.After(3 * ttl):
		t.Fatal("a hold whose renewal hung was never told it lost the lease")
	}
}

// One renewal that fails, a database blip of a moment, costs no lease: the
// renewal is tried again before the hold lapses, and the duty goes on.
func TestOneFailedRenewalKeepsTheLease(t *testing.T) {
	t.Parallel()
	databases(t, func(t *testing.T, db *gorm.DB) {
		// Registered before anything renews: gorm's callbacks are not
		// safe to change while statements run.
		var armed atomic.Bool
		var failed atomic.Int32
		if err := db.Callback().Update().Before("gorm:update").Register("test:fail-one-renewal", func(tx *gorm.DB) {
			if !armed.Load() || !renewsLease(tx, "duty") {
				return
			}
			if armed.CompareAndSwap(true, false) {
				failed.Add(1)
				_ = tx.AddError(errors.New("injected: the database did not answer"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		a, b := join(t, db, "a"), join(t, db, "b")
		lease, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("acquire: held %v, %v", held, err)
		}
		defer lease.Release()
		armed.Store(true)
		time.Sleep(3 * keptTTL / 2)
		if failed.Load() != 1 {
			t.Fatalf("%d renewals failed, want 1", failed.Load())
		}
		select {
		case <-lease.Lost():
			t.Fatal("one failed renewal lost the lease")
		default:
		}
		if _, held, _ := b.TryAcquire(context.Background(), "duty"); held {
			t.Fatal("another member took a lease whose holder missed one renewal")
		}
	})
}

// renewsLease reports whether tx is a renewal of the named lease.
func renewsLease(tx *gorm.DB, name string) bool {
	if tx.Statement.Table != "server_leases" {
		return false
	}
	where, ok := tx.Statement.Clauses["WHERE"].Expression.(clause.Where)
	if !ok {
		return false
	}
	for _, expr := range where.Exprs {
		if e, ok := expr.(clause.Expr); ok && len(e.Vars) > 0 && e.Vars[0] == name {
			return true
		}
	}
	return false
}

// A renewal that hangs, on a connection that died without a word, fails in a
// statement's time and is tried again before the hold lapses: one dead
// connection costs no lease.
func TestARenewalThatHangsOnceIsTriedAgainAndKeepsTheLease(t *testing.T) {
	t.Parallel()
	databases(t, func(t *testing.T, db *gorm.DB) {
		// Registered before anything renews: gorm's callbacks are not
		// safe to change while statements run.
		var armed atomic.Bool
		var hung atomic.Int32
		if err := db.Callback().Update().Before("gorm:update").Register("test:hang-one-renewal", func(tx *gorm.DB) {
			if !armed.Load() || !renewsLease(tx, "duty") || !armed.CompareAndSwap(true, false) {
				return
			}
			hung.Add(1)
			<-tx.Statement.Context.Done()
			_ = tx.AddError(tx.Statement.Context.Err())
		}); err != nil {
			t.Fatal(err)
		}
		// After a renewal hangs for a sixth of the TTL and the retry waits a
		// fifteenth, the retry has a tenth of the TTL left to answer in. That
		// is 1.2s at keptTTL, enough for one slow write.
		a, b := join(t, db, "a"), join(t, db, "b")
		lease, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("acquire: held %v, %v", held, err)
		}
		defer lease.Release()
		armed.Store(true)
		time.Sleep(3 * keptTTL / 2)
		if hung.Load() != 1 {
			t.Fatalf("%d renewals hung, want 1", hung.Load())
		}
		select {
		case <-lease.Lost():
			t.Fatal("one renewal that hung lost the lease")
		default:
		}
		if _, held, _ := b.TryAcquire(context.Background(), "duty"); held {
			t.Fatal("another member took a lease whose holder had one renewal hang")
		}
	})
}

// Alone on its database (SQLite), a server keeps its holds while their
// renewals fail, as when its one writer is busy: no peer can take a lease
// there, and giving one up would only close the duty, a pool's channel.
func TestALeaseAloneOnItsDatabaseIsKeptWhileItsRenewalsFail(t *testing.T) {
	db := openSQLite(t)
	var failing atomic.Bool
	var failed atomic.Int32
	if err := db.Callback().Update().Before("gorm:update").Register("test:fail-renewals", func(tx *gorm.DB) {
		if failing.Load() && renewsLease(tx, "duty") {
			failed.Add(1)
			_ = tx.AddError(errors.New("injected: the writer is busy"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	m, err := cluster.Join(context.Background(), db, cluster.Options{ID: "a", TTL: testTTL, SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Leave)
	lease, held, err := m.TryAcquire(context.Background(), "duty")
	if err != nil || !held {
		t.Fatalf("acquire: held %v, %v", held, err)
	}
	defer lease.Release()
	failing.Store(true)
	time.Sleep(2 * testTTL)
	failing.Store(false)
	if failed.Load() < 2 {
		t.Fatalf("%d renewals failed, want them failing past the hold", failed.Load())
	}
	select {
	case <-lease.Lost():
		t.Fatal("a server alone on its database gave up a lease no peer could take")
	default:
	}
	// Renewed again once the writer is free.
	deadline := time.Now().Add(2 * testTTL)
	for {
		var expires time.Time
		if err := db.Table("server_leases").Where("name = ?", "duty").Select("expires_at").Scan(&expires).Error; err != nil {
			t.Fatal(err)
		}
		if expires.After(time.Now()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the lease was not renewed once its renewals could succeed again")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Asking for a lease another member holds writes nothing: every server asks
// for every pool's channel lease each poll, and a write would lock the
// holder's row each time.
func TestAskingForAHeldLeaseWritesNothing(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		var writes atomic.Int32
		count := func(tx *gorm.DB) {
			if tx.Statement.Table == "server_leases" && tx.Statement.Context.Value(askingKey{}) != nil {
				writes.Add(1)
			}
		}
		if err := db.Callback().Create().Before("gorm:create").Register("test:count-creates", count); err != nil {
			t.Fatal(err)
		}
		if err := db.Callback().Update().Before("gorm:update").Register("test:count-updates", count); err != nil {
			t.Fatal(err)
		}
		a, b := join(t, db, "a"), join(t, db, "b")
		lease, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("acquire: held %v, %v", held, err)
		}
		defer lease.Release()
		asking := context.WithValue(context.Background(), askingKey{}, true)
		if _, held, err := b.TryAcquire(asking, "duty"); held || err != nil {
			t.Fatalf("b asked for a's lease: held %v, %v", held, err)
		}
		if n := writes.Load(); n != 0 {
			t.Fatalf("asking for a held lease wrote %d times, want none", n)
		}
	})
}

type askingKey struct{}

// A draining member is given no lease, and an Acquire waiting for one returns
// at once: a secret's renewal waiting on another server's lease does not hold
// a stopping server's services up until its caller's timeout.
func TestADrainingMemberStopsWaitingForALease(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		a, b := join(t, db, "a"), join(t, db, "b")
		lease, held, err := a.TryAcquire(context.Background(), "duty")
		if err != nil || !held {
			t.Fatalf("acquire: held %v, %v", held, err)
		}
		defer lease.Release()
		waited := make(chan error, 1)
		go func() {
			_, err := b.Acquire(context.Background(), "duty")
			waited <- err
		}()
		time.Sleep(100 * time.Millisecond)
		b.Drain()
		select {
		case err := <-waited:
			if !errors.Is(err, cluster.ErrDraining) {
				t.Fatalf("Acquire on a draining member = %v, want ErrDraining", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("an Acquire went on waiting after its member drained")
		}
		lease.Release()
		if _, held, err := b.TryAcquire(context.Background(), "duty"); held || !errors.Is(err, cluster.ErrDraining) {
			t.Fatalf("a draining member asked for a free lease: held %v, %v", held, err)
		}
	})
}

// A failover is several servers each finding one lease expired and taking it
// at once: exactly one gets it, by the take-over's guard on the row as it is
// when the write lands, not as each read it.
func TestOneOfTheServersRacingForAnExpiredLeaseTakesIt(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		const racers = 6
		members := make([]*cluster.Member, racers)
		for i := range members {
			members[i] = join(t, db, fmt.Sprintf("m%d", i))
		}
		for round := range 5 {
			name := fmt.Sprintf("pool-channel/p%d", round)
			// Held by a server that died a while ago.
			if err := db.Exec("INSERT INTO server_leases (name, member, holder, expires_at, updated_at) VALUES (?, ?, ?, ?, ?)",
				name, "dead", "dead/hold", time.Now().UTC().Add(-time.Minute), time.Now().UTC().Add(-time.Minute)).Error; err != nil {
				t.Fatal(err)
			}
			var holders atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for _, m := range members {
				wg.Go(func() {
					<-start
					lease, held, err := m.TryAcquire(context.Background(), name)
					if err != nil {
						t.Error(err)
						return
					}
					if held {
						holders.Add(1)
						t.Cleanup(lease.Release)
					}
				})
			}
			close(start)
			wg.Wait()
			if got := holders.Load(); got != 1 {
				t.Fatalf("round %d: %d servers took one expired lease, want 1", round, got)
			}
		}
	})
}

// A rule every server sharing the database must apply is not on while an older
// one, or one that records no level, is live.
func TestMembersBelowNamesTheOlderServers(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		ctx := context.Background()
		current, err := cluster.Join(ctx, db, cluster.Options{ID: "current", TTL: keptTTL, Level: 2})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cluster.Join(ctx, db, cluster.Options{ID: "older", TTL: keptTTL, Level: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := cluster.Join(ctx, db, cluster.Options{ID: "unversioned", TTL: keptTTL}); err != nil {
			t.Fatal(err)
		}
		below, err := current.MembersBelow(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(below) != 2 {
			t.Fatalf("members below 2 = %v, want older and unversioned", below)
		}
	})
}
