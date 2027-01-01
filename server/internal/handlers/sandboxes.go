package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentsummary"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

func (h *Handler) ListSandboxes(ctx context.Context, params serverapi.ListSandboxesParams) (serverapi.ListSandboxesRes, error) {
	selectors, err := sandboxmeta.ParseSelectors(params.Tag)
	if err != nil {
		return apiError(apperrors.NewStatusError(http.StatusBadRequest, err.Error())), nil
	}
	sandboxes, err := h.services.Sandboxes.ListSandboxes(ctx, params.ProjectId, strings.TrimSpace(params.SourceRoot.Or("")), originKeys(params.OriginKey), selectors, params.Parent.Or(""))
	if err != nil {
		return apiError(err), nil
	}
	ids := make([]string, len(sandboxes))
	for i := range sandboxes {
		ids[i] = sandboxes[i].ID
	}
	reports, err := h.services.Sandboxes.ListSandboxReports(ctx, ids...)
	if err != nil {
		return apiError(err), nil
	}
	converted, err := services.SandboxesToAPI(ctx, sandboxes, reports, h.modelUsage(ctx, params.ProjectId, ids...), h.upgradeBasis(ctx, params.ProjectId))
	if err != nil {
		return nil, err
	}
	summary := params.View.Or(serverapi.ListSandboxesViewFull) == serverapi.ListSandboxesViewSummary
	compact := params.Compact.Or(false)
	for i := range converted {
		if summary {
			summarizeAgentStatus(&converted[i])
		}
		if compact {
			agentsummary.Compact(&converted[i])
		}
	}
	body := &apimodel.ListSandboxesBody{Sandboxes: converted}
	if compact {
		compactListing(body)
	}
	return body, nil
}

// compactListing moves the pool and harness config each row embeds into the
// listing's own arrays, each once, in the order the rows first name them (ADR
// 27-01-01-612 §1). It moves them as the rows hold them, after what the caller
// may not see was taken out, so a compact listing shows nobody more than an
// embedding one. Both arrays are there even when empty: absent is the answer
// of a server that does not know compact.
func compactListing(body *apimodel.ListSandboxesBody) {
	body.Pools, body.HarnessConfigs = []apimodel.Pool{}, []apimodel.HarnessConfig{}
	pools, configs := map[string]bool{}, map[string]bool{}
	for i := range body.Sandboxes {
		row := &body.Sandboxes[i]
		if pool, ok := row.Pool.Get(); ok && !pools[pool.ID] {
			pools[pool.ID] = true
			body.Pools = append(body.Pools, pool)
		}
		if config, ok := row.HarnessConfig.Get(); ok && !configs[config.ID] {
			configs[config.ID] = true
			body.HarnessConfigs = append(body.HarnessConfigs, config)
		}
		row.Pool.Reset()
		row.HarnessConfig.Reset()
	}
}

// sandboxToAPI is one sandbox as the routes that change it answer it. A lookup
// of its reports that fails is logged, and the sandbox is served without them:
// the route has already carried out what the request asked for, and must not
// answer that it failed.
func (h *Handler) sandboxToAPI(ctx context.Context, projectID string, sandbox *model.Sandbox) (serverapi.Sandbox, error) {
	reports, err := h.services.Sandboxes.SandboxReports(ctx, sandbox.ID)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "load the sandbox's reports", "projectId", projectID, "sandboxId", sandbox.ID, "error", err)
	}
	return h.reportedSandboxToAPI(ctx, projectID, sandbox, reports)
}

func (h *Handler) reportedSandboxToAPI(ctx context.Context, projectID string, sandbox *model.Sandbox, reports model.SandboxReports) (serverapi.Sandbox, error) {
	return services.SandboxToAPI(ctx, sandbox, reports, h.modelUsage(ctx, projectID, sandbox.ID)[sandbox.ID], h.upgradeBasis(ctx, projectID))
}

// modelUsage is the stored model usage of the sandboxes named, by sandbox ID.
// A lookup that fails is logged and the sandboxes are served without usage:
// most callers have already carried out what the request asked for, and must
// not answer that it failed.
func (h *Handler) modelUsage(ctx context.Context, projectID string, sandboxIDs ...string) map[string]model.RawJSON {
	usage, err := h.services.Sandboxes.SandboxModelUsage(ctx, sandboxIDs...)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "load the sandboxes' model usage", "projectId", projectID, "error", err)
	}
	return usage
}

