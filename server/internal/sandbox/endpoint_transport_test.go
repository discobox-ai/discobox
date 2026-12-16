package sandbox_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A redirect from an address the operator allows to one that is not public is
// refused as the first address would be (ADR 26-12-14-049 §5).
func TestEndpointTransportChecksWhereARedirectGoes(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer private.Close()
	allowed := httptest.NewServer(http.RedirectHandler(private.URL, http.StatusFound))
	defer allowed.Close()

	policy := sandbox.EndpointPolicy{Allowed: []string{strings.TrimPrefix(allowed.URL, "http://")}}
	client := &http.Client{Transport: policy.Transport()}
	for _, target := range []string{private.URL, allowed.URL} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, sandbox.ErrEndpointRefused) {
			t.Fatalf("GET %s = %v, want it refused", target, err)
		}
	}
}

// A proxy resolves the names it is given, so what needs no resolving is all
// that is refused before it, in every spelling a resolver reads.
func TestEndpointDialThroughAProxyRefusesWhatNeedsNoResolving(t *testing.T) {
	policy := sandbox.EndpointPolicy{Proxy: func(string) (*url.URL, error) {
		return &url.URL{Scheme: "http", Host: "proxy.example:3128"}, nil
	}}
	dialed := errors.New("dialed the proxy")
	dial := policy.Dial(nil, func(context.Context, string, string) (net.Conn, error) { return nil, dialed })
	for _, addr := range []string{
		"10.0.0.1:443", "2130706433:80", "127.1:80", "0x7f.0.0.1:80", "[64:ff9b::a00:1]:80",
		"localhost:80", "LocalHost.:80", "api.localhost:80", ":80",
	} {
		if _, err := dial(t.Context(), "tcp", addr); !errors.Is(err, sandbox.ErrEndpointRefused) {
			t.Errorf("dial %s = %v, want it refused", addr, err)
		}
	}
	if _, err := dial(t.Context(), "tcp", "example.com:443"); !errors.Is(err, dialed) {
		t.Errorf("dial example.com:443 = %v, want the proxy dialed", err)
	}
}
