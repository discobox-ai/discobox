package server

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/poolauth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A sandbox's own calls, as its pool forwards them from the reserved host
// (ADR 0140), exercised through the real router: the forwarded-sandbox
// authenticator, the sandbox role, and everything behind them.

// forwardRoute calls router as the pool poolID forwarding a call from
// sandboxID, with the pool's assertion token. A body is sent as JSON.
func forwardRoute(t *testing.T, router http.Handler, method, path, body, token, poolID, sandboxID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set(poolauth.ForwardingPoolHeader, poolID)
	req.Header.Set(poolauth.ForwardedSandboxHeader, sandboxID)
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

// allowDiscoboxAPI lets a sandbox call the discobox API (ADR 26-10-27-880 §9).
func allowDiscoboxAPI(ctx context.Context, t *testing.T, db *gorm.DB, sandboxID string) {
	t.Helper()
	if err := db.WithContext(ctx).Model(&model.Sandbox{}).Where("id = ?", sandboxID).Update("discobox_api", true).Error; err != nil {
		t.Fatalf("allow the discobox API: %v", err)
	}
}

// The sandbox role is a fixed list of routes in the sandbox's own project, and
// a forwarded call outside it is refused whatever else would admit it — in
// particular the routes any authenticated caller reaches, like enrolling a
// peer or registering a pool. A sandbox that may not call the API is refused
// every route.
func TestASandboxHoldsOnlyTheSandboxRole(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	router := newTestApp(ctx, t, db)
	projectID, key := seedCredentialRoutePool(ctx, t, db.Write, router)
	token := signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeSandboxForward)
	project := "/projects/" + projectID

	if resp := forwardRoute(t, router, http.MethodGet, project+"/sandboxes", "", token, routeTestPoolID, routeTestSandboxID); resp.Code != http.StatusForbidden {
		t.Fatalf("status = %d without the API, want 403; body = %s", resp.Code, resp.Body.String())
	}
	allowDiscoboxAPI(ctx, t, db.Write, routeTestSandboxID)

	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, project + "/sandboxes", http.StatusOK},
		{http.MethodGet, "/projects/default/sandboxes", http.StatusOK},
		{http.MethodGet, project + "/secrets", http.StatusOK},
		{http.MethodGet, project + "/secret-requests", http.StatusOK},

		{http.MethodDelete, project + "/sandboxes/" + routeTestSandboxID, http.StatusForbidden},
		{http.MethodPost, project + "/secrets", http.StatusForbidden},
		{http.MethodGet, project + "/ssh-keys", http.StatusForbidden},
		// No route at all is refused as one, by either form.
		{http.MethodGet, project + "/secret-grants", http.StatusNotFound},
		{http.MethodGet, "/api" + project + "/secret-grants", http.StatusNotFound},
		// It reaches only the discoboxes it created, and is not its own creator.
		{http.MethodGet, project + "/sandboxes/" + routeTestSandboxID, http.StatusForbidden},
		// Its project's pools are read, and nothing else of them is reached
		// (ADR 26-11-23-743 §1).
		{http.MethodGet, project + "/pools", http.StatusOK},
		{http.MethodGet, project + "/pools/" + routeTestPoolID, http.StatusOK},
		{http.MethodPost, project + "/pools", http.StatusForbidden},
		{http.MethodPost, project + "/pools/" + routeTestPoolID + "/default", http.StatusForbidden},
		{http.MethodDelete, project + "/pools/" + routeTestPoolID, http.StatusForbidden},
		{http.MethodGet, project, http.StatusForbidden},
		// The event stream is served, whole (TestASandboxReadsItsProjectsEventStream);
		// another project's is not.
		{http.MethodGet, "/api/projects/another-project/events", http.StatusForbidden},
		{http.MethodGet, "/projects/another-project/events", http.StatusForbidden},
		{http.MethodGet, "/projects/another-project/sandboxes", http.StatusForbidden},
		{http.MethodGet, "/projects", http.StatusForbidden},
		{http.MethodGet, "/peers", http.StatusForbidden},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			resp := forwardRoute(t, router, tc.method, tc.path, "", token, routeTestPoolID, routeTestSandboxID)
			if resp.Code != tc.want {
				t.Fatalf("status = %d, want %d; body = %s", resp.Code, tc.want, resp.Body.String())
			}
			// A pool a discobox reads carries no provider instance, key or
			// host credential (ADR 26-11-23-743 §2).
			if strings.Contains(tc.path, "/pools") && resp.Code == http.StatusOK {
				for _, field := range []string{`"providerInstance"`, `"publicKey"`, `"hostCredential"`, `"proxy"`, `"egress"`} {
					if strings.Contains(resp.Body.String(), field) {
						t.Fatalf("a discobox's pool read carries %s: %s", field, resp.Body.String())
					}
				}
			}
		})
	}
}

