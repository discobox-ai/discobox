package cli

import (
	"net"
	"net/http"
	"net/url"
	"testing"
)

// The address deadServer hands out stays out of reach of every other listener
// for the test's life: a test server started after it must never be given it,
// or the "dead" server answers.
func TestDeadServerKeepsItsAddressForTheTest(t *testing.T) {
	down := deadServer(t)
	u, err := url.Parse(down)
	if err != nil {
		t.Fatal(err)
	}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", u.Host)
	if err == nil {
		l.Close()
		t.Fatalf("deadServer() = %s, and a new listener could bind %s: the next test server can be given the dead address", down, u.Host)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, down, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("GET %s = %s, want a failed request", down, resp.Status)
	}
}
