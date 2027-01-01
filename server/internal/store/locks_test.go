package store_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// An operation whose rows moved while it locked them starts again with nothing
// written. After a few attempts its caller is told to try again.
func TestRestartingTransactionStartsAgainWhenItsLocksMoved(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	for name, test := range map[string]struct {
		moves, runs int
		gaveUp      bool
	}{
		"never":         {moves: 0, runs: 1},
		"twice":         {moves: 2, runs: 3},
		"on every read": {moves: store.LockAttempts, runs: store.LockAttempts, gaveUp: true},
	} {
		t.Run(name, func(t *testing.T) {
			runs, id := 0, "project-"+name
			err := s.RestartingTransaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
				runs++
				if err := tx.Create(&model.Project{ID: id, OwnerUserID: "user-1", Name: name}).Error; err != nil {
					return err
				}
				if runs <= test.moves {
					return store.ErrLocksMoved
				}
				return nil
			})
			if runs != test.runs {
				t.Errorf("it ran %d times, want %d", runs, test.runs)
			}
			var written int64
			if err := db.Write.Model(&model.Project{}).Where("id = ?", id).Count(&written).Error; err != nil {
				t.Fatal(err)
			}
			if !test.gaveUp {
				if err != nil || written != 1 {
					t.Fatalf("error = %v with %d rows written, want none and 1", err, written)
				}
				return
			}
			var status apperrors.StatusError
			if !errors.As(err, &status) || status.Status != http.StatusServiceUnavailable || written != 0 {
				t.Fatalf("error = %v with %d rows written, want a 503 and none", err, written)
			}
		})
	}
}

// A caller may name a sandbox by a unique prefix of its ID. The sandbox that
// the prefix finds is the one that is locked.
func TestLockSandboxLocksTheSandboxThatAPrefixNames(t *testing.T) {
	ctx := context.Background()
	s, _ := eventedStore(t)
	config := &model.HarnessConfig{ID: "config-1", ProjectID: "project-1", Slug: "shell", Name: "Shell"}
	if err := s.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := s.RestartingTransaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		if err := txStore.LockSandbox(ctx, "project-1", "sandbox"); err != nil {
			return err
		}
		if !lockorder.Of(tx).Holds("sandboxes", "sandbox-1", lockorder.NoKeyUpdate) {
			t.Error("sandbox-1 is not locked")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if attached, err := s.AttachSandboxHarnessConfig(ctx, "project-1", "sandbox", config.ID); err != nil || !attached {
		t.Fatalf("attached = %v, %v; want true", attached, err)
	}
}

// A delete takes a unique prefix of the ID, as a read does, and deletes the
// sandbox's reports by the full ID.
func TestDeleteSandboxTakesAPrefix(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			s := open(t)
			createReported(t, s, "sandbox-1")
			if err := s.DeleteSandbox(t.Context(), "project-1", "sandbox"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetSandbox(t.Context(), "project-1", "sandbox-1"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("the sandbox after its delete = %v, want ErrNotFound", err)
			}
			if n := reportRows(t, s, "sandbox-1"); n != 0 {
				t.Fatalf("report rows left after the delete = %d", n)
			}
		})
	}
}
