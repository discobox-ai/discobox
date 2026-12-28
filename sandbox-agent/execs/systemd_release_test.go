//go:build linux

package execs

import (
	"context"
	"os"
	"testing"
	"time"
)

// Ending an exec that was created and never started gives back the reference its
// unit's start took, and systemd unloads the unit.
func TestSystemdRunnerReleasesAnExecEndedBeforeItsStart(t *testing.T) {
	requireSystemBus(t)
	if os.Geteuid() != 0 {
		t.Skip("starting a transient unit needs root")
	}
	for name, end := range map[string]func(context.Context, *Manager, string) error{
		"delete": func(ctx context.Context, m *Manager, id string) error {
			return m.Delete(ctx, testCaller, id)
		},
		"stop": func(ctx context.Context, m *Manager, id string) error {
			_, err := m.Stop(ctx, testCaller, id)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			runner := NewSystemdRunner()
			t.Cleanup(runner.Close)
			manager, err := NewManagerWithConfig(ManagerConfig{
				WorkingRoot: t.TempDir(),
				RuntimeDir:  contractRuntimeDir(t),
				Units:       runner,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			exec, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"/bin/true"}})
			if err != nil {
				t.Fatal(err)
			}
			held := func() int {
				runner.holdMu.Lock()
				defer runner.holdMu.Unlock()
				return len(runner.holds)
			}
			if got := held(); got != 1 {
				t.Fatalf("held units after create = %d, want 1", got)
			}
			// A shim that died would be released by the read in end, and
			// prove nothing about the stop.
			status, err := runner.Status(ctx, exec.Unit)
			if err != nil {
				t.Fatal(err)
			}
			if !status.Active {
				t.Fatalf("unit %s is not active before %s", exec.Unit, name)
			}
			if err := end(ctx, manager, exec.ID); err != nil {
				t.Fatal(err)
			}
			if got := held(); got != 0 {
				t.Errorf("held units after %s = %d, want 0", name, got)
			}
			for {
				status, err := runner.Status(ctx, exec.Unit)
				if err != nil {
					t.Fatal(err)
				}
				if !status.Loaded {
					return
				}
				if ctx.Err() != nil {
					t.Fatalf("unit %s is still loaded after %s", exec.Unit, name)
				}
				time.Sleep(100 * time.Millisecond)
			}
		})
	}
}
