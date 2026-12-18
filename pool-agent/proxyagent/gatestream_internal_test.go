package proxyagent

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A file transfer and an exec attach are streams by every path a caller of this
// release or an earlier one sends them on.
func TestGateStreamMatchesEveryPathOfAStream(t *testing.T) {
	const box = "/projects/default/sandboxes/child"
	for _, test := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/api" + box + "/agent/execs/primary/attach", true},
		{http.MethodPost, "/api" + box + "/agent/execs/primary/attach", true},
		{http.MethodGet, "/api" + box + "/execs/primary/attach", true},
		{http.MethodGet, "/api" + box + "/agent/files/content", true},
		{http.MethodPut, "/api" + box + "/agent/files/archive", true},
		{http.MethodGet, "/api" + box + "/files/content", true},
		{http.MethodPut, "/api" + box + "/files/archive", true},
		{http.MethodGet, "/api" + box + "/agent/execs", false},
		{http.MethodGet, "/api" + box + "/agent/files/list", false},
		{http.MethodPost, "/api" + box + "/agent/agent/files/content", false},
	} {
		r := httptest.NewRequestWithContext(t.Context(), test.method, "https://"+GateHost+test.path, nil)
		if got := gateStream(r); got != test.want {
			t.Errorf("%s %s: stream = %v, want %v", test.method, test.path, got, test.want)
		}
	}
}
