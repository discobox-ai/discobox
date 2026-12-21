package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
)

// A running server's event prune gives the database file back the pages it
// freed, through the ReclaimFreePages the app was built with (ADR 26-12-21-349
// §4). Without it, only the next start would.
func TestTheAppGivesBackThePagesAnEventPruneFrees(t *testing.T) {
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	events := make([]model.SandboxEvent, 400)
	for i := range events {
		events[i] = model.SandboxEvent{
			Seq: int64(i + 1), ProjectID: "project-1", SandboxID: "sandbox-1", Type: model.SandboxEventDeleted,
			Data: model.RawJSON(`"` + strings.Repeat("x", 8000) + `"`), At: time.Now().Add(-48 * time.Hour),
		}
	}
	if err := db.Write.Create(&events).Error; err != nil {
		t.Fatal(err)
	}
	pragma := func(name string) int64 {
		t.Helper()
		var n int64
		if err := db.Write.Raw("PRAGMA " + name).Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := pragma("page_count")
	// The app's sweep looks for due events once a minute, so it is asked here.
	if err := reconcile.MarkTx(ctx, db.Write, sandboxes.SandboxEventPruneResourceType, sandboxes.SandboxEventPruneID); err != nil {
		t.Fatal(err)
	}

	opts := DefaultAppOptions()
	opts.AssetDir, opts.DataDir = t.TempDir(), t.TempDir()
	opts.ReclaimFreePages = db.ReclaimFreePages
	_, _, _, stop, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(stopCtx); err != nil {
			t.Errorf("stop app: %v", err)
		}
	})

	deadline := time.Now().Add(20 * time.Second)
	for {
		var left int64
		if err := db.Write.Model(&model.SandboxEvent{}).Where("sandbox_id = ?", "sandbox-1").Count(&left).Error; err != nil {
			t.Fatal(err)
		}
		pages, free := pragma("page_count"), pragma("freelist_count")
		if left == 0 && free == 0 && pages < before/2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d expired events left, and %d of %d pages free where there were %d; want none, none, and under half the pages", left, free, pages, before)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
