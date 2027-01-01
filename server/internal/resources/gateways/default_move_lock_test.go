package gateways

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// engineMarks marks as the sandboxes service does, in the change's
// transaction. It runs onMark first, when it is set.
type engineMarks struct {
	engine *reconcile.Engine
	onMark func()
}

func (m *engineMarks) MarkProxyPolicyChangedTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, poolID, harnessConfigID string) error {
	if m.onMark != nil {
		m.onMark()
	}
	ids, err := txStore.ListPresentSandboxIDs(ctx, projectID, poolID, harnessConfigID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := m.engine.MarkDirtyTx(ctx, txDB, "sandboxProxyPolicy", projectID+"/"+id); err != nil {
			return err
		}
	}
	return nil
}

// A default project move holds the project while the configuration file's
// gateways mark the proxy policy of its sandboxes. A state report that brings
// one of them up marks the same proxy policy and records an event. The report
// must not wait for the project once it has written its mark, or the two
// deadlock on PostgreSQL (40P01).
func TestADefaultProjectMoveAndAStateReportDoNotDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dsn := os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DISCOBOX_TEST_POSTGRES_DSN for real row-lock races")
	}
	admin, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("default_move_%d", time.Now().UnixNano())
	if err := admin.Write.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Write.Exec("DROP SCHEMA " + schema + " CASCADE") })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := database.New(database.Config{DSN: dsn + sep + "search_path=" + schema})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.Project{ID: "project-2", OwnerUserID: "user-1", Name: "Other"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Name: "provider", Type: "docker"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{ProviderInstanceID: "provider-1", Name: "pool"}},
	} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	s := store.New(db.Write, db.Read)
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "box"}); err != nil {
		t.Fatal(err)
	}
	engine, err := reconcile.New(db.Write, reconcile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	marks := &engineMarks{engine: engine}
	svc := NewService(s, marks, Configured{}, "user-1")
	// project-1 is the default and has the default entry's gateway. Moving
	// the default to project-2 takes the gateway from project-1.
	configure(t, svc, Configured{Default: []gateway.Route{route("anthropic", "https://api.anthropic.com/v1", "https://gateway.example.com/anthropic")}})
	apply(t, svc)

	reported := make(chan error, 1)
	report := func() {
		reported <- s.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
			changed, err := txStore.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
				PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
				Reports: []store.SandboxStateReport{{SandboxID: "sb-1", State: model.SandboxRuntimeStateRunning}},
			})
			if err != nil {
				return err
			}
			if len(changed) != 1 {
				return fmt.Errorf("the report changed %d sandboxes, want 1", len(changed))
			}
			return engine.MarkDirtyDriftTx(ctx, tx, "sandboxProxyPolicy", "project-1/sb-1")
		})
	}
	// The move holds the project here and has marked nothing yet. The whole
	// report runs now: it commits, or is seen waiting for the move.
	var once sync.Once
	marks.onMark = func() {
		once.Do(func() {
			go report()
			for {
				select {
				case err := <-reported:
					reported <- err
					return
				case <-ctx.Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
				var waiting int64
				if err := admin.Write.WithContext(ctx).Raw(`SELECT count(*) FROM pg_stat_activity a
					WHERE a.wait_event_type = 'Lock' AND EXISTS (
						SELECT 1 FROM pg_locks l
						JOIN pg_class c ON c.oid = l.relation
						JOIN pg_namespace n ON n.oid = c.relnamespace
						WHERE l.pid = a.pid AND l.granted AND n.nspname = ?)`, schema).Scan(&waiting).Error; err != nil {
					t.Error(err)
					return
				}
				if waiting > 0 {
					return
				}
			}
		})
	}
	if err := s.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if _, err := txStore.SetDefaultProjectForUser(ctx, "user-1", "project-2", nil); err != nil {
			return err
		}
		return svc.ApplyConfiguredGatewaysTx(ctx, txStore, txDB)
	}); err != nil {
		t.Errorf("move: %v", err)
	}
	once.Do(func() {
		reported <- errors.New("the move marked no sandbox's proxy policy")
	})
	if err := <-reported; err != nil {
		t.Errorf("report: %v", err)
	}
}
