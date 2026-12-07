//go:build unix

package copyarchive

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCopyHardLinksAcrossDirectoriesAndReportSocket(t *testing.T) {
	source, dest := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "file"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(source, "file"), filepath.Join(source, "sub", "alias")); err != nil {
		t.Fatal(err)
	}
	socket, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(source, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()

	var archive bytes.Buffer
	if err := Export(t.Context(), &archive, source, true); err != nil {
		t.Fatal(err)
	}
	var skipped []string
	if err := Import(t.Context(), &archive, dest, false, func(name string) { skipped = append(skipped, name) }); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(filepath.Join(dest, "file"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(filepath.Join(dest, "sub", "alias"))
	if err != nil || !os.SameFile(first, second) {
		t.Fatalf("hard link was split: %v", err)
	}
	if !slices.Equal(skipped, []string{"sock"}) {
		t.Fatalf("skipped paths: %q", skipped)
	}
	if _, err := os.Lstat(filepath.Join(dest, "sock")); !os.IsNotExist(err) {
		t.Fatalf("copied socket: %v", err)
	}
}
