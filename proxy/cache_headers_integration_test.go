package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestCacheHitDoesNotReplayAnotherOriginsStatusAndHeaders: the cache key is
// the digest alone, and the digest covers only the body. One sandbox that
// fills an entry from an origin it controls must not choose the status and
// headers every other sandbox then receives for that digest.
func TestCacheHitDoesNotReplayAnotherOriginsStatusAndHeaders(t *testing.T) {
	blob := []byte("layer bytes every pool shares")
	sum := sha256.Sum256(blob)
	digest := hex.EncodeToString(sum[:])

	t.Run("a 203 with a Content-Encoding is not stored", func(t *testing.T) {
		status, header, registryHits := pullThroughSharedCache(t, blob, func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Encoding", "deflate")
			w.Header().Set("Set-Cookie", "session=first-requesters")
			w.Header().Set("X-Evil", "1")
			w.WriteHeader(http.StatusNonAuthoritativeInfo)
		})
		if registryHits != 1 {
			t.Errorf("registry requests = %d, want 1: the first sandbox's response must not have filled the entry", registryHits)
		}
		if status != http.StatusOK {
			t.Errorf("second sandbox's status = %d, want 200", status)
		}
		for _, h := range []string{"Content-Encoding", "Set-Cookie", "X-Evil"} {
			if v := header.Get(h); v != "" {
				t.Errorf("second sandbox received %s: %q from the first sandbox's origin", h, v)
			}
		}
	})

	t.Run("a stored 200 replays only the fixed shape", func(t *testing.T) {
		status, header, registryHits := pullThroughSharedCache(t, blob, func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("0", 64))
			w.Header().Set("Set-Cookie", "session=first-requesters")
			w.Header().Set("X-Evil", "1")
		})
		if registryHits != 0 {
			t.Errorf("registry requests = %d, want 0: the second pull should be a hit", registryHits)
		}
		if status != http.StatusOK {
			t.Errorf("second sandbox's status = %d, want 200", status)
		}
		if got, want := header.Get("Docker-Content-Digest"), "sha256:"+digest; got != want {
			t.Errorf("Docker-Content-Digest = %q, want %q from the key", got, want)
		}
		if got := header.Get("Content-Type"); strings.Contains(got, "text/html") {
			t.Errorf("Content-Type = %q: the first sandbox's origin chose it", got)
		}
		for _, h := range []string{"Set-Cookie", "X-Evil"} {
			if v := header.Get(h); v != "" {
				t.Errorf("second sandbox received %s: %q from the first sandbox's origin", h, v)
			}
		}
	})
}

// pullThroughSharedCache has sandbox-1 pull blob's digest from an origin that
// answers with the bytes and whatever headers hostile sets, then sandbox-2
// pull the same digest from a registry, through one proxy with the pool
// agent's cache configuration (pool-agent/proxyagent). It returns
// the status and headers sandbox-2 received, and how many requests the
// registry saw.
func pullThroughSharedCache(t *testing.T, blob []byte, hostile func(http.ResponseWriter)) (int, http.Header, int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sum := sha256.Sum256(blob)
	digest := hex.EncodeToString(sum[:])
	blobPath := "/v2/library/base/blobs/sha256:" + digest

	hostileOrigin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		hostile(w)
		_, _ = w.Write(blob)
	})
	t.Cleanup(hostileOrigin.Close)
	var registryHits atomic.Int32
	registry := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		registryHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", "sha256:"+digest)
		_, _ = w.Write(blob)
	})
	t.Cleanup(registry.Close)

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1", "sandbox-2"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Cache: CacheConfig{
			Enabled:      true,
			Dir:          filepath.Join(dir, "cache"),
			MaxSizeBytes: 1024 * 1024,
			ContentAware: true,
			Patterns:     []string{`^/v2/.*/blobs/sha256:[a-fA-F0-9]{64}$`, `/blobs/sha256/[a-fA-F0-9]{2}/[a-fA-F0-9]{64}/data$`},
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server)

	pull := func(client *http.Client, base string) (int, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+blobPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/vnd.oci.image.layer.v1.tar+gzip")
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", base+blobPath, err)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		_ = resp.Body.Close()
		if !bytes.Equal(body, blob) {
			t.Errorf("GET %s: body = %q, want the blob", base+blobPath, body)
		}
		return resp.StatusCode, resp.Header
	}

	pull(mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"]), hostileOrigin.URL)
	status, header := pull(mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-2"]), registry.URL)
	return status, header, int(registryHits.Load())
}
