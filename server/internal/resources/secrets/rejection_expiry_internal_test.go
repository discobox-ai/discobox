package secrets

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// The expiry sweep clears a refusal nothing has seen within
// rejectionStaleAfter, with no listing read, and arms itself for the next;
// its scan finds it only once one is due.
func TestRejectionExpirySweepsWhatAgedOut(t *testing.T) {
	ctx := context.Background()
	svc, st := newInternalFixture(t)
	for _, secretID := range []string{"secret-old", "secret-new"} {
		if err := st.RecordSecretRejection(ctx, &model.SecretRejection{ProjectID: "project-1", SecretID: secretID, Host: "api.example.com", Reason: model.SecretRejectionReasonUnrefreshable}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	standing, err := st.ListSecretRejections(ctx, "project-1")
	if err != nil || len(standing) != 2 {
		t.Fatalf("standing = %v, %v", standing, err)
	}
	newest := standing[0].LastSeenAt
	for _, rejection := range standing {
		if rejection.LastSeenAt.After(newest) {
			newest = rejection.LastSeenAt
		}
	}

	sweep := svc.NewRejectionExpiryReconciler()
	sweep.now = func() time.Time { return time.Now().Add(rejectionStaleAfter / 2) }
	if ids, err := sweep.ScanDirty(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("scan before any is due = %v, %v", ids, err)
	}
	// Due for the older, not the newer.
	sweep.now = func() time.Time { return newest.Add(rejectionStaleAfter - time.Millisecond) }
	if ids, err := sweep.ScanDirty(ctx); err != nil || len(ids) != 1 || ids[0] != RejectionExpiryID {
		t.Fatalf("scan with one due = %v, %v", ids, err)
	}
	result, err := sweep.Reconcile(ctx, RejectionExpiryID)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	left, err := st.ListSecretRejections(ctx, "project-1")
	if err != nil || len(left) != 1 || left[0].SecretID != "secret-new" {
		t.Fatalf("left = %v, %v; want the newer alone", left, err)
	}
	if !result.RequeueAt.Equal(left[0].LastSeenAt.Add(rejectionStaleAfter)) {
		t.Fatalf("requeue at %v, want when the newer ages out", result.RequeueAt)
	}
}
