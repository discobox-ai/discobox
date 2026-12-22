package secretswatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/discobox-ai/discobox/sandbox-agent/sharedfile"
)

// Files that are replaced while the watch is being added do not stop it from
// starting. This runs the backend's own Add, so on macOS it covers the lstat
// that fails when the temp file is renamed away. The writer pauses between
// replacements, as real writers do, so that losing every attempt in one round
// is not a realistic outcome.
func TestWatchDirStartsWhileAFileIsBeingReplaced(t *testing.T) {
	dir := t.TempDir()
	metadata := filepath.Join(dir, "metadata.json")
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			if err := os.WriteFile(metadata+".tmp", []byte(`{}`), 0o600); err != nil {
				t.Error(err)
				return
			}
			if err := sharedfile.Retry(func() error { return os.Rename(metadata+".tmp", metadata) }, 0); err != nil {
				t.Error(err)
				return
			}
		}
	})
	defer writer.Wait()
	defer close(stop)

	failed := 0
	add := func(watcher *fsnotify.Watcher, dir string) error {
		err := watcher.Add(dir)
		if err != nil {
			failed++
		}
		return err
	}
	// Bounded by time rather than by rounds: a round takes about 10ms with
	// inotify, whose Close is slow, and far less with kqueue.
	rounds := 0
	for start := time.Now(); time.Since(start) < 2*time.Second; rounds++ {
		watcher, err := watchDir(context.Background(), dir, add)
		if err != nil {
			t.Fatalf("watchDir: %v", err)
		}
		if err := watcher.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("Add failed %d times in %d rounds", failed, rounds)
}

// errEntryGone is the error kqueue's Add returns when an entry is renamed away
// between listing the directory and calling lstat on the entry.
var errEntryGone = fmt.Errorf("%q: %w", "metadata.json.tmp",
	&fs.PathError{Op: "lstat", Path: "metadata.json.tmp", Err: fs.ErrNotExist})

// The update whose rename made Add fail sent no event to the watch that
// replaced it, so it has to be read once that watch is in place.
func TestAChangeThatBreaksAddIsReadOnceTheWatchStarts(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets.json")
	w := &Watcher{path: secrets, metadataPath: filepath.Join(dir, "metadata.json"), onError: func(err error) { t.Errorf("watch reported %v", err) }}
	added := 0
	add := func(watcher *fsnotify.Watcher, dir string) error {
		added++
		if added == 1 {
			if err := os.WriteFile(secrets, []byte(`{"TOKEN":"sentinel"}`), 0o600); err != nil {
				t.Error(err)
			}
			return errEntryGone
		}
		return watcher.Add(dir)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.run(ctx, add)
	}()
	// Shorter than backstopInterval, which would read the change anyway.
	deadline := time.Now().Add(backstopInterval / 2)
	for w.Env()["TOKEN"] != "sentinel" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := w.Env()["TOKEN"]; got != "sentinel" {
		t.Fatalf("env = %v", w.Env())
	}
	if added != 2 {
		t.Fatalf("Add was called %d times, want 2", added)
	}
}

// Only a vanished entry is worth another try, and only so many times: the
// directory itself may be what is missing.
func TestWatchDirGivesUp(t *testing.T) {
	for _, test := range []struct {
		name  string
		err   error
		tries int
	}{
		{"vanished every time", errEntryGone, watchAttempts},
		{"permission", fs.ErrPermission, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			used := map[*fsnotify.Watcher]bool{}
			watcher, err := watchDir(context.Background(), t.TempDir(), func(watcher *fsnotify.Watcher, _ string) error {
				used[watcher] = true
				return test.err
			})
			if watcher != nil || !errors.Is(err, test.err) {
				t.Fatalf("watchDir = %v, %v", watcher, err)
			}
			if len(used) != test.tries {
				t.Fatalf("watchDir used %d watchers, want %d", len(used), test.tries)
			}
		})
	}
}
