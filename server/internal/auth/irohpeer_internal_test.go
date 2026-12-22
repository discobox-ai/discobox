package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/pkg/endpoint"
)

type fakeAdmission map[endpoint.IrohID]bool

func (f fakeAdmission) Authorize(_ context.Context, peer endpoint.IrohID) error {
	if f[peer] {
		return nil
	}
	return errors.New("not enrolled")
}

func (fakeAdmission) Hold(ctx context.Context, _ endpoint.IrohID) (context.Context, func()) {
	return ctx, func() {}
}

func (fakeAdmission) Recheck() {}

// A request over iroh is its enrolled peer's, checked against the enrollments
// on every request; one whose peer is no longer enrolled is refused, never
// passed on to the default user.
func TestIrohPeerAuthenticatorChecksTheEnrollmentEachRequest(t *testing.T) {
	var enrolled, revoked endpoint.IrohID
	enrolled[0], revoked[0] = 1, 2
	authn := IrohPeerAuthenticator{Admission: fakeAdmission{enrolled: true}, UserID: "user-default"}
	request := func(peer *endpoint.IrohID) *http.Request {
		ctx := context.Background()
		if peer != nil {
			ctx = WithIrohPeer(ctx, *peer)
		}
		return httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects", nil)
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
		{"enrolled peer, projects", "/api/projects", &enrolled, http.StatusNoContent},
		{"enrolled peer, ssh", SSHConnectPath, &enrolled, http.StatusNoContent},
		{"revoked peer", "/api/projects", &revoked, http.StatusUnauthorized},
		{"no peer", "/api/projects", nil, http.StatusUnauthorized},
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
	admission := &holdingAdmission{fakeAdmission: fakeAdmission{peer: true}}
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	held := HoldIrohPeerRequests(admission)(served)

	asPeer := Authentication(IrohPeerAuthenticator{Admission: admission, UserID: "user-default"})(held)
	asOther := Authentication(DefaultUserAuthenticator{UserID: "user-default"})(held)
	for _, handler := range []http.Handler{asPeer, asOther} {
		r := httptest.NewRequestWithContext(WithIrohPeer(context.Background(), peer), http.MethodGet, "/api/projects", nil)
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
