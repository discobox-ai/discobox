package assets

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A reference a person names is fetched where the operator's endpoint policy
// lets the server reach: a private registry the operator allowed, and no other.
func TestAPersonsReferenceIsFetchedWhereTheOperatorsPolicyAllows(t *testing.T) {
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(registry.Close)
	address, err := url.Parse(registry.URL)
	if err != nil {
		t.Fatal(err)
	}
	reach := func(policy sandbox.EndpointPolicy) error {
		service := New(nil, Options{Dir: t.TempDir(), Endpoints: policy})
		var person http.RoundTripper
		for _, source := range service.sources {
			if r, ok := source.(registrySource); ok {
				person = r.person
			}
		}
		if person == nil {
			t.Fatal("the registry source has no transport for a person's reference")
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, registry.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := person.RoundTrip(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	if err := reach(sandbox.EndpointPolicy{}); err == nil {
		t.Fatal("a private registry was reached with no policy")
	}
	if err := reach(sandbox.EndpointPolicy{Allowed: []string{address.Host}}); err != nil {
		t.Fatalf("a private registry the operator allowed was refused: %v", err)
	}
}
