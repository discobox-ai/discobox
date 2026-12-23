package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"gopkg.in/yaml.v3"

	"github.com/discobox-ai/discobox/api/openapi"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

const (
	personIssuerURL = "https://people.example.test"
	personAudience  = "discobox-people-test"
)

// personServer is a server that signs people in, and the tokens they hold.
type personServer struct {
	t      *testing.T
	router *chi.Mux
	store  *store.Store
	key    ed25519.PrivateKey
}

func newPersonServer(t *testing.T) *personServer { return startPersonServer(t, true) }

func startPersonServer(t *testing.T, authRequired bool) *personServer {
	t.Helper()
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	opts := DefaultAppOptions()
	opts.AssetDir, opts.DataDir = t.TempDir(), t.TempDir()
	opts.AuthRequired = authRequired
	router, _, appStore, stop, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(stopCtx); err != nil {
			t.Errorf("stop app: %v", err)
		}
	})
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: public, KeyID: "one", Use: "sig"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Written to the store: adding a people issuer through the API needs the
	// peer-to-peer endpoint, which this server does not start.
	if err := appStore.CreateOIDCIssuer(ctx, &model.OIDCIssuer{
		ID: "iss_people", URL: personIssuerURL, Audience: personAudience,
		Algorithms: []string{"EdDSA"}, JWKS: string(jwks), Kind: model.OIDCIssuerPeople,
	}); err != nil {
		t.Fatal(err)
	}
	return &personServer{t: t, router: router, store: appStore, key: private}
}

func (s *personServer) token(subject string) string {
	s.t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: s.key}, (&jose.SignerOptions{}).WithHeader("kid", "one"))
	if err != nil {
		s.t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: personIssuerURL, Subject: subject, Audience: jwt.Audience{personAudience},
		Expiry: jwt.NewNumericDate(time.Now().Add(5 * time.Minute)),
	}).Serialize()
	if err != nil {
		s.t.Fatal(err)
	}
	return token
}

func (s *personServer) request(subject, method, path string, body any) *httptest.ResponseRecorder {
	s.t.Helper()
	data := ""
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			s.t.Fatal(err)
		}
		data = string(encoded)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	s.t.Cleanup(cancel)
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token(subject))
	resp := httptest.NewRecorder()
	s.router.ServeHTTP(resp, req)
	return resp
}

func (s *personServer) want(subject, method, path string, body any, status int) *httptest.ResponseRecorder {
	s.t.Helper()
	resp := s.request(subject, method, path, body)
	if resp.Code != status {
		s.t.Errorf("%s %s %s = %d (%s), want %d", subject, method, path, resp.Code, strings.TrimSpace(resp.Body.String()), status)
	}
	return resp
}

// teamProject is a project "admin" made, with "member" and "viewer" in it and
// one discobox each of the admin's and the member's.
func (s *personServer) teamProject() (projectID, adminBox, memberBox string) {
	s.t.Helper()
	resp := s.want("admin", http.MethodPost, "/projects", map[string]any{"name": "team"}, http.StatusOK)
	var project model.Project
	if err := json.Unmarshal(resp.Body.Bytes(), &project); err != nil || project.ID == "" {
		s.t.Fatalf("decode project: %v (%s)", err, resp.Body.String())
	}
	members := "/projects/" + project.ID + "/members"
	s.want("admin", http.MethodPut, members, map[string]any{"userId": personID("member"), "role": "project_member"}, http.StatusOK)
	s.want("admin", http.MethodPut, members, map[string]any{"userId": personID("viewer"), "role": "project_view"}, http.StatusOK)
	ctx := context.Background()
	if err := s.store.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "sbp_test", ProjectID: project.ID, Name: "test", Type: "docker"}); err != nil {
		s.t.Fatal(err)
	}
	if err := s.store.CreatePool(ctx, &model.Pool{ID: "pool_test", ProjectID: project.ID, PoolManifest: model.PoolManifest{Name: "test", ProviderInstanceID: "sbp_test"}}); err != nil {
		s.t.Fatal(err)
	}
	for box, subject := range map[string]string{"sbx_adminsbox": "admin", "sbx_membersbox": "member"} {
		if err := s.store.CreateSandbox(context.Background(), &model.Sandbox{
			ID: box, ProjectID: project.ID, CreatedByUserID: personID(subject), Name: box, PoolID: "pool_test",
		}); err != nil {
			s.t.Fatal(err)
		}
	}
	return project.ID, "sbx_adminsbox", "sbx_membersbox"
}

