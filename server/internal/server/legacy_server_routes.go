package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/server/internal/handlers"
)

// Every route of the server's API is under /api. The two tables here are the
// paths released clients call that are not, each answered as the canonical
// route it names. Both are frozen: a route added later is served under /api
// only. A prefix rewrite in their place would also expose unpublished routes,
// including the sandbox agent's private API.

// legacyServerPaths are the paths from before a path said who answers it, and
// the canonical route each one is now.
var legacyServerPaths = map[string]string{ //nolint:gosec // Entries are route templates, including routes that issue tokens.
	"/api/pools/{poolId}/assets/blobs/{digest}":                                        "/api/pool-agent/{poolId}/assets/blobs/{digest}",
	"/api/pools/{poolId}/assets/{name}":                                                "/api/pool-agent/{poolId}/assets/{name}",
	"/api/pools/{poolId}/assets/{name}/manifests/{digest}":                             "/api/pool-agent/{poolId}/assets/{name}/manifests/{digest}",
	"/api/pools/{poolId}/resolve-gateway-headers":                                      "/api/pool-agent/{poolId}/resolve-gateway-headers",
	"/api/pools/{poolId}/resolve-sandbox-raw-secret":                                   "/api/pool-agent/{poolId}/resolve-sandbox-raw-secret",
	"/api/pools/{poolId}/resolve-sandbox-secret":                                       "/api/pool-agent/{poolId}/resolve-sandbox-secret",
	"/api/pools/{poolId}/resources":                                                    "/api/pool-agent/{poolId}/resources",
	"/api/pools/{poolId}/sandbox-agent-status":                                         "/api/pool-agent/{poolId}/sandbox-agent-status",
	"/api/pools/{poolId}/sandbox-agent-status-tokens":                                  "/api/pool-agent/{poolId}/sandbox-agent-status-tokens",
	"/api/pools/{poolId}/sandbox-credential-requests":                                  "/api/pool-agent/{poolId}/sandbox-credential-requests",
	"/api/pools/{poolId}/sandbox-credential-requests/{requestId}":                      "/api/pool-agent/{poolId}/sandbox-credential-requests/{requestId}",
	"/api/pools/{poolId}/sandbox-credentials":                                          "/api/pool-agent/{poolId}/sandbox-credentials",
	"/api/pools/{poolId}/sandbox-host-trusts":                                          "/api/pool-agent/{poolId}/sandbox-host-trusts",
	"/api/pools/{poolId}/sandbox-inventories":                                          "/api/pool-agent/{poolId}/sandbox-inventories",
	"/api/pools/{poolId}/sandbox-secret-rejections":                                    "/api/pool-agent/{poolId}/sandbox-secret-rejections",
	"/api/pools/{poolId}/sandbox-start-authorization":                                  "/api/pool-agent/{poolId}/sandbox-start-authorization",
	"/api/pools/{poolId}/sandbox-states":                                               "/api/pool-agent/{poolId}/sandbox-states",
	"/api/pools/{poolId}/sandbox-suspend-completion":                                   "/api/pool-agent/{poolId}/sandbox-suspend-completion",
	"/api/pools/{poolId}/sandbox-trust-requests":                                       "/api/pool-agent/{poolId}/sandbox-trust-requests",
	"/api/pools/{poolId}/sandbox-trust-requests/{requestId}":                           "/api/pool-agent/{poolId}/sandbox-trust-requests/{requestId}",
	"/api/pools/{poolId}/sandboxes":                                                    "/api/pool-agent/{poolId}/sandboxes",
	"/api/pools/{poolId}/status":                                                       "/api/pool-agent/{poolId}/status",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/exec-events":                      "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/exec-events",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs":                            "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}":                   "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/attach":            "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/attach",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/events":            "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/events",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/input":             "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/input",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/logs":              "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/logs",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/resources":         "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/resources",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/resources/history": "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/resources/history",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/resources/stream":  "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/resources/stream",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/screen":            "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/screen",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/start":             "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/start",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/wait":              "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/wait",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/archive":                    "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/archive",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/content":                    "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/content",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/copy":                       "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/copy",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/list":                       "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/list",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/metadata":                   "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/metadata",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/mkdir":                      "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/mkdir",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/move":                       "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/move",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/remove":                     "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/remove",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/files/stat":                       "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/files/stat",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/harness-hooks":                    "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/harness-hooks",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/reprovision":                      "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/reprovision",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/services":                         "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/services",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/services/{serviceId}":             "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/services/{serviceId}/logs":        "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/logs",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/services/{serviceId}/restart":     "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/restart",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/services/{serviceId}/start":       "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/start",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/services/{serviceId}/stop":        "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/stop",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/tcp/attach":                       "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/tcp/attach",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/tools":                            "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/tools",
	"/api/projects/{projectId}/sandboxes/{sandboxId}/udp/attach":                       "/api/projects/{projectId}/sandboxes/{sandboxId}/agent/udp/attach",
	"/peer": "/api/server/peer",
}