// A discobox with the API reads its whole project's event stream through its
// pool, by the project's ID or as default, as it lists the project's
// sandboxes (ADR 26-11-01-560 §1): the stream opens with every sandbox's
// current state, its own included, though it created none of them.
func TestASandboxReadsItsProjectsEventStream(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	router := newTestApp(ctx, t, db)
	projectID, key := seedCredentialRoutePool(ctx, t, db.Write, router)
	allowDiscoboxAPI(ctx, t, db.Write, routeTestSandboxID)
	// The seed writes its sandbox's row directly, as a sandbox from before
	// events was; the backfill a start runs gives it its event.
	if err := store.BackfillSandboxEvents(db.Write); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(router)
	defer srv.Close()

	for _, path := range []string{
		"/projects/" + projectID + "/events",
		"/api/projects/" + projectID + "/events",
		"/projects/default/events",
		"/api/projects/default/events",
	} {
		t.Run(path, func(t *testing.T) {
			token := signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeSandboxForward)
			streamCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, srv.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set(poolauth.ForwardingPoolHeader, routeTestPoolID)
			req.Header.Set(poolauth.ForwardedSandboxHeader, routeTestSandboxID)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want 200; body = %s", resp.StatusCode, body)
			}
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				if strings.HasPrefix(scanner.Text(), "data: ") && strings.Contains(scanner.Text(), `"sandboxId":"`+routeTestSandboxID+`"`) {
					return
				}
			}
			t.Fatalf("the stream ended (%v) without the sandbox's state", scanner.Err())
		})
	}
}

// A discobox starts, stops, restarts and repairs the discoboxes it created,
// and the call gets past the role and the handler into the sandbox service:
// neither refuses a sandbox caller (ADR 26-10-02-478 §1, ADR 26-10-27-880 §9).
// Its worker is archived, so the service answers with its own refusal before
// it resolves a provider or instructs the pool. A discobox a person created is
// refused before the service is asked.
func TestASandboxPowersTheDiscoboxesItCreated(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	router := newTestApp(ctx, t, db)
	projectID, key := seedCredentialRoutePool(ctx, t, db.Write, router)
	allowDiscoboxAPI(ctx, t, db.Write, routeTestSandboxID)
	token := signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeSandboxForward)
	lead := routeTestSandboxID
	archived := model.ResourceLifecycle{DesiredState: model.DesiredStateArchived}
	for _, sandbox := range []*model.Sandbox{
		{ID: "sbx-worker", Name: "worker", CreatedBySandboxID: &lead, ParentSandboxID: &lead, ResourceLifecycle: archived},
		{ID: "sbx-persons", Name: "persons", ResourceLifecycle: archived},
	} {
		sandbox.ProjectID, sandbox.PoolID = projectID, routeTestPoolID
		if err := db.Write.WithContext(ctx).Create(sandbox).Error; err != nil {
			t.Fatalf("create sandbox %s: %v", sandbox.ID, err)
		}
	}

	for _, action := range []string{"start", "stop", "restart", "repair"} {
		t.Run(action+" its worker", func(t *testing.T) {
			resp := forwardRoute(t, router, http.MethodPost, "/projects/default/sandboxes/sbx-worker/"+action, "{}", token, routeTestPoolID, lead)
			if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "archived") {
				t.Fatalf("status = %d, want the service's 409 for an archived discobox; body = %s", resp.Code, resp.Body.String())
			}
		})
		t.Run(action+" a person's discobox", func(t *testing.T) {
			resp := forwardRoute(t, router, http.MethodPost, "/projects/default/sandboxes/sbx-persons/"+action, "{}", token, routeTestPoolID, lead)
			if resp.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body = %s", resp.Code, resp.Body.String())
			}
		})
	}
}

