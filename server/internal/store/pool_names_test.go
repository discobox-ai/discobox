package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// CreatePool and UpdatePool name the index's refusal of a pool name another
// pool in the project holds, and leave any other refusal as the database gave
// it. Each database words the refusal its own way, so it runs on each
// (wakeStores).
func TestPoolWritesNameATakenName(t *testing.T) {
	for engine, open := range wakeStores() {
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
	for engine, open := range wakeStores() {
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