// rootServerPaths are the paths the API was served at before /api, each the
// canonical route without the prefix.
var rootServerPaths = []string{ //nolint:gosec // Route templates, including routes that issue tokens.
	"/oidc-issuers",
	"/oidc-issuers/{issuerId}",
	"/oidc-rules",
	"/oidc-rules/{ruleId}",
	"/peers",
	"/peers/{peerId}",
	"/pool-agent/{poolId}/assets/blobs/{digest}",
	"/pool-agent/{poolId}/assets/{name}",
	"/pool-agent/{poolId}/assets/{name}/manifests/{digest}",
	"/pool-agent/{poolId}/resolve-driver-key",
	"/pool-agent/{poolId}/resolve-gateway-headers",
	"/pool-agent/{poolId}/resolve-sandbox-raw-secret",
	"/pool-agent/{poolId}/resolve-sandbox-secret",
	"/pool-agent/{poolId}/resources",
	"/pool-agent/{poolId}/runtime-intent",
	"/pool-agent/{poolId}/sandbox-agent-status",
	"/pool-agent/{poolId}/sandbox-agent-status-tokens",
	"/pool-agent/{poolId}/sandbox-credential-requests",
	"/pool-agent/{poolId}/sandbox-credential-requests/{requestId}",
	"/pool-agent/{poolId}/sandbox-credentials",
	"/pool-agent/{poolId}/sandbox-host-trusts",
	"/pool-agent/{poolId}/sandbox-inventories",
	"/pool-agent/{poolId}/sandbox-secret-rejections",
	"/pool-agent/{poolId}/sandbox-start-authorization",
	"/pool-agent/{poolId}/sandbox-states",
	"/pool-agent/{poolId}/sandbox-suspend-completion",
	"/pool-agent/{poolId}/sandbox-trust-requests",
	"/pool-agent/{poolId}/sandbox-trust-requests/{requestId}",
	"/pool-agent/{poolId}/sandboxes",
	"/pool-agent/{poolId}/status",
	"/projects",
	"/projects/{projectId}",
	"/projects/{projectId}/adoption-requests",
	"/projects/{projectId}/adoption-requests/{requestId}",
	"/projects/{projectId}/adoption-requests/{requestId}/approve",
	"/projects/{projectId}/adoption-requests/{requestId}/deny",
	"/projects/{projectId}/api-access-requests",
	"/projects/{projectId}/api-access-requests/{requestId}",
	"/projects/{projectId}/api-access-requests/{requestId}/approve",
	"/projects/{projectId}/api-access-requests/{requestId}/deny",
	"/projects/{projectId}/approval-requests",
	"/projects/{projectId}/audit/dns",
	"/projects/{projectId}/audit/http",
	"/projects/{projectId}/bound-secrets",
	"/projects/{projectId}/default",
	"/projects/{projectId}/events",
	"/projects/{projectId}/gateways",
	"/projects/{projectId}/gateways/{gatewayName}",
	"/projects/{projectId}/harness-configs",
	"/projects/{projectId}/harness-configs/{harnessConfigId}",
	"/projects/{projectId}/harness-configs/{harnessConfigId}/default",
	"/projects/{projectId}/harness-configs/{harnessConfigId}/refresh-image",
	"/projects/{projectId}/harness-configs/{harnessConfigId}/reset",
	"/projects/{projectId}/harness-configs/{harnessConfigId}/sign-ins",
	"/projects/{projectId}/harness-configs/{harnessConfigId}/sign-ins/{provider}",
	"/projects/{projectId}/jobs",
	"/projects/{projectId}/jobs/{jobId}",
	"/projects/{projectId}/jobs/{jobId}/force",
	"/projects/{projectId}/members",
	"/projects/{projectId}/pools",
	"/projects/{projectId}/pools/{poolId}",
	"/projects/{projectId}/pools/{poolId}/audit/http/{exchangeId}",
	"/projects/{projectId}/pools/{poolId}/audit/http/{exchangeId}/{artifact}",
	"/projects/{projectId}/pools/{poolId}/clear-cache",
	"/projects/{projectId}/pools/{poolId}/console",
	"/projects/{projectId}/pools/{poolId}/default",
	"/projects/{projectId}/pools/{poolId}/guest-image",
	"/projects/{projectId}/pools/{poolId}/logs",
	"/projects/{projectId}/pools/{poolId}/pprof/{process}/{profile}",
	"/projects/{projectId}/pools/{poolId}/reconcile",
	"/projects/{projectId}/pools/{poolId}/snapshot-builds/{key}/exec",
	"/projects/{projectId}/pools/{poolId}/snapshot-builds/{key}/logs",
	"/projects/{projectId}/providers",
	"/projects/{projectId}/providers/{providerId}",
	"/projects/{projectId}/providers/{providerId}/check",
	"/projects/{projectId}/sandboxes",
	"/projects/{projectId}/sandboxes/import",
	"/projects/{projectId}/sandboxes/{sandboxId}",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/exec-events",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/attach",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/events",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/input",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/logs",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/resources",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/resources/history",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/resources/stream",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/screen",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/start",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/execs/{execId}/wait",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/archive",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/content",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/copy",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/list",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/metadata",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/mkdir",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/move",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/remove",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/files/stat",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/harness-hooks",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/provision/logs",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/reprovision",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/rex/api/control",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/rex/api/data",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/services",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/logs",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/restart",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/start",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/services/{serviceId}/stop",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/tcp/attach",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/tools",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/udp/attach",
	"/projects/{projectId}/sandboxes/{sandboxId}/agent/watch",
	"/projects/{projectId}/sandboxes/{sandboxId}/complete-source-push",
	"/projects/{projectId}/sandboxes/{sandboxId}/export",
	"/projects/{projectId}/sandboxes/{sandboxId}/git-caches/*",
	"/projects/{projectId}/sandboxes/{sandboxId}/git-origins/*",
	"/projects/{projectId}/sandboxes/{sandboxId}/git-repositories/*",
	"/projects/{projectId}/sandboxes/{sandboxId}/harness-config-changes",
	"/projects/{projectId}/sandboxes/{sandboxId}/harness-config-changes/discard",
	"/projects/{projectId}/sandboxes/{sandboxId}/harness-config-changes/reconsider",
	"/projects/{projectId}/sandboxes/{sandboxId}/harness-config-changes/save",
	"/projects/{projectId}/sandboxes/{sandboxId}/harness-secrets",
	"/projects/{projectId}/sandboxes/{sandboxId}/host-trusts",
	"/projects/{projectId}/sandboxes/{sandboxId}/host-trusts/{trustId}",
	"/projects/{projectId}/sandboxes/{sandboxId}/http/{port}",
	"/projects/{projectId}/sandboxes/{sandboxId}/http/{port}/*",
	"/projects/{projectId}/sandboxes/{sandboxId}/meta",
	"/projects/{projectId}/sandboxes/{sandboxId}/purge",
	"/projects/{projectId}/sandboxes/{sandboxId}/reconcile",
	"/projects/{projectId}/sandboxes/{sandboxId}/release",
	"/projects/{projectId}/sandboxes/{sandboxId}/repair",
	"/projects/{projectId}/sandboxes/{sandboxId}/restart",
	"/projects/{projectId}/sandboxes/{sandboxId}/secret-bindings",
	"/projects/{projectId}/sandboxes/{sandboxId}/skills",
	"/projects/{projectId}/sandboxes/{sandboxId}/sources/{slug}/pull",
	"/projects/{projectId}/sandboxes/{sandboxId}/sources/{slug}/reset",
	"/projects/{projectId}/sandboxes/{sandboxId}/start",
	"/projects/{projectId}/sandboxes/{sandboxId}/stop",
	"/projects/{projectId}/sandboxes/{sandboxId}/suspend",
	"/projects/{projectId}/sandboxes/{sandboxId}/unarchive",
	"/projects/{projectId}/sandboxes/{sandboxId}/upgrade",
	"/projects/{projectId}/secret-binding-events",
	"/projects/{projectId}/secret-bindings",
	"/projects/{projectId}/secret-bindings/{bindingId}",
	"/projects/{projectId}/secret-refresh-requests",
	"/projects/{projectId}/secret-refresh-requests/{requestId}/dismiss",
	"/projects/{projectId}/secret-refreshes",
	"/projects/{projectId}/secret-rejections",
	"/projects/{projectId}/secret-requests",
	"/projects/{projectId}/secret-requests/{requestId}",
	"/projects/{projectId}/secret-requests/{requestId}/approve",
	"/projects/{projectId}/secret-requests/{requestId}/deny",
	"/projects/{projectId}/secrets",
	"/projects/{projectId}/secrets/{secretId}",
	"/projects/{projectId}/secrets/{secretId}/refresh",
	"/projects/{projectId}/skills-sources",
	"/projects/{projectId}/skills-sources/{skillsSourceId}",
	"/projects/{projectId}/ssh-keys",
	"/projects/{projectId}/ssh-keys/{sshKeyId}",
	"/projects/{projectId}/trust-requests",
	"/projects/{projectId}/trust-requests/{requestId}",
	"/projects/{projectId}/trust-requests/{requestId}/approve",
	"/projects/{projectId}/trust-requests/{requestId}/deny",
	"/providers/catalog",
	"/rex/{projectId}/api/control",
	"/rex/{projectId}/api/data",
	"/server",
	"/server/peer",
	"/ssh",
	"/ssh/connect",
	"/whoami",
}

