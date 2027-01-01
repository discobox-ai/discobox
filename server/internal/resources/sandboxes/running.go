package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// AcquireRunningSandboxHTTPClient leases a client for a request that only a
// running sandbox answers and that does not start one: its use is an inspect or
// an observe, which the lease marks on its tokens.
//
// Whether the sandbox is running is the pool agent's to say, not the row's: it
// knows the container's true state, and refuses a request so marked instead of
// starting the sandbox. The row lags. An action that has just started a
// stopped sandbox is followed by reads of it before the pool's state report
// lands, and those must reach the sandbox.
//
// The row decides only when the pool cannot be asked. A sandbox recorded as
// stopped on a pool that is not reachable is refused with
// sandbox.ErrNotRunning.
func (s *Service) AcquireRunningSandboxHTTPClient(ctx context.Context, projectID, sandboxID string, scopes []string, use services.SandboxUse) (*services.HTTPClientLease, *model.Sandbox, error) {
	lease, sandboxModel, err := s.AcquireSandboxHTTPClient(ctx, projectID, sandboxID, scopes, use)
	if err != nil && errors.Is(err, sandbox.ErrPoolNotReachable) && sandboxModel != nil &&
		(sandboxModel.RuntimeState == model.SandboxRuntimeStateStopped || sandboxModel.RuntimeState == model.SandboxRuntimeStateSuspended) {
		return nil, sandboxModel, apperrors.StatusError{
			Status:  http.StatusConflict,
			Message: fmt.Sprintf("discobox %s is %s, and its pool is not reachable", sandboxModel.ID, sandboxModel.RuntimeState),
			Cause:   sandbox.ErrNotRunning,
		}
	}
	return lease, sandboxModel, err
}

// SandboxNotRunning is the conflict that answers a request refused because its
// sandbox is not running. A sandbox whose start or repair is under way is named
// as that, instead of telling the caller to start it (#1711).
//
// The CLI knows this answer from other conflicts by the words "is not
// running", "is still starting" and "is still repairing" after "discobox"
// (sandboxcreate.NotRunning). Keep them.
func (s *Service) SandboxNotRunning(ctx context.Context, projectID, sandboxID string) error {
	sb, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return apperrors.NotFound(err, "sandbox not found")
	}
	switch state := sb.DisplayState(); state {
	case "starting", "repairing":
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
			"discobox %s is still %s. Try again once it is running", sandboxID, state))
	default:
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
			"discobox %s is not running, and this request does not start it. Start it with `discobox start %s`", sandboxID, sandboxID))
	}
}
