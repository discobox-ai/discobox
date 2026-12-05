package sandboxes

import (
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// An archive answers with the retention that applies and when it purges the
// sandbox, resolved by the rule the reconciler purges by (#1549): the server
// default where the project set none, the project's own where it did.
func TestDeleteSandboxAnswersTheRetentionAndThePurgeTime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project time.Duration
		want    time.Duration
	}{
		{name: "server default", want: 2 * time.Hour},
		{name: "project setting", project: 48 * time.Hour, want: 48 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, svc, st, _ := createIntentFixture(t)
			svc.SetArchiveRetention(2 * time.Hour)
			if tc.project > 0 {
				project, err := st.GetProject(ctx, "project-1")
				if err != nil {
					t.Fatalf("get project: %v", err)
				}
				project.ArchiveRetentionSeconds = int64(tc.project / time.Second)
				if err := st.UpsertProject(ctx, project); err != nil {
					t.Fatalf("set project retention: %v", err)
				}
			}
			sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
			if err := st.CreateSandbox(ctx, sandbox); err != nil {
				t.Fatalf("create sandbox: %v", err)
			}

			before := time.Now()
			archive, err := svc.DeleteSandbox(ctx, sandbox.ProjectID, sandbox.ID)
			after := time.Now()
			if err != nil {
				t.Fatalf("archive sandbox: %v", err)
			}
			if archive.Retention != tc.want {
				t.Fatalf("retention = %s, want %s", archive.Retention, tc.want)
			}
			// The archive has not completed, so its retention counts from no
			// earlier than now.
			if archive.PurgeAt.Before(before.Add(tc.want)) || archive.PurgeAt.After(after.Add(tc.want)) {
				t.Fatalf("purge at = %s, want %s from now", archive.PurgeAt, tc.want)
			}
		})
	}
}

// Archiving an archived sandbox again does not extend its deadline
// (archiveDeadline), so the answer is the deadline it already had.
func TestDeleteSandboxAnswersAnArchivedSandboxsOwnDeadline(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	archivedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	sandbox.DesiredState = model.DesiredStateArchived
	sandbox.State = model.SandboxStateArchived
	sandbox.StateChangedAt = archivedAt
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	archive, err := svc.DeleteSandbox(ctx, sandbox.ProjectID, sandbox.ID)
	if err != nil {
		t.Fatalf("archive sandbox: %v", err)
	}
	if want := archivedAt.Add(DefaultArchiveRetention); !archive.PurgeAt.Equal(want) {
		t.Fatalf("purge at = %s, want %s: the deadline it was archived with", archive.PurgeAt, want)
	}
}

// A sandbox already being purged has no purge time to wait for: the archive is
// accepted and records nothing (TestNoIntentTakesBackASandboxBeingDeleted).
func TestDeleteSandboxAnswersNoPurgeTimeWhileBeingPurged(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	sandbox.DesiredState = model.DesiredStateDeleted
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	archive, err := svc.DeleteSandbox(ctx, sandbox.ProjectID, sandbox.ID)
	if err != nil {
		t.Fatalf("archive sandbox being purged: %v", err)
	}
	if !archive.PurgeAt.IsZero() {
		t.Fatalf("purge at = %s, want none for a sandbox already being purged", archive.PurgeAt)
	}
	if archive.Retention != DefaultArchiveRetention {
		t.Fatalf("retention = %s, want %s", archive.Retention, DefaultArchiveRetention)
	}
}
