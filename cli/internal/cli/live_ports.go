package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-faster/jx"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// livePortsTimeout bounds asking a discobox for its ports. They are read beside
// its row, which is shown without them when it does not answer.
const livePortsTimeout = 2 * time.Second

// maxLivePortsBytes bounds what a discobox's answer makes this process hold,
// since the discobox writes it.
const maxLivePortsBytes = 1 << 20

// errNoLivePorts is a discobox that has no ports to give now: it is not
// running, or its server has no such read.
var errNoLivePorts = errors.New("the discobox answers no live status")

// withLivePorts gives a discobox read from the server the ports it serves now,
// as its agentStatus.ports. The discobox's row has none: the server keeps only
// what a listing shows (ADR 26-12-31-025 §6). A server from before that reports
// the ports in the row, and they are left as they are.
func (a *App) withLivePorts(ctx context.Context, projectID string, sb *apimodel.Sandbox) error {
	if sb.Runtime.RuntimeState.Or("") != apiclientgen.SandboxRuntimeRuntimeStateRunning {
		return nil
	}
	status := sb.Runtime.AgentStatus.Or(nil)
	if _, reported := status["ports"]; reported {
		return nil
	}
	ports, err := a.livePorts(ctx, projectID, sb.ID)
	if errors.Is(err, errNoLivePorts) {
		return nil
	}
	if err != nil {
		return err
	}
	if status == nil {
		status = apiclientgen.SandboxRuntimeAgentStatus{}
	}
	status["ports"] = ports
	sb.Runtime.AgentStatus.SetTo(status)
	return nil
}

// livePorts asks a running discobox what it serves.
func (a *App) livePorts(ctx context.Context, projectID, sandboxID string) (jx.Raw, error) {
	ctx, cancel := context.WithTimeout(ctx, livePortsTimeout)
	defer cancel()
	baseURL, httpClient, err := a.httpClient()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/projects/" + url.PathEscape(projectID) + "/sandboxes/" + url.PathEscape(sandboxID) + "/agent/status"
	u.RawQuery = "only=ports"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errNoLivePorts
	case resp.StatusCode != http.StatusOK:
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		var refusal struct {
			Error string `json:"error"`
		}
		// A pool that cannot be reached is a 409 too, and it does not say that
		// the discobox has no ports.
		if json.Unmarshal(data, &refusal) == nil && sandboxcreate.NotRunning(resp.StatusCode, refusal.Error) {
			return nil, errNoLivePorts
		}
		return nil, fmt.Errorf("read the discobox's ports: %d %s", resp.StatusCode, terminalSafe(strings.TrimSpace(string(data))))
	}
	// Not the generated type, which refuses a member it does not declare: a
	// newer agent may add one.
	var status struct {
		Ports json.RawMessage `json:"ports"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxLivePortsBytes)).Decode(&status); err != nil {
		return nil, err
	}
	if len(status.Ports) == 0 {
		return nil, errNoLivePorts
	}
	return jx.Raw(status.Ports), nil
}
