// Package lockrace is a test helper that races two operations of the server on
// PostgreSQL, at every point where one of them is about to take a row lock.
//
// The order check in lockorder sees one transaction at a time. It cannot see a
// deadlock between two that each keep the order, nor a transaction that read a
// row before it locked what guards the row (store/REVIEW.md, "Lock Order").
package lockrace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Operation is one side of a race.
type Operation struct {
	Name string
	Do   func(ctx context.Context) error
	// MayFail reports whether an error is a correct answer when the other side
	// went first. Nil means that the operation must succeed.
	MayFail func(err error) bool
}

// Race is two operations on one database, and what must be true once both have
// finished.
type Race struct {
	Store *store.Store
	A, B  Operation
	Check func(t *testing.T)
}

// Run races the two operations of the Race that setup makes, in both
// directions. It stops one operation before each statement that takes a row
// lock, in turn, and starts the other one there. It lets the first continue
// when the other has finished or waits for a lock. Every stop is a subtest
// with a database of its own, whose DSN setup gets. Races of one package run in
// parallel with each other.
//
// A race fails when PostgreSQL reports a deadlock, when an operation fails and
// may not, or when a sandbox's latest event differs from what the sandbox
// shows. The test is skipped unless DISCOBOX_TEST_POSTGRES_DSN is set.
func Run(t *testing.T, setup func(t *testing.T, dsn string) Race) {
	t.Helper()
	if os.Getenv("DISCOBOX_TEST_POSTGRES_DSN") == "" {
		t.Skip("set DISCOBOX_TEST_POSTGRES_DSN to race transactions on PostgreSQL")
	}
	t.Parallel()
	for _, swap := range []bool{false, true} {
		for stop, more := 1, true; more; stop++ {
			name := fmt.Sprintf("A stops at lock %d", stop)
			if swap {
				name = fmt.Sprintf("B stops at lock %d", stop)
			}
			ok := t.Run(name, func(t *testing.T) {
				dsn, admin, schema := newSchema(t)
				race := setup(t, dsn)
				first, second := race.A, race.B
				if swap {
					first, second = second, first
				}
				more = run(t, race, first, second, stop, admin, schema)
				if !more && stop == 1 {
					t.Fatalf("%s takes no lock in a transaction", first.Name)
				}
			})
			if !ok {
				return
			}
		}
	}
}

// run reports whether first reached the stop.
func run(t *testing.T, race Race, first, second Operation, stop int, admin *database.DB, schema string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	stopped := false
	runner := &runner{stop: stop, at: func() {
		stopped = true
		go func() { finished <- second.Do(ctx) }()
		if err := waitOrFinish(ctx, admin, schema, finished); err != nil {
			t.Errorf("%s: %v", second.Name, err)
		}
	}}
	watch(t, race.Store)
	check := func(operation Operation, err error) {
		switch {
		case err == nil:
		case strings.Contains(err.Error(), "SQLSTATE 40"), errors.Is(err, lockorder.ErrOrder), errors.Is(err, context.DeadlineExceeded),
			operation.MayFail == nil, !operation.MayFail(err):
			t.Errorf("%s: %v", operation.Name, err)
		}
	}
	check(first, first.Do(context.WithValue(ctx, runnerKey{}, runner)))
	if !stopped {
		return false
	}
	check(second, <-finished)
	checkLatestEvents(ctx, t, race.Store)
	if race.Check != nil {
		race.Check(t)
	}
	return true
}

// runner is the operation that Run stops, as its context carries it.
type runner struct {
	stop, seen int
	at         func()
}

type runnerKey struct{}

// watch has the statements of a runner's transactions counted. GORM keeps one
// set of callbacks for every session of a database, so the one a transaction
// gets reaches them all.
func watch(t *testing.T, st *store.Store) {
	t.Helper()
	before := func(db *gorm.DB) {
		r, ok := db.Statement.Context.Value(runnerKey{}).(*runner)
		if !ok || db.DryRun || db.Error != nil || lockorder.Of(db) == nil {
			return
		}
		if r.seen++; r.seen == r.stop {
			r.at()
		}
	}
	if err := st.Transaction(context.Background(), func(_ *store.Store, tx *gorm.DB) error {
		callbacks := tx.Callback()
		return errors.Join(
			callbacks.Query().Before("gorm:query").Register("lockrace", func(db *gorm.DB) {
				if _, locks := db.Statement.Clauses["FOR"].Expression.(clause.Locking); locks {
					before(db)
				}
			}),
			callbacks.Create().Before("gorm:create").Register("lockrace", before),
			callbacks.Update().Before("gorm:update").Register("lockrace", before),
			callbacks.Delete().Before("gorm:delete").Register("lockrace", before),
			callbacks.Raw().Before("gorm:raw").Register("lockrace", before),
		)
	}); err != nil {
		t.Fatal(err)
	}
}

// waitOrFinish returns once a transaction on the schema waits for a lock, or
// the operation that answers on finished has done so.
func waitOrFinish(ctx context.Context, admin *database.DB, schema string, finished chan error) error {
	for {
		select {
		case err := <-finished:
			finished <- err
			return nil
		case <-ctx.Done():
			return errors.New("it neither finished nor waited for a lock")
		case <-time.After(2 * time.Millisecond):
		}
		var waiting int64
		if err := admin.Write.WithContext(ctx).Raw(`SELECT count(*) FROM pg_stat_activity a
			WHERE a.wait_event_type = 'Lock' AND EXISTS (
				SELECT 1 FROM pg_locks l
				JOIN pg_class c ON c.oid = l.relation
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE l.pid = a.pid AND l.granted AND n.nspname = ?)`, schema).Scan(&waiting).Error; err != nil {
			return err
		}
		if waiting > 0 {
			return nil
		}
	}
}

// checkLatestEvents writes every sandbox of project-1 back unchanged. The
// write records an event only when the sandbox shows something that its latest
// event does not.
func checkLatestEvents(ctx context.Context, t *testing.T, st *store.Store) {
	t.Helper()
	sandboxes, err := st.ListSandboxes(ctx, "project-1", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	position, err := st.GetSandboxEventPosition(ctx)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := st.ListLatestSandboxEvents(ctx, "project-1", position.Head)
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range sandboxes {
		sandbox, err := st.GetSandbox(ctx, "project-1", listed.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateSandbox(ctx, sandbox); err != nil {
			t.Fatal(err)
		}
	}
	missed, err := st.ListSandboxEventsAfter(ctx, "project-1", position.Head, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range missed {
		had := "no event"
		for _, was := range latest {
			if was.SandboxID == event.SandboxID {
				had = string(was.Data)
			}
		}
		t.Errorf("the latest event of %s is out of date\n has %s\nwant %s", event.SandboxID, had, event.Data)
	}
}

// newSchema is a schema of its own in the database that
// DISCOBOX_TEST_POSTGRES_DSN names, dropped when the test ends.
func newSchema(t *testing.T) (dsn string, admin *database.DB, schema string) {
	t.Helper()
	dsn = os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	admin, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema = fmt.Sprintf("lockrace_%d", time.Now().UnixNano())
	if err := admin.Write.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Write.Exec("DROP SCHEMA " + schema + " CASCADE") })
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	return dsn + separator + "search_path=" + schema, admin, schema
}

// Open is a store on the database that Run made, with every table, and with
// project-1, provider-1 and pool-1 in it.
func Open(t *testing.T, dsn string) (*store.Store, *database.DB) {
	t.Helper()
	db, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Name: "provider", Type: "docker"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{ProviderInstanceID: "provider-1", Name: "pool"}},
	} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	return store.New(db.Write, db.Read), db
}
