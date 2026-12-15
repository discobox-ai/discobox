package cache

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A hit replays a fixed shape, whatever the origin that filled the entry sent:
// the digest covers the body alone, and the entry is the whole pool's.
func TestHitReplaysAFixedShape(t *testing.T) {
	c, err := New(Config{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 4096, ContentAware: true})
	if err != nil {
		t.Fatal(err)
	}
	req := cacheableRequest(t, "a")
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{
		"Content-Type":          []string{"application/vnd.oci.image.layer.v1.tar+gzip; x=y"},
		"Set-Cookie":            []string{"session=first-requesters"},
		"Docker-Content-Digest": []string{"sha256:" + strings.Repeat("b", 64)},
		"X-Evil":                []string{"1"},
	}}
	put, err := c.BeginStreamingPut(c.Matcher().GenerateKey(req), resp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put.Write([]byte("layer")); err != nil {
		t.Fatal(err)
	}
	if err := put.Commit(); err != nil {
		t.Fatal(err)
	}
	// The first requester's headers do not reach the pool's disk.
	raw, err := os.ReadFile(filepath.Join(c.dir, cacheKey(c.Matcher().GenerateKey(req))))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "first-requesters") || strings.Contains(string(raw), "X-Evil") {
		t.Errorf("entry file holds the origin's other headers: %s", raw)
	}

	entry, err := c.Get(c.Matcher().GenerateKey(req))
	if err != nil {
		t.Fatal(err)
	}
	got := RestoreResponse(entry, req)
	defer got.Body.Close()
	want := http.Header{
		"Content-Length":        []string{"5"},
		"Content-Type":          []string{"application/vnd.oci.image.layer.v1.tar+gzip"},
		"Docker-Content-Digest": []string{"sha256:" + strings.Repeat("a", 64)},
	}
	if got.StatusCode != http.StatusOK || !headersEqual(got.Header, want) {
		t.Errorf("hit = %d %v, want 200 %v", got.StatusCode, got.Header, want)
	}
	if body, _ := io.ReadAll(got.Body); string(body) != "layer" {
		t.Errorf("body = %q, want layer", body)
	}
}

// An entry written before the cache stored a fixed shape holds what the origin
// sent. One admission would refuse today is dropped, files and all; the rest
// replay the fixed shape.
func TestOlderEntriesAreReadAsTheFixedShape(t *testing.T) {
	cases := []struct {
		name   string
		status int
		header http.Header
		served bool
	}{
		{"203", http.StatusNonAuthoritativeInfo, http.Header{"Content-Type": []string{"application/octet-stream"}}, false},
		{"204", http.StatusNoContent, http.Header{}, false},
		{"encoded", http.StatusOK, http.Header{"Content-Type": []string{"application/octet-stream"}, "Content-Encoding": []string{"deflate"}}, false},
		{"extra headers", http.StatusOK, http.Header{"Content-Type": []string{"text/html"}, "Set-Cookie": []string{"session=1"}, "X-Evil": []string{"1"}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			req := cacheableRequest(t, "c")
			key := (&Matcher{}).GenerateKey(req)
			writeOldEntry(t, dir, key, tc.status, tc.header, "layer")

			c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 4096, ContentAware: true})
			if err != nil {
				t.Fatal(err)
			}
			entry, err := c.Get(key)
			if !tc.served {
				if !errors.Is(err, ErrMiss) {
					t.Fatalf("Get() error = %v, want ErrMiss", err)
				}
				if _, err := os.Stat(filepath.Join(dir, cacheKey(key))); !os.IsNotExist(err) {
					t.Errorf("the refused entry's file is still on disk: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, cacheKey(key)+metaSuffix)); !os.IsNotExist(err) {
					t.Errorf("the refused entry's sidecar is still on disk: %v", err)
				}
				if s := c.Stats(); s.CurrentSize != 0 {
					t.Errorf("CurrentSize = %d after dropping the only entry", s.CurrentSize)
				}
				return
			}
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}
			got := RestoreResponse(entry, req)
			defer got.Body.Close()
			want := http.Header{
				"Content-Length":        []string{"5"},
				"Docker-Content-Digest": []string{"sha256:" + strings.Repeat("c", 64)},
			}
			if got.StatusCode != http.StatusOK || !headersEqual(got.Header, want) {
				t.Errorf("hit = %d %v, want 200 %v", got.StatusCode, got.Header, want)
			}
		})
	}
}

func TestOnlyAPlainOKIsStored(t *testing.T) {
	m, err := NewMatcher(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	octet := func(extra ...string) http.Header {
		h := http.Header{"Content-Type": []string{"application/octet-stream"}}
		for i := 0; i+1 < len(extra); i += 2 {
			h.Set(extra[i], extra[i+1])
		}
		return h
	}
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
		want   bool
	}{
		{"200", http.StatusOK, octet(), true},
		{"201", http.StatusCreated, octet(), false},
		{"203", http.StatusNonAuthoritativeInfo, octet(), false},
		{"204", http.StatusNoContent, octet(), false},
		{"gzip", http.StatusOK, octet("Content-Encoding", "gzip"), false},
		{"deflate", http.StatusOK, octet("Content-Encoding", "deflate"), false},
		// Admission reads the media type by the rule a hit replays it by.
		{"html naming an OCI type in a parameter", http.StatusOK, http.Header{"Content-Type": []string{"text/html; x=application/vnd.oci.image.manifest.v1+json"}}, false},
		{"a digest and no media type", http.StatusOK, http.Header{"Docker-Content-Digest": []string{"sha256:" + strings.Repeat("a", 64)}}, true},
	} {
		if got := m.ShouldCacheResponse(&http.Response{StatusCode: tc.status, Header: tc.header}); got != tc.want {
			t.Errorf("%s: ShouldCacheResponse() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRegistryContentType(t *testing.T) {
	for in, want := range map[string]string{
		"application/vnd.oci.image.manifest.v1+json":           "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json": "application/vnd.docker.distribution.manifest.v2+json",
		"Application/Octet-Stream":                             "application/octet-stream",
		"application/octet-stream; charset=binary":             "application/octet-stream",
		"text/html": "",
		"text/html; x=application/vnd.oci.image.manifest.v1+json": "",
		"application/vnd.docker.x\r\nSet-Cookie: a=b":             "",
		"":                          "",
		"application/vnd.ocix":      "",
		"application/octet-streamy": "",
	} {
		if got := registryContentType(in); got != want {
			t.Errorf("registryContentType(%q) = %q, want %q", in, got, want)
		}
	}
}

// writeOldEntry writes an entry and its sidecar the way the cache did before it
// stored a fixed shape.
func writeOldEntry(t *testing.T, dir, key string, status int, header http.Header, body string) {
	t.Helper()
	line, err := json.Marshal(entryHeader{StatusCode: status, Headers: header, CachedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, cacheKey(key))
	if err := os.WriteFile(name, append(append(line, '\n'), body...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name+metaSuffix, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
}

func headersEqual(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if strings.Join(a.Values(k), ",") != strings.Join(v, ",") {
			return false
		}
	}
	return true
}
