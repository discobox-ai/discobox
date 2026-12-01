package endpoint

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/health"
)

const holdLaunchLockEnv = "DISCOBOX_TEST_HOLD_LAUNCH_LOCK"

// TestHoldLaunchLockHelper is the other process: it takes the launch lock the
// way a CLI does, says so, and holds it until its stdin closes or it is killed.
func TestHoldLaunchLockHelper(t *testing.T) {
	path := os.Getenv(holdLaunchLockEnv)
	if path == "" {
		t.Skip("helper process")
	}
	lock, err := acquireLaunchLock(context.Background(), LaunchOptions{LockPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	fmt.Println("held")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

// holdLaunchLockElsewhere starts another process holding the launch lock at
// path, and returns it once it holds it.
func holdLaunchLockElsewhere(t *testing.T, path string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHoldLaunchLockHelper$") //nolint:gosec // G204: this test binary, rerun as the holder.
	cmd.Env = append(os.Environ(), holdLaunchLockEnv+"="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if strings.TrimSpace(line) != "held" {
		t.Fatalf("holder said %q (%v), not that it holds the lock", line, err)
	}
	return cmd
}

// unservedEndpoint is an endpoint nothing listens on, so EnsureRunning goes
// for the launch lock.
func unservedEndpoint(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return "http://" + addr
}

// A command behind another process's launch lock waits only as long as it is
// allowed to, and says all along, and when it stops, who it is waiting for and
// what to do about them.
func TestEnsureRunningNamesTheProcessHoldingTheLaunchLock(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "launch.lock")
	holder := holdLaunchLockElsewhere(t, lockPath)
	pid := holder.Process.Pid
	named := fmt.Sprintf("(pid %d)", pid)

	for name, tc := range map[string]struct {
		ctxTimeout, lockTimeout time.Duration
		says                    string
		ctxErr                  bool
	}{
		"its context ends": {ctxTimeout: time.Second, lockTimeout: time.Hour, says: "stopped waiting", ctxErr: true},
		"its bound passes": {ctxTimeout: time.Hour, lockTimeout: time.Second, says: "gave up after 1s"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), tc.ctxTimeout)
			defer cancel()
			var mu sync.Mutex
			var phases []string
			start := time.Now()
			_, err := EnsureRunning(ctx, LaunchOptions{
				Endpoint: unservedEndpoint(t), LockPath: lockPath,
				Command:      staticCommand("unused-server"),
				ProbeTimeout: 100 * time.Millisecond, ProbeInterval: 10 * time.Millisecond,
				LockTimeout: tc.lockTimeout,
				OnProgress: func(s health.Status) {
					mu.Lock()
					defer mu.Unlock()
					phases = append(phases, s.Phase)
				},
			})
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("EnsureRunning took %s to give up on a 1s bound", elapsed)
			}
			if err == nil {
				t.Fatal("EnsureRunning succeeded while another process held the launch lock")
			}
			msg := err.Error()
			for _, want := range []string{tc.says, lockPath, named, endProcessHint(pid)} {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q does not say %q", msg, want)
				}
			}
			if got := errors.Is(err, context.DeadlineExceeded); got != tc.ctxErr {
				t.Errorf("errors.Is(err, context.DeadlineExceeded) = %v, want %v", got, tc.ctxErr)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(phases) != 1 || !strings.HasPrefix(phases[0], "waiting for the startup lock, held by ") || !strings.Contains(phases[0], named) {
				t.Errorf("progress = %q, want one line naming the holder %s", phases, named)
			}
		})
	}
}

// The OS releases a lock with its holder, however it dies, and the record it
// leaves behind blocks nobody.
func TestLaunchLockOfADeadHolderBlocksNobody(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "launch.lock")
	holder := holdLaunchLockElsewhere(t, lockPath)
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lock, err := acquireLaunchLock(ctx, LaunchOptions{LockPath: lockPath, ProbeInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("the lock of a killed holder was not released: %v", err)
	}
	_ = lock.Release()
}

// A holder that wrote no record, or a record naming a process that has since
// exited, is not named: the waiter says it does not know, and how to find out.
func TestLaunchLockHolderThatLeftNoRecordIsNotGuessed(t *testing.T) {
	for name, record := range map[string]string{
		"no record":      "",
		"a dead process": `{"pid":` + fmt.Sprint(exitedPID(t)) + `,"program":"discobox","since":"2026-01-02T03:04:05Z"}`,
		"garbage":        "not a record",
	} {
		t.Run(name, func(t *testing.T) {
			lockPath := filepath.Join(t.TempDir(), "launch.lock")
			// Locked without a record, as an older discobox holds it, with
			// whatever an earlier holder left in the file past the locked byte.
			if err := os.WriteFile(lockPath, append([]byte{0}, record...), 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			held, err := filelock.TryAcquireFile(f)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = held.Release() }()

			_, err = acquireLaunchLock(t.Context(), LaunchOptions{LockPath: lockPath, LockTimeout: 50 * time.Millisecond, ProbeInterval: 10 * time.Millisecond})
			if err == nil {
				t.Fatal("acquireLaunchLock succeeded while the lock was held")
			}
			for _, want := range []string{"gave up after", "another process that does not say which", unknownLockHolderHint(lockPath)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
		})
	}
}

// exitedPID is the pid of a process that has run and been reaped.
func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$") //nolint:gosec // G204: this test binary, run to exit at once.
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}
