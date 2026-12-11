package wire

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// A request to a stand-in goes to the edge's URL: its host, its path before
// the request's, and its query before the request's own; the scheme stays.
func TestToEdgeURL(t *testing.T) {
	for _, tc := range []struct{ edge, request, want, host string }{
		{"https://8080-tok.proxy.example", "http://stand.in/healthz", "http://8080-tok.proxy.example/healthz", "8080-tok.proxy.example"},
		{"https://edge.example/", "http://stand.in/a?b=1", "http://edge.example/a?b=1", "edge.example"},
		{"https://edge.example/p/tok/", "http://stand.in/a%2Fb", "http://edge.example/p/tok/a%2Fb", "edge.example"},
		{"https://edge.example/p%20q/", "http://stand.in/a", "http://edge.example/p%20q/a", "edge.example"},
		{"https://edge.example:8443/?t=tok", "http://stand.in/a?b=1", "http://edge.example:8443/a?t=tok&b=1", "edge.example:8443"},
		{"https://edge.example/?t=tok", "http://stand.in/a", "http://edge.example/a?t=tok", "edge.example"},
	} {
		edge, err := url.Parse(tc.edge)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.request, nil)
		ToEdgeURL(req, edge)
		if got := req.URL.String(); got != tc.want {
			t.Errorf("ToEdgeURL(%s, %s) = %s, want %s", tc.request, tc.edge, got, tc.want)
		}
		if req.Host != tc.host {
			t.Errorf("ToEdgeURL(%s, %s) Host = %s, want %s", tc.request, tc.edge, req.Host, tc.host)
		}
	}
}

// An error that names a signed URL's host, or its token anywhere, names the
// stand-in and a mark instead, and is still what it was underneath.
func TestHideEdgeURL(t *testing.T) {
	const token = "s1gned"
	edge, err := url.Parse("https://8080-" + token + ".proxy.example:443/?t=" + token)
	if err != nil {
		t.Fatal(err)
	}
	dnsErr := &net.DNSError{Err: "no such host", Name: "8080-" + token + ".proxy.example", IsNotFound: true}
	wrapped := &url.Error{Op: "Get", URL: "https://pool-machine.invalid/healthz", Err: HideEdgeURL(&net.OpError{Op: "dial", Net: "tcp", Err: dnsErr}, edge, token, "https://pool-machine.invalid")}
	text := wrapped.Error()
	if strings.Contains(text, token) || !strings.Contains(text, "pool-machine.invalid") {
		t.Fatalf("hidden error = %q, want the stand-in named and no token", text)
	}
	var found *net.DNSError
	if !errors.As(wrapped, &found) || !found.IsNotFound {
		t.Fatalf("hidden error lost what it was: %v", wrapped)
	}
	if HideEdgeURL(nil, edge, token, "https://pool-machine.invalid") != nil {
		t.Fatal("a nil error was not nil")
	}
	if got := HideEdgeURL(errors.New("refused at https://edge.example/?t="+token), edge, token, "https://pool-machine.invalid").Error(); strings.Contains(got, token) {
		t.Fatalf("a token outside the host stayed: %q", got)
	}
}

// A timeout hidden is still a timeout to url.Error, which asks the error it
// holds alone: a caller tells an agent slow to answer from one not there by
// it.
func TestHideEdgeURLKeepsATimeout(t *testing.T) {
	edge, err := url.Parse("https://8080-tok.proxy.example")
	if err != nil {
		t.Fatal(err)
	}
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	wrapped := &url.Error{Op: "Get", URL: "https://pool-machine.invalid/", Err: HideEdgeURL(timeout, edge, "tok", "https://pool-machine.invalid")}
	if !wrapped.Timeout() {
		t.Fatal("a hidden timeout is not a timeout")
	}
	refused := &url.Error{Op: "Get", URL: "https://pool-machine.invalid/", Err: HideEdgeURL(errors.New("refused"), edge, "tok", "https://pool-machine.invalid")}
	if refused.Timeout() || refused.Temporary() {
		t.Fatal("a hidden error that is no timeout is one")
	}
}
