package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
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

// A usage report for a sandbox and model already counted neither writes the
// sandbox's row nor waits for a lock on it, whether or not its counts moved:
// the row is wide, and every other report of the sandbox writes it. Postgres
// only: xmin names the transaction that last wrote a row, and SQLite has no
// row locks.
func TestModelUsageReportLeavesTheSandboxRowAlone(t *testing.T) {
	for name, requests := range map[string]int64{"unchanged counts": 1, "changed counts": 2} {
		t.Run(name, func(t *testing.T) {
			s := wakeStores()["postgres"](t)
			ctx := context.Background()
			createTestPool(t, s, "project-1", "pool-1")
			if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC()
			report := func(ctx context.Context, requests int64, at time.Time) error {
				return s.RecordSandboxModelUsage(ctx, "project-1", "pool-1", "sandbox-1", store.SandboxModelUsageReport{
					SeriesID: "series-1", Models: []modelusage.ModelCounts{{Model: "m", Requests: requests}}, ReportedAt: at,
				})
			}
			writtenBy := func() (xmin string) {
				t.Helper()
				if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
					return tx.Raw("SELECT xmin::text FROM sandboxes WHERE id = ?", "sandbox-1").Scan(&xmin).Error
				}); err != nil {
					t.Fatal(err)
				}
				return xmin
			}
			if err := report(ctx, 1, at); err != nil {
				t.Fatal(err)
			}

			before := writtenBy()
			if err := report(ctx, requests, at.Add(30*time.Second)); err != nil {
				t.Fatal(err)
			}
			if after := writtenBy(); after != before {
				t.Errorf("the report wrote the sandboxes row: xmin %s, was %s", after, before)
			}

			// Another report's transaction holds the sandbox's row.
			if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
				var sandbox model.Sandbox
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", "sandbox-1").Take(&sandbox).Error; err != nil {
					return err
				}
				waiting, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if err := report(waiting, requests, at.Add(time.Minute)); err != nil {
					t.Errorf("a report while the sandboxes row is locked = %v, want it stored without waiting", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A report whose counts did not move writes no sandbox_model_usages row, and
// still moves the time the usage says it was reported.
func TestAnUnchangedModelUsageReportMovesOnlyItsTime(t *testing.T) {
	s := wakeStores()["postgres"](t)
	ctx := context.Background()
	createTestPool(t, s, "project-1", "pool-1")
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	report := func(at time.Time, models ...modelusage.ModelCounts) {
		t.Helper()
		if err := s.RecordSandboxModelUsage(ctx, "project-1", "pool-1", "sandbox-1", store.SandboxModelUsageReport{SeriesID: "series-1", Models: models, ReportedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	written := func() map[string]string {
		t.Helper()
		var rows []struct{ Model, Xmin string }
		if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
			return tx.Raw("SELECT model, xmin::text AS xmin FROM sandbox_model_usages").Scan(&rows).Error
		}); err != nil {
			t.Fatal(err)
		}
		byModel := map[string]string{}
		for _, row := range rows {
			byModel[row.Model] = row.Xmin
		}
		return byModel
	}
	at := time.Now().UTC().Truncate(time.Second)
	still, moves := modelusage.ModelCounts{Model: "still", Requests: 1}, modelusage.ModelCounts{Model: "moves", Requests: 1}
	report(at, still, moves)
	before := written()

	report(at.Add(30*time.Second), still, moves)
	if after := written(); !maps.Equal(before, after) {
		t.Errorf("an unchanged report wrote the counts: %v, was %v", after, before)
	}
	totals, err := s.SandboxModelUsageTotals(ctx, "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	var usage modelusage.Usage
	if err := json.Unmarshal(totals["sandbox-1"], &usage); err != nil {
		t.Fatal(err)
	}
	if !usage.ReportedAt.Equal(at.Add(30*time.Second)) || usage.Total.Requests != 2 {
		t.Errorf("usage after an unchanged report = %+v, want its time moved and its counts kept", usage)
	}

	moves.Requests = 2
	report(at.Add(time.Minute), still, moves)
	if after := written(); after["still"] != before["still"] || after["moves"] == before["moves"] {
		t.Errorf("after one model's counts moved, rows were written by %v, was %v; want only that model's written", after, before)
	}
}

// Reports of one sandbox that arrive together, its first ones and those of its
// delete, neither deadlock nor lose a series, and the delete leaves no row of
// either usage table.
func TestConcurrentModelUsageReportsAndTheDelete(t *testing.T) {
	s := wakeStores()["postgres"](t)
	ctx := context.Background()
	createTestPool(t, s, "project-1", "pool-1")
	const series = 4
	for round := range 25 {
		id := fmt.Sprintf("sandbox-%d", round)
		if err := s.CreateSandbox(ctx, &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}); err != nil {
			t.Fatal(err)
		}
		report := func(n int, requests int64) error {
			return s.RecordSandboxModelUsage(ctx, "project-1", "pool-1", id, store.SandboxModelUsageReport{
				SeriesID: fmt.Sprintf("series-%d", n), Models: []modelusage.ModelCounts{{Model: "m", Requests: requests}}, ReportedAt: time.Now().UTC(),
			})
		}
		var first errgroup.Group
		for n := range series {
			first.Go(func() error { return report(n, 1) })
		}
		if err := first.Wait(); err != nil {
			t.Fatalf("first reports: %v", err)
		}
		totals, err := s.SandboxModelUsageTotals(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var usage modelusage.Usage
		if err := json.Unmarshal(totals[id], &usage); err != nil {
			t.Fatal(err)
		}
		if usage.Total.Requests != series {
			t.Fatalf("total of %d first reports = %d requests", series, usage.Total.Requests)
		}

		var last errgroup.Group
		for n := range series {
			last.Go(func() error {
				// The new series inserts a row while the delete may be running.
				if err := report(series+n, 1); err != nil && !errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("report: %w", err)
				}
				return nil
			})
		}
		last.Go(func() error {
			if err := s.DeleteSandbox(ctx, "project-1", id); err != nil {
				return fmt.Errorf("delete: %w", err)
			}
			return nil
		})
		if err := last.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []any{&model.SandboxModelUsage{}, &model.SandboxModelUsageTotal{}} {
		var left int64
		if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
			return tx.Model(table).Count(&left).Error
		}); err != nil || left != 0 {
			t.Errorf("%T rows left after the deletes = %d, %v", table, left, err)
		}
	}
}

// A server from before the totals records a sandbox's first usage, and a later
// report empties it. That report writes a total, which holds its time: with no
// total, the next start would bring the older server's usage back.
func TestAnEmptyModelUsageReportAfterAnOlderServersUsageKeepsItsTime(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	createTestPool(t, s, "project-1", "pool-1")
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	empty := store.SandboxModelUsageReport{SeriesID: "series-1", ReportedAt: at}
	stored := func() []byte {
		t.Helper()
		if err := s.RecordSandboxModelUsage(ctx, "project-1", "pool-1", "sandbox-1", empty); err != nil {
			t.Fatal(err)
		}
		totals, err := s.SandboxModelUsageTotals(ctx, "sandbox-1")
		if err != nil {
			t.Fatal(err)
		}
		return totals["sandbox-1"]
	}
	if got := stored(); got != nil {
		t.Fatalf("an empty report of a sandbox with no usage wrote %s", got)
	}
	if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Create(&model.SandboxModelUsage{SandboxID: "sandbox-1", SeriesID: "series-1", Model: "m", ProjectID: "project-1", Requests: 1, ReportedAt: at.Add(-time.Minute)}).Error
	}); err != nil {
		t.Fatal(err)
	}
	var usage modelusage.Usage
	if err := json.Unmarshal(stored(), &usage); err != nil {
		t.Fatalf("decode the total: %v", err)
	}
	if len(usage.Models) != 0 || !usage.ReportedAt.Equal(at) {
		t.Fatalf("total = %+v, want no model and the empty report's time", usage)
	}
}
