package terminal

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/x/shorttmp"
)

// restartUnits is systemd after the first launch's unit was unloaded: that unit
// is not loaded, and every unit started afterwards runs a shim.
type restartUnits struct{ shimUnits }

func (f *restartUnits) Status(ctx context.Context, unit string) (execs.UnitStatus, error) {
	for _, start := range f.starts {
		if start.Unit == unit {
			return f.shimUnits.Status(ctx, unit)
		}
	}
	return execs.UnitStatus{Unit: unit, Loaded: false}, nil
}

// An agent that restarts mid-launch finds a starting record whose unit is gone.
// Nothing is launching it, so boot launches the primary again.
func TestEnsurePrimaryRelaunchesALaunchTheLastAgentLeftWithNoUnit(t *testing.T) {
	dir := shorttmp.Dir(t)
	harness := config.Harness{ID: "codex", Command: []string{"codex"}, RelaunchCommand: []string{"codex", "resume"}}
	newAgent := func(units execs.UnitManager) *Service {
		execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
			WorkingRoot: dir,
			RuntimeDir:  filepath.Join(dir, "rt"),
			Env:         map[string]string{"PATH": "/usr/bin"},
			Units:       units,
		})
		if err != nil {
			t.Fatalf("new exec manager: %v", err)
		}
		svc, err := NewService(ServiceConfig{
			Execs:       execManager,
			WorkingRoot: dir,
			RuntimeDir:  filepath.Join(dir, "rt"),
			Harness:     harness,
			Units:       units,
			Installer:   &noopInstaller{},
		})
		if err != nil {
			t.Fatalf("new service: %v", err)
		}
		return svc
	}

	// The first agent creates the primary and dies before starting it.
	first, err := newAgent(&fakeUnits{}).Create(context.Background(), testCaller, CreateRequest{primary: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	units := &restartUnits{}
	t.Cleanup(units.Close)
	svc := newAgent(units)
	if err := svc.EnsurePrimary(context.Background(), nil); err != nil {
		t.Fatalf("ensure primary: %v", err)
	}
	if len(units.starts) != 1 {
		got, _ := svc.Get(context.Background(), first.ID)
		t.Fatalf("launches after the restart = %d, want 1; the primary reads %q", len(units.starts), got.Status)
	}
}