// summarizeAgentStatus is a summary listing's row (ADR 26-12-07-683 §1): the
// agent report and when it was observed are left out, and the observations
// a row shows of it are served in their place. It summarizes the report as
// the full view serves it, after the current-harness normalization.
func summarizeAgentStatus(sb *apimodel.Sandbox) {
	summary, ok := agentsummary.Derive(*sb)
	sb.Runtime.AgentStatus.Reset()
	sb.Runtime.AgentStatusObservedAt.Reset()
	if ok {
		sb.Runtime.AgentSummary.SetTo(summary)
	}
}

func (h *Handler) CreateSandbox(ctx context.Context, req *apimodel.CreateSandboxBody, params serverapi.CreateSandboxParams) (serverapi.CreateSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.CreateSandbox(ctx, params.ProjectId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) UpdateSandboxMeta(ctx context.Context, req *apimodel.UpdateSandboxMetaBody, params serverapi.UpdateSandboxMetaParams) (serverapi.UpdateSandboxMetaRes, error) {
	sandbox, err := h.services.Sandboxes.UpdateSandboxMeta(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) GetSandbox(ctx context.Context, params serverapi.GetSandboxParams) (serverapi.GetSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.GetSandbox(ctx, params.ProjectId, params.SandboxId)
	if err != nil {
		return apiError(err), nil
	}
	reports, err := h.services.Sandboxes.SandboxReports(ctx, sandbox.ID)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.reportedSandboxToAPI(ctx, params.ProjectId, sandbox, reports)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) UpdateSandbox(ctx context.Context, req *apimodel.UpdateSandboxBody, params serverapi.UpdateSandboxParams) (serverapi.UpdateSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.UpdateSandbox(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) DeleteSandbox(ctx context.Context, params serverapi.DeleteSandboxParams) (serverapi.DeleteSandboxRes, error) {
	archive, err := h.services.Sandboxes.DeleteSandbox(ctx, params.ProjectId, params.SandboxId)
	if err != nil {
		return apiError(err), nil
	}
	body := &apimodel.SandboxArchive{ArchiveRetentionSeconds: int64(archive.Retention / time.Second)}
	if !archive.PurgeAt.IsZero() {
		body.SetPurgeAt(serverapi.NewOptDateTime(archive.PurgeAt))
	}
	return body, nil
}

func (h *Handler) UnarchiveSandbox(ctx context.Context, params serverapi.UnarchiveSandboxParams) (serverapi.UnarchiveSandboxRes, error) {
	if err := h.services.Sandboxes.UnarchiveSandbox(ctx, params.ProjectId, params.SandboxId); err != nil {
		return apiError(err), nil
	}
	return &serverapi.UnarchiveSandboxAccepted{}, nil
}

// PurgeSandbox holds the request open until the removal is confirmed, unlike
// every other existence change here (ADR 0022 §3).
func (h *Handler) PurgeSandbox(ctx context.Context, params serverapi.PurgeSandboxParams) (serverapi.PurgeSandboxRes, error) {
	if err := h.services.Sandboxes.PurgeSandbox(ctx, params.ProjectId, params.SandboxId); err != nil {
		return apiError(err), nil
	}
	return &serverapi.PurgeSandboxNoContent{}, nil
}

func (h *Handler) ProtectSandbox(ctx context.Context, params serverapi.ProtectSandboxParams) (serverapi.ProtectSandboxRes, error) {
	if err := h.services.Sandboxes.ProtectSandbox(ctx, params.ProjectId, params.SandboxId); err != nil {
		return apiError(err), nil
	}
	return &serverapi.ProtectSandboxNoContent{}, nil
}

func (h *Handler) UnprotectSandbox(ctx context.Context, params serverapi.UnprotectSandboxParams) (serverapi.UnprotectSandboxRes, error) {
	if err := h.services.Sandboxes.UnprotectSandbox(ctx, params.ProjectId, params.SandboxId); err != nil {
		return apiError(err), nil
	}
	return &serverapi.UnprotectSandboxNoContent{}, nil
}

func (h *Handler) StartSandbox(ctx context.Context, req *apimodel.StartSandboxBody, params serverapi.StartSandboxParams) (serverapi.StartSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.StartSandbox(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) StopSandbox(ctx context.Context, req *apimodel.StopSandboxBody, params serverapi.StopSandboxParams) (serverapi.StopSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.StopSandbox(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) SuspendSandbox(ctx context.Context, req *apimodel.SuspendSandboxBody, params serverapi.SuspendSandboxParams) (serverapi.SuspendSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.SuspendSandbox(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) RestartSandbox(ctx context.Context, req *apimodel.RestartSandboxBody, params serverapi.RestartSandboxParams) (serverapi.RestartSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.RestartSandbox(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) RepairSandbox(ctx context.Context, params serverapi.RepairSandboxParams) (serverapi.RepairSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.RepairSandbox(ctx, params.ProjectId, params.SandboxId)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) UpgradeSandbox(ctx context.Context, req *apimodel.UpgradeSandboxBody, params serverapi.UpgradeSandboxParams) (serverapi.UpgradeSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.UpgradeSandbox(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) CompleteSandboxSourcePush(ctx context.Context, req *apimodel.CompleteSandboxSourcePushBody, params serverapi.CompleteSandboxSourcePushParams) (serverapi.CompleteSandboxSourcePushRes, error) {
	sandbox, err := h.services.Sandboxes.CompleteSandboxSourcePush(ctx, params.ProjectId, params.SandboxId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) PullSandboxSource(ctx context.Context, req *apimodel.PullSandboxSourceBody, params serverapi.PullSandboxSourceParams) (serverapi.PullSandboxSourceRes, error) {
	sandbox, refresh, err := h.services.Sandboxes.PullSandboxSource(ctx, params.ProjectId, params.SandboxId, params.Slug, *req)
	if err != nil {
		return apiError(err), nil
	}
	if refresh != nil {
		return sourceRefreshToAPI(*refresh), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) AssignSandboxHarnessSecrets(ctx context.Context, req *apimodel.AssignSandboxHarnessSecretsBody, params serverapi.AssignSandboxHarnessSecretsParams) (serverapi.AssignSandboxHarnessSecretsRes, error) {
	secrets, err := h.services.Sandboxes.AssignSandboxHarnessSecrets(ctx, params.ProjectId, params.SandboxId, req.HarnessConfigId)
	if err != nil {
		return apiError(err), nil
	}
	resp := apimodel.SandboxHarnessSecretsResponse{Secrets: secrets}
	return &resp, nil
}

func (h *Handler) ReconcileSandbox(ctx context.Context, params serverapi.ReconcileSandboxParams) (serverapi.ReconcileSandboxRes, error) {
	sandbox, err := h.services.Sandboxes.ReconcileSandbox(ctx, params.ProjectId, params.SandboxId)
	if err != nil {
		return apiError(err), nil
	}
	body, err := h.sandboxToAPI(ctx, params.ProjectId, sandbox)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

// originKeys are the listing's origin-key filter with the blanks dropped. A
// blank key names no place, so it filters nothing either way; dropping it here
// keeps the store from being asked for sandboxes with no key at all.
func originKeys(values []string) []string {
	keys := make([]string, 0, len(values))
	for _, value := range values {
		if key := strings.TrimSpace(value); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// StreamSandboxEvents is served by the hand-wired stream in internal/server
// (ADR 26-10-29-316): every event is flushed as it is read, which a generated
// handler's one write cannot do. The route reaches here only on a router that
// does not register that stream.
func (h *Handler) StreamSandboxEvents(context.Context, serverapi.StreamSandboxEventsParams) (serverapi.StreamSandboxEventsRes, error) {
	return &serverapi.ErrorResponseStatusCode{
		StatusCode: http.StatusNotImplemented,
		Response:   serverapi.ErrorResponse{Error: "sandbox events are served by the event stream"},
	}, nil
}

// sourceRefreshToAPI is a refresh's answer as the API states it.
func sourceRefreshToAPI(refresh sourcecache.Refresh) *apimodel.SourceRefresh {
	out := &apimodel.SourceRefresh{Status: serverapi.SourceRefreshStatus(refresh.Status)}
	if refresh.Protocol != "" {
		out.Protocol = serverapi.NewOptString(refresh.Protocol)
	}
	if refresh.Host != "" {
		out.Host = serverapi.NewOptString(refresh.Host)
	}
	if refresh.Path != "" {
		out.Path = serverapi.NewOptString(refresh.Path)
	}
	for _, binding := range refresh.Bindings {
		out.Bindings = append(out.Bindings, apimodel.SourceBinding{ID: binding.ID, Env: binding.Env})
	}
	if refresh.Answer != "" {
		out.Answer = serverapi.NewOptString(refresh.Answer)
	}
	for _, update := range refresh.Updates {
		item := apimodel.SourceRefUpdate{Ref: update.Ref}
		if update.Old != "" {
			item.Old = serverapi.NewOptString(update.Old)
		}
		if update.New != "" {
			item.New = serverapi.NewOptString(update.New)
		}
		out.Updates = append(out.Updates, item)
	}
	return out
}
