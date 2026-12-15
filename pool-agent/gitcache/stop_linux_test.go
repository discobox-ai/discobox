//go:build linux

package gitcache

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pool-agent/childproc"
)

// A git stopped by its context is stopped with its children: a fetch's
// connectivity walk must not outlive it, reading every ref of the cache
// (#2359).
func TestAStoppedGitTakesItsChildrenWithIt(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child")
	ctx, cancel := context.WithCancel(t.Context())
	//nolint:gosec // a fixed test script
	cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 300 & echo $! > "$0"; wait`, pidFile)
	stopGently(cmd)
	child, err := childproc.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(pidFile)
		if pid, err = strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			break
		}
	}
	if pid == 0 {
		t.Fatal("the child never started")
	}
	cancel()
	_ = child.Wait()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if !running(pid) {
			return
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("the stopped git's child outlived it")
}

// running reports whether pid is a process that has not exited: a zombie
// waiting to be reaped has.
func running(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	_, after, ok := strings.Cut(string(data), ") ")
	return ok && !strings.HasPrefix(after, "Z")
}
