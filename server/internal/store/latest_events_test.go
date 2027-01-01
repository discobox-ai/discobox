package store_test

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// latestSeqs is what the table and the sandboxes row each say is the latest
// event of a sandbox, 0 for none.
func latestSeqs(t *testing.T, db *database.DB, sandboxID string) (table, column int64) {
	t.Helper()
	for into, query := range map[*int64]*gorm.DB{
		&table:  db.Write.Model(&model.SandboxLatestEvent{}).Where("sandbox_id = ?", sandboxID).Select("seq"),
		&column: db.Write.Model(&model.Sandbox{}).Where("id = ?", sandboxID).Select("event_seq"),
	} {
		if err := query.Scan(into).Error; err != nil {
			t.Fatal(err)
		}
	}
	return table, column
}

// eventedStore holds sandbox-1, with an event of its create and one of a state
// change.
func eventedStore(t *testing.T) (*store.Store, *database.DB) {
	t.Helper()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	if err := s.CreateSandbox(context.Background(), &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	setState(t, s, model.SandboxStateReady)
	return s, db
}

func setState(t *testing.T, s *store.Store, state string) {
	t.Helper()
	sandbox, err := s.GetSandbox(context.Background(), "project-1", "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	sandbox.SetState(state)
	if err := s.UpdateSandbox(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}
}

// Recording an event writes the sandbox's latest event to its own table and
// leaves the sandbox's row alone, until an older server shares the database.
// Then both say the same, for the sandboxes whose events came before too.
func TestTheLatestEventIsKeptOutsideTheSandboxRow(t *testing.T) {
	ctx := context.Background()
	s, db := eventedStore(t)
	if table, column := latestSeqs(t, db, "sandbox-1"); table != 2 || column != 0 {
		t.Fatalf("table = %d and column = %d, want the second event in the table alone", table, column)
	}
	if err := s.SetOlderServers(ctx, true); err != nil {
		t.Fatal(err)
	}
	if table, column := latestSeqs(t, db, "sandbox-1"); table != 2 || column != 2 {
		t.Fatalf("with an older server, table = %d and column = %d, want both 2", table, column)
	}
	setState(t, s, model.SandboxStateFailed)
	if table, column := latestSeqs(t, db, "sandbox-1"); table != 3 || column != 3 {
		t.Fatalf("after an event beside an older server, table = %d and column = %d, want both 3", table, column)
	}
	if err := s.SetOlderServers(ctx, false); err != nil {
		t.Fatal(err)
	}
	setState(t, s, model.SandboxStateReady)
	if table, column := latestSeqs(t, db, "sandbox-1"); table != 4 || column != 3 {
		t.Fatalf("once it left, table = %d and column = %d, want 4 and 3", table, column)
	}
}

// An older server may record an event while the column is brought up to date,
// after the sandboxes that are behind were found and before they are locked.
// Only the column names that event, so its number stays.
func TestBringingTheColumnUpToDateKeepsAnOlderServersEvent(t *testing.T) {
	ctx := context.Background()
	s, db := eventedStore(t)
	written := false
	if err := db.Write.Callback().Query().Before("gorm:query").Register("test:older_server", func(tx *gorm.DB) {
		_, locks := tx.Statement.Clauses["FOR"]
		if written || !locks || tx.Statement.Table != "sandboxes" {
			return
		}
		written = true
		// On the connection itself, because it is another server's write.
		if _, err := tx.Statement.ConnPool.ExecContext(ctx, "UPDATE sandboxes SET event_seq = 7 WHERE id = 'sandbox-1'"); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOlderServers(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !written {
		t.Fatal("no sandbox was locked")
	}
	if table, column := latestSeqs(t, db, "sandbox-1"); table != 2 || column != 7 {
		t.Fatalf("table = %d and column = %d, want 2 and the older server's 7", table, column)
	}
}

// The backfill at start runs before the server knows whether an older one is
// live, so it writes its events' numbers to the column too.
func TestTheBackfillWritesTheColumn(t *testing.T) {
	_, db := eventedStore(t)
	if err := db.Write.Where("1 = 1").Delete(&model.SandboxLatestEvent{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.BackfillSandboxEvents(db.Write); err != nil {
		t.Fatal(err)
	}
	if table, column := latestSeqs(t, db, "sandbox-1"); table != 3 || column != 3 {
		t.Fatalf("table = %d and column = %d, want both 3", table, column)
	}
}

// The merge of reports runs in the same place as the backfill, and the backfill
// does not repair a column that the merge left behind.
func TestTheMergeOfReportsWritesTheColumn(t *testing.T) {
	_, db := eventedStore(t)
	before, _ := latestSeqs(t, db, "sandbox-1")
	if err := db.Write.Model(&model.SandboxReportColumns{}).Where("id = ?", "sandbox-1").UpdateColumns(unmovedColumns(time.Now().UTC())).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSandboxReports(db.Write); err != nil {
		t.Fatal(err)
	}
	if table, column := latestSeqs(t, db, "sandbox-1"); table <= before || column != table {
		t.Fatalf("table = %d and column = %d, want both the same and above %d", table, column, before)
	}
}

// An older server's event is the latest one while its number, in the column,
// is the larger. It is what a replay shows, what the next change is compared
// with, and what a prune keeps.
func TestAnOlderServersEventIsTheLatest(t *testing.T) {
	ctx := context.Background()
	s, db := eventedStore(t)
	// The older server records that the sandbox failed, as event 3.
	events := sandboxEvents(t, s, 0)
	failed := events[len(events)-1]
	setState(t, s, model.SandboxStateFailed)
	recorded := sandboxEvents(t, s, failed.Seq)
	if len(recorded) != 1 {
		t.Fatalf("events = %+v, want one", recorded)
	}
	if err := db.Write.Model(&model.SandboxLatestEvent{}).Where("sandbox_id = ?", "sandbox-1").UpdateColumn("seq", failed.Seq).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", "sandbox-1").UpdateColumn("event_seq", recorded[0].Seq).Error; err != nil {
		t.Fatal(err)
	}

	latest, err := s.ListLatestSandboxEvents(ctx, "project-1", 1<<62)
	if err != nil || len(latest) != 1 || latest[0].Seq != recorded[0].Seq {
		t.Fatalf("latest = %+v, %v; want the older server's event alone", latest, err)
	}
	setState(t, s, model.SandboxStateFailed)
	if again := sandboxEvents(t, s, recorded[0].Seq); len(again) != 0 {
		t.Fatalf("a write that changes nothing recorded %+v", again)
	}
	if err := db.Write.Model(&model.SandboxEvent{}).Where("1 = 1").Update("at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.PruneSandboxEvents(ctx, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if left := sandboxEvents(t, s, 0); len(left) != 1 || left[0].Seq != recorded[0].Seq {
		t.Fatalf("the prune left %+v, want the older server's event alone", left)
	}
	setState(t, s, model.SandboxStateReady)
	if table, _ := latestSeqs(t, db, "sandbox-1"); table <= recorded[0].Seq {
		t.Fatalf("the next event is %d in the table, want one after %d", table, recorded[0].Seq)
	}
}

// An older server's delete leaves the sandbox's latest-event row behind. The
// row replays nothing and keeps no event from the prune, which deletes it.
func TestALatestEventOfASandboxThatIsGoneCountsForNothing(t *testing.T) {
	ctx := context.Background()
	s, db := eventedStore(t)
	if err := db.Write.Where("id = ?", "sandbox-1").Delete(&model.Sandbox{}).Error; err != nil {
		t.Fatal(err)
	}
	if latest, err := s.ListLatestSandboxEvents(ctx, "project-1", 1<<62); err != nil || len(latest) != 0 {
		t.Fatalf("latest = %+v, %v; want nothing of a sandbox that is gone", latest, err)
	}
	if err := db.Write.Model(&model.SandboxEvent{}).Where("1 = 1").Update("at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.PruneSandboxEvents(ctx, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if left := sandboxEvents(t, s, 0); len(left) != 0 {
		t.Fatalf("the prune left %+v, want nothing", left)
	}
	if table, _ := latestSeqs(t, db, "sandbox-1"); table != 0 {
		t.Fatalf("the prune left the row, naming event %d", table)
	}
}

// A delete by this server takes the row with it.
func TestADeleteTakesTheLatestEventRow(t *testing.T) {
	s, db := eventedStore(t)
	if err := s.DeleteSandbox(context.Background(), "project-1", "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	if table, _ := latestSeqs(t, db, "sandbox-1"); table != 0 {
		t.Fatalf("the delete left the row, naming event %d", table)
	}
}

// An older server adds a pool, or a sandbox, with nothing but the foreign key
// checks of its INSERT. They wait for the project's lock and for a rename
// while the store knows of the older server, and not otherwise.
func TestAnOlderServersCreateWaitsForAProjectLock(t *testing.T) {
	for name, older := range map[string]bool{"an older server": true, "no older server": false} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, admin, schema := newPostgresTestStore(t)
			createTestPool(t, s, "project-1", "pool-1")
			if err := s.SetOlderServers(ctx, older); err != nil {
				t.Fatal(err)
			}
			created := make(chan error, 1)
			if err := s.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
				if err := txStore.LockProject(ctx, "project-1"); err != nil {
					return err
				}
				go func() {
					created <- admin.Write.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
						// A lock on a table of the schema, which is how
						// waitForLockWaiters tells its transactions.
						if err := tx.Exec("SET LOCAL search_path = " + schema).Error; err != nil {
							return err
						}
						return tx.Create(&model.Pool{ID: "pool-2", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "second", ProviderInstanceID: "prov-pool-1"}}).Error
					})
				}()
				if older {
					waitForLockWaiters(ctx, t, admin, schema, 1, created)
					return nil
				}
				select {
				case err := <-created:
					created <- err
				case <-ctx.Done():
					t.Error("the insert waited for the project's lock")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := <-created; err != nil {
				t.Fatal(err)
			}
		})
	}
}
