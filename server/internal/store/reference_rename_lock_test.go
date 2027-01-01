package store_test

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A report that records an event writes its sandbox's row twice. On the second
// write PostgreSQL checks the row's pool and harness config again (FOR KEY
// SHARE on each). A rename locks the pool or harness config and then waits for
// its sandboxes, so it must not block that check, or the two deadlock (40P01).
func TestAReportThatRecordsAnEventDoesNotDeadlockWithAReferenceRename(t *testing.T) {
	const project, box = "project-1", "sandbox-1"
	for name, rename := range map[string]func(context.Context, *store.Store) error{
		"pool": func(ctx context.Context, s *store.Store) error {
			pool, err := s.GetPool(ctx, project, "pool-1")
			if err != nil {
				return err
			}
			pool.Name = "Renamed"
			return s.UpdatePool(ctx, pool)
		},
		"harness config": func(ctx context.Context, s *store.Store) error {
			config, err := s.GetHarnessConfig(ctx, project, "config-1")
			if err != nil {
				return err
			}
			config.Name = "Renamed"
			return s.UpdateHarnessConfig(ctx, config)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, admin, schema := newPostgresTestStore(t)
			createTestPool(t, s, project, "pool-1")
			config := &model.HarnessConfig{ID: "config-1", ProjectID: project, Slug: "shell", Name: "Shell"}
			if err := s.CreateHarnessConfig(ctx, config); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateSandbox(ctx, &model.Sandbox{ID: box, ProjectID: project, PoolID: "pool-1", HarnessConfigID: &config.ID, CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
				t.Fatal(err)
			}
			// A program's state is reported only for a running sandbox.
			if _, err := s.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
				PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
				Reports: []store.SandboxStateReport{{SandboxID: box, State: model.SandboxRuntimeStateRunning}},
			}); err != nil {
				t.Fatal(err)
			}
			renamed := make(chan error, 1)
			now := time.Now().UTC()
			// The event is recorded as this transaction commits, after the
			// rename holds its reference and waits for the sandbox.
			reportErr := s.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
				if err := txStore.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
					ProjectID: project, SandboxID: box, Status: agentStatusWithProgram("working", "", ""), ObservedAt: now, ProbeAt: now,
				}); err != nil {
					return err
				}
				go func() { renamed <- rename(ctx, s) }()
				waitForLockWaiters(ctx, t, admin, schema, 1, renamed)
				return nil
			})
			if reportErr != nil {
				t.Errorf("report: %v", reportErr)
			}
			if err := <-renamed; err != nil {
				t.Errorf("rename: %v", err)
			}
			// The rename reaches the sandbox's latest event.
			events := sandboxEvents(t, s, 0)
			data := eventData(t, events[len(events)-1])
			got := ""
			if name == "pool" && data.Pool != nil {
				got = data.Pool.Name
			} else if data.HarnessConfig != nil {
				got = data.HarnessConfig.Name
			}
			if got != "Renamed" {
				t.Errorf("latest event names the %s %q, want %q", name, got, "Renamed")
			}
		})
	}
}
