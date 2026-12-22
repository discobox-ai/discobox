package cache

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// entryBytesOnDisk is the size of every published entry in dir, without the
// sidecars and temporary files CurrentSize does not count.
func entryBytesOnDisk(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || strings.HasSuffix(path, metaSuffix) || fsdurable.IsStaged(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		t.Fatalf("read cache dir: %v", err)
	}
	return total
}

// While a pool hands over, the draining proxy and its successor each have a
// Cache on one directory. What the draining one stores after the successor
// has started must count against the successor's ceiling once it has exited.
func TestSuccessorCountsWhatTheDrainingCacheStores(t *testing.T) {
	cfg := Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 4000, ContentAware: true}
	draining, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	cfg.Handover = true
	successor, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	body := strings.Repeat("x", 1024)
	for _, digest := range []string{"a", "b", "c"} {
		storeEntry(t, draining, draining.Matcher().GenerateKey(cacheableRequest(t, digest)), body)
	}
	if err := successor.FinishHandover(); err != nil {
		t.Fatalf("FinishHandover() error = %v", err)
	}
	if got, want := successor.Stats().CurrentSize, entryBytesOnDisk(t, cfg.Dir); got != want {
		t.Errorf("after the draining cache stored, successor CurrentSize = %d, want %d, the entries on disk", got, want)
	}

	for _, digest := range []string{"d", "e", "f"} {
		storeEntry(t, successor, successor.Matcher().GenerateKey(cacheableRequest(t, digest)), body)
	}
	onDisk := entryBytesOnDisk(t, cfg.Dir)
	if got := successor.Stats().CurrentSize; got != onDisk {
		t.Errorf("after the successor stored, its CurrentSize = %d, want %d, the entries on disk", got, onDisk)
	}
	if onDisk > cfg.MaxSizeBytes {
		t.Errorf("the entries on disk take %d bytes, over the %d ceiling", onDisk, cfg.MaxSizeBytes)
	}
}

// handoverCaches returns the caches of a draining proxy and of the successor
// that started beside it, on one directory.
func handoverCaches(t *testing.T) (draining, successor *Cache, cfg Config) {
	t.Helper()
	cfg = Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 1 << 20, ContentAware: true}
	draining, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	beside := cfg
	beside.Handover = true
	successor, err = New(beside)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return draining, successor, cfg
}

func beginEntry(t *testing.T, c *Cache, key, body string) *StreamingPut {
	t.Helper()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}}
	put, err := c.BeginStreamingPut(key, resp)
	if err != nil {
		t.Fatalf("BeginStreamingPut() error = %v", err)
	}
	if _, err := put.Write([]byte(body)); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	return put
}

func wantEntry(t *testing.T, c *Cache, key string) {
	t.Helper()
	entry, err := c.Get(key)
	if err != nil {
		t.Fatalf("Get(%s) error = %v, want the stored entry", key, err)
	}
	_ = entry.Body.Close()
}

// The successor starts while the draining proxy is storing a response. The
// store must still be published, and served by the successor afterwards.
func TestSuccessorStartKeepsTheDrainingCachesStoresInProgress(t *testing.T) {
	cfg := Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 1 << 20, ContentAware: true}
	draining, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := draining.Matcher().GenerateKey(cacheableRequest(t, "a"))
	put := beginEntry(t, draining, key, "layer")
	// Commit has written this key's sidecar and not yet renamed its entry.
	if err := os.WriteFile(filepath.Join(cfg.Dir, cacheKey(key)+metaSuffix), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg.Handover = true
	successor, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, cacheKey(key)+metaSuffix)); err != nil {
		t.Errorf("the successor's start deleted the draining cache's sidecar: %v", err)
	}
	if err := put.Commit(); err != nil {
		t.Fatalf("the draining cache's Commit() after the successor started: %v", err)
	}
	if err := successor.FinishHandover(); err != nil {
		t.Fatalf("FinishHandover() error = %v", err)
	}
	wantEntry(t, successor, key)
}

