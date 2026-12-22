//go:build unix

package cache

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A file that cannot be opened may still be whole: the process can be out of
// file descriptors. The entry must stay in the index, or its file would be on
// disk with nothing counting it. A link to itself fails to open for every user,
// root included.
func TestEntryThatCannotBeOpenedIsKept(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Config{Enabled: true, Dir: dir, MaxSizeBytes: 4096, ContentAware: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	key := c.Matcher().GenerateKey(cacheableRequest(t, "a"))
	storeEntry(t, c, key, "layer-bytes")
	stored := c.Stats().CurrentSize
	path := filepath.Join(dir, cacheKey(key))
	if err := os.Rename(path, path+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, path); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Get(key); !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("Get() error = %v, want ELOOP", err)
	}
	if s := c.Stats(); s.CurrentSize != stored || s.Errors != 1 {
		t.Errorf("stats = %+v, want the entry still counted at %d and one error", s, stored)
	}

	if err := os.Rename(path+".aside", path); err != nil {
		t.Fatal(err)
	}
	entry, err := c.Get(key)
	if err != nil {
		t.Fatalf("Get() error = %v once the file can be opened", err)
	}
	entry.Body.Close()
}