func personID(subject string) string { return auth.PersonUserID(personIssuerURL, subject) }

func TestPeopleReachWhatTheirRoleAllows(t *testing.T) {
	s := newPersonServer(t)
	projectID, adminBox, memberBox := s.teamProject()
	project := "/projects/" + projectID

	// No role: the project cannot be seen, or found in a listing.
	s.want("outsider", http.MethodGet, project, nil, http.StatusNotFound)
	s.want("outsider", http.MethodGet, project+"/sandboxes", nil, http.StatusNotFound)
	listed := s.want("outsider", http.MethodGet, "/projects", nil, http.StatusOK)
	if strings.Contains(listed.Body.String(), projectID) {
		t.Errorf("outsider lists the project: %s", listed.Body.String())
	}
	s.want("admin", http.MethodGet, "/projects/default", nil, http.StatusForbidden)

	s.want("viewer", http.MethodGet, project, nil, http.StatusOK)
	s.want("viewer", http.MethodGet, project+"/sandboxes", nil, http.StatusOK)
	s.want("viewer", http.MethodPost, project+"/sandboxes", map[string]any{}, http.StatusForbidden)
	s.want("viewer", http.MethodGet, project+"/sandboxes/"+adminBox+"/agent/execs", nil, http.StatusForbidden)
	s.want("viewer", http.MethodGet, project+"/sandboxes/"+adminBox+"/export", nil, http.StatusForbidden)

	for name, request := range map[string]struct {
		method, path string
		body         any
	}{
		"create a secret":        {http.MethodPost, "/secrets", map[string]any{}},
		"create a binding":       {http.MethodPost, "/secret-bindings", map[string]any{}},
		"change the project":     {http.MethodPatch, "", map[string]any{}},
		"add a member":           {http.MethodPut, "/members", map[string]any{"userId": personID("x"), "role": "project_admin"}},
		"bind to own discobox":   {http.MethodPost, "/sandboxes/" + memberBox + "/secret-bindings", map[string]any{}},
		"approve a secret":       {http.MethodPost, "/secret-requests/x/approve", map[string]any{}},
		"approve API access":     {http.MethodPost, "/api-access-requests/x/approve", map[string]any{}},
		"create a pool":          {http.MethodPost, "/pools", map[string]any{}},
		"create a gateway":       {http.MethodPut, "/gateways/x", map[string]any{}},
		"another's commands":     {http.MethodGet, "/sandboxes/" + adminBox + "/agent/execs", nil},
		"another's files":        {http.MethodGet, "/sandboxes/" + adminBox + "/agent/files/list?path=/", nil},
		"another's source":       {http.MethodGet, "/sandboxes/" + adminBox + "/export", nil},
		"delete another's":       {http.MethodDelete, "/sandboxes/" + adminBox, nil},
		"all recorded traffic":   {http.MethodGet, "/audit/http", nil},
		"another's traffic":      {http.MethodGet, "/audit/http?sandboxId=" + adminBox, nil},
		"the git cache":          {http.MethodGet, "/sandboxes/" + memberBox + "/git-caches/x", nil},
		"create with API access": {http.MethodPost, "/sandboxes", map[string]any{"discoboxApi": true}},
		"create with a secret": {http.MethodPost, "/sandboxes", map[string]any{"config": map[string]any{
			"secrets": []map[string]string{{"env": "TOKEN", "value": "example"}},
		}}},
		"create with wider egress": {http.MethodPost, "/sandboxes", map[string]any{"config": map[string]any{
			"egress": map[string]any{"passthrough": []string{"example.com"}},
		}}},
		"widen own egress": {http.MethodPatch, "/sandboxes/" + memberBox, map[string]any{"config": map[string]any{
			"egress": map[string]any{"passthrough": []string{"example.com"}},
		}}},
	} {
		if resp := s.request("member", request.method, project+request.path, request.body); resp.Code != http.StatusForbidden {
			t.Errorf("member may %s: %d %s", name, resp.Code, strings.TrimSpace(resp.Body.String()))
		}
	}

	// The SOCKS records, which only the /api paths serve: a member reads their
	// own discobox's, and a project admin all of them.
	socks := "/api" + project + "/audit/socks"
	s.want("member", http.MethodGet, socks, nil, http.StatusForbidden)
	s.want("member", http.MethodGet, socks+"?sandboxId="+adminBox, nil, http.StatusForbidden)
	s.want("member", http.MethodGet, socks+"?sandboxId="+memberBox, nil, http.StatusOK)
	s.want("viewer", http.MethodGet, socks, nil, http.StatusForbidden)
	s.want("outsider", http.MethodGet, socks+"?sandboxId="+adminBox, nil, http.StatusNotFound)
	s.want("admin", http.MethodGet, socks, nil, http.StatusOK)

	// What is the operator's is refused to a project's admin.
	for _, request := range []struct{ method, path string }{
		{http.MethodPost, project + "/providers"},
		{http.MethodGet, project + "/ssh-keys"},
		{http.MethodPut, project + "/default"},
		{http.MethodGet, project + "/pools/x/console"},
		{http.MethodGet, project + "/pools/x/logs"},
		{http.MethodGet, "/oidc-issuers"},
		{http.MethodGet, "/oidc-rules"},
		{http.MethodGet, "/peers"},
	} {
		s.want("admin", request.method, request.path, map[string]any{}, http.StatusForbidden)
	}

	// Removing a member takes the project from them.
	s.want("admin", http.MethodDelete, project+"/members?userId="+url.QueryEscape(personID("viewer")), nil, http.StatusNoContent)
	s.want("viewer", http.MethodGet, project, nil, http.StatusNotFound)
	// The last admin stays one.
	s.want("admin", http.MethodDelete, project+"/members?userId="+url.QueryEscape(personID("admin")), nil, http.StatusConflict)
	s.want("admin", http.MethodPut, project+"/members", map[string]any{"userId": personID("admin"), "role": "project_view"}, http.StatusConflict)
}

