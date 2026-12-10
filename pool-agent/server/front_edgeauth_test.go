package server

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/pkg/edgeauth"
	"github.com/discobox-ai/discobox/pool-agent/cpchannel"
)

// The front restores an Authorization daytona's edge dropped from its
// edgeauth.Header copy, and removes the copy, before the channel and before
// the router, so nothing behind it (the sandbox proxy included) sees or
// forwards it; an Authorization that arrived wins (ADR 26-12-10-771 §2).
func TestTheFrontRestoresAndRemovesTheCarriedAuthorization(t *testing.T) {
	const projectID, poolID = "project-1", "pool-1"
	seen := make(chan http.Header, 1)
	record := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	})
	var listen net.ListenConfig
	listener, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	publicKey, sign := testPoolTokenSigner(t)
	// The channel's route checks the token itself, so each request carries
	// one it takes: the copy restored is what it reads.
	token := "Bearer " + sign(projectID, poolID, "", ScopePoolControlPlaneChannel)
	front, err := NewFront(slog.New(slog.DiscardHandler), listener, Identity{ProjectID: projectID, PoolID: poolID}, publicKey, record)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var router http.Handler = record
	front.router.Store(&router)

	for _, path := range []string{cpchannel.Path(projectID, poolID), "/projects/" + projectID + "/pools/" + poolID + "/sandboxes/sbx_1/http/80/"} {
		for _, tc := range []struct {
			name, authorization, carried, want string
		}{
			{name: "dropped by the edge", carried: token, want: token},
			{name: "arrived", authorization: token, carried: "Bearer other", want: token},
			{name: "no copy", authorization: token, want: token},
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			if tc.carried != "" {
				req.Header.Set(edgeauth.Header, tc.carried)
			}
			answer := httptest.NewRecorder()
			front.ServeHTTP(answer, req)
			if answer.Code != http.StatusNoContent {
				t.Fatalf("%s, %s: the front answered %d, want the route's 204", path, tc.name, answer.Code)
			}
			got := <-seen
			if got.Get("Authorization") != tc.want || got.Get(edgeauth.Header) != "" {
				t.Fatalf("%s, %s: Authorization %q and %s %q behind the front; want %q and none", path, tc.name, got.Get("Authorization"), edgeauth.Header, got.Get(edgeauth.Header), tc.want)
			}
		}
	}
}
