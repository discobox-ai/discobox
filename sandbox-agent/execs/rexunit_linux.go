package execs

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// The box's rex units (ADR 26-12-12-338 §§1, 7): what the agent writes before
// it starts its own, and how it controls it.

const (
	// rexDropIn is where the agent writes what the unit runs as: under /run,
	// which only root can write, so the restarts systemd does itself use it.
	rexDropIn = "/run/systemd/system/" + rexexec.Unit + ".d/10-discobox.conf"
	// RexConfigPath is the config the unit passes to rex, which holds the
	// resume rules.
	RexConfigPath = "/run/discobox/rex-config/init.lua"
	// rexStateDir is the run-user rex's saved state, and rootRexStateDir what
	// the root rex of before an upgrade left.
	rexStateDir     = "/var/lib/discobox/rex-user"
	rootRexStateDir = "/var/lib/discobox/rex"
)

// RexSettings is what the box's rex unit runs as.
type RexSettings struct {
	UID, GID uint32
	Restore  bool
	// Rules is the config passed to rex.
	Rules string
}

// PrepareRexUnit writes the unit's settings and rex's config, and drops what
// a root rex left.
func (r *SystemdRunner) PrepareRexUnit(ctx context.Context, settings RexSettings) error {
	dropIn := fmt.Sprintf("[Service]\nUser=%d\nGroup=%d\nEnvironment=DISCOBOX_REX_RESTORE=%t\n", settings.UID, settings.GID, settings.Restore)
	for path, content := range map[string]string{rexDropIn: dropIn, RexConfigPath: settings.Rules} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec // the run user's rex reads it.
			return err
		}
	}
	if settings.Restore {
		if err := installRestoreHooks("/"); err != nil {
			return fmt.Errorf("install the restore hooks: %w", err)
		}
	}
	if err := os.RemoveAll(rootRexStateDir); err != nil {
		return err
	}
	conn, err := r.connection(ctx)
	if err != nil {
		return err
	}
	if err := conn.ReloadContext(ctx); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	return nil
}

// RexUnit controls one of the box's rex services.
func (r *SystemdRunner) RexUnit(name string) rexexec.UnitControl {
	return &rexUnit{runner: r, name: name}
}

type rexUnit struct {
	runner *SystemdRunner
	name   string
}

func (u *rexUnit) Start(ctx context.Context) error {
	conn, err := u.runner.connection(ctx)
	if err != nil {
		return err
	}
	job := make(chan string, 1)
	if _, err := conn.StartUnitContext(ctx, u.name, "replace", job); err != nil {
		return fmt.Errorf("start %s: %w", u.name, err)
	}
	select {
	case result := <-job:
		if result != "done" {
			return fmt.Errorf("start %s: job %s", u.name, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (u *rexUnit) Stop(ctx context.Context) error { return u.runner.stopUnit(ctx, u.name) }

func (u *rexUnit) Kill(ctx context.Context) error {
	conn, err := u.runner.connection(ctx)
	if err != nil {
		return err
	}
	conn.KillUnitContext(ctx, u.name, int32(syscall.SIGKILL))
	return nil
}

func (u *rexUnit) State(ctx context.Context) (rexexec.UnitState, error) {
	conn, err := u.runner.connection(ctx)
	if err != nil {
		return rexexec.UnitState{}, err
	}
	props, err := conn.GetAllPropertiesContext(ctx, u.name)
	if err != nil {
		if isMissingUnitError(err) {
			return rexexec.UnitState{}, nil
		}
		return rexexec.UnitState{}, err
	}
	if active, _ := props["ActiveState"].(string); active != "active" {
		return rexexec.UnitState{}, nil
	}
	var state rexexec.UnitState
	if id, ok := props["InvocationID"].([]byte); ok {
		state.Instance = hex.EncodeToString(id)
	}
	if pid, ok := props["MainPID"].(uint32); ok {
		state.MainPID = int(pid)
	}
	return state, nil
}

func (u *rexUnit) Discard(context.Context) error {
	entries, err := os.ReadDir(rexStateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// The directory is the unit's; what is in it is what rex saved.
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(rexStateDir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
