package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A hard stop of the pool's host can keep an entry's rename and lose the end
// of its body. The entry on disk is then shorter than what was stored, and a
// hit would replay it as a whole 200 under the digest of the full body.
func TestEntryCutShortOnDiskIsNotServedAfterRestart(t *testing.T) {
	const body = "layer-bytes"
	sum := sha256.Sum256([]byte(body))
	req := newCacheTestRequest(t, "https://registry.example.com/v2/app/blobs/sha256:"+hex.EncodeToString(sum[:]))

	cases := []struct {
		name string
		// keep returns how many bytes of the entry file survive.
		keep func(raw string) int
	}{
		{"part of the body", func(raw string) int { return len(raw) - 4 }},
		{"header line only", func(raw string) int { return strings.IndexByte(raw, '\n') + 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 4096, ContentAware: true}
			c, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			key := c.Matcher().GenerateKey(req)
			storeEntry(t, c, key, body)
			path := filepath.Join(cfg.Dir, cacheKey(key))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, int64(tc.keep(string(raw)))); err != nil {
				t.Fatal(err)
			}

			restarted, err := New(cfg)
			if err != nil {
				t.Fatalf("New() after restart error = %v", err)
			}
			entry, err := restarted.Get(key)
			if err == nil {
				resp := RestoreResponse(entry, req)
				defer resp.Body.Close()
				got, _ := io.ReadAll(resp.Body)
				t.Fatalf("Get() served %d with Content-Length %s, Docker-Content-Digest %s and body %q, want nothing served: %q was stored",
					resp.StatusCode, resp.Header.Get("Content-Length"), resp.Header.Get("Docker-Content-Digest"), got, body)
			}
		})
	}
}

// Older releases wrote the sidecar without a sync. A sidecar that lost its key
// names no entry, so the entry beside it can never be found, and evicting it by
// the wrong key would leave its file on disk.
func TestEntryWhoseSidecarWasCutShortIsReclaimedAtStartup(t *testing.T) {
	cfg := Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 4096, ContentAware: true}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
	storeEntry(t, c, key, "layer-bytes")
	path := filepath.Join(cfg.Dir, cacheKey(key))
	if err := os.Truncate(path+metaSuffix, 0); err != nil {
		t.Fatal(err)
	}

	restarted, err := New(cfg)
	if err != nil {
		t.Fatalf("New() after restart error = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("an entry whose sidecar lost its key survived startup (stat error = %v)", err)
	}
	if size := restarted.Stats().CurrentSize; size != 0 {
		t.Errorf("CurrentSize = %d, want 0 once the entry is reclaimed", size)
	}
}

// A file can also lose its end while the proxy runs. Neither a hit nor an audit
// read may present what is left as the stored body, and the file must not stay
// on disk once the index has forgotten it.
func TestEntryCutShortWhileRunningIsNotServed(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep func(size int64) int64
	}{
		{"last byte of the body", func(size int64) int64 { return size - 1 }},
		{"part of the header line", func(int64) int64 { return 10 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 4096, ContentAware: true})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
			storeEntry(t, c, key, "layer-bytes")
			path := filepath.Join(dir, cacheKey(key))
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, tc.keep(info.Size())); err != nil {
				t.Fatal(err)
			}

			if _, err := c.OpenBody(key); !errors.Is(err, ErrMiss) {
				t.Errorf("OpenBody() error = %v, want ErrMiss", err)
			}
			if _, err := c.Get(key); !errors.Is(err, ErrMiss) {
				t.Errorf("Get() error = %v, want ErrMiss", err)
			}
			if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
				t.Errorf("the refused entry left %v on disk (err %v), want nothing", left, err)
			}
			if size := c.Stats().CurrentSize; size != 0 {
				t.Errorf("CurrentSize = %d, want 0", size)
			}
		})
	}
}

// Releases up to v0.21.0-rc.2 answer a hit with the status and the headers in
// the header line. They read these entries after a rollback, or while they drain
// during an upgrade, so the names and the status must stay as they expect.
func TestStoredEntryIsReadableByOlderReleases(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 4096, ContentAware: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
	storeEntry(t, c, key, "layer-bytes")
	raw, err := os.ReadFile(filepath.Join(dir, cacheKey(key)))
	if err != nil {
		t.Fatal(err)
	}
	line, body, _ := bytes.Cut(raw, []byte("\n"))
	// The header as those releases declare it.
	var header struct {
		StatusCode int
		Headers    http.Header
		CachedAt   time.Time
	}
	if err := json.Unmarshal(line, &header); err != nil {
		t.Fatalf("header line %q: %v", line, err)
	}
	if header.StatusCode != http.StatusOK || header.Headers.Get("Content-Type") != "application/octet-stream" || header.CachedAt.IsZero() {
		t.Errorf("an older release reads %+v, want status 200, the Content-Type and the time", header)
	}
	if string(body) != "layer-bytes" {
		t.Errorf("an older release reads body %q, want layer-bytes", body)
	}
}

