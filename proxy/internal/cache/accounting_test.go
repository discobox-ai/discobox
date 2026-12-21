package cache

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Requests that miss on one key at the same moment each stream and commit an
// entry of their own. The last rename wins, so the cache holds one entry and
// must count one.
func TestOverlappingStoresOfOneKeyCountItOnce(t *testing.T) {
	const stores = 5
	dir := t.TempDir()
	c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 4000, Patterns: []string{`.*`}})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(newCacheTestRequest(t, "https://example.com/layer"))
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}}

	// Every store begins before any commits, as overlapping misses do.
	puts := make([]*StreamingPut, stores)
	for i := range puts {
		if puts[i], err = c.BeginStreamingPut(key, resp); err != nil {
			t.Fatalf("BeginStreamingPut() error = %v", err)
		}
		if _, err := puts[i].Write([]byte(strings.Repeat("x", 1024))); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
	}
	for i, put := range puts {
		if err := put.Commit(); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, cacheKey(key)))
		if err != nil {
			t.Fatalf("after commit %d the entry is gone from disk: %v (stats %+v)", i+1, err, c.Stats())
		}
		if got := c.Stats().CurrentSize; got != info.Size() {
			t.Errorf("after commit %d CurrentSize = %d, want %d, the one entry on disk", i+1, got, info.Size())
		}
	}

	entry, err := c.Get(key)
	if err != nil {
		t.Fatalf("Get() error = %v, want the stored entry (stats %+v)", err, c.Stats())
	}
	entry.Body.Close()
}

// Commits of one key that run at the same time can carry bodies of different
// sizes when the key names no digest. The size counted must be that of the
// entry whose rename came last.
func TestConcurrentCommitsOfOneKeyCountTheEntryOnDisk(t *testing.T) {
	const rounds, stores = 100, 8
	dir := t.TempDir()
	c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 1 << 20, Patterns: []string{`.*`}})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(newCacheTestRequest(t, "https://example.com/layer"))
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}}

	for round := range rounds {
		puts := make([]*StreamingPut, stores)
		for i := range puts {
			if puts[i], err = c.BeginStreamingPut(key, resp); err != nil {
				t.Fatalf("BeginStreamingPut() error = %v", err)
			}
			if _, err := puts[i].Write([]byte(strings.Repeat("x", 1024*(i+1)))); err != nil {
				t.Fatalf("Write() error = %v", err)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, put := range puts {
			wg.Go(func() {
				<-start
				if err := put.Commit(); err != nil {
					t.Errorf("Commit() error = %v", err)
				}
			})
		}
		close(start)
		wg.Wait()

		info, err := os.Stat(filepath.Join(dir, cacheKey(key)))
		if err != nil {
			t.Fatalf("round %d: the entry is gone from disk: %v (stats %+v)", round, err, c.Stats())
		}
		if got := c.Stats().CurrentSize; got != info.Size() {
			t.Fatalf("round %d: CurrentSize = %d, want %d, the one entry on disk", round, got, info.Size())
		}
	}
}

// Every store of a key shares its sidecar. A store that cannot be published
// must leave the sidecar to the entry another store already published, or the
// next start deletes that entry as unreachable.
func TestFailedCommitKeepsAPublishedEntryAcrossRestart(t *testing.T) {
	cfg := Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 1 << 20, Patterns: []string{`.*`}}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(newCacheTestRequest(t, "https://example.com/layer"))
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}}
	var puts [2]*StreamingPut
	for i := range puts {
		if puts[i], err = c.BeginStreamingPut(key, resp); err != nil {
			t.Fatalf("BeginStreamingPut() error = %v", err)
		}
		if _, err := puts[i].Write([]byte("body")); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
	}
	if err := puts[0].Commit(); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	// A successor proxy's start removes the temporary files of this one. Windows
	// refuses to remove a file that is still open, so the store is pointed at a
	// name that does not exist, which fails its rename the same way.
	puts[1].tempPath += "-removed"
	if err := puts[1].Commit(); err == nil {
		t.Fatal("Commit() of a store whose file is gone succeeded")
	}

	restarted, err := New(cfg)
	if err != nil {
		t.Fatalf("New() after restart error = %v", err)
	}
	entry, err := restarted.Get(key)
	if err != nil {
		t.Fatalf("Get() after restart error = %v, want the published entry", err)
	}
	entry.Body.Close()
}
