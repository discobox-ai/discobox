package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// peerStore holds two projects, the default user's membership of both, and
// boxes in the first: one the member peer created, one another peer's user
// created, and one the operator created.
func peerStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	st := store.New(db.Write, db.Read)
	for _, project := range []*model.Project{
		{ID: "proj-1", OwnerUserID: "user-default", Name: "proj-1"},
		// The server's own default project: the default user's.
		{ID: "proj-2", OwnerUserID: "user-default", Name: "proj-2", Default: true},
	} {
		if err := st.UpsertProject(ctx, project); err != nil {
			t.Fatalf("create project: %v", err)
		}
		if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: project.ID, UserID: "user-default"}); err != nil {
			t.Fatalf("add member: %v", err)
		}
	}
	if err := st.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "prov-1", ProjectID: "proj-1", Type: "docker", Name: "prov-1"}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := st.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "proj-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "prov-1"}}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	for _, sandbox := range []*model.Sandbox{
		{ID: "sbx-mine", Name: "mine", CreatedByUserID: "peer:alice"},
		{ID: "sbx-bobs", Name: "bobs", CreatedByUserID: "peer:bob"},
		{ID: "sbx-operators", Name: "operators", CreatedByUserID: "user-default"},
	} {
		sandbox.ProjectID, sandbox.PoolID = "proj-1", "pool-1"
		if err := st.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create sandbox %s: %v", sandbox.ID, err)
		}
	}
	return st
}

var (
	peerViewer = Principal{Type: PrincipalTypeUser, UserID: "peer:vera", ProjectID: "proj-1", Role: model.PeerRoleViewer, IrohPeer: "d1-viewer"}
	peerMember = Principal{Type: PrincipalTypeUser, UserID: "peer:alice", ProjectID: "proj-1", Role: model.PeerRoleMember, IrohPeer: "d1-member"}
	peerAdmin  = Principal{Type: PrincipalTypeUser, UserID: "peer:pat", ProjectID: "proj-1", Role: model.PeerRoleAdmin, IrohPeer: "d1-admin", Scopes: []string{ScopeAll}}
	// A peer enrolled on the whole server is the operator: the default user.
	peerOperator = Principal{Type: PrincipalTypeUser, UserID: "user-default", IrohPeer: "d1-root", Scopes: []string{ScopeAll}}
)

// The authorization chain the server runs (Authorizers, which the router
// installs), so a role's refusals are checked where they would be met, not by
// one authorizer alone: a route the role does not hold must not reach an
// authorizer that admits by membership or by being authenticated.
func peerChain(st *store.Store) http.Handler {
	return chainOf(Authorizers(st)...)
}

func chainOf(authorizers ...Authorizer) http.Handler {
	return Authorization(authorizers...)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
}

// A viewer or member is refused by the authorizers that admit by membership
// or by being authenticated, not only kept from them by PeerRoleAuthorizer
// running first: with it missing, a route its role does not hold is still
// refused, and one it does is not admitted by anything else.
func TestALimitedPeerIsRefusedWhateverTheChainsOrder(t *testing.T) {
	st := peerStore(t)
	withoutRole := chainOf(ProjectAuthorizer{Store: st}, PoolRouteAuthorizer{}, SSHConnectAuthorizer{}, AuthenticatedAuthorizer{})
	for _, tc := range []struct {
		name      string
		principal Principal
		method    string
		path      string
	}{
		{"viewer lists secrets", peerViewer, http.MethodGet, "/projects/proj-1/secrets"},
		{"viewer reads its project", peerViewer, http.MethodGet, "/projects/proj-1"},
		{"member approves a request", peerMember, http.MethodPost, "/projects/proj-1/secret-requests/sreq-1/approve"},
		{"member creates a provider", peerMember, http.MethodPost, "/projects/proj-1/providers"},
		{"member reads the server", peerMember, http.MethodGet, "/server"},
		{"member lists peers", peerMember, http.MethodGet, "/peers"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req = req.WithContext(WithPrincipal(req.Context(), tc.principal))
		rec := httptest.NewRecorder()
		withoutRole.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s with no PeerRoleAuthorizer = %d, want 403", tc.name, rec.Code)
		}
	}
}

