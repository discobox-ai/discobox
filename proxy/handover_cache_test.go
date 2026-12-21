package proxy

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/internal/cache"
)

// A proxy taking over from one still draining counts what that one stored in
// the response cache once its SweepGate opens. It does so with recording off,
// when no retention sweeper runs.
func TestCacheCountsTheDrainingProxysStoresOnceTheGateOpens(t *testing.T) {
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sbx_test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, "cache")
	draining, err := cache.New(cache.Config{Enabled: true, Dir: cacheDir, MaxSizeBytes: 1 << 20, ContentAware: true})
	if err != nil {
		t.Fatal(err)
	}
	// The draining proxy begins this store before the new one is created, and
	// ends it once the new one serves. The new proxy's startup must keep the
	// store's temporary file, or Commit fails.
	key := "sha256:" + strings.Repeat("a", 64)
	put, err := draining.BeginStreamingPut(key, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put.Write([]byte("layer")); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	server, err := NewServer(context.Background(), Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   filepath.Join(dir, "audit.db"),
		Cache:         CacheConfig{Enabled: true, Dir: cacheDir, MaxSizeBytes: 1 << 20, ContentAware: true},
		SweepGate: func(ctx context.Context) error {
			select {
			case <-exited:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	if err := put.Commit(); err != nil {
		t.Fatal(err)
	}

	close(exited)
	want := draining.Stats().CurrentSize
	deadline := time.Now().Add(5 * time.Second)
	for server.cache.Stats().CurrentSize != want {
		if time.Now().After(deadline) {
			t.Fatalf("CurrentSize = %d after the gate opened, want %d, what the draining proxy stored", server.cache.Stats().CurrentSize, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
	entry, err := server.cache.Get(key)
	if err != nil {
		t.Fatalf("Get() error = %v, want the draining proxy's entry", err)
	}
	_ = entry.Body.Close()
}
