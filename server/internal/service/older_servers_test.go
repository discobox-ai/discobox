package service

import (
	"context"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// While a server from before the store's lock order is live, the store writes
// a sandbox's latest event where that server reads it.
func TestTheStoreLearnsOfAnOlderServer(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Name: "provider", Type: "docker"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{ProviderInstanceID: "provider-1", Name: "pool"}},
	} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	join := func(id string, level int) *cluster.Member {
		t.Helper()
		member, err := cluster.Join(ctx, db.Write, cluster.Options{ID: id, Level: level})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(member.Leave)
		return member
	}
	s := &Service{store: store.New(db.Write, db.Read), options: Options{Cluster: join("current", model.ServerLevel)}}
	column := func(sandboxID string) int64 {
		t.Helper()
		if err := s.checkOlderServers(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.store.CreateSandbox(ctx, &model.Sandbox{ID: sandboxID, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: sandboxID}); err != nil {
			t.Fatal(err)
		}
		var seq int64
		if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", sandboxID).Select("event_seq").Scan(&seq).Error; err != nil {
			t.Fatal(err)
		}
		return seq
	}
	if seq := column("alone"); seq != 0 {
		t.Errorf("with no older server the sandbox's row has event %d, want none", seq)
	}
	older := join("older", model.ServerLevelLockOrder-1)
	if seq := column("beside"); seq != 2 {
		t.Errorf("beside an older server the sandbox's row has event %d, want 2", seq)
	}
	older.Leave()
	if seq := column("after"); seq != 0 {
		t.Errorf("once it left, the sandbox's row has event %d, want none", seq)
	}
}
