package copyarchive

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A colon after one letter is an ordinary filename outside Windows, at the
// top of the copy and below it.
func TestLetterColonNamesCopyOutsideWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a colon cannot name a file on Windows")
	}
	source, dest := t.TempDir(), t.TempDir()
	for _, name := range []string{"x:y.txt", "zz.txt", "sub/c:notes.txt"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(source, name)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(source, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var archive bytes.Buffer
	if err := Export(t.Context(), &archive, source, true); err != nil {
		t.Fatalf("export: %v", err)
	}
	if err := Import(t.Context(), bytes.NewReader(archive.Bytes()), dest, false, nil); err != nil {
		t.Fatalf("import: %v", err)
	}
	for _, name := range []string{"x:y.txt", "zz.txt", "sub/c:notes.txt"} {
		if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != name {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestWriteFileAcceptsLetterColonNameOutsideWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a colon cannot name a file on Windows")
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := WriteFile(t.Context(), root, "x:y.txt", bytes.NewReader([]byte("1")), Metadata{Mode: 0644}, false, false); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}
