package rexproject

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// Scopes are what a lease onto a box's Rex route is minted with: attach's,
// since the route reads and types into the box's terminals (ADR
// 26-12-08-817 §9).
var Scopes = []string{poolagentauth.ScopeExecWrite, poolagentauth.ScopeExecRead}

// Use is what a connection to a box's Rex route a client asked for is for:
// an attach, which starts a stopped box as every action does.
func Use() services.SandboxUse {
	use := services.SandboxAction("rex")
	use.Attach = true
	return use
}

// reconnectUse is what the endpoint's own reconnect to a box is for: an
// attach that never starts a box, and is refused one that is not running.
func reconnectUse() services.SandboxUse {
	use := services.SandboxObserve
	use.Trigger = "rex reconnect"
	use.Attach = true
	return use
}

// SandboxBoxes is a project's boxes as the server keeps them, each reached
// through its pool as every route into a box is.
type SandboxBoxes struct {
	Sandboxes services.SandboxService
}

// List is the project's boxes that are not archived or being deleted.
func (b SandboxBoxes) List(ctx context.Context, projectID string) ([]Box, error) {
	sandboxes, err := b.Sandboxes.ListSandboxes(ctx, projectID, "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	// Below project_admin a person reaches only their own discoboxes, so
	// only those are listed (ADR 26-12-14-049 §2).
	principal, _ := auth.PrincipalFromContext(ctx)
	boxes := make([]Box, 0, len(sandboxes))
	for i := range sandboxes {
		box := &sandboxes[i]
		if box.DesiredState == model.DesiredStateArchived || box.DesiredState == model.DesiredStateDeleted ||
			box.State == model.SandboxStateArchived || box.State == model.SandboxStateDeleted {
			continue
		}
		if principal.Lacks(model.ProjectRoleAdmin) && box.CreatedByUserID != principal.UserID {
			continue
		}
		boxes = append(boxes, Box{ID: box.ID, Label: box.ListedName()})
	}
	return boxes, nil
}

// Dial opens a WebSocket to a box's Rex route through its pool.
func (b SandboxBoxes) Dial(ctx context.Context, projectID, sandboxID, path string, protocols []string, start bool) (*websocket.Conn, func(), error) {
	if b.Sandboxes == nil {
		return nil, nil, errors.New("sandbox service is not configured")
	}
	use := reconnectUse()
	if start {
		use = Use()
	}
	lease, sandbox, err := b.Sandboxes.AcquireSandboxHTTPClient(ctx, projectID, sandboxID, Scopes, use)
	if err != nil {
		return nil, nil, err
	}
	if lease == nil {
		return nil, nil, errors.New("sandbox HTTP client is not available")
	}
	if sandbox == nil || strings.TrimSpace(sandbox.PoolID) == "" {
		lease.Release()
		return nil, nil, errors.New("sandbox pool is not assigned")
	}
	target, err := sandboxagentclient.TargetURL(lease.BaseURL, sandbox.ProjectID, strings.TrimSpace(sandbox.PoolID), sandbox.ID, path)
	if err != nil {
		lease.Release()
		return nil, nil, err
	}
	switch target.Scheme {
	case "https":
		target.Scheme = "wss"
	case "http":
		target.Scheme = "ws"
	}
	conn, response, err := websocket.Dial(ctx, target.String(), &websocket.DialOptions{
		HTTPClient: sandboxagentclient.HTTPClient(lease), Subprotocols: protocols,
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		lease.Release()
		return nil, nil, fmt.Errorf("open the discobox's Rex route: %w", err)
	}
	return conn, lease.Release, nil
}
