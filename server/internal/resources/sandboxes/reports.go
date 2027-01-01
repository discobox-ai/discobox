package sandboxes

import (
	"context"
	"log/slog"
	"time"

	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// SandboxReportsResourceType is the reconcile resource that passes over every
// sandbox's reports (store.SettleSandboxReports, ADR 26-12-31-025 §5). It is
// one row, marked when a server starts and armed again by each pass for the
// next, so one server at a time makes a pass.
const SandboxReportsResourceType = "sandboxReports"

// SandboxReportsID is the pass's one ID.
const SandboxReportsID = "all"

// sandboxReportsInterval is how long after a pass the next one runs.
const sandboxReportsInterval = time.Minute

// sandboxReportsReconciler makes the pass for as long as servers run this
// release: an older server can return at any time, and the pass is also what
// corrects a sandbox event that does not match its sandbox.
type sandboxReportsReconciler struct {
	store *store.Store
}

// Reconcile makes one pass. A pass that fails at one sandbox has handled the
// others, so the next pass keeps its time rather than backing off.
func (r *sandboxReportsReconciler) Reconcile(ctx context.Context, _ string) (reconcile.Result, error) {
	err := r.store.SettleSandboxReports(ctx)
	// An empty result without an error would delete the row, and nothing but a
	// server start makes it again.
	if ctx.Err() != nil {
		return reconcile.Result{}, ctx.Err()
	}
	if err != nil {
		slog.WarnContext(ctx, "pass over the sandboxes' reports; the next pass tries again", "error", err)
	}
	result := reconcile.RequeueAfter(sandboxReportsInterval)
	result.Failure = err
	return result, nil
}