var legacyServerPathMatcher = pathMatcher(func(yield func(string)) {
	for path := range legacyServerPaths {
		yield(path)
	}
})

var rootServerPathMatcher = pathMatcher(func(yield func(string)) {
	for _, path := range rootServerPaths {
		yield(path)
	}
})

func pathMatcher(paths func(yield func(string))) *chi.Mux {
	router := chi.NewRouter()
	paths(func(path string) {
		// Only the path is looked up here. The canonical router handles
		// method dispatch, including unsupported methods.
		router.Get(path, http.NotFound)
	})
	return router
}

// apiRoutes answers the old paths as their canonical routes, and refuses a path
// that is no route before it is authenticated or authorized: one under /api, or
// one under a root prefix whose project authorization now reads only /api. Its
// fields are set once the routes are registered: chi takes middleware only
// before them.
type apiRoutes struct {
	// handWired is the router, whose own routes are matched before the
	// generated server mounted at "/".
	handWired *chi.Mux
	generated *handlers.Server
}

func (a *apiRoutes) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		canonical := canonicalServerRequest(r)
		if canonical == r && notFoundWithoutRoute(r.URL.Path) && !a.serves(r.URL) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, canonical)
	})
}

// notFoundWithoutRoute reports whether a path that is no route answers 404 to
// anyone. Without it a root path under a project, which no authorizer reads,
// would be denied instead.
func notFoundWithoutRoute(path string) bool {
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/projects/") || strings.HasPrefix(path, "/rex/")
}

