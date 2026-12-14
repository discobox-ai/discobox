package server

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/server/internal/rexproject"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// registerSandboxRexRoutes forwards a box's Rex route, a Rex client's
// control and data connections onto the box's rex-server, to the sandbox
// agent through the box's pool, as attach is. Past the handshake the
// connections are the Rex protocol's own, which the agent reads, so the
// server owns only project authorization, the scopes and the lease. The
// project endpoint (internal/rexproject) reaches each box through the same
// lease chain.
func registerSandboxRexRoutes(router chi.Router, service services.SandboxService) {
	for _, suffix := range []string{rexrelay.ControlPath, rexrelay.DataPath} {
		router.Method(http.MethodGet, sandboxAgentRoutePrefix+suffix, sandboxRexProxyHandler(service, suffix))
	}
}

func sandboxRexProxyHandler(service services.SandboxService, suffix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeSandboxAgentProxyError(w, http.StatusServiceUnavailable, "sandbox service is not configured")
			return
		}
		projectID, sandboxID := chi.URLParam(r, "projectId"), chi.URLParam(r, "sandboxId")
		lease, sandboxModel, err := service.AcquireSandboxHTTPClient(r.Context(), projectID, sandboxID, rexproject.Scopes, rexproject.Use())
		if err != nil {
			writeSandboxAgentProxyError(w, statusCodeForProxyError(err), err.Error())
			return
		}
		if lease == nil {
			writeSandboxAgentProxyError(w, http.StatusServiceUnavailable, "sandbox HTTP client is not available")
			return
		}
		defer lease.Release()
		if sandboxModel == nil || strings.TrimSpace(sandboxModel.PoolID) == "" {
			writeSandboxAgentProxyError(w, http.StatusConflict, "sandbox pool is not assigned")
			return
		}
		target, err := sandboxagentclient.TargetURL(lease.BaseURL, sandboxModel.ProjectID, strings.TrimSpace(sandboxModel.PoolID), sandboxModel.ID, suffix)
		if err != nil {
			writeSandboxAgentProxyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		proxy := sandboxPoolReverseProxy(target, lease, writeSandboxAgentProxyError)
		// The box is usable, so a pool that does not answer now is a hop on
		// the way that is briefly down: the connection waits it out, as an
		// attach does.
		proxy.Transport = poolOutageRetry{base: proxy.Transport}
		proxy.ServeHTTP(w, r)
	})
}
