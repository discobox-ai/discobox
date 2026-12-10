package sandboxes

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A repair whose teardown its pool did not answer has not failed: the intent
// is recorded and the engine goes on retrying it once the pool is back, or its
// agent is upgraded. The request answers that as a refusal naming the pool,
// not a 500.
func TestRepairWhosePoolIsNotReachableAnswersThatItGoesOn(t *testing.T) {
	for _, tc := range []struct {
		name string
		// The pool's own error does not name the pool, so naming it is the
		// refusal's doing.
		err  error
		want string
	}{
		{"agent away", fmt.Errorf("%w: read: connection reset by peer", sandbox.ErrPoolNotReachable), "cannot be reached"},
		{"agent older than the server", fmt.Errorf("archive sandbox: %w", ErrPoolAgentUnsupported), "older than this server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, provider, _ := useFixture(t)
			ctx := useContext(t)
			provider.archiveErr.Store(&tc.err)

			_, err := service.RepairSandbox(ctx, "project-1", "sb-1")
			if err == nil {
				t.Fatal("repair with an unanswering pool succeeded")
			}
			var status apperrors.StatusError
			if !errors.As(err, &status) || status.Status >= http.StatusInternalServerError {
				t.Fatalf("repair with an unanswering pool = %v (status error: %t, status %d), want a 4xx", err, errors.As(err, &status), status.Status)
			}
			for _, part := range []string{"pool-1", tc.want, "goes on"} {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("repair refusal %q does not say %q", err, part)
				}
			}
			if sb := storedSandbox(t, service); sb.RepairGeneration != sb.Generation || sb.Converged() {
				t.Fatalf("repair intent not left pending: repair generation %d, generation %d, converged %t", sb.RepairGeneration, sb.Generation, sb.Converged())
			}
		})
	}
}

// A rebuild's create that meets an away pool settles the repair failed, with
// the same error a teardown returns unanswered. Nothing retries a settled
// failure, so the request answers it as the failed repair it is, not as one
// that goes on: the reconcile returns no error for it (reconcileLoaded), which
// is what keeps it from waitingOnPool.
func TestRepairWhoseCreateMeetsAnAwayPoolAnswersThatItFailed(t *testing.T) {
	service, provider, _ := useFixture(t)
	ctx := useContext(t)
	unreachable := fmt.Errorf("%w: create sandbox: read: connection reset by peer", sandbox.ErrPoolNotReachable)
	provider.createErr.Store(&unreachable)

	_, err := service.RepairSandbox(ctx, "project-1", "sb-1")
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.Status != http.StatusConflict {
		t.Fatalf("repair whose create met an away pool = %v, want a 409", err)
	}
	if !strings.Contains(err.Error(), "sandbox repair failed") || strings.Contains(err.Error(), "goes on") {
		t.Fatalf("repair whose create met an away pool answered %q, want the failure, not that it goes on", err)
	}
	if sb := storedSandbox(t, service); !sb.Converged() || sb.ErrorMessage == nil {
		t.Fatalf("create failure not settled: converged %t, error %v", sb.Converged(), sb.ErrorMessage)
	}
}
