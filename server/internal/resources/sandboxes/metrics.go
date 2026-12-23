package sandboxes

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// How a sandbox's first create settled, as the provisioning metric's outcome.
const (
	provisionReady  = "ready"
	provisionFailed = "failed"
)

// newProvisionDuration takes the global meter provider as it is now. With
// none installed it records nothing. Reconcilers share the instrument: the
// SDK answers the same one for the same name.
func newProvisionDuration() metric.Float64Histogram {
	duration, err := otel.Meter("github.com/discobox-ai/discobox/server/internal/resources/sandboxes").Float64Histogram(
		"discobox.sandbox.provision.duration",
		metric.WithUnit("s"),
		metric.WithDescription("From a sandbox's creation until it is first ready, or its first create settles failed."),
		metric.WithExplicitBucketBoundaries(1, 2.5, 5, 10, 20, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200),
	)
	if err != nil {
		// The API answers a usable instrument with every error.
		otel.Handle(err)
	}
	return duration
}

// settleCreate writes a create that ended, ready or failed, and records how
// long provisioning took if it was the sandbox's first. A later create, for a
// repair, an upgrade or a lost container, is not provisioning.
//
// firstCreate is whether the sandbox had never run when this run loaded it
// (sandboxHasNeverRun), which is not enough to tell. A sandbox that failed or
// was archived, and waits for its source again, reads the same as one waiting
// for the first time. A request that repairs a sandbox runs its reconcile
// beside the engine's, and both can have loaded it before either settled. So
// the row keeps whether its first create has ended, and only the run that
// marks it records. It records once the write has committed: a run that lost
// to newer intent, or whose write failed and is retried, records nothing.
func (r *SandboxReconciler) settleCreate(ctx context.Context, sandbox *model.Sandbox, generation int64, firstCreate bool, outcome string) error {
	ended := false
	if err := r.updateAfterCreate(ctx, sandbox, generation, func(txStore *store.Store, txDB *gorm.DB) (err error) {
		if ended, err = txStore.EndSandboxProvisioning(ctx, sandbox.ProjectID, sandbox.ID); err != nil {
			return err
		}
		// A stop is of the create it interrupted. Left set, it would hold
		// down a sandbox that a rebuild takes back to waiting for its source.
		_, err = txStore.SetSandboxStoppedBeforeRunTx(ctx, txDB, sandbox.ProjectID, sandbox.ID, false)
		return err
	}); err != nil {
		return err
	}
	if firstCreate && ended {
		// Never negative: the server that created the row may keep another
		// clock than this one.
		took := max(time.Since(sandbox.CreatedAt), 0)
		r.provisionDuration.Record(ctx, took.Seconds(), metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	return nil
}
