package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A delete error is written only on a sandbox being deleted, and a whole-row
// save of a copy read before it was written never puts it back to what the
// copy held (ADR 26-12-05-146 §1).
func TestRecordSandboxDeleteError(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sb := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	sb.SetDefaults(model.DesiredStatePresent, model.SandboxStateReady)
	if err := s.CreateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	if err := s.RecordSandboxDeleteError(ctx, "project-1", "sandbox-1", "refused", at); err != nil {
		t.Fatal(err)
	}
	if got := getSandbox(t, s); got.DeleteError != nil {
		t.Fatalf("delete error on a sandbox not being deleted = %q, want none", *got.DeleteError)
	}

	copied := getSandbox(t, s)
	copied.RecordIntent(model.DesiredStateDeleted)
	copied.IncrementGeneration()
	if err := s.UpdateSandbox(ctx, copied); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSandboxDeleteError(ctx, "project-1", "sandbox-1", "read-only file system", at); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSandbox(ctx, copied, store.WithGeneration(copied.Generation)); err != nil {
		t.Fatal(err)
	}
	got := getSandbox(t, s)
	if got.DeleteError == nil || *got.DeleteError != "read-only file system" {
		t.Fatalf("delete error = %v, want the recorded one kept over the stale copy", got.DeleteError)
	}
	if got.DeleteErrorAt == nil || !got.DeleteErrorAt.Equal(at) {
		t.Fatalf("delete error at = %v, want %v", got.DeleteErrorAt, at)
	}
}

func getSandbox(t *testing.T, s *store.Store) *model.Sandbox {
	t.Helper()
	sb, err := s.GetSandbox(context.Background(), "project-1", "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	return sb
}
