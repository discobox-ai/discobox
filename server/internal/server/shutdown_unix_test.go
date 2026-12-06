//go:build !windows

package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
)

// serveShutdownRoute serves POST /shutdown on a unix socket the way Run does,
// and returns the socket's endpoint and a channel closed once the route asks
// the server to stop.
func serveShutdownRoute(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	raw := "unix://" + testSocketPath(t)
	listener, display, cleanup, err := endpoint.Listen(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	stopped := make(chan struct{})
	httpServer := newTestHTTPServer()
	mux := http.NewServeMux()
	mux.Handle("POST /shutdown", shutdownRoute(func(context.Context) error {
		close(stopped)
		return nil
	}))
	httpServer.Handler = mux
	t.Cleanup(func() { _ = httpServer.Close() })
	serving := &serveGroup{server: httpServer}
	serving.serve([]serverListener{{Listener: listener, display: display}})
	return raw, stopped
}

func waitStopped(t *testing.T, stopped <-chan struct{}) {
	t.Helper()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the shutdown route never stopped the server")
	}
}

// A server taking over names itself, the listener the request came in on,
// and the process that sent it.
func TestShutdownRouteLogsATakeover(t *testing.T) {
	logs := captureLog(t)
	t.Setenv("DISCOBOX_SERVER_HANDOFF", "unix:///run/discobox.sock")
	raw, stopped := serveShutdownRoute(t)

	if !requestEndpointShutdown(context.Background(), raw, takeoverShutdownReason("needs data directory /data")) {
		t.Fatal("requestEndpointShutdown() = false, want the request accepted")
	}
	waitStopped(t, stopped)

	reason := "is starting and needs data directory /data, handing off unix:///run/discobox.sock from a CLI replacing an older server"
	want := fmt.Sprintf("shutting down: asked to over the API on %s by process %d: \"server ", raw, os.Getpid())
	got := logs.String()
	if !strings.Contains(got, want) || !strings.Contains(got, reason) {
		t.Fatalf("log = %q, want %q … %q", got, want, reason)
	}
	// The route logs before it stops anything.
	if first := strings.SplitN(got, "\n", 2)[0]; !strings.HasPrefix(first, "shutting down: asked to over the API") {
		t.Fatalf("first log line = %q, want the shutdown request", first)
	}
}

// A caller older than this server sends no reason; the request is still
// logged. A reason is quoted, as the caller's text it is.
func TestShutdownRouteLogsWithoutAReasonAndQuotesOne(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{"", ", which gave no reason\n"},
		{`say "now"`, `: "say \"now\""` + "\n"},
	} {
		logs := captureLog(t)
		raw, stopped := serveShutdownRoute(t)
		if !requestEndpointShutdown(context.Background(), raw, tc.reason) {
			t.Fatal("requestEndpointShutdown() = false, want the request accepted")
		}
		waitStopped(t, stopped)
		if got := strings.SplitAfter(logs.String(), "\n")[0]; !strings.HasSuffix(got, tc.want) {
			t.Errorf("reason %q: log = %q, want its first line to end %q", tc.reason, got, tc.want)
		}
	}
}
