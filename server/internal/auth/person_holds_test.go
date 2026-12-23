package auth

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A request a person holds open ends once their role no longer allows it, or
// the identity provider that named them is removed (ADR 26-12-14-049 §9).
func TestAPersonsHeldRequestsEndWhenTheirRoleDoes(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	const issuer = "https://issuer.example"
	person, other := PersonUserID(issuer, "person"), PersonUserID(issuer, "other")
	if err := st.CreateOIDCIssuer(ctx, &model.OIDCIssuer{ID: "iss-1", URL: issuer, Audience: "a", Algorithms: []string{"EdDSA"}, JWKS: "{}", Kind: model.OIDCIssuerPeople}); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{person, other} {
		if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: user, Role: model.ProjectRoleAdmin}); err != nil {
			t.Fatal(err)
		}
	}
	source := PersonRoles{Store: st}
	hold := func(need, filteredBy string, adminOnly bool) PersonHold {
		return PersonHold{UserID: person, ProjectID: "proj-1", Need: need, AdminOnly: adminOnly, FilteredBy: filteredBy}
	}
	subjects := []any{
		hold(model.ProjectRoleView, "", false),
		hold(model.ProjectRoleMember, "", false),
		hold(model.ProjectRoleMember, "", true),
		hold(model.ProjectRoleView, model.ProjectRoleAdmin, false),
	}
	refused := func() (out [4]bool) {
		for i, err := range source.Refused(ctx, subjects) {
			out[i] = err != nil
		}
		return out
	}
	if got := refused(); got != [4]bool{} {
		t.Fatalf("an admin's holds refused: %v", got)
	}

	// Held open, then demoted: the context ends.
	holds := NewHolds(source, HoldRecheckInterval)
	ended := make(chan struct{})
	handler := HoldPersonRequests(holds)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if _, err := st.SetProjectMember(ctx, "proj-1", person, model.ProjectRoleView); err != nil {
			t.Error(err)
		}
		holds.Recheck()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			t.Error("the held request outlived the role")
		}
		close(ended)
	}))
	req := httptest.NewRequestWithContext(WithHeldSubject(ctx, hold(model.ProjectRoleMember, "", false)), http.MethodGet, "/x", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)
	<-ended

	if got := refused(); got != [4]bool{false, true, true, true} {
		t.Fatalf("a viewer's holds refused: %v", got)
	}
	if err := st.DeleteOIDCIssuer(ctx, "iss-1"); err != nil {
		t.Fatal(err)
	}
	if got := refused(); got != [4]bool{true, true, true, true} {
		t.Fatalf("holds after the identity provider was removed: %v", got)
	}
}

// A request a person holds open ends when the token they made it with expires,
// not only when their role does.
func TestAPersonsHeldRequestEndsWhenTheirTokenExpires(t *testing.T) {
	holds := NewHolds(PersonRoles{Store: roleStore(t)}, HoldRecheckInterval)
	ended := make(chan struct{})
	handler := HoldPersonRequests(holds)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			t.Error("the held request outlived the token")
		}
		close(ended)
	}))
	ctx := WithPrincipal(context.Background(), Principal{Type: PrincipalTypePerson, Expires: time.Now().Add(100 * time.Millisecond)})
	ctx = WithHeldSubject(ctx, PersonHold{UserID: "person", ProjectID: "proj-1", Need: model.ProjectRoleView})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/x", nil))
	<-ended
}

// A handler that hijacks its connection and ignores the request's context
// still loses the connection when the context ends.
func TestAHeldHijackedConnectionClosesWhenTheContextEnds(t *testing.T) {
	holds := NewHolds(PersonRoles{Store: roleStore(t)}, HoldRecheckInterval)
	handler := HoldPersonRequests(holds)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// Reads until the connection is closed under it, never watching a context.
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
	}))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := WithPrincipal(r.Context(), Principal{Type: PrincipalTypePerson, Expires: time.Now().Add(100 * time.Millisecond)})
		ctx = WithHeldSubject(ctx, PersonHold{UserID: "person", ProjectID: "proj-1", Need: model.ProjectRoleView})
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	server.Start()
	t.Cleanup(server.Close)
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET /x HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatalf("the connection was not closed by the server: %v", err)
	}
}