// Every route under a project is one the role table decides: a route added to
// the server is classified when it is added. The generated API is mounted as
// one handler, so its operations are read from the document it is generated
// from, and the hand-wired routes from the router.
func TestEveryProjectRouteIsClassifiedForPeople(t *testing.T) {
	s := newPersonServer(t)
	var document struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openapi.ServerYAML, &document); err != nil {
		t.Fatal(err)
	}
	type route struct{ method, path string }
	var routes []route
	for path, operations := range document.Paths {
		for method := range operations {
			switch method = strings.ToUpper(method); method {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
				routes = append(routes, route{method, path})
			}
		}
	}
	if err := chi.Walk(s.router, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, route{method, path})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, r := range routes {
		prefix, rex := "/api/projects/{projectId}", false
		if strings.HasPrefix(r.path, "/api/rex/{projectId}") {
			prefix, rex = "/api/rex/{projectId}", true
		} else if !strings.HasPrefix(r.path, prefix) {
			continue
		}
		checked++
		segments := strings.Split(strings.TrimPrefix(strings.TrimPrefix(r.path, prefix), "/"), "/")
		for i, segment := range segments {
			switch {
			case segment == "*":
				segments[i] = "x/y"
			case strings.HasPrefix(segment, "{"):
				segments[i] = "x"
			}
		}
		if _, ok := auth.MatchPersonRoute(r.method, strings.Join(segments, "/"), rex); !ok {
			t.Errorf("%s %s is not in auth.PersonRoutes: say which role reaches it, or that it is the operator's", r.method, r.path)
		}
	}
	if checked < 200 {
		t.Fatalf("checked only %d project routes", checked)
	}
}

// Without authRequired a request with no token is the operator, so a person is
// refused rather than let in beside it (ADR 26-12-14-049 §1).
func TestPeopleAreRefusedWhileAuthIsNotRequired(t *testing.T) {
	s := startPersonServer(t, false)
	s.want("person", http.MethodGet, "/projects", nil, http.StatusUnauthorized)
}
