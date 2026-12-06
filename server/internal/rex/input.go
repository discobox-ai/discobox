package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/discobox-ai/discobox/pkg/rexproto"
	poolauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
	"github.com/discobox-ai/discobox/server/internal/services"
)

func (c *control) terminalEndpoint(ctx context.Context, s session, attach bool) (*url.URL, *services.HTTPClientLease, error) {
	use := services.SandboxAction("Rex primary terminal")
	use.Attach = attach
	lease, box, err := c.server.sandboxes.AcquireSandboxHTTPClient(ctx, c.projectID, s.sandboxID,
		[]string{poolauth.ScopeExecRead, poolauth.ScopeExecWrite}, use)
	if err != nil {
		return nil, nil, err
	}
	if lease == nil || box == nil || box.PoolID == "" {
		lease.Release()
		return nil, nil, fmt.Errorf("primary terminal has no pool transport")
	}
	target, err := sandboxagentclient.TargetURL(lease.BaseURL, box.ProjectID, box.PoolID, box.ID, rexproto.TerminalPath)
	if err != nil {
		lease.Release()
		return nil, nil, err
	}
	target.RawQuery = url.Values{"client": {c.id}}.Encode()
	return target, lease, nil
}

func (c *control) terminalMethod(ctx context.Context, s session, method string, args json.RawMessage) (json.RawMessage, *rpcError) {
	body, err := json.Marshal(rexproto.Call{Method: method, Args: args})
	if err != nil {
		return nil, badArguments
	}
	target, lease, err := c.terminalEndpoint(ctx, s, false)
	if err != nil {
		return nil, &rpcError{"conflict", "primary terminal is unavailable", http.StatusConflict}
	}
	defer lease.Release()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, &rpcError{"internal_error", "could not create terminal request", http.StatusInternalServerError}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := sandboxagentclient.HTTPClient(lease).Do(req)
	if err != nil {
		slog.Debug("send Rex terminal call", "error", err)
		return nil, &rpcError{"conflict", "primary terminal is unavailable", http.StatusConflict}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &rpcError{"conflict", "sandbox agent could not serve the terminal call", http.StatusConflict}
	}
	var result rexproto.Result
	if err := json.NewDecoder(io.LimitReader(resp.Body, rexproto.MaxMessage)).Decode(&result); err != nil {
		return nil, &rpcError{"internal_error", "invalid terminal reply", http.StatusBadGateway}
	}
	if result.Error != nil {
		failure := rpcError(*result.Error)
		return nil, &failure
	}
	return result.Payload, nil
}
