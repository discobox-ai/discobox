// Package secretswatch watches the sandbox's resolved-secrets file
// (/run/discobox/secrets/secrets.json) and exposes its current
// envName->sentinel contents, with the per-variable secret metadata written
// beside it (sandboxconfig.SecretMetadataFile, ADR 26-12-03-730). The file is refreshed independently of
// sandbox.json — on grant approval, rotation, or OAuth refresh — so it is
// watched live rather than read once at boot (ADR 0012 §3).
package secretswatch

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/sharedfile"
)

const (
	// DefaultPath is where pool-agent writes the sandbox's resolved secret
	// sentinels: root-owned, mode 0600, readable only by sandbox-agent.
	DefaultPath = "/run/discobox/secrets/secrets.json"
	// DefaultMetadataPath is where the sandbox agent's intake writes the
	// per-variable secret metadata beside it (ADR 26-12-03-730), the same
	// constant its default layout names.
	DefaultMetadataPath = sandboxconfig.SecretMetadataFile

	pollInterval     = 2 * time.Second
	backstopInterval = 30 * time.Second

	// watchAttempts is how many times in all watchDir adds the directory when
	// an entry vanishes during the call, watchRetryDelay apart.
	watchAttempts   = 5
	watchRetryDelay = 20 * time.Millisecond

	// missingTimeout bounds how long a read on Windows waits for a file that
	// is not there: a replace can hide the name for an instant, and a miss
	// read as an answer would drop every secret until the next event. Most
	// misses are a sandbox with no secrets, which pays this on each reload.
	missingTimeout = 20 * time.Millisecond
)

// Watcher exposes the live contents of the secrets file.
type Watcher struct {
	path         string
	metadataPath string
	onError      func(error)

	// reloading serializes reloads, reads and all, so that one which read the
	// files before they were replaced cannot store what it read after one that
	// read them since.
	reloading sync.Mutex

	mu       sync.RWMutex
	env      map[string]string
	metadata map[string]sandboxconfig.SecretMetadata
}

// Watch reads path (or DefaultPath if empty) and the metadata at metadataPath
// (or DefaultMetadataPath), then watches them in the background, stopping when
// ctx is done. It makes path's directory if it is not there. Both are re-read whenever either changes: the intake writes
// the metadata just before the secrets. onError, if set, is called with non-fatal read
// or watch errors; a missing file is not an error (no secrets assigned yet).
func Watch(ctx context.Context, path, metadataPath string, onError func(error)) *Watcher {
	if path == "" {
		path = DefaultPath
	}
	if metadataPath == "" {
		metadataPath = DefaultMetadataPath
	}
	w := &Watcher{path: path, metadataPath: metadataPath, onError: onError}
	w.Reload()
	go w.run(ctx, (*fsnotify.Watcher).Add)
	return w
}

// Env returns the current envName->sentinel map. The caller must not mutate
// the result.
func (w *Watcher) Env() map[string]string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.env
}

// Metadata returns the current envName->secret metadata map. The caller must
// not mutate the result.
func (w *Watcher) Metadata() map[string]sandboxconfig.SecretMetadata {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.metadata
}

// Reload reads both files now, so that Env and Metadata hold what they say
// when it returns. The intake calls it on replacing them, before it publishes
// readiness, which the watch's own event would not beat.
func (w *Watcher) Reload() {
	w.reloading.Lock()
	defer w.reloading.Unlock()
	w.reloadMetadata()
	data, err := sharedfile.ReadFile(w.path, missingTimeout)
	if err != nil {
		if !os.IsNotExist(err) {
			w.report(err)
		}
		w.mu.Lock()
		if os.IsNotExist(err) {
			w.env = nil
		}
		w.mu.Unlock()
		return
	}
	var env map[string]string
	if err := json.Unmarshal(data, &env); err != nil {
		w.report(err)
		return
	}
	w.mu.Lock()
	w.env = env
	w.mu.Unlock()
}

func (w *Watcher) report(err error) {
	if w.onError != nil {
		w.onError(err)
	}
}

func (w *Watcher) run(ctx context.Context, add addFunc) {
	// The file is written atomically (write temp + rename), so watch the
	// containing directory for the rename rather than the file itself.
	watcher, err := watchDir(ctx, filepath.Dir(w.path), add)
	if ctx.Err() != nil {
		if watcher != nil {
			_ = watcher.Close()
		}
		return
	}
	if err != nil {
		w.report(err)
		w.poll(ctx)
		return
	}
	defer watcher.Close()
	// What was written before the watch was on had no event. The rename that
	// makes watchDir try again is one such write.
	w.Reload()

	// Backstop the event stream in case an fsnotify event is dropped.
	ticker := time.NewTicker(backstopInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if name := filepath.Clean(event.Name); name == filepath.Clean(w.path) || name == filepath.Clean(w.metadataPath) {
				w.Reload()
			}
		case watchErr, ok := <-watcher.Errors:
			if !ok {
				return
			}
			// kqueue (macOS) stats each new entry in the watched directory
			// to watch it too, so the temp file a writer renames into place
			// can be gone by then. That is the rename completing, whose own
			// event reloads the file; it is not a failure to report.
			if watchErr != nil && !vanished(watchErr) {
				w.report(watchErr)
			}
			// An error may stand for events that were dropped.
			w.Reload()
		case <-ticker.C:
			w.Reload()
		}
	}
}

// addFunc adds a directory to an fsnotify watcher. It is
// (*fsnotify.Watcher).Add everywhere but in tests, which make it fail the way
// only kqueue does.
type addFunc func(watcher *fsnotify.Watcher, dir string) error

// watchDir returns a watcher on dir. It makes dir first, because the directory
// is not there at boot where /run starts empty. dir is the agent's alone, under
// parents others pass through.
//
// On kqueue (macOS), Add lists the directory and then stats each entry, so it
// fails when a writer renames its temp file away between the two. watchDir then
// tries again, and gives up after watchAttempts in all. Each attempt needs a
// new watcher: the failed Add leaves the directory registered, so a second Add
// on the same watcher succeeds without watching the files in it.
func watchDir(ctx context.Context, dir string, add addFunc) (*fsnotify.Watcher, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			return nil, err
		}
		if err = add(watcher, dir); err == nil {
			return watcher, nil
		}
		_ = watcher.Close()
		if !vanished(err) || attempt == watchAttempts {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(watchRetryDelay):
		}
	}
}

// vanished reports whether a watch error says something was gone when the
// backend went to stat it: a temp file renamed away, or the directory itself.
// From a running watch it is not a failure to report, since the reload that
// follows the error sees the outcome. From Add it means there is no watch yet.
func vanished(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// reloadMetadata reads the metadata file. Missing is none: a pool that sends
// no metadata, or a sandbox whose bindings record none.
func (w *Watcher) reloadMetadata() {
	data, err := sharedfile.ReadFile(w.metadataPath, missingTimeout)
	if os.IsNotExist(err) {
		w.mu.Lock()
		w.metadata = nil
		w.mu.Unlock()
		return
	}
	var metadata map[string]sandboxconfig.SecretMetadata
	if err == nil {
		err = json.Unmarshal(data, &metadata)
	}
	if err != nil {
		w.report(err)
		return
	}
	w.mu.Lock()
	w.metadata = metadata
	w.mu.Unlock()
}

// poll reloads on a fixed interval. It is the fallback when an fsnotify
// watcher cannot be established.
func (w *Watcher) poll(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.Reload()
		}
	}
}