// The header line is written before the body and again at commit, over itself.
// A line whose length depended on the size would overwrite the body.
func TestHeaderLineLengthDoesNotDependOnTheBodySize(t *testing.T) {
	var header entryHeader
	want, err := header.line(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{9, 10, 20 << 30, math.MaxInt64} {
		line, err := header.line(size)
		if err != nil {
			t.Fatal(err)
		}
		if len(line) != len(want) {
			t.Errorf("the line for %d bytes is %d long, want %d", size, len(line), len(want))
		}
	}
}

// A hard stop under an older release can leave a file of the full length that
// holds only zeros. Finding no header line must not read the whole file.
func TestHeaderLineIsReadUpToALimit(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 1 << 40, ContentAware: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
	line := append(bytes.Repeat([]byte(" "), maxHeaderLine), `{"BodySize":0}`+"\n"...)
	if err := os.WriteFile(filepath.Join(dir, cacheKey(key)), line, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := c.openEntry(key); !errors.Is(err, errNotWhole) {
		t.Fatalf("openEntry() error = %v, want errNotWhole", err)
	}
}

// The origin picks the media type in the header line. An entry with a line too
// long to read back must not be stored, or its audit row would name a body that
// nothing can open.
func TestEntryWithTooLongAHeaderLineIsNotStored(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 1 << 20, ContentAware: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
	header := http.Header{"Content-Type": []string{"application/vnd.oci." + strings.Repeat("a", maxHeaderLine)}}
	if _, err := c.BeginStreamingPut(key, &http.Response{StatusCode: http.StatusOK, Header: header}); err == nil {
		t.Fatal("BeginStreamingPut() accepted a header line no read can open")
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("the refused store left %v on disk (err %v), want nothing", left, err)
	}
}

// Commit can fail after its rename, when the directory cannot be synced. The
// store counts the entry only when the file in place is its own.
func TestPublishedTellsAStoresOwnEntryFromAnother(t *testing.T) {
	c, err := New(Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 4096, ContentAware: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
	put := beginEntry(t, c, key, "layer-bytes")
	staged, err := put.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if put.published(staged) {
		t.Error("published() before any store of the key, want false")
	}
	storeEntry(t, c, key, "layer-bytes")
	if put.published(staged) {
		t.Error("published() with another store's entry in place, want false")
	}
	if err := put.file.Commit(); err != nil {
		t.Fatal(err)
	}
	if !put.published(staged) {
		t.Error("published() with its own entry in place, want true")
	}
}

// A new proxy starts beside a draining one of an older release. The entries
// that release stored record no length, so they are deleted at once. The new
// proxy leaves the sidecar, which a store in progress may have just written.
func TestSuccessorStartDeletesEntriesThatAreNotWhole(t *testing.T) {
	dir := t.TempDir()
	key := (&Matcher{}).GenerateKey(cacheableRequest(t, "a"))
	writeOldEntry(t, dir, key, http.Header{}, "layer")
	path := filepath.Join(dir, cacheKey(key))

	c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 4096, ContentAware: true, Handover: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("an entry with no recorded length survived the start (stat error = %v)", err)
	}
	if _, err := os.Stat(path + metaSuffix); err != nil {
		t.Errorf("the start deleted a sidecar the draining proxy may need: %v", err)
	}
	if err := c.FinishHandover(); err != nil {
		t.Fatalf("FinishHandover() error = %v", err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("the end of the handover left %v (err %v), want nothing", left, err)
	}
}

// A store that ends, either way, is no longer listed as in progress.
func TestEndedStoresAreNotListedAsStaged(t *testing.T) {
	c, err := New(Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 4096, ContentAware: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
	committed, aborted := beginEntry(t, c, key, "layer"), beginEntry(t, c, key, "layer")
	if len(c.staged) != 2 {
		t.Fatalf("staged = %v, want both stores", c.staged)
	}
	if err := committed.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := aborted.Abort(); err != nil {
		t.Fatal(err)
	}
	if len(c.staged) != 0 {
		t.Errorf("staged = %v once both stores ended, want none", c.staged)
	}
}