// serves reports whether some method of u's path is a route.
func (a *apiRoutes) serves(u *url.URL) bool {
	// What chi routes on.
	path := u.RawPath
	if path == "" {
		path = u.Path
	}
	for _, method := range []string{
		http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodHead, http.MethodOptions,
	} {
		// "/*" is the mount of the generated server, which matches anything.
		if pattern := a.handWired.Find(chi.NewRouteContext(), method, path); pattern != "" && pattern != "/*" {
			return true
		}
		if _, ok := a.generated.FindPath(method, u); ok {
			return true
		}
	}
	return false
}

// canonicalServerRequest is r with an old path rewritten to the canonical one,
// or r itself. A path is rewritten once: what a rewrite makes is never matched
// again.
func canonicalServerRequest(r *http.Request) *http.Request {
	escaped := r.URL.EscapedPath()
	var rawPath string
	match := chi.NewRouteContext()
	switch {
	case rootServerPathMatcher.Find(match, http.MethodGet, escaped) != "":
		rawPath = "/api" + escaped
	default:
		pattern := legacyServerPathMatcher.Find(match, http.MethodGet, escaped)
		if pattern == "" {
			return r
		}
		parts := strings.Split(legacyServerPaths[pattern], "/")
		for i, part := range parts {
			if strings.HasPrefix(part, "{") {
				parts[i] = match.URLParam(part[1 : len(part)-1])
			}
		}
		rawPath = strings.Join(parts, "/")
	}
	path, err := url.PathUnescape(rawPath)
	if err != nil {
		return r
	}

	// Copy just the request and URL. The body, headers and response writer
	// pass through untouched, including for upgrades and streaming.
	canonical := r.WithContext(r.Context())
	u := *r.URL
	u.Path = path
	u.RawPath = rawPath
	if u.RawPath == (&url.URL{Path: path}).EscapedPath() {
		u.RawPath = ""
	}
	canonical.URL = &u
	canonical.RequestURI = u.RequestURI()
	return canonical
}