// What each role reaches and is refused (ADR 26-12-09-609 §§3–5). Every
// refusal the issue names has a case: a viewer creating, typing into a box,
// touching secrets and enrolling; a member using another user's box,
// approving a secret request and enrolling.
func TestPeerRolesReachTheirRoutesAndNoOthers(t *testing.T) {
	chain := peerChain(peerStore(t))
	const (
		ok        = http.StatusOK
		forbidden = http.StatusForbidden
		notFound  = http.StatusNotFound
	)
	for _, tc := range []struct {
		name         string
		caller       Principal
		method, path string
		want         int
	}{
		// A viewer reads its project's boxes, any of them.
		{"viewer lists boxes", peerViewer, http.MethodGet, "/projects/proj-1/sandboxes", ok},
		{"viewer lists boxes by default", peerViewer, http.MethodGet, "/projects/default/sandboxes", ok},
		{"viewer reads a box", peerViewer, http.MethodGet, "/projects/proj-1/sandboxes/sbx-bobs", ok},
		{"viewer reads a terminal's screen", peerViewer, http.MethodGet, "/projects/proj-1/sandboxes/sbx-bobs/agent/execs/ex-1/screen", ok},
		{"viewer reads a file", peerViewer, http.MethodGet, "/projects/proj-1/sandboxes/sbx-bobs/agent/files/content", ok},
		{"viewer reads the event stream", peerViewer, http.MethodGet, "/projects/proj-1/events", ok},
		{"viewer reads the project", peerViewer, http.MethodGet, "/projects/proj-1", ok},
		{"viewer reads pools", peerViewer, http.MethodGet, "/projects/proj-1/pools", ok},
		{"viewer lists projects", peerViewer, http.MethodGet, "/projects", ok},
		{"viewer reads the catalog", peerViewer, http.MethodGet, "/providers/catalog", ok},
		// and is refused everything else.
		{"viewer creates a box", peerViewer, http.MethodPost, "/projects/proj-1/sandboxes", forbidden},
		{"viewer creates a terminal", peerViewer, http.MethodPost, "/projects/proj-1/sandboxes/sbx-bobs/agent/execs", forbidden},
		{"viewer attaches", peerViewer, http.MethodGet, "/projects/proj-1/sandboxes/sbx-bobs/agent/execs/ex-1/attach", forbidden},
		{"viewer types", peerViewer, http.MethodPost, "/projects/proj-1/sandboxes/sbx-bobs/agent/execs/ex-1/input", forbidden},
		{"viewer stops a box", peerViewer, http.MethodPost, "/projects/proj-1/sandboxes/sbx-bobs/stop", forbidden},
		{"viewer writes a file", peerViewer, http.MethodPut, "/projects/proj-1/sandboxes/sbx-bobs/agent/files/content", forbidden},
		{"viewer sends HTTP to a port", peerViewer, http.MethodGet, "/projects/proj-1/sandboxes/sbx-bobs/http/8080", forbidden},
		{"viewer lists secrets", peerViewer, http.MethodGet, "/projects/proj-1/secrets", forbidden},
		{"viewer creates a secret", peerViewer, http.MethodPost, "/projects/proj-1/secrets", forbidden},
		{"viewer lists secret requests", peerViewer, http.MethodGet, "/projects/proj-1/secret-requests", forbidden},
		{"viewer approves a secret request", peerViewer, http.MethodPost, "/projects/proj-1/secret-requests/sreq-1/approve", forbidden},
		{"viewer binds a secret", peerViewer, http.MethodPost, "/projects/proj-1/secret-bindings", forbidden},
		{"viewer lists peers", peerViewer, http.MethodGet, "/peers", forbidden},
		{"viewer enrolls a peer", peerViewer, http.MethodPost, "/peers", forbidden},
		{"viewer creates a project", peerViewer, http.MethodPost, "/projects", forbidden},
		{"viewer shuts the server down", peerViewer, http.MethodPost, "/shutdown", forbidden},
		{"viewer reaches SSH", peerViewer, http.MethodGet, SSHConnectPath, forbidden},
		{"viewer in another project", peerViewer, http.MethodGet, "/projects/proj-2/sandboxes", forbidden},
		{"viewer reads providers", peerViewer, http.MethodGet, "/projects/proj-1/providers", forbidden},

		// A member reads as a viewer does, creates boxes and uses its own.
		{"member reads another's box", peerMember, http.MethodGet, "/projects/proj-1/sandboxes/sbx-bobs", ok},
		{"member creates a box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes", ok},
		{"member creates a terminal on its box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-mine/agent/execs", ok},
		{"member attaches to its box", peerMember, http.MethodGet, "/projects/proj-1/sandboxes/sbx-mine/agent/execs/ex-1/attach", ok},
		{"member types into its box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-mine/agent/execs/ex-1/input", ok},
		{"member stops its box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-mine/stop", ok},
		{"member archives its box", peerMember, http.MethodDelete, "/projects/proj-1/sandboxes/sbx-mine", ok},
		{"member sends HTTP to its box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-mine/http/8080/api", ok},
		{"member delivers its box's source", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-mine/git-origins/app/git-receive-pack", ok},
		// and is refused another user's box, secrets and enrollment.
		{"member types into another's box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-bobs/agent/execs/ex-1/input", forbidden},
		{"member attaches to the operator's box", peerMember, http.MethodGet, "/projects/proj-1/sandboxes/sbx-operators/agent/execs/ex-1/attach", forbidden},
		{"member stops another's box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-bobs/stop", forbidden},
		{"member archives another's box", peerMember, http.MethodDelete, "/projects/proj-1/sandboxes/sbx-bobs", forbidden},
		{"member writes another's files", peerMember, http.MethodPut, "/projects/proj-1/sandboxes/sbx-bobs/agent/files/content", forbidden},
		{"member acts on a box that is not there", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-none/stop", notFound},
		{"member purges its box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-mine/purge", forbidden},
		{"member fetches from its box's origin", peerMember, http.MethodGet, "/projects/proj-1/sandboxes/sbx-mine/git-origins/app/info/refs?service=git-upload-pack", forbidden},
		{"member approves a secret request", peerMember, http.MethodPost, "/projects/proj-1/secret-requests/sreq-1/approve", forbidden},
		{"member denies a secret request", peerMember, http.MethodPost, "/projects/proj-1/secret-requests/sreq-1/deny", forbidden},
		{"member binds a secret to its box", peerMember, http.MethodPost, "/projects/proj-1/sandboxes/sbx-mine/secret-bindings", forbidden},
		{"member creates a secret", peerMember, http.MethodPost, "/projects/proj-1/secrets", forbidden},
		{"member enrolls a peer", peerMember, http.MethodPost, "/peers", forbidden},
		{"member revokes a peer", peerMember, http.MethodDelete, "/peers/d1-anything", forbidden},
		{"member creates a pool", peerMember, http.MethodPost, "/projects/proj-1/pools", forbidden},

		// A project's admin holds its project, and of the server only what an
		// asserted person does.
		{"project admin approves a request", peerAdmin, http.MethodPost, "/projects/proj-1/secret-requests/sreq-1/approve", ok},
		{"project admin types into any box", peerAdmin, http.MethodPost, "/projects/proj-1/sandboxes/sbx-bobs/agent/execs/ex-1/input", ok},
		{"project admin by default", peerAdmin, http.MethodGet, "/projects/default/secrets", ok},
		{"project admin in another project", peerAdmin, http.MethodGet, "/projects/proj-2/sandboxes", forbidden},
		{"project admin lists projects", peerAdmin, http.MethodGet, "/projects", ok},
		{"project admin reads the server", peerAdmin, http.MethodGet, "/server", ok},
		{"project admin reads the server's peer ID", peerAdmin, http.MethodGet, "/server/peer", ok},
		{"project admin creates a project", peerAdmin, http.MethodPost, "/projects", forbidden},
		{"project admin lists peers", peerAdmin, http.MethodGet, "/peers", forbidden},
		{"project admin enrolls a peer", peerAdmin, http.MethodPost, "/peers", forbidden},
		{"project admin shuts the server down", peerAdmin, http.MethodPost, "/shutdown", forbidden},
		{"project admin reaches SSH", peerAdmin, http.MethodGet, SSHConnectPath, forbidden},

		// A peer on the whole server is the operator, and holds what the
		// default user does.
		{"operator in any of its projects", peerOperator, http.MethodGet, "/projects/proj-2/secrets", ok},
		{"operator by default", peerOperator, http.MethodGet, "/projects/default/sandboxes", ok},
		{"operator enrolls a peer", peerOperator, http.MethodPost, "/peers", ok},
		{"operator reaches SSH", peerOperator, http.MethodGet, SSHConnectPath, ok},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(WithPrincipal(context.Background(), tc.caller), tc.method, tc.path, nil)
			recorder := httptest.NewRecorder()
			chain.ServeHTTP(recorder, r)
			if recorder.Code != tc.want {
				t.Fatalf("%s %s as %s: status %d, want %d (%s)", tc.method, tc.path, tc.caller.Role, recorder.Code, tc.want, recorder.Body.String())
			}
		})
	}
}

// "default" means the project the peer is enrolled in, or for the operator,
// the default user's own, and the handler sees the concrete ID.
func TestPeerDefaultProjectResolvesToItsEnrollment(t *testing.T) {
	st := peerStore(t)
	for _, tc := range []struct {
		caller Principal
		want   string
	}{
		{peerViewer, "proj-1"},
		{peerAdmin, "proj-1"},
		{peerOperator, "proj-2"},
	} {
		var got string
		handler := Authorization(PeerRoleAuthorizer{Store: st}, ProjectAuthorizer{Store: st})(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = r.URL.Path
		}))
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(WithPrincipal(context.Background(), tc.caller), http.MethodGet, "/projects/default/sandboxes", nil))
		if want := "/projects/" + tc.want + "/sandboxes"; got != want {
			t.Errorf("%s: default resolved to %q, want %q", tc.caller.UserID, got, want)
		}
	}
}
