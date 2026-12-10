package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/model"
)

type fakeAdmission map[endpoint.IrohID]model.Peer

func (f fakeAdmission) Enrollment(_ context.Context, peer endpoint.IrohID) (model.Peer, error) {
	if enrolled, ok := f[peer]; ok {
		return enrolled, nil
	}
	return model.Peer{}, errors.New("not enrolled")
}

func (fakeAdmission) Hold(ctx context.Context, _ endpoint.IrohID) (context.Context, func()) {
	return ctx, func() {}
}

func (fakeAdmission) Recheck() {}

// operatorPeer is an enrollment as every one made before roles existed reads:
// an admin of the whole server, acting as the default user.
var operatorPeer = model.Peer{Role: model.PeerRoleAdmin}

// A request over iroh is its enrolled peer's, checked against the enrollments
// on every request; one whose peer is no longer enrolled is refused, never
// passed on to the default user.
func TestIrohPeerAuthenticatorChecksTheEnrollmentEachRequest(t *testing.T) {
	var enrolled, revoked endpoint.IrohID
	enrolled[0], revoked[0] = 1, 2
	authn := IrohPeerAuthenticator{Admission: fakeAdmission{enrolled: operatorPeer}, UserID: "user-default"}
	request := func(peer *endpoint.IrohID) *http.Request {
		ctx := context.Background()
		if peer != nil {
			ctx = WithIrohPeer(ctx, *peer)
		}
		return httptest.NewRequestWithContext(ctx, http.MethodGet, "/projects", nil)
	}

	principal, ok, err := authn.Authenticate(request(&enrolled))
	if err != nil || !ok || principal.Type != PrincipalTypeUser || principal.UserID != "user-default" || principal.IrohPeer != enrolled.String() || principal.Asserted() {
		t.Fatalf("enrolled peer: %#v, %v, %v", principal, ok, err)
	}
	if _, ok, err := authn.Authenticate(request(&revoked)); ok || err == nil {
		t.Fatalf("revoked peer: ok %v, err %v; want refused", ok, err)
	}
	if _, ok, err := (IrohPeerAuthenticator{UserID: "user-default"}).Authenticate(request(&enrolled)); ok || err == nil {
		t.Fatalf("no admission gate: ok %v, err %v; want refused", ok, err)
	}
	if _, ok, err := authn.Authenticate(request(nil)); ok || err != nil {
		t.Fatalf("not over iroh: ok %v, err %v; want it not to apply", ok, err)
	}

	// With authentication required, the enrolled peer is how the CLI gets in,
	// SSH included, and a request with no peer has nobody to be.
	chain := Authentication(DiscobotAuthenticator{}, authn)(Authorization(SSHConnectAuthorizer{}, AuthenticatedAuthorizer{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	for _, tc := range []struct {
		name string
		path string
		peer *endpoint.IrohID
		want int
	}{
		{"enrolled peer, projects", "/projects", &enrolled, http.StatusNoContent},
		{"enrolled peer, ssh", SSHConnectPath, &enrolled, http.StatusNoContent},
		{"revoked peer", "/projects", &revoked, http.StatusUnauthorized},
		{"no peer", "/projects", nil, http.StatusUnauthorized},
	} {
		recorder := httptest.NewRecorder()
		r := request(tc.peer)
		r.URL.Path = tc.path
		chain.ServeHTTP(recorder, r)
		if recorder.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, recorder.Code, tc.want)
		}
	}
}

// holdingAdmission records which peers' requests it was asked to hold.
type holdingAdmission struct {
	fakeAdmission
	held []endpoint.IrohID
}

func (h *holdingAdmission) Hold(ctx context.Context, peer endpoint.IrohID) (context.Context, func()) {
	h.held = append(h.held, peer)
	return ctx, func() {}
}

// Only a request authenticated as its iroh peer is held for that peer: one
// another authenticator claimed on the same stream is not the peer's access,
// and revoking the peer does not end it.
func TestHoldIrohPeerRequestsHoldsOnlyThePeersOwnRequests(t *testing.T) {
	var peer endpoint.IrohID
	peer[0] = 1
	admission := &holdingAdmission{fakeAdmission: fakeAdmission{peer: operatorPeer}}
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	held := HoldIrohPeerRequests(admission)(served)

	asPeer := Authentication(IrohPeerAuthenticator{Admission: admission, UserID: "user-default"})(held)
	asOther := Authentication(DefaultUserAuthenticator{UserID: "user-default"})(held)
	for _, handler := range []http.Handler{asPeer, asOther} {
		r := httptest.NewRequestWithContext(WithIrohPeer(context.Background(), peer), http.MethodGet, "/projects", nil)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("status %d, want 204", recorder.Code)
		}
	}
	if len(admission.held) != 1 || admission.held[0] != peer {
		t.Fatalf("held %v, want only the peer's own request", admission.held)
	}
}

// A peer enrolled in a project acts as its user there, with its role, and
// holds every scope only as an admin (ADR 26-12-09-609 §2). A row that does
// not hold together is refused, never read as the operator's.
func TestIrohPeerAuthenticatorActsAsTheEnrollment(t *testing.T) {
	var viewer, admin, wholeAdmin, roleless, malformed, wholeViewer endpoint.IrohID
	viewer[0], admin[0], wholeAdmin[0], roleless[0], malformed[0], wholeViewer[0] = 1, 2, 3, 4, 5, 6
	authn := IrohPeerAuthenticator{Admission: fakeAdmission{
		viewer:      {User: "alice", ProjectID: "proj-1", Role: model.PeerRoleViewer},
		admin:       {User: "bob", ProjectID: "proj-1", Role: model.PeerRoleAdmin},
		wholeAdmin:  {User: "carol", Role: model.PeerRoleAdmin},
		roleless:    {User: "dave", Role: model.PeerRoleMember},
		malformed:   {ProjectID: "proj-1", Role: model.PeerRoleViewer},
		wholeViewer: {Role: model.PeerRoleViewer},
	}, UserID: "user-default"}
	authenticate := func(peer endpoint.IrohID) (Principal, bool, error) {
		return authn.Authenticate(httptest.NewRequestWithContext(WithIrohPeer(context.Background(), peer), http.MethodGet, "/projects", nil))
	}

	got, ok, err := authenticate(viewer)
	if err != nil || !ok || got.UserID != "peer:alice" || got.ProjectID != "proj-1" || got.Role != model.PeerRoleViewer || got.HasScope(ScopeAll) || !got.NamedPeer() || !got.Limited() || !got.ProjectBound() {
		t.Fatalf("viewer: %#v, %v, %v", got, ok, err)
	}
	got, ok, err = authenticate(admin)
	if err != nil || !ok || got.UserID != "peer:bob" || got.ProjectID != "proj-1" || !got.HasScope(ScopeAll) || got.Limited() || !got.ProjectBound() {
		t.Fatalf("project admin: %#v, %v, %v", got, ok, err)
	}
	for name, peer := range map[string]endpoint.IrohID{
		"a user on the whole server":   wholeAdmin,
		"a member with no project":     roleless,
		"a viewer with no user":        malformed,
		"a viewer on the whole server": wholeViewer,
	} {
		if _, ok, err := authenticate(peer); ok || err == nil {
			t.Fatalf("%s: ok %v, err %v; want refused, never the default user", name, ok, err)
		}
	}
}
