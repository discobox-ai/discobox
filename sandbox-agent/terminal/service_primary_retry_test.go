package terminal

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/x/shorttmp"
)

// diesOnceUnits is a unit manager whose first unit starts and is gone before
// its shim listens, as one that exits 127 in the dynamic loader is. Every
// later unit runs.
type diesOnceUnits struct {
	*shimUnits
	starts int
}

func (u *diesOnceUnits) Start(ctx context.Context, req execs.StartRequest) (execs.StartResult, error) {
	u.starts++
	if u.starts == 1 {
		return execs.StartResult{Unit: req.Unit}, nil
	}
	return u.shimUnits.Start(ctx, req)
}

func TestBootRelaunchesAPrimaryWhoseShimNeverListened(t *testing.T) {
	dir := shorttmp.Dir(t)
	units := &diesOnceUnits{shimUnits: &shimUnits{}}
	t.Cleanup(units.Close)
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Env:         map[string]string{"PATH": "/usr/bin"},
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	installer := newBlockingInstaller()
	close(installer.release)
	svc, err := NewService(ServiceConfig{
		Execs:        manager,
		WorkingRoot:  dir,
		RuntimeDir:   filepath.Join(dir, "rt"),
		Harness:      config.Harness{ID: "codex", Command: []string{"codex"}},
		Units:        units,
		Installer:    installer,
		PrimaryState: &countingPrimaryState{},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	if err := svc.EnsurePrimary(context.Background(), nil); err != nil {
		t.Fatalf("boot's launch gave up after %d start(s): %v", units.starts, err)
	}
}

// A unit whose shim never listens, however often it is started, is tried three
// times, the last once the whole provisioning run is over.
func TestBootGivesUpOnAPrimaryThatNeverRuns(t *testing.T) {
	dir := shorttmp.Dir(t)
	units := &neverListensUnits{shimUnits: &shimUnits{}}
	t.Cleanup(units.Close)
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Env:         map[string]string{"PATH": "/usr/bin"},
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	installer := newBlockingInstaller()
	close(installer.release)
	var startsWhenProvisioned int
	svc, err := NewService(ServiceConfig{
		Execs:        manager,
		WorkingRoot:  dir,
		RuntimeDir:   filepath.Join(dir, "rt"),
		Harness:      config.Harness{ID: "codex", Command: []string{"codex"}},
		Units:        units,
		Installer:    installer,
		PrimaryState: &countingPrimaryState{},
		AwaitProvisionRun: func(context.Context) error {
			startsWhenProvisioned = units.starts
			return errors.New("a feature failed")
		},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	if err := svc.EnsurePrimary(context.Background(), nil); err == nil {
		t.Fatal("boot reported a primary that never ran as launched")
	}
	if units.starts != 3 || startsWhenProvisioned != 2 {
		t.Fatalf("starts = %d, %d of them before provisioning ended; want 3 and 2", units.starts, startsWhenProvisioned)
	}
}

type neverListensUnits struct {
	*shimUnits
	starts int
}

func (u *neverListensUnits) Start(_ context.Context, req execs.StartRequest) (execs.StartResult, error) {
	u.starts++
	return execs.StartResult{Unit: req.Unit}, nil
}

// A primary that has never run has no session, so its retry types the run
// command rather than the relaunch command.
func TestBootRetryOfANeverRunPrimaryTypesTheRunCommand(t *testing.T) {
	dir := shorttmp.Dir(t)
	units := &recordingDiesOnceUnits{diesOnceUnits: &diesOnceUnits{shimUnits: &shimUnits{}}}
	t.Cleanup(units.Close)
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Env:         map[string]string{"PATH": "/usr/bin"},
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	installer := newBlockingInstaller()
	close(installer.release)
	svc, err := NewService(ServiceConfig{
		Execs:        manager,
		WorkingRoot:  dir,
		RuntimeDir:   filepath.Join(dir, "rt"),
		Harness:      config.Harness{ID: "codex", Command: []string{"codex"}, RelaunchCommand: []string{"codex", "resume"}},
		Units:        units,
		Installer:    installer,
		PrimaryState: &countingPrimaryState{},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	if err := svc.EnsurePrimary(context.Background(), nil); err != nil {
		t.Fatalf("ensure primary: %v", err)
	}
	if len(units.commands) != 2 {
		t.Fatalf("launches = %q, want two", units.commands)
	}
	for _, command := range units.commands {
		if !slices.Equal(command, []string{Runner}) {
			t.Errorf("launches = %q, want the run command each time", units.commands)
		}
	}
}

type recordingDiesOnceUnits struct {
	*diesOnceUnits
	commands [][]string
}

func (u *recordingDiesOnceUnits) Start(ctx context.Context, req execs.StartRequest) (execs.StartResult, error) {
	u.commands = append(u.commands, req.StartupCommand)
	return u.diesOnceUnits.Start(ctx, req)
}
