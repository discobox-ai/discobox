//go:build unix

package poolagent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A write that hangs is a failed host once the check's bound passes, and the
// check still hanging is not started again: the next report waits on it, and
// reads failed until it finishes.
func TestHostCheckBoundsAWriteThatHangs(t *testing.T) {
	dir := t.TempDir()
	// Opening a FIFO to write blocks until something reads it, as a write to
	// a disk that has stopped answering does.
	fifo := filepath.Join(dir, hostCheckFile("pool-1"))
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	check := newHostCheck("pool-1", dir)
	check.timeout = 50 * time.Millisecond
	t.Cleanup(func() {
		// Release the hung write so its goroutine ends with the test.
		if f, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})

	condition, failed := check.condition(time.Now())
	if !failed || !strings.Contains(condition["reason"].(string), "did not finish") {
		t.Fatalf("condition = %#v, failed %t; want a failed host whose write did not finish", condition, failed)
	}
	check.mu.Lock()
	running := check.running
	check.mu.Unlock()
	if running == nil {
		t.Fatal("no check is running, want the hung one still in flight")
	}
	if _, failed := check.condition(time.Now()); !failed {
		t.Fatal("the second report reads ready while the first check still hangs")
	}
	check.mu.Lock()
	same := check.running == running
	check.mu.Unlock()
	if !same {
		t.Fatal("a second check was started while the first still hangs")
	}
}
