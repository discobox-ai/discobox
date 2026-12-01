package filelock_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/internal/filelock"
)

func TestTryAcquireTakesFreeLockAndRecordsItsHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	lock, err := filelock.TryAcquire(path)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// Read while held, as a waiter reads it: on Windows the locked byte is
	// unreadable to every other handle, and the record is past it.
	holder, ok := filelock.ReadHolder(path)
	if !ok || holder.PID != os.Getpid() || holder.Since.IsZero() {
		t.Fatalf("ReadHolder = %+v, %v, want this process", holder, ok)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if holder, ok := filelock.ReadHolder(path); ok {
		t.Fatalf("ReadHolder after release = %+v, want no holder", holder)
	}
}

// TestTryAcquireRejectsSecondHolder is what the lock exists for. The lock is per
// open file description, so a second acquire in this process exercises the same
// kernel path a second process takes.
func TestTryAcquireRejectsSecondHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	lock, err := filelock.TryAcquire(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer lock.Release()

	if _, err := filelock.TryAcquire(path); !errors.Is(err, filelock.ErrBusy) {
		t.Fatalf("second acquire err = %v, want ErrBusy", err)
	}
}

func TestReleaseLetsTheNextHolderIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	first, err := filelock.TryAcquire(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	second, err := filelock.TryAcquire(path)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatalf("release second: %v", err)
	}
}

// A record is believed only when its process is the one running under its
// pid: a holder that was killed leaves its record behind, and anything else in
// the file is no record at all.
func TestReadHolderWithoutAUsableRecord(t *testing.T) {
	dir := t.TempDir()
	if _, ok := filelock.ReadHolder(filepath.Join(dir, "missing.lock")); ok {
		t.Fatal("missing lock file reported a holder")
	}
	exited := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$") //nolint:gosec // G204: this test binary, run to exit at once.
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	for name, record := range map[string]string{
		"empty":                      "",
		"not a record":               "not-a-pid",
		"an older holder's bare pid": strconv.Itoa(os.Getpid()),
		"an exited process":          fmt.Sprintf(`{"pid":%d,"since":"2026-01-02T03:04:05Z"}`, exited.Process.Pid),
		"a reused pid":               fmt.Sprintf(`{"pid":%d,"since":"2026-01-02T03:04:05Z","start":"not this process's start"}`, os.Getpid()),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.lock")
			if err := os.WriteFile(path, []byte("\x00"+record), 0o600); err != nil {
				t.Fatal(err)
			}
			if holder, ok := filelock.ReadHolder(path); ok {
				t.Fatalf("ReadHolder = %+v, want no holder", holder)
			}
		})
	}
}

// A program name reaches a terminal, and anyone who can write the file wrote
// it: one that is not plainly a file name is dropped, and the pid still names
// the holder.
func TestReadHolderDropsAProgramNameThatIsNotPlain(t *testing.T) {
	for name, want := range map[string]string{
		"discobox.exe":          "discobox.exe",
		"discobox-1.2+dev":      "discobox-1.2+dev",
		"evil\x1b]0;pwned\a":    "",
		"a\nb":                  "",
		"\u202eexe.txt":         "",
		strings.Repeat("a", 65): "",
	} {
		path := filepath.Join(t.TempDir(), "test.lock")
		record, err := json.Marshal(filelock.Holder{PID: os.Getpid(), Program: name})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append([]byte{0}, record...), 0o600); err != nil {
			t.Fatal(err)
		}
		holder, ok := filelock.ReadHolder(path)
		if !ok || holder.Program != want {
			t.Errorf("ReadHolder with program %q = %+v, %v, want program %q", name, holder, ok, want)
		}
	}
}

func TestTryAcquireWithoutADirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "test.lock")
	if _, err := filelock.TryAcquire(path); err == nil {
		t.Fatal("acquire in a missing directory succeeded, want error")
	}
}

// A descriptor opened through os.Root can be locked without following its
// pathname again or changing a file's existing contents.
func TestTryAcquireFilePreservesContents(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := root.OpenFile("lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("keep"); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.TryAcquireFile(f)
	if err != nil {
		t.Fatal(err)
	}
	other, err := root.OpenFile("lock", os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = filelock.TryAcquireFile(other); !errors.Is(err, filelock.ErrBusy) {
		t.Fatalf("second lock: %v", err)
	}
	if err = lock.Release(); err != nil {
		t.Fatal(err)
	}
	data, err := root.ReadFile("lock")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep" {
		t.Fatal("locking modified contents")
	}
}
