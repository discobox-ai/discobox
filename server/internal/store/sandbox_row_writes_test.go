package store_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/gormdb"
)

// A write to a sandbox's state writes the pages of what changed, not the
// skills it was created with: skills are fixed at create, and a sandbox's
// state and agent status are written many times a minute. On SQLite a row's
// payload is rewritten whole, overflow chain included, whenever its size
// changes, so skills stored in the sandboxes row are rewritten by every one of
// those writes. Counted here as the WAL frames one agent-status report
// appends, against a sandbox carrying skills of a typical size (~180 KB).
func TestSandboxStateWritesDoNotRewriteItsSkills(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "docker", Name: "Docker"}
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		provider,
		&model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: provider.ID}},
	} {
		if err := db.Write.WithContext(ctx).Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	st := store.New(db.Write, db.Read)

	skills := sandboxconfig.Skills{}
	for i := range 12 {
		body := make([]byte, 7500) // hex-encoded: 15 KB a skill, ~180 KB in all
		_, _ = rand.Read(body)
		skills[fmt.Sprintf("skill-%02d", i)] = sandboxconfig.Skill{Skill: "# skill\n" + hex.EncodeToString(body)}
	}
	if err := st.CreateSandbox(ctx, &model.Sandbox{
		ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "skilled",
		SandboxManifest: model.SandboxManifest{Skills: skills},
	}); err != nil {
		t.Fatal(err)
	}

	walFrames := func(mode string) int {
		t.Helper()
		var r struct{ Busy, Log, Checkpointed int }
		if err := db.Write.WithContext(ctx).Raw("PRAGMA wal_checkpoint("+mode+")").Row().Scan(&r.Busy, &r.Log, &r.Checkpointed); err != nil {
			t.Fatal(err)
		}
		return r.Log
	}
	walFrames("TRUNCATE")

	now := time.Now().UTC()
	status := model.RawJSON(`{"program":{"state":"working","kind":"claude"},"note":"a longer status than none"}`)
	if err := st.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: "sb-1", Status: status, ObservedAt: now, LastActiveAt: &now}); err != nil {
		t.Fatal(err)
	}

	// The row's own page, its index pages and the event the report records:
	// a handful, however large the skills.
	if frames := walFrames("PASSIVE"); frames > 8 {
		t.Fatalf("one agent-status report wrote %d pages; want at most 8 — the sandbox's skills were rewritten with it", frames)
	}
}
