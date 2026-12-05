package sandboxruntime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/client"
)

// Stopping a sandbox whose container has already exited is a no-op: Docker
// answers the stop 304 and emits no event, so no watch will ever report the
// sandbox stopped again. The stop must not leave it reading as stopping until
// the next full sync.
func TestStopOfAStoppedSandboxDoesNotLeaveItStopping(t *testing.T) {
	var stops atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"ctr-1"}]`))
		case strings.HasSuffix(r.URL.Path, "/containers/ctr-1/json"):
			_, _ = w.Write([]byte(`{"Id":"ctr-1","Config":{"Labels":{"` + sandboxLabelSandbox + `":"sbx_1"}},"State":{"Status":"exited","Running":false}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/ctr-1/stop"):
			// dockerd's answer to a stop of a container that is not running.
			stops.Add(1)
			w.WriteHeader(http.StatusNotModified)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	runtime := testDockerRuntime(&DockerSandboxRuntime{client: cli, root: withTestRoot(t), projectID: "proj_a", poolID: "pool_a"})

	var mu sync.Mutex
	var published []string
	runtime.statePublisher.Store(func(_ context.Context, batch SandboxStateBatch) error {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range batch.States {
			published = append(published, s.State)
		}
		return nil
	})

	if err := runtime.StopSandbox(context.Background(), "sbx_1", nil); err != nil {
		t.Fatalf("StopSandbox = %v, want nil for a sandbox already stopped", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := len(published); n > 0 && published[n-1] == StateStopping {
		t.Fatalf("published states = %v; a stop of a stopped sandbox left it reading as %s", published, StateStopping)
	}
	// The stop is a no-op: no state change, and nothing asked of dockerd.
	if len(published) > 0 {
		t.Fatalf("published states = %v, want none for a stop of a stopped sandbox", published)
	}
	if n := stops.Load(); n != 0 {
		t.Fatalf("container stops = %d, want 0 for a container already exited", n)
	}
}
