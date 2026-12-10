package sandboxes

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A repair whose rebuild finds its pool, one that has served before, away is
// not over: the reconcile leaves it unsettled and the engine goes on retrying
// it (#2281). The caller is answered 409 saying so and why, not a bare 500,
// and the sandbox is left for the retry, with no failure recorded.
func TestRepairWaitingForItsPoolToComeBackAnswers409(t *testing.T) {
	service, provider, _ := useFixture(t)
	ctx := useContext(t)
	var away error = &PoolComingBack{PoolID: "pool-1", Err: errors.New("pool pool-1 failed: timed out waiting for the pool agent to become ready")}
	provider.createErr.Store(&away)

	_, err := service.RepairSandbox(ctx, "project-1", "sb-1")
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusConflict {
		t.Fatalf("repair err = %v, want a 409", err)
	}
	for _, want := range []string{"waiting for pool pool-1 to come back", "goes on in the background", "timed out waiting for the pool agent to become ready"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("repair answer %q does not say %q", err, want)
		}
	}
	if !errors.As(err, new(*PoolComingBack)) {
		t.Fatalf("repair answer %v lost its cause", err)
	}

	sb := storedSandbox(t, service)
	if sb.Converged() || sb.ErrorMessage != nil || sb.PoolWaitSince == nil {
		t.Fatalf("after the repair: observed %d of %d, error %v, wait since %v; want unsettled, no error, the wait recorded",
			sb.ObservedGeneration, sb.Generation, sb.ErrorMessage, sb.PoolWaitSince)
	}
	if sb.State != model.SandboxStateFailed {
		t.Fatalf("state = %q, want the state it had kept while the rebuild retries", sb.State)
	}
}
