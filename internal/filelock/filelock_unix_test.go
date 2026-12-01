//go:build !windows

package filelock_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/internal/filelock"
)

// A lock file can sit in a directory another user can write. A symlink planted
// at its path is refused rather than followed, so the record is never written
// through to the file it points at.
func TestTryAcquireRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "victim")
	if err := os.WriteFile(target, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test.lock")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if lock, err := filelock.TryAcquire(path); err == nil {
		_ = lock.Release()
		t.Fatal("TryAcquire followed a symlink")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep me" {
		t.Fatalf("symlink target = %q, %v, want it untouched", data, err)
	}
	if _, ok := filelock.ReadHolder(path); ok {
		t.Fatal("ReadHolder read a record through a symlink")
	}
}

// A hard link planted at the lock path to a file of this user's is a regular
// file this user owns, and still not one to write the record into.
func TestTryAcquireWritesNoRecordThroughAHardLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "victim")
	if err := os.WriteFile(target, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test.lock")
	if err := os.Link(target, path); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := filelock.ReadHolder(path); ok {
		t.Fatal("ReadHolder believed a record in a hard-linked file")
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep me" {
		t.Fatalf("hard link target = %q, %v, want it untouched", data, err)
	}
}
