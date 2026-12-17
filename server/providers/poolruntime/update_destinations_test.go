package poolruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// An agent that cannot take the destination rule is still sent the rest of an
// update: an egress narrowed or a gateway removed must reach the pool. The
// update then reports that the rule was not delivered.
func TestAnUpdateReachesAnAgentThatCannotTakeTheDestinationRule(t *testing.T) {
	var got map[string]json.RawMessage
	reached := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"title":"test ends at pool boundary","status":503}`))
	}))
	defer server.Close()
	lease := transport.NewHTTPClientLeaseWithBaseURLAndAuthProvider(server.Client(), server.URL, func(context.Context) (string, error) { return "test-token", nil }, nil)
	client := &poolAgentClient{poolID: "pool-1", lease: lease}
	_, _, err := client.Update(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.UpdateOptions{
		Destinations: &egress.Destinations{PublicOnly: true},
		Egress:       &egress.Policy{DenyByDefault: true},
	})
	if err == nil {
		t.Fatal("Update succeeded")
	}
	if !reached {
		t.Fatalf("the update never reached an agent that cannot take the rule: %v", err)
	}
	if _, ok := got["destinations"]; ok {
		t.Fatalf("the rule was sent to an agent that did not declare it: %s", got["destinations"])
	}
	if _, ok := got["egress"]; !ok {
		t.Fatalf("the egress was not sent: %v", got)
	}
	if errors.Is(err, errDestinationsNotTaken) {
		t.Fatal("the pool's own refusal was reported as the rule's")
	}
}