// A discobox archives the discoboxes it created, through the role, the handler
// and the sandbox service, which records the archive as a person's is; one
// already being deleted is left to its delete, not taken back to an archive. A person's
// discobox is refused before the service is asked, and purge is refused on
// every discobox (ADR 26-11-03-724 §§1, 2).
func TestASandboxArchivesTheDiscoboxesItCreated(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	router := newTestApp(ctx, t, db)
	projectID, key := seedCredentialRoutePool(ctx, t, db.Write, router)
	allowDiscoboxAPI(ctx, t, db.Write, routeTestSandboxID)
	token := signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeSandboxForward)
	lead := routeTestSandboxID
	deleting := model.ResourceLifecycle{DesiredState: model.DesiredStateDeleted}
	for _, sandbox := range []*model.Sandbox{
		{ID: "sbx-worker", Name: "worker", CreatedBySandboxID: &lead, ParentSandboxID: &lead},
		{ID: "sbx-purging", Name: "purging", CreatedBySandboxID: &lead, ParentSandboxID: &lead, ResourceLifecycle: deleting},
		{ID: "sbx-persons", Name: "persons"},
	} {
		sandbox.ProjectID, sandbox.PoolID = projectID, routeTestPoolID
		if err := db.Write.WithContext(ctx).Create(sandbox).Error; err != nil {
			t.Fatalf("create sandbox %s: %v", sandbox.ID, err)
		}
	}
	desired := func(t *testing.T, id string) string {
		t.Helper()
		var sandbox model.Sandbox
		if err := db.Read.WithContext(ctx).First(&sandbox, "id = ?", id).Error; err != nil {
			t.Fatalf("read sandbox %s: %v", id, err)
		}
		return sandbox.DesiredState
	}

	t.Run("archive its worker", func(t *testing.T) {
		resp := forwardRoute(t, router, http.MethodDelete, "/projects/default/sandboxes/sbx-worker", "", token, routeTestPoolID, lead)
		if resp.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202; body = %s", resp.Code, resp.Body.String())
		}
		if got := desired(t, "sbx-worker"); got != model.DesiredStateArchived {
			t.Fatalf("desired state = %q, want archived", got)
		}
	})
	t.Run("archive its worker being deleted", func(t *testing.T) {
		resp := forwardRoute(t, router, http.MethodDelete, "/projects/default/sandboxes/sbx-purging", "", token, routeTestPoolID, lead)
		if resp.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202; body = %s", resp.Code, resp.Body.String())
		}
		if got := desired(t, "sbx-purging"); got != model.DesiredStateDeleted {
			t.Fatalf("desired state = %q, want the delete left as it was", got)
		}
	})
	t.Run("archive a person's discobox", func(t *testing.T) {
		resp := forwardRoute(t, router, http.MethodDelete, "/projects/default/sandboxes/sbx-persons", "", token, routeTestPoolID, lead)
		if resp.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body = %s", resp.Code, resp.Body.String())
		}
		if got := desired(t, "sbx-persons"); got != model.DesiredStatePresent && got != "" {
			t.Fatalf("desired state = %q, want it untouched", got)
		}
	})
	for _, id := range []string{"sbx-worker", "sbx-persons"} {
		t.Run("purge "+id, func(t *testing.T) {
			resp := forwardRoute(t, router, http.MethodPost, "/projects/default/sandboxes/"+id+"/purge", "", token, routeTestPoolID, lead)
			if resp.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body = %s", resp.Code, resp.Body.String())
			}
		})
	}
}

