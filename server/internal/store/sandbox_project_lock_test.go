package store_test

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A report that records an event writes its sandbox's row twice, and on the
// second write PostgreSQL checks the row's project again (FOR KEY SHARE on the
// project). A writer that takes the project's row and then the sandbox's must
// not block that check: it is waiting for the report's sandbox row, so the two
// would deadlock (40P01).
func TestAReportThatRecordsAnEventDoesNotDeadlockWithAProjectLock(t *testing.T) {
	const project, box = "project-1", "sandbox-1"
	for name, write := range map[string]func(context.Context, *store.Store) error{
		"delete": func(ctx context.Context, s *store.Store) error {
			return s.DeleteSandbox(ctx, project, box)
		},
		"close open requests": func(ctx context.Context, s *store.Store) error {
			return s.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
				return txStore.DenySandboxOpenRequestsTx(tx, project, box)
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, admin, schema := newPostgresTestStore(t)
			createTestPool(t, s, project, "pool-1")
			if err := s.CreateSandbox(ctx, &model.Sandbox{ID: box, ProjectID: project, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
				t.Fatal(err)
			}
			// A program's state is reported only for a running sandbox.
			if _, err := s.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
				PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
				Reports: []store.SandboxStateReport{{SandboxID: box, State: model.SandboxRuntimeStateRunning}},
			}); err != nil {
				t.Fatal(err)
			}
			written := make(chan error, 1)
			now := time.Now().UTC()
			// The event is recorded as this transaction commits, after the
			// other writer holds the project and waits for the sandbox.
			reportErr := s.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
				if err := txStore.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
					ProjectID: project, SandboxID: box, Status: agentStatusWithProgram("working", "", ""), ObservedAt: now, ProbeAt: now,
				}); err != nil {
					return err
				}
				go func() { written <- write(ctx, s) }()
				waitForLockWaiters(ctx, t, admin, schema, 1, written)
				return nil
			})
			if reportErr != nil {
				t.Errorf("report: %v", reportErr)
			}
			if err := <-written; err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
}
