package sandboxruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
)

// #1886: a server shutdown killed the pool VM part of the way through an
// archive's container removal. Docker came back listing the container dead,
// its writable layer already released, so reading its working root fails. The
// archive retried after the restart removes it and archives the box, rather
// than failing on that read every time.
func TestArchiveRemovesADeadContainerWithNoLayer(t *testing.T) {
	var (
		mu      sync.Mutex
		removed bool
	)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(req.URL.Path, "/containers/json"):
			list := []map[string]any{}
			if !removed {
				list = append(list, map[string]any{"Id": "ctr_dead"})
			}
			_ = json.NewEncoder(w).Encode(list)
		case strings.HasSuffix(req.URL.Path, "/containers/ctr_dead/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     "ctr_dead",
				"State":  map[string]any{"Status": "dead", "Dead": true},
				"Config": map[string]any{"Labels": map[string]string{sandboxLabelSandbox: "sbx_1"}},
			})
		case strings.HasSuffix(req.URL.Path, "/containers/ctr_dead/logs"):
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(req.URL.Path, "/containers/ctr_dead/archive"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"RWLayer of container ctr_dead is unexpectedly nil"}`))
		case req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/containers/ctr_dead"):
			removed = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected Docker call: %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer daemon.Close()
	docker, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(daemon.URL, "http://")), client.WithHTTPClient(daemon.Client()))
	if err != nil {
		t.Fatal(err)
	}
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), client: docker, projectID: "proj_1", poolID: "pool_1"})
	root := r.sandboxRoot("sbx_1")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := r.ArchiveSandbox(context.Background(), "sbx_1"); err != nil {
		t.Fatalf("archive a sandbox whose container is dead with no layer: %v", err)
	}
	mu.Lock()
	gone := removed
	mu.Unlock()
	if !gone {
		t.Fatal("the dead container was not removed")
	}
	if _, err := os.Stat(sandboxArchiveMarkerPath(root)); err != nil {
		t.Fatalf("sandbox not marked archived: %v", err)
	}
	if _, err := os.Stat(r.workingRootStashPath("sbx_1")); !os.IsNotExist(err) {
		t.Fatalf("a stash was written (%v), want none", err)
	}
}
