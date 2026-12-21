package reconcile

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// errPanic marks a run that panicked.
var errPanic = errors.New("reconcile panic")

// newFailureCounter takes the global meter provider as it is now, so
// telemetry is initialized before the engine is built. With none installed it
// counts nothing.
func newFailureCounter() (metric.Int64Counter, error) {
	failures, err := otel.Meter("github.com/discobox-ai/discobox/server/internal/reconcile").Int64Counter(
		"discobox.reconcile.failures",
		metric.WithUnit("{failure}"),
		metric.WithDescription("Reconcile attempts that failed, those whose failure was recorded and settled included. A run that only asked to run again is not one."),
	)
	if err != nil {
		return nil, fmt.Errorf("reconcile: create the failure counter: %w", err)
	}
	return failures, nil
}

// CountFailure counts one failed reconcile of resourceType. The engine calls
// it for every run it makes; a caller that runs a reconciler itself, outside
// the engine, calls it for its own. It does nothing for a nil cause.
func (e *Engine) CountFailure(ctx context.Context, resourceType string, cause error) {
	if cause == nil {
		return
	}
	e.mu.Lock()
	reg := e.regs[resourceType]
	e.mu.Unlock()
	var classify func(error) string
	if reg != nil {
		classify = reg.errorType
	}
	e.failures.Add(ctx, 1, metric.WithAttributes(
		attribute.String("kind", resourceType),
		attribute.String("error.type", errorType(cause, classify)),
	))
}

// errorType is the failure's bounded category. A fence or a panic names
// itself whatever else the run reported; then the resource type's own names,
// which say more than the timeout they may wrap; then the general ones.
func errorType(err error, classify func(error) string) string {
	switch {
	case errors.Is(err, errFenced):
		return "claim_lost"
	case errors.Is(err, errPanic):
		return "panic"
	}
	if classify != nil {
		if name := classify(err); name != "" {
			return name
		}
	}
	switch {
	case errors.Is(err, ErrSuperseded):
		return "superseded"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "other"
	}
}
