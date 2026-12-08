//go:build !windows

package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/health"
)

// healthServer serves /healthz on a Unix socket with whatever the test says
// next, and returns the socket's listen address.
func healthServer(t *testing.T, answer *func(http.ResponseWriter)) string {
	t.Helper()
	path := testSocketPath(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != health.Path {
			http.NotFound(w, r)
			return
		}
		(*answer)(w)
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return "unix://" + path
}

func healthDocument(code int, status string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(health.Status{Status: status})
	}
}

// The probe passes once the server has started: ready, or upgrading its
// pools, which can outlast any container start period. Starting, and an
// answer that is not a Discobox health document, fail it.
func TestHealthProbePassesOnceStarted(t *testing.T) {
	var answer func(http.ResponseWriter)
	socket := healthServer(t, &answer)
	// iroh is listed first and skipped: the probe has no identity to dial it.
	listen := []string{"iroh://", socket}
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter)
		want   string
	}{
		{"ready", healthDocument(http.StatusOK, health.StatusReady), ""},
		{"starting", healthDocument(http.StatusServiceUnavailable, health.StatusStarting), "the server is starting"},
		{"upgrading pools", healthDocument(http.StatusServiceUnavailable, health.StatusUpgradingPools), ""},
		{"unknown status", healthDocument(http.StatusOK, "unknown"), "the server is unknown"},
		{"not a Discobox server", func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }, "not a Discobox server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer = tc.answer
			err := probeHealthy(t.Context(), listen)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("probe failed: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("probe error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestHealthProbeFailsWithNothingToAsk(t *testing.T) {
	if err := probeHealthy(t.Context(), []string{"unix://" + testSocketPath(t)}); err == nil {
		t.Fatal("probe passed with no server listening")
	}
	if err := probeHealthy(t.Context(), []string{"iroh://"}); err == nil || !strings.Contains(err.Error(), "unix://") {
		t.Fatalf("probe with only iroh listeners: %v", err)
	}
}
