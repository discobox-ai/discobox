package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// nameStores is the store each unique-name test runs on: every database
// wakeStores names, and Turso. The store recognizes a unique index's refusal
// by each driver's own error, so each driver is a case of its own.
func nameStores() map[string]func(t *testing.T) *store.Store {
	stores := wakeStores()
	stores["turso"] = func(t *testing.T) *store.Store {
		t.Helper()
		db, err := database.New(database.Config{Driver: gormdb.DriverTurso, DSN: ":memory:"})
		if err != nil {
			t.Fatalf("open turso: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatalf("migrate turso: %v", err)
		}
		if err := db.Write.Create(&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"}).Error; err != nil {
			t.Fatal(err)
		}
		return store.New(db.Write, db.Read)
	}
	return stores
}

// CreatePool and UpdatePool name the index's refusal of a pool name another
// pool in the project holds, and leave any other refusal as the database gave
// it. Each driver reports the refusal its own way, so it runs on each
// (nameStores).
func TestPoolWritesNameATakenName(t *testing.T) {
	for engine, open := range nameStores() {
		t.Run(engine, func(t *testing.T) {
			st := open(t)
			ctx := context.Background()
			createTestPool(t, st, "project-1", "work")
			createTestPool(t, st, "project-1", "play")
			if err := st.CreatePool(ctx, &model.Pool{ID: "pool-twin", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "work", ProviderInstanceID: "prov-work"}}); !errors.Is(err, store.ErrPoolNameTaken) {
				t.Fatalf("create with a taken name err = %v, want ErrPoolNameTaken", err)
			}
			if err := st.CreatePool(ctx, &model.Pool{ID: "work", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "other", ProviderInstanceID: "prov-work"}}); err == nil || errors.Is(err, store.ErrPoolNameTaken) {
				t.Fatalf("create with a taken id err = %v, want the database's own refusal", err)
			}
			play, err := st.GetPool(ctx, "project-1", "play")
			if err != nil {
				t.Fatal(err)
			}
			play.Name = "work"
			if err := st.UpdatePool(ctx, play); !errors.Is(err, store.ErrPoolNameTaken) {
				t.Fatalf("rename to a taken name err = %v, want ErrPoolNameTaken", err)
			}
			if got, err := st.GetPool(ctx, "project-1", "play"); err != nil || got.Name != "play" {
				t.Fatalf("pool after the refused rename = %+v, %v, want it still named play", got, err)
			}
		})
	}
}

// Concurrent creates of one name are settled by the index alone: one wins and
// every other is refused with ErrPoolNameTaken.
func TestConcurrentPoolCreatesOfOneName(t *testing.T) {
	for engine, open := range nameStores() {
		t.Run(engine, func(t *testing.T) {
			st := open(t)
			ctx := context.Background()
			createTestPool(t, st, "project-1", "seed")
			const creates = 8
			errs := make([]error, creates)
			var wg sync.WaitGroup
			for i := range creates {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = st.CreatePool(ctx, &model.Pool{ID: fmt.Sprintf("pool-%d", i), ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "work", ProviderInstanceID: "prov-seed"}})
				}()
			}
			wg.Wait()
			won := 0
			for i, err := range errs {
				switch {
				case err == nil:
					won++
				case !errors.Is(err, store.ErrPoolNameTaken):
					t.Errorf("create %d err = %v, want nil or ErrPoolNameTaken", i, err)
				}
			}
			if won != 1 {
				t.Fatalf("%d creates won, want 1", won)
			}
		})
	}
}
