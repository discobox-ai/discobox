package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A usage report that arrives while the sandbox's delete holds its row waits
// for the delete, then finds the sandbox gone: it writes no row under a
// sandbox that is gone. Postgres only, since SQLite runs one writer at a time
// and the two cannot interleave there.
func TestModelUsageReportRacingTheSandboxsDeleteWritesNoRows(t *testing.T) {
	s := wakeStores()["postgres"](t)
	ctx := context.Background()
	createTestPool(t, s, "project-1", "pool-1")
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
		t.Fatal(err)
	}

	// The delete, as DeleteSandbox does it: the sandbox row locked first,
	// then its usage rows and the row itself deleted, held open until the
	// report has started.
	locked, release := make(chan struct{}), make(chan struct{})
	deleted := make(chan error, 1)
	go func() {
		deleted <- s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
			var sandbox model.Sandbox
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ? AND id = ?", "project-1", "sandbox-1").Take(&sandbox).Error; err != nil {
				return err
			}
			close(locked)
			<-release
			if err := tx.Where("sandbox_id = ?", sandbox.ID).Delete(&model.SandboxModelUsage{}).Error; err != nil {
				return err
			}
			return tx.Delete(&sandbox).Error
		})
	}()
	<-locked

	reported := make(chan error, 1)
	go func() {
		reported <- s.RecordSandboxModelUsage(ctx, "project-1", "pool-1", "sandbox-1", store.SandboxModelUsageReport{
			SeriesID: "series-1", Models: []modelusage.ModelCounts{{Model: "m", Requests: 1}}, ReportedAt: time.Now().UTC(),
		})
	}()
	// Long enough for the report to reach the sandbox row and wait on it.
	time.Sleep(300 * time.Millisecond)
	close(release)
	if err := <-deleted; err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := <-reported; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("report racing the delete = %v, want ErrNotFound", err)
	}
	var left int64
	if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Model(&model.SandboxModelUsage{}).Count(&left).Error
	}); err != nil || left != 0 {
		t.Fatalf("usage rows left after the delete = %d, %v", left, err)
	}
}
