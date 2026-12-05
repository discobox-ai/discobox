package jobs

import (
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
)

func TestJobFromMarkStatus(t *testing.T) {
	worker := "node-1"
	boom := "boom"
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name  string
		mark  reconcile.DirtyResource
		want  string
		error string
	}{
		{name: "claimed", mark: reconcile.DirtyResource{ClaimedBy: &worker, NotBefore: past}, want: "running"},
		{name: "claimable", mark: reconcile.DirtyResource{NotBefore: past}, want: "pending"},
		{name: "reconciler timer is not a failure", mark: reconcile.DirtyResource{NotBefore: future}, want: "scheduled"},
		{name: "failure backoff carries the error", mark: reconcile.DirtyResource{NotBefore: future, Attempts: 2, LastError: &boom}, want: "backoff", error: "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.mark.ResourceType = "sandbox"
			tc.mark.ResourceID = "proj_1/sbx_1"
			job := jobFromMark(tc.mark)
			if job.Status != tc.want {
				t.Fatalf("status = %q, want %q", job.Status, tc.want)
			}
			got := ""
			if job.Error != nil {
				got = *job.Error
			}
			if got != tc.error {
				t.Fatalf("error = %q, want %q", got, tc.error)
			}
			if job.ResourceID != "sbx_1" || job.ID != "sandbox:proj_1:sbx_1" {
				t.Fatalf("id/resource = %q/%q", job.ID, job.ResourceID)
			}
		})
	}
}

// A sandbox's sentinel delivery is served with the project's jobs, so one its
// pool has not taken yet can be seen and forced; another project's is not.
func TestMarkInProjectServesSandboxSentinelMarks(t *testing.T) {
	for _, tc := range []struct {
		mark reconcile.DirtyResource
		want bool
	}{
		{reconcile.DirtyResource{ResourceType: sandboxes.SentinelsResourceType, ResourceID: "project-1/sb-1"}, true},
		{reconcile.DirtyResource{ResourceType: sandboxes.SentinelsResourceType, ResourceID: "project-2/sb-1"}, false},
		{reconcile.DirtyResource{ResourceType: sandboxes.SandboxResourceType, ResourceID: "project-1/sb-1"}, true},
		{reconcile.DirtyResource{ResourceType: "harnessConfig", ResourceID: "project-1/hc-1"}, false},
	} {
		if got := markInProject(tc.mark, "project-1", nil); got != tc.want {
			t.Fatalf("markInProject(%+v) = %v, want %v", tc.mark, got, tc.want)
		}
	}
}

// A job's createdAt is the engine's first mark, not its latest re-mark: a
// resource marked over and over while it stays unconverged keeps the age that
// says how long it has been waiting. updatedAt is the latest mark.
func TestJobTimesComeFromTheMark(t *testing.T) {
	created := time.Now().Add(-time.Hour)
	marked := time.Now()
	job := jobFromMark(reconcile.DirtyResource{
		ResourceType: sandboxes.SandboxResourceType,
		ResourceID:   "proj_1/sbx_1",
		CreatedAt:    created,
		MarkedAt:     marked,
	})
	if !job.CreatedAt.Equal(created) {
		t.Fatalf("createdAt = %v, want the first mark %v", job.CreatedAt, created)
	}
	if !job.UpdatedAt.Equal(marked) {
		t.Fatalf("updatedAt = %v, want the latest mark %v", job.UpdatedAt, marked)
	}
}
