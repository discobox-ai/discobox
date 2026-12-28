package execs

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/x/shorttmp"
)

// Live reads what a running exec's program shows from where it lives: a
// shim's over its socket, a rex run's from the agent's own state. An exec
// that is not running, or whose shim is not there, is given back as it came.
func TestLiveReadsWhatRunningProgramsShow(t *testing.T) {
	socket := filepath.Join(shorttmp.Dir(t), "shim.sock")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	changed := time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC)
	asked := 0
	shim := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"shim","status":"running","title":"vim notes.md","screenChangedAt":"` + changed.Format(time.RFC3339Nano) + `"}`))
	})}
	go func() { _ = shim.Serve(listener) }()
	t.Cleanup(func() { _ = shim.Close() })

	manager, _ := newRexManager(t, &fakeRex{ready: true})
	exited := Exec{ID: "exited", Status: StatusExited, SocketPath: socket, Title: "kept"}
	given := []Exec{
		{ID: "shim", Status: StatusRunning, SocketPath: socket},
		{ID: "rex", Status: StatusRunning, Runtime: RuntimeRex, BlockID: "block-1", StartedAt: &changed},
		{ID: "gone", Status: StatusRunning, SocketPath: filepath.Join(t.TempDir(), "missing.sock")},
		exited,
	}
	got := manager.Live(context.Background(), given)

	if len(got) != len(given) {
		t.Fatalf("Live returned %d execs, want %d", len(got), len(given))
	}
	if got[0].Title != "vim notes.md" || got[0].ScreenChangedAt == nil || !got[0].ScreenChangedAt.Equal(changed) {
		t.Errorf("shim exec = title %q, screen changed %v; want what the shim reports", got[0].Title, got[0].ScreenChangedAt)
	}
	if got[0].Status != StatusRunning || got[0].ID != "shim" {
		t.Errorf("shim exec = %s %s; Live must take only what the program shows", got[0].ID, got[0].Status)
	}
	if got[1].Title != "live title" {
		t.Errorf("rex exec title = %q, want the run's live title", got[1].Title)
	}
	if got[2].Title != "" || got[2].ScreenChangedAt != nil {
		t.Errorf("exec with no shim = %+v, want it as given", got[2])
	}
	if got[3].Title != exited.Title {
		t.Errorf("exited exec title = %q, want it as given", got[3].Title)
	}
	if asked != 1 {
		t.Errorf("the shim was asked %d times, want once: only the running exec on it is read", asked)
	}
	if given[0].Title != "" {
		t.Error("Live changed the list it was given")
	}
}