// What the draining proxy left incomplete as it exited goes, and what the
// successor is storing at that moment stays.
func TestFinishHandoverDeletesOnlyTheDrainingCachesIncompleteEntries(t *testing.T) {
	draining, successor, cfg := handoverCaches(t)
	keyOf := func(digest string) string { return successor.Matcher().GenerateKey(cacheableRequest(t, digest)) }
	left := beginEntry(t, draining, keyOf("a"), "half a layer")
	// Its process has exited, which closed the file.
	if err := left.file.Close(); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(cfg.Dir, cacheKey(keyOf("b"))+metaSuffix)
	if err := os.WriteFile(stray, []byte(keyOf("b")), 0o600); err != nil {
		t.Fatal(err)
	}
	halfWritten := filepath.Join(cfg.Dir, cacheKey(keyOf("d")))
	for path, body := range map[string]string{halfWritten: "{}\nlayer", halfWritten + metaSuffix: "sha256:dd"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	own := beginEntry(t, successor, keyOf("c"), "layer")

	if err := successor.FinishHandover(); err != nil {
		t.Fatalf("FinishHandover() error = %v", err)
	}
	for _, path := range []string{left.file.Name(), stray, halfWritten, halfWritten + metaSuffix} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived the end of the handover", filepath.Base(path))
		}
	}
	if err := own.Commit(); err != nil {
		t.Fatalf("Commit() of the successor's own store: %v", err)
	}
	wantEntry(t, successor, keyOf("c"))
	if got, want := successor.Stats().CurrentSize, entryBytesOnDisk(t, cfg.Dir); got != want {
		t.Errorf("CurrentSize = %d, want %d, the entries on disk", got, want)
	}
}

// The draining proxy can replace, evict, or take the sidecar of an entry the
// successor has already counted.
func TestFinishHandoverCorrectsEntriesAlreadyCounted(t *testing.T) {
	draining, successor, cfg := handoverCaches(t)
	keyOf := func(digest string) string { return successor.Matcher().GenerateKey(cacheableRequest(t, digest)) }
	replaced, evicted, orphaned := keyOf("a"), keyOf("b"), keyOf("c")
	for _, key := range []string{replaced, evicted, orphaned} {
		storeEntry(t, successor, key, "layer")
	}
	storeEntry(t, draining, replaced, "a longer layer")
	draining.removeEntryFiles(cacheKey(evicted))
	if err := os.Remove(filepath.Join(cfg.Dir, cacheKey(orphaned)+metaSuffix)); err != nil {
		t.Fatal(err)
	}

	if err := successor.FinishHandover(); err != nil {
		t.Fatalf("FinishHandover() error = %v", err)
	}
	if got, want := successor.Stats().CurrentSize, entryBytesOnDisk(t, cfg.Dir); got != want {
		t.Errorf("CurrentSize = %d, want %d, the entries on disk", got, want)
	}
	if successor.index.exists(evicted) {
		t.Error("the entry the draining cache evicted is still indexed")
	}
	restarted, err := New(cfg)
	if err != nil {
		t.Fatalf("New() after restart error = %v", err)
	}
	wantEntry(t, restarted, replaced)
	wantEntry(t, restarted, orphaned)
}

// A store that fails to publish must leave the sidecar, since the other proxy
// can publish an entry of the same key at any moment.
func TestFailedCommitLeavesTheSidecarForTheOtherCache(t *testing.T) {
	draining, successor, cfg := handoverCaches(t)
	key := draining.Matcher().GenerateKey(cacheableRequest(t, "a"))
	failing := beginEntry(t, draining, key, "layer")
	// A directory in the entry's place fails the rename on every platform.
	occupied := filepath.Join(cfg.Dir, cacheKey(key))
	if err := os.Mkdir(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := failing.Commit(); err == nil {
		t.Fatal("Commit() succeeded over a directory in the entry's place")
	}
	if err := os.Remove(occupied); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, cacheKey(key)+metaSuffix)); err != nil {
		t.Errorf("a failed Commit() deleted the sidecar every store of the key shares: %v", err)
	}
	storeEntry(t, successor, key, "layer")
	wantEntry(t, successor, key)
}
