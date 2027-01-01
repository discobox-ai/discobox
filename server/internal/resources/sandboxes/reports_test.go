package sandboxes

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Each pass arms the next, so the pass goes on for as long as a server runs.
func TestTheReportsPassArmsTheNextOne(t *testing.T) {
	_, st := newBindingFixture(t)
	before := time.Now()
	result, err := (&sandboxReportsReconciler{store: st}).Reconcile(t.Context(), SandboxReportsID)
	if err != nil || result.Failure != nil {
		t.Fatalf("pass = %+v, %v", result, err)
	}
	if next := result.RequeueAt.Sub(before); next < sandboxReportsInterval || next > 2*sandboxReportsInterval {
		t.Fatalf("the next pass is in %s, want %s", next, sandboxReportsInterval)
	}
}

// A pass whose run is canceled answers an error, however far it got. Without
// one the engine would delete the row that arms the next pass.
func TestACanceledReportsPassIsNotSettled(t *testing.T) {
	_, st := newBindingFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := (&sandboxReportsReconciler{store: st}).Reconcile(ctx, SandboxReportsID); !errors.Is(err, context.Canceled) {
		t.Fatalf("pass = %+v, %v, want the cancellation", result, err)
	}
}
