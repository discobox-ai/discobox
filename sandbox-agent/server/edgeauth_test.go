package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/discobox-ai/discobox/pkg/edgeauth"
)

// The router restores an Authorization daytona's edge dropped from its
// edgeauth.Header copy before any route checks it, and removes the copy; an
// Authorization that arrived wins (ADR 26-12-10-771 §2).
func TestTheRouterTakesTheCarriedAuthorization(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	token := "Bearer " + signToken("project-1", "sandbox-1", "worker-1", ScopeFilesRead)
	target := filesTestBase + "/files/list?" + url.Values{"path": {t.TempDir()}}.Encode()
	for _, tc := range []struct {
		name, authorization, carried string
		want                         int
	}{
		{name: "dropped by the edge", carried: token, want: http.StatusOK},
		{name: "arrived", authorization: token, carried: "Bearer other", want: http.StatusOK},
		{name: "a bad token arrived", authorization: "Bearer other", carried: token, want: http.StatusUnauthorized},
		{name: "neither", want: http.StatusUnauthorized},
	} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
		if tc.authorization != "" {
			req.Header.Set("Authorization", tc.authorization)
		}
		if tc.carried != "" {
			req.Header.Set(edgeauth.Header, tc.carried)
		}
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != tc.want {
			t.Fatalf("%s: %d %s, want %d", tc.name, resp.Code, resp.Body, tc.want)
		}
	}
}
