package sandboxes

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// readySandbox is a row with nothing recorded against it, so a refusal is
// worded from the pool's answer alone.
var readySandbox = &model.Sandbox{ResourceLifecycle: model.ResourceLifecycle{State: model.SandboxStateReady}}

// A refusal of a power instruction for want of a runtime says why the runtime
// is not there to power, and what to do about it. The row is here, so none is a
// missing sandbox, and none may go out as a 500 naming nothing to do.
func TestInstructionRefusalSaysWhatToDo(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{ErrNoContainer, "repair it"},
		{ErrArchived, "repair it if the unarchive failed"},
		{ErrNotFound, "repair it"},
		// Its agent is being replaced, as every pool's is by a server
		// upgrade (discobox#544).
		{sandbox.ErrPoolNotReachable, "try again shortly"},
	} {
		t.Run(tc.cause.Error(), func(t *testing.T) {
			err := runtimeRefusal(fmt.Errorf("pool: %w", tc.cause), sandboxStart.String(), readySandbox)
			var statusErr apperrors.StatusError
			if !errors.As(err, &statusErr) || statusErr.Status != http.StatusConflict {
				t.Fatalf("refusal = %#v, want a 409", err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "cannot start sandbox") {
				t.Fatalf("message = %q, want it to name the start and say %q", err.Error(), tc.want)
			}
			if !errors.Is(err, tc.cause) {
				t.Fatalf("refusal %v no longer matches %v", err, tc.cause)
			}
		})
	}

	other := errors.New("pool-agent request failed: boom")
	var statusErr apperrors.StatusError
	if got := runtimeRefusal(other, sandboxStop.String(), readySandbox); errors.As(got, &statusErr) || got.Error() != other.Error() {
		t.Fatalf("an unrelated failure was rewritten as %v", got)
	}
}

// A suspend the pool cannot carry out says so and changes nothing: one not
// running, and one whose pool agent is from before the operation
// (ADR 26-10-16-420 §3).
func TestASuspendRefusalSaysWhy(t *testing.T) {
	for cause, want := range map[error]string{
		ErrNotRunning:                   "it is not running",
		sandbox.ErrPoolAgentUnsupported: "upgrade the pool",
	} {
		err := runtimeRefusal(fmt.Errorf("pool: %w", cause), sandboxSuspend.String(), readySandbox)
		var statusErr apperrors.StatusError
		if !errors.As(err, &statusErr) || statusErr.Status != http.StatusConflict {
			t.Fatalf("refusal = %#v, want a 409", err)
		}
		if !strings.HasPrefix(err.Error(), "cannot suspend sandbox") || !strings.Contains(err.Error(), want) {
			t.Fatalf("message = %q, want it to name the suspend and say %q", err.Error(), want)
		}
	}
}

func TestExecutionAuthorizationRefusalRemainsAConflict(t *testing.T) {
	err := runtimeRefusal(sandbox.ErrStartNotAuthorized, "start", readySandbox)
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != 409 || !errors.Is(err, sandbox.ErrStartNotAuthorized) {
		t.Fatalf("execution refusal: %v", err)
	}
}

// A pool that holds nothing of a sandbox whose last intent failed and settled
// is answered with that failure, the one account of it the row has. A failure with an
// intent still in flight (a repair) is not the answer yet, and is refused as
// any not-found is.
func TestANotFoundRefusalOfAFailedSandboxGivesItsFailure(t *testing.T) {
	failure := "the pool's disk is nearly full"
	failed := &model.Sandbox{ResourceLifecycle: model.ResourceLifecycle{
		State: model.SandboxStateFailed, Generation: 2, ObservedGeneration: 2, ErrorMessage: &failure,
	}}
	err := runtimeRefusal(fmt.Errorf("pool: %w", ErrNotFound), sandboxStart.String(), failed)
	var statusErr apperrors.StatusError
	if !errors.As(err, &statusErr) || statusErr.Status != http.StatusConflict || !errors.Is(err, ErrNotFound) {
		t.Fatalf("refusal = %#v, want a 409 that is still a not-found", err)
	}
	for _, want := range []string{"cannot start sandbox", failure, "repair it"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("message = %q, want it to say %q", err.Error(), want)
		}
	}

	repairing := *failed
	repairing.Generation = 3
	if err := runtimeRefusal(fmt.Errorf("pool: %w", ErrNotFound), sandboxStart.String(), &repairing); strings.Contains(err.Error(), failure) {
		t.Fatalf("a failure with a repair in flight answered the refusal: %v", err)
	}
}
