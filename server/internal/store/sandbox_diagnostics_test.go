package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

var diagnosticEpoch = time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

// diagnosticAt is a snapshot of sandbox-1 taken a number of minutes in.
func diagnosticAt(minutes int, first bool) *model.SandboxDiagnostic {
	at := diagnosticEpoch.Add(time.Duration(minutes) * time.Minute)
	return &model.SandboxDiagnostic{
		ID: sandboxdiagnostic.NewID(at), ProjectID: "project-1", SandboxID: "sandbox-1", PoolID: "pool-1",
		OperationID: "op", Operation: "start", Outcome: sandboxdiagnostic.OutcomeFailed,
		At: at, ReceivedAt: at.Add(time.Second), First: first, Document: fmt.Appendf(nil, `{"minute":%d}`, minutes),
	}
}

func recordDiagnostic(t *testing.T, s *store.Store, diagnostic *model.SandboxDiagnostic) bool {
	t.Helper()
	recorded, err := s.RecordSandboxDiagnostic(context.Background(), diagnostic)
	if err != nil {
		t.Fatalf("record diagnostic: %v", err)
	}
	return recorded
}

func heldDiagnostics(t *testing.T, s *store.Store) []string {
	t.Helper()
	held, err := s.ListSandboxDiagnostics(context.Background(), "project-1", "sandbox-1")
	if err != nil {
		t.Fatalf("list diagnostics: %v", err)
	}
	ids := make([]string, 0, len(held))
	for _, diagnostic := range held {
		if diagnostic.Document != nil {
			t.Fatal("the listing carries documents")
		}
		ids = append(ids, diagnostic.ID)
	}
	return ids
}

// A run of failures cannot push out the snapshot of what began it: a sandbox
// keeps its newest 5, and its newest first (ADR 26-12-12-243 §2).
func TestSandboxDiagnosticsKeepTheNewestAndTheFirstOfTheRun(t *testing.T) {
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	inventoryTestSandbox(t, s, "sandbox-1")

	earlierRun := diagnosticAt(0, true)
	first := diagnosticAt(1, true)
	recordDiagnostic(t, s, earlierRun)
	recordDiagnostic(t, s, first)
	want := []string{first.ID}
	for minute := 2; minute < 12; minute++ {
		diagnostic := diagnosticAt(minute, false)
		recordDiagnostic(t, s, diagnostic)
		if minute >= 7 {
			want = append(want, diagnostic.ID)
		}
	}
	slices.Reverse(want)
	if got := heldDiagnostics(t, s); !slices.Equal(got, want) {
		t.Fatalf("held = %v, want the newest five and the run's first %v", got, want)
	}
}

// The sandbox refers to its latest snapshot, a move of the reference is an
// event, and neither a retry nor a late arrival turns it back.
func TestLastDiagnosticOnlyMovesForwardAndIsAnEvent(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	inventoryTestSandbox(t, s, "sandbox-1")
	copied, err := s.GetSandbox(ctx, "project-1", "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	seq := func() int64 {
		events := sandboxEvents(t, s, 0)
		return events[len(events)-1].Seq
	}
	created := seq()

	latest := diagnosticAt(5, true)
	if !recordDiagnostic(t, s, latest) {
		t.Fatal("a new snapshot was not reported as new")
	}
	events := sandboxEvents(t, s, created)
	if len(events) != 1 || events[0].Type != model.SandboxEventUpdated {
		t.Fatalf("events = %+v, want one update", events)
	}
	if got := eventData(t, events[0]).LastDiagnostic; got == nil || *got != latest.Reference() {
		t.Fatalf("event lastDiagnostic = %+v, want %+v", got, latest.Reference())
	}
	before := seq()
	if recordDiagnostic(t, s, latest) {
		t.Fatal("a snapshot already held was reported as new")
	}
	recordDiagnostic(t, s, diagnosticAt(3, false))
	// A whole-row save of a copy read before the snapshot leaves it.
	description := "changed"
	copied.Description = &description
	if err := s.UpdateSandbox(ctx, copied); err != nil {
		t.Fatal(err)
	}
	box, err := s.GetSandbox(ctx, "project-1", "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	if box.LastDiagnostic == nil || box.LastDiagnostic.ID != latest.ID {
		t.Fatalf("last diagnostic = %+v, want %s", box.LastDiagnostic, latest.ID)
	}
	for _, event := range sandboxEvents(t, s, before) {
		if got := eventData(t, event).LastDiagnostic; got == nil || got.ID != latest.ID {
			t.Fatalf("a later event says lastDiagnostic %+v", got)
		}
	}
}

// A pool whose clock runs ahead cannot sort its snapshot after later ones.
func TestADiagnosticIsNoLaterThanItsReceipt(t *testing.T) {
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	inventoryTestSandbox(t, s, "sandbox-1")
	ahead := diagnosticAt(0, true)
	ahead.At = ahead.ReceivedAt.Add(24 * time.Hour)
	recordDiagnostic(t, s, ahead)
	later := diagnosticAt(10, false)
	recordDiagnostic(t, s, later)
	if got := heldDiagnostics(t, s); !slices.Equal(got, []string{later.ID, ahead.ID}) {
		t.Fatalf("held = %v, want the later snapshot first", got)
	}
}

