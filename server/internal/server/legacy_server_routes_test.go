package server

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/discobox-ai/discobox/api/openapi"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/pkg/serverroutes"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/handlers"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// testAPIRoutes is the alias middleware over every route the server registers.
func testAPIRoutes(t *testing.T) *apiRoutes {
	t.Helper()
	generated, err := handlers.NewServer(services.Services{})
	if err != nil {
		t.Fatal(err)
	}
	router, err := NewRouter(services.Services{})
	if err != nil {
		t.Fatal(err)
	}
	// The two routes NewRouter has no service for.
	router.Get(auth.SSHConnectPath, http.NotFound)
	router.Get("/api/rex/{projectId}/api/control", http.NotFound)
	router.Get("/api/rex/{projectId}/api/data", http.NotFound)
	return &apiRoutes{handWired: router, generated: generated}
}

var pathParameter = regexp.MustCompile(`\{[^}]+\}|\*`)

func TestLegacyServerRoutesTargetRegisteredPaths(t *testing.T) {
	api := testAPIRoutes(t)
	aliases := map[string]string{}
	maps.Copy(aliases, serverroutes.LegacyPaths)
	for _, root := range serverroutes.RootPaths {
		aliases[root] = "/api" + root
	}
	for old, canonical := range aliases {
		old = pathParameter.ReplaceAllString(old, "example")
		canonical = pathParameter.ReplaceAllString(canonical, "example")
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, old, nil)
		if got := canonicalServerRequest(r).URL.Path; got != canonical {
			t.Errorf("%s rewrote to %s, want %s", old, got, canonical)
		}
		if !api.serves(&url.URL{Path: canonical}) {
			t.Errorf("%s: alias target %s is missing", old, canonical)
		}
	}
}

// A client translates a published path for a server from before /api. Whatever
// it sends has to reach the same operation on this server too.
func TestThePathsClientsSendForOlderServersReachEveryOperation(t *testing.T) {
	var doc struct {
		Paths map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openapi.ServerYAML, &doc); err != nil {
		t.Fatal(err)
	}
	api := testAPIRoutes(t)
	for path := range doc.Paths {
		published := pathParameter.ReplaceAllString(path, "example")
		sent := serverroutes.OlderServerPath(published)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, sent, nil)
		if got := canonicalServerRequest(r).URL.Path; got != published {
			t.Errorf("%s is sent as %s, which reaches %s", published, sent, got)
		}
		if !api.serves(&url.URL{Path: published}) {
			t.Errorf("%s is not served", published)
		}
	}
}

func TestEveryRouteOfTheAPIIsUnderThePrefix(t *testing.T) {
	var doc struct {
		Paths map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openapi.ServerYAML, &doc); err != nil {
		t.Fatal(err)
	}
	router, err := NewRouter(services.Services{})
	if err != nil {
		t.Fatal(err)
	}
	paths := slices.Collect(maps.Keys(doc.Paths))
	err = chi.Walk(router, func(_, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// The process's own, and the generated server's mount.
		if route != health.Path && route != "/openapi.yaml" && route != "/docs" && route != "/docs/" && route != "/*" {
			paths = append(paths, route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if !strings.HasPrefix(path, "/api/") {
			t.Errorf("%s is not under /api", path)
		}
	}
}

func TestLegacyServerRoutePreservesRequest(t *testing.T) {
	const legacy = "/api/projects/p/sandboxes/s/execs/my%2Fexec/attach?after=%2f&after=3"
	const canonical = "/api/projects/p/sandboxes/s/agent/execs/my%2Fexec/attach?after=%2f&after=3"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, legacy, strings.NewReader("attach body"))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	resp := httptest.NewRecorder()
	testAPIRoutes(t).middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.RequestURI != canonical || r.URL.RequestURI() != canonical {
			t.Fatalf("request = %s %s (%s)", r.Method, r.RequestURI, r.URL.RequestURI())
		}
		if r.Header.Get("Connection") != "Upgrade" || r.Header.Get("Upgrade") != "websocket" {
			t.Fatalf("upgrade headers = %v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "attach body" {
			t.Fatalf("body = %q, error = %v", body, err)
		}
		if w != resp {
			t.Fatal("response writer was wrapped")
		}
		w.WriteHeader(http.StatusSwitchingProtocols)
	})).ServeHTTP(resp, req)
	if req.RequestURI != legacy || resp.Code != http.StatusSwitchingProtocols {
		t.Fatalf("original URI = %q, response = %d", req.RequestURI, resp.Code)
	}
}

func TestServerRoutesRewriteOnceAndOnlyWhatTheyServed(t *testing.T) {
	api := testAPIRoutes(t)
	for _, tc := range []struct {
		path string
		// notFound is whether the middleware answers 404 itself. The rest of
		// the paths are left to the router's own routes.
		notFound bool
	}{
		// The sandbox agent's own, which the server never served.
		{"/api/projects/example/sandboxes/example/status", true},
		{"/api/pools/example/status/extra", true},
		{"/api/pools/example/retired-action", true},
		{"/peer/", false},
		// The process's routes are neither aliased nor under the prefix.
		{"/api/healthz", true},
		{"/api/docs", true},
		{"/api/openapi.yaml", true},
		{"/api/shutdown", true},
		{"/healthz", false},
		{"/openapi.yaml", false},
		{"/shutdown", false},
		// A root path that was no route is not rewritten twice, into a
		// pre-571 alias and then its canonical form.
		{"/projects/example/sandboxes/example/execs", true},
		{"/rex/example/nothing", true},
		{"/api/api/projects/example/events", true},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		if got := canonicalServerRequest(req).RequestURI; got != tc.path {
			t.Errorf("%s was rewritten to %s", tc.path, got)
		}
		reached := false
		resp := httptest.NewRecorder()
		api.middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			reached = true
		})).ServeHTTP(resp, req)
		if reached == tc.notFound {
			t.Errorf("%s reached the next handler = %t, want %t", tc.path, reached, !tc.notFound)
		}
		if tc.notFound && resp.Code != http.StatusNotFound {
			t.Errorf("%s returned %d, want 404", tc.path, resp.Code)
		}
	}
}

func TestServerRoutesReachTheSameRouteByEveryPath(t *testing.T) {
	const canonical = "/api/projects/p/sandboxes/s/agent/execs"
	for _, path := range []string{
		canonical,
		"/projects/p/sandboxes/s/agent/execs",
		"/api/projects/p/sandboxes/s/execs",
	} {
		reached := ""
		resp := httptest.NewRecorder()
		testAPIRoutes(t).middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached = r.URL.Path
		})).ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if reached != canonical {
			t.Errorf("%s reached %q with %d, want %s", path, reached, resp.Code, canonical)
		}
	}
}
