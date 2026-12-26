package goroutinedump

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDumpWritesTheGoroutinesOncePerInterval(t *testing.T) {
	writer := &Writer{Dir: filepath.Join(t.TempDir(), "stalls"), Every: time.Hour, Keep: 5}
	path, err := writer.Dump("A ping was late")
	if err != nil {
		t.Fatalf("dump: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	for _, want := range []string{"A ping was late at ", "TestDumpWritesTheGoroutinesOncePerInterval"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("the dump does not contain %q", want)
		}
	}
	// Windows keeps no POSIX permission bits.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat dump: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("dump mode = %v, want 0600", info.Mode().Perm())
		}
	}
	if again, err := writer.Dump("again"); again != "" || err != nil {
		t.Fatalf("second dump within the interval = %q, %v, want none", again, err)
	}
}

func TestDumpKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	writer := &Writer{Dir: dir, Keep: 2}
	base := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)
	for i := range 4 {
		if _, err := writer.write(base.Add(time.Duration(i)*time.Second), "stalled"); err != nil {
			t.Fatalf("write dump: %v", err)
		}
	}
	writer.prune()
	paths, _ := filepath.Glob(filepath.Join(dir, "goroutines-*.txt"))
	want := []string{
		filepath.Join(dir, "goroutines-20261219T040002.000Z.txt"),
		filepath.Join(dir, "goroutines-20261219T040003.000Z.txt"),
	}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("kept %q, want %q", paths, want)
	}
}

func TestNilWriterWritesNothing(t *testing.T) {
	var writer *Writer
	if path, err := writer.Dump("stalled"); path != "" || err != nil {
		t.Fatalf("nil writer dumped %q, %v", path, err)
	}
}