func TestSandboxDiagnosticIsSealedAndBoundToItsSandbox(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, true)
	createTestPool(t, s, "project-1", "pool-1")
	createTestPool(t, s, "project-1", "pool-2")
	inventoryTestSandbox(t, s, "sandbox-1")
	inventoryTestSandbox(t, s, "sandbox-2")
	diagnostic := diagnosticAt(0, true)
	diagnostic.Document = []byte(`{"guest":{"journal":"TOKEN=hunter2"}}`)
	recordDiagnostic(t, s, diagnostic)

	var row model.SandboxDiagnostic
	if err := db.Read.WithContext(ctx).Where("id = ?", diagnostic.ID).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if !encryption.Sealed(row.Document) || bytes.Contains(row.Document, []byte("hunter2")) {
		t.Fatalf("stored document is not sealed: %q", row.Document)
	}
	got, err := s.GetSandboxDiagnostic(ctx, "project-1", "sandbox-1", diagnostic.ID)
	if err != nil || !bytes.Equal(got.Document, diagnostic.Document) {
		t.Fatalf("get = %q, %v; want the document opened", got.Document, err)
	}
	for _, other := range [][2]string{{"project-1", "sandbox-2"}, {"project-2", "sandbox-1"}} {
		if _, err := s.GetSandboxDiagnostic(ctx, other[0], other[1], diagnostic.ID); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("read through %v: %v, want ErrNotFound", other, err)
		}
	}
	// Another sandbox cannot take the ID, and another pool cannot write.
	taken := *diagnostic
	taken.SandboxID = "sandbox-2"
	if _, err := s.RecordSandboxDiagnostic(ctx, &taken); !errors.Is(err, store.ErrDiagnosticTaken) {
		t.Errorf("another sandbox's snapshot under the ID: %v, want ErrDiagnosticTaken", err)
	}
	elsewhere := diagnosticAt(1, false)
	elsewhere.PoolID = "pool-2"
	if _, err := s.RecordSandboxDiagnostic(ctx, elsewhere); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("from a pool that does not host it: %v, want ErrNotFound", err)
	}
}

// Deleting a sandbox deletes its snapshots by the foreign key alone.
func TestDeletingASandboxDeletesItsDiagnostics(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	inventoryTestSandbox(t, s, "sandbox-1")
	recordDiagnostic(t, s, diagnosticAt(0, true))
	if err := s.DeleteSandbox(ctx, "project-1", "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	var remaining int64
	if err := db.Read.WithContext(ctx).Model(&model.SandboxDiagnostic{}).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("%d snapshots outlived their sandbox (%v)", remaining, err)
	}
	if _, err := s.RecordSandboxDiagnostic(ctx, diagnosticAt(1, false)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("record after the delete: %v, want ErrNotFound", err)
	}
}

// Snapshots, whole-row saves and a delete of one sandbox run at once without
// a deadlock, and no snapshot outlives the sandbox (ADR 26-12-12-243 §2).
func TestDiagnosticsDoNotDeadlockWithSandboxWritesOnPostgres(t *testing.T) {
	ctx := context.Background()
	s, admin, schema := newPostgresTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	inventoryTestSandbox(t, s, "sandbox-1")
	var wait sync.WaitGroup
	failures := make(chan error, 200)
	for worker := range 4 {
		wait.Go(func() {
			for i := range 25 {
				if _, err := s.RecordSandboxDiagnostic(ctx, diagnosticAt(worker*100+i, false)); err != nil {
					failures <- err
				}
			}
		})
		wait.Go(func() {
			for i := range 25 {
				box, err := s.GetSandbox(ctx, "project-1", "sandbox-1")
				if err == nil {
					description := fmt.Sprintf("%d-%d", worker, i)
					box.Description = &description
					err = s.UpdateSandbox(ctx, box)
				}
				if err != nil {
					failures <- err
				}
			}
		})
	}
	wait.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	if got := heldDiagnostics(t, s); len(got) != 5 {
		t.Fatalf("held %d snapshots, want 5", len(got))
	}
	wait.Go(func() {
		for i := range 25 {
			if _, err := s.RecordSandboxDiagnostic(ctx, diagnosticAt(1000+i, false)); err != nil && !errors.Is(err, store.ErrNotFound) {
				t.Error(err)
			}
		}
	})
	if err := s.DeleteSandbox(ctx, "project-1", "sandbox-1"); err != nil {
		t.Error(err)
	}
	wait.Wait()
	var remaining int64
	if err := admin.Write.Raw("SELECT count(*) FROM " + schema + ".sandbox_diagnostics").Scan(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("%d snapshots outlived their sandbox (%v)", remaining, err)
	}
}
