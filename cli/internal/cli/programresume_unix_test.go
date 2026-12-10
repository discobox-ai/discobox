//go:build !windows

package cli

import (
	"bytes"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

// ptyOutput is a terminal's screen side: the attach writes to its tty, and
// everything it wrote is read from its master.
type ptyOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func startPTYOutput(t *testing.T) (*ptyOutput, io.Writer) {
	t.Helper()
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	t.Cleanup(func() { _ = tty.Close(); _ = master.Close() })
	out := &ptyOutput{}
	go func() {
		chunk := make([]byte, 4096)
		for {
			n, err := master.Read(chunk)
			out.mu.Lock()
			out.buf.Write(chunk[:n])
			out.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return out, tty
}

// reports waits for the reports read so far to number want, and returns them.
func (o *ptyOutput) reports(t *testing.T, want int) []resumeReport {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		o.mu.Lock()
		got := resumeReports(t, o.buf.Bytes(), testResumeToken)
		o.mu.Unlock()
		if len(got) >= want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var testResumeArgv = []string{"discobox", "--server", "https://discobox.example.com", "--project", "project-1", "attach", "--raw", "sbx_9qk5n25t2hh2rv00"}

// A raw attach on a terminal that resumes programs tells it how to attach
// again, and the detach chord, the person letting go, takes that back.
func TestRawAttachReportsItsResumeAndDetachingClearsIt(t *testing.T) {
	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, testResumeToken)
	if got := out.reports(t, 1); len(got) != 1 || !slices.Equal(got[0].argv, testResumeArgv) {
		t.Fatalf("reports %+v, want the attach's resume", got)
	}
	if _, err := a.stdin.Write([]byte("\x01d")); err != nil {
		t.Fatal(err)
	}
	if err := a.ended(t, "the detach chord"); err != nil {
		t.Fatalf("attach = %v, want a detach", err)
	}
	if got := out.reports(t, 2); len(got) != 2 || !got[1].clear {
		t.Fatalf("reports %+v, want the resume then a clear", got)
	}
}

// Input ending is not the person detaching: it is what a terminal going away
// looks like to the attach, and a terminal that is closing keeps the record
// to resume, so nothing clears it.
func TestRawAttachInputEndingKeepsItsResume(t *testing.T) {
	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, testResumeToken)
	_ = a.stdin.Close()
	if err := a.ended(t, "stdin closed"); err != nil {
		t.Fatalf("attach = %v, want a detach", err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := out.reports(t, 1); len(got) != 1 || got[0].clear {
		t.Fatalf("reports %+v, want the resume alone", got)
	}
}

// A terminal that gave no token is sent nothing.
func TestRawAttachWithoutTokenReportsNothing(t *testing.T) {
	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, "")
	if _, err := a.stdin.Write([]byte("\x01d")); err != nil {
		t.Fatal(err)
	}
	if err := a.ended(t, "the detach chord"); err != nil {
		t.Fatalf("attach = %v, want a detach", err)
	}
	time.Sleep(100 * time.Millisecond)
	out.mu.Lock()
	defer out.mu.Unlock()
	if bytes.Contains(out.buf.Bytes(), []byte("\x1b]7577;")) {
		t.Fatalf("wrote %q to a terminal that takes no reports", out.buf.String())
	}
}
