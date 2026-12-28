package terminal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// restoreCommandLimit is how long a restore command may run before it is
// stopped. Its CLI commands can take 10 to 40 seconds each in a busy box, and
// it runs a few of them.
const restoreCommandLimit = 3 * time.Minute

// runRestoreCommand runs the bundle's command that puts the harness's
// sign-ins and database logins back (ADR 26-12-23-117 §2), as the box's user
// in their home. The caller holds no lock: the command takes the credential
// lock itself when it finds something to write. One pass runs at a time,
// since the watcher waits for this.
//
// What the command prints is discarded. It reads a CLI's store, which can
// hold real tokens, and nothing it says of that belongs in a log.
func (i FileInstaller) runRestoreCommand(ctx context.Context, home string, argv []string, env map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, restoreCommandLimit)
	defer cancel()
	attr, err := execs.AgentSysProcAttr(i.User)
	if err != nil {
		return fmt.Errorf("run the credential restore command: %w", err)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv from the bundle's registered declaration, never a shell.
	cmd.Dir = home
	cmd.SysProcAttr = attr
	// Everything it started is stopped with it, so none of it keeps the
	// credential lock.
	cmd.Cancel = func() error { return killCommandTree(cmd.Process) }
	cmd.WaitDelay = 5 * time.Second
	merged := maps.Clone(env)
	if merged == nil {
		merged = map[string]string{}
	}
	merged["HOME"] = home
	for _, key := range slices.Sorted(maps.Keys(merged)) {
		cmd.Env = append(cmd.Env, key+"="+merged[key])
	}
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("credential restore command ran longer than %s", restoreCommandLimit)
		}
		return fmt.Errorf("credential restore command: %w", err)
	}
	return nil
}
