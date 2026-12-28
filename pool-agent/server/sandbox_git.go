package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/gitbackend"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/githttp"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	"github.com/discobox-ai/discobox/pool-agent/sandboxtoken"
)

// registerSandboxGitRoutes forwards the worktree route to the sandbox's agent,
// which serves its own repository (ADR 0126 §4): the pool runs no git in a
// sandbox's checkout, so the route needs the sandbox up, and starts it if it
// is not.
func registerSandboxGitRoutes(router chi.Router, service *sandboxService) {
	router.Handle("/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/git-repositories/*", service.onUse(needsSandbox, service.sandboxWorktreeHandler()))
}

// isWorktreeRoute reports a request on the worktree route.
func isWorktreeRoute(r *http.Request) bool {
	return strings.Contains(chi.RouteContext(r.Context()).RoutePattern(), "/git-repositories/")
}

// registerSandboxOriginRoutes serves each source's origin as its sandbox
// reaches it (ADR 0126 §4), and to the control plane for a source with a bare
// origin of its own (ADR 0058). It is a different repository from the worktree above,
// addressed by its own route rather than a synthesized repository id: source
// slugs are client-supplied, so any suffix convention could collide with a
// real one (ADR 0058 §3). It is registered apart from the other routes because
// it alone accepts the sandbox's own token (OriginMiddleware).
func registerSandboxOriginRoutes(router chi.Router, service *sandboxService) {
	router.Handle("/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/git-origins/*", service.onUse(servedByPool, service.sandboxOriginHandler()))
}

// sandboxWorktreeHandler checks the pool's own token on the worktree route and
// forwards the request to the sandbox's agent, which checks its token again.
func (s *sandboxService) sandboxWorktreeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorizeGitScope(r, worktreeScope); err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(err))
			return
		}
		s.forwardToSandboxAgent(w, r)
	})
}

// sandboxOriginHandler serves a source's origin from the repository the
// runtime says is behind it.
func (s *sandboxService) sandboxOriginHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorizeGitScope(r, originScope); err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(err))
			return
		}
		slug, suffix, ok := gitbackend.ParseRepositoryPath(chi.URLParam(r, "*"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		id := chi.URLParam(r, "sandboxId")
		if layout.IsSnapshotID(id) {
			claims, _ := SignedTokenClaimsFromContext(r.Context())
			if claims.SandboxID != id || slug != agentlayer.WarmSourceSlug || !claims.HasScope(sandboxtoken.ScopeOriginFetch) || gitbackend.IsReceivePack(r) {
				http.NotFound(w, r)
				return
			}
			cache := s.runtime.GitCache()
			if r.Method == http.MethodDelete && suffix == "/" {
				if err := cache.RevokeWarmOrigin(id); err != nil {
					http.Error(w, "could not revoke warm origin", http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			path, release, ok, err := cache.WarmOrigin(r.Context(), id)
			if !ok {
				http.NotFound(w, r)
				return
			}
			if err != nil {
				http.Error(w, "could not open warm origin", http.StatusInternalServerError)
				return
			}
			defer release()
			githttp.ServeBackend(w, r, githttp.Repository{Path: path, UID: -1, GID: -1, Namespace: gitcache.Namespace(id, slug), FetchOnly: true}, suffix)
			return
		}
		location, err := s.runtime.GitOriginPath(r.Context(), id, slug)
		if err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(err))
			return
		}
		if location.Release != nil {
			defer location.Release()
		}
		githttp.ServeBackend(w, r, githttp.Repository{
			Path:      location.Path,
			UID:       location.UID,
			GID:       location.GID,
			Namespace: location.Namespace,
			FetchOnly: location.FetchOnly,
		}, suffix)
	})
}

// authorizeGitScope checks a request on one of the two git routes against this
// pool and the scope its route asks for.
func (s *sandboxService) authorizeGitScope(r *http.Request, scope func(*http.Request, SignedTokenClaims) error) error {
	if err := s.authorize(chi.URLParam(r, "projectId"), chi.URLParam(r, "poolId")); err != nil {
		return err
	}
	claims, ok := SignedTokenClaimsFromContext(r.Context())
	if !ok {
		return newStatusError(http.StatusUnauthorized, http.StatusText(http.StatusUnauthorized))
	}
	return scope(r, claims)
}

// worktreeScope reads with sandbox:read and pushes with sandbox:write.
func worktreeScope(r *http.Request, claims SignedTokenClaims) error {
	if gitbackend.IsReceivePack(r) {
		return requireScope(claims, ScopeSandboxWrite)
	}
	return requireScope(claims, ScopeSandboxRead)
}

// originScope is worktreeScope, plus the sandbox's own token fetching: a
// sandbox reads its origins with origin:fetch, and that scope pushes nothing.
func originScope(r *http.Request, claims SignedTokenClaims) error {
	if !gitbackend.IsReceivePack(r) && claims.HasScope(sandboxtoken.ScopeOriginFetch) {
		return nil
	}
	return worktreeScope(r, claims)
}

func requireScope(claims SignedTokenClaims, scope string) error {
	if !claims.HasScope(scope) {
		return newStatusError(http.StatusForbidden, http.StatusText(http.StatusForbidden))
	}
	return nil
}

func statusCodeForGitError(err error) int {
	var statusErr interface{ StatusCode() int }
	if errors.As(err, &statusErr) {
		return statusErr.StatusCode()
	}
	if errors.Is(err, sandboxruntime.ErrNotFound) || errors.Is(err, sandboxruntime.ErrRepositoryNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, context.Canceled) {
		return 499
	}
	return http.StatusInternalServerError
}
