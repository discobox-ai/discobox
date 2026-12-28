package store_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Protection is written by its own setter alone, which records an event when
// it changes and nothing when it does not, and a whole-row save of a copy
// read before it never puts the old value back (ADR 26-12-21-993 §§1, 5).
func TestSetSandboxProtected(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	sandbox.DesiredState = model.DesiredStatePresent
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	stale, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	cursor := sandboxEvents(t, s, 0)[0].Seq

	if err := s.SetSandboxProtected(ctx, "project-1", sandbox.ID, true); err != nil {
		t.Fatalf("protect: %v", err)
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 1 || !eventData(t, events[0]).Protected {
		t.Fatalf("after protect: %+v, want one event that reports it protected", events)
	}
	cursor = events[0].Seq
	if err := s.SetSandboxProtected(ctx, "project-1", sandbox.ID, true); err != nil {
		t.Fatalf("protect again: %v", err)
	}
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("protecting a protected sandbox recorded %+v", got)
	}

	// A reconcile's copy, read before the protect, saved whole.
	stale.ObservedGeneration++
	if err := s.UpdateSandbox(ctx, stale); err != nil {
		t.Fatalf("save stale copy: %v", err)
	}
	got, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.Protected {
		t.Fatal("a whole-row save of a copy read before the protect cleared it")
	}

	if err := s.SetSandboxProtected(ctx, "project-1", sandbox.ID, false); err != nil {
		t.Fatalf("clear: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).Protected {
		t.Fatalf("after clear: %+v, want one event that reports it unprotected", events)
	}

	if err := s.SetSandboxProtected(ctx, "project-1", "sandbox-none", true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("protect a missing sandbox: %v, want not found", err)
	}
}

// An archived sandbox, or one being deleted, cannot be protected: a protected
// sandbox is never archived, so the retention purge never reaches one
// (ADR 26-12-21-993 §2). Clearing is never refused here.
func TestSetSandboxProtectedRefusesAnArchivedOrDeletingSandbox(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	for _, desired := range []string{model.DesiredStateArchived, model.DesiredStateDeleted} {
		sandbox := &model.Sandbox{ID: "sandbox-" + desired, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: desired}
		sandbox.DesiredState = desired
		if err := s.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create: %v", err)
		}
		var status apperrors.StatusError
		if err := s.SetSandboxProtected(ctx, "project-1", sandbox.ID, true); !errors.As(err, &status) || status.Status != http.StatusConflict {
			t.Fatalf("protect a %s sandbox: %v, want a 409", desired, err)
		}
		if err := s.SetSandboxProtected(ctx, "project-1", sandbox.ID, false); err != nil {
			t.Fatalf("clear a %s sandbox: %v", desired, err)
		}
	}
}
