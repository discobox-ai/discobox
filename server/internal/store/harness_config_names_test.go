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

// CreateHarnessConfig and UpdateHarnessConfig name the index's refusal of a
// name another harness config in the project holds, and leave any other refusal
// as the database gave it. Each driver reports the refusal its own way, so it
// runs on each (nameStores).
func TestHarnessConfigWritesNameATakenName(t *testing.T) {
	for engine, open := range nameStores() {
		t.Run(engine, func(t *testing.T) {
			st := open(t)
			ctx := context.Background()
			for _, name := range []string{"work", "play"} {
				if err := st.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: name, ProjectID: "project-1", Slug: name, Name: name}); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: "twin", ProjectID: "project-1", Slug: "twin", Name: "work"}); !errors.Is(err, store.ErrHarnessConfigNameTaken) {
				t.Fatalf("create with a taken name err = %v, want ErrHarnessConfigNameTaken", err)
			}
			if err := st.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: "work", ProjectID: "project-1", Slug: "other", Name: "other"}); err == nil || errors.Is(err, store.ErrHarnessConfigNameTaken) {
				t.Fatalf("create with a taken id err = %v, want the database's own refusal", err)
			}
			play, err := st.GetHarnessConfig(ctx, "project-1", "play")
			if err != nil {
				t.Fatal(err)
			}
			play.Name = "work"
			if err := st.UpdateHarnessConfig(ctx, play); !errors.Is(err, store.ErrHarnessConfigNameTaken) {
				t.Fatalf("rename to a taken name err = %v, want ErrHarnessConfigNameTaken", err)
			}
			if got, err := st.GetHarnessConfig(ctx, "project-1", "play"); err != nil || got.Name != "play" {
				t.Fatalf("harness config after the refused rename = %+v, %v, want it still named play", got, err)
			}
		})
	}
}

// Concurrent creates of one name are settled by the index alone: one wins and
// every other is refused with ErrHarnessConfigNameTaken.
func TestConcurrentHarnessConfigCreatesOfOneName(t *testing.T) {
	for engine, open := range nameStores() {
		t.Run(engine, func(t *testing.T) {
			st := open(t)
			ctx := context.Background()
			const creates = 8
			errs := make([]error, creates)
			var wg sync.WaitGroup
			for i := range creates {
				wg.Add(1)
				go func() {
					defer wg.Done()
					id := fmt.Sprintf("config-%d", i)
					errs[i] = st.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: id, ProjectID: "project-1", Slug: id, Name: "work"})
				}()
			}
			wg.Wait()
			won := 0
			for i, err := range errs {
				switch {
				case err == nil:
					won++
				case !errors.Is(err, store.ErrHarnessConfigNameTaken):
					t.Errorf("create %d err = %v, want nil or ErrHarnessConfigNameTaken", i, err)
				}
			}
			if won != 1 {
				t.Fatalf("%d creates won, want 1", won)
			}
		})
	}
}
