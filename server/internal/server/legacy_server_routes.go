package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/serverroutes"
	"github.com/discobox-ai/discobox/server/internal/handlers"
)

// Every route of the server's API is under /api. The two tables in
// pkg/serverroutes are the paths released clients call that are not, each
// answered as the canonical route it names. Both are frozen: a route added
// later is served under /api only. A prefix rewrite in their place would also
// expose unpublished routes, including the sandbox agent's private API.

var legacyServerPathMatcher = pathMatcher(func(yield func(string)) {
	for path := range serverroutes.LegacyPaths {
		yield(path)
	}
})

var rootServerPathMatcher = pathMatcher(func(yield func(string)) {
	for _, path := range serverroutes.RootPaths {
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
		parts := strings.Split(serverroutes.LegacyPaths[pattern], "/")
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
