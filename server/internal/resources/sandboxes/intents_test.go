package sandboxes

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/discobox-ai/discobox/pkg/requestprogress"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// The dirty mark wakes the engine on commit, so by the time recordSandboxIntent
// returns the engine may already have converged a delete and dropped the row.
// The intent was accepted all the same, and a purge whose row the engine
// removed first has done what it was asked: it is not a 404 (issue #204).
func TestPurgeSandboxSucceedsWhenTheEngineRemovesTheRowFirst(t *testing.T) {
	ctx, svc, st, db := createIntentFixture(t)
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	removeOnFirstReadAfterCommit(ctx, t, db, st, sandbox)

	if err := svc.PurgeSandbox(ctx, sandbox.ProjectID, sandbox.ID); err != nil {
		t.Fatalf("purge sandbox: %v, want success for a purge the engine finished first", err)
	}
	if _, err := st.GetSandbox(ctx, sandbox.ProjectID, sandbox.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get purged sandbox = %v, want not found", err)
	}
}

// removeOnFirstReadAfterCommit deletes the sandbox's row just before the first
// read of it made outside a transaction once its delete intent has committed,
// the earliest moment that the engine's reconcile could have finished. It makes the
// interleaving certain instead of depending on how busy the machine is.
func removeOnFirstReadAfterCommit(ctx context.Context, t *testing.T, db *database.DB, st *store.Store, sandbox *model.Sandbox) {
	t.Helper()
	var armed atomic.Bool
	armed.Store(true)
	remove := func(tx *gorm.DB) {
		if tx.Statement.Table != "sandboxes" {
			return
		}
		if _, inTransaction := tx.Statement.ConnPool.(gorm.TxCommitter); inTransaction {
			return
		}
		// On the connection itself, so that this read does not call back.
		var desired string
		if err := tx.Statement.ConnPool.QueryRowContext(ctx, "SELECT desired_state FROM sandboxes WHERE id = '"+sandbox.ID+"'").Scan(&desired); err != nil || desired != model.DesiredStateDeleted {
			return
		}
		if !armed.CompareAndSwap(true, false) {
			return
		}
		if err := st.DeleteSandbox(ctx, sandbox.ProjectID, sandbox.ID); err != nil {
			_ = tx.AddError(err)
		}
	}
	conns := []*gorm.DB{db.Write}
	if db.Read.Config != db.Write.Config {
		conns = append(conns, db.Read)
	}
	for _, conn := range conns {
		if err := conn.Callback().Query().Before("gorm:query").Register("test:remove_sandbox_first", remove); err != nil {
			t.Fatalf("register query callback: %v", err)
		}
	}
}

// An archive does not take back a delete still converging — a purge that
// failed and retries, or the retention's — whoever asks for it: it is accepted
// and records nothing, so a discobox archiving one it created may not keep a
// sandbox past a person's purge (ADR 26-11-03-724 §1). Any other intent over
// the delete is refused.
func TestNoIntentTakesBackASandboxBeingDeleted(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	sandbox.DesiredState = model.DesiredStateDeleted
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	if _, err := svc.DeleteSandbox(ctx, sandbox.ProjectID, sandbox.ID); err != nil {
		t.Fatalf("archive of a sandbox being deleted = %v, want it accepted", err)
	}
	_, err := svc.recordSandboxIntent(ctx, sandbox.ProjectID, sandbox.ID, model.DesiredStatePresent, false, "")
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusConflict {
		t.Fatalf("present over a sandbox being deleted = %v, want 409", err)
	}
	stored, err := st.GetSandbox(ctx, sandbox.ProjectID, sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if stored.DesiredState != model.DesiredStateDeleted || stored.Generation != sandbox.Generation {
		t.Fatalf("desired state = %s at generation %d, want the delete left as it was at %d", stored.DesiredState, stored.Generation, sandbox.Generation)
	}
}

// The API takes a unique prefix of a sandbox's ID. An intent recorded by one
// marks the sandbox's own ID dirty.
func TestAnIntentTakesAUniquePrefixOfTheID(t *testing.T) {
	ctx, svc, st, db := createIntentFixture(t)
	sandbox := &model.Sandbox{ID: "sb-first", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "first", PoolID: "pool-1"}
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteSandbox(ctx, "project-1", "sb-fi"); err != nil {
		t.Fatal(err)
	}
	if err := svc.UnarchiveSandbox(ctx, "project-1", "sb-fi"); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetSandbox(ctx, "project-1", "sb-first")
	if err != nil || stored.DesiredState != model.DesiredStatePresent || stored.Generation != sandbox.Generation+2 {
		t.Fatalf("sandbox = %+v, %v; want it present after two intents", stored, err)
	}
	var marked []string
	if err := db.Write.Table("reconcile_dirty").Where("resource_type = ?", SandboxResourceType).Pluck("resource_id", &marked).Error; err != nil {
		t.Fatal(err)
	}
	if len(marked) != 1 || marked[0] != SandboxDirtyID("project-1", "sb-first") {
		t.Fatalf("marked %q, want the sandbox's own ID alone", marked)
	}
}

// A sandbox can be archived as soon as it is created, when the read replica
// does not have it yet.
func TestAnIntentDoesNotWaitForTheReadReplica(t *testing.T) {
	ctx, svc, _, db := createIntentFixture(t)
	replica, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replica.Close() })
	if err := replica.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	svc.store = store.New(db.Write, replica.Read, store.WithCurrentRead(db.Write))
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	if err := svc.store.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteSandbox(ctx, "project-1", "sb-1"); err != nil {
		t.Fatalf("archive = %v, want it accepted", err)
	}
}

// A purge's removal is reported as a phase for as long as it runs, as a
// repair's rebuild is, and ended before the purge answers.
func TestPurgeReportsItsRemovalAsAPhase(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	var reports []string
	ctx = requestprogress.WithReporter(ctx, func(text string) { reports = append(reports, text) })
	_ = svc.PurgeSandbox(ctx, sandbox.ProjectID, sandbox.ID)
	if !slices.Equal(reports, []string{"removing sb-1", ""}) {
		t.Fatalf("progress = %q, want the removal reported, then ended", reports)
	}
}