// A discobox protects a discobox it leads, through the role, the handler and
// the sandbox service, and is then refused its archive like anyone; it cannot
// clear the protection, which is a person's (ADR 26-12-21-993 §§2-4).
func TestASandboxProtectsTheDiscoboxesItLeads(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	router := newTestApp(ctx, t, db)
	projectID, key := seedCredentialRoutePool(ctx, t, db.Write, router)
	allowDiscoboxAPI(ctx, t, db.Write, routeTestSandboxID)
	token := signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeSandboxForward)
	lead := routeTestSandboxID
	worker := &model.Sandbox{ID: "sbx-worker", Name: "worker", CreatedBySandboxID: &lead, ParentSandboxID: &lead, ProjectID: projectID, PoolID: routeTestPoolID}
	worker.DesiredState = model.DesiredStatePresent
	if err := db.Write.WithContext(ctx).Create(worker).Error; err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	read := func(t *testing.T) model.Sandbox {
		t.Helper()
		var sandbox model.Sandbox
		if err := db.Read.WithContext(ctx).First(&sandbox, "id = ?", worker.ID).Error; err != nil {
			t.Fatalf("read sandbox: %v", err)
		}
		return sandbox
	}
	for _, step := range []struct {
		name, method, path string
		status             int
	}{
		{"protect its worker", http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/protect", http.StatusNoContent},
		{"archive its protected worker", http.MethodDelete, "/api/projects/default/sandboxes/sbx-worker", http.StatusConflict},
		{"unprotect its worker", http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/unprotect", http.StatusForbidden},
	} {
		resp := forwardRoute(t, router, step.method, step.path, "", token, routeTestPoolID, lead)
		if resp.Code != step.status {
			t.Fatalf("%s: status = %d, want %d; body = %s", step.name, resp.Code, step.status, resp.Body.String())
		}
	}
	if got := read(t); !got.Protected || got.DesiredState != model.DesiredStatePresent {
		t.Fatalf("worker = protected %v, desired %q; want it protected and present", got.Protected, got.DesiredState)
	}
}

// A discobox changes the meta of the discoboxes it created, and the call gets
// past the role and the handler into the sandbox service: neither refuses a
// sandbox caller (ADR 26-10-08-447 §1). The change both sets and removes one
// tag, so the service refuses it as the caller's mistake before it starts the
// discobox or leases a client to it. A person's discobox is refused before the
// service is asked.
func TestASandboxTagsTheDiscoboxesItCreated(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	router := newTestApp(ctx, t, db)
	projectID, key := seedCredentialRoutePool(ctx, t, db.Write, router)
	allowDiscoboxAPI(ctx, t, db.Write, routeTestSandboxID)
	token := signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeSandboxForward)
	lead := routeTestSandboxID
	for _, sandbox := range []*model.Sandbox{
		{ID: "sbx-worker", Name: "worker", CreatedBySandboxID: &lead, ParentSandboxID: &lead},
		{ID: "sbx-persons", Name: "persons"},
	} {
		sandbox.ProjectID, sandbox.PoolID = projectID, routeTestPoolID
		if err := db.Write.WithContext(ctx).Create(sandbox).Error; err != nil {
			t.Fatalf("create sandbox %s: %v", sandbox.ID, err)
		}
	}
	const body = `{"setTags":{"to-delete":""},"removeTags":["to-delete"]}`

	resp := forwardRoute(t, router, http.MethodPatch, "/projects/default/sandboxes/sbx-worker/meta", body, token, routeTestPoolID, lead)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "both set and removed") {
		t.Fatalf("status = %d, want the service's 400 for the change; body = %s", resp.Code, resp.Body.String())
	}
	resp = forwardRoute(t, router, http.MethodPatch, "/projects/default/sandboxes/sbx-persons/meta", body, token, routeTestPoolID, lead)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a person's discobox; body = %s", resp.Code, resp.Body.String())
	}
}

// A forwarded call is the pool's word for which sandbox is calling, and it is
// taken only when that word is good. Anything less is refused outright: the
// authenticator after it answers every request as the default user, so a
// forwarded call must never reach it.
func TestAForwardedCallIsTheSandboxOnlyOnItsPoolsWord(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	router := newTestApp(ctx, t, db)
	projectID, key := seedCredentialRoutePool(ctx, t, db.Write, router)
	otherKey := seedPool(ctx, t, db.Write, projectID, "pool-other")
	revokedKey := seedPool(ctx, t, db.Write, projectID, "pool-revoked")
	revokedAt := time.Now().UTC()
	if err := db.Write.WithContext(ctx).Model(&model.Pool{}).Where("id = ?", "pool-revoked").Update("revoked_at", revokedAt).Error; err != nil {
		t.Fatalf("revoke pool: %v", err)
	}
	if err := db.Write.WithContext(ctx).Create(&model.Sandbox{
		ID: "sbx-revoked", ProjectID: projectID, Name: "revoked", PoolID: "pool-revoked",
	}).Error; err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	path := "/projects/" + projectID + "/sandboxes"

	for _, tc := range []struct {
		name, token, poolID, sandboxID string
	}{
		{"no assertion", "", routeTestPoolID, routeTestSandboxID},
		{"an assertion without the forwarding scope",
			signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeCredentialBroker), routeTestPoolID, routeTestSandboxID},
		{"another pool speaking for this pool's sandbox",
			signPoolAssertion(t, projectID, "pool-other", otherKey, poolauth.ScopeSandboxForward), "pool-other", routeTestSandboxID},
		{"an assertion claiming a pool it was not signed by",
			signPoolAssertion(t, projectID, "pool-other", otherKey, poolauth.ScopeSandboxForward), routeTestPoolID, routeTestSandboxID},
		{"a revoked pool",
			signPoolAssertion(t, projectID, "pool-revoked", revokedKey, poolauth.ScopeSandboxForward), "pool-revoked", "sbx-revoked"},
		{"a sandbox that does not exist",
			signPoolAssertion(t, projectID, routeTestPoolID, key, poolauth.ScopeSandboxForward), routeTestPoolID, "sbx-nobody"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := forwardRoute(t, router, http.MethodGet, path, "", tc.token, tc.poolID, tc.sandboxID)
			if resp.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body = %s", resp.Code, resp.Body.String())
			}
		})
	}
}
