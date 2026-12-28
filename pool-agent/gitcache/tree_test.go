package gitcache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestCachedDefaultTipTree(t *testing.T) {
	store := New(t.TempDir())
	path := use(t, store, "remote/github.com/acme/widget")
	work := newWork(t)
	work.commit("before warm")
	dir := filepath.Join(work.dir, ".discobox")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const script = "#!/bin/sh\nprintf 'warmed\\n'\n"
	if err := os.WriteFile(filepath.Join(dir, "warm"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	work.git("add", ".discobox/warm")
	work.git("update-index", "--chmod=+x", ".discobox/warm")
	work.git("commit", "-m", "add warm script")
	tip := work.git("rev-parse", "HEAD")
	specs := []string{tip + ":refs/heads/main", tip + ":refs/discobox/default-head"}
	if out, err := work.push(store, path, "sbx-member", "primary", "", specs...); err != nil {
		t.Fatalf("deliver member refs: %v\n%s", err, out)
	}
	next := work.commit("after warm")
	specs = []string{next + ":refs/heads/main", next + ":refs/discobox/default-head"}
	if out, err := work.push(store, path, "sbx-child", "primary", "sbx-member", specs...); err != nil {
		t.Fatalf("deliver sandbox refs: %v\n%s", err, out)
	}
	if got, err := store.DefaultTip(t.Context(), path); err != nil || got != tip {
		t.Fatalf("default tip = %q, %v, want %s", got, err, tip)
	}
	if !store.DeliveryCovers(t.Context(), path, "sbx-member", "primary", tip) {
		t.Error("member delivery does not cover its commit")
	}
	if store.DeliveryCovers(t.Context(), path, "sbx-member", "primary", next) ||
		store.DeliveryCovers(t.Context(), path, "sbx-undelivered", "primary", tip) {
		t.Error("a shared cache object was treated as proof of delivery")
	}
	const build = "snapshot_test"
	_, unpin, err := store.PinWarm(t.Context(), "remote/github.com/acme/widget", build, tip)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unpin() })
	// A build does not hold the cache: a sweep can take it, and so every
	// delivery waiting behind a sweep, while the pin stands. A request the
	// origin serves holds it, as a delivery does.
	use := &store.lock(path).use
	if !use.TryLock() {
		t.Fatal("a warm pin holds the cache for the whole build")
	}
	use.Unlock()
	origin, done, ok, err := store.WarmOrigin(t.Context(), build)
	if err != nil || !ok || origin != path {
		t.Fatalf("warm origin = %q, %v, %v; want the cache", origin, ok, err)
	}
	if use.TryLock() {
		t.Fatal("a warm origin request does not hold the cache")
	}
	done()
	if !store.DeliveryCovers(t.Context(), path, build, "warm", tip) || store.DeliveryCovers(t.Context(), path, build, "warm", next) {
		t.Fatal("warm namespace did not pin only the trusted tip")
	}
	if _, _, err := store.PinWarm(t.Context(), "remote/github.com/acme/widget", "snapshot_other", next); !errors.Is(err, ErrWarmTipMoved) {
		t.Fatalf("pin a non-default commit = %v, want ErrWarmTipMoved", err)
	}
	if err := unpin(); err != nil || store.DeliveryCovers(t.Context(), path, build, "warm", tip) {
		t.Fatalf("warm namespace still held after release, error %v", err)
	}
	file, err := store.FileAt(t.Context(), path, tip, ".discobox/warm")
	if err != nil || !file.Executable {
		t.Fatalf("warm file = %+v, %v, want executable", file, err)
	}
	if data, err := file.Read(t.Context(), path, 1024); err != nil || string(data) != script {
		t.Fatalf("warm blob = %q, %v", data, err)
	}
	if _, err := file.Read(t.Context(), path, 2); err == nil {
		t.Error("read over the blob size limit succeeded")
	}
	if _, err := store.FileAt(t.Context(), path, tip, ".discobox/absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file = %v, want fs.ErrNotExist", err)
	}
	if _, err := store.FileAt(t.Context(), path, tip, ".discobox"); !errors.Is(err, ErrNotRegular) {
		t.Errorf("directory = %v, want ErrNotRegular", err)
	}
}
