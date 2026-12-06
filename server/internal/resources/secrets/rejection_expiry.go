package secrets

import (
	"context"
	"time"

	"github.com/discobox-ai/discobox/server/internal/reconcile"
)

// The refusals' expiry (rejectionStaleAfter) runs as the reconcile resource
// RejectionExpiryResourceType: one row, armed by the sweep itself with
// RequeueAt for the next refusal due, and found by its scan when nothing
// armed it (the first after a start, or one recorded while none stood). A
// refusal is on its sandboxes' events (ADR 26-12-02-358 §1), which are
// followed with no console reading the listing, so it is cleared when it ages
// out, not when somebody next lists the refusals.

// RejectionExpiryResourceType is the reconcile resource of the refusals'
// expiry sweep.
const RejectionExpiryResourceType = "secretRejectionExpiry"

// RejectionExpiryID is the sweep's one ID.
const RejectionExpiryID = "all"

// RejectionExpiryReconciler clears every refusal nothing has seen within
// rejectionStaleAfter, then arms itself for the next.
type RejectionExpiryReconciler struct {
	service *Service
	now     func() time.Time
}

// NewRejectionExpiryReconciler returns the reconciler for
// RejectionExpiryResourceType.
func (s *Service) NewRejectionExpiryReconciler() *RejectionExpiryReconciler {
	return &RejectionExpiryReconciler{service: s, now: time.Now}
}

func (r *RejectionExpiryReconciler) Reconcile(ctx context.Context, _ string) (reconcile.Result, error) {
	st := r.service.store
	if err := st.ClearSecretRejectionsSeenBefore(ctx, r.now().Add(-rejectionStaleAfter)); err != nil {
		return reconcile.Result{}, err
	}
	oldest, err := st.OldestSecretRejectionSighting(ctx)
	if err != nil || oldest == nil {
		return reconcile.Result{}, err
	}
	return reconcile.RequeueAt(oldest.Add(rejectionStaleAfter)), nil
}

// ScanDirty finds the sweep when a refusal has aged out and nothing armed it.
func (r *RejectionExpiryReconciler) ScanDirty(ctx context.Context) ([]string, error) {
	oldest, err := r.service.store.OldestSecretRejectionSighting(ctx)
	if err != nil || oldest == nil || oldest.Add(rejectionStaleAfter).After(r.now()) {
		return nil, err
	}
	return []string{RejectionExpiryID}, nil
}
