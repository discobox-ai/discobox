package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// The route answers with the state, the unmet variables and the warning, and
// counts every variable the query names as delivered.
func TestHarnessSignInStatesRoute(t *testing.T) {
	stubs := newRouterTestServices()
	stubs.harnessConfigs["cfg-1"] = model.HarnessConfig{
		ID: "cfg-1", ProjectID: testDefaultProjectID, Name: "Claude", Slug: "claude",
		Secrets: []model.HarnessConfigSecret{{Name: "TOKEN", Required: true, OneOfGroup: "auth"}, {Name: "API_KEY", Required: true, OneOfGroup: "auth"}},
	}
	stubs.harnessConfigs["cfg-2"] = model.HarnessConfig{ID: "cfg-2", ProjectID: testDefaultProjectID, Name: "Shell", Slug: "shell", SignInOptional: true}
	router, err := NewRouter(services.Services{
		Projects: stubs, HarnessConfigs: stubs, Sandboxes: stubs, Providers: stubs, Pools: stubs, Jobs: stubs,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query, state string
		unmet        int
	}{
		{"harness=cfg-1", "signedOut", 1},
		{"harness=cfg-1&variable=OTHER&variable=API_KEY", "signedIn", 0},
		{"harness=cfg-2", "notNeeded", 0},
	} {
		t.Run(tc.query, func(t *testing.T) {
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, jsonRequest(http.MethodGet, "/api/projects/"+testDefaultProjectID+"/harness-sign-in-states?"+tc.query, ""))
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
			}
			var body apimodel.ListHarnessSignInStatesBody
			if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if len(body.States) != 1 {
				t.Fatalf("states = %+v", body.States)
			}
			got := body.States[0]
			if string(got.State) != tc.state || len(got.Unmet) != tc.unmet || !got.MaySignIn || got.Warning.Set != (tc.unmet > 0) {
				t.Fatalf("state = %+v", got)
			}
		})
	}
}
